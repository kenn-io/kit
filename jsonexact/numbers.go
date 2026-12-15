// Package jsonexact provides opt-in decoding for lossless JSON numbers.
package jsonexact

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
)

// Follows the encoding/json/v2 ExampleWithUnmarshalers_rawNumber recipe:
// pre-populating the any with a jsontext.Value lets the standard decoder
// fill it with its own copy of the number.
var numbers = json.UnmarshalFromFunc(func(dec *jsontext.Decoder, dst *any) error {
	if dec.PeekKind() == '0' {
		*dst = jsontext.Value(nil)
	}
	return errors.ErrUnsupported
})

// PreserveNumberLiterals decodes numbers in any into jsontext.Value instead
// of float64, preserving precision, scale and spelling. Non-numbers and
// concrete numeric fields use the standard decoder.
func PreserveNumberLiterals() json.Options {
	return json.WithUnmarshalers(numbers)
}
