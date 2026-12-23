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
//   - Text from table cells that aren't inside a table can run together.
//   - A blockquote in a later table cell can leave "> " in the middle of a line.
//   - In a document with a template in HTML embedded in SVG or MathML, table rows inside any template can appear in the output.
//     Convert can also omit the contents of an existing <applet data-htmltext-template> element in such a document.
//   - A self-closing HTML template inside SVG or MathML, or an existing
//     <!--htmltext-end--> comment, can prevent recovery of the text that follows.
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
	doc, err := parse(source)
	if err != nil {
		return "", err
	}
	w := writer{opts: opts}
	w.walk(doc, false)
	return w.String(), nil
}

var (
	templateTag       = regexp.MustCompile(`(?i)(</?)(template[\t\n\f\r />])`)
	markedTemplateTag = regexp.MustCompile(`(?i)(</?)applet data-htmltext-(template[\t\n\f\r />])`)
	foreignTag        = regexp.MustCompile(`(?i)<(svg|math)[\t\n\f\r />]`)
)

// The parser can stop without an error at an HTML template inside SVG or
// MathML. Retry only if it missed the final comment.
func parse(source string) (*html.Node, error) {
	if !templateTag.MatchString(source) || !foreignTag.MatchString(source) {
		return html.Parse(strings.NewReader(source))
	}
	const end = "htmltext-end"
	doc, err := html.Parse(strings.NewReader(source + "<!--" + end + "-->"))
	if err != nil {
		return nil, err
	}
	for n := range doc.Descendants() {
		if n.Type == html.CommentNode && n.Data == end {
			return doc, nil
		}
	}
	// An applet keeps a block inside it from closing an enclosing paragraph.
	// Leave the original spelling in place so literal tags can be restored.
	const prefix = "applet data-htmltext-"
	doc, err = html.Parse(strings.NewReader(templateTag.ReplaceAllString(source, "${1}"+prefix+"${2}")))
	if err != nil {
		return nil, err
	}
	for n := range doc.Descendants() {
		if n.DataAtom == a.Applet && len(n.Attr) > 0 && n.Attr[0].Key == "data-htmltext-template" {
			n.Data, n.DataAtom = "template", a.Template
		}
		if n.Type == html.TextNode {
			n.Data = markedTemplateTag.ReplaceAllString(n.Data, "${1}${2}")
		}
		for i := range n.Attr {
			n.Attr[i].Val = markedTemplateTag.ReplaceAllString(n.Attr[i].Val, "${1}${2}")
		}
	}
	return doc, nil
}

func (w *writer) walk(n *html.Node, pre bool) {
	if n.Type == html.TextNode {
		if pre {
			w.flush()
			w.write(n.Data, w.depth)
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
			w.write("\n", w.depth)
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
	case a.Blockquote:
		w.line(1)
		w.depth++
		defer func() {
			w.depth--
			w.low = min(w.low, w.depth)
			w.line(1)
		}()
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
	} else if strings.TrimLeft(words, "> \n") != address {
		w.write(" ("+address+")", w.depth)
	}
}

type writer struct {
	strings.Builder
	lines int
	space bool
	opts  Options

	depth  int  // blockquotes around the current position
	low    int  // least depth since the last content, for blank lines
	quoted bool // whether the last line is inside a blockquote
}

// write appends s, marking each line that s starts with depth quote marks.
func (w *writer) write(s string, depth int) {
	for line := range strings.Lines(s) {
		w.mark(depth).WriteString(line)
	}
}

// mark writes depth quote marks if the next byte starts a line. It returns the
// builder for that byte.
func (w *writer) mark(depth int) *strings.Builder {
	if w.Len() == 0 || w.String()[w.Len()-1] == '\n' {
		w.quoted = depth > 0
		w.WriteString(strings.Repeat("> ", depth))
	}
	return &w.Builder
}

// row writes a table row, converting each cell on its own.
func (w *writer) row(n *html.Node, pre bool) {
	var cells []*writer
	for cell := range n.ChildNodes() {
		if cell.DataAtom == a.Td || cell.DataAtom == a.Th {
			c := &writer{opts: w.opts}
			c.walk(cell, pre)
			cells = append(cells, c)
		}
	}
	if joined := joinCells(cells); joined.Len() > 0 {
		w.line(1)
		w.flush()
		w.writeRow(joined)
		w.line(1)
	}
}

// writeRow writes a joined row, which stays quoted if it ends in a quoted cell.
func (w *writer) writeRow(row *writer) {
	w.write(row.String(), w.depth)
	w.quoted = w.quoted || row.quoted
}

// joinCells joins the cells of a row, starting a new line after a quoted one.
func joinCells(cells []*writer) *writer {
	for len(cells) > 0 && cells[len(cells)-1].Len() == 0 {
		cells = cells[:len(cells)-1]
	}
	row := &writer{}
	for i, cell := range cells {
		row.WriteString(cell.String())
		row.quoted = cell.quoted
		if i == len(cells)-1 {
			break
		}
		if cell.quoted {
			row.WriteByte('\n')
		} else {
			row.WriteByte('\t')
		}
	}
	return row
}

func (w *writer) line(n int) {
	w.lines = max(w.lines, n)
}

func (w *writer) flush() {
	if w.Len() > 0 {
		if w.lines > 0 {
			w.write("\n\n"[:w.lines], min(w.low, w.depth))
		} else if w.space {
			w.mark(w.depth).WriteByte(' ')
		}
	}
	w.lines, w.space, w.low = 0, false, w.depth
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
		w.mark(w.depth).WriteRune(r)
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
