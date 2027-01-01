//go:build !linux && !darwin && !windows

package daemon

import (
	"context"
	"net"
	"os"
	"strings"
)

// dialInFolder connects by path. These systems offer no shared way to connect
// through an open folder, so a user who controls a link or parent folder can
// still redirect the connection.
func dialInFolder(ctx context.Context, dir *os.File, name string) (net.Conn, error) {
	// Join would resolve "link/.." as text and reach a folder nobody checked.
	return (&net.Dialer{}).DialContext(ctx, NetworkUnix, strings.TrimSuffix(dir.Name(), "/")+"/"+name)
}
