// Package okf reads and edits the YAML metadata in Open Knowledge Format
// v0.3 Markdown files. Parse accepts partial metadata; callers apply their own
// profile.
package okf

import (
	"bytes"
	"errors"
	"fmt"
	"io"

	"gopkg.in/yaml.v3"
)

// ErrNoFrontmatter means the first line is not an opening delimiter.
var ErrNoFrontmatter = errors.New("missing opening --- frontmatter delimiter")

// Document contains an editable YAML mapping and the uninterpreted Markdown body.
type Document struct {
	Metadata yaml.Node
	Body     []byte
	newline  string
	bom      bool // the file starts with a UTF-8 byte order mark
}

var utf8BOM = []byte("\ufeff")

// isDelimiter ignores trailing whitespace, as other frontmatter readers do.
func isDelimiter(line []byte) bool {
	return string(bytes.TrimRight(line, " \t\r")) == "---"
}

// New creates an empty metadata mapping for body, using its first line ending.
func New(body []byte) *Document {
	newline := "\n"
	if line, _, found := bytes.Cut(body, []byte("\n")); found && bytes.HasSuffix(line, []byte("\r")) {
		newline = "\r\n"
	}
	return &Document{Metadata: yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}, Body: body, newline: newline}
}

// Parse reads a single delimited mapping and retains the remaining bytes as the body.
// Body shares its backing array with src.
func Parse(src []byte) (*Document, error) {
	src, bom := bytes.CutPrefix(src, utf8BOM)
	line, content, _ := bytes.Cut(src, []byte("\n"))
	if !isDelimiter(line) {
		return nil, ErrNoFrontmatter
	}
	if content == nil {
		return nil, errors.New("missing closing --- frontmatter delimiter")
	}
	d := New(src)
	d.bom = bom
	var header []byte
	for rest := content; rest != nil; {
		line, body, _ := bytes.Cut(rest, []byte("\n"))
		if isDelimiter(line) {
			header = content[:len(content)-len(rest)]
			d.Body = body
			break
		}
		rest = body
	}
	if header == nil {
		return nil, errors.New("missing closing --- frontmatter delimiter")
	}
	dec := yaml.NewDecoder(bytes.NewReader(header))
	var doc yaml.Node
	if err := dec.Decode(&doc); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("invalid frontmatter YAML: %w", err)
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, errors.New("frontmatter must contain a single YAML mapping")
	}
	if len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, errors.New("frontmatter must be a YAML mapping")
	}
	d.Metadata = *doc.Content[0]
	// Comments next to a blank line belong to the YAML document, not the mapping.
	d.Metadata.HeadComment = joinComments(doc.HeadComment, d.Metadata.HeadComment)
	d.Metadata.FootComment = joinComments(d.Metadata.FootComment, doc.FootComment)
	if err := validateFrontmatterNode(&d.Metadata); err != nil {
		return nil, fmt.Errorf("invalid frontmatter YAML: %w", err)
	}
	return d, nil
}

const maxFrontmatterAliases = 64

func validateFrontmatterNode(root *yaml.Node) error {
	visited := map[*yaml.Node]bool{}
	aliases := 0
	var walk func(n *yaml.Node, inStack map[*yaml.Node]bool) error
	walk = func(n *yaml.Node, inStack map[*yaml.Node]bool) error {
		if n == nil {
			return nil
		}
		if n.Kind == yaml.AliasNode {
			aliases++
			if aliases > maxFrontmatterAliases {
				return errors.New("too many YAML aliases")
			}
			if n.Alias == nil {
				return errors.New("unresolved YAML alias")
			}
			if inStack[n.Alias] {
				return errors.New("cyclic YAML alias")
			}
			return walk(n.Alias, inStack)
		}
		if visited[n] {
			return nil
		}
		visited[n] = true
		inStack[n] = true
		defer delete(inStack, n)

		switch n.Kind {
		case yaml.MappingNode:
			if len(n.Content)%2 != 0 {
				return errors.New("malformed YAML mapping")
			}
			seen := make(map[string]struct{}, len(n.Content)/2)
			for i := 0; i < len(n.Content); i += 2 {
				k, v := n.Content[i], n.Content[i+1]
				if k.Kind == yaml.AliasNode {
					if k.Alias == nil {
						return errors.New("unresolved YAML alias")
					}
					k = k.Alias
				}
				if k.Kind != yaml.ScalarNode {
					return errors.New("YAML mapping keys must be scalar")
				}
				if k.Tag == "!!merge" {
					return errors.New("YAML merge keys are not supported")
				}
				if _, dup := seen[k.Value]; dup {
					return fmt.Errorf("mapping key %q already defined", k.Value)
				}
				seen[k.Value] = struct{}{}
				if err := walk(v, inStack); err != nil {
					return err
				}
			}
		case yaml.SequenceNode, yaml.DocumentNode:
			for _, child := range n.Content {
				if err := walk(child, inStack); err != nil {
					return err
				}
			}
		case yaml.ScalarNode, yaml.AliasNode:
		}
		return nil
	}
	return walk(root, map[*yaml.Node]bool{})
}

// Field looks up a path of mapping keys. It returns nil if the path is absent.
func (d *Document) Field(keys ...string) *yaml.Node {
	n := &d.Metadata
	for _, key := range keys {
		n = mappingField(n, key)
	}
	return n
}

func mappingField(n *yaml.Node, key string) *yaml.Node {
	if n != nil && n.Kind == yaml.MappingNode {
		for i := 0; i < len(n.Content); i += 2 {
			if n.Content[i].Value == key {
				return n.Content[i+1]
			}
		}
	}
	return nil
}

func joinComments(first, second string) string {
	if first == "" || second == "" {
		return first + second
	}
	return first + "\n\n" + second
}

// Marshal writes the metadata with the original delimiter line ending and
// appends Body verbatim.
func (d *Document) Marshal() ([]byte, error) {
	var header bytes.Buffer
	enc := yaml.NewEncoder(&header)
	enc.SetIndent(2)
	if err := enc.Encode(&d.Metadata); err != nil {
		return nil, fmt.Errorf("encoding frontmatter: %w", err)
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	newline := d.newline
	if newline == "" {
		newline = "\n"
	}
	var result []byte
	if d.bom {
		result = append(result, utf8BOM...)
	}
	result = append(result, "---"+newline...)
	result = append(result, bytes.ReplaceAll(header.Bytes(), []byte("\n"), []byte(newline))...)
	result = append(result, "---"+newline...)
	result = append(result, d.Body...)
	if _, err := Parse(result); err != nil {
		return nil, fmt.Errorf("encoded frontmatter is invalid: %w", err)
	}
	return result, nil
}
