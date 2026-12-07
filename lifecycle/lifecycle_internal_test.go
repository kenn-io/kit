package lifecycle

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
)

// Start gives up the hooks between a failed start and the Stop that unwinds
// it. A second Start that takes them in that gap must run no start hook once
// a hook of the first has left a stop unfinished: the application is final,
// so nothing could stop what the hook started. The gap cannot be held open
// through Start, so the first start runs here without its unwinding.
func TestStartRunsNoHookAfterAnotherStartLeftAStopUnfinished(t *testing.T) {
	backendStuck := fmt.Errorf("stop backend: %w", ErrStopUnfinished)
	laterStarted := false
	app, err := New(t.Context(), nil, fx.Invoke(func(lc fx.Lifecycle) {
		lc.Append(fx.StartHook(func() error { return backendStuck }))
		lc.Append(fx.StartHook(func() { laterStarted = true }))
	}))
	require.NoError(t, err)
	_, err = app.start(t.Context())
	require.ErrorIs(t, err, backendStuck)

	err = app.Start(t.Context())

	require.ErrorIs(t, err, backendStuck)
	require.False(t, laterStarted, "a start hook ran in an application that can no longer be stopped")
}
