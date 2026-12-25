package daemon

import (
	"context"
	"fmt"
	"net"
	"os"
	"runtime"
	"sync"
	"syscall"

	"github.com/ebitengine/purego"
)

// loadThreadFchdir finds the call that changes the working folder of one thread.
var loadThreadFchdir = sync.OnceValues(func() (uintptr, error) {
	handle, err := purego.Dlopen("/usr/lib/libSystem.B.dylib", purego.RTLD_NOW|purego.RTLD_LOCAL)
	if err != nil {
		return 0, err
	}
	return purego.Dlsym(handle, "pthread_fchdir_np")
})

// dialInFolder connects to the socket called name in the open folder dir. macOS
// has no path for an open folder, so a separate thread enters the folder and
// connects by name. The rest of the process keeps its working folder.
func dialInFolder(ctx context.Context, dir *os.File, name string) (net.Conn, error) {
	fchdir, err := loadThreadFchdir()
	if err != nil {
		return nil, fmt.Errorf("load pthread_fchdir_np: %w", err)
	}
	type result struct {
		conn net.Conn
		err  error
	}
	done := make(chan result, 1)
	go func() {
		// Without an unlock, the thread ends together with this goroutine.
		runtime.LockOSThread()
		status, _, errno := purego.SyscallN(fchdir, dir.Fd())
		if int32(status) != 0 {
			done <- result{err: fmt.Errorf("enter daemon socket folder: %w", syscall.Errno(uint32(errno)))}
			return
		}
		conn, err := (&net.Dialer{}).DialContext(ctx, NetworkUnix, name)
		done <- result{conn: conn, err: err}
	}()
	dialed := <-done
	return dialed.conn, dialed.err
}
