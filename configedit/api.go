package configedit

import (
	"bytes"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/creachadair/tomledit/parser"
)

// Rules describes the application's naming and list conventions.
type Rules struct {
	// RowKeys maps a dotted list path to the fields identifying a row.
	RowKeys map[string][]string
	// CaseSensitive reports whether the keys directly in a table are user data.
	// The root path is empty.
	CaseSensitive func(table []string) bool
}

// Edit applies change to a decoded copy of data. Keys are lowercase unless
// CaseSensitive says otherwise. Arrays of tables (including nonempty inline
// lists of tables) are []map[string]any. An empty slice of maps removes a list.
// Edit returns no bytes on error and never modifies data.
func Edit(data []byte, rules Rules, change func(doc map[string]any) error) ([]byte, error) {
	var bom string
	for _, mark := range []string{"\ufeff", "\xff\xfe", "\xfe\xff"} {
		if rest, ok := bytes.CutPrefix(data, []byte(mark)); ok {
			bom, data = mark, rest
			break
		}
	}
	var raw table
	if _, err := toml.Decode(string(data), &raw); err != nil {
		return nil, err
	}
	old, duplicates := rules.decode(raw)
	doc, _ := rules.decode(raw)
	if err := change(doc); err != nil {
		return nil, err
	}
	removeEmptyLists(doc)
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(doc); err != nil {
		return nil, err
	}
	var values table
	if _, err := toml.Decode(buf.String(), &values); err != nil {
		return nil, err
	}
	next, conflicts := rules.decode(values)
	if len(conflicts) > 0 {
		return nil, fmt.Errorf("multiple spellings of %s", parser.Key(conflicts[0]))
	}
	for _, path := range duplicates {
		if !reflect.DeepEqual(lookup(old, path), lookup(next, path)) {
			return nil, fmt.Errorf("multiple spellings of %s", parser.Key(path))
		}
	}
	out, err := rules.editTOML(bytes.Clone(data), nil, old, next)
	if err != nil {
		return nil, err
	}
	var check table
	if _, err := toml.Decode(string(out), &check); err != nil {
		return nil, fmt.Errorf("editing %s: %w", strings.Join(changes(old, next), ", "), err)
	}
	got, remaining := rules.decode(check)
	if !reflect.DeepEqual(duplicates, remaining) {
		return nil, fmt.Errorf("ambiguous spelling after editing %s", strings.Join(changes(old, next), ", "))
	}
	if path := difference(nil, next, got); path != nil {
		return nil, fmt.Errorf("could not preserve setting %s", parser.Key(path))
	}
	return append([]byte(bom), out...), nil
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

func (r Rules) name(base keyPath, k string) string {
	if r.CaseSensitive != nil && r.CaseSensitive(base) {
		return k
	}
	return strings.ToLower(k)
}

func (r Rules) decode(raw table) (table, []keyPath) {
	var duplicates []keyPath
	doc := table{}
	r.merge(nil, doc, raw, &duplicates)
	return doc, duplicates
}

// Merge differently spelled sections, recording ambiguous assignments so
// an edit can't silently overwrite both.
func (r Rules) merge(base keyPath, dst, src table, duplicates *[]keyPath) {
	for _, name := range slices.Sorted(maps.Keys(src)) {
		k := r.name(base, name)
		path := base.child(k)
		v := src[name]
		if child, ok := v.(table); ok {
			m, exists := dst[k].(table)
			if !exists {
				m = table{}
			}
			r.merge(path, m, child, duplicates)
			if exists {
				continue
			}
			v = m
		} else {
			v = r.copyValue(path, v, duplicates)
		}
		if _, exists := dst[k]; exists {
			*duplicates = append(*duplicates, path)
		}
		dst[k] = v
	}
}

func (r Rules) copyValue(path keyPath, v any, duplicates *[]keyPath) any {
	if rows, ok := asRows(v); ok {
		result := make([]table, len(rows))
		for i, row := range rows {
			result[i] = table{}
			r.merge(path, result[i], row, duplicates)
		}
		return result
	}
	switch x := v.(type) {
	case table:
		m := table{}
		r.merge(path, m, x, duplicates)
		return m
	case []any:
		result := make([]any, len(x))
		for i, elem := range x {
			result[i] = r.copyValue(path, elem, duplicates)
		}
		return result
	}
	return v
}

func asRows(v any) ([]table, bool) {
	switch a := v.(type) {
	case []table:
		return a, true
	case []any:
		if len(a) == 0 {
			return nil, false
		}
		rows := make([]table, len(a))
		for i, x := range a {
			row, ok := x.(table)
			if !ok {
				return nil, false
			}
			rows[i] = row
		}
		return rows, true
	}
	return nil, false
}

// Restore names inside a value that has to be encoded as a whole.
func (r Rules) spell(path keyPath, raw, next any) any {
	switch v := next.(type) {
	case table:
		old, _ := raw.(table)
		result := maps.Clone(v)
		counts := map[string]int{}
		for name := range old {
			counts[r.name(path, name)]++
		}
		for k := range counts {
			delete(result, k)
		}
		for name, prior := range old {
			k := r.name(path, name)
			if value, ok := v[k]; ok {
				if counts[k] > 1 {
					// Ambiguous assignments were checked before editing. Keep each original value.
					result[name] = prior
				} else {
					result[name] = r.spell(path.child(k), prior, value)
				}
			}
		}
		return result
	case []any:
		old, _ := raw.([]any)
		result := slices.Clone(v)
		for i := range min(len(old), len(v)) {
			result[i] = r.spell(path, old[i], v[i])
		}
		return result
	case []table:
		rows, _ := asRows(raw)
		old := make([]table, len(rows))
		for i, row := range rows {
			old[i] = table{}
			r.merge(path, old[i], row, new([]keyPath))
		}
		result := slices.Clone(v)
		for i, j := range matchRows(r.RowKeys[strings.Join(path, ".")], old, v) {
			if j >= 0 {
				result[i] = r.spell(path, rows[j], v[i]).(table)
			}
		}
		return result
	}
	return next
}
