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
	key, spelling        keyPath
	kind                 unstable.Kind
	start, end           int // whole lines, including the final newline
	lead                 int // start of the comment lines directly above
	tail                 int // end of the last comment line before the next lead
	section              int // number of key components supplied by the header
	comments, inner      string
	valueStart, valueEnd int
}

func nodeKey(base keyPath, n *unstable.Node) (keyPath, int) {
	var end int
	for it := n.Key(); it.Next(); {
		raw := it.Node().Raw
		end = int(raw.Offset + raw.Length)
		base = base.child(string(it.Node().Data))
	}
	return base, end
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
			var end int
			s.key, end = nodeKey(section, n)
			s.valueStart = end + bytes.IndexByte(data[end:], '=') + 1
			for data[s.valueStart] == ' ' || data[s.valueStart] == '\t' {
				s.valueStart++
			}
			s.inner = comments(n.Value(), nl)
			s.section = len(section)
			pos = int(n.Raw.Offset + n.Raw.Length)
			s.valueEnd = pos
		} else {
			section, _ = nodeKey(nil, n)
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

func (r Rules) editValue(data []byte, s statement, b any) (string, error) {
	start, end := s.valueStart, s.valueEnd
	switch b.(type) {
	case table, []table, []any:
		var raw table
		if err := toml.Unmarshal(append([]byte("x = "), data[start:end]...), &raw); err != nil {
			return "", err
		}
		b = r.spell(s.key, raw["x"], b)
	}
	val, err := encodeValue(b)
	if err != nil {
		return "", err
	}
	return s.inner + string(data[s.start:start]) + val + string(data[end:s.end]), nil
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
