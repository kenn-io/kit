package jsonexact_test

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/jsonexact"
)

func TestPreserveNumberLiterals(t *testing.T) {
	// Metadata normalization sorts keys but must not change number spelling.
	data := []byte(`{"z":["10",true,false,null],"a":[9007199254740993,10.00,1E+003,-0,1e1000,-1e-1000]}`)
	var value any
	require.NoError(t, json.Unmarshal(data, &value, jsonexact.PreserveNumberLiterals()))
	clear(data)
	assert.Equal(t, map[string]any{
		"z": []any{"10", true, false, nil},
		"a": []any{
			jsontext.Value("9007199254740993"), jsontext.Value("10.00"), jsontext.Value("1E+003"),
			jsontext.Value("-0"), jsontext.Value("1e1000"), jsontext.Value("-1e-1000"),
		},
	}, value)
	encoded, err := json.Marshal(value, json.Deterministic(true))
	require.NoError(t, err)
	assert.Equal(t, `{"a":[9007199254740993,10.00,1E+003,-0,1e1000,-1e-1000],"z":["10",true,false,null]}`, string(encoded))
}

func TestTypedEnvelope(t *testing.T) {
	var action struct {
		Count int            `json:"count"`
		Args  map[string]any `json:"args"`
	}
	data := []byte(`{"count":3,"args":{"id":9007199254740993}}`)
	require.NoError(t, json.Unmarshal(data, &action, jsonexact.PreserveNumberLiterals()))
	assert.Equal(t, 3, action.Count)
	assert.Equal(t, jsontext.Value("9007199254740993"), action.Args["id"])
	require.Error(t, json.Unmarshal([]byte(`{"count":1.5}`), &action, jsonexact.PreserveNumberLiterals()))
}

func TestDecoderReuse(t *testing.T) {
	// Force refills after the number has left the decoder's buffer.
	const literal = "9007199254740993"
	padding := strings.Repeat("x", 4096)
	dec := jsontext.NewDecoder(strings.NewReader(literal + strings.Repeat("\n\""+padding+"\"", 8)))
	opt := jsonexact.PreserveNumberLiterals()
	var first, next any
	require.NoError(t, json.UnmarshalDecode(dec, &first, opt))
	for range 8 {
		require.NoError(t, json.UnmarshalDecode(dec, &next, opt))
		require.Equal(t, padding, next)
	}
	require.ErrorIs(t, json.UnmarshalDecode(dec, &next, opt), io.EOF)
	assert.Equal(t, jsontext.Value(literal), first)
}

func TestInvalidNumberOrTrailingData(t *testing.T) {
	for _, input := range []string{"1e", "[1,]", "1 2"} {
		var value any
		require.Error(t, json.Unmarshal([]byte(input), &value, jsonexact.PreserveNumberLiterals()), input)
	}
}
