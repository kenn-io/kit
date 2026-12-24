package configedit

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/creachadair/tomledit/parser"
	"github.com/pelletier/go-toml/v2"
)

// Rules says how an application identifies list rows and which keys are
// case-sensitive.
type Rules struct {
	// RowKeys maps a list's dotted path to the fields that identify a row, so
	// Edit can update a changed row in place. In a list with no entry here, a
	// changed row is deleted and written as a new one. Include a field that
	// every row sets: rows that set none of these fields count as the same row
	// and may inherit each other's comments.
	RowKeys map[string][]string
	// CaseSensitive reports whether the keys directly in the table at this path
	// are case-sensitive, such as environment variable names. The root table's
	// path is empty. If CaseSensitive is nil, no keys are.
	CaseSensitive func(table []string) bool
}

// Edit calls change with the settings decoded from data, then returns a copy
// of data with only the edits it made. Edit returns no bytes on error.
//
// Edit keeps every other line as written, except inside a value written inline
// ([...] or {...}): changing anything in it rewrites that whole value on one
// line, with its comments moved above it and every setting's value kept.
//
// Keys in doc are lowercase, and Edit lowercases keys that change adds, unless
// CaseSensitive says otherwise. A list of tables is a []map[string]any, whether
// written as [[sections]] or inline; setting it to an empty []map[string]any
// removes it. An empty table that change adds is not written.
//
// Edit fails if change affects a setting that data assigns more than once with
// different capitalization, such as Port and port.
func Edit(data []byte, rules Rules, change func(doc map[string]any) error) ([]byte, error) {
	bom, data := splitBOM(data)
	var raw table
	if err := toml.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	old, duplicates := rules.decode(raw)
	doc, _ := rules.decode(raw)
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
	next, conflicts := rules.decode(values)
	if len(conflicts) > 0 {
		return nil, fmt.Errorf("the edit sets %s more than once with different capitalization", parser.Key(conflicts[0].path))
	}
	for _, dup := range duplicates {
		if !rules.preserveDuplicate(old, next, dup) {
			return nil, fmt.Errorf("the file sets %s more than once with different capitalization", parser.Key(dup.path))
		}
	}
	out, err := rules.editTOML(bytes.Clone(data), nil, old, next)
	if err != nil {
		return nil, err
	}
	var check table
	if err := toml.Unmarshal(out, &check); err != nil {
		return nil, fmt.Errorf("editing %s produced invalid TOML: %w", strings.Join(changes(old, next), ", "), err)
	}
	got, remaining := rules.decode(check)
	if !reflect.DeepEqual(duplicates, remaining) {
		return nil, fmt.Errorf("editing %s changed which settings appear more than once with different capitalization", strings.Join(changes(old, next), ", "))
	}
	if path := difference(nil, next, got); path != nil {
		return nil, fmt.Errorf("edited TOML has the wrong value for %s", parser.Key(path))
	}
	return append([]byte(bom), out...), nil
}

func splitBOM(data []byte) (string, []byte) {
	for _, mark := range []string{"\ufeff", "\xff\xfe", "\xfe\xff"} {
		if rest, ok := bytes.CutPrefix(data, []byte(mark)); ok {
			return mark, rest
		}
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
	for i, k := range path {
		if rows, ok := val.([]table); ok {
			var values []any
			for _, row := range rows {
				if v := lookup(row, path[i:]); v != nil {
					values = append(values, v)
				}
			}
			return values
		}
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

type duplicate struct {
	path keyPath
	rows []int // Innermost row first, recorded as copyRows returns.
}

func (r Rules) copyRows(path keyPath, rows []table, duplicates *[]duplicate) []table {
	result := make([]table, len(rows))
	for i, row := range rows {
		start := len(*duplicates)
		result[i] = table{}
		r.merge(path, result[i], row, duplicates)
		for j := start; j < len(*duplicates); j++ {
			d := &(*duplicates)[j]
			d.rows = append(d.rows, i)
		}
	}
	return result
}

// Follow the same rows through the edit and record their new positions for
// the final comparison with the decoded output.
func (r Rules) preserveDuplicate(old, next table, dup duplicate) bool {
	var a, b any = old, next
	for i, k := range dup.path {
		if rows, ok := a.([]table); ok {
			updated, _ := b.([]table)
			keys := r.RowKeys[strings.Join(dup.path[:i], ".")]
			last := len(dup.rows) - 1
			if last < 0 || dup.rows[last] >= len(rows) {
				return false
			}
			j := slices.Index(matchRows(keys, rows, updated), dup.rows[last])
			if j < 0 {
				return false
			}
			a, b = rows[dup.rows[last]], updated[j]
			dup.rows[last] = j
			dup.rows = dup.rows[:last]
		}
		left, _ := a.(table)
		right, _ := b.(table)
		a, b = left[k], right[k]
	}
	return equal(a, b)
}

func (r Rules) decode(raw table) (table, []duplicate) {
	var duplicates []duplicate
	doc := table{}
	r.merge(nil, doc, raw, &duplicates)
	return doc, duplicates
}

// merge combines sections whose names differ only in case. It records settings
// assigned more than once so Edit can refuse to change them.
func (r Rules) merge(base keyPath, dst, src table, duplicates *[]duplicate) {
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
			*duplicates = append(*duplicates, duplicate{path: path})
		}
		dst[k] = v
	}
}

func (r Rules) copyValue(path keyPath, v any, duplicates *[]duplicate) any {
	if rows, ok := asRows(v); ok {
		return r.copyRows(path, rows, duplicates)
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

// spell restores the file's capitalization of keys inside a value that is
// rewritten whole.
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
					// Edit refuses changes to a setting assigned more than once, so keep each original value.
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
		if len(rows) == 0 {
			return v
		}
		old := make([]table, len(rows))
		for i, row := range rows {
			old[i] = table{}
			r.merge(path, old[i], row, new([]duplicate))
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
