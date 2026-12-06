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
	lines := strings.Split(string(src), "\n")
	var raw []Finding
	switch lang {
	case LangTS:
		if isStandaloneBenchJS(path) {
			return nil
		}
		raw = scanTS(lines)
	case LangPython:
		raw = scanPython(lines)
	case LangRust:
		inTestsDir := strings.Contains("/"+filepath.ToSlash(path), "/tests/")
		raw = scanRust(lines, inTestsDir)
	case LangSwift:
		raw = scanSwift(lines)
	case LangNone:
		return nil
	}
	out := make([]Finding, 0, len(raw))
	for _, f := range raw {
		if !isSuppressed(lines, f.Line, lang) {
			out = append(out, f)
		}
	}
	return out
}

var (
	ignoreSlashRE = regexp.MustCompile(`//\s*kennlint:ignore\s+benchtest\s*:\s*\S`)
	ignoreHashRE  = regexp.MustCompile(`#\s*kennlint:ignore\s+benchtest\s*:\s*\S`)

	// TypeScript / JavaScript patterns.
	tsClockAssignRE   = regexp.MustCompile(`\b(?:const|let|var)\s+([A-Za-z_$][A-Za-z0-9_$]*)\s*=\s*(?:Date|performance)\.now\s*\(\s*\)`)
	tsElapsedAssignRE = regexp.MustCompile(`\b(?:const|let|var)\s+([A-Za-z_$][A-Za-z0-9_$]*)\s*=\s*(?:Date|performance)\.now\s*\(\s*\)\s*-\s*([A-Za-z_$][A-Za-z0-9_$]*)`)
	tsPerfElapsedRE   = regexp.MustCompile(`\bperformance\.now\s*\(\s*\)\s*-\s*([A-Za-z_$][A-Za-z0-9_$]*)`)
	tsInlineExpectRE  = regexp.MustCompile(`\bexpect\s*\([^)]*(?:Date|performance)\.now\s*\(\s*\)\s*-.*\)\s*\.\s*toBe(?:Less|Greater)Than(?:OrEqual)?\b`)
	tsExpectVarRE     = regexp.MustCompile(`\bexpect\s*\(\s*([A-Za-z_$][A-Za-z0-9_$]*)\s*\)\s*\.\s*toBe(?:Less|Greater)Than(?:OrEqual)?\b`)
	tsAssertCompareRE = regexp.MustCompile(`\bassert\.(?:isBelow|isAbove|isAtMost|isAtLeast|ok)\s*\([^)]*(?:Date|performance)\.now\s*\(\s*\)\s*-`)

	// Python patterns.
	pyTracemallocImportRE = regexp.MustCompile(`^\s*(?:import\s+tracemalloc\b|from\s+tracemalloc\s+import\b)`)
	pyTracemallocCallRE   = regexp.MustCompile(`\btracemalloc\.(?:start|get_traced_memory|take_snapshot)\s*\(`)
	pyClockAssignRE       = regexp.MustCompile(`^\s*([A-Za-z_][A-Za-z0-9_]*)\s*=\s*time\.(?:monotonic|perf_counter|time)(?:_ns)?\s*\(\s*\)`)
	pyElapsedAssignRE     = regexp.MustCompile(`^\s*([A-Za-z_][A-Za-z0-9_]*)\s*=\s*time\.(?:monotonic|perf_counter|time)(?:_ns)?\s*\(\s*\)\s*-\s*([A-Za-z_][A-Za-z0-9_]*)`)
	pyAssertInlineRE      = regexp.MustCompile(`\b(?:assert\b|assert(?:Less|Greater)(?:Equal)?\s*\()[^#\n]*time\.(?:monotonic|perf_counter|time)(?:_ns)?\s*\(\s*\)\s*-`)
	pyAssertVarOpRE       = regexp.MustCompile(`\bassert\b[^#\n]*\b([A-Za-z_][A-Za-z0-9_]*)\s*(?:<=|<|>=|>)`)
	pyAssertMethodVarRE   = regexp.MustCompile(`\bassert(?:Less|Greater)(?:Equal)?\s*\(\s*([A-Za-z_][A-Za-z0-9_]*)\b`)

	// Rust patterns.
	rustCfgTestRE       = regexp.MustCompile(`#\[\s*cfg\s*\(\s*test\s*\)\s*\]`)
	rustTestAttrRE      = regexp.MustCompile(`#\[\s*(?:[A-Za-z0-9_:]+::)?test\b`)
	rustElapsedAssignRE = regexp.MustCompile(`\blet\s+(?:mut\s+)?([A-Za-z_][A-Za-z0-9_]*)\s*=[^;]*\.elapsed\s*\(\s*\)`)
	rustInlineAssertRE  = regexp.MustCompile(`\bassert!\s*\([^;]*\.elapsed\s*\(\s*\)\s*(?:<=|<|>=|>)`)
	rustVarAssertRE     = regexp.MustCompile(`\bassert!\s*\(\s*([A-Za-z_][A-Za-z0-9_]*)\s*(?:<=|<|>=|>)`)

	// Swift patterns.
	swiftClockMeasureRE = regexp.MustCompile(`\b(?:ContinuousClock|SuspendingClock)\s*\(\s*\)\s*\.measure\b`)
	swiftClockExpectRE  = regexp.MustCompile(`(?:#expect|XCTAssert(?:True|LessThan|LessThanOrEqual|GreaterThan|GreaterThanOrEqual))\s*\([^)]*(?:ContinuousClock|SuspendingClock)\.now\s*-`)
	swiftClockVarRE     = regexp.MustCompile(`\blet\s+([A-Za-z_][A-Za-z0-9_]*)\s*=\s*(?:ContinuousClock|SuspendingClock)\s*\(\s*\)\s*\.measure\b`)
	swiftElapsedVarRE   = regexp.MustCompile(`\blet\s+([A-Za-z_][A-Za-z0-9_]*)\s*=\s*(?:ContinuousClock|SuspendingClock)\.now\s*-`)
	swiftVarExpectRE    = regexp.MustCompile(`(?:#expect|XCTAssert(?:True|LessThan|LessThanOrEqual|GreaterThan|GreaterThanOrEqual))\s*\(\s*([A-Za-z_][A-Za-z0-9_]*)\s*(?:<=|<|>=|>|,)`)
)

func isSuppressed(lines []string, lineNum int, lang Language) bool {
	re := ignoreSlashRE
	if lang == LangPython {
		re = ignoreHashRE
	}
	if lineNum >= 1 && lineNum <= len(lines) && re.MatchString(lines[lineNum-1]) {
		return true
	}
	if lineNum >= 2 && lineNum-1 <= len(lines) && re.MatchString(lines[lineNum-2]) {
		return true
	}
	return false
}

func stripLineComment(line string, lang Language) string {
	if lang == LangPython {
		before, _, _ := strings.Cut(line, "#")
		return before
	}
	before, _, _ := strings.Cut(line, "//")
	return before
}

func isStandaloneBenchJS(path string) bool {
	slash := strings.ToLower(filepath.ToSlash(path))
	base := filepath.Base(slash)
	return strings.Contains(slash, "/profiling/") ||
		strings.Contains(base, "-bench.") ||
		strings.Contains(base, ".bench.")
}

func scanTS(lines []string) []Finding {
	var findings []Finding
	clockVars := map[string]bool{}
	elapsedVars := map[string]bool{}

	for i, raw := range lines {
		line := stripLineComment(raw, LangTS)
		lineNo := i + 1
		if m := tsElapsedAssignRE.FindStringSubmatch(line); m != nil && clockVars[m[2]] {
			elapsedVars[m[1]] = true
		} else if m := tsClockAssignRE.FindStringSubmatch(line); m != nil {
			clockVars[m[1]] = true
		}

		if tsInlineExpectRE.MatchString(line) || tsAssertCompareRE.MatchString(line) {
			findings = append(findings, Finding{
				Line:    lineNo,
				Rule:    "wall-clock-assertion",
				Message: "wall-clock duration assertion in unit/browser test; assert deterministic state, markers, or cancellation instead",
			})
			continue
		}
		if m := tsExpectVarRE.FindStringSubmatch(line); m != nil && elapsedVars[m[1]] {
			findings = append(findings, Finding{
				Line:    lineNo,
				Rule:    "wall-clock-assertion",
				Message: "wall-clock duration assertion in unit/browser test; assert deterministic state, markers, or cancellation instead",
			})
			continue
		}
		if m := tsPerfElapsedRE.FindStringSubmatch(line); m != nil && clockVars[m[1]] {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "return ") || strings.Contains(trimmed, "resolve(") {
				findings = append(findings, Finding{
					Line:    lineNo,
					Rule:    "wall-clock-measure",
					Message: "performance.now() elapsed timing measurement in unit/browser test; move benchmarks out of default CI tests",
				})
			}
		}
	}
	return findings
}

func scanPython(lines []string) []Finding {
	var findings []Finding
	clockVars := map[string]bool{}
	elapsedVars := map[string]bool{}

	for i, raw := range lines {
		line := stripLineComment(raw, LangPython)
		lineNo := i + 1

		if pyTracemallocImportRE.MatchString(line) || pyTracemallocCallRE.MatchString(line) {
			findings = append(findings, Finding{
				Line:    lineNo,
				Rule:    "memory-probe",
				Message: "tracemalloc probes process-global memory in a unit test; use weakref/gc or a dedicated benchmark instead",
			})
			continue
		}

		if m := pyElapsedAssignRE.FindStringSubmatch(line); m != nil && clockVars[m[2]] {
			elapsedVars[m[1]] = true
		} else if m := pyClockAssignRE.FindStringSubmatch(line); m != nil {
			clockVars[m[1]] = true
		}

		if pyAssertInlineRE.MatchString(line) {
			findings = append(findings, Finding{
				Line:    lineNo,
				Rule:    "wall-clock-assertion",
				Message: "wall-clock duration assertion in a unit test; assert deterministic behavior, markers, or retry counts instead",
			})
			continue
		}
		if m := pyAssertVarOpRE.FindStringSubmatch(line); m != nil && elapsedVars[m[1]] {
			findings = append(findings, Finding{
				Line:    lineNo,
				Rule:    "wall-clock-assertion",
				Message: "wall-clock duration assertion in a unit test; assert deterministic behavior, markers, or retry counts instead",
			})
			continue
		}
		if m := pyAssertMethodVarRE.FindStringSubmatch(line); m != nil && elapsedVars[m[1]] {
			findings = append(findings, Finding{
				Line:    lineNo,
				Rule:    "wall-clock-assertion",
				Message: "wall-clock duration assertion in a unit test; assert deterministic behavior, markers, or retry counts instead",
			})
		}
	}
	return findings
}

func scanRust(lines []string, inTestsDir bool) []Finding {
	var findings []Finding
	inTestSection := inTestsDir
	elapsedVars := map[string]bool{}

	// Join multi-line assert!(...) calls cleanly by tracking a short window.
	for i, raw := range lines {
		line := stripLineComment(raw, LangRust)
		lineNo := i + 1
		if !inTestSection && (rustCfgTestRE.MatchString(line) || rustTestAttrRE.MatchString(line)) {
			inTestSection = true
		}
		if !inTestSection {
			continue
		}
		if m := rustElapsedAssignRE.FindStringSubmatch(line); m != nil {
			elapsedVars[m[1]] = true
		}
		window := line
		if strings.Contains(line, "assert!") && i+1 < len(lines) {
			window = line + " " + stripLineComment(lines[i+1], LangRust)
		}
		if rustInlineAssertRE.MatchString(window) {
			findings = append(findings, Finding{
				Line:    lineNo,
				Rule:    "wall-clock-assertion",
				Message: "wall-clock Instant::elapsed() assertion in a Rust test; assert deterministic state, markers, or injected deadlines instead",
			})
			continue
		}
		if m := rustVarAssertRE.FindStringSubmatch(window); m != nil && elapsedVars[m[1]] {
			findings = append(findings, Finding{
				Line:    lineNo,
				Rule:    "wall-clock-assertion",
				Message: "wall-clock Instant::elapsed() assertion in a Rust test; assert deterministic state, markers, or injected deadlines instead",
			})
		}
	}
	return findings
}

func scanSwift(lines []string) []Finding {
	var findings []Finding
	elapsedVars := map[string]bool{}

	for i, raw := range lines {
		line := stripLineComment(raw, LangSwift)
		lineNo := i + 1
		if m := swiftClockVarRE.FindStringSubmatch(line); m != nil {
			elapsedVars[m[1]] = true
		}
		if m := swiftElapsedVarRE.FindStringSubmatch(line); m != nil {
			elapsedVars[m[1]] = true
		}
		if swiftClockMeasureRE.MatchString(line) {
			findings = append(findings, Finding{
				Line:    lineNo,
				Rule:    "wall-clock-measure",
				Message: "ContinuousClock/SuspendingClock measure in a Swift unit test; move timing measurements out of unit tests",
			})
			continue
		}
		if swiftClockExpectRE.MatchString(line) {
			findings = append(findings, Finding{
				Line:    lineNo,
				Rule:    "wall-clock-assertion",
				Message: "wall-clock duration assertion in a Swift unit test; assert deterministic state or errors instead",
			})
			continue
		}
		if m := swiftVarExpectRE.FindStringSubmatch(line); m != nil && elapsedVars[m[1]] {
			findings = append(findings, Finding{
				Line:    lineNo,
				Rule:    "wall-clock-assertion",
				Message: "wall-clock duration assertion in a Swift unit test; assert deterministic state or errors instead",
			})
		}
	}
	return findings
}
