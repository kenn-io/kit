//go:build !linux && !darwin && !windows

package daemon

import (
	"context"
	"net"
	"os"
	"path/filepath"
)

// dialInFolder connects by path. These systems offer no shared way to connect
// through an open folder, so a user who controls a link or parent folder can
// still redirect the connection.
func dialInFolder(ctx context.Context, dir *os.File, name string) (net.Conn, error) {
	return (&net.Dialer{}).DialContext(ctx, NetworkUnix, filepath.Join(dir.Name(), name))
}
