package benchfiles

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func mustScan(t *testing.T, path, src string) []Finding {
	t.Helper()
	findings, err := Scan(path, []byte(src))
	require.NoError(t, err)
	return findings
}

func TestClassify(t *testing.T) {
	assert.Equal(t, LangTS, Classify("web/src/layout.test.ts"))
	assert.Equal(t, LangTS, Classify("web/tests/perf.spec.ts"))
	assert.Equal(t, LangTS, Classify("tests/smoke.test.mjs"))
	assert.Equal(t, LangNone, Classify("web/src/layout.ts"))

	assert.Equal(t, LangPython, Classify("deploy/observer/test_observer.py"))
	assert.Equal(t, LangPython, Classify("scripts/lease_test.py"))
	assert.Equal(t, LangNone, Classify("scripts/lease.py"))

	assert.Equal(t, LangRust, Classify("rust/pty-manager/src/main.rs"))
	assert.Equal(t, LangSwift, Classify("Tests/UI/DirectoryBrowserModelTests.swift"))
	assert.Equal(t, LangNone, Classify("Sources/App/Model.swift"))
}

func TestScanTypeScript(t *testing.T) {
	bad := `
it("times out fast", () => {
  const started = Date.now()
  expect(Date.now() - started).toBeLessThan(2000)
})
it("measures elapsed var", () => {
  const start = performance.now()
  const elapsed = performance.now() - start
  expect(elapsed).toBeLessThan(100)
})
it("suppressed with reason", () => {
  const started = Date.now()
  // kennlint:ignore benchtest: tests fake clock wrapper
  expect(Date.now() - started).toBeLessThan(10)
})
it("bare ignore without reason still reports", () => {
  const started = Date.now()
  // kennlint:ignore benchtest:
  expect(Date.now() - started).toBeLessThan(10)
})
it("clean timestamp check", () => {
  const now = Date.now()
  expect(now).toBeGreaterThan(0)
})
it("measures returned perf elapsed", () => {
  const start = performance.now()
  return performance.now() - start
})
it("logs perf elapsed without asserting", () => {
  const start = performance.now()
  const elapsed = performance.now() - start
  console.log(elapsed)
})
it("reuses variable name after scope and reassignment", () => {
  const elapsed = 42
  expect(elapsed).toBeLessThan(100)
  let d = Date.now()
  d = 10
  let dur = Date.now() - d
  expect(dur).toBeLessThan(100)
})
it("ignores strings and block comments", () => {
  const fixture = "const s = Date.now(); expect(Date.now() - s).toBeLessThan(10)"
  /*
   * const s = Date.now()
   * expect(Date.now() - s).toBeLessThan(10)
   */
  const s2 = Date.now()
  const fakeIgnore = "// kennlint:ignore benchtest: not a real comment"
  expect(Date.now() - s2).toBeLessThan(50)
  return fixture + fakeIgnore
})
`
	findings := mustScan(t, "web/app.test.ts", bad)
	require.Len(t, findings, 6)
	assert.Equal(t, 4, findings[0].Line)
	assert.Equal(t, "wall-clock-assertion", findings[0].Rule)
	assert.Equal(t, 9, findings[1].Line)
	assert.Equal(t, "wall-clock-assertion", findings[1].Rule)
	assert.Equal(t, 19, findings[2].Line)
	assert.Equal(t, "wall-clock-assertion", findings[2].Rule)
	assert.Equal(t, 27, findings[3].Line)
	assert.Equal(t, "wall-clock-measure", findings[3].Rule)
	assert.Equal(t, 31, findings[4].Line)
	assert.Equal(t, "wall-clock-measure", findings[4].Rule)
	assert.Equal(t, 50, findings[5].Line)
	assert.Equal(t, "wall-clock-assertion", findings[5].Rule)
	assert.Empty(t, mustScan(t, "web/e2e/pages-bench.spec.ts", bad))
}

func TestScanTypeScriptEdgeCases(t *testing.T) {
	src := "it(\"template interpolation and nested template\", () => {\n" +
		"  const id = 1\n" +
		"  const label = `case ${id}`\n" +
		"  const nested = `outer ${`inner ${id ? { a: 1 }.a : 2}`} tail`\n" +
		"  const started = Date.now()\n" +
		"  expect(Date.now() - started).toBeLessThan(100)\n" +
		"  return label + nested\n" +
		"})\n" +
		"it(\"regex literal with slash-star does not start block comment\", () => {\n" +
		"  const re = /[/*]/g\n" +
		"  const escaped = /foo\\/bar/\n" +
		"  const fn = () => { return /[/*]/ }\n" +
		"  const started = Date.now()\n" +
		"  expect(Date.now() - started).toBeLessThan(100)\n" +
		"  return re.test(escaped.source) && fn().test(\"x\")\n" +
		"})\n" +
		"it(\"multiline expect chain and single report\", () => {\n" +
		"  const start = performance.now()\n" +
		"  expect(\n" +
		"    performance.now() - start\n" +
		"  )\n" +
		"    .toBeLessThan(100)\n" +
		"  const dur = performance.now() - start\n" +
		"  expect(dur)\n" +
		"    .toBeLessThan(100)\n" +
		"  // kennlint:ignore benchtest: verified exception\n" +
		"  expect(\n" +
		"    performance.now() - start\n" +
		"  ).toBeLessThan(100)\n" +
		"})\n" +
		"it(\"var is function-scoped while same-line const stays block-scoped\", () => {\n" +
		"  const start = Date.now()\n" +
		"  const shadow = 10\n" +
		"  { const shadow = Date.now() - start }\n" +
		"  expect(shadow).toBeLessThan(100)\n" +
		"  if (start > 0) {\n" +
		"    var leaked = Date.now() - start\n" +
		"  }\n" +
		"  expect(leaked).toBeLessThan(100)\n" +
		"})\n" +
		"it(\"var does not leak across functions\", () => {\n" +
		"  expect(leaked).toBeLessThan(100)\n" +
		"})\n" +
		"it(\"detects saved clock subtraction, line-leading division, and trailing statements\", () => {\n" +
		"  const t0 = performance.now()\n" +
		"  const t1 = performance.now()\n" +
		"  const diff = t1 - t0\n" +
		"  expect(diff).toBeLessThan(50)\n" +
		"  const a = 1\n" +
		"  const b = 5\n" +
		"  expect(b - a).toBeLessThan(10)\n" +
		"  const rate = count\n" +
		"  / (performance.now() - t0) / 1000\n" +
		"  // kennlint:ignore benchtest: verified exception\n" +
		"  expect(performance.now() - t0).toBeLessThan(\n" +
		"    100\n" +
		"  ); console.log(performance.now() - t0);\n" +
		"})\n"

	findings := mustScan(t, "web/edge.test.ts", src)
	require.Len(t, findings, 8)
	assert.Equal(t, Finding{
		Line:    6,
		Rule:    "wall-clock-assertion",
		Message: findings[0].Message,
	}, findings[0])
	assert.Equal(t, 14, findings[1].Line)
	assert.Equal(t, "wall-clock-assertion", findings[1].Rule)
	assert.Equal(t, 19, findings[2].Line)
	assert.Equal(t, "wall-clock-assertion", findings[2].Rule)
	assert.Equal(t, 24, findings[3].Line)
	assert.Equal(t, "wall-clock-assertion", findings[3].Rule)
	assert.Equal(t, 39, findings[4].Line)
	assert.Equal(t, "wall-clock-assertion", findings[4].Rule)
	assert.Equal(t, 48, findings[5].Line)
	assert.Equal(t, "wall-clock-assertion", findings[5].Rule)
	assert.Equal(t, 53, findings[6].Line)
	assert.Equal(t, "wall-clock-measure", findings[6].Rule)
	assert.Equal(t, 57, findings[7].Line)
	assert.Equal(t, "wall-clock-measure", findings[7].Rule)
}

func TestScanPython(t *testing.T) {
	bad := `
import time
import tracemalloc
from time import monotonic as mono

def test_elapsed():
    start = mono()
    elapsed = mono() - start
    assert elapsed < 1.0

def test_unittest_elapsed(self):
    start = time.perf_counter()
    elapsed = time.perf_counter() - start
    self.assertLess(elapsed, 2.0)

def test_suppressed():
    start = time.monotonic()
    elapsed = time.monotonic() - start
    # kennlint:ignore benchtest: asserts fake clock step
    assert elapsed < 1.0

def test_reused_name_and_docstring():
    """
    import tracemalloc
    start = time.monotonic()
    assert time.monotonic() - start < 1.0
    """
    elapsed = 5
    assert elapsed < 10
    start = time.monotonic()
    elapsed = time.monotonic() - start
    elapsed = 0
    assert elapsed < 10
`
	findings := mustScan(t, "tests/test_sample.py", bad)
	require.Len(t, findings, 3)
	assert.Equal(t, 3, findings[0].Line)
	assert.Equal(t, "memory-probe", findings[0].Rule)
	assert.Equal(t, 9, findings[1].Line)
	assert.Equal(t, 14, findings[2].Line)
}

func TestScanPythonScopedImportAliases(t *testing.T) {
	src := `
import time as global_clock

def test_local_import():
    import time as clock
    start = clock.monotonic()
    assert clock.monotonic() - start < 1.0

def test_fake_clock_after_local_import():
    start = clock.monotonic()
    assert clock.monotonic() - start < 1.0

def test_fake_clock_param(global_clock):
    start = global_clock.monotonic()
    assert global_clock.monotonic() - start < 1.0

def test_reassigned_global_alias():
    global_clock = FakeClock()
    start = global_clock.monotonic()
    assert global_clock.monotonic() - start < 1.0

def test_global_alias_still_active():
    start = global_clock.monotonic()
    elapsed = global_clock.monotonic() - start
    count = 3
    assert elapsed < 1.0 and count > 0
`
	findings := mustScan(t, "tests/test_scoped_alias.py", src)
	require.Len(t, findings, 2)
	assert.Equal(t, 7, findings[0].Line)
	assert.Equal(t, "wall-clock-assertion", findings[0].Rule)
	assert.Equal(t, 26, findings[1].Line)
	assert.Equal(t, "wall-clock-assertion", findings[1].Rule)
}

func TestScanRust(t *testing.T) {
	bad := `
fn prod_before(started: Instant) {
    assert!(started.elapsed() < Duration::from_secs(5));
}

#[cfg(test)]
mod tests {
    #[test]
    fn timeout_returns_fast() {
        let started = Instant::now();
        assert!(started.elapsed() < Duration::from_secs(1));
        let elapsed = started.elapsed();
        assert!(
            elapsed < Duration::from_secs(2),
            "too slow"
        );
        assert!(ok());
        // kennlint:ignore benchtest: synthetic test clock
        assert!(started.elapsed() < Duration::from_secs(1));
        let ms = started.elapsed().as_millis();
        assert!(ms < 500);
    }

    #[test]
    fn reused_elapsed_name_is_clean() {
        let elapsed = 42;
        assert!(elapsed < 100);
    }
}

fn prod_after(started: Instant) {
    assert!(started.elapsed() < Duration::from_secs(5));
}
`
	findings := mustScan(t, "rust/src/lib.rs", bad)
	require.Len(t, findings, 3)
	assert.Equal(t, 11, findings[0].Line)
	assert.Equal(t, 13, findings[1].Line)
	assert.Equal(t, 21, findings[2].Line)
}

func TestScanRustIntegrationTestWholeFile(t *testing.T) {
	src := `
fn helper(started: Instant) {
    assert!(started.elapsed() < Duration::from_secs(1));
}
`
	findings := mustScan(t, "rust/tests/integration.rs", src)
	require.Len(t, findings, 1)
	assert.Equal(t, 3, findings[0].Line)
}

func TestScanRustSameLineTestAndShadow(t *testing.T) {
	src := `
#[test]
fn timing_on_open_line(started: Instant) { assert!(started.elapsed() < Duration::from_secs(1)); }

#[test] fn attr_and_body_same_line(started: Instant) { assert!(started.elapsed() < Duration::from_secs(1)); }

#[test]
fn inner_block_same_line(started: Instant) {
    let elapsed = 10;
    { let elapsed = started.elapsed(); }
    assert!(elapsed < 100);
}

#[test]
fn block_initializer_propagates_elapsed(started: Instant) {
    let elapsed = { started.elapsed() };
    assert!(elapsed < Duration::from_secs(1));
    let nested = {
        let inner = started.elapsed();
        inner
    };
    assert!(nested < Duration::from_secs(1));
    let safe = {
        let inner = started.elapsed();
        42
    };
    assert!(safe < 100);
}

fn prod_after_same_line(started: Instant) {
    assert!(started.elapsed() < Duration::from_secs(1));
}
`
	findings := mustScan(t, "rust/src/same_line.rs", src)
	require.Len(t, findings, 4)
	assert.Equal(t, 3, findings[0].Line)
	assert.Equal(t, 5, findings[1].Line)
	assert.Equal(t, 17, findings[2].Line)
	assert.Equal(t, 22, findings[3].Line)
}

func TestScanSwift(t *testing.T) {
	bad := `
@Test func fast() {
    let elapsed = ContinuousClock().measure { work() }
    #expect(elapsed < .seconds(2))
    let startedAt = ContinuousClock.now
    #expect(ContinuousClock.now - startedAt < .seconds(5))
    // kennlint:ignore benchtest: exercises mock clock
    #expect(ContinuousClock.now - startedAt < .seconds(1))
}

@Test func cleanReusedName() {
    let elapsed = 5
    if flag { let elapsed = ContinuousClock.now - startedAt }
    #expect(elapsed < 10)
}
`
	findings := mustScan(t, "Tests/App/ClientTests.swift", bad)
	require.Len(t, findings, 3)
	assert.Equal(t, 3, findings[0].Line)
	assert.Equal(t, 4, findings[1].Line)
	assert.Equal(t, 6, findings[2].Line)
}

func TestScanPythonMultilineDefAndCompoundAssertions(t *testing.T) {
	src := `
import time as global_clock

def test_multiline_param(
    global_clock,
):
    import time as local_clock
    start = global_clock.monotonic()
    assert global_clock.monotonic() - start < 1.0
    t0 = local_clock.monotonic()
    assert local_clock.monotonic() - t0 < 1.0

def test_after_multiline_def():
    start = local_clock.monotonic()
    assert local_clock.monotonic() - start < 1.0

def test_compound_and_arithmetic(self):
    start = global_clock.monotonic()
    elapsed = global_clock.monotonic() - start
    minimum = 0.0
    count = 3
    assert minimum < elapsed and count > 0
    self.assertLess(elapsed * 1000, 100)
    assert elapsed is not None and count > 0
`
	findings := mustScan(t, "tests/test_multiline_compound.py", src)
	require.Len(t, findings, 3)
	assert.Equal(t, 11, findings[0].Line)
	assert.Equal(t, "wall-clock-assertion", findings[0].Rule)
	assert.Equal(t, 22, findings[1].Line)
	assert.Equal(t, "wall-clock-assertion", findings[1].Rule)
	assert.Equal(t, 23, findings[2].Line)
	assert.Equal(t, "wall-clock-assertion", findings[2].Rule)
}

func TestScanTypeScriptRegexBlockDollarAndParamShadow(t *testing.T) {
	src := "it(\"regex after block brace and dollar clock vars\", () => {\n" +
		"  if (ready) {}\n" +
		"  /[/*]/.test(value)\n" +
		"  const $start = performance.now()\n" +
		"  const $end = performance.now()\n" +
		"  const d = $end - $start\n" +
		"  expect(d).toBeLessThan(50)\n" +
		"})\n" +
		"it(\"parameter shadowing suppresses false positives\", () => {\n" +
		"  const start = performance.now()\n" +
		"  const elapsed = performance.now() - start\n" +
		"  const checkArrow = (elapsed) => {\n" +
		"    expect(elapsed).toBeLessThan(10)\n" +
		"  }\n" +
		"  function checkFn(elapsed) {\n" +
		"    expect(elapsed).toBeLessThan(10)\n" +
		"  }\n" +
		"  const checkOuter = (other) => {\n" +
		"    expect(elapsed).toBeLessThan(10)\n" +
		"    return other\n" +
		"  }\n" +
		"  return [checkArrow, checkFn, checkOuter]\n" +
		"})\n"

	findings := mustScan(t, "web/regex_param.test.ts", src)
	require.Len(t, findings, 2)
	assert.Equal(t, 7, findings[0].Line)
	assert.Equal(t, "wall-clock-assertion", findings[0].Rule)
	assert.Equal(t, 19, findings[1].Line)
	assert.Equal(t, "wall-clock-assertion", findings[1].Rule)
}

func TestScanRustAndSwiftParamShadow(t *testing.T) {
	rustSrc := `
#[test]
fn param_shadow(started: Instant) {
    let elapsed = started.elapsed();
    fn helper(elapsed: u64) {
        assert!(elapsed < 10);
    }
    let check = |elapsed: u64| {
        assert!(elapsed < 10);
    };
    let check_outer = |other: u64| {
        assert!(elapsed < Duration::from_secs(1));
        other
    };
    helper(1);
    check(1);
    let _ = check_outer(1);
}
`
	rustFindings := mustScan(t, "rust/src/param_shadow.rs", rustSrc)
	require.Len(t, rustFindings, 1)
	assert.Equal(t, 12, rustFindings[0].Line)

	swiftSrc := `
@Test func paramShadow() {
    let startedAt = ContinuousClock.now
    let elapsed = ContinuousClock.now - startedAt
    func check(elapsed: Int) {
        #expect(elapsed < 10)
    }
    let closure = { elapsed in
        #expect(elapsed < 10)
    }
    let outerClosure = { other in
        #expect(elapsed < .seconds(1))
        return other
    }
    check(elapsed: 1)
    closure(1)
    _ = outerClosure(1)
}
`
	swiftFindings := mustScan(t, "Tests/App/ParamShadowTests.swift", swiftSrc)
	require.Len(t, swiftFindings, 1)
	assert.Equal(t, 12, swiftFindings[0].Line)
}

func TestScanPythonOneLineDefAndAngleDelimiters(t *testing.T) {
	src := `
import time as global_clock

class Marker: pass
def close(self): pass
import tracemalloc

def test_after_oneline_stubs():
    start = global_clock.monotonic()
    assert global_clock.monotonic() - start < 1.0

def test_inline_param(global_clock): assert global_clock.monotonic() - start < 1.0

def test_inline_real(): start = global_clock.monotonic(); assert global_clock.monotonic() - start < 1.0

def test_cmp_default_and_assert_msg(enabled=1 < 2, global_clock=FakeClock()):
    start = global_clock.monotonic()
    assert global_clock.monotonic() - start < 1.0

def test_assert_msg_and_sci_literal():
    start = global_clock.monotonic()
    elapsed = global_clock.monotonic() - start
    e5 = global_clock.monotonic() - start
    retries = 1
    errors = 0
    count = 10
    assert retries < 3, elapsed
    assert errors < 1, "took %.2f" % elapsed
    assert count < 1e5
    assert elapsed < 1.0, "slow"
`
	findings := mustScan(t, "tests/test_oneline_angles.py", src)
	require.Len(t, findings, 4)
	assert.Equal(t, 6, findings[0].Line)
	assert.Equal(t, "memory-probe", findings[0].Rule)
	assert.Equal(t, 10, findings[1].Line)
	assert.Equal(t, "wall-clock-assertion", findings[1].Rule)
	assert.Equal(t, 14, findings[2].Line)
	assert.Equal(t, "wall-clock-assertion", findings[2].Rule)
	assert.Equal(t, 30, findings[3].Line)
	assert.Equal(t, "wall-clock-assertion", findings[3].Rule)
}

func TestScanTypeScriptControlParenRegexDestructuredAndExprArrows(t *testing.T) {
	src := "it(\"control paren regex does not start block comment\", () => {\n" +
		"  if (ready) /[/*]/.test(input)\n" +
		"  for (const x of xs) /[/*]/.test(x)\n" +
		"  const start = performance.now()\n" +
		"  expect(performance.now() - start).toBeLessThan(100)\n" +
		"  const avg = (a + b) / (performance.now() - start) / 1000\n" +
		"  return avg\n" +
		"})\n" +
		"it(\"destructured params and expression-bodied arrows\", () => {\n" +
		"  const start = performance.now()\n" +
		"  const elapsed = performance.now() - start\n" +
		"  const f1 = ({ elapsed }) => {\n" +
		"    expect(elapsed).toBeLessThan(10)\n" +
		"  }\n" +
		"  const f2 = ({ a: { elapsed } }: { a: { elapsed: number } }) => {\n" +
		"    expect(elapsed).toBeLessThan(10)\n" +
		"  }\n" +
		"  function f3({ elapsed }) {\n" +
		"    expect(elapsed).toBeLessThan(10)\n" +
		"  }\n" +
		"  const f4 = elapsed => expect(elapsed).toBeLessThan(10)\n" +
		"  const f5 = items.map(elapsed => expect(elapsed).toBeLessThan(10))\n" +
		"  const f6 = items.map(({ elapsed }) => expect(elapsed).toBeLessThan(10))\n" +
		"  const f7 = (elapsed) =>\n" +
		"    expect(elapsed).toBeLessThan(10)\n" +
		"  const f8 = other => expect(elapsed).toBeLessThan(10)\n" +
		"  const f9 = expect(elapsed).toBeLessThan(10) && items.map(elapsed => elapsed + 1)\n" +
		"  return [f1, f2, f3, f4, f5, f6, f7, f8, f9]\n" +
		"})\n"

	findings := mustScan(t, "web/ctrl_destruct_arrow.test.ts", src)
	require.Len(t, findings, 4)
	assert.Equal(t, 5, findings[0].Line)
	assert.Equal(t, "wall-clock-assertion", findings[0].Rule)
	assert.Equal(t, 6, findings[1].Line)
	assert.Equal(t, "wall-clock-measure", findings[1].Rule)
	assert.Equal(t, 26, findings[2].Line)
	assert.Equal(t, "wall-clock-assertion", findings[2].Rule)
	assert.Equal(t, 27, findings[3].Line)
	assert.Equal(t, "wall-clock-assertion", findings[3].Rule)
}

func TestScanPythonAssertMessageClockDeltaAndTSNestedMultilineArrows(t *testing.T) {
	pySrc := `
import time

def test_clock_delta_only_in_failure_message(self):
    start = time.monotonic()
    retries = 1
    assert retries < 3, time.monotonic() - start
    self.assertLess(retries, 3, f"took {time.monotonic() - start}")
    assert time.monotonic() - start < 1.0, "slow"
    self.assertLess(time.monotonic() - start, 1.0, "slow")
`
	pyFindings := mustScan(t, "tests/test_assert_msg_delta.py", pySrc)
	require.Len(t, pyFindings, 2)
	assert.Equal(t, 9, pyFindings[0].Line)
	assert.Equal(t, "wall-clock-assertion", pyFindings[0].Rule)
	assert.Equal(t, 10, pyFindings[1].Line)
	assert.Equal(t, "wall-clock-assertion", pyFindings[1].Rule)

	tsSrc := "it(\"nested and multiline expression-bodied arrows\", () => {\n" +
		"  const start = performance.now()\n" +
		"  const elapsed = performance.now() - start\n" +
		"  const f1 = x => (expect(elapsed).toBeLessThan(10), xs.map(y => y))\n" +
		"  const f2 = x => (xs.map(elapsed => expect(elapsed).toBeLessThan(10)), expect(elapsed).toBeLessThan(10))\n" +
		"  const f3 = elapsed => (\n" +
		"    expect(elapsed).toBeLessThan(10)\n" +
		"  )\n" +
		"  expect(elapsed).toBeLessThan(10)\n" +
		"  const f4 = a => elapsed => expect(elapsed).toBeLessThan(10)\n" +
		"  return [f1, f2, f3, f4]\n" +
		"})\n"
	tsFindings := mustScan(t, "web/nested_multiline_arrows.test.ts", tsSrc)
	require.Len(t, tsFindings, 3)
	assert.Equal(t, 4, tsFindings[0].Line)
	assert.Equal(t, "wall-clock-assertion", tsFindings[0].Rule)
	assert.Equal(t, 5, tsFindings[1].Line)
	assert.Equal(t, "wall-clock-assertion", tsFindings[1].Rule)
	assert.Equal(t, 9, tsFindings[2].Line)
	assert.Equal(t, "wall-clock-assertion", tsFindings[2].Rule)
}

func TestScanDestructuringBranchesOperandsAndScope(t *testing.T) {
	tsSrc := `
it("destructuring, nested writes, conditional resets, and comparison operands", () => {
  const start = Date.now()
  let elapsed = Date.now() - start
  {
    const { elapsed } = obj
    expect(elapsed).toBeLessThan(10)
  }
  {
    const [elapsed] = arr
    expect(elapsed).toBeLessThan(10)
  }
  function uncalledReset() {
    elapsed = 0
    expect(elapsed).toBeLessThan(10)
  }
  if (maybe) {
    elapsed = 0
  }
  expect(500).toBeGreaterThan(elapsed)
  expect(elapsed * 2).toBeLessThan(1000)
  assert.isAbove(500, elapsed, "too slow")
  assert.isAbove(count, 0, elapsed)
  if (maybe) {
    elapsed = 0
  } else {
    elapsed = 1
  }
  expect(elapsed).toBeLessThan(10)
})
`
	tsFindings := mustScan(t, "web/scope_branch.test.ts", tsSrc)
	require.Len(t, tsFindings, 3)
	assert.Equal(t, 20, tsFindings[0].Line)
	assert.Equal(t, 21, tsFindings[1].Line)
	assert.Equal(t, 22, tsFindings[2].Line)

	pySrc := `
import time

class TestClock:
    time = 1

    def test_method_sees_module_time(self):
        start = time.monotonic()
        elapsed = time.monotonic() - start
        if maybe:
            elapsed = 0
        assert elapsed < 1.0
        elapsed, count = (0, 1)
        assert elapsed < 10
        elapsed, *rest = [0, 1, 2]
        assert elapsed < 10
        elapsed, count = (time.monotonic() - start, 1)
        assert elapsed < 1.0
        if maybe:
            elapsed = 0
        else:
            elapsed = 1
        assert elapsed < 10
`
	pyFindings := mustScan(t, "tests/test_scope_branch.py", pySrc)
	require.Len(t, pyFindings, 2)
	assert.Equal(t, 12, pyFindings[0].Line)
	assert.Equal(t, 18, pyFindings[1].Line)

	rustSrc := `
#[test]
fn destructure_and_branch(started: Instant) {
    let mut elapsed = started.elapsed();
    if maybe {
        elapsed = 0;
    }
    assert!(elapsed < Duration::from_secs(1));
    let (elapsed, _) = (1_u64, 0);
    assert!(elapsed < 10);
}
`
	rustFindings := mustScan(t, "rust/src/branch_test.rs", rustSrc)
	require.Len(t, rustFindings, 1)
	assert.Equal(t, 8, rustFindings[0].Line)

	swiftSrc := `
@Test func branchReset() {
    let startedAt = ContinuousClock.now
    var elapsed = ContinuousClock.now - startedAt
    if maybe {
        elapsed = 0
    }
    #expect(elapsed < .seconds(1))
    if maybe {
        elapsed = 0
    } else {
        elapsed = 1
    }
    #expect(elapsed < 10)
}
`
	swiftFindings := mustScan(t, "Tests/App/BranchTests.swift", swiftSrc)
	require.Len(t, swiftFindings, 1)
	assert.Equal(t, 8, swiftFindings[0].Line)

	tsDestructAssign := `
it("destructuring assignment clears elapsed", () => {
  const start = Date.now()
  let elapsed = Date.now() - start
  ;[elapsed] = [0]
  expect(elapsed).toBeLessThan(10)
  elapsed = Date.now() - start
  ;({ elapsed } = obj)
  expect(elapsed).toBeLessThan(10)
})
`
	assert.Empty(t, mustScan(t, "web/destruct_assign.test.ts", tsDestructAssign))

	pySimulLoop := `
import time

def test_simul_and_loop():
    start = time.monotonic()
    start, elapsed = 0, time.monotonic() - start
    assert elapsed < 1.0
    for elapsed in range(5):
        assert elapsed < 10
    assert elapsed < 1.0
`
	pySimulFindings := mustScan(t, "tests/test_simul_loop.py", pySimulLoop)
	require.Len(t, pySimulFindings, 2)
	assert.Equal(t, 7, pySimulFindings[0].Line)
	assert.Equal(t, 10, pySimulFindings[1].Line)

	rustMatchShadow := `
#[test]
fn match_arm_shadow(started: Instant) {
    let elapsed = started.elapsed();
    match count {
        elapsed => {
            assert!(elapsed < 10);
        }
    }
    assert!(elapsed < Duration::from_secs(1));
}
`
	rustMatchFindings := mustScan(t, "rust/src/match_shadow.rs", rustMatchShadow)
	require.Len(t, rustMatchFindings, 1)
	assert.Equal(t, 10, rustMatchFindings[0].Line)
}

func TestScanReturnErrorAndPartialTrees(t *testing.T) {
	findings, err := Scan("web/app.ts", []byte("const x = Date.now()"))
	require.NoError(t, err)
	assert.Nil(t, findings)

	findings, err = Scan("web/perf.bench.ts", []byte("const s = Date.now(); expect(Date.now() - s).toBeLessThan(10)"))
	require.NoError(t, err)
	assert.Nil(t, findings)

	partial := "const s = Date.now()\nexpect(Date.now() - s).toBeLessThan(100)\nconst broken = (\n"
	findings, err = Scan("web/partial.test.ts", []byte(partial))
	require.NoError(t, err)
	require.Len(t, findings, 1)
	assert.Equal(t, 2, findings[0].Line)
	assert.Equal(t, "wall-clock-assertion", findings[0].Rule)
}

func TestScanTSDestructuringOrderPatternExprsAndAssertOk(t *testing.T) {
	src := `
it("destructuring order and executable pattern expressions", () => {
  const start = Date.now()
  let elapsed = Date.now() - start
  ;[elapsed] = [(expect(elapsed).toBeLessThan(10), 0)]
  expect(elapsed).toBeLessThan(10)
  elapsed = Date.now() - start
  ;[value = expect(Date.now() - start).toBeLessThan(10)] = []
  ;({ value = expect(Date.now() - start).toBeLessThan(10) } = {})
  const fn1 = (value: number = expect(Date.now() - start).toBeLessThan(10)) => value
  const fn2 = ({ [expect(elapsed).toBeLessThan(10)]: x }: { [k: string]: number }) => x
  ;[obj[expect(elapsed).toBeLessThan(10)], getObj(expect(elapsed).toBeLessThan(10)).prop] = [1, 2]
  const cleanShadow = (elapsed = 0) => expect(elapsed).toBeLessThan(10)
  return [fn1, fn2, cleanShadow]
})
it("assert.ok and compound boolean assert conditions", () => {
  const start = Date.now()
  const elapsed = Date.now() - start
  const count = 3
  assert.ok(elapsed < 100)
  assert(elapsed < 100 && ready)
  assert.ok(!(elapsed >= 100) || ready)
  assert(elapsed < 100 && elapsed > 0)
  assert(count < 10 && ready)
  assert.ok(count < 10 && ready)
  assert(elapsed === 0)
})
`
	findings := mustScan(t, "web/patterns_assert.test.ts", src)
	require.Len(t, findings, 11)
	assert.Equal(t, []int{5, 8, 9, 10, 11, 12, 12, 20, 21, 22, 23}, []int{
		findings[0].Line, findings[1].Line, findings[2].Line, findings[3].Line,
		findings[4].Line, findings[5].Line, findings[6].Line, findings[7].Line,
		findings[8].Line, findings[9].Line, findings[10].Line,
	})
	for _, f := range findings {
		assert.Equal(t, "wall-clock-assertion", f.Rule)
	}

	jsSrc := `
it("js parameter default expression", () => {
  const start = Date.now()
  const fn = (value = expect(Date.now() - start).toBeLessThan(10)) => value
  return fn
})
`
	jsFindings := mustScan(t, "web/defaults.test.js", jsSrc)
	require.Len(t, jsFindings, 1)
	assert.Equal(t, 4, jsFindings[0].Line)
	assert.Equal(t, "wall-clock-assertion", jsFindings[0].Rule)
}

func TestScanArithmeticAndWrappingCalls(t *testing.T) {
	tsSrc := `
it("arithmetic and wrapping calls preserve elapsed origin", () => {
  const start = Date.now()
  const seconds = (Date.now() - start) / 1000
  expect(seconds).toBeLessThan(1)
  const ms = Math.round(Date.now() - start)
  expect(ms).toBeLessThan(100)
  expect(Math.round(Date.now() - start)).toBeLessThan(100)
  const p0 = performance.now()
  const unassertedMs = (performance.now() - p0) / 1000
  const assertedMs = (performance.now() - p0) / 1000
  expect(assertedMs).toBeLessThan(1)
  const rawPerf = performance.now() - p0
  const derivedPerf = rawPerf * 2
  expect(derivedPerf).toBeLessThan(100)
  const a = 1
  const b = 5
  const det = Math.round((b - a) / 2)
  expect(det).toBeLessThan(10)
  const future = Date.now() + 1000
  expect(future).toBeGreaterThan(0)
  return unassertedMs
})
`
	tsFindings := mustScan(t, "web/arith.test.ts", tsSrc)
	require.Len(t, tsFindings, 6)
	assert.Equal(t, Finding{Line: 5, Rule: "wall-clock-assertion", Message: tsFindings[0].Message}, tsFindings[0])
	assert.Equal(t, Finding{Line: 7, Rule: "wall-clock-assertion", Message: tsFindings[1].Message}, tsFindings[1])
	assert.Equal(t, Finding{Line: 8, Rule: "wall-clock-assertion", Message: tsFindings[2].Message}, tsFindings[2])
	assert.Equal(t, Finding{Line: 10, Rule: "wall-clock-measure", Message: tsFindings[3].Message}, tsFindings[3])
	assert.Equal(t, Finding{Line: 12, Rule: "wall-clock-assertion", Message: tsFindings[4].Message}, tsFindings[4])
	assert.Equal(t, Finding{Line: 15, Rule: "wall-clock-assertion", Message: tsFindings[5].Message}, tsFindings[5])

	pySrc := `
import time

def test_arithmetic_and_wrapping():
    t0 = time.perf_counter()
    elapsed_ms = (time.perf_counter() - t0) * 1000
    assert elapsed_ms < 50
    start = time.monotonic_ns()
    sec = (time.monotonic_ns() - start) / 1e9
    assert sec < 1
    rounded = round(time.monotonic_ns() - start)
    assert rounded < 1000
    a = 1
    b = 5
    det = round((b - a) * 1000)
    assert det < 5000
`
	pyFindings := mustScan(t, "tests/test_arith.py", pySrc)
	require.Len(t, pyFindings, 3)
	assert.Equal(t, 7, pyFindings[0].Line)
	assert.Equal(t, 10, pyFindings[1].Line)
	assert.Equal(t, 12, pyFindings[2].Line)

	rustSrc := `
#[test]
fn arithmetic_and_wrapping(started: Instant) {
    let ms = started.elapsed().as_millis() * 2;
    assert!(ms < 500);
    let secs = (started.elapsed().as_secs_f64() / 2.0) as f64;
    assert!(secs < 1.0);
    let e = started.elapsed();
    let ms2 = e.as_millis();
    assert!(ms2 < 100);
    let rounded = f64::round(secs);
    assert!(rounded < 1.0);
    let a = 1;
    let b = 5;
    let det = (b - a) * 2;
    assert!(det < 100);
}
`
	rustFindings := mustScan(t, "rust/src/arith_test.rs", rustSrc)
	require.Len(t, rustFindings, 4)
	assert.Equal(t, 5, rustFindings[0].Line)
	assert.Equal(t, 7, rustFindings[1].Line)
	assert.Equal(t, 10, rustFindings[2].Line)
	assert.Equal(t, 12, rustFindings[3].Line)
}

func TestScanTSShortCircuitSwitchFallthroughAndBranchLocalPerf(t *testing.T) {
	src := `
it("short-circuit writes do not unconditionally clear elapsed", () => {
  const start = Date.now()
  let elapsed = Date.now() - start
  flag && (elapsed = 0)
  expect(elapsed).toBeLessThan(10)
  flag || (elapsed = 0)
  expect(elapsed).toBeLessThan(10)
  maybe ?? (elapsed = 0)
  expect(elapsed).toBeLessThan(10)
})
it("switch fallthrough propagates elapsed and clears when all cases reset", () => {
  const start = Date.now()
  let elapsed = 0
  switch (x) {
    case 1:
      elapsed = Date.now() - start
    case 2:
      expect(elapsed).toBeLessThan(10)
      break
  }
  let e2 = Date.now() - start
  switch (x) {
    case 1:
    case 2:
      e2 = 0
      break
    default:
      e2 = 0
  }
  expect(e2).toBeLessThan(10)
})
it("branch-local varPerfElapsed evictions flush once without double report", () => {
  const start = performance.now()
  if (flag) {
    let local = performance.now() - start
    local = 0
  }
  if (a) {
    let e = performance.now() - start
    if (b) {
      e = 0
    }
    expect(e).toBeLessThan(10)
  }
  if (a) {
    let e2 = performance.now() - start
    if (b) {
      e2 = 0
    } else {
      e2 = 1
    }
  }
})
`
	findings := mustScan(t, "web/control_flow.test.ts", src)
	require.Len(t, findings, 7)
	assert.Equal(t, Finding{Line: 6, Rule: "wall-clock-assertion", Message: findings[0].Message}, findings[0])
	assert.Equal(t, Finding{Line: 8, Rule: "wall-clock-assertion", Message: findings[1].Message}, findings[1])
	assert.Equal(t, Finding{Line: 10, Rule: "wall-clock-assertion", Message: findings[2].Message}, findings[2])
	assert.Equal(t, Finding{Line: 19, Rule: "wall-clock-assertion", Message: findings[3].Message}, findings[3])
	assert.Equal(t, Finding{Line: 36, Rule: "wall-clock-measure", Message: findings[4].Message}, findings[4])
	assert.Equal(t, Finding{Line: 44, Rule: "wall-clock-assertion", Message: findings[5].Message}, findings[5])
	assert.Equal(t, Finding{Line: 47, Rule: "wall-clock-measure", Message: findings[6].Message}, findings[6])
}

func TestScanPotentiallyEmptyLoopsAndPythonForElse(t *testing.T) {
	tsSrc := `
it("empty loops preserve pre-loop elapsed while do-while runs once", () => {
  const start = Date.now()
  let elapsed = Date.now() - start
  while (cond) {
    elapsed = 0
  }
  expect(elapsed).toBeLessThan(10)
  for (let i = 0; i < n; i++) {
    elapsed = 0
  }
  expect(elapsed).toBeLessThan(10)
  for (elapsed of items) {
    expect(elapsed).toBeLessThan(10)
  }
  expect(elapsed).toBeLessThan(10)
  do {
    elapsed = 0
  } while (cond)
  expect(elapsed).toBeLessThan(10)
})
`
	tsFindings := mustScan(t, "web/loops.test.ts", tsSrc)
	require.Len(t, tsFindings, 3)
	assert.Equal(t, 8, tsFindings[0].Line)
	assert.Equal(t, 12, tsFindings[1].Line)
	assert.Equal(t, 16, tsFindings[2].Line)

	pySrc := `
import time

def test_loops_and_else():
    start = time.monotonic()
    elapsed = time.monotonic() - start
    while cond:
        elapsed = 0
    assert elapsed < 1.0
    for elapsed in items:
        assert elapsed < 10
    else:
        assert elapsed < 1.0
    for x in items:
        if ok:
            break
    else:
        elapsed = 0
    assert elapsed < 1.0
    for x in items:
        pass
    else:
        elapsed = 0
    assert elapsed < 1.0
`
	pyFindings := mustScan(t, "tests/test_loops.py", pySrc)
	require.Len(t, pyFindings, 3)
	assert.Equal(t, 9, pyFindings[0].Line)
	assert.Equal(t, 13, pyFindings[1].Line)
	assert.Equal(t, 19, pyFindings[2].Line)

	rustSrc := `
#[test]
fn loops(started: Instant) {
    let mut elapsed = started.elapsed();
    for elapsed in 0..3 {
        assert!(elapsed < 10);
    }
    assert!(elapsed < Duration::from_secs(1));
    while cond {
        elapsed = Duration::ZERO;
    }
    assert!(elapsed < Duration::from_secs(1));
    loop {
        elapsed = Duration::ZERO;
        break;
    }
    assert!(elapsed < Duration::from_secs(1));
}
`
	rustFindings := mustScan(t, "rust/src/loops_test.rs", rustSrc)
	require.Len(t, rustFindings, 2)
	assert.Equal(t, 8, rustFindings[0].Line)
	assert.Equal(t, 12, rustFindings[1].Line)

	swiftSrc := `
@Test func loops() {
    let startedAt = ContinuousClock.now
    var elapsed = ContinuousClock.now - startedAt
    for elapsed in items {
        #expect(elapsed < 10)
    }
    #expect(elapsed < .seconds(1))
    while cond {
        elapsed = 0
    }
    #expect(elapsed < .seconds(1))
    repeat {
        elapsed = 0
    } while cond
    #expect(elapsed < 10)
}
`
	swiftFindings := mustScan(t, "Tests/App/LoopTests.swift", swiftSrc)
	require.Len(t, swiftFindings, 2)
	assert.Equal(t, 8, swiftFindings[0].Line)
	assert.Equal(t, 12, swiftFindings[1].Line)
}

func TestScanPythonAssertTracemallocSwiftMeasureClosureRustDetailsAndMultilineIgnore(t *testing.T) {
	pySrc := `
def test_assert_tracemalloc():
    assert tracemalloc.get_traced_memory()[1] < 1000
`
	pyFindings := mustScan(t, "tests/test_assert_tracemalloc.py", pySrc)
	require.Len(t, pyFindings, 1)
	assert.Equal(t, 3, pyFindings[0].Line)
	assert.Equal(t, "memory-probe", pyFindings[0].Rule)

	swiftSrc := `
@Test func measureClosureBodyChecked() {
    let startedAt = ContinuousClock.now
    // kennlint:ignore benchtest: outer measure explicitly suppressed
    _ = ContinuousClock().measure {
        #expect(ContinuousClock.now - startedAt < .seconds(1))
    }
}
`
	swiftFindings := mustScan(t, "Tests/App/MeasureClosureTests.swift", swiftSrc)
	require.Len(t, swiftFindings, 1)
	assert.Equal(t, 6, swiftFindings[0].Line)
	assert.Equal(t, "wall-clock-assertion", swiftFindings[0].Rule)

	rustSrc := `
#[cfg(test)]
impl Helper {
    fn check(&self, started: Instant, record: Record) {
        assert!(record.elapsed < 10);
        assert!(started.elapsed() < Duration::from_secs(1));
        let elapsed = { started.elapsed() /* trailing note */ };
        assert!(elapsed < Duration::from_secs(1));
    }
}
`
	rustFindings := mustScan(t, "rust/src/impl_details.rs", rustSrc)
	require.Len(t, rustFindings, 2)
	assert.Equal(t, 6, rustFindings[0].Line)
	assert.Equal(t, 8, rustFindings[1].Line)

	tsBlockComment := `
it("multiline block comment suppresses only directive line and next line", () => {
  const start = Date.now()
  /*
   * kennlint:ignore benchtest: reason is too far above
   * extra comment line
   */
  expect(Date.now() - start).toBeLessThan(10)
  /*
   * note
   * kennlint:ignore benchtest: directly above assertion */
  expect(Date.now() - start).toBeLessThan(10)
  /* kennlint:ignore benchtest: */
  expect(Date.now() - start).toBeLessThan(10)
})
`
	blockFindings := mustScan(t, "web/block_ignore.test.ts", tsBlockComment)
	require.Len(t, blockFindings, 2)
	assert.Equal(t, 8, blockFindings[0].Line)
	assert.Equal(t, 14, blockFindings[1].Line)
}

func TestScanClockOffsetTimestampsAllowed(t *testing.T) {
	pySrc := `
import time

WINDOW_SECS = 60

def test_timestamp_window_checks(self, started):
    assert current.stat().st_mtime > time.time() - 60
    assert fresh.stat().st_ctime > time.time() - (15 * 86400)
    assert current.stat().st_mtime > time.time() - WINDOW_SECS
    self.assertGreater(current.stat().st_mtime, time.time() - 60)
    margin = 10 * 60
    assert current.stat().st_mtime > time.time() - margin
    t0 = time.monotonic()
    if cond:
        t0 = 60
    assert time.monotonic() - t0 < 1.0
    assert time.monotonic() - started < 1.0
`
	pyFindings := mustScan(t, "tests/test_timestamp_offsets.py", pySrc)
	require.Len(t, pyFindings, 2)
	assert.Equal(t, 16, pyFindings[0].Line)
	assert.Equal(t, "wall-clock-assertion", pyFindings[0].Rule)
	assert.Equal(t, 17, pyFindings[1].Line)
	assert.Equal(t, "wall-clock-assertion", pyFindings[1].Rule)

	tsSrc := `
const WINDOW_MS = 60 * 1000

it("allows wall-clock timestamp offset math while flagging elapsed deltas", () => {
  expect(file.mtimeMs).toBeGreaterThan(Date.now() - 60_000)
  assert.ok(file.mtimeMs > Date.now() - WINDOW_MS)
  let t0 = Date.now()
  if (cond) {
    t0 = 60_000
  }
  expect(Date.now() - t0).toBeLessThan(100)
  t0 = 60_000
  expect(file.mtimeMs).toBeGreaterThan(Date.now() - t0)
  expect(Date.now() - state.startedAt).toBeLessThan(100)
})
`
	tsFindings := mustScan(t, "web/timestamp_offsets.test.ts", tsSrc)
	require.Len(t, tsFindings, 2)
	assert.Equal(t, 11, tsFindings[0].Line)
	assert.Equal(t, "wall-clock-assertion", tsFindings[0].Rule)
	assert.Equal(t, 14, tsFindings[1].Line)
	assert.Equal(t, "wall-clock-assertion", tsFindings[1].Rule)
}
