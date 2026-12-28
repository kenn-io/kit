//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64))

package secretref_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/secretref"
	"hegel.dev/go/hegel"
)

// cases is five times Hegel's default. Hegel reuses parts of earlier cases, so
// 100 of them miss rare combinations that 100 independent ones would reach.
const cases = 500

// text draws strings in which half the characters are ones that parsers treat
// specially, such as whitespace, quotes and escapes. hegel.Text rarely puts
// them where they matter, such as at either end.
var text = hegel.Map(
	hegel.Lists(hegel.OneOf(
		hegel.SampledFrom(strings.Split("Aa?~!@#$%^&*_-+=.,:; \t\r\n/\\|([{<'\"`\x00\v\x1b\x7f\ufeff\ufffd\u202eȺ", "")),
		hegel.Characters(),
	)),
	func(chars []string) string { return strings.Join(chars, "") },
)

func TestLiteralAndTextKeepAllBytesProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		value := string(hegel.Draw(ht, hegel.Binary(0, -1)))
		ref := secretref.Ref{Env: "OLD", File: "/old"}
		require.NoError(ht, ref.UnmarshalText([]byte(value)))
		assert.Equal(ht, secretref.Ref{Value: value}, ref)
	}, hegel.WithTestCases(cases))
}

func TestAllRefSourceRoundtripsProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		text := hegel.Draw(ht, text)
		ref := secretref.Literal(text)
		switch hegel.Draw(ht, hegel.Integers(0, 3)) {
		case 1:
			ref = secretref.Ref{Env: "ENV_" + strings.NewReplacer("=", "_", "\x00", "_").Replace(text)}
		case 2:
			ref = secretref.Ref{File: "~/" + strings.ReplaceAll(text, "\x00", "_")}
		case 3:
			ref = secretref.Ref{Credential: "app-" + text}
		}
		data, err := json.Marshal(ref)
		require.NoError(ht, err)
		var decoded secretref.Ref
		require.NoError(ht, json.Unmarshal(data, &decoded))
		assert.Equal(ht, ref, decoded)
		raw, err := ref.MarshalTOML()
		require.NoError(ht, err)
		var doc document
		_, err = toml.Decode("key="+string(raw), &doc)
		require.NoError(ht, err)
		assert.Equal(ht, ref, doc.Key)
		type fieldsOnly secretref.Ref
		data, err = toml.Marshal(struct{ Key fieldsOnly }{fieldsOnly(ref)})
		require.NoError(ht, err)
		var fieldDoc document
		meta, err := toml.Decode(string(data), &fieldDoc)
		require.NoError(ht, err)
		assert.Empty(ht, meta.Undecoded())
		assert.Equal(ht, ref, fieldDoc.Key)
	}, hegel.WithTestCases(cases))
}
