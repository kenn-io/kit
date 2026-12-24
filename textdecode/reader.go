// Package textdecode streams declared character encodings as UTF-8 without guessing.
package textdecode

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"regexp"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/html"
	"golang.org/x/net/html/charset"
	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/ianaindex"
	"golang.org/x/text/encoding/unicode"
	"golang.org/x/text/transform"
)

var ascii, _ = ianaindex.MIME.Encoding("us-ascii")

var isoAlias = regexp.MustCompile(`^(?:iso8859_|8859[-_])([0-9]+)$`)

func lookup(label string) (encoding.Encoding, string) {
	label = strings.ToLower(strings.TrimSpace(label))
	if enc, _ := ianaindex.MIME.Encoding(label); label == "ascii" || enc == ascii {
		return nil, "us-ascii"
	}
	switch label {
	case "utf-16", "csutf16":
		return unicode.UTF16(unicode.LittleEndian, unicode.UseBOM), "utf-16"
	case "cp-850":
		label = "cp850"
	case "cp932":
		label = "shift_jis"
	case "utf8mb4":
		label = "utf-8"
	default:
		if match := isoAlias.FindStringSubmatch(label); match != nil {
			label = "iso-8859-" + match[1]
		}
	}
	if enc, name := charset.Lookup(label); enc != nil && name != "replacement" {
		return enc, name
	}
	fallback, _ := ianaindex.IANA.Encoding(label)
	if fallback == nil {
		return nil, ""
	}
	canonical, _ := ianaindex.MIME.Name(fallback)
	return fallback, strings.ToLower(canonical)
}

type contextReader struct {
	ctx context.Context
	src io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.src.Read(p)
}

// NewReader streams UTF-8 and returns the selected charset. Without a supported
// label, a UTF-8 or UTF-16 byte order mark selects the encoding. HTML also
// honors a meta tag in the first 1024 bytes.
// If the charset is empty, UTF-8, or ASCII, only malformed UTF-8 bytes are
// decoded as Windows-1252.
func NewReader(ctx context.Context, src io.Reader, label string, isHTML bool) (io.Reader, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	src = contextReader{ctx, src}
	enc, name := lookup(label)
	if name == "" {
		limit := int64(3)
		if isHTML {
			limit = 1024
		}
		prefix, err := io.ReadAll(io.LimitReader(src, limit))
		if err != nil {
			return nil, "", fmt.Errorf("read charset prefix: %w", err)
		}
		switch {
		case bytes.HasPrefix(prefix, []byte("\xff\xfe")):
			enc, name = unicode.UTF16(unicode.LittleEndian, unicode.UseBOM), "utf-16le"
		case bytes.HasPrefix(prefix, []byte("\xfe\xff")):
			enc, name = unicode.UTF16(unicode.BigEndian, unicode.UseBOM), "utf-16be"
		case bytes.HasPrefix(prefix, []byte("\xef\xbb\xbf")):
			name = "utf-8"
		case isHTML:
			enc, name = metaEncoding(prefix)
		}
		src = io.MultiReader(bytes.NewReader(prefix), src)
	}
	if enc == nil || name == "utf-8" {
		src = transform.NewReader(src, &recovery{})
	} else {
		src = enc.NewDecoder().Reader(src)
	}
	return contextReader{ctx, src}, name, nil
}

var metaCharset = regexp.MustCompile(`(?i)(?:^|[;\s])charset\s*=\s*(?:"([^"]*)"|'([^']*)'|([^"';\s]+))`)

// DetermineEncoding also guesses when no declaration exists. Tokenize only
// the prefix so callers can distinguish that case from an explicit label.
func metaEncoding(prefix []byte) (encoding.Encoding, string) {
	z := html.NewTokenizer(bytes.NewReader(prefix))
	for {
		switch z.Next() {
		case html.ErrorToken:
			return nil, ""
		case html.TextToken, html.EndTagToken, html.CommentToken, html.DoctypeToken:
			continue
		case html.StartTagToken, html.SelfClosingTagToken:
			tag, more := z.TagName()
			if string(tag) != "meta" {
				continue
			}
			attrs := make(map[string]string)
			for more {
				key, val, next := z.TagAttr()
				more = next
				attrs[string(key)] = string(val)
			}
			label := attrs["charset"]
			if label == "" && strings.EqualFold(attrs["http-equiv"], "content-type") {
				if match := metaCharset.FindStringSubmatch(attrs["content"]); match != nil {
					label = strings.Join(match[1:], "")
				}
			}
			enc, name := lookup(label)
			if strings.HasPrefix(name, "utf-16") {
				return lookup("utf-8")
			}
			if name != "" {
				return enc, name
			}
		}
	}
}

type recovery struct {
	transform.NopResetter
}

func (r *recovery) Transform(dst, src []byte, atEOF bool) (written, read int, err error) {
	for read < len(src) {
		if !atEOF && !utf8.FullRune(src[read:]) {
			return written, read, transform.ErrShortSrc
		}
		value, size := utf8.DecodeRune(src[read:])
		if value == utf8.RuneError && size == 1 {
			value = charmap.Windows1252.DecodeByte(src[read])
		}
		if len(dst)-written < utf8.RuneLen(value) {
			return written, read, transform.ErrShortDst
		}
		written += utf8.EncodeRune(dst[written:], value)
		read += size
	}
	return written, read, nil
}
