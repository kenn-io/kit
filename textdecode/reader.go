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

// Reader reports the selected encoding and tracks malformed UTF-8 or ASCII
// as the caller reads. Charset is empty when no supported declaration was
// found. In that case, as for UTF-8 and ASCII, only invalid UTF-8 bytes are
// decoded as Windows-1252.
type Reader struct {
	io.Reader
	Charset string
	Invalid bool
}

var ascii, _ = ianaindex.MIME.Encoding("us-ascii")

var isoAlias = regexp.MustCompile(`^(?:iso8859_|8859[-_])([0-9]+)$`)

func lookup(label string) (encoding.Encoding, string) {
	label = strings.ToLower(strings.TrimSpace(label))
	if enc, _ := ianaindex.MIME.Encoding(label); label == "ascii" || enc == ascii {
		return nil, "us-ascii"
	}
	switch label {
	case "cp949":
		label = "euc-kr"
	case "cp950":
		label = "big5"
	case "cp874":
		label = "windows-874"
	case "cp-850":
		label = "cp850"
	case "cp932":
		label = "shift_jis"
	case "utf8mb4":
		label = "utf-8"
	case "latin-1":
		label = "latin1"
	case "latin9":
		label = "iso-8859-15"
	case "eucjp":
		label = "euc-jp"
	case "euckr":
		label = "euc-kr"
	case "big-5":
		label = "big5"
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
	if enc, name := charset.Lookup(canonical); enc != nil && name != "replacement" {
		return enc, name
	}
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

// NewReader uses a supported label first. Otherwise it checks for a UTF-8
// or UTF-16 byte order mark, then, for HTML, a meta declaration in the first
// 1024 bytes. It consumes a matching byte order mark.
func NewReader(ctx context.Context, src io.Reader, label string, isHTML bool) (*Reader, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	src = contextReader{ctx, src}
	enc, name := lookup(label)
	n := 3
	if isHTML && name == "" {
		n = 1024
	} else if name != "" && name != "utf-8" && !strings.HasPrefix(name, "utf-16") {
		n = 0
	}
	if n > 0 {
		prefix, err := io.ReadAll(io.LimitReader(src, int64(n)))
		if err != nil {
			return nil, fmt.Errorf("read charset prefix: %w", err)
		}
		genericUTF16 := false
		if name == "utf-16le" {
			declared, _ := ianaindex.IANA.Encoding(strings.TrimSpace(label))
			genericUTF16 = declared != unicode.UTF16(unicode.LittleEndian, unicode.IgnoreBOM)
		}
		for _, mark := range []struct{ prefix, name string }{
			{"\xef\xbb\xbf", "utf-8"}, {"\xff\xfe", "utf-16le"}, {"\xfe\xff", "utf-16be"},
		} {
			if (name == "" || name == mark.name || genericUTF16 && mark.name == "utf-16be") && bytes.HasPrefix(prefix, []byte(mark.prefix)) {
				enc, name = lookup(mark.name)
				prefix = prefix[len(mark.prefix):]
				break
			}
		}
		if isHTML && name == "" {
			enc, name = metaEncoding(prefix)
		}
		src = io.MultiReader(bytes.NewReader(prefix), src)
	}
	r := &Reader{Charset: name}
	if enc == nil || name == "utf-8" {
		r.Reader = transform.NewReader(src, &recovery{reader: r})
	} else {
		r.Reader = enc.NewDecoder().Reader(src)
	}
	r.Reader = contextReader{ctx, r.Reader}
	return r, nil
}

// Skip quoted parameter values before looking for a charset inside content.
var metaCharset = regexp.MustCompile(`(?i)"(?:[^"\\]|\\.)*"|'(?:[^'\\]|\\.)*'|(?:^|[;[:space:]])charset\s*=\s*(?:'([^']+)'|"([^"]+)"|([^'";[:space:]]+))`)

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
			var label, content string
			var pragma bool
			for more {
				key, val, next := z.TagAttr()
				more = next
				switch string(key) {
				case "charset":
					label = string(val)
				case "http-equiv":
					pragma = strings.EqualFold(string(val), "content-type")
				case "content":
					content = string(val)
				}
			}
			if label == "" && pragma {
				for _, match := range metaCharset.FindAllStringSubmatch(content, -1) {
					label = match[1] + match[2] + match[3]
					if label != "" {
						break
					}
				}
			}
			enc, name := lookup(label)
			if strings.HasPrefix(name, "utf-16") {
				return lookup("utf-8")
			}
			// The declaration itself must still read as HTML in this encoding.
			if enc != nil {
				const tag = "<meta charset=utf-8>"
				if decoded, err := enc.NewDecoder().String(tag); err != nil || decoded != tag {
					continue
				}
			}
			if name != "" {
				return enc, name
			}
		}
	}
}

type recovery struct {
	transform.NopResetter
	reader *Reader
}

func (r *recovery) Transform(dst, src []byte, atEOF bool) (written, read int, err error) {
	for read < len(src) {
		if !atEOF && !utf8.FullRune(src[read:]) {
			return written, read, transform.ErrShortSrc
		}
		value, size := utf8.DecodeRune(src[read:])
		if value == utf8.RuneError && size == 1 {
			r.reader.Invalid = true
			value = charmap.Windows1252.DecodeByte(src[read])
		} else if value >= utf8.RuneSelf && r.reader.Charset == "us-ascii" {
			r.reader.Invalid = true
		}
		if len(dst)-written < utf8.RuneLen(value) {
			return written, read, transform.ErrShortDst
		}
		written += utf8.EncodeRune(dst[written:], value)
		read += size
	}
	return written, read, nil
}
