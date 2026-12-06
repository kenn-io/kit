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
  const fakeIgnore = "// kennlint:ignore benchtest: not a real comment"
  const s2 = Date.now()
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

func TestScanPython(t *testing.T) {
	bad := `
import time
import tracemalloc
from time import monotonic as mono

def test_elapsed():
    start = time.monotonic()
    elapsed = time.monotonic() - start
    assert elapsed < 1.0

def test_unittest_elapsed(self):
    start = time.perf_counter()
    elapsed = time.perf_counter() - start
    self.assertLess(elapsed, 2.0)

def test_suppressed():
    start = mono()
    elapsed = mono() - start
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
    #expect(elapsed < 10)
}
`
	findings := Scan("Tests/App/ClientTests.swift", []byte(bad))
	require.Len(t, findings, 3)
	assert.Equal(t, 3, findings[0].Line)
	assert.Equal(t, 4, findings[1].Line)
	assert.Equal(t, 6, findings[2].Line)
}
