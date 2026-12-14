// Package jsonexact provides opt-in decoding for lossless JSON numbers.
package jsonexact

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
)

var numbers = json.UnmarshalFromFunc(func(dec *jsontext.Decoder, dst *any) error {
	if dec.PeekKind() != '0' {
		return errors.ErrUnsupported
	}
	token, err := dec.ReadValue()
	if err != nil {
		return err
	}
	// ReadValue borrows storage until the next decoder operation.
	*dst = token.Clone()
	return nil
})

// PreserveNumberLiterals decodes numbers in any into owned jsontext.Value
// tokens instead of float64, preserving precision, scale and spelling.
// Non-numbers and concrete numeric fields use the standard decoder.
// The caller still chooses whether to read a single value or a stream.
func PreserveNumberLiterals() json.Options {
	return json.WithUnmarshalers(numbers)
}
