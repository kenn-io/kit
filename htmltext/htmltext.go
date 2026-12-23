// Package htmltext converts HTML to plain text for display and search.
//
// A blank line separates paragraphs. A line break separates table rows and
// other blocks, such as headings and list items, and a tab separates table
// cells. Runs of whitespace become one space, except inside pre elements.
// Images become their alt text.
//
// The output omits scripts, styles, the page title, templates, iframes,
// noscript content, audio and video fallback content, and datalist options. It
// includes text hidden by CSS or the hidden attribute.
//
// Some input has limits:
//   - Convert returns an error if elements nest more than 512 deep.
//   - Text from table cells that aren't inside a table can run together.
//   - A self-closing <template/> in HTML embedded in SVG or MathML can hide the rest of the document.
package htmltext

import (
	"net/url"
	"regexp"
	"strings"
	"unicode"

	"golang.org/x/net/html"
	a "golang.org/x/net/html/atom"
)

// Options controls what Convert includes in its output.
type Options struct {
	// KeepLinks adds a link's address in parentheses after its text. If the
	// link has no text, the address takes its place. If the text already is the
	// address, it appears once.
	//
	// Only absolute HTTP and HTTPS URLs and mailto links are added. A mailto
	// link shows just the email address. URLs that contain a username or
	// password are never added.
	KeepLinks bool
}

// Convert returns the plain text of an HTML document or fragment. It returns an
// error if the HTML parser fails.
func Convert(source string, opts Options) (string, error) {
	doc, err := html.Parse(strings.NewReader(withoutForeignTemplates(source)))
	if err != nil {
		return "", err
	}
	w := writer{opts: opts}
	w.walk(doc, false)
	return w.String(), nil
}

var templateStart = regexp.MustCompile(`(?i)<template[\s\f/>]`)

// The HTML parser stops at an HTML template inside SVG or MathML.
// Skip those templates before parsing, keeping the original bytes around them.
func withoutForeignTemplates(source string) string {
	if !templateStart.MatchString(source) {
		return source
	}
	z := html.NewTokenizer(strings.NewReader(source))
	var out strings.Builder
	open, outer := []string{}, []string{} // open svg, math and integration point elements
	var depth, offset, keep, opening int
	for {
		z.AllowCDATA(inForeign(open))
		kind := z.Next()
		start := offset
		offset += len(z.Raw())
		if kind == html.ErrorToken {
			if keep == 0 {
				return source
			}
			out.WriteString(source[keep:])
			return out.String()
		}
		if len(open) > 0 && kind == html.SelfClosingTagToken {
			z.NextIsNotRawText()
		}
		if kind != html.StartTagToken && kind != html.EndTagToken && kind != html.SelfClosingTagToken {
			continue
		}
		b, hasAttr := z.TagName()
		name := string(b)
		open = breakOut(z, kind, name, hasAttr, open)
		if kind == html.SelfClosingTagToken {
			continue
		}
		switch name {
		case "svg", "math", "foreignobject", "desc", "title", "mi", "mo", "mn", "ms", "mtext", "annotation-xml":
			if kind == html.EndTagToken {
				for i := len(open) - 1; i >= 0; i-- {
					if open[i] == name {
						open = open[:i]
						break
					}
				}
			} else if len(open) > 0 || name == "svg" || name == "math" {
				if name == "title" && inForeign(open) {
					z.NextIsNotRawText()
				}
				open = append(open, name)
			}
		case "template":
			if kind == html.StartTagToken {
				if depth == 0 {
					if len(open) == 0 || inForeign(open) {
						continue
					}
					opening, outer, open = start, open, []string{""}
				}
				depth++
			} else if depth > 0 {
				depth--
				if depth == 0 {
					out.WriteString(source[keep:opening])
					// Keep adjacent text and character references separate.
					out.WriteString("<!---->")
					keep, open = offset, outer
				}
			}
		}
	}
}

// inForeign reports whether the innermost open element is SVG or MathML.
func inForeign(open []string) bool {
	return len(open) > 0 && (open[len(open)-1] == "svg" || open[len(open)-1] == "math")
}

// breakOut closes the open SVG and MathML elements if the HTML parser leaves
// them at this tag.
func breakOut(z *html.Tokenizer, kind html.TokenType, name string, hasAttr bool, open []string) []string {
	var leaves bool
	if kind == html.EndTagToken {
		leaves = name == "p" || name == "br"
	} else {
		leaves = breakoutStart(z, name, hasAttr)
	}
	for leaves && inForeign(open) {
		open = open[:len(open)-1]
	}
	return open
}

func breakoutStart(z *html.Tokenizer, name string, hasAttr bool) bool {
	switch name {
	case "b", "big", "blockquote", "body", "br", "center", "code", "dd", "div", "dl", "dt", "em", "embed",
		"h1", "h2", "h3", "h4", "h5", "h6", "head", "hr", "i", "img", "li", "listing", "menu", "meta", "nobr",
		"ol", "p", "pre", "ruby", "s", "small", "span", "strong", "strike", "sub", "sup", "table", "tt", "u", "ul", "var":
		return true
	case "font":
		for hasAttr {
			var key []byte
			key, _, hasAttr = z.TagAttr()
			if k := string(key); k == "color" || k == "face" || k == "size" {
				return true
			}
		}
	}
	return false
}

func (w *writer) walk(n *html.Node, pre bool) {
	if n.Type == html.TextNode {
		if pre {
			w.flush()
			w.WriteString(n.Data)
		} else {
			w.text(n.Data)
		}
		return
	}
	if n.Type == html.ElementNode && excluded(n) {
		return
	}
	tag := n.DataAtom
	if tag == a.Tr {
		w.row(n, pre)
		return
	}
	switch tag {
	case a.Img:
		w.text(attr(n, "alt"))
		return
	case a.Br:
		if pre {
			w.flush()
			w.WriteByte('\n')
		} else {
			w.line(min(2, w.lines+1))
		}
		return
	case a.P:
		w.line(2)
		defer w.line(2)
	case a.A:
		if w.opts.KeepLinks {
			if address := destination(attr(n, "href")); address != "" {
				defer w.link(w.Len(), address)
			}
		}
	default:
		if block(tag) {
			w.line(1)
			defer w.line(1)
		}
	}
	for child := range n.ChildNodes() {
		w.walk(child, pre || tag == a.Pre)
	}
}

func (w *writer) link(start int, address string) {
	words := strings.TrimSpace(w.String()[start:])
	if words == "" {
		w.text(" " + address + " ")
	} else if words != address {
		w.WriteString(" (" + address + ")")
	}
}

type writer struct {
	strings.Builder
	lines int
	space bool
	opts  Options
}

// row writes a table row, converting each cell on its own.
func (w *writer) row(n *html.Node, pre bool) {
	var cells []string
	for cell := range n.ChildNodes() {
		if cell.DataAtom == a.Td || cell.DataAtom == a.Th {
			c := writer{opts: w.opts}
			c.walk(cell, pre)
			cells = append(cells, c.String())
		}
	}
	if joined := strings.TrimRight(strings.Join(cells, "\t"), "\t"); joined != "" {
		w.line(1)
		w.flush()
		w.WriteString(joined)
		w.line(1)
	}
}

func (w *writer) line(n int) {
	w.lines = max(w.lines, n)
}

func (w *writer) flush() {
	if w.Len() > 0 {
		if w.lines > 0 {
			w.WriteString("\n\n"[:w.lines])
		} else if w.space {
			w.WriteByte(' ')
		}
	}
	w.lines, w.space = 0, false
}

func (w *writer) text(s string) {
	for _, r := range s {
		if unicode.IsSpace(r) {
			w.space = true
			continue
		}
		if w.space || w.lines > 0 {
			w.flush()
		}
		w.WriteRune(r)
	}
}

func attr(t *html.Node, key string) string {
	for _, v := range t.Attr {
		if v.Key == key {
			return v.Val
		}
	}
	return ""
}

// urlBreaks removes the characters browsers ignore anywhere in a URL.
var urlBreaks = strings.NewReplacer("\t", "", "\n", "", "\r", "")

func destination(raw string) string {
	raw = strings.TrimSpace(urlBreaks.Replace(raw))
	u, err := url.Parse(raw)
	if err != nil || u.User != nil {
		return ""
	}
	switch u.Scheme {
	case "http", "https":
		if u.Hostname() != "" {
			return raw
		}
	case "mailto":
		if address, err := url.PathUnescape(u.Opaque); err == nil && strings.IndexFunc(address, unicode.IsControl) < 0 {
			return address
		}
	}
	return ""
}

func excluded(n *html.Node) bool {
	switch n.Data {
	case "script", "style", "title", "template", "noscript", "iframe", "noembed", "noframes", "rp", "audio", "video", "datalist":
		return true
	case "desc", "defs", "metadata", "symbol":
		return n.Namespace == "svg"
	case "annotation", "annotation-xml":
		return n.Namespace == "math"
	}
	return false
}

func block(tag a.Atom) bool {
	switch tag {
	case a.Address, a.Article, a.Aside, a.Blockquote, a.Caption, a.Center, a.Dd, a.Details, a.Dialog, a.Dir, a.Div, a.Dl, a.Dt, a.Fieldset, a.Figcaption, a.Figure, a.Footer, a.Form, a.H1, a.H2, a.H3, a.H4, a.H5, a.H6, a.Header, a.Hgroup, a.Hr, a.Legend, a.Li, a.Main, a.Menu, a.Nav, a.Ol, a.Optgroup, a.Option, a.Listing, a.Plaintext, a.Pre, a.Search, a.Table, a.Xmp, a.Section, a.Summary, a.Ul:
		return true
	default:
		return false
	}
}
