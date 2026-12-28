package daemon

import (
	"context"
	"fmt"
	"net"
	"os"

	"golang.org/x/sys/unix"
)

// dialInFolder connects to the socket called name in the open folder dir. It
// opens the socket first, because a long name after the folder's /proc path
// could pass the length limit for socket addresses.
func dialInFolder(ctx context.Context, dir *os.File, name string) (net.Conn, error) {
	socket, err := unix.Openat(int(dir.Fd()), name, unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open socket: %w", err)
	}
	defer func() { _ = unix.Close(socket) }()
	path := fmt.Sprintf("/proc/self/fd/%d", socket)
	if _, err := os.Stat(path); err != nil {
		// Hide the cause: a missing /proc must not read as a stopped daemon.
		return nil, fmt.Errorf("/proc must be mounted: %v", err) //nolint:errorlint // See above.
	}
	return (&net.Dialer{}).DialContext(ctx, NetworkUnix, path)
}
