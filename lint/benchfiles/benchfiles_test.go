package benchfiles

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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
	findings := Scan("web/app.test.ts", []byte(bad))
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
	assert.Empty(t, Scan("web/e2e/pages-bench.spec.ts", []byte(bad)))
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

	findings := Scan("web/edge.test.ts", []byte(src))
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
	findings := Scan("tests/test_sample.py", []byte(bad))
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
	findings := Scan("tests/test_scoped_alias.py", []byte(src))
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
	findings := Scan("rust/src/lib.rs", []byte(bad))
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
	findings := Scan("rust/tests/integration.rs", []byte(src))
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
	findings := Scan("rust/src/same_line.rs", []byte(src))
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
	findings := Scan("Tests/App/ClientTests.swift", []byte(bad))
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
	findings := Scan("tests/test_multiline_compound.py", []byte(src))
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

	findings := Scan("web/regex_param.test.ts", []byte(src))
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
	rustFindings := Scan("rust/src/param_shadow.rs", []byte(rustSrc))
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
	swiftFindings := Scan("Tests/App/ParamShadowTests.swift", []byte(swiftSrc))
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
	findings := Scan("tests/test_oneline_angles.py", []byte(src))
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

	findings := Scan("web/ctrl_destruct_arrow.test.ts", []byte(src))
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
	pyFindings := Scan("tests/test_assert_msg_delta.py", []byte(pySrc))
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
		"  const f4 = a => b => expect(a).toBeLessThan(10)\n" +
		"  return [f1, f2, f3, f4]\n" +
		"})\n"
	tsFindings := Scan("web/nested_multiline_arrows.test.ts", []byte(tsSrc))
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
	tsFindings := Scan("web/scope_branch.test.ts", []byte(tsSrc))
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
	pyFindings := Scan("tests/test_scope_branch.py", []byte(pySrc))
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
	rustFindings := Scan("rust/src/branch_test.rs", []byte(rustSrc))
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
	swiftFindings := Scan("Tests/App/BranchTests.swift", []byte(swiftSrc))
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
	assert.Empty(t, Scan("web/destruct_assign.test.ts", []byte(tsDestructAssign)))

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
	pySimulFindings := Scan("tests/test_simul_loop.py", []byte(pySimulLoop))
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
	rustMatchFindings := Scan("rust/src/match_shadow.rs", []byte(rustMatchShadow))
	require.Len(t, rustMatchFindings, 1)
	assert.Equal(t, 10, rustMatchFindings[0].Line)
}
