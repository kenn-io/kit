// Package benchfiles scans non-Go test files (TypeScript/JavaScript, Python,
// Rust, and Swift) for smuggled benchmarks, wall-clock duration assertions,
// and process-global memory probes.
//
// Suppress a verified exception on the offending line or the line immediately
// above it with a reason:
//
//	// kennlint:ignore benchtest: <reason>
//	# kennlint:ignore benchtest: <reason>
package benchfiles

import (
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// Finding describes one benchmark-like pattern in a non-Go test file.
type Finding struct {
	Line    int
	Rule    string
	Message string
}

// Language identifies a supported test file language.
type Language string

const (
	LangNone   Language = ""
	LangTS     Language = "ts"
	LangPython Language = "python"
	LangRust   Language = "rust"
	LangSwift  Language = "swift"
)

// Classify returns the language for a supported test filename, or LangNone if
// the file is not a test file handled by benchfiles.
func Classify(path string) Language {
	slash := filepath.ToSlash(path)
	base := filepath.Base(slash)
	lower := strings.ToLower(base)
	switch {
	case isJSTestFile(lower):
		return LangTS
	case strings.HasSuffix(lower, ".py") && (strings.HasPrefix(lower, "test_") || strings.HasSuffix(lower, "_test.py")):
		return LangPython
	case strings.HasSuffix(lower, ".rs"):
		return LangRust
	case strings.HasSuffix(base, "Tests.swift") || strings.HasSuffix(base, "Test.swift"):
		return LangSwift
	default:
		return LangNone
	}
}

func isJSTestFile(lowerBase string) bool {
	for _, ext := range []string{".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs"} {
		if strings.HasSuffix(lowerBase, ".test"+ext) || strings.HasSuffix(lowerBase, ".spec"+ext) {
			return true
		}
	}
	return false
}

// Scan inspects one source file and returns any unsuppressed findings.
func Scan(path string, src []byte) []Finding {
	lang := Classify(path)
	if lang == LangNone {
		return nil
	}
	if lang == LangTS && isStandaloneBenchJS(path) {
		return nil
	}
	codeLines, commentLines := maskSource(string(src), lang)
	var raw []Finding
	switch lang {
	case LangTS:
		raw = scanTS(codeLines, commentLines)
	case LangPython:
		raw = scanPython(codeLines)
	case LangRust:
		inTestsDir := strings.Contains("/"+filepath.ToSlash(path), "/tests/")
		raw = scanRust(codeLines, inTestsDir)
	case LangSwift:
		raw = scanSwift(codeLines)
	case LangNone:
		return nil
	}
	out := make([]Finding, 0, len(raw))
	for _, f := range raw {
		if !isSuppressed(commentLines, f.Line, lang) {
			out = append(out, f)
		}
	}
	slices.SortStableFunc(out, func(a, b Finding) int {
		if a.Line != b.Line {
			return a.Line - b.Line
		}
		return strings.Compare(a.Rule, b.Rule)
	})
	return out
}

type varKind int

const (
	varNone varKind = iota
	varClock
	varElapsed
	varPerfElapsed
)

type varEntry struct {
	kind     varKind
	line     int
	reported bool
}

type scopeStack struct {
	frames []map[string]*varEntry
}

func newScopeStack() *scopeStack {
	return &scopeStack{frames: []map[string]*varEntry{{}}}
}

func (s *scopeStack) push() {
	s.frames = append(s.frames, map[string]*varEntry{})
}

func (s *scopeStack) pop() []*varEntry {
	if len(s.frames) <= 1 {
		return nil
	}
	top := s.frames[len(s.frames)-1]
	s.frames = s.frames[:len(s.frames)-1]
	unreported := make([]*varEntry, 0)
	for _, e := range top {
		if e.kind == varPerfElapsed && !e.reported {
			unreported = append(unreported, e)
		}
	}
	return unreported
}

func (s *scopeStack) drainAll() []*varEntry {
	var unreported []*varEntry
	for len(s.frames) > 0 {
		top := s.frames[len(s.frames)-1]
		s.frames = s.frames[:len(s.frames)-1]
		for _, e := range top {
			if e.kind == varPerfElapsed && !e.reported {
				unreported = append(unreported, e)
			}
		}
	}
	return unreported
}

func (s *scopeStack) declare(name string, kind varKind, line int) *varEntry {
	var evicted *varEntry
	top := s.frames[len(s.frames)-1]
	if prev, ok := top[name]; ok && prev.kind == varPerfElapsed && !prev.reported {
		evicted = prev
	}
	top[name] = &varEntry{kind: kind, line: line}
	return evicted
}

func (s *scopeStack) assign(name string, kind varKind, line int) *varEntry {
	for _, frame := range slices.Backward(s.frames) {
		if prev, ok := frame[name]; ok {
			var evicted *varEntry
			if prev.kind == varPerfElapsed && !prev.reported {
				evicted = prev
			}
			frame[name] = &varEntry{kind: kind, line: line}
			return evicted
		}
	}
	return s.declare(name, kind, line)
}

func (s *scopeStack) lookup(name string) *varEntry {
	for _, frame := range slices.Backward(s.frames) {
		if e, ok := frame[name]; ok {
			return e
		}
	}
	return nil
}

// maskSource replaces comments and string/char literals with spaces while
// preserving newline positions, and captures comment text per 1-based line
// index (stored at index line-1) so suppression directives match only inside
// real comments.
func maskSource(src string, lang Language) (codeLines, commentLines []string) {
	n := len(src)
	code := make([]byte, n)
	var comments []strings.Builder
	comments = append(comments, strings.Builder{})
	lineIdx := 0

	writeMask := func(pos int) {
		if src[pos] == '\n' {
			code[pos] = '\n'
			comments = append(comments, strings.Builder{})
			lineIdx++
		} else {
			code[pos] = ' '
		}
	}
	writeComment := func(pos int) {
		if src[pos] == '\n' {
			code[pos] = '\n'
			comments = append(comments, strings.Builder{})
			lineIdx++
		} else {
			code[pos] = ' '
			comments[lineIdx].WriteByte(src[pos])
		}
	}

	if lang == LangPython {
		maskPython(src, code, writeMask, writeComment)
	} else {
		maskCStyle(src, lang, code, writeMask, writeComment)
	}

	codeLines = strings.Split(string(code), "\n")
	commentLines = make([]string, len(comments))
	for i := range comments {
		commentLines[i] = comments[i].String()
	}
	return codeLines, commentLines
}

func maskPython(src string, code []byte, writeMask, writeComment func(int)) {
	n := len(src)
	i := 0
	for i < n {
		ch := src[i]
		if ch == '#' {
			for i < n && src[i] != '\n' {
				writeComment(i)
				i++
			}
			continue
		}
		if ch == '\'' || ch == '"' {
			quote := ch
			triple := i+2 < n && src[i+1] == quote && src[i+2] == quote
			if triple {
				for k := range 3 {
					writeMask(i + k)
				}
				i += 3
				for i < n {
					if src[i] == '\\' && i+1 < n {
						writeMask(i)
						writeMask(i + 1)
						i += 2
						continue
					}
					if i+2 < n && src[i] == quote && src[i+1] == quote && src[i+2] == quote {
						for k := range 3 {
							writeMask(i + k)
						}
						i += 3
						break
					}
					writeMask(i)
					i++
				}
				continue
			}
			writeMask(i)
			i++
			for i < n && src[i] != '\n' {
				if src[i] == '\\' && i+1 < n {
					writeMask(i)
					writeMask(i + 1)
					i += 2
					continue
				}
				if src[i] == quote {
					writeMask(i)
					i++
					break
				}
				writeMask(i)
				i++
			}
			continue
		}
		if ch == '\n' {
			writeMask(i)
		} else {
			code[i] = ch
		}
		i++
	}
}

func maskCStyle(src string, lang Language, code []byte, writeMask, writeComment func(int)) {
	n := len(src)
	nestedBlockComments := lang == LangRust || lang == LangSwift
	// For TS template literals with `${...}` interpolations, remember brace
	// depth when each template expression began.
	var templateBraceDepths []int
	braceDepth := 0

	i := 0
	for i < n {
		ch := src[i]
		// Line comment.
		if ch == '/' && i+1 < n && src[i+1] == '/' {
			for i < n && src[i] != '\n' {
				writeComment(i)
				i++
			}
			continue
		}
		// Block comment.
		if ch == '/' && i+1 < n && src[i+1] == '*' {
			depth := 1
			writeComment(i)
			writeComment(i + 1)
			i += 2
			for i < n && depth > 0 {
				if nestedBlockComments && src[i] == '/' && i+1 < n && src[i+1] == '*' {
					depth++
					writeComment(i)
					writeComment(i + 1)
					i += 2
					continue
				}
				if src[i] == '*' && i+1 < n && src[i+1] == '/' {
					depth--
					writeComment(i)
					writeComment(i + 1)
					i += 2
					continue
				}
				writeComment(i)
				i++
			}
			continue
		}

		// Rust raw string: r"...", r#"..."#, br#"..."#, cr#"..."#.
		if lang == LangRust && (ch == 'r' || ((ch == 'b' || ch == 'c') && i+1 < n && src[i+1] == 'r')) {
			start := i
			j := i
			if src[j] != 'r' {
				j++
			}
			j++ // past 'r'
			hashes := 0
			for j < n && src[j] == '#' {
				hashes++
				j++
			}
			if j < n && src[j] == '"' && (start == 0 || !isIdentChar(src[start-1])) {
				for k := start; k <= j; k++ {
					writeMask(k)
				}
				i = j + 1
				for i < n {
					if src[i] == '"' {
						matched := true
						for h := range hashes {
							if i+1+h >= n || src[i+1+h] != '#' {
								matched = false
								break
							}
						}
						if matched {
							for k := range 1 + hashes {
								writeMask(i + k)
							}
							i += 1 + hashes
							break
						}
					}
					writeMask(i)
					i++
				}
				continue
			}
		}

		// Swift multiline string """...""" or double-quoted string.
		if lang == LangSwift && ch == '"' && i+2 < n && src[i+1] == '"' && src[i+2] == '"' {
			for k := range 3 {
				writeMask(i + k)
			}
			i += 3
			for i < n {
				if src[i] == '\\' && i+1 < n {
					writeMask(i)
					writeMask(i + 1)
					i += 2
					continue
				}
				if i+2 < n && src[i] == '"' && src[i+1] == '"' && src[i+2] == '"' {
					for k := range 3 {
						writeMask(i + k)
					}
					i += 3
					break
				}
				writeMask(i)
				i++
			}
			continue
		}

		// Normal double-quoted string (TS, Rust, Swift) or single-quoted string (TS).
		if ch == '"' || (lang == LangTS && ch == '\'') {
			quote := ch
			writeMask(i)
			i++
			for i < n {
				if src[i] == '\\' && i+1 < n {
					writeMask(i)
					writeMask(i + 1)
					i += 2
					continue
				}
				if src[i] == quote {
					writeMask(i)
					i++
					break
				}
				if src[i] == '\n' {
					writeMask(i)
					i++
					break
				}
				writeMask(i)
				i++
			}
			continue
		}

		// Rust char literal ('a', '\n', '\x7f', '\u{1234}') without eating lifetimes ('a).
		if lang == LangRust && ch == '\'' {
			if end := rustCharLiteralEnd(src, i); end > i {
				for k := i; k < end; k++ {
					writeMask(k)
				}
				i = end
				continue
			}
		}

		// TS template literal `...` (keeping ${...} expressions intact).
		if lang == LangTS && ch == '`' {
			writeMask(i)
			i++
			i = maskTSTemplateChunk(src, i, writeMask, &templateBraceDepths, braceDepth)
			continue
		}

		if ch == '{' {
			braceDepth++
			code[i] = ch
			i++
			continue
		}
		if ch == '}' {
			if len(templateBraceDepths) > 0 && braceDepth == templateBraceDepths[len(templateBraceDepths)-1] {
				templateBraceDepths = templateBraceDepths[:len(templateBraceDepths)-1]
				braceDepth--
				writeMask(i)
				i++
				i = maskTSTemplateChunk(src, i, writeMask, &templateBraceDepths, braceDepth)
				continue
			}
			if braceDepth > 0 {
				braceDepth--
			}
			code[i] = ch
			i++
			continue
		}

		if ch == '\n' {
			writeMask(i)
		} else {
			code[i] = ch
		}
		i++
	}
}

func maskTSTemplateChunk(src string, i int, writeMask func(int), depths *[]int, braceDepth int) int {
	n := len(src)
	for i < n {
		if src[i] == '\\' && i+1 < n {
			writeMask(i)
			writeMask(i + 1)
			i += 2
			continue
		}
		if src[i] == '`' {
			writeMask(i)
			return i + 1
		}
		if src[i] == '$' && i+1 < n && src[i+1] == '{' {
			writeMask(i)
			writeMask(i + 1)
			*depths = append(*depths, braceDepth+1)
			return i + 2
		}
		writeMask(i)
		i++
	}
	return i
}

func rustCharLiteralEnd(src string, start int) int {
	n := len(src)
	if start+2 >= n || src[start] != '\'' {
		return start
	}
	if src[start+1] == '\\' {
		for j := start + 2; j < n && j <= start+14; j++ {
			if src[j] == '\n' {
				return start
			}
			if src[j] == '\'' {
				return j + 1
			}
		}
		return start
	}
	if src[start+1] != '\'' && src[start+1] != '\n' && src[start+2] == '\'' {
		return start + 3
	}
	return start
}

func isIdentChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

var (
	ignoreSlashRE = regexp.MustCompile(`//\s*kennlint:ignore\s+benchtest\s*:\s*\S`)
	ignoreBlockRE = regexp.MustCompile(`/\*\s*kennlint:ignore\s+benchtest\s*:\s*\S`)
	ignoreHashRE  = regexp.MustCompile(`#\s*kennlint:ignore\s+benchtest\s*:\s*\S`)

	// TypeScript / JavaScript patterns.
	tsDeclRE          = regexp.MustCompile(`\b(?:const|let|var)\s+([A-Za-z_$][A-Za-z0-9_$]*)\s*(?::[^=]+)?=\s*(.+)$`)
	tsReassignRE      = regexp.MustCompile(`^\s*([A-Za-z_$][A-Za-z0-9_$]*)\s*=\s*([^=].*)$`)
	tsClockExprRE     = regexp.MustCompile(`^\s*(?:Date|performance)\.now\s*\(\s*\)`)
	tsElapsedExprRE   = regexp.MustCompile(`(?:(Date|performance))\.now\s*\(\s*\)\s*-\s*([A-Za-z_$][A-Za-z0-9_$]*)`)
	tsInlineExpectRE  = regexp.MustCompile(`\bexpect\s*\([^)]*(?:Date|performance)\.now\s*\(\s*\)\s*-.*\)\s*\.\s*toBe(?:Less|Greater)Than(?:OrEqual)?\b`)
	tsExpectVarRE     = regexp.MustCompile(`\bexpect\s*\(\s*([A-Za-z_$][A-Za-z0-9_$]*)\s*\)\s*\.\s*toBe(?:Less|Greater)Than(?:OrEqual)?\b`)
	tsAssertInlineRE  = regexp.MustCompile(`\bassert(?:\.(?:isBelow|isAbove|isAtMost|isAtLeast|ok))?\s*\([^)]*(?:Date|performance)\.now\s*\(\s*\)\s*-`)
	tsAssertVarOpRE   = regexp.MustCompile(`\bassert(?:\.ok)?\s*\(\s*([A-Za-z_$][A-Za-z0-9_$]*)\s*(?:<=|<|>=|>)`)
	tsAssertVarMethRE = regexp.MustCompile(`\bassert\.(?:isBelow|isAbove|isAtMost|isAtLeast)\s*\(\s*([A-Za-z_$][A-Za-z0-9_$]*)\b`)

	// Python patterns.
	pyDefClassRE          = regexp.MustCompile(`^(\s*)(?:async\s+def|def|class)\s+`)
	pyImportTimeAliasRE   = regexp.MustCompile(`^\s*import\s+time\s+as\s+([A-Za-z_][A-Za-z0-9_]*)`)
	pyFromTimeImportRE    = regexp.MustCompile(`^\s*from\s+time\s+import\s+(.+)$`)
	pyTracemallocImportRE = regexp.MustCompile(`^\s*(?:import\s+tracemalloc\b|from\s+tracemalloc\s+import\b)`)
	pyTracemallocCallRE   = regexp.MustCompile(`\btracemalloc\.(?:start|get_traced_memory|take_snapshot)\s*\(`)
	pyAssignRE            = regexp.MustCompile(`^\s*([A-Za-z_][A-Za-z0-9_]*)\s*(?::[^=]+)?=\s*([^=].*)$`)
	pyAssertVarOpRE       = regexp.MustCompile(`\bassert\b.*\b([A-Za-z_][A-Za-z0-9_]*)\s*(?:<=|<|>=|>)`)
	pyAssertMethodVarRE   = regexp.MustCompile(`\bassert(?:Less|Greater)(?:Equal)?\s*\(\s*([A-Za-z_][A-Za-z0-9_]*)\b`)

	// Rust patterns.
	rustCfgTestRE      = regexp.MustCompile(`#\[\s*cfg\s*\(\s*test\s*\)\s*\]`)
	rustTestAttrRE     = regexp.MustCompile(`#\[\s*(?:[A-Za-z0-9_:]+::)?test\b`)
	rustLetRE          = regexp.MustCompile(`\blet\s+(?:mut\s+)?([A-Za-z_][A-Za-z0-9_]*)\s*(?::[^=]+)?=\s*(.+)$`)
	rustAssignRE       = regexp.MustCompile(`^\s*([A-Za-z_][A-Za-z0-9_]*)\s*=\s*([^=].*)$`)
	rustElapsedRHSRE   = regexp.MustCompile(`\.elapsed\s*\(\s*\)(?:\s*\.as_(?:secs|millis|micros|nanos|secs_f64|secs_f32)\s*\(\s*\))?`)
	rustInlineAssertRE = regexp.MustCompile(`\bassert!\s*\([^)]*\.elapsed\s*\(\s*\)(?:\s*\.as_(?:secs|millis|micros|nanos|secs_f64|secs_f32)\s*\(\s*\))?\s*(?:<=|<|>=|>)`)
	rustVarAssertRE    = regexp.MustCompile(`\bassert!\s*\(\s*([A-Za-z_][A-Za-z0-9_]*)(?:\s*\.as_(?:secs|millis|micros|nanos|secs_f64|secs_f32)\s*\(\s*\))?\s*(?:<=|<|>=|>)`)

	// Swift patterns.
	swiftDeclRE         = regexp.MustCompile(`\b(?:let|var)\s+([A-Za-z_][A-Za-z0-9_]*)\s*(?::[^=]+)?=\s*(.+)$`)
	swiftAssignRE       = regexp.MustCompile(`^\s*([A-Za-z_][A-Za-z0-9_]*)\s*=\s*([^=].*)$`)
	swiftClockMeasureRE = regexp.MustCompile(`\b(?:ContinuousClock|SuspendingClock)\s*\(\s*\)\s*\.measure\b`)
	swiftClockNowRE     = regexp.MustCompile(`^\s*(?:ContinuousClock|SuspendingClock)\.now\b`)
	swiftElapsedRHSRE   = regexp.MustCompile(`(?:ContinuousClock|SuspendingClock)\.now\s*-`)
	swiftClockExpectRE  = regexp.MustCompile(`(?:#expect|XCTAssert(?:True|LessThan|LessThanOrEqual|GreaterThan|GreaterThanOrEqual))\s*\([^)]*(?:ContinuousClock|SuspendingClock)\.now\s*-`)
	swiftVarExpectRE    = regexp.MustCompile(`(?:#expect|XCTAssert(?:True|LessThan|LessThanOrEqual|GreaterThan|GreaterThanOrEqual))\s*\(\s*([A-Za-z_][A-Za-z0-9_]*)\s*(?:<=|<|>=|>|,)`)
)

func isSuppressed(commentLines []string, lineNum int, lang Language) bool {
	matches := func(s string) bool {
		if lang == LangPython {
			return ignoreHashRE.MatchString(s)
		}
		return ignoreSlashRE.MatchString(s) || ignoreBlockRE.MatchString(s)
	}
	if lineNum >= 1 && lineNum <= len(commentLines) && matches(commentLines[lineNum-1]) {
		return true
	}
	if lineNum >= 2 && lineNum-1 <= len(commentLines) && matches(commentLines[lineNum-2]) {
		return true
	}
	return false
}

func isStandaloneBenchJS(path string) bool {
	slash := strings.ToLower(filepath.ToSlash(path))
	base := filepath.Base(slash)
	return strings.Contains(slash, "/profiling/") ||
		strings.Contains(base, "-bench.") ||
		strings.Contains(base, ".bench.")
}

// collectBalancedCall gathers lines starting at lines[startIdx] from openIdx
// until the matching closing parenthesis (plus any same-line method chain on
// the closing line), returning the joined snippet.
func collectBalancedCall(lines []string, startIdx, openIdx int) string {
	var b strings.Builder
	depth := 0
	for i := startIdx; i < len(lines); i++ {
		seg := lines[i]
		start := 0
		if i == startIdx {
			start = openIdx
		} else {
			b.WriteByte(' ')
		}
		for j := start; j < len(seg); j++ {
			ch := seg[j]
			b.WriteByte(ch)
			switch ch {
			case '(':
				depth++
			case ')':
				depth--
				if depth == 0 {
					// Append the remainder of this closing line so chained
					// matchers like `.toBeLessThan(100)` stay attached.
					b.WriteString(seg[j+1:])
					return b.String()
				}
			}
		}
		if depth <= 0 {
			break
		}
	}
	return b.String()
}

func scanTS(codeLines, _ []string) []Finding {
	var findings []Finding
	scopes := newScopeStack()

	flushPerf := func(entries []*varEntry) {
		for _, e := range entries {
			if e != nil && e.kind == varPerfElapsed && !e.reported {
				e.reported = true
				findings = append(findings, Finding{
					Line:    e.line,
					Rule:    "wall-clock-measure",
					Message: "performance.now() elapsed timing measurement in unit/browser test; move benchmarks out of default CI tests",
				})
			}
		}
	}

	for i, line := range codeLines {
		lineNo := i + 1
		// Apply closing braces that precede statements on this line before scanning.
		leadingClose := countLeadingBraces(line, '}')
		for range leadingClose {
			flushPerf(scopes.pop())
		}

		// Track declarations and reassignments (clearing shadowed/replaced origins).
		assignedPerf := false
		if m := tsDeclRE.FindStringSubmatch(line); m != nil {
			name, rhs := m[1], m[2]
			kind := classifyTSRHS(rhs, scopes)
			if evicted := scopes.declare(name, kind, lineNo); evicted != nil {
				flushPerf([]*varEntry{evicted})
			}
			assignedPerf = kind == varPerfElapsed
		} else if m := tsReassignRE.FindStringSubmatch(line); m != nil {
			name, rhs := m[1], m[2]
			kind := classifyTSRHS(rhs, scopes)
			if evicted := scopes.assign(name, kind, lineNo); evicted != nil {
				flushPerf([]*varEntry{evicted})
			}
			assignedPerf = kind == varPerfElapsed
		}

		// Check assertions (including multi-line expect(...) / assert(...)).
		callSnippet := line
		if idx := strings.Index(line, "expect("); idx >= 0 {
			callSnippet = collectBalancedCall(codeLines, i, idx)
		} else if idx := strings.Index(line, "assert"); idx >= 0 {
			if open := strings.IndexByte(line[idx:], '('); open >= 0 {
				callSnippet = collectBalancedCall(codeLines, i, idx)
			}
		}

		reportedAssertion := false
		if tsInlineExpectRE.MatchString(callSnippet) || tsAssertInlineRE.MatchString(callSnippet) {
			findings = append(findings, Finding{
				Line:    lineNo,
				Rule:    "wall-clock-assertion",
				Message: "wall-clock duration assertion in unit/browser test; assert deterministic state, markers, or cancellation instead",
			})
			reportedAssertion = true
		} else if name := matchTSAssertedVar(callSnippet); name != "" {
			if e := scopes.lookup(name); e != nil && (e.kind == varElapsed || e.kind == varPerfElapsed) {
				e.reported = true
				findings = append(findings, Finding{
					Line:    lineNo,
					Rule:    "wall-clock-assertion",
					Message: "wall-clock duration assertion in unit/browser test; assert deterministic state, markers, or cancellation instead",
				})
				reportedAssertion = true
			}
		}

		// Report direct (non-assigned, non-asserted) `performance.now() - start`
		// expressions such as `return performance.now() - start` or
		// `console.log(performance.now() - start)`.
		if !reportedAssertion && !assignedPerf {
			if m := tsElapsedExprRE.FindStringSubmatch(line); m != nil && m[1] == "performance" {
				if e := scopes.lookup(m[2]); e != nil && e.kind == varClock {
					findings = append(findings, Finding{
						Line:    lineNo,
						Rule:    "wall-clock-measure",
						Message: "performance.now() elapsed timing measurement in unit/browser test; move benchmarks out of default CI tests",
					})
				}
			}
		}

		// Update brace scopes for the remainder of the line.
		opens, closes := countRemainingBraces(line, leadingClose)
		for range opens {
			scopes.push()
		}
		for range closes {
			flushPerf(scopes.pop())
		}
	}
	flushPerf(scopes.drainAll())
	return findings
}

func classifyTSRHS(rhs string, scopes *scopeStack) varKind {
	if m := tsElapsedExprRE.FindStringSubmatch(rhs); m != nil {
		if e := scopes.lookup(m[2]); e != nil && e.kind == varClock {
			if m[1] == "performance" {
				return varPerfElapsed
			}
			return varElapsed
		}
	}
	if tsClockExprRE.MatchString(rhs) {
		return varClock
	}
	return varNone
}

func matchTSAssertedVar(snippet string) string {
	if m := tsExpectVarRE.FindStringSubmatch(snippet); m != nil {
		return m[1]
	}
	if m := tsAssertVarOpRE.FindStringSubmatch(snippet); m != nil {
		return m[1]
	}
	if m := tsAssertVarMethRE.FindStringSubmatch(snippet); m != nil {
		return m[1]
	}
	return ""
}

func countLeadingBraces(line string, target byte) int {
	trimmed := strings.TrimLeft(line, " \t")
	n := 0
	for n < len(trimmed) && trimmed[n] == target {
		n++
	}
	return n
}

func countRemainingBraces(line string, skipLeadingClose int) (opens, closes int) {
	trimmed := strings.TrimLeft(line, " \t")
	if skipLeadingClose > len(trimmed) {
		skipLeadingClose = len(trimmed)
	}
	for i := skipLeadingClose; i < len(trimmed); i++ {
		switch trimmed[i] {
		case '{':
			opens++
		case '}':
			closes++
		}
	}
	return opens, closes
}

type pyScope struct {
	indent int
	vars   map[string]varKind
}

func scanPython(codeLines []string) []Finding {
	var findings []Finding
	timeModules := map[string]bool{"time": true}
	clockFuncs := map[string]bool{}
	scopes := []pyScope{{indent: -1, vars: map[string]varKind{}}}

	lookup := func(name string) varKind {
		for _, sc := range slices.Backward(scopes) {
			if k, ok := sc.vars[name]; ok {
				return k
			}
		}
		return varNone
	}
	setVar := func(name string, kind varKind) {
		scopes[len(scopes)-1].vars[name] = kind
	}

	isClockCall := func(expr string) bool {
		e := strings.TrimSpace(expr)
		for mod := range timeModules {
			for _, fn := range []string{"monotonic", "monotonic_ns", "perf_counter", "perf_counter_ns", "time", "time_ns"} {
				prefix := mod + "." + fn
				if strings.HasPrefix(e, prefix) {
					rest := strings.TrimSpace(e[len(prefix):])
					if strings.HasPrefix(rest, "(") {
						return true
					}
				}
			}
		}
		for fn := range clockFuncs {
			if strings.HasPrefix(e, fn) {
				rest := strings.TrimSpace(e[len(fn):])
				if strings.HasPrefix(rest, "(") {
					return true
				}
			}
		}
		return false
	}

	containsClockDelta := func(expr string) (bool, string) {
		// Find `<clock_call>() - <var>` anywhere in expr.
		for mod := range timeModules {
			for _, fn := range []string{"monotonic", "monotonic_ns", "perf_counter", "perf_counter_ns", "time", "time_ns"} {
				token := mod + "." + fn
				if varName := extractSubtractedVar(expr, token); varName != "" {
					return true, varName
				}
			}
		}
		for fn := range clockFuncs {
			if varName := extractSubtractedVar(expr, fn); varName != "" {
				return true, varName
			}
		}
		return false, ""
	}

	for i, line := range codeLines {
		lineNo := i + 1
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		indent := len(line) - len(strings.TrimLeft(line, " \t"))
		// Pop scopes we dedented out of.
		for len(scopes) > 1 && indent <= scopes[len(scopes)-1].indent {
			scopes = scopes[:len(scopes)-1]
		}
		if pyDefClassRE.MatchString(line) {
			scopes = append(scopes, pyScope{indent: indent, vars: map[string]varKind{}})
			continue
		}

		if m := pyImportTimeAliasRE.FindStringSubmatch(line); m != nil {
			timeModules[m[1]] = true
			continue
		}
		if m := pyFromTimeImportRE.FindStringSubmatch(line); m != nil {
			for part := range strings.SplitSeq(m[1], ",") {
				fields := strings.Fields(strings.TrimSpace(part))
				if len(fields) == 0 {
					continue
				}
				orig := fields[0]
				if orig != "monotonic" && orig != "monotonic_ns" && orig != "perf_counter" && orig != "perf_counter_ns" && orig != "time" && orig != "time_ns" {
					continue
				}
				alias := orig
				if len(fields) == 3 && fields[1] == "as" {
					alias = fields[2]
				}
				clockFuncs[alias] = true
			}
			continue
		}

		if pyTracemallocImportRE.MatchString(line) || pyTracemallocCallRE.MatchString(line) {
			findings = append(findings, Finding{
				Line:    lineNo,
				Rule:    "memory-probe",
				Message: "tracemalloc probes process-global memory in a unit test; use weakref/gc or a dedicated benchmark instead",
			})
			continue
		}

		if m := pyAssignRE.FindStringSubmatch(line); m != nil {
			name, rhs := m[1], m[2]
			if ok, base := containsClockDelta(rhs); ok && lookup(base) == varClock {
				setVar(name, varElapsed)
			} else if isClockCall(rhs) {
				setVar(name, varClock)
			} else {
				setVar(name, varNone)
			}
			continue
		}

		// Gather multi-line assert / assertLess / assertGreater calls.
		stmt := line
		if strings.HasPrefix(trimmed, "assert") || strings.Contains(trimmed, "assertLess") || strings.Contains(trimmed, "assertGreater") {
			if open := strings.IndexByte(line, '('); open >= 0 && !parensBalanced(line[open:]) {
				stmt = collectBalancedCall(codeLines, i, 0)
			}
		}

		if strings.HasPrefix(trimmed, "assert") || strings.Contains(stmt, "assertLess") || strings.Contains(stmt, "assertGreater") {
			if ok, _ := containsClockDelta(stmt); ok {
				findings = append(findings, Finding{
					Line:    lineNo,
					Rule:    "wall-clock-assertion",
					Message: "wall-clock duration assertion in a unit test; assert deterministic behavior, markers, or retry counts instead",
				})
				continue
			}
			if m := pyAssertVarOpRE.FindStringSubmatch(stmt); m != nil && lookup(m[1]) == varElapsed {
				findings = append(findings, Finding{
					Line:    lineNo,
					Rule:    "wall-clock-assertion",
					Message: "wall-clock duration assertion in a unit test; assert deterministic behavior, markers, or retry counts instead",
				})
				continue
			}
			if m := pyAssertMethodVarRE.FindStringSubmatch(stmt); m != nil && lookup(m[1]) == varElapsed {
				findings = append(findings, Finding{
					Line:    lineNo,
					Rule:    "wall-clock-assertion",
					Message: "wall-clock duration assertion in a unit test; assert deterministic behavior, markers, or retry counts instead",
				})
			}
		}
	}
	return findings
}

func extractSubtractedVar(expr, fnToken string) string {
	idx := 0
	for {
		pos := strings.Index(expr[idx:], fnToken)
		if pos < 0 {
			return ""
		}
		abs := idx + pos
		if abs > 0 && isIdentChar(expr[abs-1]) {
			idx = abs + len(fnToken)
			continue
		}
		rest := strings.TrimLeft(expr[abs+len(fnToken):], " \t")
		if !strings.HasPrefix(rest, "(") {
			idx = abs + len(fnToken)
			continue
		}
		rest = strings.TrimLeft(rest[1:], " \t")
		if !strings.HasPrefix(rest, ")") {
			idx = abs + len(fnToken)
			continue
		}
		rest = strings.TrimLeft(rest[1:], " \t")
		if !strings.HasPrefix(rest, "-") {
			idx = abs + len(fnToken)
			continue
		}
		rest = strings.TrimLeft(rest[1:], " \t")
		end := 0
		for end < len(rest) && isIdentChar(rest[end]) {
			end++
		}
		if end > 0 {
			return rest[:end]
		}
		idx = abs + len(fnToken)
	}
}

func parensBalanced(s string) bool {
	depth := 0
	for i := range len(s) {
		switch s[i] {
		case '(':
			depth++
		case ')':
			depth--
		}
	}
	return depth <= 0
}

func scanRust(codeLines []string, inTestsDir bool) []Finding {
	var findings []Finding
	scopes := newScopeStack()
	braceDepth := 0
	pendingTestAttr := false
	// Stack of brace depths at which a #[cfg(test)] or #[test] block entered.
	var testBlockDepths []int

	inTestContext := func() bool {
		return inTestsDir || len(testBlockDepths) > 0
	}

	for i, line := range codeLines {
		lineNo := i + 1
		leadingClose := countLeadingBraces(line, '}')
		for range leadingClose {
			if braceDepth > 0 {
				braceDepth--
			}
			scopes.pop()
			for len(testBlockDepths) > 0 && braceDepth < testBlockDepths[len(testBlockDepths)-1] {
				testBlockDepths = testBlockDepths[:len(testBlockDepths)-1]
			}
		}

		if rustCfgTestRE.MatchString(line) || rustTestAttrRE.MatchString(line) {
			pendingTestAttr = true
		}

		if inTestContext() {
			if m := rustLetRE.FindStringSubmatch(line); m != nil {
				kind := varNone
				if rustElapsedRHSRE.MatchString(m[2]) {
					kind = varElapsed
				}
				scopes.declare(m[1], kind, lineNo)
			} else if m := rustAssignRE.FindStringSubmatch(line); m != nil {
				kind := varNone
				if rustElapsedRHSRE.MatchString(m[2]) {
					kind = varElapsed
				}
				scopes.assign(m[1], kind, lineNo)
			}

			if idx := strings.Index(line, "assert!"); idx >= 0 {
				if open := strings.IndexByte(line[idx:], '('); open >= 0 {
					callSnippet := collectBalancedCall(codeLines, i, idx)
					if rustInlineAssertRE.MatchString(callSnippet) {
						findings = append(findings, Finding{
							Line:    lineNo,
							Rule:    "wall-clock-assertion",
							Message: "wall-clock Instant::elapsed() assertion in a Rust test; assert deterministic state, markers, or injected deadlines instead",
						})
					} else if m := rustVarAssertRE.FindStringSubmatch(callSnippet); m != nil {
						if e := scopes.lookup(m[1]); e != nil && e.kind == varElapsed {
							findings = append(findings, Finding{
								Line:    lineNo,
								Rule:    "wall-clock-assertion",
								Message: "wall-clock Instant::elapsed() assertion in a Rust test; assert deterministic state, markers, or injected deadlines instead",
							})
						}
					}
				}
			}
		}

		// Advance brace depth and enter/exit test blocks.
		trimmed := strings.TrimLeft(line, " \t")
		startIdx := min(leadingClose, len(trimmed))
		for j := startIdx; j < len(trimmed); j++ {
			switch trimmed[j] {
			case '{':
				braceDepth++
				scopes.push()
				if pendingTestAttr {
					testBlockDepths = append(testBlockDepths, braceDepth)
					pendingTestAttr = false
				}
			case '}':
				if braceDepth > 0 {
					braceDepth--
				}
				scopes.pop()
				for len(testBlockDepths) > 0 && braceDepth < testBlockDepths[len(testBlockDepths)-1] {
					testBlockDepths = testBlockDepths[:len(testBlockDepths)-1]
				}
			case ';':
				// A `#[cfg(test)] mod tests;` declaration ends without a block.
				if pendingTestAttr {
					pendingTestAttr = false
				}
			}
		}
	}
	return findings
}

func scanSwift(codeLines []string) []Finding {
	var findings []Finding
	scopes := newScopeStack()

	for i, line := range codeLines {
		lineNo := i + 1
		leadingClose := countLeadingBraces(line, '}')
		for range leadingClose {
			scopes.pop()
		}

		if m := swiftDeclRE.FindStringSubmatch(line); m != nil {
			kind := classifySwiftRHS(m[2])
			scopes.declare(m[1], kind, lineNo)
		} else if m := swiftAssignRE.FindStringSubmatch(line); m != nil {
			kind := classifySwiftRHS(m[2])
			scopes.assign(m[1], kind, lineNo)
		}

		if swiftClockMeasureRE.MatchString(line) {
			findings = append(findings, Finding{
				Line:    lineNo,
				Rule:    "wall-clock-measure",
				Message: "ContinuousClock/SuspendingClock measure in a Swift unit test; move timing measurements out of unit tests",
			})
		} else {
			snippet := line
			if idx := strings.Index(line, "#expect("); idx >= 0 {
				snippet = collectBalancedCall(codeLines, i, idx)
			} else if idx := strings.Index(line, "XCTAssert"); idx >= 0 {
				if open := strings.IndexByte(line[idx:], '('); open >= 0 {
					snippet = collectBalancedCall(codeLines, i, idx)
				}
			}
			if swiftClockExpectRE.MatchString(snippet) {
				findings = append(findings, Finding{
					Line:    lineNo,
					Rule:    "wall-clock-assertion",
					Message: "wall-clock duration assertion in a Swift unit test; assert deterministic state or errors instead",
				})
			} else if m := swiftVarExpectRE.FindStringSubmatch(snippet); m != nil {
				if e := scopes.lookup(m[1]); e != nil && e.kind == varElapsed {
					findings = append(findings, Finding{
						Line:    lineNo,
						Rule:    "wall-clock-assertion",
						Message: "wall-clock duration assertion in a Swift unit test; assert deterministic state or errors instead",
					})
				}
			}
		}

		opens, closes := countRemainingBraces(line, leadingClose)
		for range opens {
			scopes.push()
		}
		for range closes {
			scopes.pop()
		}
	}
	return findings
}

func classifySwiftRHS(rhs string) varKind {
	if swiftClockMeasureRE.MatchString(rhs) || swiftElapsedRHSRE.MatchString(rhs) {
		return varElapsed
	}
	if swiftClockNowRE.MatchString(rhs) {
		return varClock
	}
	return varNone
}
