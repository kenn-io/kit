package daemon

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"

	"go.kenn.io/kit/internal/winpath"
)

// dialInFolder connects to the socket called name in the open folder dir. The
// final path has no links, and Windows refuses to rename the folder or its
// parents while dir is open.
func dialInFolder(ctx context.Context, dir *os.File, name string) (net.Conn, error) {
	folder, err := winpath.FinalPath(windows.Handle(dir.Fd()))
	if err != nil {
		return nil, fmt.Errorf("resolve socket folder: %w", err)
	}
	path := filepath.Join(folder, name)
	if len(path) >= MaxUnixPathLen {
		// The caller's path fits, but a link or short name in it can stand for a
		// longer one. The short form of the final path has no links either.
		short, err := winpath.Short(folder)
		if err != nil {
			return nil, fmt.Errorf("shorten socket folder %s: %w", folder, err)
		}
		if len(filepath.Join(short, name)) >= MaxUnixPathLen {
			return nil, fmt.Errorf("the real path %s has %d bytes, but the limit is %d: move the socket to a shorter folder",
				path, len(path), MaxUnixPathLen-1)
		}
		path = filepath.Join(short, name)
	}
	return (&net.Dialer{}).DialContext(ctx, NetworkUnix, path)
}
