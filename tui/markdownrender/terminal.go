package markdownrender

import (
	"fmt"
	"strings"

	lipgloss "charm.land/lipgloss/v2"
	"charm.land/lipgloss/v2/table"
	"github.com/charmbracelet/x/ansi"
	"github.com/yuin/goldmark/v2/ast"
	"github.com/yuin/goldmark/v2/extension"
	extast "github.com/yuin/goldmark/v2/extension/ast"
	"github.com/yuin/goldmark/v2/parser"
	"github.com/yuin/goldmark/v2/text"

	"go.kenn.io/kit/tui/termtext"
)

const (
	ansiBoldOn       = "\x1b[1m"
	ansiBoldOff      = "\x1b[22m"
	ansiItalicOn     = "\x1b[3m"
	ansiItalicOff    = "\x1b[23m"
	ansiUnderlineOn  = "\x1b[4m"
	ansiUnderlineOff = "\x1b[24m"
	ansiStrikeOn     = "\x1b[9m"
	ansiStrikeOff    = "\x1b[29m"
)

type inlineStyle uint8

const (
	inlineBold inlineStyle = 1 << iota
	inlineItalic
	inlineUnderline
	inlineStrike
)

type terminalRenderer struct {
	source []byte
	opts   Options
	// links counts the bytes of link addresses drawn so far.
	links *int
}

type listItemLine struct {
	text            string
	hasParentIndent bool
}

func renderMarkdownDocument(markdown string, opts Options) (string, error) {
	source := []byte(markdown)
	p := parser.New(parser.WithExtensions(
		extension.NewGFMParser(),
		extension.NewDefinitionListParser(),
	))
	document := p.Parse(source)
	renderer := terminalRenderer{source: source, opts: opts, links: new(int)}
	out := strings.TrimRight(renderer.renderBlocks(document), "\n")
	if out == "" {
		return "", nil
	}
	return out + "\n", nil
}

func (r terminalRenderer) renderBlocks(parent ast.Node) string {
	var out strings.Builder
	var previous ast.Node
	for node := parent.FirstChild(); node != nil; node = node.NextSibling() {
		block := r.renderBlock(node)
		block = strings.TrimRight(block, "\n")
		if block != "" {
			if out.Len() > 0 {
				separator := "\n\n"
				if _, ok := previous.(*ast.Heading); ok {
					separator = "\n"
				}
				out.WriteString(separator)
			}
			out.WriteString(block)
			previous = node
		}
	}
	return out.String()
}

func (r terminalRenderer) renderBlock(node ast.Node) string {
	switch node := node.(type) {
	case *ast.Heading:
		return ansiBoldOn + r.wrap(r.renderInlinesStyled(node, inlineBold), r.opts.Width) + ansiBoldOff
	case *ast.Paragraph:
		return r.wrap(r.renderInlines(node), r.opts.Width)
	case *ast.CodeBlock:
		return r.renderCodeBlock(node.Value)
	case *ast.HTMLBlock:
		return r.renderHTMLBlock(node)
	case *ast.Blockquote:
		return r.renderBlockquote(node, 1)
	case *ast.List:
		return r.renderList(node, 0)
	case *extast.Table:
		return r.renderTable(node)
	case *extast.DefinitionList:
		return r.renderDefinitionList(node)
	case *ast.ThematicBreak:
		return ""
	default:
		if node.HasChildren() {
			return r.renderBlocks(node)
		}
		return ""
	}
}

func (r terminalRenderer) renderBlockquote(node *ast.Blockquote, depth int) string {
	// Skip quotes that hold only a quote: returning through each of them would
	// copy the text once for every level.
	for node.ChildCount() == 1 {
		only, ok := node.FirstChild().(*ast.Blockquote)
		if !ok {
			break
		}
		node, depth = only, depth+1
	}
	const unit = "| "
	unitWidth := ansi.StringWidth(unit)
	// Marks past the page width would repeat on every line and leave no text
	// column, so only those that fit are drawn.
	marks := min(depth, max(0, (r.opts.Width-1)/unitWidth))
	prefix := strings.Repeat(unit, marks)
	childWidth := max(1, r.opts.Width-marks*unitWidth)
	var out strings.Builder
	for child := node.FirstChild(); child != nil; child = child.NextSibling() {
		var rendered string
		if nested, ok := child.(*ast.Blockquote); ok {
			rendered = r.renderBlockquote(nested, depth+1)
		} else {
			quoted := r
			quoted.opts.Width = childWidth
			block := quoted.renderBlock(child)
			if block == "" {
				continue
			}
			if _, isList := child.(*ast.List); !isList && marks > 0 {
				block = hardWrapLines(block, childWidth)
			}
			rendered = prefixLines(block, prefix)
		}
		if rendered == "" {
			continue
		}
		if out.Len() > 0 {
			out.WriteString("\n\n")
		}
		out.WriteString(rendered)
	}
	return out.String()
}

func (r terminalRenderer) renderList(list *ast.List, indentWidth int) string {
	lines := make([]string, 0, list.ChildCount())
	itemNumber := list.Start
	for child := list.FirstChild(); child != nil; child = child.NextSibling() {
		item, ok := child.(*ast.ListItem)
		if !ok {
			continue
		}
		var markers strings.Builder
		markers.WriteString(listMarker(list, item, itemNumber))
		itemNumber++
		itemList := list
		// Join the markers of items that hold only one other item. Returning
		// through each of them would copy the text once for every level.
		for item.ChildCount() == 1 {
			nested, ok := item.FirstChild().(*ast.List)
			if !ok || nested.ChildCount() != 1 {
				break
			}
			only, ok := nested.FirstChild().(*ast.ListItem)
			if !ok {
				break
			}
			itemList, item = nested, only
			markers.WriteString(listMarker(nested, only, nested.Start))
		}
		marker := markers.String()
		indent := strings.Repeat(" ", indentWidth)
		// Like quote marks, the indent stops at the page width.
		continuationWidth := min(indentWidth+ansi.StringWidth(marker), max(indentWidth, r.opts.Width-1))
		continuation := strings.Repeat(" ", continuationWidth)
		itemLines := r.renderListItem(
			item,
			continuationWidth,
			max(1, r.opts.Width-continuationWidth),
			!itemList.IsTight,
		)
		if len(itemLines) == 0 {
			lines = append(lines, indent+marker)
			continue
		}
		first := itemLines[0].text
		if itemLines[0].hasParentIndent {
			first = strings.TrimPrefix(first, continuation)
		}
		lines = append(lines, indent+marker+first)
		for _, line := range itemLines[1:] {
			if line.text == "" {
				lines = append(lines, "")
			} else if line.hasParentIndent {
				lines = append(lines, line.text)
			} else {
				lines = append(lines, continuation+line.text)
			}
		}
	}
	return strings.Join(lines, "\n")
}

func listMarker(list *ast.List, item *ast.ListItem, number int) string {
	task := taskListMarker(item)
	switch {
	case list.IsOrdered():
		return fmt.Sprintf("%d. ", number) + task
	case task != "":
		return task
	default:
		return "- "
	}
}

func taskListMarker(item *ast.ListItem) string {
	status, ok := extension.TaskStatusOf(item)
	if !ok {
		return ""
	}
	if status == extension.TaskStatusCompleted {
		return "[x] "
	}
	return "[ ] "
}

func (r terminalRenderer) renderListItem(
	item *ast.ListItem,
	nestedIndent, width int,
	separateBlocks bool,
) []listItemLine {
	var lines []listItemLine
	for child := item.FirstChild(); child != nil; child = child.NextSibling() {
		var childLines []string
		hasParentIndent := false
		switch child := child.(type) {
		case *ast.Paragraph:
			content := r.renderInlines(child)
			paragraph := r.wrap(content, width)
			childLines = strings.Split(paragraph, "\n")
		case *ast.List:
			nested := r.renderList(child, nestedIndent)
			childLines = strings.Split(nested, "\n")
			hasParentIndent = true
		default:
			blockRenderer := r
			blockRenderer.opts.Width = width
			block := blockRenderer.renderBlock(child)
			if block != "" {
				if _, isQuote := child.(*ast.Blockquote); !isQuote && r.opts.Width > nestedIndent {
					block = hardWrapLines(block, width)
				}
				childLines = strings.Split(block, "\n")
			}
		}
		if len(childLines) == 0 {
			continue
		}
		if separateBlocks && len(lines) > 0 {
			lines = append(lines, listItemLine{})
		}
		for _, line := range childLines {
			lines = append(lines, listItemLine{
				text:            line,
				hasParentIndent: hasParentIndent,
			})
		}
	}
	return lines
}

func (r terminalRenderer) renderCodeBlock(value text.Lines) string {
	raw := expandTabs(strings.TrimSuffix(value.Str(r.source), "\n"))
	if r.opts.CodeBlockBackground == nil || *r.opts.CodeBlockBackground == "" {
		return raw
	}
	prefix := "\x1b[48;5;" + *r.opts.CodeBlockBackground + "m"
	lines := strings.Split(raw, "\n")
	for i := range lines {
		lines[i] = prefix + lines[i] + "\x1b[49m"
	}
	return strings.Join(lines, "\n")
}

const codeTabWidth = 4

// expandTabs replaces tabs, whose width on screen depends on the terminal, so
// that code can be wrapped to a known width.
func expandTabs(code string) string {
	if !strings.Contains(code, "\t") {
		return code
	}
	lines := strings.Split(code, "\n")
	for i, line := range lines {
		var out strings.Builder
		column := 0
		for part, rest, more := strings.Cut(line, "\t"); ; part, rest, more = strings.Cut(rest, "\t") {
			out.WriteString(part)
			column += ansi.StringWidth(part)
			if !more {
				break
			}
			spaces := codeTabWidth - column%codeTabWidth
			out.WriteString(strings.Repeat(" ", spaces))
			column += spaces
		}
		lines[i] = out.String()
	}
	return strings.Join(lines, "\n")
}

func (r terminalRenderer) renderHTMLBlock(block *ast.HTMLBlock) string {
	value := block.Value.Str(r.source)
	if !r.opts.ShowRawHTML {
		value = stripHTMLTags(value)
	}
	return r.wrap(value, r.opts.Width)
}

func stripHTMLTags(value string) string {
	if !strings.ContainsRune(value, '<') || !strings.ContainsRune(value, '>') {
		return strings.TrimSpace(unescapeTerminalText(value))
	}
	closePos := precomputeHTMLTagEnds(value)
	var out strings.Builder
	for index := 0; index < len(value); {
		if tagLength, ok := htmlTagLengthAt(value, index, closePos); ok {
			index += tagLength
			continue
		}
		out.WriteByte(value[index])
		index++
	}
	return strings.TrimSpace(unescapeTerminalText(out.String()))
}

// precomputeHTMLTagEnds computes, for every byte index i in value, the index of
// the matching unquoted '>' starting from i in the unquoted state (or -1).
func precomputeHTMLTagEnds(value string) []int {
	closePos := make([]int, len(value))
	nextUnquoted, nextSingle, nextDouble := -1, -1, -1
	for i := len(value) - 1; i >= 0; i-- {
		switch value[i] {
		case '>':
			nextUnquoted = i
		case '\'':
			nextUnquoted, nextSingle = nextSingle, nextUnquoted
		case '"':
			nextUnquoted, nextDouble = nextDouble, nextUnquoted
		}
		closePos[i] = nextUnquoted
	}
	return closePos
}

func htmlTagLengthAt(value string, index int, closePos []int) (int, bool) {
	rem := len(value) - index
	if rem < 3 || value[index] != '<' {
		return 0, false
	}
	switch value[index+1] {
	case '/':
		if rem < 4 || !isASCIIAlpha(value[index+2]) {
			return 0, false
		}
	case '!', '?':
	default:
		if !isASCIIAlpha(value[index+1]) {
			return 0, false
		}
	}
	end := closePos[index+2]
	if end < 0 {
		return 0, false
	}
	return end - index + 1, true
}

func isASCIIAlpha(char byte) bool {
	return char >= 'A' && char <= 'Z' || char >= 'a' && char <= 'z'
}

func (r terminalRenderer) renderTable(tbl *extast.Table) string {
	var headers []string
	var rows [][]string
	renderCells := func(row ast.Node) []string {
		cells := make([]string, 0, row.ChildCount())
		for cell := row.FirstChild(); cell != nil; cell = cell.NextSibling() {
			cells = append(cells, r.renderInlines(cell))
		}
		return cells
	}
	for child := tbl.FirstChild(); child != nil; child = child.NextSibling() {
		switch child := child.(type) {
		case *extast.TableHeader:
			headers = renderCells(child)
		case *extast.TableBody:
			for row := child.FirstChild(); row != nil; row = row.NextSibling() {
				rows = append(rows, renderCells(row))
			}
		}
	}
	if all := append([][]string{headers}, rows...); r.tooMuchPadding(all) {
		return plainTable(all)
	}
	t := table.New().
		Border(lipgloss.RoundedBorder()).
		Headers(headers...).
		Rows(rows...)
	return t.String()
}

// tooMuchPadding reports whether borders and padding would make a table many
// times larger than its text. A long cell or many columns widen every row, and a
// cell with several lines makes its whole row taller. Inside quotes, each line
// that wraps repeats the marks, so a wrapped line counts as at least a page line.
func (r terminalRenderer) tooMuchPadding(rows [][]string) bool {
	const limit, pageLine = 64, 80
	var widths []int
	text, height := 0, 0
	for _, row := range rows {
		rowHeight := 1
		widths = append(widths, make([]int, max(0, len(row)-len(widths)))...)
		for i, cell := range row {
			lines := strings.Split(cell, "\n")
			rowHeight = max(rowHeight, len(lines))
			for _, line := range lines {
				widths[i] = max(widths[i], ansi.StringWidth(line))
			}
			text += len(cell)
		}
		text++
		height += rowHeight
	}
	width := len(widths) + 1
	for _, columnWidth := range widths {
		width += columnWidth
	}
	column := max(1, r.opts.Width)
	drawn := height * width
	if wrapped := (width + column - 1) / column; wrapped > 1 {
		drawn = height * wrapped * max(column, pageLine)
	}
	// A short reference can stand for a long link, so the source counts too.
	return drawn > limit*min(text, len(r.source))
}

// plainTable separates cells without padding them. Empty cells at the end of a
// row are left out.
func plainTable(rows [][]string) string {
	lines := make([]string, len(rows))
	for i, row := range rows {
		for len(row) > 0 && row[len(row)-1] == "" {
			row = row[:len(row)-1]
		}
		lines[i] = strings.ReplaceAll(strings.Join(row, " | "), "\n", " ")
	}
	return strings.Join(lines, "\n")
}

func (r terminalRenderer) renderDefinitionList(list *extast.DefinitionList) string {
	parts := make([]string, 0, list.ChildCount())
	for child := list.FirstChild(); child != nil; child = child.NextSibling() {
		var part string
		switch child := child.(type) {
		case *extast.DefinitionTerm:
			part = r.wrap(r.renderInlines(child), r.opts.Width)
		case *extast.DefinitionDescription:
			part = r.renderBlocks(child)
		}
		if part = strings.TrimSpace(part); part != "" {
			parts = append(parts, part)
		}
	}
	return strings.Join(parts, "\n")
}

func (r terminalRenderer) renderInlines(parent ast.Node) string {
	return r.renderInlinesStyled(parent, 0)
}

func (r terminalRenderer) renderInlinesStyled(parent ast.Node, active inlineStyle) string {
	var out strings.Builder
	for node := parent.FirstChild(); node != nil; node = node.NextSibling() {
		switch node := node.(type) {
		case *ast.Text:
			out.WriteString(termtext.SanitizeBlock(node.Value.Value(r.source)))
			if node.HardLineBreak() || node.SoftLineBreak() {
				out.WriteByte('\n')
			}
		case *ast.CodeSpan:
			out.WriteString("`" + node.Value.Value(r.source) + "`")
		case *ast.Strong:
			out.WriteString(r.renderInlineStyle(
				node, active, inlineBold, ansiBoldOn, ansiBoldOff,
			))
		case *ast.Emphasis:
			out.WriteString(r.renderInlineStyle(
				node, active, inlineItalic, ansiItalicOn, ansiItalicOff,
			))
		case *ast.Link:
			out.WriteString(r.renderInlinesStyled(node, active))
			if destination := r.limitLink(visibleLinkDestination(node.Destination.Value(r.source))); destination != "" {
				out.WriteByte(' ')
				out.WriteString(ansiUnderlineOn + destination + ansiUnderlineOff)
			}
		case *ast.Image:
			out.WriteString("[image: " + r.renderInlinesStyled(node, active) + "]")
			if destination := r.limitLink(termtext.SanitizeBlock(node.Destination.Value(r.source))); destination != "" {
				out.WriteByte(' ')
				out.WriteString(destination)
			}
		case *ast.AutoLink:
			value := node.Label
			if r.opts.ShowRawHTML {
				value = node.Text
			}
			label := termtext.SanitizeBlock(value.Value(r.source))
			if strings.HasPrefix(node.Destination.Value(r.source), "mailto:") {
				out.WriteString(label)
			} else {
				out.WriteString(ansiUnderlineOn + label + ansiUnderlineOff)
			}
		case *ast.RawHTML:
			out.WriteString(r.renderRawHTML(node))
		case *extast.Strikethrough:
			out.WriteString(r.renderInlineStyle(
				node, active, inlineStrike, ansiStrikeOn, ansiStrikeOff,
			))
		default:
			if node.HasChildren() {
				out.WriteString(r.renderInlinesStyled(node, active))
			}
		}
	}
	return out.String()
}

func (r terminalRenderer) renderRawHTML(node *ast.RawHTML) string {
	value := node.Value.Str(r.source)
	if r.opts.ShowRawHTML {
		return value
	}
	trimmed := strings.TrimSpace(value)
	if len(trimmed) >= 3 && trimmed[0] == '<' && trimmed[len(trimmed)-1] == '>' {
		fields := strings.Fields(strings.TrimSpace(trimmed[1 : len(trimmed)-1]))
		if len(fields) > 0 && strings.EqualFold(strings.TrimSuffix(fields[0], "/"), "br") {
			return "\n"
		}
	}
	return stripHTMLTags(value)
}

// limitLink shortens link addresses once they add up to far more than the
// document. A short reference can repeat a long address any number of times.
func (r terminalRenderer) limitLink(destination string) string {
	if *r.links > max(100_000, len(r.source)) {
		short := termtext.Truncate(destination, 40, "…")
		// Combining marks take no column, so bound the bytes as well.
		if len(short) > 200 {
			short = strings.ToValidUTF8(short[:200], "") + "…"
		}
		return short
	}
	*r.links += len(destination)
	return destination
}

func visibleLinkDestination(destination string) string {
	value := termtext.SanitizeBlock(destination)
	if strings.HasPrefix(value, "#") {
		return ""
	}
	return value
}

func (r terminalRenderer) renderInlineStyle(
	node ast.Node,
	active, style inlineStyle,
	on, off string,
) string {
	if active&style != 0 {
		return r.renderInlinesStyled(node, active)
	}
	return on + r.renderInlinesStyled(node, active|style) + off
}

func (r terminalRenderer) wrap(value string, width int) string {
	width = max(1, width)
	return ansi.Hardwrap(ansi.Wordwrap(value, width, ""), width, true)
}

func hardWrapLines(value string, width int) string {
	width = max(1, width)
	lines := strings.Split(strings.TrimRight(value, "\n"), "\n")
	wrapped := make([]string, 0, len(lines))
	for _, line := range lines {
		wrapped = append(wrapped, strings.Split(ansi.Hardwrap(line, width, true), "\n")...)
	}
	return strings.Join(wrapped, "\n")
}

func prefixLines(value, prefix string) string {
	lines := strings.Split(strings.TrimRight(value, "\n"), "\n")
	for i := range lines {
		if lines[i] == "" {
			lines[i] = strings.TrimRight(prefix, " ")
		} else {
			lines[i] = prefix + lines[i]
		}
	}
	return strings.Join(lines, "\n")
}
