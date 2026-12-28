//go:build linux || darwin || windows

package daemon

import (
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/fslink"
	"go.kenn.io/kit/safefileio"
)

func TestDialInFolderStaysInCheckedFolder(t *testing.T) {
	root, err := os.MkdirTemp("", "kit-sock-") //nolint:usetesting // t.TempDir can be too long for a socket path.
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	parent, planted, link := filepath.Join(root, "real"), filepath.Join(root, "planted"), filepath.Join(root, "link")
	serveSocketMessage(t, filepath.Join(parent, "run"), "real")
	serveSocketMessage(t, filepath.Join(planted, "run"), "planted")
	_, err = fslink.LinkDir(parent, link)
	require.NoError(t, err)

	dir, err := safefileio.OpenTrustedDir(filepath.Join(link, "run"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = dir.Close() })

	// Another user swaps the link and the parent folder after the check.
	require.NoError(t, os.Remove(link))
	_, err = fslink.LinkDir(planted, link)
	require.NoError(t, err)
	err = os.Rename(parent, filepath.Join(root, "moved"))
	if runtime.GOOS == "windows" {
		require.Error(t, err, "the open folder must hold its parents in place")
	} else {
		require.NoError(t, err)
		_, err = fslink.LinkDir(planted, parent)
		require.NoError(t, err)
	}
	byPath, err := (&net.Dialer{}).DialContext(t.Context(), NetworkUnix, filepath.Join(link, "run", "d.sock"))
	require.NoError(t, err)
	require.Equal(t, "planted", readSocketMessage(t, byPath), "the path must lead to the planted socket")

	conn, err := dialInFolder(t.Context(), dir, "d.sock")
	require.NoError(t, err)
	require.Equal(t, "real", readSocketMessage(t, conn))
}

func TestDialTrustedSocketResolvesParentAfterLink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows removes link/.. from a path before it opens the path")
	}
	root, err := os.MkdirTemp("", "kit-sock-") //nolint:usetesting // t.TempDir can be too long for a socket path.
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	beside, target := filepath.Join(root, "beside"), filepath.Join(root, "target")
	serveSocketMessage(t, beside, "beside the link")
	serveSocketMessage(t, target, "beside the target")
	require.NoError(t, os.Mkdir(filepath.Join(target, "run"), 0o700))
	require.NoError(t, os.Symlink(filepath.Join(target, "run"), filepath.Join(beside, "link")))

	conn, err := dialTrustedSocket(t.Context(), filepath.Join(beside, "link")+"/../d.sock")
	require.NoError(t, err)
	require.Equal(t, "beside the target", readSocketMessage(t, conn))
}

func TestDialTrustedSocketWithLongestName(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Windows temp folder leaves no room for a long name")
	}
	root, err := os.MkdirTemp("/tmp", "k") //nolint:usetesting // The folder must be short so that the name can be long.
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	// The relative folder leaves the whole length limit to the name.
	t.Chdir(root)
	name := strings.Repeat("n", MaxUnixPathLen-1)
	serveMessageAt(t, name, "long name")

	conn, err := dialTrustedSocket(t.Context(), name)
	require.NoError(t, err)
	require.Equal(t, "long name", readSocketMessage(t, conn))
}

// serveSocketMessage sends message to each client of d.sock in a new private dir.
func serveSocketMessage(t *testing.T, dir, message string) {
	t.Helper()
	require.NoError(t, safefileio.EnsurePrivateDir(dir))
	serveMessageAt(t, filepath.Join(dir, "d.sock"), message)
}

func serveMessageAt(t *testing.T, address, message string) {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), NetworkUnix, address)
	require.NoError(t, err)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			_, _ = io.WriteString(conn, message)
			_ = conn.Close()
		}
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		<-done
	})
}

func readSocketMessage(t *testing.T, conn net.Conn) string {
	t.Helper()
	data, err := io.ReadAll(conn)
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	return string(data)
}
