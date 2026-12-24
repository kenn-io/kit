// Package configedit changes TOML settings without reformatting unrelated lines.
package configedit

import (
	"bytes"
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"
	"strings"

	"github.com/creachadair/tomledit/parser"
	v2 "github.com/pelletier/go-toml/v2"
	"github.com/pelletier/go-toml/v2/unstable"
)

type table = map[string]any

func equal(a, b any) bool {
	switch x := a.(type) {
	case float64:
		y, ok := b.(float64)
		return ok && (math.Float64bits(x) == math.Float64bits(y) || math.IsNaN(x) && math.IsNaN(y))
	case table:
		y, ok := b.(table)
		return ok && maps.EqualFunc(x, y, equal)
	case []table:
		y, ok := b.([]table)
		return ok && slices.EqualFunc(x, y, func(a, b table) bool { return equal(a, b) })
	case []any:
		y, ok := b.([]any)
		return ok && slices.EqualFunc(x, y, equal)
	}
	return reflect.DeepEqual(a, b)
}

// matchRows returns the index in old of each row in next, or -1 for a new row.
// It pairs identical rows first, then rows whose keys fields are equal. It never
// pairs by position, which could give a new row a deleted row's text. Rows that
// set none of the keys fields count as equal, so they can still pair that way.
func matchRows(keys []string, old, next []table) []int {
	used := make([]bool, len(old))
	matches := make([]int, len(next))
	for i := range matches {
		matches[i] = -1
	}
	// Compare rows by their encoded TOML, which matches NaNs and tells 0.0 from
	// -0.0, including in nested fields. Pair equal rows in file order.
	for _, fields := range [][]string{nil, keys} {
		key := func(row table) string {
			if len(fields) > 0 {
				id := table{}
				for _, k := range fields {
					if v, ok := row[k]; ok {
						id[k] = v
					}
				}
				row = id
			}
			text, err := encodeValue(row)
			if err != nil {
				return ""
			}
			return text
		}
		index := make(map[string][]int, len(old))
		for j, row := range old {
			if !used[j] {
				k := key(row)
				if k != "" {
					index[k] = append(index[k], j)
				}
			}
		}
		for i, row := range next {
			if matches[i] < 0 {
				k := key(row)
				if ids := index[k]; len(ids) > 0 {
					matches[i], used[ids[0]] = ids[0], true
					index[k] = ids[1:]
				}
			}
		}
		if len(keys) == 0 {
			break
		}
	}
	return matches
}

type keyPath []string

func (p keyPath) child(k string) keyPath { return append(slices.Clip(p), k) }
func changes(old, next table) []string {
	keys := maps.Clone(next)
	if keys == nil {
		keys = table{}
	}
	maps.Copy(keys, old)
	for k := range keys {
		if equal(old[k], next[k]) {
			delete(keys, k)
		}
	}
	return slices.Sorted(maps.Keys(keys))
}

func (r Rules) editTOML(data []byte, base keyPath, old, next table) ([]byte, error) {
	keys := changes(old, next)
	if len(keys) == 0 {
		return data, nil
	}
	ss, err := r.statements(data)
	if err != nil {
		return nil, err
	}
	// Index assignments and insertion points once, including dotted parents.
	assignments := map[string]statement{}
	headers := map[string]keyPath{}
	parents := map[string][]statement{}
	for _, s := range ss {
		if s.kind == unstable.KeyValue {
			assignments[parser.Key(s.key).String()] = s
			for i := s.section; i < len(s.key); i++ {
				name := parser.Key(s.key[:i]).String()
				parents[name] = append(parents[name], s)
			}
		} else {
			name := parser.Key(s.key).String()
			headers[name] = s.spelling
			parents[name] = append(parents[name], s)
		}
	}
	type edit struct {
		start, end int
		text       string
	}
	var edits []edit
	var structural []keyPath
	nl := newline(data)
	var collect func(keyPath, table, table, []string) error
	collect = func(path keyPath, before, after table, fields []string) error {
		var added strings.Builder
		local := parents[parser.Key(path).String()]
		if len(path) == 0 {
			local = ss
		}
		pos, prefix := insertionPoint(data, local, path)
		for _, k := range fields {
			key := path.child(k)
			name := parser.Key(key).String()
			a, b := before[k], after[k]
			if s, ok := assignments[name]; ok {
				text := s.comments
				if b != nil {
					var err error
					text, err = r.editValue(data, s, b)
					if err != nil {
						return fmt.Errorf("%s: %w", name, err)
					}
				}
				edits = append(edits, edit{s.start, s.end, text})
				continue
			}
			oldTable, wasTable := a.(table)
			nextTable, isTable := b.(table)
			_, isList := b.([]table)
			if isTable && (wasTable || a == nil) {
				if err := collect(key, oldTable, nextTable, changes(oldTable, nextTable)); err != nil {
					return err
				}
			} else if a != nil || isList {
				structural = append(structural, key)
			} else {
				val, err := encodeValue(b)
				if err != nil {
					return fmt.Errorf("%s: %w", name, err)
				}
				added.WriteString(parser.Key(prefix.child(k)).String() + " = " + val + nl)
			}
		}
		if added.Len() > 0 {
			text := added.String()
			if pos < 0 {
				name := slices.Clone(path)
				for i := len(path) - 1; i > 0; i-- {
					if header, ok := headers[parser.Key(path[:i]).String()]; ok {
						copy(name, header)
						break
					}
				}
				text = "[" + parser.Key(name).String() + "]" + nl + text
				pos = len(data) + 1
			}
			edits = append(edits, edit{pos, pos, text})
		}
		return nil
	}
	if err := collect(base, old, next, keys); err != nil {
		return nil, err
	}
	// New sections follow insertions in existing sections, even at EOF.
	slices.SortStableFunc(edits, func(a, b edit) int {
		if a.start == b.start {
			return a.end - b.end
		}
		return a.start - b.start
	})
	var out bytes.Buffer
	pos := 0
	for _, e := range edits {
		if e.start > len(data) {
			e.start, e.end = len(data), len(data)
		}
		out.Write(data[pos:e.start])
		if e.start == e.end && out.Len() > 0 && out.Bytes()[out.Len()-1] != '\n' {
			out.WriteString(nl)
			if e.end == len(data) {
				e.text = strings.TrimSuffix(e.text, nl)
			}
		}
		out.WriteString(e.text)
		pos = e.end
	}
	out.Write(data[pos:])
	data = out.Bytes()
	for _, key := range structural {
		path := key[len(base):]
		data, err = r.editSetting(data, key, lookup(old, path), lookup(next, path))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", parser.Key(key), err)
		}
	}
	return data, nil
}

func encodeValue(v any) (string, error) {
	var buf bytes.Buffer
	if err := v2.NewEncoder(&buf).SetTablesInline(true).Encode(table{"x": v}); err != nil {
		return "", err
	}
	return strings.TrimPrefix(strings.TrimSpace(buf.String()), "x = "), nil
}

func (r Rules) editSetting(data []byte, key keyPath, a, b any) ([]byte, error) {
	ss, err := r.statements(data)
	if err != nil {
		return nil, err
	}
	old, wasTable := a.(table)
	next, isTable := b.(table)
	from, wasList := a.([]table)
	to, isList := b.([]table)
	if (wasTable && !isTable || wasList && !isList) && b != nil {
		data, err = r.editSetting(data, key, a, nil)
		if err != nil {
			return nil, err
		}
		return r.editTOML(data, key[:len(key)-1], nil, table{key[len(key)-1]: b})
	}
	if wasList || isList {
		return r.editBlocks(data, ss, key, from, to)
	}
	if wasTable || isTable {
		data, err = r.editTOML(data, key, old, next)
		if err != nil || isTable {
			return data, err
		}
		ss, err = r.statements(data)
		if err != nil {
			return nil, err
		}
		for _, s := range ss {
			if parser.Key(key).IsPrefixOf(parser.Key(s.key)) && len(s.key) > len(key) {
				return data, nil
			}
		}
		for _, s := range slices.Backward(ss) {
			if s.kind == unstable.Table && parser.Key(key).IsPrefixOf(parser.Key(s.key)) {
				data = slices.Replace(data, s.start, s.end, []byte(s.comments)...)
			}
		}
		return data, nil
	}
	return data, nil
}

// sectionName capitalizes a new section's parents as the file does. TOML is
// case-sensitive, so [agents.env] would not belong to a row headed [[Agents]].
func sectionName(ss []statement, key keyPath) string {
	best := 0
	name := slices.Clone(key)
	for _, s := range ss {
		n := len(s.key)
		if s.kind != unstable.KeyValue && n > best && parser.Key(s.key).IsPrefixOf(parser.Key(key)) {
			copy(name, s.spelling)
			best = n
		}
	}
	return parser.Key(name).String()
}

func insertionPoint(data []byte, ss []statement, base keyPath) (int, keyPath) {
	var prefix keyPath
	pos, depth := -1, len(base)
	if len(base) == 0 {
		pos = len(data)
	}
	for _, s := range ss {
		if len(base) == 0 && s.kind != unstable.KeyValue {
			pos = min(pos, s.lead)
			break
		}
		if s.kind != unstable.KeyValue && parser.Key(base).Equals(parser.Key(s.key)) {
			pos, depth, prefix = s.end, len(base), nil
		}
		if s.kind == unstable.KeyValue && s.section <= len(base) && parser.Key(base).IsPrefixOf(parser.Key(s.key)) && (s.section == len(base) || depth < len(base) || pos < 0) {
			pos, depth = s.end, s.section
			prefix = s.spelling[depth:len(base)]
		}
	}
	return pos, prefix
}

type rowBlock struct {
	statement
	row, rest []byte
}

// split calls emit for each of the row's statements, passing the end of the
// previous one, and returns the text after the last. emit puts text that stays
// in the row's old position, such as unrelated sections, in b.rest.
func (b *rowBlock) split(data []byte, ss []statement, emit func([]byte, int, statement)) []byte {
	pos := b.start
	for _, s := range ss {
		if s.start >= b.end {
			break
		}
		if s.start >= pos && s.end <= b.end && parser.Key(b.key).IsPrefixOf(parser.Key(s.key)) {
			emit(data, pos, s)
			pos = s.end
		}
	}
	return data[pos:b.end]
}

// deleteStatement keeps the comments of a deleted statement.
func (b *rowBlock) deleteStatement(data []byte, pos int, s statement) {
	b.rest = append(b.rest, data[pos:s.start]...)
	b.rest = append(b.rest, s.comments...)
}

// moveStatement moves a statement and the comments directly above it.
func (b *rowBlock) moveStatement(data []byte, pos int, s statement) {
	start := max(pos, s.lead)
	b.rest = append(b.rest, data[pos:start]...)
	b.row = append(b.row, data[start:s.end]...)
}

func (r Rules) renderBlock(blocks []rowBlock, header string, key keyPath, old []table, next table, j int, nl string) ([]byte, error) {
	if j < 0 {
		return r.editTOML([]byte("[["+header+"]]"+nl), key, nil, next)
	}
	block := blocks[j]
	return r.editTOML(block.row, block.key, old[j], next)
}

func rowBlocks(data []byte, ss []statement, key keyPath, matches []int) []rowBlock {
	var blocks []rowBlock
	for _, s := range ss {
		if !parser.Key(key).IsPrefixOf(parser.Key(s.key)) {
			continue
		}
		if len(s.key) == len(key) && s.kind == unstable.ArrayTable {
			s.start = s.lead
			blocks = append(blocks, rowBlock{statement: s})
		}
		if len(blocks) > 0 {
			blocks[len(blocks)-1].end = s.tail
		}
	}
	kept := make([]bool, len(blocks))
	for _, j := range matches {
		if j >= 0 && j < len(blocks) {
			kept[j] = true
		}
	}
	order := matches
	for i := range blocks {
		b := &blocks[i]
		for len(ss) > 0 && ss[0].start < b.start {
			ss = ss[1:]
		}
		if !kept[i] {
			b.rest = append(b.rest, b.split(data, ss, b.deleteStatement)...)
			continue
		}
		for order[0] < 0 {
			order = order[1:]
		}
		if order[0] == i {
			b.row = bytes.Clone(data[b.start:b.end])
		} else {
			b.row = append(b.row, b.split(data, ss, b.moveStatement)...)
		}
		order = order[1:]
	}
	return blocks
}

func (r Rules) editBlocks(data []byte, ss []statement, key keyPath, old, next []table) ([]byte, error) {
	matches := matchRows(r.RowKeys[strings.Join(key, ".")], old, next)
	blocks := rowBlocks(data, ss, key, matches)
	if len(blocks) != len(old) {
		return nil, fmt.Errorf("cannot match the rows of %[1]s to its [[%[1]s]] sections", parser.Key(key))
	}
	var out bytes.Buffer
	header := sectionName(ss, key)
	pos, i := 0, 0
	nl := newline(data)
	for slot := 0; slot <= len(blocks); slot++ {
		var rest []byte
		if slot < len(blocks) {
			block := blocks[slot]
			out.Write(data[pos:block.start])
			pos, rest = block.end, block.rest
			if block.row == nil {
				out.Write(rest)
				continue
			}
		} else if len(blocks) == 0 {
			out.Write(data)
			pos = len(data)
		}
		// Write any new rows, then the next matched row. The last pass writes the
		// new rows that remain.
		for i < len(matches) {
			j := matches[i]
			row, err := r.renderBlock(blocks, header, key, old, next[i], j, nl)
			if err != nil {
				return nil, err
			}
			if out.Len() > 0 && out.Bytes()[out.Len()-1] != '\n' {
				out.WriteString(nl)
			}
			out.Write(row)
			if (pos < len(data) || len(rest) > 0) && !bytes.HasSuffix(row, []byte("\n")) {
				out.WriteString(nl)
			}
			i++
			if j >= 0 {
				out.Write(rest)
				break
			}
		}
	}
	out.Write(data[pos:])
	if len(next) > 0 && len(data) > 0 && data[len(data)-1] != '\n' && pos == len(data) {
		return bytes.TrimSuffix(out.Bytes(), []byte(nl)), nil
	}
	return out.Bytes(), nil
}
