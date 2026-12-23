// Package htmltext converts HTML to plain text for display and search.
//
// A blank line separates paragraphs. A line break separates table rows and
// other blocks, such as headings and list items, and a tab separates table
// cells. Runs of whitespace become one space, except inside pre elements.
// Images become their alt text.
//
// The output omits scripts, styles, the page title, templates, iframes, and
// noscript content. It includes text hidden by CSS or the hidden attribute.
//
// Some input has limits:
//   - Convert returns an error if elements nest more than 512 deep.
//   - A template element in HTML embedded in SVG or MathML can drop the rest
//     of the document.
//   - Text from table cells that aren't inside a table can run together.
package htmltext

import (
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
	w.walk(doc, false, nil)
	return w.String(), nil
}

func (w *writer) walk(n *html.Node, pre bool, r *row) {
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
	case a.Tr:
		w.line(1)
		r = &row{start: w.Len(), outerTabs: w.tabs, outerEdge: w.edge}
		defer w.endRow(r)
	case a.Td, a.Th:
		if r != nil {
			if r.cells > 0 {
				w.tabs++
				if w.Len() > r.start {
					w.lines = 0
				}
			}
			r.cells++
			w.edge = true
		}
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
		w.walk(child, pre || tag == a.Pre, r)
	}
}

func (w *writer) link(start int, address string) {
	words := strings.TrimSpace(w.String()[start:])
	if words == "" {
		w.text(address)
	} else if words != address {
		w.WriteString(" (" + address + ")")
	}
}

type row struct {
	cells, start, outerTabs int
	outerEdge               bool
}

type writer struct {
	strings.Builder
	lines, tabs int
	space, edge bool
	opts        Options
}

func (w *writer) endRow(r *row) {
	if r.cells > 0 {
		if w.Len() == r.start {
			w.edge, w.tabs = r.outerEdge, r.outerTabs
		} else {
			w.edge, w.tabs = false, 0
			w.lines = 1
		}
	}
	w.line(1)
}

func (w *writer) line(n int) {
	if !w.edge {
		w.lines = max(w.lines, n)
	}
}

func (w *writer) flush() {
	if w.Len() > 0 {
		if w.lines > 0 {
			w.WriteString("\n\n"[:w.lines])
		} else if w.space && w.tabs == 0 && !w.edge {
			w.WriteByte(' ')
		}
	}
	for range w.tabs {
		w.WriteByte('\t')
	}
	w.lines, w.tabs, w.space, w.edge = 0, 0, false, false
}

func (w *writer) text(s string) {
	for _, r := range s {
		if unicode.IsSpace(r) {
			w.space = true
			continue
		}
		if w.space || w.lines > 0 || w.edge {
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

func destination(raw string) string {
	raw = strings.TrimSpace(raw)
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
	case "script", "style", "title", "template", "noscript", "iframe", "noembed", "noframes", "rp":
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
