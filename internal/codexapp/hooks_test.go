package codexapp

import (
	"bytes"
	"encoding/json/jsontext"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestListHooks(t *testing.T) {
	for _, tc := range []struct {
		name, response string
		unreported     bool
	}{
		{"one", `{"data":[{"hooks":[{"key":"hook","currentHash":"hash"}],"errors":[]}]}`, false},
		{"none", `{"data":[]}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var input bytes.Buffer
			client := &Client{ctx: t.Context(), input: &input, output: jsontext.NewDecoder(strings.NewReader(`{"id":1,"result":` + tc.response + `}`))}
			hooks, _, err := ListHooks(client, ".")
			if tc.unreported {
				require.ErrorIs(t, err, ErrHooksUnreported)
				return
			}
			require.NoError(t, err)
			require.Len(t, hooks, 1)
			assert.Equal(t, "hash", hooks[0].CurrentHash)
		})
	}
}
