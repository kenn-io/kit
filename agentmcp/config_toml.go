package agentmcp

import (
	"bytes"
	"reflect"
	"slices"
	"sort"
	"strings"

	"github.com/creachadair/tomledit"
	"github.com/creachadair/tomledit/parser"
)

func editTOML(doc *tomledit.Document, name string, entry map[string]any, takeover bool) ([]byte, error) {
	encoded, err := encodeDocument(AgentCodex, entry)
	if err != nil {
		return nil, err
	}
	replacement, err := tomledit.Parse(bytes.NewReader(encoded))
	if err != nil {
		return nil, err
	}
	inlineEntry, err := tomlValue(reflect.ValueOf(entry))
	if err != nil {
		return nil, err
	}
	key := parser.Key{"mcp_servers", name}
	switch {
	case doc.First("mcp_servers") != nil && doc.First("mcp_servers").IsMapping():
		// TOML inline tables cannot be extended by a later section declaration.
		parent := doc.First("mcp_servers").KeyValue
		inline := parent.Value.X.(parser.Inline)
		var kept parser.Inline
		var comments parser.Comments
		for _, field := range inline {
			if (parser.Key{name}).IsPrefixOf(field.Name) {
				comments = append(comments, tomlKeyComments(field)...)
			} else {
				kept = append(kept, field)
			}
		}
		parent.Block = append(parent.Block, comments...)
		kept = append(kept, &parser.KeyValue{Name: parser.Key{name}, Value: inlineEntry})
		parent.Value.X = kept
	case doc.First(key...) != nil && doc.First(key...).IsMapping():
		// An existing inline table can be replaced without changing its parent.
		target := doc.First(key...).KeyValue
		target.Block = append(target.Block, tomlValueComments(target.Value.X)...)
		target.Value.X = inlineEntry.X
	default:
		var comments, header parser.Comments
		var kept []*tomledit.Section
		position := -1
		for _, section := range doc.Sections {
			if key.IsPrefixOf(section.TableName()) {
				if position < 0 {
					position = len(kept)
				}
				if slices.Equal(section.TableName(), key) {
					header = append(header, tomlHeaderComments(section, takeover)...)
				} else {
					comments = append(comments, tomlHeaderComments(section, false)...)
				}
				comments = append(comments, tomlItemComments(section.Items)...)
			} else {
				kept = append(kept, section)
			}
		}
		doc.Sections = kept
		// Dotted assignments may appear in the global or parent section.
		for _, section := range append([]*tomledit.Section{doc.Global}, doc.Sections...) {
			var items []parser.Item
			for _, item := range section.Items {
				field, ok := item.(*parser.KeyValue)
				if ok && key.IsPrefixOf(append(slices.Clone(section.TableName()), field.Name...)) {
					comments = append(comments, tomlKeyComments(field)...)
				} else {
					items = append(items, item)
				}
			}
			section.Items = items
		}
		items := replacement.Global.Items
		if len(comments) > 0 {
			items = append([]parser.Item{comments}, items...)
		}
		root := &tomledit.Section{Heading: &parser.Heading{Name: key, Block: header}, Items: items}
		sections := []*tomledit.Section{root}
		for _, section := range replacement.Sections {
			section.Name = append(slices.Clone(key), section.Name...)
			sections = append(sections, section)
		}
		if position < 0 {
			position = len(doc.Sections)
		}
		doc.Sections = slices.Insert(doc.Sections, position, sections...)
	}
	var out bytes.Buffer
	if err := tomledit.Format(&out, doc); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// tomlHeaderComments removes manager markers only from a taken-over header.
func tomlHeaderComments(section *tomledit.Section, takeover bool) parser.Comments {
	var comments parser.Comments
	for _, comment := range append(slices.Clone(section.Block), section.Trailer) {
		if comment != "" && (!takeover || managedByComment(comment) == "") {
			comments = append(comments, comment)
		}
	}
	return comments
}

func tomlValue(v reflect.Value) (parser.Value, error) {
	switch v.Kind() {
	case reflect.Interface:
		return tomlValue(v.Elem())
	case reflect.Map:
		var result parser.Inline
		keys := v.MapKeys()
		sort.Slice(keys, func(i, j int) bool { return keys[i].String() < keys[j].String() })
		for _, key := range keys {
			value, err := tomlValue(v.MapIndex(key))
			if err != nil {
				return parser.Value{}, err
			}
			result = append(result, &parser.KeyValue{Name: parser.Key{key.String()}, Value: value})
		}
		return parser.Value{X: result}, nil
	case reflect.Slice, reflect.Array:
		var result parser.Array
		for i := range v.Len() {
			value, err := tomlValue(v.Index(i))
			if err != nil {
				return parser.Value{}, err
			}
			result = append(result, value)
		}
		return parser.Value{X: result}, nil
	default:
		encoded, err := encodeDocument(AgentCodex, map[string]any{"value": v.Interface()})
		if err != nil {
			return parser.Value{}, err
		}
		doc, err := tomledit.Parse(bytes.NewReader(encoded))
		if err != nil {
			return parser.Value{}, err
		}
		return doc.Global.Items[0].(*parser.KeyValue).Value, nil
	}
}

func tomlItemComments(items []parser.Item) parser.Comments {
	var comments parser.Comments
	for _, item := range items {
		switch item := item.(type) {
		case parser.Comments:
			comments = append(comments, item...)
		case *parser.KeyValue:
			comments = append(comments, tomlKeyComments(item)...)
		}
	}
	return comments
}

func tomlKeyComments(field *parser.KeyValue) parser.Comments {
	comments := slices.Clone(field.Block)
	comments = append(comments, tomlValueComments(field.Value.X)...)
	if field.Value.Trailer != "" {
		comments = append(comments, field.Value.Trailer)
	}
	return comments
}

func tomlValueComments(value parser.Datum) parser.Comments {
	var comments parser.Comments
	switch value := value.(type) {
	case parser.Inline:
		for _, field := range value {
			comments = append(comments, tomlKeyComments(field)...)
		}
	case parser.Array:
		for _, item := range value {
			switch item := item.(type) {
			case parser.Comments:
				comments = append(comments, item...)
			case parser.Value:
				comments = append(comments, tomlValueComments(item.X)...)
				if item.Trailer != "" {
					comments = append(comments, item.Trailer)
				}
			}
		}
	}
	return comments
}

// managedByComment returns the manager a "# managed by <manager>" comment
// names, with or without a ": <entry>" suffix. The marker was proposed in
// runkids/skillshare#1188; no manager kit knows of writes it.
func managedByComment(comment string) string {
	text := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(comment), "#"))
	rest, ok := strings.CutPrefix(text, "managed by ")
	if !ok {
		return ""
	}
	manager, _, _ := strings.Cut(rest, ":")
	return strings.TrimSpace(manager)
}

// tomlManager returns the manager named by a marker comment above the
// [mcp_servers.<name>] header or trailing it.
func tomlManager(doc *tomledit.Document, name string) string {
	for _, section := range doc.Sections {
		if !slices.Equal(section.TableName(), parser.Key{"mcp_servers", name}) {
			continue
		}
		for _, comment := range append(slices.Clone(section.Block), section.Trailer) {
			if manager := managedByComment(comment); manager != "" {
				return manager
			}
		}
	}
	return ""
}
