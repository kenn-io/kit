package daemon

import (
	"context"
	"fmt"
	"net"
	"os"
	"runtime"

	"golang.org/x/sys/unix"
)

// dialInFolder connects to the socket called name in the open folder dir. macOS
// has no path for an open folder, so a separate thread enters the folder and
// connects by name. The rest of the process keeps its working folder.
func dialInFolder(ctx context.Context, dir *os.File, name string) (net.Conn, error) {
	type result struct {
		conn net.Conn
		err  error
	}
	done := make(chan result, 1)
	go func() {
		// Without an unlock, the thread ends together with this goroutine.
		runtime.LockOSThread()
		if err := unix.PthreadFchdir(int(dir.Fd())); err != nil {
			done <- result{err: fmt.Errorf("enter socket folder: %w", err)}
			return
		}
		conn, err := (&net.Dialer{}).DialContext(ctx, NetworkUnix, name)
		done <- result{conn: conn, err: err}
	}()
	dialed := <-done
	return dialed.conn, dialed.err
}
