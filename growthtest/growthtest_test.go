package growthtest_test

import (
	"flag"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/growthtest"
)

type recordingTB struct {
	testing.TB
	errors []string
	logs   []string
}

func (tb *recordingTB) Errorf(format string, args ...any) {
	tb.errors = append(tb.errors, fmt.Sprintf(format, args...))
}

func (tb *recordingTB) Logf(format string, args ...any) {
	tb.logs = append(tb.logs, fmt.Sprintf(format, args...))
}

func (tb *recordingTB) FailNow() {
	panic("growth check stopped")
}

func TestRunVerdicts(t *testing.T) {
	for _, tc := range []struct {
		name      string
		quadratic bool
		floor     float64
		stub      []float64
		wantError string
		wantLog   string
	}{
		{name: "linear", floor: 1, wantLog: "small(size=10)=10 large(size=100)=100 ratio=10 bound=20"},
		{name: "quadratic", quadratic: true, floor: 1, wantError: "small(size=10)=100 large(size=100)=10000 ratio=100 bound=20"},
		{name: "at bound", floor: 1, stub: []float64{10, 200}, wantLog: "small(size=10)=10 large(size=100)=200 ratio=20 bound=20"},
		{name: "below floor", floor: 20, stub: []float64{10, 100}, wantError: "small below Floor=20; small(size=10)=10 large(size=100)=100 ratio=10 bound=20"},
		{name: "below floor hides ratio", floor: 1, stub: []float64{0, 5}, wantError: "small below Floor=1; small(size=10)=0 large(size=100)=5 ratio=+Inf bound=20"},
		{name: "at floor", floor: 10, stub: []float64{10, 100}, wantLog: "small(size=10)=10 large(size=100)=100 ratio=10 bound=20"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cost float64
			measure := func(run, reset func()) float64 {
				if reset != nil {
					reset()
				}
				run()
				return cost
			}
			if tc.stub != nil {
				values := tc.stub
				measure = func(run, reset func()) float64 {
					value := values[0]
					values = values[1:]
					return value
				}
			}
			tb := &recordingTB{TB: t}
			growthtest.Run(tb, growthtest.Check{
				Small: 10, Large: 100, MaxRatio: 20, Floor: tc.floor,
				Build: func(tb testing.TB, size int) (run, reset func()) {
					tb.Helper()
					work := size
					if tc.quadratic {
						work = size * size
					}
					return func() {
						cost = float64(work)
					}, nil
				},
				Measure: measure,
			})
			if tc.wantError != "" {
				require.Len(t, tb.errors, 1)
				assert.Contains(t, tb.errors[0], tc.wantError)
			} else {
				assert.Empty(t, tb.errors)
				assert.Contains(t, strings.Join(tb.logs, "\n"), tc.wantLog)
			}
		})
	}
}

func TestRunRejectsInvalidCheck(t *testing.T) {
	noopMeasure := func(run, _ func()) float64 {
		run()
		return 1
	}
	for _, tc := range []struct {
		name      string
		edit      func(*growthtest.Check)
		wantError string
	}{
		{name: "zero small", edit: func(c *growthtest.Check) { c.Small = 0 }, wantError: "Small must be positive"},
		{name: "large equals small", edit: func(c *growthtest.Check) { c.Large = c.Small }, wantError: "Large must exceed Small"},
		{name: "zero max ratio", edit: func(c *growthtest.Check) { c.MaxRatio = 0 }, wantError: "MaxRatio must be positive"},
		{name: "zero floor", edit: func(c *growthtest.Check) { c.Floor = 0 }, wantError: "Floor must be positive"},
		{name: "negative floor", edit: func(c *growthtest.Check) { c.Floor = -1 }, wantError: "Floor must be positive"},
		{name: "nil build", edit: func(c *growthtest.Check) { c.Build = nil }, wantError: "Build must be set"},
		{name: "nil measure", edit: func(c *growthtest.Check) { c.Measure = nil }, wantError: "Measure must be set"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			built := false
			check := growthtest.Check{
				Small: 1, Large: 2, MaxRatio: 2, Floor: 1,
				Build: func(testing.TB, int) (run, reset func()) {
					built = true
					return func() {}, nil
				},
				Measure: noopMeasure,
			}
			tc.edit(&check)
			tb := &recordingTB{TB: t}
			assert.PanicsWithValue(t, "growth check stopped", func() { growthtest.Run(tb, check) })
			require.Len(t, tb.errors, 1)
			assert.Contains(t, tb.errors[0], tc.wantError)
			assert.False(t, built)
		})
	}
}

func TestConsumingFixtureReset(t *testing.T) {
	tb := &recordingTB{TB: t}
	var lastCost float64
	resets := 0
	growthtest.Run(tb, growthtest.Check{
		Small: 10, Large: 100, MaxRatio: 30, Floor: 1,
		Measure: func(run, reset func()) float64 {
			if reset != nil {
				reset()
			}
			run()
			return lastCost
		},
		Build: func(tb testing.TB, size int) (run, reset func()) {
			tb.Helper()
			pending := true
			return func() {
					if pending {
						lastCost = float64(size * size)
						pending = false
					} else {
						lastCost = 0
					}
				}, func() {
					resets++
					pending = true
				}
		},
	})
	require.Len(t, tb.errors, 1, "reset must restore work before every sample")
	assert.Contains(t, tb.errors[0], "ratio=100 bound=30")
	assert.Equal(t, 2, resets)
}

func TestShortSkipsBuild(t *testing.T) {
	wasShort := testing.Short()
	require.NoError(t, flag.Set("test.short", "true"))
	t.Cleanup(func() { require.NoError(t, flag.Set("test.short", strconv.FormatBool(wasShort))) })
	built := false
	skipped := false
	t.Run("growth", func(t *testing.T) {
		defer func() { skipped = t.Skipped() }()
		growthtest.Run(t, growthtest.Check{
			Build: func(testing.TB, int) (run, reset func()) {
				built = true
				return func() {}, nil
			},
		})
	})
	assert.True(t, skipped)
	assert.False(t, built)
}
