package daemon

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"

	"go.kenn.io/kit/atomicfile"
)

// ListenWithSavedPort listens on a TCP address. For port zero, it tries the
// port saved in portFile, then asks the OS for a free port if the saved port
// is missing, invalid, or unavailable. It saves the selected port in the
// caller's existing data directory. An explicit port bypasses the file.
// Pass nil for listen to use net.ListenConfig.Listen.
func ListenWithSavedPort(ctx context.Context, address, portFile string, listen func(context.Context, string, string) (net.Listener, error)) (net.Listener, error) {
	if listen == nil {
		listen = (&net.ListenConfig{}).Listen
	}
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	if port != "0" {
		return listen(ctx, NetworkTCP, address)
	}

	data, err := os.ReadFile(portFile)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read saved port: %w", err)
	}
	saved := strings.TrimSpace(string(data))
	if n, err := strconv.ParseUint(saved, 10, 16); err == nil && n != 0 {
		ln, err := listen(ctx, NetworkTCP, net.JoinHostPort(host, saved))
		if err == nil {
			return ln, nil
		}
		if ctx.Err() != nil {
			return nil, err
		}
	}

	ln, err := listen(ctx, NetworkTCP, address)
	if err != nil {
		return nil, err
	}
	_, actual, err := net.SplitHostPort(ln.Addr().String())
	if err == nil {
		err = atomicfile.WriteFile(portFile, []byte(actual+"\n"), atomicfile.WithPrivate())
	}
	if err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("save listener port: %w", err)
	}
	return ln, nil
}
