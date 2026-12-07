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
	"fmt"
	"iter"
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
	base := filepath.Base(filepath.ToSlash(path))
	lower := strings.ToLower(base)
	for _, ext := range []string{".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs"} {
		if strings.HasSuffix(lower, ".test"+ext) || strings.HasSuffix(lower, ".spec"+ext) {
			return LangTS
		}
	}
	switch {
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

func isStandaloneBenchJS(path string) bool {
	slash := strings.ToLower(filepath.ToSlash(path))
	base := filepath.Base(slash)
	return strings.Contains(slash, "/profiling/") || strings.Contains(base, "-bench.") || strings.Contains(base, ".bench.")
}

func grammarFor(path string, lang Language) *gotreesitter.Language {
	switch lang {
	case LangTS:
		switch lower := strings.ToLower(path); {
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
	default:
		return nil
	}
}

// Scan inspects one source file and returns any unsuppressed findings.
func Scan(path string, src []byte) ([]Finding, error) {
	lang := Classify(path)
	if lang == LangNone || (lang == LangTS && isStandaloneBenchJS(path)) {
		return nil, nil
	}
	tsLang := grammarFor(path, lang)
	if tsLang == nil {
		return nil, nil
	}
	tree, err := gotreesitter.NewParser(tsLang).Parse(src)
	if err != nil {
		return nil, fmt.Errorf("benchfiles: parse %s: %w", path, err)
	}
	if tree == nil {
		return nil, fmt.Errorf("benchfiles: parse %s: empty syntax tree", path)
	}
	defer tree.Release()
	root := tree.RootNode()
	if root == nil {
		return nil, fmt.Errorf("benchfiles: parse %s: empty syntax tree", path)
	}

	suppressed := collectSuppressedLines(root, tsLang, src, lang)
	s := newScanner(tsLang, src)
	switch lang {
	case LangTS:
		s.scanTS(root)
	case LangPython:
		s.scanPython(root)
	case LangRust:
		s.scanRust(root, strings.Contains("/"+filepath.ToSlash(path), "/tests/"))
	case LangSwift:
		s.scanSwift(root)
	case LangNone:
		return nil, nil
	}

	out := make([]Finding, 0, len(s.findings))
	for _, f := range s.findings {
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
	return out, nil
}

var (
	ignoreSlashRE     = regexp.MustCompile(`//[ \t]*kennlint:ignore[ \t]+benchtest[ \t]*:[ \t]*\S`)
	ignoreBlockLineRE = regexp.MustCompile(`kennlint:ignore[ \t]+benchtest[ \t]*:[ \t]*\S`)
	ignoreHashRE      = regexp.MustCompile(`#[ \t]*kennlint:ignore[ \t]+benchtest[ \t]*:[ \t]*\S`)
	rustCfgTestRE     = regexp.MustCompile(`#\[\s*cfg\s*\(\s*test\s*\)\s*\]`)
	rustTestAttrRE    = regexp.MustCompile(`#\[\s*(?:[A-Za-z0-9_:]+::)?test\b`)

	tsExpectCmpMethods   = []string{"toBeLessThan", "toBeLessThanOrEqual", "toBeGreaterThan", "toBeGreaterThanOrEqual"}
	tsAssertCmpMethods   = []string{"isBelow", "isAtMost", "isAbove", "isAtLeast"}
	pyAssertMethods      = []string{"assertLess", "assertLessEqual", "assertGreater", "assertGreaterEqual"}
	pyClockFuncNames     = []string{"monotonic", "perf_counter", "time", "monotonic_ns", "perf_counter_ns", "time_ns"}
	rustDurationMethods  = []string{"as_secs", "as_millis", "as_micros", "as_nanos", "as_secs_f64", "as_secs_f32"}
	swiftXCTOrderAsserts = []string{"XCTAssertLessThan", "XCTAssertLessThanOrEqual", "XCTAssertGreaterThan", "XCTAssertGreaterThanOrEqual"}
	tsBreakBarriers      = []string{
		"for_statement", "for_in_statement", "while_statement", "do_statement", "switch_statement",
		"function_declaration", "function_expression", "generator_function",
		"generator_function_declaration", "arrow_function", "method_definition",
	}
	pyBreakBarriers = []string{"for_statement", "while_statement", "function_definition", "class_definition", "lambda"}
)

func collectSuppressedLines(root *gotreesitter.Node, tsLang *gotreesitter.Language, src []byte, lang Language) map[int]bool {
	suppressed := map[int]bool{}
	var walk func(*gotreesitter.Node)
	walk = func(n *gotreesitter.Node) {
		if n == nil {
			return
		}
		switch n.Type(tsLang) {
		case "comment", "line_comment", "block_comment", "multiline_comment":
			text, startLine := n.Text(src), nodeLine(n)
			re := ignoreHashRE
			if lang != LangPython {
				switch {
				case strings.HasPrefix(text, "//"):
					if ignoreSlashRE.MatchString(text) {
						suppressed[startLine], suppressed[startLine+1] = true, true
					}
					return
				case strings.HasPrefix(text, "/*"):
					text, re = strings.TrimSuffix(text, "*/"), ignoreBlockLineRE
				default:
					return
				}
			}
			for offset, line := range strings.Split(text, "\n") {
				if re.MatchString(line) {
					suppressed[startLine+offset], suppressed[startLine+offset+1] = true, true
				}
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

func nodeLine(n *gotreesitter.Node) int       { return int(n.StartPoint().Row) + 1 }
func nodeSpan(n *gotreesitter.Node) [2]uint32 { return [2]uint32{n.StartByte(), n.EndByte()} }
func isComparisonOp(op string) bool           { return op == "<" || op == "<=" || op == ">" || op == ">=" }

type varKind int

const (
	varNumeric     varKind = -1 // strictly below varNone so non-numeric branches override it
	varNone        varKind = 0
	varClock       varKind = 1
	varPerfClock   varKind = 2
	varElapsed     varKind = 3
	varPerfElapsed varKind = 4
	varTimeMod     varKind = 5
	varClockFunc   varKind = 6
)

func isClockKind(k varKind) bool   { return k == varClock || k == varPerfClock }
func isElapsedKind(k varKind) bool { return k == varElapsed || k == varPerfElapsed }

type varEntry struct {
	kind     varKind
	line     int
	reported bool
	origins  []*varEntry
}

func (e *varEntry) markReported() {
	if e == nil || e.reported {
		return
	}
	e.reported = true
	for _, orig := range e.origins {
		orig.markReported()
	}
}

type (
	frameKind  uint8
	bindMode   uint8
	scopeFrame struct {
		vars map[string]*varEntry
		kind frameKind
	}
	scopeStack []scopeFrame
)

const (
	frameBlock frameKind = iota
	frameFunc
	frameClass
)

const (
	bindBlock bindMode = iota
	bindFunc
	bindAssign
)

func (s scopeStack) clone() scopeStack {
	out := make(scopeStack, len(s))
	for i, f := range s {
		out[i] = scopeFrame{vars: maps.Clone(f.vars), kind: f.kind}
	}
	return out
}

func (s scopeStack) lookup(name string) *varEntry {
	for i, f := range slices.Backward(s) {
		if f.kind == frameClass && i < len(s)-1 {
			continue
		}
		if e, ok := f.vars[name]; ok {
			return e
		}
	}
	return nil
}

func (s scopeStack) kindOf(name string) varKind {
	if e := s.lookup(name); e != nil {
		return e.kind
	}
	return varNone
}

type scanner struct {
	lang      *gotreesitter.Language
	src       []byte
	scopes    scopeStack
	condBases []scopeStack
	findings  []Finding
	onPerf    func(line int)
}

func newScanner(lang *gotreesitter.Language, src []byte) *scanner {
	return &scanner{lang: lang, src: src, scopes: scopeStack{{vars: map[string]*varEntry{}, kind: frameFunc}}}
}

func (s *scanner) add(line int, rule, msg string) {
	s.findings = append(s.findings, Finding{Line: line, Rule: rule, Message: msg})
}

func (s *scanner) emitPerf(e *varEntry) {
	if s.onPerf != nil && e != nil && e.kind == varPerfElapsed && !e.reported {
		e.reported = true
		s.onPerf(e.line)
	}
}

func (s *scanner) evict(frame int, name string, prev *varEntry) {
	if s.onPerf == nil || prev == nil || prev.kind != varPerfElapsed || prev.reported {
		return
	}
	if n := len(s.condBases); n > 0 {
		if top := s.condBases[n-1]; frame < len(top) && top[frame].vars[name] == prev {
			return
		}
	}
	s.emitPerf(prev)
}

func (s *scanner) push(k frameKind) {
	s.scopes = append(s.scopes, scopeFrame{vars: map[string]*varEntry{}, kind: k})
}

func (s *scanner) pop() {
	if len(s.scopes) <= 1 {
		return
	}
	top := s.scopes[len(s.scopes)-1]
	s.scopes = s.scopes[:len(s.scopes)-1]
	for _, e := range top.vars {
		s.emitPerf(e)
	}
}

func (s *scanner) scoped(k frameKind, fn func()) {
	s.push(k)
	fn()
	s.pop()
}

func (s *scanner) drainAll() {
	for _, f := range slices.Backward(s.scopes) {
		for _, e := range f.vars {
			s.emitPerf(e)
		}
	}
}

func (s *scanner) setInFrame(idx int, name string, kind varKind, line int, origins []*varEntry) {
	prev := s.scopes[idx].vars[name]
	s.scopes[idx].vars[name] = &varEntry{kind: kind, line: line, origins: origins}
	s.evict(idx, name, prev)
}

func (s *scanner) bind(mode bindMode, name string, kind varKind, line int, origins []*varEntry) {
	switch mode {
	case bindBlock:
		s.setInFrame(len(s.scopes)-1, name, kind, line, origins)
	case bindFunc:
		for i, f := range slices.Backward(s.scopes) {
			if f.kind == frameFunc {
				s.setInFrame(i, name, kind, line, origins)
				return
			}
		}
		s.setInFrame(0, name, kind, line, origins)
	case bindAssign:
		for i, f := range slices.Backward(s.scopes) {
			if _, ok := f.vars[name]; ok || f.kind == frameFunc {
				s.setInFrame(i, name, kind, line, origins)
				return
			}
		}
		s.setInFrame(len(s.scopes)-1, name, kind, line, origins)
	}
}

func (s *scanner) mergeBranches(base scopeStack, branches []scopeStack) {
	if len(branches) == 0 {
		s.scopes = base.clone()
		return
	}
	merged := make(scopeStack, len(base))
	for i, bf := range base {
		out := map[string]*varEntry{}
		for _, br := range branches {
			if i >= len(br) {
				continue
			}
			for name, cand := range br[i].vars {
				if cand == nil {
					continue
				}
				if best := out[name]; best == nil || cand.kind > best.kind || (cand.kind == best.kind && cand.line < best.line) {
					out[name] = cand
				}
			}
		}
		for name, prev := range bf.vars {
			if out[name] != prev {
				s.evict(i, name, prev)
			}
		}
		merged[i] = scopeFrame{vars: out, kind: bf.kind}
	}
	s.scopes = merged
}

func (s *scanner) walkBranches(includeBase bool, fns ...func()) {
	base := s.scopes.clone()
	s.condBases = append(s.condBases, base)
	branches := make([]scopeStack, 0, len(fns)+1)
	for _, fn := range fns {
		s.scopes = base.clone()
		fn()
		branches = append(branches, s.scopes)
	}
	s.condBases = s.condBases[:len(s.condBases)-1]
	if includeBase {
		branches = append(branches, base)
	}
	s.mergeBranches(base, branches)
}

func (s *scanner) walkIf(cons, alt *gotreesitter.Node, walk func(*gotreesitter.Node)) {
	fns := []func(){func() { walk(cons) }}
	if alt != nil {
		fns = append(fns, func() { walk(alt) })
	}
	s.walkBranches(alt == nil, fns...)
}

func (s *scanner) typ(n *gotreesitter.Node) string {
	if n == nil {
		return ""
	}
	return n.Type(s.lang)
}

func (s *scanner) text(n *gotreesitter.Node) string {
	if n == nil {
		return ""
	}
	return n.Text(s.src)
}

func (s *scanner) field(n *gotreesitter.Node, name string) *gotreesitter.Node {
	if n == nil {
		return nil
	}
	return n.ChildByFieldName(name, s.lang)
}

func (s *scanner) fieldText(n *gotreesitter.Node, name string) string {
	return s.text(s.field(n, name))
}

func (s *scanner) child(n *gotreesitter.Node, idx int) *gotreesitter.Node {
	if n == nil || idx < 0 || idx >= n.NamedChildCount() {
		return nil
	}
	return n.NamedChild(idx)
}

func (s *scanner) unwrap(n *gotreesitter.Node) *gotreesitter.Node {
	for n != nil && n.Type(s.lang) == "parenthesized_expression" && n.NamedChildCount() > 0 {
		n = n.NamedChild(0)
	}
	return n
}

func (s *scanner) named(n *gotreesitter.Node) iter.Seq[*gotreesitter.Node] {
	return func(yield func(*gotreesitter.Node) bool) {
		if n == nil {
			return
		}
		for i := range n.NamedChildCount() {
			if ch := n.NamedChild(i); ch != nil && !yield(ch) {
				return
			}
		}
	}
}

func (s *scanner) walkBody(n *gotreesitter.Node, blockType string, walk func(*gotreesitter.Node)) {
	if s.typ(n) == blockType {
		for ch := range s.named(n) {
			walk(ch)
		}
		return
	}
	walk(n)
}

func (s *scanner) hasUnnamed(n *gotreesitter.Node, pred func(string) bool) bool {
	if n == nil {
		return false
	}
	for i := range n.ChildCount() {
		if ch := n.Child(i); ch != nil && !ch.IsNamed() && pred(ch.Text(s.src)) {
			return true
		}
	}
	return false
}

func (s *scanner) anyNamed(n *gotreesitter.Node, pred func(*gotreesitter.Node) bool) bool {
	if n == nil {
		return false
	}
	if pred(n) {
		return true
	}
	for ch := range s.named(n) {
		if s.anyNamed(ch, pred) {
			return true
		}
	}
	return false
}

func (s *scanner) hasNodeBefore(n *gotreesitter.Node, target string, barriers ...string) bool {
	if n == nil {
		return false
	}
	t := n.Type(s.lang)
	if t == target {
		return true
	}
	if slices.Contains(barriers, t) {
		return false
	}
	for ch := range s.named(n) {
		if s.hasNodeBefore(ch, target, barriers...) {
			return true
		}
	}
	return false
}

func (s *scanner) hasOrderCmp(n *gotreesitter.Node, cmpType string, match func(*gotreesitter.Node) bool) bool {
	if n == nil {
		return false
	}
	if n.Type(s.lang) == cmpType {
		return s.hasUnnamed(n, isComparisonOp) && match(n)
	}
	for ch := range s.named(n) {
		if s.hasOrderCmp(ch, cmpType, match) {
			return true
		}
	}
	return false
}

func (s *scanner) hasElapsedInSubtree(n *gotreesitter.Node, identType, memberType, memberField string, skipTypes []string, direct func(*gotreesitter.Node) bool) bool {
	if n == nil {
		return false
	}
	if direct != nil && direct(n) {
		return true
	}
	t := n.Type(s.lang)
	if slices.Contains(skipTypes, t) {
		return false
	}
	if t == identType {
		return s.scopes.kindOf(n.Text(s.src)) == varElapsed
	}
	if t == memberType {
		next := s.child(n, 0)
		if memberField != "" {
			next = s.field(n, memberField)
		}
		return s.hasElapsedInSubtree(next, identType, memberType, memberField, skipTypes, direct)
	}
	for ch := range s.named(n) {
		if s.hasElapsedInSubtree(ch, identType, memberType, memberField, skipTypes, direct) {
			return true
		}
	}
	return false
}

// --- Shared expression classifier ---

type exprInfo struct {
	kind      varKind
	line      int
	origins   []*varEntry
	perfNodes [][2]uint32
}

func mergeExprInfo(a, b exprInfo) exprInfo {
	if b.kind > a.kind {
		a.kind = b.kind
		if b.kind == varPerfElapsed {
			a.line = b.line
		}
	} else if b.kind == varPerfElapsed && a.kind == varPerfElapsed && b.line > 0 && (a.line == 0 || b.line < a.line) {
		a.line = b.line
	}
	a.origins = append(a.origins, b.origins...)
	a.perfNodes = append(a.perfNodes, b.perfNodes...)
	return a
}

type exprSpec struct {
	numLiterals []string
	unary       string
	binary      string
	call        string
	member      string
	memberObj   string
	arithOps    []string
	clockCall   func(*gotreesitter.Node) varKind
	elapsedCall func(*gotreesitter.Node) bool
	skipCall    func(*gotreesitter.Node) bool
	unwrapKWArg bool
	extra       func(*gotreesitter.Node) exprInfo
}

func (s *scanner) isNumericConst(n *gotreesitter.Node, spec *exprSpec) bool {
	n = s.unwrap(n)
	if n == nil || len(spec.numLiterals) == 0 {
		return false
	}
	switch t := n.Type(s.lang); {
	case slices.Contains(spec.numLiterals, t):
		return true
	case t == "identifier":
		return s.scopes.kindOf(n.Text(s.src)) == varNumeric
	case t == spec.unary:
		op := s.fieldText(n, "operator")
		return (op == "+" || op == "-") && s.isNumericConst(s.field(n, "argument"), spec)
	case t == spec.binary:
		return slices.Contains(spec.arithOps, s.fieldText(n, "operator")) &&
			s.isNumericConst(s.field(n, "left"), spec) && s.isNumericConst(s.field(n, "right"), spec)
	default:
		return false
	}
}

func (s *scanner) clockSubKind(n *gotreesitter.Node, spec *exprSpec, requireTrackedBase bool) varKind {
	n = s.unwrap(n)
	if n == nil || spec.clockCall == nil || n.Type(s.lang) != spec.binary || s.fieldText(n, "operator") != "-" {
		return varNone
	}
	left, right := s.unwrap(s.field(n, "left")), s.unwrap(s.field(n, "right"))
	if left == nil || right == nil {
		return varNone
	}
	elapsedFor := func(a, b varKind) varKind {
		if a == varPerfClock || b == varPerfClock {
			return varPerfElapsed
		}
		return varElapsed
	}
	if ck := spec.clockCall(left); ck != varNone {
		if !requireTrackedBase {
			if !s.isNumericConst(right, spec) {
				return elapsedFor(ck, varNone)
			}
			return varNone
		}
		if s.typ(right) == "identifier" {
			if rk := s.scopes.kindOf(right.Text(s.src)); isClockKind(rk) {
				return elapsedFor(ck, rk)
			}
		}
		return varNone
	}
	if s.typ(left) == "identifier" && s.typ(right) == "identifier" {
		if lk, rk := s.scopes.kindOf(left.Text(s.src)), s.scopes.kindOf(right.Text(s.src)); isClockKind(lk) && isClockKind(rk) {
			return elapsedFor(lk, rk)
		}
	}
	return varNone
}

func (s *scanner) classifyExpr(n *gotreesitter.Node, spec *exprSpec, topLevel, requireTrackedBase bool) exprInfo {
	n = s.unwrap(n)
	if n == nil {
		return exprInfo{}
	}
	if topLevel && spec.clockCall != nil {
		if k := spec.clockCall(n); k != varNone {
			return exprInfo{kind: k}
		}
	}
	if spec.elapsedCall != nil && spec.elapsedCall(n) {
		return exprInfo{kind: varElapsed}
	}
	if k := s.clockSubKind(n, spec, requireTrackedBase); k != varNone {
		if k == varPerfElapsed {
			return exprInfo{kind: varPerfElapsed, line: nodeLine(n), perfNodes: [][2]uint32{nodeSpan(n)}}
		}
		return exprInfo{kind: varElapsed}
	}
	if topLevel && s.isNumericConst(n, spec) {
		return exprInfo{kind: varNumeric}
	}
	switch n.Type(s.lang) {
	case "identifier":
		if e := s.scopes.lookup(n.Text(s.src)); e != nil && isElapsedKind(e.kind) {
			return exprInfo{kind: varElapsed, origins: []*varEntry{e}}
		}
	case spec.unary:
		if op := s.fieldText(n, "operator"); op == "+" || op == "-" || spec.memberObj == "value" {
			arg := s.field(n, "argument")
			if arg == nil {
				arg = s.field(n, "value")
			}
			if arg == nil {
				arg = s.child(n, 0)
			}
			return s.classifyExpr(arg, spec, false, requireTrackedBase)
		}
	case spec.binary:
		if slices.Contains(spec.arithOps, s.fieldText(n, "operator")) {
			return mergeExprInfo(
				s.classifyExpr(s.field(n, "left"), spec, false, requireTrackedBase),
				s.classifyExpr(s.field(n, "right"), spec, false, requireTrackedBase),
			)
		}
	case spec.call:
		if spec.skipCall != nil && spec.skipCall(n) {
			return exprInfo{}
		}
		var res exprInfo
		if fn := s.unwrap(s.field(n, "function")); s.typ(fn) == spec.member {
			res = mergeExprInfo(res, s.classifyExpr(s.field(fn, spec.memberObj), spec, false, requireTrackedBase))
		}
		for arg := range s.named(s.field(n, "arguments")) {
			if spec.unwrapKWArg && s.typ(arg) == "keyword_argument" {
				arg = s.field(arg, "value")
			}
			res = mergeExprInfo(res, s.classifyExpr(arg, spec, false, requireTrackedBase))
		}
		return res
	default:
		if spec.extra != nil {
			return spec.extra(n)
		}
	}
	return exprInfo{}
}

// --- TypeScript / TSX / JavaScript ---

func (s *scanner) tsTerminates(n *gotreesitter.Node) bool {
	switch s.typ(n) {
	case "break_statement", "return_statement", "throw_statement", "continue_statement":
		return true
	case "statement_block", "switch_case", "switch_default":
		valNode := s.field(n, "value")
		for ch := range s.named(n) {
			if ch != valNode && s.tsTerminates(ch) {
				return true
			}
		}
	case "if_statement":
		alt := s.field(n, "alternative")
		if s.typ(alt) == "else_clause" {
			alt = s.child(alt, 0)
		}
		return alt != nil && s.tsTerminates(s.field(n, "consequence")) && s.tsTerminates(alt)
	}
	return false
}

func (s *scanner) scanTS(root *gotreesitter.Node) {
	const (
		tsAssertMsg  = "wall-clock duration assertion in unit/browser test; assert deterministic state, markers, or cancellation instead"
		tsMeasureMsg = "performance.now() elapsed timing measurement in unit/browser test; move benchmarks out of default CI tests"
	)

	s.onPerf = func(line int) { s.add(line, "wall-clock-measure", tsMeasureMsg) }
	claimedPerf := map[[2]uint32]bool{}

	type tsAssertKind uint8
	const (
		tsAssertNone tsAssertKind = iota
		tsAssertPair
		tsAssertCond
		tsAssertExpectOnly
	)
	parseAssert := func(n *gotreesitter.Node) (kind tsAssertKind, lhs, rhs, args *gotreesitter.Node, tail int) {
		if s.typ(n) != "call_expression" {
			return tsAssertNone, nil, nil, nil, 0
		}
		fn, args := s.unwrap(s.field(n, "function")), s.field(n, "arguments")
		switch s.typ(fn) {
		case "identifier":
			if s.text(fn) == "assert" {
				return tsAssertCond, s.child(args, 0), nil, args, 1
			}
			if s.text(fn) == "expect" {
				return tsAssertExpectOnly, nil, nil, args, 0
			}
		case "member_expression":
			obj, prop := s.unwrap(s.field(fn, "object")), s.fieldText(fn, "property")
			if s.text(obj) == "assert" {
				if slices.Contains(tsAssertCmpMethods, prop) {
					return tsAssertPair, s.child(args, 0), s.child(args, 1), args, 2
				}
				if prop == "ok" {
					return tsAssertCond, s.child(args, 0), nil, args, 1
				}
			}
			if slices.Contains(tsExpectCmpMethods, prop) && s.typ(obj) == "call_expression" &&
				s.text(s.unwrap(s.field(obj, "function"))) == "expect" {
				return tsAssertPair, s.child(s.field(obj, "arguments"), 0), s.child(args, 0), args, 1
			}
		}
		return tsAssertNone, nil, nil, nil, 0
	}

	tsSpec := &exprSpec{
		numLiterals: []string{"number"},
		unary:       "unary_expression",
		binary:      "binary_expression",
		call:        "call_expression",
		member:      "member_expression",
		memberObj:   "object",
		arithOps:    []string{"+", "-", "*", "/", "%", "**"},
		clockCall: func(n *gotreesitter.Node) varKind {
			n = s.unwrap(n)
			fn := s.unwrap(s.field(n, "function"))
			if s.typ(n) != "call_expression" || s.typ(fn) != "member_expression" || s.fieldText(fn, "property") != "now" {
				return varNone
			}
			switch s.fieldText(fn, "object") {
			case "performance":
				return varPerfClock
			case "Date":
				return varClock
			default:
				return varNone
			}
		},
		skipCall: func(n *gotreesitter.Node) bool {
			k, _, _, _, _ := parseAssert(n)
			return k != tsAssertNone
		},
	}

	assertedElapsed := func(n *gotreesitter.Node) bool {
		info := s.classifyExpr(n, tsSpec, false, false)
		for _, e := range info.origins {
			e.markReported()
		}
		return isElapsedKind(info.kind)
	}

	var condHasElapsedCmp func(*gotreesitter.Node) bool
	condHasElapsedCmp = func(n *gotreesitter.Node) bool {
		n = s.unwrap(n)
		switch s.typ(n) {
		case "unary_expression":
			return s.fieldText(n, "operator") == "!" && condHasElapsedCmp(s.field(n, "argument"))
		case "binary_expression":
			switch s.fieldText(n, "operator") {
			case "&&", "||":
				l, r := condHasElapsedCmp(s.field(n, "left")), condHasElapsedCmp(s.field(n, "right"))
				return l || r
			case "<", "<=", ">", ">=":
				l, r := assertedElapsed(s.field(n, "left")), assertedElapsed(s.field(n, "right"))
				return l || r
			}
		}
		return false
	}

	claimRHS := func(valNode *gotreesitter.Node, line int) (exprInfo, int) {
		info := s.classifyExpr(valNode, tsSpec, true, true)
		if info.kind == varPerfElapsed {
			if info.line > 0 {
				line = info.line
			}
			for _, span := range info.perfNodes {
				claimedPerf[span] = true
			}
		}
		return info, line
	}

	var walk func(*gotreesitter.Node)
	var bindPattern func(n *gotreesitter.Node, line int, mode bindMode)
	bindPattern = func(n *gotreesitter.Node, line int, mode bindMode) {
		switch s.typ(n) {
		case "identifier", "shorthand_property_identifier_pattern":
			s.bind(mode, s.text(n), varNone, line, nil)
		case "required_parameter", "optional_parameter":
			walk(s.field(n, "value"))
			bindPattern(s.field(n, "pattern"), line, mode)
		case "assignment_pattern", "object_assignment_pattern":
			walk(s.field(n, "right"))
			bindPattern(s.field(n, "left"), line, mode)
		case "pair_pattern":
			if key := s.field(n, "key"); s.typ(key) == "computed_property_name" {
				walk(key)
			}
			bindPattern(s.field(n, "value"), line, mode)
		case "computed_property_name", "member_expression", "subscript_expression":
			walk(n)
		case "rest_pattern", "array_pattern", "object_pattern", "formal_parameters":
			for ch := range s.named(n) {
				bindPattern(ch, line, mode)
			}
		}
	}

	walk = func(n *gotreesitter.Node) {
		if n == nil {
			return
		}
		switch s.typ(n) {
		case "comment":
			return

		case "statement_block":
			s.scoped(frameBlock, func() { s.walkBody(n, "statement_block", walk) })
			return

		case "function_declaration", "function_expression", "generator_function",
			"generator_function_declaration", "arrow_function", "method_definition", "catch_clause":
			fk := frameFunc
			if s.typ(n) == "catch_clause" {
				fk = frameBlock
			}
			s.scoped(fk, func() {
				params := s.field(n, "parameters")
				if params == nil {
					params = s.field(n, "parameter")
				}
				bindPattern(params, nodeLine(n), bindBlock)
				s.walkBody(s.field(n, "body"), "statement_block", walk)
			})
			return

		case "if_statement", "ternary_expression":
			walk(s.field(n, "condition"))
			s.walkIf(s.field(n, "consequence"), s.field(n, "alternative"), walk)
			return

		case "switch_statement":
			walk(s.field(n, "value"))
			body := s.field(n, "body")
			if body == nil {
				return
			}
			base := s.scopes.clone()
			s.condBases = append(s.condBases, base)
			var branches []scopeStack
			var ft scopeStack
			hasDefault := false
			for ch := range s.named(body) {
				typ := s.typ(ch)
				if typ != "switch_case" && typ != "switch_default" {
					continue
				}
				hasDefault = hasDefault || typ == "switch_default"
				if ft != nil {
					s.mergeBranches(base, []scopeStack{base, ft})
				} else {
					s.scopes = base.clone()
				}
				walk(ch)
				if s.tsTerminates(ch) {
					branches, ft = append(branches, s.scopes), nil
				} else {
					if s.hasNodeBefore(ch, "break_statement", tsBreakBarriers...) {
						branches = append(branches, base)
					}
					ft = s.scopes
				}
			}
			if ft != nil {
				branches = append(branches, ft)
			}
			s.condBases = s.condBases[:len(s.condBases)-1]
			if !hasDefault {
				branches = append(branches, base)
			}
			s.mergeBranches(base, branches)
			return

		case "for_statement":
			s.scoped(frameBlock, func() {
				walk(s.field(n, "initializer"))
				walk(s.field(n, "condition"))
				s.walkBranches(true, func() {
					walk(s.field(n, "body"))
					walk(s.field(n, "increment"))
				})
			})
			return

		case "for_in_statement":
			walk(s.field(n, "right"))
			s.walkBranches(true, func() {
				s.scoped(frameBlock, func() {
					mode := bindAssign
					if k := s.field(n, "kind"); k != nil {
						mode = bindBlock
						if s.text(k) == "var" {
							mode = bindFunc
						}
					}
					bindPattern(s.field(n, "left"), nodeLine(n), mode)
					s.walkBody(s.field(n, "body"), "statement_block", walk)
				})
			})
			return

		case "while_statement":
			walk(s.field(n, "condition"))
			s.walkBranches(true, func() { walk(s.field(n, "body")) })
			return

		case "lexical_declaration", "variable_declaration":
			mode := bindBlock
			if s.typ(n) == "variable_declaration" {
				mode = bindFunc
			}
			for decl := range s.named(n) {
				if s.typ(decl) != "variable_declarator" {
					continue
				}
				nameNode, valNode := s.field(decl, "name"), s.field(decl, "value")
				if s.typ(nameNode) == "identifier" {
					info, line := claimRHS(valNode, nodeLine(decl))
					s.bind(mode, s.text(nameNode), info.kind, line, info.origins)
					walk(valNode)
				} else {
					walk(valNode)
					bindPattern(nameNode, nodeLine(decl), mode)
				}
			}
			return

		case "assignment_expression":
			op, left, right := s.field(n, "operator"), s.field(n, "left"), s.field(n, "right")
			if (op == nil || s.text(op) == "=") && left != nil {
				switch s.typ(left) {
				case "identifier":
					info, line := claimRHS(right, nodeLine(n))
					walk(right)
					s.bind(bindAssign, s.text(left), info.kind, line, info.origins)
					return
				case "array_pattern", "object_pattern":
					walk(right)
					bindPattern(left, nodeLine(n), bindAssign)
					return
				}
			}

		case "call_expression":
			kind, lhs, rhs, args, tail := parseAssert(n)
			hit := false
			if kind == tsAssertPair && lhs != nil {
				l, r := assertedElapsed(lhs), rhs != nil && assertedElapsed(rhs)
				hit = l || r
			} else if kind == tsAssertCond && lhs != nil {
				hit = condHasElapsedCmp(lhs)
			}
			if hit {
				s.add(nodeLine(n), "wall-clock-assertion", tsAssertMsg)
				if args != nil {
					for i := tail; i < args.NamedChildCount(); i++ {
						walk(args.NamedChild(i))
					}
				}
				return
			}

		case "binary_expression":
			if s.clockSubKind(n, tsSpec, true) == varPerfElapsed {
				if !claimedPerf[nodeSpan(n)] {
					s.add(nodeLine(n), "wall-clock-measure", tsMeasureMsg)
				}
				return
			}
			if op := s.fieldText(n, "operator"); op == "&&" || op == "||" || op == "??" {
				walk(s.field(n, "left"))
				s.walkBranches(true, func() { walk(s.field(n, "right")) })
				return
			}
		}

		for ch := range s.named(n) {
			walk(ch)
		}
	}

	walk(root)
	s.drainAll()
}

// --- Python ---

func (s *scanner) scanPython(root *gotreesitter.Node) {
	const (
		pyAssertMsg = "wall-clock duration assertion in a unit test; assert deterministic behavior, markers, or retry counts instead"
		pyMemMsg    = "tracemalloc probes process-global memory in a unit test; use weakref/gc or a dedicated benchmark instead"
	)

	s.bind(bindBlock, "time", varTimeMod, 0, nil)
	pySpec := &exprSpec{
		numLiterals: []string{"integer", "float"},
		unary:       "unary_operator",
		binary:      "binary_operator",
		call:        "call",
		member:      "attribute",
		memberObj:   "object",
		arithOps:    []string{"+", "-", "*", "/", "//", "%", "**"},
		unwrapKWArg: true,
		clockCall: func(n *gotreesitter.Node) varKind {
			n = s.unwrap(n)
			if s.typ(n) != "call" {
				return varNone
			}
			fn := s.field(n, "function")
			if s.typ(fn) == "attribute" {
				if obj := s.field(fn, "object"); s.typ(obj) == "identifier" &&
					s.scopes.kindOf(s.text(obj)) == varTimeMod && slices.Contains(pyClockFuncNames, s.fieldText(fn, "attribute")) {
					return varClock
				}
			} else if s.typ(fn) == "identifier" && s.scopes.kindOf(s.text(fn)) == varClockFunc {
				return varClock
			}
			return varNone
		},
	}

	hasClockDelta := func(n *gotreesitter.Node) bool {
		return s.anyNamed(n, func(sub *gotreesitter.Node) bool { return s.clockSubKind(sub, pySpec, false) != varNone })
	}
	hasElapsedVar := func(n *gotreesitter.Node) bool {
		return s.hasElapsedInSubtree(n, "identifier", "attribute", "object", []string{"string", "concatenated_string"}, nil)
	}

	var bindParams func(*gotreesitter.Node)
	bindParams = func(n *gotreesitter.Node) {
		switch s.typ(n) {
		case "identifier":
			s.bind(bindBlock, s.text(n), varNone, 0, nil)
		case "default_parameter", "typed_default_parameter":
			bindParams(s.field(n, "name"))
		case "typed_parameter":
			bindParams(s.child(n, 0))
		case "list_splat_pattern", "dictionary_splat_pattern", "parameters", "lambda_parameters", "tuple_pattern", "list_pattern":
			for ch := range s.named(n) {
				bindParams(ch)
			}
		}
	}

	type pyAssign struct {
		name string
		kind varKind
	}
	var collectAssigns func(left, right *gotreesitter.Node, out *[]pyAssign)
	collectAssigns = func(left, right *gotreesitter.Node, out *[]pyAssign) {
		left, right = s.unwrap(left), s.unwrap(right)
		switch s.typ(left) {
		case "identifier":
			*out = append(*out, pyAssign{name: s.text(left), kind: s.classifyExpr(right, pySpec, true, true).kind})
		case "pattern_list", "tuple_pattern", "list_pattern", "list_splat_pattern":
			if s.typ(left) != "list_splat_pattern" && right != nil &&
				slices.Contains([]string{"tuple", "list", "expression_list"}, s.typ(right)) &&
				left.NamedChildCount() == right.NamedChildCount() {
				splat := false
				for i := range left.NamedChildCount() {
					if s.typ(left.NamedChild(i)) == "list_splat_pattern" || s.typ(right.NamedChild(i)) == "list_splat" {
						splat = true
						break
					}
				}
				if !splat {
					for i := range left.NamedChildCount() {
						collectAssigns(left.NamedChild(i), right.NamedChild(i), out)
					}
					return
				}
			}
			for ch := range s.named(left) {
				collectAssigns(ch, nil, out)
			}
		}
	}
	assignTarget := func(left, right *gotreesitter.Node) {
		var updates []pyAssign
		collectAssigns(left, right, &updates)
		for _, u := range updates {
			s.bind(bindBlock, u.name, u.kind, 0, nil)
		}
	}

	importEntry := func(ch *gotreesitter.Node) (orig, bound string) {
		switch s.typ(ch) {
		case "dotted_name":
			name := s.text(ch)
			return name, name
		case "aliased_import":
			return s.fieldText(ch, "name"), s.fieldText(ch, "alias")
		default:
			return "", ""
		}
	}
	checkTracemalloc := func(name string, line int) bool {
		if name == "tracemalloc" || strings.HasPrefix(name, "tracemalloc.") {
			s.add(line, "memory-probe", pyMemMsg)
			return true
		}
		return false
	}

	var walk func(*gotreesitter.Node)
	walk = func(n *gotreesitter.Node) {
		if n == nil {
			return
		}
		switch s.typ(n) {
		case "comment", "string", "concatenated_string":
			return

		case "function_definition", "class_definition", "lambda":
			fk := frameFunc
			if s.typ(n) == "class_definition" {
				fk = frameClass
			}
			s.scoped(fk, func() {
				bindParams(s.field(n, "parameters"))
				walk(s.field(n, "body"))
			})
			return

		case "if_statement":
			walk(s.field(n, "condition"))
			fns, hasElse := []func(){func() { walk(s.field(n, "consequence")) }}, false
			for ch := range s.named(n) {
				c := ch
				switch s.typ(c) {
				case "elif_clause":
					fns = append(fns, func() { walk(s.field(c, "condition")); walk(s.field(c, "consequence")) })
				case "else_clause":
					hasElse = true
					fns = append(fns, func() { walk(s.field(c, "body")) })
				}
			}
			s.walkBranches(!hasElse, fns...)
			return

		case "for_statement", "while_statement":
			isFor := s.typ(n) == "for_statement"
			if isFor {
				walk(s.field(n, "right"))
			} else {
				walk(s.field(n, "condition"))
			}
			base := s.scopes.clone()
			if isFor {
				assignTarget(s.field(n, "left"), nil)
			}
			body := s.field(n, "body")
			walk(body)
			afterBody := s.scopes
			s.mergeBranches(base, []scopeStack{base, afterBody})
			if alt := s.field(n, "alternative"); alt != nil {
				walk(alt)
				if s.hasNodeBefore(body, "break_statement", pyBreakBarriers...) {
					s.mergeBranches(base, []scopeStack{afterBody, s.scopes})
				}
			}
			return

		case "import_statement":
			line := nodeLine(n)
			for ch := range s.named(n) {
				if orig, bound := importEntry(ch); orig != "" && !checkTracemalloc(orig, line) && orig == "time" && bound != "" {
					s.bind(bindBlock, bound, varTimeMod, 0, nil)
				}
			}
			return

		case "import_from_statement":
			mod := s.field(n, "module_name")
			if mod == nil || checkTracemalloc(s.text(mod), nodeLine(n)) || s.text(mod) != "time" {
				return
			}
			for ch := range s.named(n) {
				if orig, bound := importEntry(ch); ch != mod && bound != "" && slices.Contains(pyClockFuncNames, orig) {
					s.bind(bindBlock, bound, varClockFunc, 0, nil)
				}
			}
			return

		case "assignment":
			left, right := s.field(n, "left"), s.field(n, "right")
			walk(right)
			assignTarget(left, right)
			return

		case "assert_statement":
			if cond := s.child(n, 0); cond != nil && (hasClockDelta(cond) || s.hasOrderCmp(cond, "comparison_operator", hasElapsedVar)) {
				s.add(nodeLine(n), "wall-clock-assertion", pyAssertMsg)
			}

		case "call":
			if fn := s.field(n, "function"); s.typ(fn) == "attribute" {
				if s.fieldText(fn, "object") == "tracemalloc" {
					s.add(nodeLine(n), "memory-probe", pyMemMsg)
					return
				}
				if slices.Contains(pyAssertMethods, s.fieldText(fn, "attribute")) {
					checked := 0
					for arg := range s.named(s.field(n, "arguments")) {
						if s.typ(arg) == "keyword_argument" {
							continue
						}
						if checked >= 2 {
							break
						}
						checked++
						if hasClockDelta(arg) || hasElapsedVar(arg) {
							s.add(nodeLine(n), "wall-clock-assertion", pyAssertMsg)
							return
						}
					}
				}
			}
		}

		for ch := range s.named(n) {
			walk(ch)
		}
	}

	walk(root)
}

// --- Rust ---

func (s *scanner) scanRust(root *gotreesitter.Node, inTestsDir bool) {
	const rustAssertMsg = "wall-clock Instant::elapsed() assertion in a Rust test; assert deterministic state, markers, or injected deadlines instead"

	walkedBlocks := map[[2]uint32]bool{}
	inTest := inTestsDir

	var isElapsedCall func(*gotreesitter.Node) bool
	isElapsedCall = func(n *gotreesitter.Node) bool {
		n = s.unwrap(n)
		fn := s.field(n, "function")
		if s.typ(n) != "call_expression" || s.typ(fn) != "field_expression" {
			return false
		}
		name := s.fieldText(fn, "field")
		return name == "elapsed" || (slices.Contains(rustDurationMethods, name) && isElapsedCall(s.field(fn, "value")))
	}

	var walk func(*gotreesitter.Node)
	var rustSpec *exprSpec
	rustSpec = &exprSpec{
		unary:       "unary_expression",
		binary:      "binary_expression",
		call:        "call_expression",
		member:      "field_expression",
		memberObj:   "value",
		arithOps:    []string{"+", "-", "*", "/", "%"},
		elapsedCall: isElapsedCall,
		extra: func(n *gotreesitter.Node) exprInfo {
			switch s.typ(n) {
			case "type_cast_expression", "try_expression":
				val := s.field(n, "value")
				if val == nil {
					val = s.child(n, 0)
				}
				return s.classifyExpr(val, rustSpec, false, true)
			case "block":
				walkedBlocks[nodeSpan(n)] = true
				var res exprInfo
				s.scoped(frameBlock, func() {
					lastIdx := -1
					for i := n.NamedChildCount() - 1; i >= 0; i-- {
						if t := s.typ(n.NamedChild(i)); t != "" && t != "line_comment" && t != "block_comment" {
							lastIdx = i
							break
						}
					}
					var tail *gotreesitter.Node
					for i := range n.NamedChildCount() {
						ch := n.NamedChild(i)
						if ch == nil {
							continue
						}
						if i == lastIdx && s.typ(ch) != "expression_statement" && s.typ(ch) != "let_declaration" {
							tail = ch
							break
						}
						walk(ch)
					}
					if tail != nil {
						res = s.classifyExpr(tail, rustSpec, false, true)
						walk(tail)
					}
				})
				return res
			}
			return exprInfo{}
		},
	}

	var bindPattern func(n *gotreesitter.Node, line int)
	bindPattern = func(n *gotreesitter.Node, line int) {
		switch s.typ(n) {
		case "identifier", "shorthand_field_identifier":
			if name := s.text(n); name != "self" && name != "_" {
				s.bind(bindBlock, name, varNone, line, nil)
			}
		case "parameter", "field_pattern":
			if p := s.field(n, "pattern"); p != nil {
				bindPattern(p, line)
				return
			}
			fallthrough
		case "mut_pattern", "ref_pattern", "reference_pattern",
			"parameters", "closure_parameters", "tuple_pattern", "match_pattern",
			"slice_pattern", "struct_pattern", "tuple_struct_pattern", "captured_pattern":
			for ch := range s.named(n) {
				bindPattern(ch, line)
			}
		}
	}

	assertHasElapsed := func(tt *gotreesitter.Node) bool {
		hasCmp, hasElapsed := false, false
		var scanTree func(tree *gotreesitter.Node, topLevel bool)
		scanTree = func(tree *gotreesitter.Node, topLevel bool) {
			for i := range tree.ChildCount() {
				ch := tree.Child(i)
				if ch == nil {
					continue
				}
				txt := s.text(ch)
				if !ch.IsNamed() {
					if topLevel && txt == "," {
						return
					}
					hasCmp = hasCmp || isComparisonOp(txt)
					continue
				}
				switch s.typ(ch) {
				case "token_tree":
					scanTree(ch, false)
				case "identifier":
					prevTxt := ""
					if i > 0 {
						prevTxt = s.text(tree.Child(i - 1))
					}
					if txt == "elapsed" && prevTxt == "." {
						for j := i + 1; j < tree.ChildCount(); j++ {
							next := tree.Child(j)
							if nt := s.typ(next); next == nil || nt == "line_comment" || nt == "block_comment" {
								continue
							} else if nt == "token_tree" && strings.HasPrefix(s.text(next), "(") {
								hasElapsed = true
							}
							break
						}
					} else if prevTxt != "." && prevTxt != "::" && s.scopes.kindOf(txt) == varElapsed {
						hasElapsed = true
					}
				}
			}
		}
		scanTree(tt, true)
		return hasCmp && hasElapsed
	}

	walkRustDecls := func(n *gotreesitter.Node) {
		pendingTest := false
		for ch := range s.named(n) {
			switch typ := s.typ(ch); typ {
			case "line_comment", "block_comment":
			case "attribute_item":
				if txt := s.text(ch); rustCfgTestRE.MatchString(txt) || rustTestAttrRE.MatchString(txt) {
					pendingTest = true
				}
			default:
				saved := inTest
				if pendingTest && (typ == "mod_item" || typ == "function_item" || typ == "impl_item") {
					inTest = true
				}
				pendingTest = false
				walk(ch)
				inTest = saved
			}
		}
	}

	walkBlockBody := func(body *gotreesitter.Node) {
		if s.typ(body) == "block" {
			if !walkedBlocks[nodeSpan(body)] {
				walkRustDecls(body)
			}
			return
		}
		walk(body)
	}

	walkLetBody := func(letPat, body *gotreesitter.Node, line int) func() {
		return func() {
			if letPat == nil {
				walk(body)
				return
			}
			s.scoped(frameBlock, func() { bindPattern(letPat, line); walkBlockBody(body) })
		}
	}

	walk = func(n *gotreesitter.Node) {
		if n == nil {
			return
		}
		switch s.typ(n) {
		case "line_comment", "block_comment", "string_literal", "raw_string_literal":
			return
		case "source_file", "declaration_list":
			walkRustDecls(n)
			return
		case "block":
			if !walkedBlocks[nodeSpan(n)] {
				s.scoped(frameBlock, func() { walkRustDecls(n) })
			}
			return
		case "function_item", "closure_expression":
			s.scoped(frameFunc, func() {
				bindPattern(s.field(n, "parameters"), nodeLine(n))
				walkBlockBody(s.field(n, "body"))
			})
			return
		case "if_expression", "while_expression":
			cond := s.field(n, "condition")
			var letPat *gotreesitter.Node
			if s.typ(cond) == "let_condition" {
				walk(s.field(cond, "value"))
				letPat = s.field(cond, "pattern")
			} else {
				walk(cond)
			}
			if s.typ(n) == "while_expression" {
				s.walkBranches(true, walkLetBody(letPat, s.field(n, "body"), nodeLine(n)))
				return
			}
			alt := s.field(n, "alternative")
			fns := []func(){walkLetBody(letPat, s.field(n, "consequence"), nodeLine(n))}
			if alt != nil {
				fns = append(fns, func() { walk(alt) })
			}
			s.walkBranches(alt == nil, fns...)
			return
		case "match_expression":
			walk(s.field(n, "value"))
			var fns []func()
			for ch := range s.named(s.field(n, "body")) {
				if s.typ(ch) != "match_arm" {
					continue
				}
				arm := ch
				fns = append(fns, func() {
					s.scoped(frameBlock, func() { bindPattern(s.field(arm, "pattern"), nodeLine(arm)); walk(arm) })
				})
			}
			if len(fns) > 0 {
				s.walkBranches(false, fns...)
			}
			return
		case "for_expression":
			walk(s.field(n, "value"))
			s.walkBranches(true, walkLetBody(s.field(n, "pattern"), s.field(n, "body"), nodeLine(n)))
			return
		case "let_declaration":
			if !inTest {
				return
			}
			pat, val := s.field(n, "pattern"), s.field(n, "value")
			kind := s.classifyExpr(val, rustSpec, true, true).kind
			walk(val)
			single := pat
			if s.typ(single) == "mut_pattern" && single.NamedChildCount() == 1 {
				single = single.NamedChild(0)
			}
			if s.typ(single) == "identifier" {
				s.bind(bindBlock, s.text(single), kind, nodeLine(n), nil)
			} else {
				bindPattern(pat, nodeLine(n))
			}
			return
		case "assignment_expression":
			if !inTest {
				return
			}
			left, right := s.field(n, "left"), s.field(n, "right")
			kind := s.classifyExpr(right, rustSpec, true, true).kind
			walk(right)
			if s.typ(left) == "identifier" {
				s.bind(bindAssign, s.text(left), kind, nodeLine(n), nil)
			}
			return
		case "macro_invocation":
			if !inTest {
				return
			}
			if mac := s.fieldText(n, "macro"); mac == "assert" || mac == "debug_assert" {
				for ch := range s.named(n) {
					if s.typ(ch) == "token_tree" {
						if assertHasElapsed(ch) {
							s.add(nodeLine(n), "wall-clock-assertion", rustAssertMsg)
						}
						break
					}
				}
			}
			return
		}

		for ch := range s.named(n) {
			walk(ch)
		}
	}

	walk(root)
}

// --- Swift ---

func (s *scanner) scanSwift(root *gotreesitter.Node) {
	const (
		swiftAssertMsg  = "wall-clock duration assertion in a Swift unit test; assert deterministic state or errors instead"
		swiftMeasureMsg = "ContinuousClock/SuspendingClock measure in a Swift unit test; move timing measurements out of unit tests"
	)

	isClockType := func(name string) bool { return name == "ContinuousClock" || name == "SuspendingClock" }
	isClockNow := func(n *gotreesitter.Node) bool {
		return s.typ(n) == "navigation_expression" &&
			isClockType(s.text(s.child(n, 0))) && strings.TrimPrefix(s.text(s.child(n, 1)), ".") == "now"
	}
	isClockMeasure := func(n *gotreesitter.Node) bool {
		nav := s.child(n, 0)
		return s.typ(n) == "call_expression" && s.typ(nav) == "navigation_expression" &&
			strings.TrimPrefix(s.text(s.child(nav, 1)), ".") == "measure" &&
			s.typ(s.child(nav, 0)) == "call_expression" && isClockType(s.text(s.child(s.child(nav, 0), 0)))
	}
	isClockDelta := func(n *gotreesitter.Node) bool {
		if s.typ(n) != "additive_expression" || n.NamedChildCount() < 2 || !s.hasUnnamed(n, func(t string) bool { return t == "-" }) {
			return false
		}
		left, right := s.child(n, 0), s.child(n, 1)
		return isClockNow(left) || (s.typ(left) == "simple_identifier" && s.typ(right) == "simple_identifier" &&
			isClockKind(s.scopes.kindOf(s.text(left))) && isClockKind(s.scopes.kindOf(s.text(right))))
	}
	classifySwift := func(n *gotreesitter.Node) varKind {
		switch {
		case isClockMeasure(n), isClockDelta(n):
			return varElapsed
		case isClockNow(n):
			return varClock
		default:
			return varNone
		}
	}
	nodeHasElapsed := func(n *gotreesitter.Node) bool {
		return s.hasElapsedInSubtree(n, "simple_identifier", "navigation_expression", "", nil, func(sub *gotreesitter.Node) bool {
			return isClockDelta(sub) || isClockMeasure(sub)
		})
	}
	valueArgs := func(call *gotreesitter.Node) []*gotreesitter.Node {
		var args []*gotreesitter.Node
		for ch := range s.named(call) {
			if s.typ(ch) != "call_suffix" {
				continue
			}
			for va := range s.named(ch) {
				if s.typ(va) == "value_arguments" {
					for arg := range s.named(va) {
						if s.typ(arg) == "value_argument" {
							args = append(args, arg)
						}
					}
				}
			}
		}
		return args
	}

	var bindPattern func(n *gotreesitter.Node, line int)
	bindPattern = func(n *gotreesitter.Node, line int) {
		if s.typ(n) == "simple_identifier" {
			if name := s.text(n); name != "_" {
				s.bind(bindBlock, name, varNone, line, nil)
			}
			return
		}
		for ch := range s.named(n) {
			bindPattern(ch, line)
		}
	}

	var walk func(*gotreesitter.Node)
	walk = func(n *gotreesitter.Node) {
		if n == nil {
			return
		}
		switch s.typ(n) {
		case "comment", "multiline_comment", "line_string_literal", "multi_line_string_literal":
			return
		case "function_declaration", "init_declaration":
			s.scoped(frameFunc, func() {
				line := nodeLine(n)
				for ch := range s.named(n) {
					switch s.typ(ch) {
					case "parameter":
						// In Swift `func f(external internal: Type)`, the last
						// `simple_identifier` child of `parameter` is the local name.
						localName := ""
						for id := range s.named(ch) {
							if s.typ(id) == "simple_identifier" {
								localName = s.text(id)
							}
						}
						if localName != "" && localName != "_" {
							s.bind(bindBlock, localName, varNone, line, nil)
						}
					case "function_body":
						walk(ch)
					}
				}
			})
			return
		case "lambda_literal":
			s.scoped(frameFunc, func() {
				line := nodeLine(n)
				for ch := range s.named(n) {
					switch s.typ(ch) {
					case "lambda_function_type":
						s.anyNamed(ch, func(sub *gotreesitter.Node) bool {
							if s.typ(sub) == "lambda_parameter" {
								bindPattern(sub, line)
							}
							return false
						})
					case "capture_list":
					default:
						walk(ch)
					}
				}
			})
			return
		case "if_statement":
			var cons, alt *gotreesitter.Node
			sawElse := false
			for ch := range s.named(n) {
				switch typ := s.typ(ch); {
				case typ == "else":
					sawElse = true
				case sawElse:
					alt = ch
				case typ == "statements" && cons == nil:
					cons = ch
				default:
					walk(ch)
				}
			}
			s.walkIf(cons, alt, walk)
			return
		case "switch_statement":
			var fns []func()
			hasDefault := false
			for ch := range s.named(n) {
				if s.typ(ch) == "switch_entry" {
					e := ch
					hasDefault = hasDefault || s.anyNamed(ch, func(sub *gotreesitter.Node) bool { return s.typ(sub) == "default_keyword" })
					fns = append(fns, func() { walk(e) })
				} else {
					walk(ch)
				}
			}
			s.walkBranches(!hasDefault, fns...)
			return
		case "for_statement":
			item, coll := s.field(n, "item"), s.field(n, "collection")
			walk(coll)
			s.walkBranches(true, func() {
				s.scoped(frameBlock, func() {
					bindPattern(item, nodeLine(n))
					for ch := range s.named(n) {
						if ch != item && ch != coll {
							walk(ch)
						}
					}
				})
			})
			return
		case "while_statement":
			var body *gotreesitter.Node
			for ch := range s.named(n) {
				if s.typ(ch) == "statements" && body == nil {
					body = ch
				} else {
					walk(ch)
				}
			}
			s.walkBranches(true, func() { walk(body) })
			return
		case "statements":
			s.scoped(frameBlock, func() { s.walkBody(n, "statements", walk) })
			return
		case "property_declaration":
			var name string
			var val *gotreesitter.Node
			for ch := range s.named(n) {
				switch s.typ(ch) {
				case "pattern":
					name = strings.TrimSpace(s.text(ch))
				case "value_binding_pattern", "modifiers", "type_annotation":
				default:
					val = ch
				}
			}
			if name != "" {
				s.bind(bindBlock, name, classifySwift(val), nodeLine(n), nil)
			}
			walk(val)
			return
		case "assignment":
			if lhs, rhs := s.child(n, 0), s.child(n, 1); lhs != nil && rhs != nil {
				walk(rhs)
				s.bind(bindAssign, strings.TrimSpace(s.text(lhs)), classifySwift(rhs), nodeLine(n), nil)
				return
			}
		case "macro_invocation", "call_expression":
			if s.typ(n) == "call_expression" && isClockMeasure(n) {
				s.add(nodeLine(n), "wall-clock-measure", swiftMeasureMsg)
			} else if cname := s.text(s.child(n, 0)); cname != "" {
				args := valueArgs(n)
				isBoolAssert := (s.typ(n) == "macro_invocation" && cname == "expect") ||
					(s.typ(n) == "call_expression" && cname == "XCTAssertTrue")
				if isBoolAssert && len(args) > 0 && s.hasOrderCmp(args[0], "comparison_expression", nodeHasElapsed) {
					s.add(nodeLine(n), "wall-clock-assertion", swiftAssertMsg)
				} else if s.typ(n) == "call_expression" && slices.Contains(swiftXCTOrderAsserts, cname) &&
					slices.ContainsFunc(args[:min(2, len(args))], nodeHasElapsed) {
					s.add(nodeLine(n), "wall-clock-assertion", swiftAssertMsg)
				}
			}
		}

		for ch := range s.named(n) {
			walk(ch)
		}
	}

	walk(root)
}
