package configedit

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"
	"github.com/pelletier/go-toml/v2/unstable"
)

func newline(data []byte) string {
	if bytes.Contains(data, []byte("\r\n")) {
		return "\r\n"
	}
	return "\n"
}

type statement struct {
	key, spelling keyPath
	kind          unstable.Kind
	start, end    int // whole lines, including the final newline
	lead          int // start of the comment lines directly above
	tail          int // end of the last comment line before the next lead
	section       int // number of key components supplied by the header
	comments      string
}

func nodeKey(base keyPath, n *unstable.Node) keyPath {
	for it := n.Key(); it.Next(); {
		base = base.child(string(it.Node().Data))
	}
	return base
}

func comments(n *unstable.Node, nl string) string {
	var out strings.Builder
	for ; n != nil; n = n.Next() {
		if n.Kind == unstable.Comment {
			out.Write(n.Data)
			out.WriteString(nl)
		}
		out.WriteString(comments(n.Child(), nl))
	}
	return out.String()
}

func (r Rules) statements(data []byte) ([]statement, error) {
	p := unstable.Parser{KeepComments: true}
	p.Reset(data)
	var section keyPath
	var result []statement
	nl := newline(data)
	for p.NextExpression() {
		n := p.Expression()
		if n.Kind == unstable.Comment {
			continue
		}
		it := n.Key()
		it.Next()
		pos := int(it.Node().Raw.Offset)
		s := statement{kind: n.Kind, start: bytes.LastIndexByte(data[:pos], '\n') + 1, comments: comments(n, nl)}
		if n.Kind == unstable.KeyValue {
			s.key = nodeKey(section, n)
			s.section = len(section)
			pos = int(n.Raw.Offset + n.Raw.Length)
		} else {
			section = nodeKey(nil, n)
			s.key = section
		}
		s.end = len(data)
		if i := bytes.IndexByte(data[pos:], '\n'); i >= 0 {
			s.end = pos + i + 1
		}
		floor := 0
		if len(result) > 0 {
			floor = result[len(result)-1].end
		}
		s.spelling = s.key
		s.key = slices.Clone(s.key)
		for i, k := range s.key {
			s.key[i] = r.name(s.key[:i], k)
		}
		s.lead = leadStart(data, floor, s.start)
		result = append(result, s)
	}
	for i := range result {
		limit := len(data)
		if i+1 < len(result) {
			limit = result[i+1].lead
		}
		result[i].tail = tailEnd(data, result[i].end, limit)
	}
	if err, ok := errors.AsType[*unstable.ParserError](p.Error()); ok {
		pos := p.Shape(p.Range(err.Highlight)).Start
		return nil, fmt.Errorf("line %d, column %d: %w", pos.Line, pos.Column, err)
	}
	return result, p.Error()
}

func valueRange(line []byte, n *unstable.Node) (int, int) {
	it := n.Key()
	var start int
	for it.Next() {
		r := it.Node().Raw
		start = int(r.Offset + r.Length)
	}
	start += bytes.IndexByte(line[start:], '=') + 1
	for line[start] == ' ' || line[start] == '\t' {
		start++
	}
	return start, int(n.Raw.Offset + n.Raw.Length)
}

func (r Rules) editValue(line []byte, key keyPath, b any) ([]byte, error) {
	p := unstable.Parser{KeepComments: true}
	p.Reset(line)
	if !p.NextExpression() {
		return nil, p.Error()
	}
	n := p.Expression()
	start, end := valueRange(line, n)
	switch b.(type) {
	case table, []table, []any:
		var raw table
		if err := toml.Unmarshal(append([]byte("x = "), line[start:end]...), &raw); err != nil {
			return nil, err
		}
		b = r.spell(key, raw["x"], b)
	}
	val, err := encodeValue(b)
	if err != nil {
		return nil, err
	}
	return []byte(comments(n.Value(), newline(line)) + string(line[:start]) + val + string(line[end:])), nil
}

// leadStart returns the start of the comment lines directly above start. It
// stops at floor, the end of the previous statement, because a
// multiline string there can end with a line that looks like a comment.
func leadStart(data []byte, floor, start int) int {
	for start > floor {
		prev := bytes.LastIndexByte(data[:start-1], '\n') + 1
		if !bytes.HasPrefix(bytes.TrimSpace(data[prev:start]), []byte("#")) {
			break
		}
		start = prev
	}
	return start
}

// tailEnd returns the end of the last comment line before limit, or start if
// there is none, so commented-out entries stay with the statement they follow.
func tailEnd(data []byte, start, limit int) int {
	last := bytes.LastIndexByte(data[start:limit], '#')
	if last < 0 {
		return start
	}
	if i := bytes.IndexByte(data[start+last:limit], '\n'); i >= 0 {
		return start + last + i + 1
	}
	return limit
}
