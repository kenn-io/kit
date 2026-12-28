package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"path/filepath"

	"go.kenn.io/kit/safefileio"
)

// dialTrustedSocket connects to the Unix socket at address if only trusted
// users can place files in its folder. It checks and uses one open folder, so a
// link or parent folder that changes in between cannot redirect the connection.
func dialTrustedSocket(ctx context.Context, address string) (net.Conn, error) {
	// Split keeps a link before "..", which Dir would resolve wrongly.
	folder, name := filepath.Split(address)
	dir, err := safefileio.OpenTrustedDir(cmp.Or(folder, "."))
	if err != nil {
		return nil, fmt.Errorf("daemon socket folder: %w", err)
	}
	defer func() { _ = dir.Close() }()
	conn, err := dialInFolder(ctx, dir, name)
	if err == nil {
		return conn, nil
	}
	if opErr, ok := errors.AsType[*net.OpError](err); ok {
		// Report the caller's address in place of the one used to connect.
		opErr.Addr = &net.UnixAddr{Name: address, Net: NetworkUnix}
		return nil, err
	}
	return nil, fmt.Errorf("connect to daemon socket %s: %w", address, err)
}
