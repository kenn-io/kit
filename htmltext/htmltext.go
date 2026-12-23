// Package htmltext converts HTML to plain text for display and search.
//
// A blank line separates paragraphs. A line break separates table rows and
// other blocks, such as headings and list items. Tabs separate table cells
// unless a cell ends with a quoted line, which gets a line break instead.
// Runs of whitespace become one space, except inside pre elements.
// Images become their alt text. Each blockquote adds "> " to the start of
// every line it contains.
//
// The output omits scripts, styles, the page title, templates, iframes,
// noscript content, audio and video fallback content, and datalist options. It
// includes text hidden by CSS or the hidden attribute.
//
// Some input has limits:
//   - Convert returns an error if elements nest more than 512 deep.
//   - A template element in HTML embedded in SVG or MathML can drop the rest
//     of the document.
//   - Text from table cells that aren't inside a table can run together.
//   - A blockquote in a later table cell can leave "> " in the middle of a line.
package htmltext

import (
	"bytes"
	"net/url"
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
	doc, err := html.Parse(strings.NewReader(source))
	if err != nil {
		return "", err
	}
	w := writer{opts: opts}
	w.walk(doc, false)
	return w.String(), nil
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
	switch tag {
	case a.Tr:
		w.row(n, pre)
		return
	case a.Blockquote:
		start := w.Len()
		w.line(1)
		for child := range n.ChildNodes() {
			w.walk(child, pre)
		}
		quote := strings.TrimLeft(string(w.Bytes()[start:]), "\n")
		w.Truncate(w.Len() - len(quote))
		for line := range strings.Lines(quote) {
			w.WriteString("> ")
			w.WriteString(line)
		}
		w.line(1)
		return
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
	words := strings.TrimSpace(string(w.Bytes()[start:]))
	if words == "" {
		w.text(" " + address + " ")
	} else if strings.TrimLeft(words, "> ") != address {
		w.WriteString(" (" + address + ")")
	}
}

type writer struct {
	bytes.Buffer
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
	if joined := joinCells(cells); joined != "" {
		w.line(1)
		w.flush()
		w.WriteString(joined)
		w.line(1)
	}
}

func joinCells(cells []string) string {
	for len(cells) > 0 && cells[len(cells)-1] == "" {
		cells = cells[:len(cells)-1]
	}
	var row strings.Builder
	for i, cell := range cells {
		row.WriteString(cell)
		if i == len(cells)-1 {
			break
		}
		last := cell[strings.LastIndexByte(cell, '\n')+1:]
		if strings.HasPrefix(last, "> ") {
			row.WriteByte('\n')
		} else {
			row.WriteByte('\t')
		}
	}
	return row.String()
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
	case a.Address, a.Article, a.Aside, a.Caption, a.Center, a.Dd, a.Details, a.Dialog, a.Dir, a.Div, a.Dl, a.Dt, a.Fieldset, a.Figcaption, a.Figure, a.Footer, a.Form, a.H1, a.H2, a.H3, a.H4, a.H5, a.H6, a.Header, a.Hgroup, a.Hr, a.Legend, a.Li, a.Main, a.Menu, a.Nav, a.Ol, a.Optgroup, a.Option, a.Listing, a.Plaintext, a.Pre, a.Search, a.Table, a.Xmp, a.Section, a.Summary, a.Ul:
		return true
	default:
		return false
	}
}
