package daemon

import (
	"context"
	"fmt"
	"net"
	"os"
)

// dialInFolder connects to the socket called name in the open folder dir.
func dialInFolder(ctx context.Context, dir *os.File, name string) (net.Conn, error) {
	folder := fmt.Sprintf("/proc/self/fd/%d", dir.Fd())
	if _, err := os.Stat(folder); err != nil {
		// Hide the cause: a missing /proc must not read as a stopped daemon.
		return nil, fmt.Errorf("reach daemon socket folder through /proc: %v", err) //nolint:errorlint // See above.
	}
	return (&net.Dialer{}).DialContext(ctx, NetworkUnix, folder+"/"+name)
}
