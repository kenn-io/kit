package pack

import (
	"bytes"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// requirePackRoundTrip writes blobs to a new pack and requires a reader to
// return the same entries and bytes in the same order.
func requirePackRoundTrip(tb testing.TB, crypter *Crypter, blobs [][]byte) {
	tb.Helper()
	require := require.New(tb)
	dir := tb.TempDir()
	w, err := NewWriter(dir, WriterOptions{Crypter: crypter})
	require.NoError(err)
	wrote := make([]Entry, 0, len(blobs))
	for _, blob := range blobs {
		entry, err := w.Append(blob)
		require.NoError(err)
		wrote = append(wrote, entry)
	}
	path := filepath.Join(dir, w.ID()+".mvpack")
	sealed, err := w.Seal(path)
	require.NoError(err)
	require.Len(sealed, len(wrote))
	r, err := OpenReader(path, crypter)
	require.NoError(err)
	defer func() { _ = r.Close() }()
	got := r.Entries()
	require.Len(got, len(wrote))
	for i, entry := range got {
		require.Equal(wrote[i], entry)
		raw, err := r.ReadBlob(entry)
		require.NoError(err)
		require.True(bytes.Equal(blobs[i], raw), "blob %d changed", i)
	}
}

func TestEmptyPackRoundTrips(t *testing.T) {
	crypter, err := NewCrypter(testKey(21))
	require.NoError(t, err)
	t.Run("plain", func(t *testing.T) { requirePackRoundTrip(t, nil, nil) })
	t.Run("encrypted", func(t *testing.T) { requirePackRoundTrip(t, crypter, nil) })
}
