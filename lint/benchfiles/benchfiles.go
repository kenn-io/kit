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
		raw = scanTS(codeLines)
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
	varPerfClock
	varElapsed
	varPerfElapsed
)

func isClockKind(k varKind) bool {
	return k == varClock || k == varPerfClock
}

type varEntry struct {
	kind     varKind
	line     int
	reported bool
}

type scopeFrame struct {
	vars   map[string]*varEntry
	isFunc bool
}

type scopeStack struct {
	frames []scopeFrame
}

func newScopeStack() *scopeStack {
	return &scopeStack{frames: []scopeFrame{{vars: map[string]*varEntry{}, isFunc: true}}}
}

func (s *scopeStack) push() {
	s.pushFrame(false)
}

func (s *scopeStack) pushFunc() {
	s.pushFrame(true)
}

func (s *scopeStack) pushFrame(isFunc bool) {
	s.frames = append(s.frames, scopeFrame{vars: map[string]*varEntry{}, isFunc: isFunc})
}

func unreportedPerf(frame map[string]*varEntry) []*varEntry {
	var unreported []*varEntry
	for _, e := range frame {
		if e.kind == varPerfElapsed && !e.reported {
			unreported = append(unreported, e)
		}
	}
	return unreported
}

func (s *scopeStack) pop() []*varEntry {
	if len(s.frames) <= 1 {
		return nil
	}
	top := s.frames[len(s.frames)-1]
	s.frames = s.frames[:len(s.frames)-1]
	return unreportedPerf(top.vars)
}

func (s *scopeStack) drainAll() []*varEntry {
	var unreported []*varEntry
	for len(s.frames) > 0 {
		top := s.frames[len(s.frames)-1]
		s.frames = s.frames[:len(s.frames)-1]
		unreported = append(unreported, unreportedPerf(top.vars)...)
	}
	return unreported
}

func declareInFrame(frame map[string]*varEntry, name string, kind varKind, line int) *varEntry {
	var evicted *varEntry
	if prev, ok := frame[name]; ok && prev.kind == varPerfElapsed && !prev.reported {
		evicted = prev
	}
	frame[name] = &varEntry{kind: kind, line: line}
	return evicted
}

func (s *scopeStack) declare(name string, kind varKind, line int) *varEntry {
	return declareInFrame(s.frames[len(s.frames)-1].vars, name, kind, line)
}

func (s *scopeStack) declareFunc(name string, kind varKind, line int) *varEntry {
	for _, frame := range slices.Backward(s.frames) {
		if frame.isFunc {
			return declareInFrame(frame.vars, name, kind, line)
		}
	}
	return declareInFrame(s.frames[0].vars, name, kind, line)
}

func (s *scopeStack) assign(name string, kind varKind, line int) *varEntry {
	for _, frame := range slices.Backward(s.frames) {
		if _, ok := frame.vars[name]; ok {
			return declareInFrame(frame.vars, name, kind, line)
		}
	}
	return s.declare(name, kind, line)
}

func (s *scopeStack) lookup(name string) *varEntry {
	for _, frame := range slices.Backward(s.frames) {
		if e, ok := frame.vars[name]; ok {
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
		if src[pos] != '\n' {
			comments[lineIdx].WriteByte(src[pos])
		}
		writeMask(pos)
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
	var braceIsBlock []bool
	var parenIsControl []bool
	braceDepth := 0
	regexAllowed := true
	exprObjBrace := false
	prevWasDot := false
	lastControlKw := false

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

		// JS/TS regex literal /.../ when '/' appears in an expression-start position.
		if lang == LangTS && ch == '/' && regexAllowed {
			if end := jsRegexLiteralEnd(src, i); end > i {
				for k := i; k < end; k++ {
					writeMask(k)
				}
				i = end
				regexAllowed = false
				prevWasDot = false
				lastControlKw = false
				continue
			}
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
			regexAllowed = false
			prevWasDot = false
			lastControlKw = false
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
			var enteredInterp bool
			i, enteredInterp = maskTSTemplateChunk(src, i, writeMask, &templateBraceDepths, &braceDepth)
			regexAllowed = enteredInterp
			exprObjBrace = enteredInterp
			prevWasDot = false
			lastControlKw = false
			continue
		}

		// JS/TS arrow `=>`: allows both regex literal and function-body block `{`.
		if lang == LangTS && ch == '=' && i+1 < n && src[i+1] == '>' {
			code[i] = '='
			code[i+1] = '>'
			regexAllowed = true
			exprObjBrace = false
			prevWasDot = false
			lastControlKw = false
			i += 2
			continue
		}

		if ch == '{' {
			braceDepth++
			if lang == LangTS {
				braceIsBlock = append(braceIsBlock, !exprObjBrace)
			}
			code[i] = ch
			regexAllowed = true
			exprObjBrace = false
			prevWasDot = false
			lastControlKw = false
			i++
			continue
		}
		if ch == '}' {
			if len(templateBraceDepths) > 0 && braceDepth == templateBraceDepths[len(templateBraceDepths)-1] {
				templateBraceDepths = templateBraceDepths[:len(templateBraceDepths)-1]
				braceDepth--
				writeMask(i)
				i++
				var enteredInterp bool
				i, enteredInterp = maskTSTemplateChunk(src, i, writeMask, &templateBraceDepths, &braceDepth)
				regexAllowed = enteredInterp
				exprObjBrace = enteredInterp
				prevWasDot = false
				lastControlKw = false
				continue
			}
			if braceDepth > 0 {
				braceDepth--
			}
			isBlock := false
			if lang == LangTS && len(braceIsBlock) > 0 {
				isBlock = braceIsBlock[len(braceIsBlock)-1]
				braceIsBlock = braceIsBlock[:len(braceIsBlock)-1]
			}
			code[i] = ch
			regexAllowed = isBlock
			exprObjBrace = false
			prevWasDot = false
			lastControlKw = false
			i++
			continue
		}

		if ch == '\n' {
			writeMask(i)
			i++
			continue
		}
		if ch == ' ' || ch == '\t' || ch == '\r' {
			code[i] = ch
			i++
			continue
		}
		if lang == LangTS && isJSIdentStart(ch) {
			end := i + 1
			for end < n && isJSIdentPart(src[end]) {
				end++
			}
			word := src[i:end]
			copy(code[i:end], word)
			kw := !prevWasDot && isJSRegexKeyword(word)
			regexAllowed = kw
			exprObjBrace = kw
			lastControlKw = !prevWasDot && (word == "if" || word == "while" || word == "for" || word == "with" || (word == "await" && lastControlKw))
			prevWasDot = false
			i = end
			continue
		}

		code[i] = ch
		if lang == LangTS {
			switch ch {
			case '(':
				parenIsControl = append(parenIsControl, lastControlKw)
				lastControlKw = false
				regexAllowed = true
				exprObjBrace = true
				prevWasDot = false
			case ')':
				isControl := false
				if len(parenIsControl) > 0 {
					isControl = parenIsControl[len(parenIsControl)-1]
					parenIsControl = parenIsControl[:len(parenIsControl)-1]
				}
				lastControlKw = false
				regexAllowed = isControl
				exprObjBrace = false
				prevWasDot = false
			default:
				lastControlKw = false
				regexAllowed = isJSRegexPrecedingPunct(ch)
				exprObjBrace = regexAllowed && ch != ';' && ch != '{'
				prevWasDot = ch == '.'
			}
		}
		i++
	}
}

func maskTSTemplateChunk(src string, i int, writeMask func(int), depths *[]int, braceDepth *int) (int, bool) {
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
			return i + 1, false
		}
		if src[i] == '$' && i+1 < n && src[i+1] == '{' {
			writeMask(i)
			writeMask(i + 1)
			*braceDepth++
			*depths = append(*depths, *braceDepth)
			return i + 2, true
		}
		writeMask(i)
		i++
	}
	return i, false
}

func jsRegexLiteralEnd(src string, start int) int {
	n := len(src)
	if start+1 >= n || src[start] != '/' {
		return start
	}
	if src[start+1] == '/' || src[start+1] == '*' || src[start+1] == '\n' || src[start+1] == '\r' {
		return start
	}
	inClass := false
	for j := start + 1; j < n; j++ {
		ch := src[j]
		if ch == '\n' || ch == '\r' {
			return start
		}
		if ch == '\\' {
			if j+1 >= n || src[j+1] == '\n' || src[j+1] == '\r' {
				return start
			}
			j++
			continue
		}
		if inClass {
			if ch == ']' {
				inClass = false
			}
			continue
		}
		if ch == '[' {
			inClass = true
			continue
		}
		if ch == '/' {
			end := j + 1
			for end < n && ((src[end] >= 'a' && src[end] <= 'z') || (src[end] >= 'A' && src[end] <= 'Z')) {
				end++
			}
			return end
		}
	}
	return start
}

func isJSIdentStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_' || b == '$'
}

func isJSIdentPart(b byte) bool {
	return isIdentChar(b) || b == '$'
}

func isJSRegexKeyword(word string) bool {
	switch word {
	case "return", "case", "throw", "typeof", "void", "delete", "in", "of", "await", "yield":
		return true
	default:
		return false
	}
}

func isJSRegexPrecedingPunct(ch byte) bool {
	switch ch {
	case '(', '[', '{', ',', ';', ':', '=', '!', '&', '|', '?', '+', '-', '*', '%', '^', '~', '<', '>', '/':
		return true
	default:
		return false
	}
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
	tsDeclRE           = regexp.MustCompile(`\b(const|let|var)\s+([A-Za-z_$][A-Za-z0-9_$]*)\s*(?::[^=]+)?=\s*(.*)$`)
	tsReassignRE       = regexp.MustCompile(`^\s*([A-Za-z_$][A-Za-z0-9_$]*)\s*=\s*(?:([^=>].*)|)$`)
	tsControlBlockRE   = regexp.MustCompile(`^(?:else\s+if|if|else|for|while|do|try|catch|finally|switch|with)\b`)
	tsFunctionKwRE     = regexp.MustCompile(`\bfunction\b`)
	tsMethodHeaderRE   = regexp.MustCompile(`^(?:(?:public|private|protected|static|readonly|override|abstract|async|get|set)\s+)*[A-Za-z_$][A-Za-z0-9_$]*\s*(?:<[^>]*>)?\s*\([^)]*\)\s*(?::\s*.+)?$`)
	tsNonMethodStartRE = regexp.MustCompile(`^(?:class|interface|enum|namespace|type|const|let|var|return|throw|new|export|import|case)\b`)
	tsClockExprRE      = regexp.MustCompile(`^\s*(Date|performance)\.now\s*\(\s*\)`)
	tsElapsedExprRE    = regexp.MustCompile(`(?:(Date|performance))\.now\s*\(\s*\)\s*-\s*([A-Za-z_$][A-Za-z0-9_$]*)`)
	tsInlineExpectRE   = regexp.MustCompile(`\bexpect\s*\([^)]*(?:Date|performance)\.now\s*\(\s*\)\s*-.*\)\s*\.\s*toBe(?:Less|Greater)Than(?:OrEqual)?\b`)
	tsExpectVarRE      = regexp.MustCompile(`\bexpect\s*\(\s*([A-Za-z_$][A-Za-z0-9_$]*)\s*\)\s*\.\s*toBe(?:Less|Greater)Than(?:OrEqual)?\b`)
	tsExpectDiffRE     = regexp.MustCompile(`\bexpect\s*\(\s*([A-Za-z_$][A-Za-z0-9_$]*)\s*-\s*([A-Za-z_$][A-Za-z0-9_$]*)\s*\)\s*\.\s*toBe(?:Less|Greater)Than(?:OrEqual)?\b`)
	tsAssertInlineRE   = regexp.MustCompile(`\bassert(?:\.(?:isBelow|isAbove|isAtMost|isAtLeast|ok))?\s*\([^)]*(?:Date|performance)\.now\s*\(\s*\)\s*-`)
	tsAssertVarOpRE    = regexp.MustCompile(`\bassert(?:\.ok)?\s*\(\s*([A-Za-z_$][A-Za-z0-9_$]*)\s*(?:<=|<|>=|>)`)
	tsAssertDiffOpRE   = regexp.MustCompile(`\bassert(?:\.ok)?\s*\(\s*([A-Za-z_$][A-Za-z0-9_$]*)\s*-\s*([A-Za-z_$][A-Za-z0-9_$]*)\s*(?:<=|<|>=|>)`)
	tsAssertVarMethRE  = regexp.MustCompile(`\bassert\.(?:isBelow|isAbove|isAtMost|isAtLeast)\s*\(\s*([A-Za-z_$][A-Za-z0-9_$]*)\b`)
	tsAssertDiffMethRE = regexp.MustCompile(`\bassert\.(?:isBelow|isAbove|isAtMost|isAtLeast)\s*\(\s*([A-Za-z_$][A-Za-z0-9_$]*)\s*-\s*([A-Za-z_$][A-Za-z0-9_$]*)\b`)

	// Python patterns.
	pyClockFuncNames      = []string{"monotonic", "monotonic_ns", "perf_counter", "perf_counter_ns", "time", "time_ns"}
	pyIdentRE             = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	pyDefClassRE          = regexp.MustCompile(`^(\s*)(?:(async\s+def|def)|class)\s+`)
	pyImportTimeRE        = regexp.MustCompile(`^\s*import\s+time(?:\s+as\s+([A-Za-z_][A-Za-z0-9_]*))?\b`)
	pyFromTimeImportRE    = regexp.MustCompile(`^\s*from\s+time\s+import\s+(.+)$`)
	pyTracemallocImportRE = regexp.MustCompile(`^\s*(?:import\s+tracemalloc\b|from\s+tracemalloc\s+import\b)`)
	pyTracemallocCallRE   = regexp.MustCompile(`\btracemalloc\.(?:start|get_traced_memory|take_snapshot)\s*\(`)
	pyAssignRE            = regexp.MustCompile(`^\s*([A-Za-z_][A-Za-z0-9_]*)\s*(?::[^=]+)?=\s*([^=].*)$`)
	pyVarDiffRE           = regexp.MustCompile(`\b([A-Za-z_][A-Za-z0-9_]*)\s*-\s*([A-Za-z_][A-Za-z0-9_]*)\b`)
	pyBoolSplitRE         = regexp.MustCompile(`\b(?:and|or)\b`)
	pyCompareOpRE         = regexp.MustCompile(`<=|>=|<|>`)
	pyBareIdentRE         = regexp.MustCompile(`(?:^|[^.\w])([A-Za-z_]\w*)`)
	pyAssertMethodRE      = regexp.MustCompile(`\bassert(?:Less|Greater)(?:Equal)?\s*\(`)

	// Rust patterns.
	rustCfgTestRE      = regexp.MustCompile(`#\[\s*cfg\s*\(\s*test\s*\)\s*\]`)
	rustTestAttrRE     = regexp.MustCompile(`#\[\s*(?:[A-Za-z0-9_:]+::)?test\b`)
	rustLetRE          = regexp.MustCompile(`\blet\s+(?:mut\s+)?([A-Za-z_][A-Za-z0-9_]*)\s*(?::[^=]+)?=\s*(.*)$`)
	rustAssignRE       = regexp.MustCompile(`^\s*([A-Za-z_][A-Za-z0-9_]*)\s*=\s*(?:([^=].*)|)$`)
	rustElapsedRHSRE   = regexp.MustCompile(`\.elapsed\s*\(\s*\)(?:\s*\.as_(?:secs|millis|micros|nanos|secs_f64|secs_f32)\s*\(\s*\))?`)
	rustInlineAssertRE = regexp.MustCompile(`\bassert!\s*\([^)]*\.elapsed\s*\(\s*\)(?:\s*\.as_(?:secs|millis|micros|nanos|secs_f64|secs_f32)\s*\(\s*\))?\s*(?:<=|<|>=|>)`)
	rustVarAssertRE    = regexp.MustCompile(`\bassert!\s*\(\s*([A-Za-z_][A-Za-z0-9_]*)(?:\s*\.as_(?:secs|millis|micros|nanos|secs_f64|secs_f32)\s*\(\s*\))?\s*(?:<=|<|>=|>)`)

	// Swift patterns.
	swiftDeclRE         = regexp.MustCompile(`\b(?:let|var)\s+([A-Za-z_][A-Za-z0-9_]*)\s*(?::[^=]+)?=\s*(.*)$`)
	swiftAssignRE       = regexp.MustCompile(`^\s*([A-Za-z_][A-Za-z0-9_]*)\s*=\s*(?:([^=].*)|)$`)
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
// until the matching closing parenthesis plus any chained method calls (on the
// same line or continuation lines starting with '.'), returning the joined
// snippet along with the inclusive ending line index and exclusive ending byte
// offset on that line.
func collectBalancedCall(lines []string, startIdx, openIdx int) (snippet string, endLine, endCol int) {
	var b strings.Builder
	depth := 0
	seenOpen := false
	endLine = startIdx
	endCol = openIdx

	appendSlice := func(seg string) {
		for k := range len(seg) {
			ch := seg[k]
			b.WriteByte(ch)
			switch ch {
			case '(':
				depth++
			case ')':
				if depth > 0 {
					depth--
				}
			}
		}
	}

	limitBeforeTopSemi := func(seg string, startDepth int) int {
		d := startDepth
		for k := range len(seg) {
			switch seg[k] {
			case '(':
				d++
			case ')':
				if d > 0 {
					d--
				}
			case ';':
				if d == 0 {
					return k
				}
			}
		}
		return len(seg)
	}

	// Phase 1: balance the initial call `(...)`.
	for i := startIdx; i < len(lines); i++ {
		seg := lines[i]
		start := 0
		if i == startIdx {
			start = openIdx
		} else {
			b.WriteByte(' ')
		}
		closed := false
		for j := start; j < len(seg); j++ {
			ch := seg[j]
			b.WriteByte(ch)
			switch ch {
			case '(':
				depth++
				seenOpen = true
			case ')':
				depth--
				if seenOpen && depth == 0 {
					endLine = i
					rem := seg[j+1:]
					limit := limitBeforeTopSemi(rem, 0)
					appendSlice(rem[:limit])
					endCol = j + 1 + limit
					closed = true
				}
			}
			if closed {
				break
			}
		}
		if closed {
			break
		}
		endLine = i
		endCol = len(seg)
		if !seenOpen || depth <= 0 {
			break
		}
	}

	// Finish balancing across continuation lines, stopping at the exact column
	// where the balanced call or statement boundary ends so trailing statements
	// on the closing line remain outside the recorded span.
	drainOpen := func() {
		for depth > 0 && endLine+1 < len(lines) {
			endLine++
			b.WriteByte(' ')
			seg := lines[endLine]
			limit := limitBeforeTopSemi(seg, depth)
			appendSlice(seg[:limit])
			endCol = limit
		}
	}
	drainOpen()

	// Phase 2: attach continuation method chains on following lines starting with '.'.
	for {
		curTrim := strings.TrimSpace(lines[endLine][:endCol])
		if strings.HasSuffix(curTrim, ";") || (endCol < len(lines[endLine]) && lines[endLine][endCol] == ';') {
			break
		}
		nextIdx := endLine + 1
		for nextIdx < len(lines) && strings.TrimSpace(lines[nextIdx]) == "" {
			nextIdx++
		}
		if nextIdx >= len(lines) || !strings.HasPrefix(strings.TrimSpace(lines[nextIdx]), ".") {
			break
		}
		endLine = nextIdx
		b.WriteByte(' ')
		seg := lines[endLine]
		limit := limitBeforeTopSemi(seg, depth)
		appendSlice(seg[:limit])
		endCol = limit
		drainOpen()
	}

	return b.String(), endLine, endCol
}

type lineEvent struct {
	kind        byte // 0 = text statement, '{' = open brace, '}' = close brace
	text        string
	start       int
	semi        bool
	parenDepth  int
	parenBefore int
	parenAfter  int
}

func splitLineEvents(line string, parenStack *[]int, parenDepth *int) []lineEvent {
	var events []lineEvent
	segStart := 0
	segParenStart := *parenDepth
	flush := func(end int, semi bool) {
		if end > segStart || semi {
			events = append(events, lineEvent{
				text:        line[segStart:end],
				start:       segStart,
				semi:        semi,
				parenBefore: segParenStart,
				parenAfter:  *parenDepth,
			})
		}
		segStart = end + 1
		segParenStart = *parenDepth
	}
	for j := range len(line) {
		switch line[j] {
		case '(':
			*parenDepth++
		case ')':
			if *parenDepth > 0 {
				*parenDepth--
			}
		case '{':
			flush(j, false)
			events = append(events, lineEvent{kind: '{', start: j, parenDepth: *parenDepth})
			*parenStack = append(*parenStack, *parenDepth)
			*parenDepth = 0
			segParenStart = 0
		case '}':
			flush(j, false)
			events = append(events, lineEvent{kind: '}', start: j})
			if n := len(*parenStack); n > 0 {
				*parenDepth = (*parenStack)[n-1]
				*parenStack = (*parenStack)[:n-1]
			} else {
				*parenDepth = 0
			}
			segParenStart = *parenDepth
		case ';':
			if *parenDepth == 0 {
				flush(j, true)
			}
		}
	}
	if segStart < len(line) {
		events = append(events, lineEvent{
			text:        line[segStart:],
			start:       segStart,
			parenBefore: segParenStart,
			parenAfter:  *parenDepth,
		})
	}
	return events
}

func hasClosedFuncSignature(h string) bool {
	idx := tsFunctionKwRE.FindStringIndex(h)
	if idx == nil {
		return false
	}
	after := h[idx[1]:]
	depth := 0
	seenParen := false
	for i := range len(after) {
		switch after[i] {
		case '(':
			depth++
			seenParen = true
		case ')':
			if depth > 0 {
				depth--
			}
		}
	}
	return seenParen && depth == 0
}

func isJSExplicitFuncHeader(header string) bool {
	h := strings.TrimSpace(header)
	if h == "" {
		return false
	}
	if strings.HasSuffix(h, "=>") {
		return true
	}
	if tsControlBlockRE.MatchString(h) {
		return false
	}
	return hasClosedFuncSignature(h)
}

func isJSFuncScopeHeader(header string) bool {
	if isJSExplicitFuncHeader(header) {
		return true
	}
	h := strings.TrimSpace(header)
	if h == "" || tsControlBlockRE.MatchString(h) || tsNonMethodStartRE.MatchString(h) {
		return false
	}
	return tsMethodHeaderRE.MatchString(h)
}

func scanTS(codeLines []string) []Finding {
	const (
		tsAssertMsg  = "wall-clock duration assertion in unit/browser test; assert deterministic state, markers, or cancellation instead"
		tsMeasureMsg = "performance.now() elapsed timing measurement in unit/browser test; move benchmarks out of default CI tests"
	)

	var findings []Finding
	scopes := newScopeStack()
	add := func(line int, rule, msg string) {
		findings = append(findings, Finding{Line: line, Rule: rule, Message: msg})
	}
	flushPerf := func(entries []*varEntry) {
		for _, e := range entries {
			if e != nil && e.kind == varPerfElapsed && !e.reported {
				e.reported = true
				add(e.line, "wall-clock-measure", tsMeasureMsg)
			}
		}
	}

	type braceHeaderEntry struct {
		prefix   string
		preserve bool
	}
	var parenStack []int
	var braceHeaderStack []braceHeaderEntry
	var pendingArrowPops []int
	parenDepth := 0
	pendingHeader := ""
	prevLineHeader := ""
	skipEndLine := -1
	skipEndCol := 0

	pushArrowScope := func(header string, lineNo int) {
		scopes.pushFunc()
		for _, p := range parseJSParams(header) {
			scopes.declare(p, varNone, lineNo)
		}
	}
	popCompletedArrowScopes := func(curParenDepth int) {
		for len(pendingArrowPops) > 0 && curParenDepth <= pendingArrowPops[len(pendingArrowPops)-1] {
			pendingArrowPops = pendingArrowPops[:len(pendingArrowPops)-1]
			flushPerf(scopes.pop())
		}
	}

	checkTSAssertionsAndMeasure := func(lineIdx, lineNo int, seg string, segStart int, assignedPerf bool) {
		callSnippet := seg
		callEndLine, callEndCol := lineIdx, segStart+len(seg)
		if idx := strings.Index(seg, "expect("); idx >= 0 {
			callSnippet, callEndLine, callEndCol = collectBalancedCall(codeLines, lineIdx, segStart+idx)
		} else if idx := strings.Index(seg, "assert"); idx >= 0 {
			if open := strings.IndexByte(seg[idx:], '('); open >= 0 {
				callSnippet, callEndLine, callEndCol = collectBalancedCall(codeLines, lineIdx, segStart+idx)
			}
		}

		reportedAssertion := false
		if tsInlineExpectRE.MatchString(callSnippet) || tsAssertInlineRE.MatchString(callSnippet) {
			add(lineNo, "wall-clock-assertion", tsAssertMsg)
			reportedAssertion = true
		} else if isTSClockDiffAssertion(callSnippet, scopes) {
			add(lineNo, "wall-clock-assertion", tsAssertMsg)
			reportedAssertion = true
		} else if name := matchTSAssertedVar(callSnippet); name != "" {
			if e := scopes.lookup(name); e != nil && (e.kind == varElapsed || e.kind == varPerfElapsed) {
				e.reported = true
				add(lineNo, "wall-clock-assertion", tsAssertMsg)
				reportedAssertion = true
			}
		}
		if reportedAssertion && (callEndLine > skipEndLine || (callEndLine == skipEndLine && callEndCol > skipEndCol)) {
			skipEndLine = callEndLine
			skipEndCol = callEndCol
		}

		// Report direct (non-assigned, non-asserted) `performance.now() - start`
		// or saved perf-clock difference expressions such as
		// `return performance.now() - start` or `console.log(end - start)`,
		// skipping continuation lines inside an already-reported multi-line assertion.
		inReportedAssertion := lineIdx < skipEndLine || (lineIdx == skipEndLine && segStart < skipEndCol)
		if !reportedAssertion && !assignedPerf && !inReportedAssertion {
			if m := tsElapsedExprRE.FindStringSubmatch(seg); m != nil && m[1] == "performance" {
				if e := scopes.lookup(m[2]); e != nil && isClockKind(e.kind) {
					add(lineNo, "wall-clock-measure", tsMeasureMsg)
				}
			} else if hasTSPerfClockDiff(seg, scopes) {
				add(lineNo, "wall-clock-measure", tsMeasureMsg)
			}
		}
	}

	var checkExprArrowBody func(lineIdx, lineNo int, body string, bodyStart int)
	checkExprArrowBody = func(lineIdx, lineNo int, body string, bodyStart int) {
		pos := 0
		for {
			rel := strings.Index(body[pos:], "=>")
			if rel < 0 {
				if pos < len(body) {
					checkTSAssertionsAndMeasure(lineIdx, lineNo, body[pos:], bodyStart+pos, false)
				}
				return
			}
			arrowAt := pos + rel
			prefix := body[pos:arrowAt]
			if strings.TrimSpace(prefix) != "" {
				checkTSAssertionsAndMeasure(lineIdx, lineNo, prefix, bodyStart+pos, false)
			}
			afterStart := arrowAt + 2
			after := body[afterStart:]
			if strings.TrimSpace(after) == "" {
				return
			}
			endRel := jsExprArrowBodyEnd(after)
			pushArrowScope(prefix+"=>", lineNo)
			checkExprArrowBody(lineIdx, lineNo, after[:endRel], bodyStart+afterStart)
			flushPerf(scopes.pop())
			pos = afterStart + endRel
		}
	}

	for i, line := range codeLines {
		lineNo := i + 1
		inPreservedBrace := len(braceHeaderStack) > 0 && braceHeaderStack[len(braceHeaderStack)-1].preserve
		if parenDepth == 0 && !inPreservedBrace && strings.TrimSpace(line) != "" {
			prevLineHeader = pendingHeader
			pendingHeader = ""
		}

		for _, ev := range splitLineEvents(line, &parenStack, &parenDepth) {
			switch ev.kind {
			case '{':
				header := pendingHeader
				if strings.TrimSpace(header) == "" {
					header = prevLineHeader
				}
				isFunc := isJSFuncScopeHeader(pendingHeader) ||
					(strings.TrimSpace(pendingHeader) == "" && isJSExplicitFuncHeader(prevLineHeader))
				preserve := !isFunc && (ev.parenDepth > 0 || (len(braceHeaderStack) > 0 && braceHeaderStack[len(braceHeaderStack)-1].preserve))
				if preserve {
					braceHeaderStack = append(braceHeaderStack, braceHeaderEntry{prefix: pendingHeader, preserve: true})
				} else {
					braceHeaderStack = append(braceHeaderStack, braceHeaderEntry{})
				}
				if isFunc {
					pushArrowScope(header, lineNo)
				} else {
					scopes.push()
					for _, p := range parseJSCatchParam(header) {
						scopes.declare(p, varNone, lineNo)
					}
				}
				pendingHeader = ""
				prevLineHeader = ""
				continue
			case '}':
				flushPerf(scopes.pop())
				if n := len(braceHeaderStack); n > 0 {
					entry := braceHeaderStack[n-1]
					braceHeaderStack = braceHeaderStack[:n-1]
					if entry.preserve {
						pendingHeader = entry.prefix + "{" + pendingHeader + "}"
						prevLineHeader = ""
						continue
					}
				}
				pendingHeader = ""
				prevLineHeader = ""
				continue
			}

			stmt := ev.text
			trimmed := strings.TrimSpace(stmt)
			prevPending := pendingHeader
			if trimmed != "" {
				if pendingHeader == "" {
					pendingHeader = trimmed
				} else {
					pendingHeader += " " + trimmed
				}
			}

			// Track declarations and reassignments (clearing shadowed/replaced origins).
			assignedPerf := false
			if m := tsDeclRE.FindStringSubmatch(stmt); m != nil {
				kw, name, rhs := m[1], m[2], m[3]
				kind := classifyTSRHS(rhs, scopes)
				var evicted *varEntry
				if kw == "var" {
					evicted = scopes.declareFunc(name, kind, lineNo)
				} else {
					evicted = scopes.declare(name, kind, lineNo)
				}
				if evicted != nil {
					flushPerf([]*varEntry{evicted})
				}
				assignedPerf = kind == varPerfElapsed
			} else if m := tsReassignRE.FindStringSubmatch(stmt); m != nil {
				name, rhs := m[1], m[2]
				kind := classifyTSRHS(rhs, scopes)
				if evicted := scopes.assign(name, kind, lineNo); evicted != nil {
					flushPerf([]*varEntry{evicted})
				}
				assignedPerf = kind == varPerfElapsed
			}

			// Handle expression-bodied arrows so their parameters shadow outer
			// bindings across nested arrows and multiline parenthesized bodies.
			if arrowIdx := strings.Index(stmt, "=>"); arrowIdx >= 0 && strings.TrimSpace(stmt[arrowIdx+2:]) != "" {
				checkTSAssertionsAndMeasure(i, lineNo, stmt[:arrowIdx], ev.start, assignedPerf)
				arrowHeader := stmt[:arrowIdx+2]
				if prevPending != "" {
					arrowHeader = prevPending + " " + arrowHeader
				}
				parenAtArrow := advanceParenDepth(ev.parenBefore, stmt[:arrowIdx+2])
				body := stmt[arrowIdx+2:]
				bodyStart := ev.start + arrowIdx + 2
				endRel := jsExprArrowBodyEnd(body)
				pushArrowScope(arrowHeader, lineNo)
				checkExprArrowBody(i, lineNo, body[:endRel], bodyStart)
				if endRel < len(body) {
					flushPerf(scopes.pop())
					checkExprArrowBody(i, lineNo, body[endRel:], bodyStart+endRel)
				} else if ev.parenAfter > parenAtArrow {
					pendingArrowPops = append(pendingArrowPops, parenAtArrow)
				} else {
					flushPerf(scopes.pop())
				}
			} else if strings.TrimSpace(prevPending) == "" && strings.HasSuffix(strings.TrimSpace(prevLineHeader), "=>") && trimmed != "" {
				pushArrowScope(prevLineHeader, lineNo)
				checkExprArrowBody(i, lineNo, stmt, ev.start)
				if ev.parenAfter > ev.parenBefore {
					pendingArrowPops = append(pendingArrowPops, ev.parenBefore)
				} else {
					flushPerf(scopes.pop())
				}
				prevLineHeader = ""
			} else {
				checkTSAssertionsAndMeasure(i, lineNo, stmt, ev.start, assignedPerf)
			}

			if len(braceHeaderStack) == 0 || !braceHeaderStack[len(braceHeaderStack)-1].preserve {
				popCompletedArrowScopes(ev.parenAfter)
			}

			if ev.semi {
				pendingHeader = ""
				prevLineHeader = ""
			}
		}
	}
	flushPerf(scopes.drainAll())
	return findings
}

func advanceParenDepth(depth int, s string) int {
	for i := range len(s) {
		switch s[i] {
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		}
	}
	return depth
}

func jsExprArrowBodyEnd(s string) int {
	depth := 0
	for i := range len(s) {
		switch s[i] {
		case '(', '[':
			depth++
		case ')', ']':
			if depth == 0 {
				return i
			}
			depth--
		case ',':
			if depth == 0 {
				return i
			}
		}
	}
	return len(s)
}

func tsClockDiffKind(a, b string, scopes *scopeStack) varKind {
	e1, e2 := scopes.lookup(a), scopes.lookup(b)
	if e1 == nil || e2 == nil || !isClockKind(e1.kind) || !isClockKind(e2.kind) {
		return varNone
	}
	if e1.kind == varPerfClock || e2.kind == varPerfClock {
		return varPerfElapsed
	}
	return varElapsed
}

// findJSVarDiffs finds every `lhs - rhs` subtraction between two JS/TS
// identifiers (including `$`-prefixed names) without relying on regex `\b`.
func findJSVarDiffs(expr string) [][2]string {
	var out [][2]string
	n := len(expr)
	for i := range n {
		if expr[i] != '-' {
			continue
		}
		if (i > 0 && expr[i-1] == '-') || (i+1 < n && (expr[i+1] == '-' || expr[i+1] == '>' || expr[i+1] == '=')) {
			continue
		}
		lEnd := i
		for lEnd > 0 && (expr[lEnd-1] == ' ' || expr[lEnd-1] == '\t') {
			lEnd--
		}
		lStart := lEnd
		for lStart > 0 && isJSIdentPart(expr[lStart-1]) {
			lStart--
		}
		if lStart == lEnd || !isJSIdentStart(expr[lStart]) {
			continue
		}
		if lStart > 0 && expr[lStart-1] == '.' {
			continue
		}
		rStart := i + 1
		for rStart < n && (expr[rStart] == ' ' || expr[rStart] == '\t') {
			rStart++
		}
		if rStart >= n || !isJSIdentStart(expr[rStart]) {
			continue
		}
		rEnd := rStart + 1
		for rEnd < n && isJSIdentPart(expr[rEnd]) {
			rEnd++
		}
		if rEnd < n && (expr[rEnd] == '(' || expr[rEnd] == '.') {
			continue
		}
		out = append(out, [2]string{expr[lStart:lEnd], expr[rStart:rEnd]})
	}
	return out
}

func classifyTSRHS(rhs string, scopes *scopeStack) varKind {
	if m := tsElapsedExprRE.FindStringSubmatch(rhs); m != nil {
		if e := scopes.lookup(m[2]); e != nil && isClockKind(e.kind) {
			if m[1] == "performance" {
				return varPerfElapsed
			}
			return varElapsed
		}
	}
	for _, pair := range findJSVarDiffs(rhs) {
		if k := tsClockDiffKind(pair[0], pair[1], scopes); k != varNone {
			return k
		}
	}
	if m := tsClockExprRE.FindStringSubmatch(rhs); m != nil {
		if m[1] == "performance" {
			return varPerfClock
		}
		return varClock
	}
	return varNone
}

func isTSClockDiffAssertion(snippet string, scopes *scopeStack) bool {
	for _, re := range []*regexp.Regexp{tsExpectDiffRE, tsAssertDiffOpRE, tsAssertDiffMethRE} {
		if m := re.FindStringSubmatch(snippet); m != nil {
			if tsClockDiffKind(m[1], m[2], scopes) != varNone {
				return true
			}
		}
	}
	return false
}

func hasTSPerfClockDiff(stmt string, scopes *scopeStack) bool {
	for _, pair := range findJSVarDiffs(stmt) {
		if tsClockDiffKind(pair[0], pair[1], scopes) == varPerfElapsed {
			return true
		}
	}
	return false
}

func parseJSParams(header string) []string {
	h := strings.TrimSpace(header)
	if h == "" {
		return nil
	}
	// Arrow function: `[async] ident =>` or `(...params...) [: RetType] =>`.
	if before, ok := strings.CutSuffix(h, "=>"); ok {
		b := strings.TrimSpace(before)
		if b != "" {
			end := len(b)
			start := end
			for start > 0 && isJSIdentPart(b[start-1]) {
				start--
			}
			if start < end && isJSIdentStart(b[start]) {
				cand := b[start:end]
				prev := start - 1
				for prev >= 0 && (b[prev] == ' ' || b[prev] == '\t') {
					prev--
				}
				isUnparenParam := prev < 0 ||
					strings.IndexByte("(,=?[;{}", b[prev]) >= 0 ||
					(b[prev] == ':' && !strings.Contains(b[:prev], ")")) ||
					strings.HasSuffix(b[:prev+1], "async") ||
					strings.HasSuffix(b[:prev+1], "return") ||
					strings.HasSuffix(b[:prev+1], "=>")
				if isUnparenParam {
					return []string{cand}
				}
			}
		}
		if inner := lastBalancedParenGroup(b); inner != "" {
			return extractJSParamNames(inner)
		}
		return nil
	}
	if inner := lastBalancedParenGroup(h); inner != "" {
		return extractJSParamNames(inner)
	}
	return nil
}

func parseJSCatchParam(header string) []string {
	h := strings.TrimSpace(header)
	if !strings.HasPrefix(h, "catch") {
		return nil
	}
	if inner := lastBalancedParenGroup(h); inner != "" {
		return extractJSParamNames(inner)
	}
	return nil
}

func lastBalancedParenGroup(s string) string {
	closeIdx := strings.LastIndexByte(s, ')')
	if closeIdx <= 0 {
		return ""
	}
	depth := 0
	for i := closeIdx; i >= 0; i-- {
		switch s[i] {
		case ')':
			depth++
		case '(':
			depth--
			if depth == 0 {
				return s[i+1 : closeIdx]
			}
		}
	}
	return ""
}

func extractJSParamNames(inner string) []string {
	var params []string
	var walkPattern func(pat string)
	walkPattern = func(pat string) {
		p := strings.TrimSpace(pat)
		if p == "" {
			return
		}
		p = strings.TrimPrefix(p, "...")
		p = strings.TrimSpace(stripTopLevelAfter(p, '=', true))
		p = strings.TrimSpace(stripTopLevelAfter(p, ':', true))
		p = strings.TrimSuffix(p, "?")
		p = strings.TrimSpace(p)
		if strings.HasPrefix(p, "{") && strings.HasSuffix(p, "}") {
			for _, field := range splitTopLevel(p[1:len(p)-1], ',', true) {
				f := strings.TrimSpace(stripTopLevelAfter(strings.TrimSpace(field), '=', true))
				f = strings.TrimPrefix(f, "...")
				if idx := nextTopLevelSep(f, ':', true); idx >= 0 {
					walkPattern(f[idx+1:])
				} else if isJSIdent(f) {
					params = append(params, f)
				}
			}
			return
		}
		if strings.HasPrefix(p, "[") && strings.HasSuffix(p, "]") {
			for _, elem := range splitTopLevel(p[1:len(p)-1], ',', true) {
				walkPattern(elem)
			}
			return
		}
		if isJSIdent(p) {
			params = append(params, p)
		}
	}
	for _, raw := range splitTopLevel(inner, ',', true) {
		walkPattern(raw)
	}
	return params
}

func isJSIdent(s string) bool {
	if s == "" || !isJSIdentStart(s[0]) {
		return false
	}
	for i := 1; i < len(s); i++ {
		if !isJSIdentPart(s[i]) {
			return false
		}
	}
	return true
}

func nextTopLevelSep(s string, sep byte, angleBrackets bool) int {
	depth := 0
	for i := range len(s) {
		switch s[i] {
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			if depth > 0 {
				depth--
			}
		case '<':
			if angleBrackets {
				depth++
			}
		case '>':
			if angleBrackets && depth > 0 {
				depth--
			}
		default:
			if depth == 0 && s[i] == sep {
				return i
			}
		}
	}
	return -1
}

func splitTopLevel(s string, sep byte, angleBrackets bool) []string {
	var parts []string
	for {
		idx := nextTopLevelSep(s, sep, angleBrackets)
		if idx < 0 {
			return append(parts, s)
		}
		parts = append(parts, s[:idx])
		s = s[idx+1:]
	}
}

func stripTopLevelAfter(s string, sep byte, angleBrackets bool) string {
	if idx := nextTopLevelSep(s, sep, angleBrackets); idx >= 0 {
		return s[:idx]
	}
	return s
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

type pyBindKind int

const (
	pyBindNone pyBindKind = iota
	pyBindClockVal
	pyBindElapsedVal
	pyBindTimeMod
	pyBindClockFunc
)

type pyScope struct {
	indent   int
	bindings map[string]pyBindKind
}

func scanPython(codeLines []string) []Finding {
	const pyAssertMsg = "wall-clock duration assertion in a unit test; assert deterministic behavior, markers, or retry counts instead"

	var findings []Finding
	scopes := []pyScope{{indent: -1, bindings: map[string]pyBindKind{"time": pyBindTimeMod}}}

	lookup := func(name string) pyBindKind {
		for _, sc := range slices.Backward(scopes) {
			if k, ok := sc.bindings[name]; ok {
				return k
			}
		}
		return pyBindNone
	}
	setBinding := func(name string, kind pyBindKind) {
		scopes[len(scopes)-1].bindings[name] = kind
	}
	activeAliases := func() (mods, funcs []string) {
		seen := map[string]bool{}
		for _, sc := range slices.Backward(scopes) {
			for name, k := range sc.bindings {
				if seen[name] {
					continue
				}
				seen[name] = true
				switch k {
				case pyBindTimeMod:
					mods = append(mods, name)
				case pyBindClockFunc:
					funcs = append(funcs, name)
				default:
				}
			}
		}
		return mods, funcs
	}

	isClockCall := func(expr string) bool {
		e := strings.TrimSpace(expr)
		mods, funcs := activeAliases()
		for _, mod := range mods {
			for _, fn := range pyClockFuncNames {
				prefix := mod + "." + fn
				if strings.HasPrefix(e, prefix) {
					rest := strings.TrimSpace(e[len(prefix):])
					if strings.HasPrefix(rest, "(") {
						return true
					}
				}
			}
		}
		for _, fn := range funcs {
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
		mods, funcs := activeAliases()
		for _, mod := range mods {
			for _, fn := range pyClockFuncNames {
				if varName := extractSubtractedVar(expr, mod+"."+fn); varName != "" {
					return true, varName
				}
			}
		}
		for _, fn := range funcs {
			if varName := extractSubtractedVar(expr, fn); varName != "" {
				return true, varName
			}
		}
		return false, ""
	}

	processPyStmt := func(rawStmt string, lineIdx, lineNo int, allowMultiline bool) {
		trimmed := strings.TrimSpace(rawStmt)
		if trimmed == "" {
			return
		}
		if m := pyImportTimeRE.FindStringSubmatch(rawStmt); m != nil {
			alias := "time"
			if m[1] != "" {
				alias = m[1]
			}
			setBinding(alias, pyBindTimeMod)
			return
		}
		if m := pyFromTimeImportRE.FindStringSubmatch(rawStmt); m != nil {
			for part := range strings.SplitSeq(m[1], ",") {
				fields := strings.Fields(strings.TrimSpace(part))
				if len(fields) == 0 {
					continue
				}
				orig := fields[0]
				if !slices.Contains(pyClockFuncNames, orig) {
					continue
				}
				alias := orig
				if len(fields) == 3 && fields[1] == "as" {
					alias = fields[2]
				}
				setBinding(alias, pyBindClockFunc)
			}
			return
		}

		if pyTracemallocImportRE.MatchString(rawStmt) || pyTracemallocCallRE.MatchString(rawStmt) {
			findings = append(findings, Finding{
				Line:    lineNo,
				Rule:    "memory-probe",
				Message: "tracemalloc probes process-global memory in a unit test; use weakref/gc or a dedicated benchmark instead",
			})
			return
		}

		if m := pyAssignRE.FindStringSubmatch(rawStmt); m != nil {
			name, rhs := m[1], m[2]
			if ok, base := containsClockDelta(rhs); ok && lookup(base) == pyBindClockVal {
				setBinding(name, pyBindElapsedVal)
			} else if isPyClockVarDiff(rhs, lookup) {
				setBinding(name, pyBindElapsedVal)
			} else if isClockCall(rhs) {
				setBinding(name, pyBindClockVal)
			} else {
				setBinding(name, pyBindNone)
			}
			return
		}

		// Gather multi-line assert / assertLess / assertGreater calls.
		stmt := rawStmt
		if allowMultiline && (strings.HasPrefix(trimmed, "assert") || strings.Contains(trimmed, "assertLess") || strings.Contains(trimmed, "assertGreater")) {
			if open := strings.IndexByte(rawStmt, '('); open >= 0 && !parensBalanced(rawStmt[open:]) {
				stmt, _, _ = collectBalancedCall(codeLines, lineIdx, 0)
			}
		}

		if strings.HasPrefix(trimmed, "assert") || strings.Contains(stmt, "assertLess") || strings.Contains(stmt, "assertGreater") {
			reported := false
			if strings.HasPrefix(trimmed, "assert") {
				assertExpr := strings.TrimPrefix(strings.TrimSpace(stmt), "assert")
				// Drop optional trailing assertion message after a top-level comma.
				if condParts := splitTopLevel(assertExpr, ',', false); len(condParts) > 0 {
					assertExpr = condParts[0]
				}
				if ok, _ := containsClockDelta(assertExpr); ok || isPyClockVarDiff(assertExpr, lookup) {
					reported = true
				} else {
					for _, clause := range pyBoolSplitRE.Split(assertExpr, -1) {
						if pyCompareOpRE.MatchString(clause) && pyExprHasElapsed(clause, lookup) {
							reported = true
							break
						}
					}
				}
			}
			if !reported {
				if rawArgs, ok := pyAssertMethodArgs(stmt); ok {
					args := splitTopLevel(rawArgs, ',', false)
					for _, arg := range args[:min(2, len(args))] {
						if ok, _ := containsClockDelta(arg); ok || isPyClockVarDiff(arg, lookup) || pyExprHasElapsed(arg, lookup) {
							reported = true
							break
						}
					}
				}
			}
			if reported {
				findings = append(findings, Finding{
					Line:    lineNo,
					Rule:    "wall-clock-assertion",
					Message: pyAssertMsg,
				})
			}
		}
	}

	skipUntilLine := -1
	for i, line := range codeLines {
		if i <= skipUntilLine {
			continue
		}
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
		if m := pyDefClassRE.FindStringSubmatch(line); m != nil {
			bindings := map[string]pyBindKind{}
			headerEnd, colonCol, foundColon := findPythonHeaderColon(codeLines, i)
			if open := strings.IndexByte(line, '('); open >= 0 && (!foundColon || headerEnd > i || open < colonCol) {
				sig, _, _ := collectBalancedCall(codeLines, i, open)
				if m[2] != "" {
					for _, param := range parsePythonParams(sig) {
						bindings[param] = pyBindNone
					}
				}
			}
			scopes = append(scopes, pyScope{indent: indent, bindings: bindings})
			if !foundColon {
				continue
			}
			skipUntilLine = headerEnd
			inlineSuite := strings.TrimSpace(codeLines[headerEnd][colonCol+1:])
			if inlineSuite != "" {
				// Inline one-line suite (e.g. `class Marker: pass` or `def f(): return x`):
				// scan its statements in the child scope and pop it immediately so it
				// does not leak onto sibling lines.
				for _, part := range splitTopLevel(inlineSuite, ';', false) {
					processPyStmt(part, headerEnd, headerEnd+1, false)
				}
				scopes = scopes[:len(scopes)-1]
			}
			continue
		}

		processPyStmt(line, i, lineNo, true)
	}
	return findings
}

func findPythonHeaderColon(codeLines []string, startIdx int) (lineIdx, col int, found bool) {
	depth := 0
	for i := startIdx; i < len(codeLines); i++ {
		line := codeLines[i]
		for j := range len(line) {
			switch line[j] {
			case '(', '[', '{':
				depth++
			case ')', ']', '}':
				if depth > 0 {
					depth--
				}
			case ':':
				if depth == 0 {
					return i, j, true
				}
			}
		}
	}
	return startIdx, -1, false
}

func pyAssertMethodArgs(stmt string) (string, bool) {
	loc := pyAssertMethodRE.FindStringIndex(stmt)
	if loc == nil {
		return "", false
	}
	open := loc[1] - 1
	depth := 0
	for i := open; i < len(stmt); i++ {
		switch stmt[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return stmt[open+1 : i], true
			}
		}
	}
	return "", false
}

func pyExprHasElapsed(expr string, lookup func(string) pyBindKind) bool {
	return slices.ContainsFunc(pyBareIdentRE.FindAllStringSubmatch(expr, -1), func(m []string) bool {
		return lookup(m[1]) == pyBindElapsedVal
	})
}

func isPyClockVarDiff(expr string, lookup func(string) pyBindKind) bool {
	for _, m := range pyVarDiffRE.FindAllStringSubmatch(expr, -1) {
		if lookup(m[1]) == pyBindClockVal && lookup(m[2]) == pyBindClockVal {
			return true
		}
	}
	return false
}

// parsePythonParams extracts local parameter names from a balanced `( ... )`
// Python function signature, ignoring type annotations and default values.
func parsePythonParams(sig string) []string {
	if len(sig) < 2 || sig[0] != '(' {
		return nil
	}
	depth := 0
	closeIdx := -1
	for i := range len(sig) {
		switch sig[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				closeIdx = i
			}
		}
		if closeIdx >= 0 {
			break
		}
	}
	if closeIdx <= 1 {
		return nil
	}
	var params []string
	for _, raw := range splitTopLevel(sig[1:closeIdx], ',', false) {
		part := strings.TrimSpace(raw)
		if part == "" || part == "/" || part == "*" {
			continue
		}
		part = strings.TrimLeft(part, "*")
		part = stripTopLevelAfter(part, ':', false)
		part = stripTopLevelAfter(part, '=', false)
		part = strings.TrimSpace(part)
		if pyIdentRE.MatchString(part) {
			params = append(params, part)
		}
	}
	return params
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
	const rustAssertMsg = "wall-clock Instant::elapsed() assertion in a Rust test; assert deterministic state, markers, or injected deadlines instead"

	type rustBlockInit struct {
		name        string
		isLet       bool
		line        int
		blockDepth  int
		tailElapsed bool
	}

	var findings []Finding
	scopes := newScopeStack()
	braceDepth := 0
	pendingTestAttr := false
	// Stack of brace depths at which a #[cfg(test)] or #[test] block entered.
	var testBlockDepths []int
	var pendingInit rustBlockInit
	var hasPendingInit bool
	blockInits := make([]rustBlockInit, 0)
	var parenStack []int
	parenDepth := 0
	pendingHeader := ""

	inTestContext := func() bool {
		return inTestsDir || len(testBlockDepths) > 0
	}
	bind := func(name string, isLet bool, kind varKind, line int) {
		if isLet {
			scopes.declare(name, kind, line)
		} else {
			scopes.assign(name, kind, line)
		}
	}
	isRustElapsedExpr := func(expr string) bool {
		if rustElapsedRHSRE.MatchString(expr) {
			return true
		}
		trimmed := strings.TrimSpace(expr)
		if trimmed != "" {
			if e := scopes.lookup(trimmed); e != nil && e.kind == varElapsed {
				return true
			}
		}
		return false
	}

	for i, line := range codeLines {
		lineNo := i + 1
		if parenDepth == 0 && strings.TrimSpace(line) != "" {
			if !strings.HasSuffix(strings.TrimSpace(pendingHeader), "->") && !strings.HasSuffix(strings.TrimSpace(pendingHeader), "where") {
				pendingHeader = ""
			}
		}
		for _, ev := range splitLineEvents(line, &parenStack, &parenDepth) {
			switch ev.kind {
			case '{':
				braceDepth++
				scopes.push()
				for _, p := range parseRustParams(pendingHeader) {
					scopes.declare(p, varNone, lineNo)
				}
				pendingHeader = ""
				if pendingTestAttr {
					testBlockDepths = append(testBlockDepths, braceDepth)
					pendingTestAttr = false
				}
				if hasPendingInit {
					pendingInit.blockDepth = braceDepth
					blockInits = append(blockInits, pendingInit)
					hasPendingInit = false
				}
				continue
			case '}':
				closingDepth := braceDepth
				if braceDepth > 0 {
					braceDepth--
				}
				scopes.pop()
				pendingHeader = ""
				for len(testBlockDepths) > 0 && braceDepth < testBlockDepths[len(testBlockDepths)-1] {
					testBlockDepths = testBlockDepths[:len(testBlockDepths)-1]
				}
				if len(blockInits) > 0 && blockInits[len(blockInits)-1].blockDepth == closingDepth {
					bi := blockInits[len(blockInits)-1]
					blockInits = blockInits[:len(blockInits)-1]
					kind := varNone
					if bi.tailElapsed {
						kind = varElapsed
					}
					bind(bi.name, bi.isLet, kind, bi.line)
				}
				continue
			}

			stmt := ev.text
			if trimmed := strings.TrimSpace(stmt); trimmed != "" {
				if pendingHeader == "" {
					pendingHeader = trimmed
				} else {
					pendingHeader += " " + trimmed
				}
			}
			if rustCfgTestRE.MatchString(stmt) || rustTestAttrRE.MatchString(stmt) {
				pendingTestAttr = true
			}

			if inTestContext() {
				var name, rhs string
				isLet := false
				if m := rustLetRE.FindStringSubmatch(stmt); m != nil {
					name, rhs, isLet = m[1], m[2], true
				} else if m := rustAssignRE.FindStringSubmatch(stmt); m != nil {
					name, rhs = m[1], m[2]
				}
				if name != "" {
					if strings.TrimSpace(rhs) == "" && !ev.semi {
						// Initializer continues into a block expression on `{`.
						pendingInit = rustBlockInit{name: name, isLet: isLet, line: lineNo}
						hasPendingInit = true
					} else {
						hasPendingInit = false
						kind := varNone
						if isRustElapsedExpr(rhs) {
							kind = varElapsed
						}
						bind(name, isLet, kind, lineNo)
					}
				} else if strings.TrimSpace(stmt) != "" {
					hasPendingInit = false
					if len(blockInits) > 0 && blockInits[len(blockInits)-1].blockDepth == braceDepth {
						blockInits[len(blockInits)-1].tailElapsed = !ev.semi && isRustElapsedExpr(stmt)
					}
				}

				if idx := strings.Index(stmt, "assert!"); idx >= 0 {
					if open := strings.IndexByte(stmt[idx:], '('); open >= 0 {
						callSnippet, _, _ := collectBalancedCall(codeLines, i, ev.start+idx)
						reported := rustInlineAssertRE.MatchString(callSnippet)
						if !reported {
							if m := rustVarAssertRE.FindStringSubmatch(callSnippet); m != nil {
								if e := scopes.lookup(m[1]); e != nil && e.kind == varElapsed {
									reported = true
								}
							}
						}
						if reported {
							findings = append(findings, Finding{
								Line:    lineNo,
								Rule:    "wall-clock-assertion",
								Message: rustAssertMsg,
							})
						}
					}
				}
			}

			if ev.semi {
				// A `#[cfg(test)] mod tests;` declaration ends without a block.
				pendingTestAttr = false
				hasPendingInit = false
				pendingHeader = ""
				if len(blockInits) > 0 && blockInits[len(blockInits)-1].blockDepth == braceDepth {
					blockInits[len(blockInits)-1].tailElapsed = false
				}
			}
		}
	}
	return findings
}

func parseRustParams(header string) []string {
	h := strings.TrimSpace(header)
	if h == "" {
		return nil
	}
	var rawParams string
	if idx := strings.Index(h, "fn "); idx >= 0 {
		rawParams = lastBalancedParenGroup(h[idx:])
	} else if closeBar := strings.LastIndexByte(h, '|'); closeBar > 0 {
		if openBar := strings.LastIndexByte(h[:closeBar], '|'); openBar >= 0 {
			rawParams = h[openBar+1 : closeBar]
		}
	}
	if rawParams == "" {
		return nil
	}
	var params []string
	for _, raw := range splitTopLevel(rawParams, ',', true) {
		part := strings.TrimSpace(stripTopLevelAfter(strings.TrimSpace(raw), ':', true))
		part = strings.TrimLeft(part, "&")
		part = strings.TrimSpace(part)
		for _, kw := range []string{"mut ", "ref "} {
			part = strings.TrimPrefix(part, kw)
			part = strings.TrimSpace(part)
		}
		if pyIdentRE.MatchString(part) && part != "self" && part != "_" {
			params = append(params, part)
		}
	}
	return params
}

func scanSwift(codeLines []string) []Finding {
	const swiftAssertMsg = "wall-clock duration assertion in a Swift unit test; assert deterministic state or errors instead"

	var findings []Finding
	scopes := newScopeStack()
	var parenStack []int
	parenDepth := 0
	pendingHeader := ""
	justOpened := false

	for i, line := range codeLines {
		lineNo := i + 1
		if parenDepth == 0 && strings.TrimSpace(line) != "" {
			pendingHeader = ""
		}
		for _, ev := range splitLineEvents(line, &parenStack, &parenDepth) {
			switch ev.kind {
			case '{':
				scopes.push()
				for _, p := range parseSwiftParams(pendingHeader) {
					scopes.declare(p, varNone, lineNo)
				}
				pendingHeader = ""
				justOpened = true
				continue
			case '}':
				scopes.pop()
				pendingHeader = ""
				justOpened = false
				continue
			}

			stmt := ev.text
			trimmed := strings.TrimSpace(stmt)
			if trimmed != "" {
				if justOpened {
					if params, rest, ok := splitSwiftClosureParams(trimmed); ok {
						for _, p := range params {
							scopes.declare(p, varNone, lineNo)
						}
						stmt = rest
						trimmed = strings.TrimSpace(stmt)
					}
					justOpened = false
				}
				if trimmed != "" {
					if pendingHeader == "" {
						pendingHeader = trimmed
					} else {
						pendingHeader += " " + trimmed
					}
				}
			}
			if m := swiftDeclRE.FindStringSubmatch(stmt); m != nil {
				scopes.declare(m[1], classifySwiftRHS(m[2]), lineNo)
			} else if m := swiftAssignRE.FindStringSubmatch(stmt); m != nil {
				scopes.assign(m[1], classifySwiftRHS(m[2]), lineNo)
			}

			if swiftClockMeasureRE.MatchString(stmt) {
				findings = append(findings, Finding{
					Line:    lineNo,
					Rule:    "wall-clock-measure",
					Message: "ContinuousClock/SuspendingClock measure in a Swift unit test; move timing measurements out of unit tests",
				})
				continue
			}

			snippet := stmt
			if idx := strings.Index(stmt, "#expect("); idx >= 0 {
				snippet, _, _ = collectBalancedCall(codeLines, i, ev.start+idx)
			} else if idx := strings.Index(stmt, "XCTAssert"); idx >= 0 {
				if open := strings.IndexByte(stmt[idx:], '('); open >= 0 {
					snippet, _, _ = collectBalancedCall(codeLines, i, ev.start+idx)
				}
			}
			reported := swiftClockExpectRE.MatchString(snippet)
			if !reported {
				if m := swiftVarExpectRE.FindStringSubmatch(snippet); m != nil {
					if e := scopes.lookup(m[1]); e != nil && e.kind == varElapsed {
						reported = true
					}
				}
			}
			if reported {
				findings = append(findings, Finding{
					Line:    lineNo,
					Rule:    "wall-clock-assertion",
					Message: swiftAssertMsg,
				})
			}
			if ev.semi {
				pendingHeader = ""
			}
		}
	}
	return findings
}

func parseSwiftParams(header string) []string {
	h := strings.TrimSpace(header)
	if !strings.Contains(h, "func ") && !strings.Contains(h, "init(") && !strings.Contains(h, "init?(") {
		return nil
	}
	inner := lastBalancedParenGroup(h)
	if inner == "" {
		return nil
	}
	var params []string
	for _, raw := range splitTopLevel(inner, ',', true) {
		head := strings.TrimSpace(stripTopLevelAfter(strings.TrimSpace(raw), ':', true))
		fields := strings.Fields(head)
		if len(fields) == 0 {
			continue
		}
		name := fields[len(fields)-1]
		if pyIdentRE.MatchString(name) && name != "_" {
			params = append(params, name)
		}
	}
	return params
}

func splitSwiftClosureParams(stmt string) (params []string, rest string, ok bool) {
	before, after, found := strings.Cut(stmt, " in")
	if !found {
		return nil, "", false
	}
	if after != "" && after[0] != ' ' && after[0] != '\t' && after[0] != ';' {
		return nil, "", false
	}
	b := strings.TrimSpace(before)
	if strings.HasPrefix(b, "[") {
		// Skip capture list `[weak self]` if present.
		if end := strings.IndexByte(b, ']'); end >= 0 {
			b = strings.TrimSpace(b[end+1:])
		}
	}
	if strings.HasPrefix(b, "(") && strings.HasSuffix(b, ")") {
		b = b[1 : len(b)-1]
	}
	if b == "" {
		return nil, "", false
	}
	for _, raw := range splitTopLevel(b, ',', true) {
		p := strings.TrimSpace(stripTopLevelAfter(strings.TrimSpace(raw), ':', true))
		if p == "_" {
			continue
		}
		if !pyIdentRE.MatchString(p) {
			return nil, "", false
		}
		params = append(params, p)
	}
	if len(params) == 0 {
		return nil, "", false
	}
	return params, after, true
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
