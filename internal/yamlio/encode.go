// Package yamlio encodes YAML node trees without silently changing unrelated
// user values.
package yamlio

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// Encode marshals node to YAML while keeping supplementary Unicode characters
// (such as emoji) unescaped and preserving flow-style empty nulls and plain
// colon scalars (such as timestamps and YAML 1.1 sexagesimal numbers). When
// indent is greater than zero, it sets the encoder indentation to indent.
//
// Encode verifies that decoding the resulting YAML produces a tree semantically
// equivalent to node.
func Encode(node *yaml.Node, indent int) ([]byte, error) {
	if node == nil {
		return nil, errors.New("cannot encode nil YAML node")
	}
	prefix := choosePrefix(node)
	replacements := newPlaceholderTable(prefix)
	cloned := cloneNode(node, map[*yaml.Node]*yaml.Node{})
	prepareForEncode(cloned, false, replacements)

	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	if indent > 0 {
		enc.SetIndent(indent)
	}
	if err := enc.Encode(cloned); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}

	out := replacements.restore(buf.Bytes())
	if err := verifySemanticRoundTrip(node, out); err != nil {
		return nil, err
	}
	return out, nil
}

type placeholderTable struct {
	prefix string
	byText map[string]string
	pairs  []placeholderPair
}

type placeholderPair struct {
	token string
	orig  string
}

func newPlaceholderTable(prefix string) *placeholderTable {
	return &placeholderTable{
		prefix: prefix,
		byText: map[string]string{},
	}
}

func (p *placeholderTable) tokenFor(orig string) string {
	if tok, ok := p.byText[orig]; ok {
		return tok
	}
	tok := p.prefix + strconv.Itoa(len(p.pairs)) + "z"
	p.byText[orig] = tok
	p.pairs = append(p.pairs, placeholderPair{token: tok, orig: orig})
	return tok
}

func (p *placeholderTable) restore(data []byte) []byte {
	if len(p.pairs) == 0 {
		return data
	}
	for _, pair := range p.pairs {
		data = bytes.ReplaceAll(data, []byte(pair.token), []byte(pair.orig))
	}
	return data
}

func choosePrefix(root *yaml.Node) string {
	const base = "kym"
	prefix := base
	for i := 0; nodeContainsText(root, prefix, map[*yaml.Node]bool{}); i++ {
		prefix = base + strconv.Itoa(i) + "x"
	}
	return prefix
}

func nodeContainsText(n *yaml.Node, needle string, seen map[*yaml.Node]bool) bool {
	if n == nil || seen[n] {
		return false
	}
	seen[n] = true
	for _, s := range []string{
		n.Value, n.Tag, n.Anchor,
		n.HeadComment, n.LineComment, n.FootComment,
	} {
		if strings.Contains(s, needle) {
			return true
		}
	}
	for _, child := range n.Content {
		if nodeContainsText(child, needle, seen) {
			return true
		}
	}
	return false
}

func cloneNode(n *yaml.Node, memo map[*yaml.Node]*yaml.Node) *yaml.Node {
	if n == nil {
		return &yaml.Node{}
	}
	if existing, ok := memo[n]; ok {
		return existing
	}
	cp := *n
	memo[n] = &cp
	if n.Alias != nil {
		cp.Alias = cloneNode(n.Alias, memo)
	}
	if len(n.Content) > 0 {
		cp.Content = make([]*yaml.Node, len(n.Content))
		for i, child := range n.Content {
			cp.Content[i] = cloneNode(child, memo)
		}
	}
	return &cp
}

func prepareForEncode(n *yaml.Node, inFlow bool, placeholders *placeholderTable) {
	if n == nil {
		return
	}
	switch n.Kind {
	case yaml.DocumentNode:
		for _, child := range n.Content {
			prepareForEncode(child, inFlow, placeholders)
		}
	case yaml.MappingNode, yaml.SequenceNode:
		childInFlow := inFlow || (n.Style&yaml.FlowStyle != 0)
		for _, child := range n.Content {
			prepareForEncode(child, childInFlow, placeholders)
		}
	case yaml.ScalarNode:
		if inFlow && n.ShortTag() == "!!null" && n.Value == "" && n.Style&yaml.TaggedStyle == 0 {
			// yaml.v3 emits an empty !!null scalar inside a flow collection as ''
			// (an empty string) instead of null. Use an explicit null token so the
			// decoded type stays !!null.
			n.Value = "null"
			return
		}
		if !utf8.ValidString(n.Value) {
			return
		}
		isFlowTime := n.ShortTag() == "!!timestamp" ||
			((n.ShortTag() == "!!str" || n.Tag == "") && yaml11SexagesimalRE.MatchString(n.Value))
		protectColon := inFlow && n.Style == 0 && isFlowTime &&
			strings.ContainsRune(n.Value, ':') && canKeepFlowPlainColon(n.Value) &&
			(n.Tag == "" || plainScalarTag(n.Value) == n.ShortTag())
		if protectColon && n.ShortTag() == "!!timestamp" {
			// Clear the implicit tag so yaml.v3 does not emit an explicit !!timestamp
			// tag when the placeholder hides the colons from its tag resolver.
			n.Tag = ""
		}
		if protectColon || hasSupplementaryRune(n.Value) {
			n.Value = replaceProtectedRunes(n.Value, protectColon, placeholders)
		}
	case yaml.AliasNode:
		// Aliases carry only the target anchor name.
	}
}

func plainScalarTag(value string) string {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(value), &doc); err != nil {
		return ""
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.ScalarNode {
		return ""
	}
	return doc.Content[0].ShortTag()
}

func hasSupplementaryRune(s string) bool {
	for _, r := range s {
		if r > 0xFFFF {
			return true
		}
	}
	return false
}

// canKeepFlowPlainColon reports whether every ':' in s can appear unquoted in a
// YAML flow plain scalar without starting a mapping entry or breaking parsing.
func canKeepFlowPlainColon(s string) bool {
	if strings.ContainsAny(s, "\r\n") {
		return false
	}
	for i := range len(s) {
		if s[i] != ':' {
			continue
		}
		if i == 0 || i+1 >= len(s) {
			return false
		}
		switch s[i+1] {
		case ' ', '\t', '\r', '\n', ',', '[', ']', '{', '}', '?':
			return false
		}
	}
	return true
}

func replaceProtectedRunes(s string, protectColon bool, placeholders *placeholderTable) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r > 0xFFFF:
			b.WriteString(placeholders.tokenFor(string(r)))
		case protectColon && r == ':':
			b.WriteString(placeholders.tokenFor(":"))
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func verifySemanticRoundTrip(orig *yaml.Node, encoded []byte) error {
	dec := yaml.NewDecoder(bytes.NewReader(encoded))
	var got yaml.Node
	if err := dec.Decode(&got); err != nil {
		return fmt.Errorf("re-parse encoded YAML: %w", err)
	}
	var trailing yaml.Node
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return errors.New("encoded YAML produced multiple documents")
	}
	return compareSemanticNodes(unwrapDocument(orig), unwrapDocument(&got), "$")
}

func unwrapDocument(n *yaml.Node) *yaml.Node {
	if n != nil && n.Kind == yaml.DocumentNode && len(n.Content) == 1 {
		return n.Content[0]
	}
	return n
}

func compareSemanticNodes(orig, got *yaml.Node, path string) error {
	if orig == nil && got == nil {
		return nil
	}
	if orig == nil || got == nil {
		return fmt.Errorf("encoded YAML changed presence at %s", path)
	}
	if orig.Kind == 0 && orig.IsZero() {
		if got.Kind != yaml.ScalarNode || got.ShortTag() != "!!null" {
			return fmt.Errorf("encoded YAML changed empty value at %s to %s", path, got.ShortTag())
		}
		return nil
	}
	if orig.Kind != got.Kind {
		return fmt.Errorf("encoded YAML changed node kind at %s", path)
	}
	if orig.Anchor != got.Anchor {
		return fmt.Errorf("encoded YAML changed anchor at %s from %q to %q", path, orig.Anchor, got.Anchor)
	}
	switch orig.Kind {
	case yaml.AliasNode:
		if orig.Value != got.Value {
			return fmt.Errorf("encoded YAML changed alias at %s from %q to %q", path, orig.Value, got.Value)
		}
		return nil
	case yaml.SequenceNode:
		if len(orig.Content) != len(got.Content) {
			return fmt.Errorf("encoded YAML changed sequence length at %s from %d to %d", path, len(orig.Content), len(got.Content))
		}
		for i := range orig.Content {
			if err := compareSemanticNodes(orig.Content[i], got.Content[i], fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
		return nil
	case yaml.MappingNode:
		if len(orig.Content) != len(got.Content) {
			return fmt.Errorf("encoded YAML changed mapping size at %s from %d to %d", path, len(orig.Content)/2, len(got.Content)/2)
		}
		for i := 0; i+1 < len(orig.Content); i += 2 {
			keyPath := fmt.Sprintf("%s.%s", path, orig.Content[i].Value)
			if err := compareSemanticNodes(orig.Content[i], got.Content[i], keyPath+"(key)"); err != nil {
				return err
			}
			if err := compareSemanticNodes(orig.Content[i+1], got.Content[i+1], keyPath); err != nil {
				return err
			}
		}
		return nil
	case yaml.ScalarNode:
		return compareScalarNodes(orig, got, path)
	case yaml.DocumentNode:
		if len(orig.Content) != len(got.Content) {
			return fmt.Errorf("encoded YAML changed document content count at %s", path)
		}
		for i := range orig.Content {
			if err := compareSemanticNodes(orig.Content[i], got.Content[i], path); err != nil {
				return err
			}
		}
		return nil
	default:
		return nil
	}
}

func compareScalarNodes(orig, got *yaml.Node, path string) error {
	if !utf8.ValidString(orig.Value) {
		if got.ShortTag() != "!!binary" {
			return fmt.Errorf("encoded YAML changed binary scalar at %s to %s", path, got.ShortTag())
		}
		decoded, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(got.Value, "\n", ""))
		if err != nil || string(decoded) != orig.Value {
			return fmt.Errorf("encoded YAML changed binary value at %s", path)
		}
		return nil
	}
	origTag := orig.ShortTag()
	gotTag := got.ShortTag()
	if origTag == "!!null" {
		if gotTag != "!!null" {
			return fmt.Errorf("encoded YAML changed null at %s to %s (%q)", path, gotTag, got.Value)
		}
		return nil
	}
	if origTag != "" && origTag != gotTag {
		return fmt.Errorf("encoded YAML changed tag at %s from %s to %s", path, origTag, gotTag)
	}
	if orig.Value != got.Value {
		return fmt.Errorf("encoded YAML changed value at %s from %q to %q", path, orig.Value, got.Value)
	}
	if orig.Style == 0 && (origTag == "!!str" || origTag == "") && isYAML11PlainAmbiguous(orig.Value) && got.Style != 0 {
		return fmt.Errorf("encoded YAML quoted YAML 1.1 plain scalar %q at %s", orig.Value, path)
	}
	return nil
}

var yaml11SexagesimalRE = regexp.MustCompile(`^[-+]?[0-9][0-9_]*(:[0-5]?[0-9])+(\.[0-9_]*)?$`)

func isYAML11PlainAmbiguous(s string) bool {
	if yaml11SexagesimalRE.MatchString(s) {
		return true
	}
	switch s {
	case "y", "Y", "yes", "Yes", "YES",
		"n", "N", "no", "No", "NO",
		"on", "On", "ON",
		"off", "Off", "OFF":
		return true
	default:
		return false
	}
}
