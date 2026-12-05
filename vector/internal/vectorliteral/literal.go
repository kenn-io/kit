// Package vectorliteral formats and parses vectors for storage APIs that use text literals.
package vectorliteral

import (
	"fmt"
	"strconv"
	"strings"
)

// Format returns a bracketed, comma-separated float32 literal.
func Format(vector []float32) string {
	var b strings.Builder
	b.WriteByte('[')
	for i, value := range vector {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatFloat(float64(value), 'g', -1, 32))
	}
	b.WriteByte(']')
	return b.String()
}

// Parse decodes a bracketed, comma-separated float32 literal such as "[1,0.5,-2]".
func Parse(literal string) ([]float32, error) {
	trimmed := strings.TrimSpace(literal)
	if len(trimmed) < 2 || trimmed[0] != '[' || trimmed[len(trimmed)-1] != ']' {
		return nil, fmt.Errorf("malformed vector literal %q", literal)
	}
	body := trimmed[1 : len(trimmed)-1]
	if body == "" {
		return nil, nil
	}
	parts := strings.Split(body, ",")
	out := make([]float32, len(parts))
	for i, part := range parts {
		value, err := strconv.ParseFloat(strings.TrimSpace(part), 32)
		if err != nil {
			return nil, fmt.Errorf("malformed vector component %q: %w", part, err)
		}
		out[i] = float32(value)
	}
	return out, nil
}
