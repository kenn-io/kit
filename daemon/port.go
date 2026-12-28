package daemon

import (
	"context"
	"net"
	"os"
	"strconv"
	"strings"

	"go.kenn.io/kit/atomicfile"
)

// ListenWithSavedPort listens on a TCP address. For port zero, it tries the
// port saved in portFile, then asks the OS for a free port if the saved port
// is missing, invalid, or unavailable. An explicit nonzero port bypasses the file.
// A fallback overwrites portFile, so callers must own the data directory or
// verify that no other process owns it before calling ListenWithSavedPort.
// Errors reading or saving the port don't prevent startup.
// Pass nil for listen to use net.ListenConfig.Listen.
func ListenWithSavedPort(ctx context.Context, address, portFile string, listen func(context.Context, string, string) (net.Listener, error)) (net.Listener, error) {
	if listen == nil {
		listen = (&net.ListenConfig{}).Listen
	}
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	if n, err := net.DefaultResolver.LookupPort(ctx, NetworkTCP, port); err != nil || n != 0 {
		return listen(ctx, NetworkTCP, address)
	}

	data, _ := os.ReadFile(portFile)
	saved := strings.TrimSpace(string(data))
	if n, err := strconv.ParseUint(saved, 10, 16); err == nil && n != 0 {
		ln, err := listen(ctx, NetworkTCP, net.JoinHostPort(host, saved))
		if err == nil {
			return ln, nil
		}
	}

	ln, err := listen(ctx, NetworkTCP, address)
	if err != nil {
		return nil, err
	}
	_, actual, err := net.SplitHostPort(ln.Addr().String())
	if err == nil {
		_ = atomicfile.WriteFile(portFile, []byte(actual+"\n"))
	}
	return ln, nil
}
