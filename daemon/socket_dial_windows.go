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
		return nil, fmt.Errorf("resolve daemon socket folder: %w", err)
	}
	return (&net.Dialer{}).DialContext(ctx, NetworkUnix, filepath.Join(folder, name))
}
