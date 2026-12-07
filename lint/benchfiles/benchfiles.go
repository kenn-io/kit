// Package benchfiles scans non-Go test files (TypeScript/JavaScript, Python,
// Rust, and Swift) for smuggled benchmarks, wall-clock duration assertions,
// and process-global memory probes using embedded tree-sitter grammars.
//
// Suppress a verified exception on the offending line or the line immediately
// above it with a reason:
//
//	// kennlint:ignore benchtest: <reason>
//	# kennlint:ignore benchtest: <reason>
package benchfiles

import (
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/odvcencio/gotreesitter"
	tsjs "github.com/odvcencio/gotreesitter/grammars/javascript"
	tspy "github.com/odvcencio/gotreesitter/grammars/python"
	tsrs "github.com/odvcencio/gotreesitter/grammars/rust"
	tsswift "github.com/odvcencio/gotreesitter/grammars/swift"
	tstsx "github.com/odvcencio/gotreesitter/grammars/tsx"
	tsts "github.com/odvcencio/gotreesitter/grammars/typescript"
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

func isStandaloneBenchJS(path string) bool {
	slash := strings.ToLower(filepath.ToSlash(path))
	base := filepath.Base(slash)
	return strings.Contains(slash, "/profiling/") ||
		strings.Contains(base, "-bench.") ||
		strings.Contains(base, ".bench.")
}

func grammarFor(path string, lang Language) *gotreesitter.Language {
	switch lang {
	case LangTS:
		lower := strings.ToLower(path)
		switch {
		case strings.HasSuffix(lower, ".tsx"), strings.HasSuffix(lower, ".jsx"):
			return tstsx.Language()
		case strings.HasSuffix(lower, ".js"), strings.HasSuffix(lower, ".mjs"), strings.HasSuffix(lower, ".cjs"):
			return tsjs.Language()
		default:
			return tsts.Language()
		}
	case LangPython:
		return tspy.Language()
	case LangRust:
		return tsrs.Language()
	case LangSwift:
		return tsswift.Language()
	case LangNone:
		return nil
	default:
		return nil
	}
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
	tsLang := grammarFor(path, lang)
	if tsLang == nil {
		return nil
	}
	parser := gotreesitter.NewParser(tsLang)
	tree, err := parser.Parse(src)
	if err != nil || tree == nil {
		return nil
	}
	defer tree.Release()
	root := tree.RootNode()
	if root == nil {
		return nil
	}

	suppressed := collectSuppressedLines(root, tsLang, src, lang)
	var raw []Finding
	switch lang {
	case LangTS:
		raw = scanTSAST(root, tsLang, src)
	case LangPython:
		raw = scanPythonAST(root, tsLang, src)
	case LangRust:
		inTestsDir := strings.Contains("/"+filepath.ToSlash(path), "/tests/")
		raw = scanRustAST(root, tsLang, src, inTestsDir)
	case LangSwift:
		raw = scanSwiftAST(root, tsLang, src)
	case LangNone:
		return nil
	}

	out := make([]Finding, 0, len(raw))
	for _, f := range raw {
		if !suppressed[f.Line] {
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

var (
	ignoreSlashRE = regexp.MustCompile(`//\s*kennlint:ignore\s+benchtest\s*:\s*\S`)
	ignoreBlockRE = regexp.MustCompile(`/\*[\s\S]*?kennlint:ignore\s+benchtest\s*:\s*\S`)
	ignoreHashRE  = regexp.MustCompile(`#\s*kennlint:ignore\s+benchtest\s*:\s*\S`)
)

func collectSuppressedLines(root *gotreesitter.Node, tsLang *gotreesitter.Language, src []byte, lang Language) map[int]bool {
	suppressed := map[int]bool{}
	var walk func(n *gotreesitter.Node)
	walk = func(n *gotreesitter.Node) {
		if n == nil {
			return
		}
		typ := n.Type(tsLang)
		if typ == "comment" || typ == "line_comment" || typ == "block_comment" || typ == "multiline_comment" {
			text := n.Text(src)
			var matched bool
			if lang == LangPython {
				matched = ignoreHashRE.MatchString(text)
			} else {
				matched = ignoreSlashRE.MatchString(text) || ignoreBlockRE.MatchString(text)
			}
			if matched {
				endLine := int(n.EndPoint().Row) + 1
				suppressed[endLine] = true
				suppressed[endLine+1] = true
			}
			return
		}
		for i := range n.ChildCount() {
			walk(n.Child(i))
		}
	}
	walk(root)
	return suppressed
}

func nodeLine(n *gotreesitter.Node) int {
	return int(n.StartPoint().Row) + 1
}

func isComparisonOp(op string) bool {
	return op == "<" || op == "<=" || op == ">" || op == ">="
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
	s.frames = append(s.frames, scopeFrame{vars: map[string]*varEntry{}})
}

func (s *scopeStack) pushFunc() {
	s.frames = append(s.frames, scopeFrame{vars: map[string]*varEntry{}, isFunc: true})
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
	for _, f := range slices.Backward(s.frames) {
		unreported = append(unreported, unreportedPerf(f.vars)...)
	}
	return unreported
}

func (s *scopeStack) setInFrame(idx int, name string, kind varKind, line int) *varEntry {
	prev := s.frames[idx].vars[name]
	var evicted *varEntry
	if prev != nil && prev.kind == varPerfElapsed && !prev.reported {
		evicted = prev
	}
	s.frames[idx].vars[name] = &varEntry{kind: kind, line: line}
	return evicted
}

func (s *scopeStack) declare(name string, kind varKind, line int) *varEntry {
	return s.setInFrame(len(s.frames)-1, name, kind, line)
}

func (s *scopeStack) declareFunc(name string, kind varKind, line int) *varEntry {
	for i, f := range slices.Backward(s.frames) {
		if f.isFunc {
			return s.setInFrame(i, name, kind, line)
		}
	}
	return s.setInFrame(0, name, kind, line)
}

func (s *scopeStack) assign(name string, kind varKind, line int) *varEntry {
	for i, f := range slices.Backward(s.frames) {
		if _, ok := f.vars[name]; ok {
			return s.setInFrame(i, name, kind, line)
		}
		if f.isFunc {
			return s.setInFrame(i, name, kind, line)
		}
	}
	return s.setInFrame(len(s.frames)-1, name, kind, line)
}

func (s *scopeStack) clone() *scopeStack {
	frames := make([]scopeFrame, len(s.frames))
	for i, f := range s.frames {
		vars := make(map[string]*varEntry, len(f.vars))
		maps.Copy(vars, f.vars)
		frames[i] = scopeFrame{vars: vars, isFunc: f.isFunc}
	}
	return &scopeStack{frames: frames}
}

func mergeScopeBranches(base *scopeStack, branches []*scopeStack) (*scopeStack, []*varEntry) {
	if len(branches) == 0 {
		return base.clone(), nil
	}
	merged := &scopeStack{frames: make([]scopeFrame, len(base.frames))}
	var evicted []*varEntry
	for i := range base.frames {
		out := map[string]*varEntry{}
		names := map[string]bool{}
		for _, br := range branches {
			if i < len(br.frames) {
				for k := range br.frames[i].vars {
					names[k] = true
				}
			}
		}
		for name := range names {
			var best *varEntry
			for _, br := range branches {
				if i >= len(br.frames) {
					continue
				}
				e := br.frames[i].vars[name]
				if e == nil {
					continue
				}
				if best == nil || e.kind > best.kind || (e.kind == best.kind && e.line < best.line) {
					best = e
				}
			}
			if best != nil {
				out[name] = best
			}
		}
		for name, prev := range base.frames[i].vars {
			if prev != nil && prev.kind == varPerfElapsed && !prev.reported && out[name] != prev {
				evicted = append(evicted, prev)
			}
		}
		merged.frames[i] = scopeFrame{vars: out, isFunc: base.frames[i].isFunc}
	}
	return merged, evicted
}

func (s *scopeStack) lookup(name string) *varEntry {
	for _, f := range slices.Backward(s.frames) {
		if e, ok := f.vars[name]; ok {
			return e
		}
	}
	return nil
}

// --- TypeScript / TSX / JavaScript ---

func scanTSAST(root *gotreesitter.Node, lang *gotreesitter.Language, src []byte) []Finding {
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

	unwrapParen := func(n *gotreesitter.Node) *gotreesitter.Node {
		for n != nil && n.Type(lang) == "parenthesized_expression" && n.NamedChildCount() > 0 {
			n = n.NamedChild(0)
		}
		return n
	}

	tsClockCallKind := func(n *gotreesitter.Node) varKind {
		n = unwrapParen(n)
		if n == nil || n.Type(lang) != "call_expression" {
			return varNone
		}
		fn := unwrapParen(n.ChildByFieldName("function", lang))
		if fn == nil || fn.Type(lang) != "member_expression" {
			return varNone
		}
		obj := fn.ChildByFieldName("object", lang)
		prop := fn.ChildByFieldName("property", lang)
		if obj == nil || prop == nil || prop.Text(src) != "now" {
			return varNone
		}
		switch obj.Text(src) {
		case "performance":
			return varPerfClock
		case "Date":
			return varClock
		default:
			return varNone
		}
	}

	tsSubKind := func(n *gotreesitter.Node) varKind {
		n = unwrapParen(n)
		if n == nil || n.Type(lang) != "binary_expression" {
			return varNone
		}
		op := n.ChildByFieldName("operator", lang)
		if op == nil || op.Text(src) != "-" {
			return varNone
		}
		left := unwrapParen(n.ChildByFieldName("left", lang))
		right := unwrapParen(n.ChildByFieldName("right", lang))
		if left == nil || right == nil {
			return varNone
		}
		if ck := tsClockCallKind(left); ck != varNone {
			if right.Type(lang) == "identifier" {
				if e := scopes.lookup(right.Text(src)); e != nil && isClockKind(e.kind) {
					if ck == varPerfClock || e.kind == varPerfClock {
						return varPerfElapsed
					}
					return varElapsed
				}
			}
			// Direct `Date.now() - expr` or `performance.now() - expr` inside an assertion
			// is checked separately; unassigned RHS requires a tracked clock variable.
			return varNone
		}
		if left.Type(lang) == "identifier" && right.Type(lang) == "identifier" {
			e1 := scopes.lookup(left.Text(src))
			e2 := scopes.lookup(right.Text(src))
			if e1 != nil && e2 != nil && isClockKind(e1.kind) && isClockKind(e2.kind) {
				if e1.kind == varPerfClock || e2.kind == varPerfClock {
					return varPerfElapsed
				}
				return varElapsed
			}
		}
		return varNone
	}

	tsInlineClockDelta := func(n *gotreesitter.Node) bool {
		n = unwrapParen(n)
		if n == nil {
			return false
		}
		if n.Type(lang) == "binary_expression" {
			op := n.ChildByFieldName("operator", lang)
			if op != nil && op.Text(src) == "-" {
				left := unwrapParen(n.ChildByFieldName("left", lang))
				if tsClockCallKind(left) != varNone {
					return true
				}
			}
		}
		return tsSubKind(n) != varNone
	}

	classifyTSRHS := func(n *gotreesitter.Node) varKind {
		n = unwrapParen(n)
		if n == nil {
			return varNone
		}
		if k := tsClockCallKind(n); k != varNone {
			return k
		}
		if k := tsSubKind(n); k != varNone {
			return k
		}
		return varNone
	}

	var tsAssertedElapsed func(n *gotreesitter.Node) bool
	tsAssertedElapsed = func(n *gotreesitter.Node) bool {
		n = unwrapParen(n)
		if n == nil {
			return false
		}
		if tsInlineClockDelta(n) {
			return true
		}
		switch n.Type(lang) {
		case "identifier":
			if e := scopes.lookup(n.Text(src)); e != nil && (e.kind == varElapsed || e.kind == varPerfElapsed) {
				e.reported = true
				return true
			}
		case "unary_expression":
			op := n.ChildByFieldName("operator", lang)
			if op != nil && (op.Text(src) == "+" || op.Text(src) == "-") {
				return tsAssertedElapsed(n.ChildByFieldName("argument", lang))
			}
		case "binary_expression":
			op := n.ChildByFieldName("operator", lang)
			if op != nil {
				switch op.Text(src) {
				case "+", "-", "*", "/", "%", "**":
					leftHit := tsAssertedElapsed(n.ChildByFieldName("left", lang))
					rightHit := tsAssertedElapsed(n.ChildByFieldName("right", lang))
					return leftHit || rightHit
				}
			}
		}
		return false
	}

	condDepth := 0
	flushEvicted := func(evicted *varEntry) {
		if evicted != nil && condDepth == 0 {
			flushPerf([]*varEntry{evicted})
		}
	}

	declareTS := func(isVar bool) func(string, int) {
		return func(name string, line int) {
			if isVar {
				flushEvicted(scopes.declareFunc(name, varNone, line))
			} else {
				flushEvicted(scopes.declare(name, varNone, line))
			}
		}
	}
	assignTS := func(name string, line int) {
		flushEvicted(scopes.assign(name, varNone, line))
	}

	var bindTSPattern func(n *gotreesitter.Node, line int, bind func(string, int))
	bindTSPattern = func(n *gotreesitter.Node, line int, bind func(string, int)) {
		if n == nil {
			return
		}
		switch n.Type(lang) {
		case "identifier", "shorthand_property_identifier_pattern":
			bind(n.Text(src), line)
		case "required_parameter", "optional_parameter":
			bindTSPattern(n.ChildByFieldName("pattern", lang), line, bind)
		case "assignment_pattern":
			bindTSPattern(n.ChildByFieldName("left", lang), line, bind)
		case "pair_pattern":
			bindTSPattern(n.ChildByFieldName("value", lang), line, bind)
		case "rest_pattern", "array_pattern", "object_pattern", "formal_parameters":
			for i := range n.NamedChildCount() {
				bindTSPattern(n.NamedChild(i), line, bind)
			}
		default:
		}
	}

	isTSExpectCmpMethod := func(name string) bool {
		switch name {
		case "toBeLessThan", "toBeLessThanOrEqual", "toBeGreaterThan", "toBeGreaterThanOrEqual":
			return true
		default:
			return false
		}
	}
	isTSAssertCmpMethod := func(name string) bool {
		switch name {
		case "isBelow", "isAtMost", "isAbove", "isAtLeast":
			return true
		default:
			return false
		}
	}

	var walk func(n *gotreesitter.Node, skipBlockScope bool)
	walk = func(n *gotreesitter.Node, skipBlockScope bool) {
		if n == nil {
			return
		}
		switch n.Type(lang) {
		case "comment":
			return

		case "statement_block":
			if !skipBlockScope {
				scopes.push()
				defer func() { flushPerf(scopes.pop()) }()
			}
			for i := range n.NamedChildCount() {
				walk(n.NamedChild(i), false)
			}
			return

		case "function_declaration", "function_expression", "generator_function",
			"generator_function_declaration", "arrow_function", "method_definition":
			scopes.pushFunc()
			line := nodeLine(n)
			if params := n.ChildByFieldName("parameters", lang); params != nil {
				bindTSPattern(params, line, declareTS(false))
			} else if param := n.ChildByFieldName("parameter", lang); param != nil {
				bindTSPattern(param, line, declareTS(false))
			}
			if body := n.ChildByFieldName("body", lang); body != nil {
				walk(body, body.Type(lang) == "statement_block")
			}
			flushPerf(scopes.pop())
			return

		case "catch_clause":
			scopes.push()
			if param := n.ChildByFieldName("parameter", lang); param != nil {
				bindTSPattern(param, nodeLine(n), declareTS(false))
			}
			if body := n.ChildByFieldName("body", lang); body != nil {
				walk(body, body.Type(lang) == "statement_block")
			}
			flushPerf(scopes.pop())
			return

		case "if_statement":
			walk(n.ChildByFieldName("condition", lang), false)
			base := scopes.clone()
			condDepth++
			scopes = base.clone()
			walk(n.ChildByFieldName("consequence", lang), false)
			branches := []*scopeStack{scopes}
			if alt := n.ChildByFieldName("alternative", lang); alt != nil {
				scopes = base.clone()
				walk(alt, false)
				branches = append(branches, scopes)
			} else {
				branches = append(branches, base)
			}
			condDepth--
			merged, evicted := mergeScopeBranches(base, branches)
			scopes = merged
			if condDepth == 0 {
				flushPerf(evicted)
			}
			return

		case "ternary_expression":
			walk(n.ChildByFieldName("condition", lang), false)
			base := scopes.clone()
			condDepth++
			scopes = base.clone()
			walk(n.ChildByFieldName("consequence", lang), false)
			b1 := scopes
			scopes = base.clone()
			walk(n.ChildByFieldName("alternative", lang), false)
			b2 := scopes
			condDepth--
			merged, evicted := mergeScopeBranches(base, []*scopeStack{b1, b2})
			scopes = merged
			if condDepth == 0 {
				flushPerf(evicted)
			}
			return

		case "switch_statement":
			walk(n.ChildByFieldName("value", lang), false)
			body := n.ChildByFieldName("body", lang)
			if body == nil {
				return
			}
			base := scopes.clone()
			var branches []*scopeStack
			hasDefault := false
			condDepth++
			for i := range body.NamedChildCount() {
				ch := body.NamedChild(i)
				if ch == nil {
					continue
				}
				if ch.Type(lang) == "switch_default" {
					hasDefault = true
				}
				scopes = base.clone()
				walk(ch, false)
				branches = append(branches, scopes)
			}
			condDepth--
			if !hasDefault {
				branches = append(branches, base)
			}
			merged, evicted := mergeScopeBranches(base, branches)
			scopes = merged
			if condDepth == 0 {
				flushPerf(evicted)
			}
			return

		case "for_statement", "for_in_statement":
			scopes.push()
			body := n.ChildByFieldName("body", lang)
			for i := range n.NamedChildCount() {
				ch := n.NamedChild(i)
				walk(ch, ch == body && ch != nil && ch.Type(lang) == "statement_block")
			}
			flushPerf(scopes.pop())
			return

		case "lexical_declaration", "variable_declaration":
			isVar := n.Type(lang) == "variable_declaration"
			for i := range n.NamedChildCount() {
				decl := n.NamedChild(i)
				if decl == nil || decl.Type(lang) != "variable_declarator" {
					continue
				}
				nameNode := decl.ChildByFieldName("name", lang)
				valNode := decl.ChildByFieldName("value", lang)
				kind := classifyTSRHS(valNode)
				if nameNode != nil && nameNode.Type(lang) == "identifier" {
					var evicted *varEntry
					if isVar {
						evicted = scopes.declareFunc(nameNode.Text(src), kind, nodeLine(decl))
					} else {
						evicted = scopes.declare(nameNode.Text(src), kind, nodeLine(decl))
					}
					flushEvicted(evicted)
				} else if nameNode != nil {
					bindTSPattern(nameNode, nodeLine(decl), declareTS(isVar))
				}
				if kind != varPerfElapsed && valNode != nil {
					walk(valNode, false)
				}
			}
			return

		case "assignment_expression":
			op := n.ChildByFieldName("operator", lang)
			left := n.ChildByFieldName("left", lang)
			right := n.ChildByFieldName("right", lang)
			if (op == nil || op.Text(src) == "=") && left != nil {
				if left.Type(lang) == "identifier" {
					kind := classifyTSRHS(right)
					flushEvicted(scopes.assign(left.Text(src), kind, nodeLine(n)))
					if kind != varPerfElapsed && right != nil {
						walk(right, false)
					}
					return
				}
				if left.Type(lang) == "array_pattern" || left.Type(lang) == "object_pattern" {
					bindTSPattern(left, nodeLine(n), assignTS)
					if right != nil {
						walk(right, false)
					}
					return
				}
			}

		case "call_expression":
			fn := unwrapParen(n.ChildByFieldName("function", lang))
			args := n.ChildByFieldName("arguments", lang)
			// expect(<arg>).toBeLessThan*(<rhs>)
			if fn != nil && fn.Type(lang) == "member_expression" {
				obj := unwrapParen(fn.ChildByFieldName("object", lang))
				prop := fn.ChildByFieldName("property", lang)
				if obj != nil && prop != nil {
					propName := prop.Text(src)
					if isTSExpectCmpMethod(propName) && obj.Type(lang) == "call_expression" {
						innerFn := unwrapParen(obj.ChildByFieldName("function", lang))
						innerArgs := obj.ChildByFieldName("arguments", lang)
						if innerFn != nil && innerFn.Text(src) == "expect" && innerArgs != nil && innerArgs.NamedChildCount() > 0 {
							lhsHit := tsAssertedElapsed(innerArgs.NamedChild(0))
							rhsHit := args != nil && args.NamedChildCount() > 0 && tsAssertedElapsed(args.NamedChild(0))
							if lhsHit || rhsHit {
								add(nodeLine(n), "wall-clock-assertion", tsAssertMsg)
								if args != nil {
									for i := 1; i < args.NamedChildCount(); i++ {
										walk(args.NamedChild(i), false)
									}
								}
								return
							}
						}
					}
					if obj.Text(src) == "assert" && isTSAssertCmpMethod(propName) && args != nil && args.NamedChildCount() > 0 {
						lhsHit := tsAssertedElapsed(args.NamedChild(0))
						rhsHit := args.NamedChildCount() > 1 && tsAssertedElapsed(args.NamedChild(1))
						if lhsHit || rhsHit {
							add(nodeLine(n), "wall-clock-assertion", tsAssertMsg)
							for i := 2; i < args.NamedChildCount(); i++ {
								walk(args.NamedChild(i), false)
							}
							return
						}
					}
				}
			}
			// assert(<lhs> < <rhs>)
			if fn != nil && fn.Text(src) == "assert" && args != nil && args.NamedChildCount() > 0 {
				arg0 := unwrapParen(args.NamedChild(0))
				if arg0 != nil && arg0.Type(lang) == "binary_expression" {
					op := arg0.ChildByFieldName("operator", lang)
					if op != nil && isComparisonOp(op.Text(src)) {
						lhsHit := tsAssertedElapsed(arg0.ChildByFieldName("left", lang))
						rhsHit := tsAssertedElapsed(arg0.ChildByFieldName("right", lang))
						if lhsHit || rhsHit {
							add(nodeLine(n), "wall-clock-assertion", tsAssertMsg)
							for i := 1; i < args.NamedChildCount(); i++ {
								walk(args.NamedChild(i), false)
							}
							return
						}
					}
				}
			}

		case "binary_expression":
			if tsSubKind(n) == varPerfElapsed {
				add(nodeLine(n), "wall-clock-measure", tsMeasureMsg)
				return
			}
		default:
		}

		for i := range n.NamedChildCount() {
			walk(n.NamedChild(i), false)
		}
	}

	walk(root, false)
	flushPerf(scopes.drainAll())
	return findings
}

// --- Python ---

var pyClockFuncNames = []string{"monotonic", "perf_counter", "time", "monotonic_ns", "perf_counter_ns", "time_ns"}

type pyBindKind int

const (
	pyBindNone pyBindKind = iota
	pyBindClockVal
	pyBindElapsedVal
	pyBindTimeMod
	pyBindClockFunc
)

func scanPythonAST(root *gotreesitter.Node, lang *gotreesitter.Language, src []byte) []Finding {
	const (
		pyAssertMsg = "wall-clock duration assertion in a unit test; assert deterministic behavior, markers, or retry counts instead"
		pyMemMsg    = "tracemalloc probes process-global memory in a unit test; use weakref/gc or a dedicated benchmark instead"
	)

	var findings []Finding
	type pyScope struct {
		vars    map[string]pyBindKind
		isClass bool
	}
	scopes := []pyScope{{vars: map[string]pyBindKind{"time": pyBindTimeMod}}}
	clonePyScopes := func(srcScopes []pyScope) []pyScope {
		out := make([]pyScope, len(srcScopes))
		for i, sc := range srcScopes {
			v := make(map[string]pyBindKind, len(sc.vars))
			maps.Copy(v, sc.vars)
			out[i] = pyScope{vars: v, isClass: sc.isClass}
		}
		return out
	}
	mergePyScopes := func(base []pyScope, branches [][]pyScope) []pyScope {
		out := make([]pyScope, len(base))
		for i, bsc := range base {
			v := map[string]pyBindKind{}
			names := map[string]bool{}
			for _, br := range branches {
				if i < len(br) {
					for name := range br[i].vars {
						names[name] = true
					}
				}
			}
			for name := range names {
				best := pyBindNone
				for _, br := range branches {
					if i >= len(br) {
						continue
					}
					if k, ok := br[i].vars[name]; ok && k > best {
						best = k
					}
				}
				v[name] = best
			}
			out[i] = pyScope{vars: v, isClass: bsc.isClass}
		}
		return out
	}
	lookup := func(name string) pyBindKind {
		topIdx := len(scopes) - 1
		for i, sc := range slices.Backward(scopes) {
			if sc.isClass && i < topIdx {
				continue
			}
			if k, ok := sc.vars[name]; ok {
				return k
			}
		}
		return pyBindNone
	}
	setBinding := func(name string, kind pyBindKind) {
		scopes[len(scopes)-1].vars[name] = kind
	}

	unwrapParen := func(n *gotreesitter.Node) *gotreesitter.Node {
		for n != nil && n.Type(lang) == "parenthesized_expression" && n.NamedChildCount() > 0 {
			n = n.NamedChild(0)
		}
		return n
	}

	isPyClockCall := func(n *gotreesitter.Node) bool {
		n = unwrapParen(n)
		if n == nil || n.Type(lang) != "call" {
			return false
		}
		fn := n.ChildByFieldName("function", lang)
		if fn == nil {
			return false
		}
		switch fn.Type(lang) {
		case "attribute":
			obj := fn.ChildByFieldName("object", lang)
			attr := fn.ChildByFieldName("attribute", lang)
			if obj != nil && attr != nil && obj.Type(lang) == "identifier" {
				return lookup(obj.Text(src)) == pyBindTimeMod && slices.Contains(pyClockFuncNames, attr.Text(src))
			}
		case "identifier":
			return lookup(fn.Text(src)) == pyBindClockFunc
		default:
		}
		return false
	}

	isPyClockSub := func(n *gotreesitter.Node, requireTrackedBase bool) bool {
		n = unwrapParen(n)
		if n == nil || n.Type(lang) != "binary_operator" {
			return false
		}
		op := n.ChildByFieldName("operator", lang)
		if op == nil || op.Text(src) != "-" {
			return false
		}
		left := unwrapParen(n.ChildByFieldName("left", lang))
		right := unwrapParen(n.ChildByFieldName("right", lang))
		if left == nil || right == nil {
			return false
		}
		if isPyClockCall(left) {
			if !requireTrackedBase {
				return true
			}
			return right.Type(lang) == "identifier" && lookup(right.Text(src)) == pyBindClockVal
		}
		if left.Type(lang) == "identifier" && right.Type(lang) == "identifier" {
			return lookup(left.Text(src)) == pyBindClockVal && lookup(right.Text(src)) == pyBindClockVal
		}
		return false
	}

	var exprHasClockDelta func(n *gotreesitter.Node) bool
	exprHasClockDelta = func(n *gotreesitter.Node) bool {
		if n == nil {
			return false
		}
		if isPyClockSub(n, false) {
			return true
		}
		for i := range n.NamedChildCount() {
			if exprHasClockDelta(n.NamedChild(i)) {
				return true
			}
		}
		return false
	}

	var exprHasElapsedVar func(n *gotreesitter.Node) bool
	exprHasElapsedVar = func(n *gotreesitter.Node) bool {
		if n == nil {
			return false
		}
		switch n.Type(lang) {
		case "identifier":
			return lookup(n.Text(src)) == pyBindElapsedVal
		case "attribute":
			return exprHasElapsedVar(n.ChildByFieldName("object", lang))
		case "string", "concatenated_string":
			return false
		default:
			for i := range n.NamedChildCount() {
				if exprHasElapsedVar(n.NamedChild(i)) {
					return true
				}
			}
			return false
		}
	}

	var condHasElapsedComparison func(n *gotreesitter.Node) bool
	condHasElapsedComparison = func(n *gotreesitter.Node) bool {
		if n == nil {
			return false
		}
		if n.Type(lang) == "comparison_operator" {
			hasOrderOp := false
			for i := range n.ChildCount() {
				ch := n.Child(i)
				if ch != nil && !ch.IsNamed() && isComparisonOp(ch.Text(src)) {
					hasOrderOp = true
					break
				}
			}
			if hasOrderOp && exprHasElapsedVar(n) {
				return true
			}
			return false
		}
		for i := range n.NamedChildCount() {
			if condHasElapsedComparison(n.NamedChild(i)) {
				return true
			}
		}
		return false
	}

	var bindPyParams func(n *gotreesitter.Node)
	bindPyParams = func(n *gotreesitter.Node) {
		if n == nil {
			return
		}
		switch n.Type(lang) {
		case "identifier":
			setBinding(n.Text(src), pyBindNone)
		case "default_parameter", "typed_default_parameter":
			bindPyParams(n.ChildByFieldName("name", lang))
		case "typed_parameter":
			if n.NamedChildCount() > 0 {
				bindPyParams(n.NamedChild(0))
			}
		case "list_splat_pattern", "dictionary_splat_pattern", "parameters", "lambda_parameters", "tuple_pattern", "list_pattern":
			for i := range n.NamedChildCount() {
				bindPyParams(n.NamedChild(i))
			}
		default:
		}
	}

	isPyAssertMethod := func(name string) bool {
		switch name {
		case "assertLess", "assertLessEqual", "assertGreater", "assertGreaterEqual":
			return true
		default:
			return false
		}
	}

	var clearPyTarget func(n *gotreesitter.Node)
	clearPyTarget = func(n *gotreesitter.Node) {
		n = unwrapParen(n)
		if n == nil {
			return
		}
		switch n.Type(lang) {
		case "identifier":
			setBinding(n.Text(src), pyBindNone)
		case "pattern_list", "tuple_pattern", "list_pattern", "list_splat_pattern":
			for i := range n.NamedChildCount() {
				clearPyTarget(n.NamedChild(i))
			}
		default:
		}
	}

	type pyAssign struct {
		name string
		kind pyBindKind
	}
	var collectPyAssigns func(left, right *gotreesitter.Node, out *[]pyAssign)
	collectPyAssigns = func(left, right *gotreesitter.Node, out *[]pyAssign) {
		left = unwrapParen(left)
		right = unwrapParen(right)
		if left == nil {
			return
		}
		switch left.Type(lang) {
		case "identifier":
			kind := pyBindNone
			if right != nil {
				switch {
				case isPyClockSub(right, true):
					kind = pyBindElapsedVal
				case isPyClockCall(right):
					kind = pyBindClockVal
				}
			}
			*out = append(*out, pyAssign{name: left.Text(src), kind: kind})
		case "pattern_list", "tuple_pattern", "list_pattern":
			if right != nil && (right.Type(lang) == "tuple" || right.Type(lang) == "list" || right.Type(lang) == "expression_list") &&
				left.NamedChildCount() == right.NamedChildCount() {
				hasSplat := false
				for i := range left.NamedChildCount() {
					lt := left.NamedChild(i)
					rt := right.NamedChild(i)
					if (lt != nil && lt.Type(lang) == "list_splat_pattern") || (rt != nil && rt.Type(lang) == "list_splat") {
						hasSplat = true
						break
					}
				}
				if !hasSplat {
					for i := range left.NamedChildCount() {
						collectPyAssigns(left.NamedChild(i), right.NamedChild(i), out)
					}
					return
				}
			}
			for i := range left.NamedChildCount() {
				collectPyAssigns(left.NamedChild(i), nil, out)
			}
		case "list_splat_pattern":
			for i := range left.NamedChildCount() {
				collectPyAssigns(left.NamedChild(i), nil, out)
			}
		default:
		}
	}
	assignPyTarget := func(left, right *gotreesitter.Node) {
		var updates []pyAssign
		collectPyAssigns(left, right, &updates)
		for _, u := range updates {
			setBinding(u.name, u.kind)
		}
	}

	var walk func(n *gotreesitter.Node)
	walk = func(n *gotreesitter.Node) {
		if n == nil {
			return
		}
		switch n.Type(lang) {
		case "comment", "string", "concatenated_string":
			return

		case "function_definition", "class_definition", "lambda":
			scopes = append(scopes, pyScope{vars: map[string]pyBindKind{}, isClass: n.Type(lang) == "class_definition"})
			if params := n.ChildByFieldName("parameters", lang); params != nil {
				bindPyParams(params)
			}
			if body := n.ChildByFieldName("body", lang); body != nil {
				walk(body)
			}
			scopes = scopes[:len(scopes)-1]
			return

		case "if_statement":
			walk(n.ChildByFieldName("condition", lang))
			base := clonePyScopes(scopes)
			var branches [][]pyScope
			scopes = clonePyScopes(base)
			walk(n.ChildByFieldName("consequence", lang))
			branches = append(branches, scopes)
			hasElse := false
			for i := range n.NamedChildCount() {
				ch := n.NamedChild(i)
				if ch == nil {
					continue
				}
				switch ch.Type(lang) {
				case "elif_clause":
					scopes = clonePyScopes(base)
					walk(ch.ChildByFieldName("condition", lang))
					walk(ch.ChildByFieldName("consequence", lang))
					branches = append(branches, scopes)
				case "else_clause":
					hasElse = true
					scopes = clonePyScopes(base)
					walk(ch.ChildByFieldName("body", lang))
					branches = append(branches, scopes)
				default:
				}
			}
			if !hasElse {
				branches = append(branches, base)
			}
			scopes = mergePyScopes(base, branches)
			return

		case "for_statement":
			walk(n.ChildByFieldName("right", lang))
			base := clonePyScopes(scopes)
			scopes = clonePyScopes(base)
			clearPyTarget(n.ChildByFieldName("left", lang))
			walk(n.ChildByFieldName("body", lang))
			if alt := n.ChildByFieldName("alternative", lang); alt != nil {
				walk(alt)
			}
			scopes = mergePyScopes(base, [][]pyScope{base, scopes})
			return

		case "import_statement":
			for i := range n.NamedChildCount() {
				ch := n.NamedChild(i)
				if ch == nil {
					continue
				}
				switch ch.Type(lang) {
				case "dotted_name":
					name := ch.Text(src)
					if name == "tracemalloc" || strings.HasPrefix(name, "tracemalloc.") {
						findings = append(findings, Finding{Line: nodeLine(n), Rule: "memory-probe", Message: pyMemMsg})
					} else if name == "time" {
						setBinding("time", pyBindTimeMod)
					}
				case "aliased_import":
					orig := ch.ChildByFieldName("name", lang)
					alias := ch.ChildByFieldName("alias", lang)
					if orig != nil {
						name := orig.Text(src)
						if name == "tracemalloc" || strings.HasPrefix(name, "tracemalloc.") {
							findings = append(findings, Finding{Line: nodeLine(n), Rule: "memory-probe", Message: pyMemMsg})
						} else if name == "time" && alias != nil {
							setBinding(alias.Text(src), pyBindTimeMod)
						}
					}
				default:
				}
			}
			return

		case "import_from_statement":
			mod := n.ChildByFieldName("module_name", lang)
			if mod == nil {
				return
			}
			modName := mod.Text(src)
			if modName == "tracemalloc" || strings.HasPrefix(modName, "tracemalloc.") {
				findings = append(findings, Finding{Line: nodeLine(n), Rule: "memory-probe", Message: pyMemMsg})
				return
			}
			if modName != "time" {
				return
			}
			for i := range n.NamedChildCount() {
				ch := n.NamedChild(i)
				if ch == nil || ch == mod {
					continue
				}
				switch ch.Type(lang) {
				case "dotted_name":
					if name := ch.Text(src); slices.Contains(pyClockFuncNames, name) {
						setBinding(name, pyBindClockFunc)
					}
				case "aliased_import":
					orig := ch.ChildByFieldName("name", lang)
					alias := ch.ChildByFieldName("alias", lang)
					if orig != nil && alias != nil && slices.Contains(pyClockFuncNames, orig.Text(src)) {
						setBinding(alias.Text(src), pyBindClockFunc)
					}
				default:
				}
			}
			return

		case "assignment":
			left := n.ChildByFieldName("left", lang)
			right := n.ChildByFieldName("right", lang)
			if left != nil {
				assignPyTarget(left, right)
			}
			if right != nil {
				walk(right)
			}
			return

		case "assert_statement":
			if n.NamedChildCount() > 0 {
				cond := n.NamedChild(0)
				if exprHasClockDelta(cond) || condHasElapsedComparison(cond) {
					findings = append(findings, Finding{Line: nodeLine(n), Rule: "wall-clock-assertion", Message: pyAssertMsg})
				}
			}
			return

		case "call":
			fn := n.ChildByFieldName("function", lang)
			if fn != nil && fn.Type(lang) == "attribute" {
				obj := fn.ChildByFieldName("object", lang)
				attr := fn.ChildByFieldName("attribute", lang)
				if obj != nil && obj.Text(src) == "tracemalloc" {
					findings = append(findings, Finding{Line: nodeLine(n), Rule: "memory-probe", Message: pyMemMsg})
					return
				}
				if attr != nil && isPyAssertMethod(attr.Text(src)) {
					if args := n.ChildByFieldName("arguments", lang); args != nil {
						checked := 0
						for i := range args.NamedChildCount() {
							arg := args.NamedChild(i)
							if arg == nil || arg.Type(lang) == "keyword_argument" {
								continue
							}
							if checked >= 2 {
								break
							}
							checked++
							if exprHasClockDelta(arg) || exprHasElapsedVar(arg) {
								findings = append(findings, Finding{Line: nodeLine(n), Rule: "wall-clock-assertion", Message: pyAssertMsg})
								return
							}
						}
					}
				}
			}
		default:
		}

		for i := range n.NamedChildCount() {
			walk(n.NamedChild(i))
		}
	}

	walk(root)
	return findings
}

// --- Rust ---

var (
	rustCfgTestRE  = regexp.MustCompile(`#\[\s*cfg\s*\(\s*test\s*\)\s*\]`)
	rustTestAttrRE = regexp.MustCompile(`#\[\s*(?:[A-Za-z0-9_:]+::)?test\b`)
)

func scanRustAST(root *gotreesitter.Node, lang *gotreesitter.Language, src []byte, inTestsDir bool) []Finding {
	const rustAssertMsg = "wall-clock Instant::elapsed() assertion in a Rust test; assert deterministic state, markers, or injected deadlines instead"

	var findings []Finding
	scopes := newScopeStack()

	isRustDurationMethod := func(name string) bool {
		switch name {
		case "as_secs", "as_millis", "as_micros", "as_nanos", "as_secs_f64", "as_secs_f32":
			return true
		default:
			return false
		}
	}

	var isRustElapsedCall func(n *gotreesitter.Node) bool
	isRustElapsedCall = func(n *gotreesitter.Node) bool {
		if n == nil {
			return false
		}
		if n.Type(lang) == "parenthesized_expression" && n.NamedChildCount() > 0 {
			return isRustElapsedCall(n.NamedChild(0))
		}
		if n.Type(lang) != "call_expression" {
			return false
		}
		fn := n.ChildByFieldName("function", lang)
		if fn == nil || fn.Type(lang) != "field_expression" {
			return false
		}
		field := fn.ChildByFieldName("field", lang)
		val := fn.ChildByFieldName("value", lang)
		if field == nil {
			return false
		}
		name := field.Text(src)
		if name == "elapsed" {
			return true
		}
		return isRustDurationMethod(name) && isRustElapsedCall(val)
	}

	var walkRust func(n *gotreesitter.Node, inTest, skipBlockScope bool)

	var classifyRustExpr func(n *gotreesitter.Node, inTest bool) varKind
	classifyRustExpr = func(n *gotreesitter.Node, inTest bool) varKind {
		if n == nil {
			return varNone
		}
		switch n.Type(lang) {
		case "parenthesized_expression":
			if n.NamedChildCount() > 0 {
				return classifyRustExpr(n.NamedChild(0), inTest)
			}
		case "call_expression":
			if isRustElapsedCall(n) {
				return varElapsed
			}
		case "identifier":
			if e := scopes.lookup(n.Text(src)); e != nil && e.kind == varElapsed {
				return varElapsed
			}
		case "block":
			scopes.push()
			var tail *gotreesitter.Node
			count := n.NamedChildCount()
			for i := range count {
				ch := n.NamedChild(i)
				if ch == nil {
					continue
				}
				if i == count-1 && ch.Type(lang) != "expression_statement" && ch.Type(lang) != "let_declaration" &&
					ch.Type(lang) != "line_comment" && ch.Type(lang) != "block_comment" {
					tail = ch
					break
				}
				walkRust(ch, inTest, false)
			}
			kind := varNone
			if tail != nil {
				kind = classifyRustExpr(tail, inTest)
				walkRust(tail, inTest, false)
			}
			scopes.pop()
			return kind
		default:
		}
		return varNone
	}

	var bindRustPattern func(n *gotreesitter.Node, line int)
	bindRustPattern = func(n *gotreesitter.Node, line int) {
		if n == nil {
			return
		}
		switch n.Type(lang) {
		case "identifier", "shorthand_field_identifier":
			if name := n.Text(src); name != "self" && name != "_" {
				scopes.declare(name, varNone, line)
			}
		case "parameter", "field_pattern":
			if p := n.ChildByFieldName("pattern", lang); p != nil {
				bindRustPattern(p, line)
			} else {
				for i := range n.NamedChildCount() {
					bindRustPattern(n.NamedChild(i), line)
				}
			}
		case "mut_pattern", "ref_pattern", "reference_pattern",
			"parameters", "closure_parameters", "tuple_pattern", "match_pattern",
			"slice_pattern", "struct_pattern", "tuple_struct_pattern", "captured_pattern":
			for i := range n.NamedChildCount() {
				bindRustPattern(n.NamedChild(i), line)
			}
		default:
		}
	}

	rustAssertHasElapsed := func(tt *gotreesitter.Node) bool {
		if tt == nil {
			return false
		}
		hasCmp := false
		hasElapsed := false
		var scanTree func(tree *gotreesitter.Node, topLevel bool)
		scanTree = func(tree *gotreesitter.Node, topLevel bool) {
			for i := range tree.ChildCount() {
				ch := tree.Child(i)
				if ch == nil {
					continue
				}
				txt := ch.Text(src)
				if !ch.IsNamed() {
					if topLevel && txt == "," {
						return
					}
					if isComparisonOp(txt) {
						hasCmp = true
					}
					continue
				}
				switch ch.Type(lang) {
				case "token_tree":
					scanTree(ch, false)
				case "identifier":
					prevTxt := ""
					if i > 0 {
						if prev := tree.Child(i - 1); prev != nil {
							prevTxt = prev.Text(src)
						}
					}
					if txt == "elapsed" && prevTxt == "." {
						hasElapsed = true
					} else if prevTxt != "." && prevTxt != "::" {
						if e := scopes.lookup(txt); e != nil && e.kind == varElapsed {
							hasElapsed = true
						}
					}
				default:
				}
			}
		}
		scanTree(tt, true)
		return hasCmp && hasElapsed
	}

	walkRustItems := func(n *gotreesitter.Node, inTest bool) {
		pendingTest := false
		for i := range n.NamedChildCount() {
			ch := n.NamedChild(i)
			if ch == nil {
				continue
			}
			typ := ch.Type(lang)
			if typ == "line_comment" || typ == "block_comment" {
				continue
			}
			if typ == "attribute_item" {
				txt := ch.Text(src)
				if rustCfgTestRE.MatchString(txt) || rustTestAttrRE.MatchString(txt) {
					pendingTest = true
				}
				continue
			}
			itemTest := inTest
			if pendingTest && (typ == "mod_item" || typ == "function_item") {
				itemTest = true
			}
			pendingTest = false
			walkRust(ch, itemTest, false)
		}
	}

	walkRust = func(n *gotreesitter.Node, inTest, skipBlockScope bool) {
		if n == nil {
			return
		}
		switch n.Type(lang) {
		case "line_comment", "block_comment", "string_literal", "raw_string_literal":
			return

		case "source_file", "declaration_list":
			walkRustItems(n, inTest)
			return

		case "block":
			if !skipBlockScope {
				scopes.push()
				defer scopes.pop()
			}
			walkRustItems(n, inTest)
			return

		case "function_item":
			scopes.pushFunc()
			if params := n.ChildByFieldName("parameters", lang); params != nil {
				bindRustPattern(params, nodeLine(n))
			}
			if body := n.ChildByFieldName("body", lang); body != nil {
				walkRust(body, inTest, body.Type(lang) == "block")
			}
			scopes.pop()
			return

		case "closure_expression":
			scopes.pushFunc()
			if params := n.ChildByFieldName("parameters", lang); params != nil {
				bindRustPattern(params, nodeLine(n))
			}
			if body := n.ChildByFieldName("body", lang); body != nil {
				walkRust(body, inTest, body.Type(lang) == "block")
			}
			scopes.pop()
			return

		case "if_expression":
			walkRust(n.ChildByFieldName("condition", lang), inTest, false)
			base := scopes.clone()
			scopes = base.clone()
			walkRust(n.ChildByFieldName("consequence", lang), inTest, false)
			branches := []*scopeStack{scopes}
			if alt := n.ChildByFieldName("alternative", lang); alt != nil {
				scopes = base.clone()
				walkRust(alt, inTest, false)
				branches = append(branches, scopes)
			} else {
				branches = append(branches, base)
			}
			scopes, _ = mergeScopeBranches(base, branches)
			return

		case "match_expression":
			walkRust(n.ChildByFieldName("value", lang), inTest, false)
			body := n.ChildByFieldName("body", lang)
			if body == nil {
				return
			}
			base := scopes.clone()
			var branches []*scopeStack
			for i := range body.NamedChildCount() {
				ch := body.NamedChild(i)
				if ch == nil || ch.Type(lang) != "match_arm" {
					continue
				}
				scopes = base.clone()
				scopes.push()
				if pat := ch.ChildByFieldName("pattern", lang); pat != nil {
					bindRustPattern(pat, nodeLine(ch))
				}
				walkRust(ch, inTest, false)
				scopes.pop()
				branches = append(branches, scopes)
			}
			if len(branches) > 0 {
				scopes, _ = mergeScopeBranches(base, branches)
			}
			return

		case "let_declaration":
			if !inTest {
				return
			}
			pat := n.ChildByFieldName("pattern", lang)
			val := n.ChildByFieldName("value", lang)
			kind := classifyRustExpr(val, inTest)
			singlePat := pat
			if singlePat != nil && singlePat.Type(lang) == "mut_pattern" && singlePat.NamedChildCount() == 1 {
				singlePat = singlePat.NamedChild(0)
			}
			if singlePat != nil && singlePat.Type(lang) == "identifier" {
				scopes.declare(singlePat.Text(src), kind, nodeLine(n))
			} else if pat != nil {
				bindRustPattern(pat, nodeLine(n))
			}
			if val != nil && val.Type(lang) != "block" {
				walkRust(val, inTest, false)
			}
			return

		case "assignment_expression":
			if !inTest {
				return
			}
			left := n.ChildByFieldName("left", lang)
			right := n.ChildByFieldName("right", lang)
			kind := classifyRustExpr(right, inTest)
			if left != nil && left.Type(lang) == "identifier" {
				scopes.assign(left.Text(src), kind, nodeLine(n))
			}
			if right != nil && right.Type(lang) != "block" {
				walkRust(right, inTest, false)
			}
			return

		case "macro_invocation":
			if !inTest {
				return
			}
			mac := n.ChildByFieldName("macro", lang)
			if mac != nil && (mac.Text(src) == "assert" || mac.Text(src) == "debug_assert") {
				for i := range n.NamedChildCount() {
					if ch := n.NamedChild(i); ch != nil && ch.Type(lang) == "token_tree" {
						if rustAssertHasElapsed(ch) {
							findings = append(findings, Finding{
								Line:    nodeLine(n),
								Rule:    "wall-clock-assertion",
								Message: rustAssertMsg,
							})
						}
						break
					}
				}
			}
			return
		default:
		}

		for i := range n.NamedChildCount() {
			walkRust(n.NamedChild(i), inTest, false)
		}
	}

	walkRust(root, inTestsDir, false)
	return findings
}

// --- Swift ---

func scanSwiftAST(root *gotreesitter.Node, lang *gotreesitter.Language, src []byte) []Finding {
	const (
		swiftAssertMsg  = "wall-clock duration assertion in a Swift unit test; assert deterministic state or errors instead"
		swiftMeasureMsg = "ContinuousClock/SuspendingClock measure in a Swift unit test; move timing measurements out of unit tests"
	)

	var findings []Finding
	scopes := newScopeStack()

	isSwiftClockType := func(name string) bool {
		return name == "ContinuousClock" || name == "SuspendingClock"
	}

	isSwiftClockNow := func(n *gotreesitter.Node) bool {
		if n == nil || n.Type(lang) != "navigation_expression" || n.NamedChildCount() < 2 {
			return false
		}
		target := n.NamedChild(0)
		suffix := n.NamedChild(1)
		return target != nil && suffix != nil && isSwiftClockType(target.Text(src)) && strings.TrimPrefix(suffix.Text(src), ".") == "now"
	}

	isSwiftClockMeasureCall := func(n *gotreesitter.Node) bool {
		if n == nil || n.Type(lang) != "call_expression" || n.NamedChildCount() == 0 {
			return false
		}
		nav := n.NamedChild(0)
		if nav == nil || nav.Type(lang) != "navigation_expression" || nav.NamedChildCount() < 2 {
			return false
		}
		recv := nav.NamedChild(0)
		suffix := nav.NamedChild(1)
		if recv == nil || suffix == nil || strings.TrimPrefix(suffix.Text(src), ".") != "measure" {
			return false
		}
		if recv.Type(lang) == "call_expression" && recv.NamedChildCount() > 0 {
			if callee := recv.NamedChild(0); callee != nil {
				return isSwiftClockType(callee.Text(src))
			}
		}
		return false
	}

	isSwiftClockDelta := func(n *gotreesitter.Node) bool {
		if n == nil || n.Type(lang) != "additive_expression" || n.NamedChildCount() < 2 {
			return false
		}
		hasMinus := false
		for i := range n.ChildCount() {
			if ch := n.Child(i); ch != nil && !ch.IsNamed() && ch.Text(src) == "-" {
				hasMinus = true
				break
			}
		}
		if !hasMinus {
			return false
		}
		left := n.NamedChild(0)
		right := n.NamedChild(1)
		if isSwiftClockNow(left) {
			return true
		}
		if left != nil && right != nil && left.Type(lang) == "simple_identifier" && right.Type(lang) == "simple_identifier" {
			e1, e2 := scopes.lookup(left.Text(src)), scopes.lookup(right.Text(src))
			return e1 != nil && e2 != nil && isClockKind(e1.kind) && isClockKind(e2.kind)
		}
		return false
	}

	classifySwiftExpr := func(n *gotreesitter.Node) varKind {
		if n == nil {
			return varNone
		}
		switch {
		case isSwiftClockMeasureCall(n), isSwiftClockDelta(n):
			return varElapsed
		case isSwiftClockNow(n):
			return varClock
		default:
			return varNone
		}
	}

	var swiftNodeHasElapsed func(n *gotreesitter.Node) bool
	swiftNodeHasElapsed = func(n *gotreesitter.Node) bool {
		if n == nil {
			return false
		}
		if isSwiftClockDelta(n) || isSwiftClockMeasureCall(n) {
			return true
		}
		if n.Type(lang) == "simple_identifier" {
			if e := scopes.lookup(n.Text(src)); e != nil && e.kind == varElapsed {
				return true
			}
		}
		if n.Type(lang) == "navigation_expression" && n.NamedChildCount() > 0 {
			return swiftNodeHasElapsed(n.NamedChild(0))
		}
		for i := range n.NamedChildCount() {
			if swiftNodeHasElapsed(n.NamedChild(i)) {
				return true
			}
		}
		return false
	}

	swiftValueArgs := func(call *gotreesitter.Node) []*gotreesitter.Node {
		var args []*gotreesitter.Node
		for i := range call.NamedChildCount() {
			ch := call.NamedChild(i)
			if ch == nil || ch.Type(lang) != "call_suffix" {
				continue
			}
			for j := range ch.NamedChildCount() {
				va := ch.NamedChild(j)
				if va == nil || va.Type(lang) != "value_arguments" {
					continue
				}
				for k := range va.NamedChildCount() {
					if arg := va.NamedChild(k); arg != nil && arg.Type(lang) == "value_argument" {
						args = append(args, arg)
					}
				}
			}
		}
		return args
	}

	swiftCmpArgHasElapsed := func(arg *gotreesitter.Node) bool {
		if arg == nil {
			return false
		}
		var walkCmp func(n *gotreesitter.Node) bool
		walkCmp = func(n *gotreesitter.Node) bool {
			if n == nil {
				return false
			}
			if n.Type(lang) == "comparison_expression" {
				hasOrder := false
				for i := range n.ChildCount() {
					if ch := n.Child(i); ch != nil && !ch.IsNamed() && isComparisonOp(ch.Text(src)) {
						hasOrder = true
						break
					}
				}
				return hasOrder && swiftNodeHasElapsed(n)
			}
			for i := range n.NamedChildCount() {
				if walkCmp(n.NamedChild(i)) {
					return true
				}
			}
			return false
		}
		return walkCmp(arg)
	}

	isXCTOrderAssert := func(name string) bool {
		switch name {
		case "XCTAssertLessThan", "XCTAssertLessThanOrEqual", "XCTAssertGreaterThan", "XCTAssertGreaterThanOrEqual":
			return true
		default:
			return false
		}
	}

	var walk func(n *gotreesitter.Node)
	walk = func(n *gotreesitter.Node) {
		if n == nil {
			return
		}
		switch n.Type(lang) {
		case "comment", "multiline_comment", "line_string_literal", "multi_line_string_literal":
			return

		case "function_declaration", "init_declaration":
			scopes.pushFunc()
			line := nodeLine(n)
			for i := range n.NamedChildCount() {
				ch := n.NamedChild(i)
				if ch == nil || ch.Type(lang) != "parameter" {
					continue
				}
				// In Swift `func f(external internal: Type)`, the last
				// `simple_identifier` child of `parameter` is the local name.
				localName := ""
				for j := range ch.NamedChildCount() {
					if id := ch.NamedChild(j); id != nil && id.Type(lang) == "simple_identifier" {
						localName = id.Text(src)
					}
				}
				if localName != "" && localName != "_" {
					scopes.declare(localName, varNone, line)
				}
			}
			for i := range n.NamedChildCount() {
				if ch := n.NamedChild(i); ch != nil && ch.Type(lang) == "function_body" {
					walk(ch)
				}
			}
			scopes.pop()
			return

		case "lambda_literal":
			scopes.pushFunc()
			line := nodeLine(n)
			var bindLambdaParams func(sub *gotreesitter.Node)
			bindLambdaParams = func(sub *gotreesitter.Node) {
				if sub == nil {
					return
				}
				if sub.Type(lang) == "lambda_parameter" {
					for i := range sub.NamedChildCount() {
						if id := sub.NamedChild(i); id != nil && id.Type(lang) == "simple_identifier" {
							if name := id.Text(src); name != "_" {
								scopes.declare(name, varNone, line)
							}
						}
					}
					return
				}
				for i := range sub.NamedChildCount() {
					bindLambdaParams(sub.NamedChild(i))
				}
			}
			for i := range n.NamedChildCount() {
				ch := n.NamedChild(i)
				if ch == nil {
					continue
				}
				if ch.Type(lang) == "lambda_function_type" {
					bindLambdaParams(ch)
				} else if ch.Type(lang) != "capture_list" {
					walk(ch)
				}
			}
			scopes.pop()
			return

		case "if_statement":
			var conds []*gotreesitter.Node
			var consequence, alternative *gotreesitter.Node
			sawElse := false
			for i := range n.NamedChildCount() {
				ch := n.NamedChild(i)
				if ch == nil {
					continue
				}
				typ := ch.Type(lang)
				if typ == "else" {
					sawElse = true
					continue
				}
				if sawElse {
					alternative = ch
					continue
				}
				if typ == "statements" && consequence == nil {
					consequence = ch
					continue
				}
				conds = append(conds, ch)
			}
			for _, c := range conds {
				walk(c)
			}
			base := scopes.clone()
			scopes = base.clone()
			walk(consequence)
			branches := []*scopeStack{scopes}
			if alternative != nil {
				scopes = base.clone()
				walk(alternative)
				branches = append(branches, scopes)
			} else {
				branches = append(branches, base)
			}
			scopes, _ = mergeScopeBranches(base, branches)
			return

		case "switch_statement":
			var entries []*gotreesitter.Node
			hasDefault := false
			for i := range n.NamedChildCount() {
				ch := n.NamedChild(i)
				if ch == nil {
					continue
				}
				if ch.Type(lang) == "switch_entry" {
					entries = append(entries, ch)
					for j := range ch.NamedChildCount() {
						if sub := ch.NamedChild(j); sub != nil && sub.Type(lang) == "default_keyword" {
							hasDefault = true
						}
					}
				} else {
					walk(ch)
				}
			}
			base := scopes.clone()
			var branches []*scopeStack
			for _, entry := range entries {
				scopes = base.clone()
				walk(entry)
				branches = append(branches, scopes)
			}
			if !hasDefault {
				branches = append(branches, base)
			}
			scopes, _ = mergeScopeBranches(base, branches)
			return

		case "statements":
			scopes.push()
			for i := range n.NamedChildCount() {
				walk(n.NamedChild(i))
			}
			scopes.pop()
			return

		case "property_declaration":
			var name string
			var val *gotreesitter.Node
			for i := range n.NamedChildCount() {
				ch := n.NamedChild(i)
				if ch == nil {
					continue
				}
				switch ch.Type(lang) {
				case "pattern":
					name = strings.TrimSpace(ch.Text(src))
				case "value_binding_pattern", "modifiers", "type_annotation":
				default:
					val = ch
				}
			}
			if name != "" {
				scopes.declare(name, classifySwiftExpr(val), nodeLine(n))
			}
			if val != nil {
				walk(val)
			}
			return

		case "assignment":
			if n.NamedChildCount() >= 2 {
				lhs := n.NamedChild(0)
				rhs := n.NamedChild(1)
				if lhs != nil && rhs != nil {
					scopes.assign(strings.TrimSpace(lhs.Text(src)), classifySwiftExpr(rhs), nodeLine(n))
					walk(rhs)
					return
				}
			}

		case "macro_invocation":
			if n.NamedChildCount() > 0 {
				if name := n.NamedChild(0); name != nil && name.Text(src) == "expect" {
					args := swiftValueArgs(n)
					if len(args) > 0 && swiftCmpArgHasElapsed(args[0]) {
						findings = append(findings, Finding{
							Line:    nodeLine(n),
							Rule:    "wall-clock-assertion",
							Message: swiftAssertMsg,
						})
					}
				}
			}

		case "call_expression":
			if isSwiftClockMeasureCall(n) {
				findings = append(findings, Finding{
					Line:    nodeLine(n),
					Rule:    "wall-clock-measure",
					Message: swiftMeasureMsg,
				})
				return
			}
			if n.NamedChildCount() > 0 {
				if callee := n.NamedChild(0); callee != nil {
					cname := callee.Text(src)
					args := swiftValueArgs(n)
					if cname == "XCTAssertTrue" && len(args) > 0 && swiftCmpArgHasElapsed(args[0]) {
						findings = append(findings, Finding{Line: nodeLine(n), Rule: "wall-clock-assertion", Message: swiftAssertMsg})
					} else if isXCTOrderAssert(cname) && slices.ContainsFunc(args[:min(2, len(args))], swiftNodeHasElapsed) {
						findings = append(findings, Finding{Line: nodeLine(n), Rule: "wall-clock-assertion", Message: swiftAssertMsg})
					}
				}
			}
		default:
		}

		for i := range n.NamedChildCount() {
			walk(n.NamedChild(i))
		}
	}

	walk(root)
	return findings
}
