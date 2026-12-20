package httpencoding_test

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/kit/httpencoding"
)

func TestSelect(t *testing.T) {
	one := []string{"gzip"}
	two := []string{"zstd", "gzip"}
	three := []string{"br", "zstd", "gzip"}
	for _, tt := range []struct {
		name      string
		fields    []string
		supported []string
		want      string
	}{
		{"absent", nil, two, ""},
		{"empty", []string{"", " ,\t,"}, one, ""},
		{"unsupported", []string{"br, zstd"}, one, ""},
		{"no supported codings", []string{"*"}, nil, ""},
		{"reserved names", []string{"identity, *"}, []string{"identity", "*"}, ""},
		{"single", []string{"deflate, GZip"}, one, "gzip"},
		{"zero", []string{"gzip;q=0"}, one, ""},
		{"caller order", []string{"gzip, zstd"}, two, "zstd"},
		{"three way tie", []string{"gzip, zstd, br;q=1.000"}, three, "br"},
		{"repeated fields", []string{"br;q=0.7, zstd;q=0.89", " GZIP \t; Q=0.891 "}, three, "gzip"},
		{"caller spelling", []string{"gzip;q=0.001"}, []string{"GZip"}, "GZip"},
		{"wildcard", []string{"*;q=0.9, br;q=0.1"}, three, "zstd"},
		{"explicit exclusion", []string{"gzip;q=0, *"}, one, ""},
		{"wildcard exclusion", []string{"*;q=0, gzip"}, two, "gzip"},
		{"prefer identity", []string{"identity, gzip;q=0.8"}, one, ""},
		{"identity below wildcard", []string{"identity;q=0.1, *;q=0.2"}, one, "gzip"},
		{"identity tie", []string{"identity, gzip"}, one, "gzip"},
		{"identity forbidden", []string{"identity;q=0, *;q=0"}, two, ""},
		{"duplicate weights", []string{"gzip;q=0, zstd;q=0.8", "GZIP, gzip;q=0.2"}, two, "gzip"},
		{"duplicate wildcard", []string{"*;q=0.6, *;q=0.1, gzip;q=0.5"}, two, "zstd"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := http.Header{}
			for _, field := range tt.fields {
				h.Add("Accept-Encoding", field)
			}
			assert.Equal(t, tt.want, httpencoding.Select(h, tt.supported...))
		})
	}
}

func TestMalformedWeightCannotUseWildcard(t *testing.T) {
	for _, param := range []string{
		"q", "q=", "q=.5", "q=-1", "q=1.001", "q=0.0001", "q=2", "q=NaN",
		"q=0.5e0", "q=0.x", "q=0;q=1", "level=1",
	} {
		h := http.Header{"Accept-Encoding": {"gzip;" + param + ", *"}}
		assert.Empty(t, httpencoding.Select(h, "gzip"), param)
	}
}
