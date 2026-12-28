package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/fslink"
	"go.kenn.io/kit/internal/winpath"
	"go.kenn.io/kit/safefileio"
)

func TestDialTrustedSocketThroughJunctionToLongFolder(t *testing.T) {
	folder := strings.Repeat("d", 100)
	link := linkToSocketFolder(t, folder)
	final, err := winpath.RealDir(link)
	require.NoError(t, err)
	short, err := winpath.Short(final)
	require.NoError(t, err)
	if strings.HasSuffix(short, folder) {
		t.Skip("this volume stores no short names")
	}

	conn, err := dialTrustedSocket(t.Context(), filepath.Join(link, "d.sock"))
	require.NoError(t, err)
	require.Equal(t, "long", readSocketMessage(t, conn))
}

func TestDialTrustedSocketExplainsTooLongFolder(t *testing.T) {
	// Twelve short names of eight characters already pass the limit.
	folder := filepath.Join(strings.Split(strings.Repeat("dddddddddd ", 12), " ")...)
	address := filepath.Join(linkToSocketFolder(t, folder), "d.sock")

	_, err := dialTrustedSocket(t.Context(), address)
	require.ErrorContains(t, err, address)
	require.ErrorContains(t, err, "move the socket to a shorter folder")
}

// linkToSocketFolder serves a socket in folder and returns a short junction to it.
func linkToSocketFolder(t *testing.T, folder string) string {
	t.Helper()
	root, err := os.MkdirTemp("", "kit-sock-") //nolint:usetesting // t.TempDir can be too long for a socket path.
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	target, link := filepath.Join(root, folder), filepath.Join(root, "j")
	require.NoError(t, safefileio.EnsurePrivateDir(target))
	require.NoError(t, fslink.CreateJunction(target, link))
	serveMessageAt(t, filepath.Join(link, "d.sock"), "long")
	return link
}
