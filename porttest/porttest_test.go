package porttest_test

import (
	"net"
	"runtime"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/porttest"
)

func TestRefusedAddr(t *testing.T) {
	refused := syscall.ECONNREFUSED
	if runtime.GOOS == "windows" {
		refused = syscall.Errno(10061) // WSAECONNREFUSED
	}

	var dialer net.Dialer
	conn, err := dialer.DialContext(t.Context(), "tcp", porttest.RefusedAddr())
	if err == nil {
		require.NoError(t, conn.Close())
	}

	require.ErrorIs(t, err, refused)
}
