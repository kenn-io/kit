package configedit

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/creachadair/tomledit/parser"
	"github.com/pelletier/go-toml/v2"
)

// Rules says how an application identifies list rows.
type Rules struct {
	// RowKeys maps a list's dotted path to the fields that identify a row, so
	// Edit can update a changed row in place. In a list with no entry here, a
	// changed row is deleted and written as a new one. Include a field that
	// every row sets: rows that set none of these fields count as the same row
	// and may inherit each other's comments.
	RowKeys map[string][]string
}

// Edit calls change with the settings decoded from data, then returns a copy
// of data with only the edits it made. Edit returns no bytes on error.
//
// Edit keeps every other line as written, except inside a value written inline
// ([...] or {...}): changing anything in it rewrites that whole value on one
// line, with its comments moved above it and every setting's value kept.
//
// Keys match exactly. A list of tables is a []map[string]any, whether written
// as [[sections]] or inline. Setting it to an empty []map[string]any removes
// it. Edit skips empty tables added to existing tables. Reordering
// existing sections is unsupported.
func Edit(data []byte, rules Rules, change func(doc map[string]any) error) ([]byte, error) {
	bom, data := splitBOM(data)
	var raw table
	if err := toml.Unmarshal(data, &raw); err != nil {
		var decodeErr *toml.DecodeError
		if errors.As(err, &decodeErr) {
			line, column := decodeErr.Position()
			return nil, fmt.Errorf("line %d, column %d: %w", line, column, err)
		}
		return nil, err
	}
	old := copyTable(raw)
	doc := copyTable(raw)
	if err := change(doc); err != nil {
		return nil, err
	}
	if !utf8.ValidString(fmt.Sprint(doc)) {
		return nil, errors.New("the edit sets text that isn't valid UTF-8")
	}
	removeEmptyLists(doc)
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(doc); err != nil {
		return nil, err
	}
	var values table
	if err := toml.Unmarshal(buf.Bytes(), &values); err != nil {
		return nil, err
	}
	next := copyTable(values)
	out, err := rules.editTOML(bytes.Clone(data), nil, old, next)
	if err != nil {
		return nil, err
	}
	var check table
	if err := toml.Unmarshal(out, &check); err != nil {
		return nil, fmt.Errorf("editing %s produced invalid TOML: %w", strings.Join(changes(old, next), ", "), err)
	}
	if path := difference(nil, next, copyTable(check)); path != nil {
		return nil, fmt.Errorf("edited TOML has the wrong value for %s", parser.Key(path))
	}
	return append([]byte(bom), out...), nil
}

func splitBOM(data []byte) (string, []byte) {
	const mark = "\ufeff"
	if rest, ok := bytes.CutPrefix(data, []byte(mark)); ok {
		return mark, rest
	}
	return "", data
}

func removeEmptyLists(doc table) {
	for k, v := range doc {
		switch x := v.(type) {
		case []table:
			if len(x) == 0 {
				delete(doc, k)
			}
			for _, row := range x {
				removeEmptyLists(row)
			}
		case table:
			removeEmptyLists(x)
		}
	}
}

func lookup(doc table, path keyPath) any {
	var val any = doc
	for _, k := range path {
		m, ok := val.(table)
		if !ok {
			return val
		}
		val = m[k]
	}
	return val
}

func difference(base keyPath, want, got table) keyPath {
	for _, k := range changes(want, got) {
		rows, wantRows := want[k].([]table)
		actual, gotRows := got[k].([]table)
		if wantRows && gotRows && len(rows) == len(actual) {
			for i, row := range rows {
				if p := difference(base.child(k), row, actual[i]); p != nil {
					return p
				}
			}
			continue
		}
		a, ok := want[k].(table)
		b, isTable := got[k].(table)
		if ok && (isTable || got[k] == nil) {
			if p := difference(base.child(k), a, b); p != nil {
				return p
			}
			continue
		}
		return base.child(k)
	}
	return nil
}

// Copy the decoded values so the callback can mutate nested settings, and
// expose arrays of tables as []table regardless of how they were written.
func copyTable(src table) table {
	dst := make(table, len(src))
	for k, v := range src {
		dst[k] = copyValue(v)
	}
	return dst
}

func copyValue(v any) any {
	switch x := v.(type) {
	case table:
		return copyTable(x)
	case []any:
		rows := make([]table, 0, len(x))
		for _, elem := range x {
			row, ok := elem.(table)
			if !ok {
				break
			}
			rows = append(rows, row)
		}
		if len(rows) > 0 && len(rows) == len(x) {
			for i, row := range rows {
				rows[i] = copyTable(row)
			}
			return rows
		}
		result := make([]any, len(x))
		for i, elem := range x {
			result[i] = copyValue(elem)
		}
		return result
	}
	return v
}
