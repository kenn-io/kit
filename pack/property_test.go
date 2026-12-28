//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64))

package pack

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
	"hegel.dev/go/hegel"
)

func TestPackRoundTripProperty(t *testing.T) {
	crypter, err := NewCrypter(testKey(21))
	require.NoError(t, err)

	blobs := hegel.Lists(hegel.OneOf(
		hegel.Just([]byte{}),
		hegel.Binary(1, 1),
		hegel.Map(hegel.Integers(1, 2048), func(n int) []byte {
			return bytes.Repeat([]byte("pattern!"), n)
		}),
		hegel.Binary(0, 99),
	)).MaxSize(99)
	for _, tc := range []struct {
		name    string
		crypter *Crypter
	}{
		{name: "plain"},
		{name: "encrypted", crypter: crypter},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hegel.Test(t, func(ht *hegel.T) {
				requirePackRoundTrip(ht, tc.crypter, hegel.Draw(ht, blobs))
			}, hegel.WithTestCases(40))
		})
	}
}
