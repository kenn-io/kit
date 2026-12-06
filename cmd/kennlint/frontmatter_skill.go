package main

import (
	"slices"
	"strings"
	"time"

	"go.kenn.io/kit/atomicfile"
	"go.kenn.io/kit/okf"
	"gopkg.in/yaml.v3"
)

var frontmatterNow = time.Now

// skillStatuses are OKF's lifecycle values. OKF reads an absent status as
// stable, but a managed skill must state it so its standing is visible.
var skillStatuses = map[string]bool{"draft": true, "stable": true, "deprecated": true}

func skillProblems(b *okf.Document) []string {
	m := b.Field("metadata")
	if m == nil || m.Kind != yaml.MappingNode {
		return []string{"metadata must be a mapping"}
	}
	var p []string
	if n := b.Field("metadata", "type"); n == nil || !nonEmptyString(n) || n.Value != "Skill" {
		p = append(p, "metadata.type must be the string Skill")
	}
	if n := b.Field("metadata", "status"); n == nil || n.Kind != yaml.ScalarNode || n.Tag != "!!str" || !skillStatuses[n.Value] {
		p = append(p, "metadata.status must be draft, stable, or deprecated; -fix fills a missing status with stable")
	}
	p = append(p, generatedProblems(b, "", "metadata")...)
	return p
}

// fixSkill fills missing values in memory and reports a change only when the
// result is complete; otherwise nothing is written, so a present invalid
// value is never rewritten.
func fixSkill(b *okf.Document, by string) (bool, map[string]string) {
	if len(skillProblems(b)) == 0 {
		return false, nil
	}

	m := ownMapping(&b.Metadata, &b.Metadata, "metadata")
	if m.Kind != yaml.MappingNode {
		return false, nil
	}
	if b.Field("metadata", "type") == nil {
		appendField(m, "type", stringNode("Skill"))
	}
	if b.Field("metadata", "status") == nil {
		insertFieldAfter(m, "type", "status", stringNode("stable"))
	}
	notes := fillGenerated(b, m, by, "metadata")
	return len(skillProblems(b)) == 0, notes
}

func generatedProblems(d *okf.Document, byHint string, prefix ...string) []string {
	genKeys := append(slices.Clone(prefix), "generated")
	name := strings.Join(genKeys, ".")
	g := d.Field(genKeys...)
	if g != nil && g.Kind != yaml.MappingNode {
		return []string{name + " must be a mapping"}
	}
	var p []string
	if !nonEmptyString(d.Field(append(slices.Clone(genKeys), "by")...)) {
		msg := name + ".by must be a non-empty string"
		if byHint != "" {
			msg += "; " + byHint
		}
		p = append(p, msg)
	}
	if _, validAt := okf.Timestamp(d.Field(append(slices.Clone(genKeys), "at")...)); !validAt {
		p = append(p, name+".at must be an RFC 3339 timestamp with an offset or a YYYY-MM-DD date")
	}
	return p
}

func fillGenerated(d *okf.Document, parent *yaml.Node, by string, prefix ...string) map[string]string {
	genKeys := append(slices.Clone(prefix), "generated")
	name := strings.Join(genKeys, ".")
	g := d.Field(genKeys...)
	if g != nil && g.Kind != yaml.MappingNode {
		return nil
	}
	oldBy := d.Field(append(slices.Clone(genKeys), "by")...)
	oldAt := d.Field(append(slices.Clone(genKeys), "at")...)
	if (oldBy == nil) != (oldAt == nil) {
		missing := "at"
		if oldBy == nil {
			missing = "by"
		}
		return map[string]string{name + "." + missing: name + "." + missing + " is missing; supply both " + name + ".by and " + name + ".at by hand"}
	}
	if oldBy != nil {
		return nil
	}
	if by == "" {
		return map[string]string{name + ".by": name + ".by: supply -by ACTOR"}
	}
	g = ownMapping(&d.Metadata, parent, "generated")
	g.Style |= yaml.FlowStyle
	appendField(g, "by", stringNode(by))
	appendField(g, "at", stringNode(frontmatterNow().UTC().Format(time.RFC3339)))
	return nil
}

func appendField(n *yaml.Node, key string, value *yaml.Node) {
	n.Content = append(n.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, value)
}

// insertFieldAfter places key right after the mapping's own after key, or at
// the end when after is absent or comes from a merge key.
func insertFieldAfter(n *yaml.Node, after, key string, value *yaml.Node) {
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].ShortTag() != "!!merge" && n.Content[i].Value == after {
			field := []*yaml.Node{{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, value}
			n.Content = append(n.Content[:i+2], append(field, n.Content[i+2:]...)...)
			return
		}
	}
	appendField(n, key, value)
}

// ownMapping returns a directly owned mutable mapping for key on parent.
// Aliased or merged targets are copied onto parent, and aliases to an anchored
// mapping are detached, leaving unrelated anchors and aliases untouched.
func ownMapping(docRoot, parent *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(parent.Content); i += 2 {
		if parent.Content[i].ShortTag() == "!!merge" || parent.Content[i].Value != key {
			continue
		}
		v := parent.Content[i+1]
		if v.Kind == yaml.AliasNode {
			resolved := v
			for resolved.Kind == yaml.AliasNode && resolved.Alias != nil {
				resolved = resolved.Alias
			}
			if resolved.Kind != yaml.MappingNode {
				return resolved
			}
			cloned := cloneYAMLValue(resolved)
			parent.Content[i+1] = cloned
			return cloned
		}
		if v.Kind == yaml.MappingNode && v.Anchor != "" {
			detachAliasesTo(docRoot, v)
		}
		return v
	}
	if inherited := (&okf.Document{Metadata: *parent}).Field(key); inherited != nil {
		if inherited.Kind != yaml.MappingNode {
			return inherited
		}
		cloned := cloneYAMLValue(inherited)
		appendField(parent, key, cloned)
		return cloned
	}
	m := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	appendField(parent, key, m)
	return m
}

func detachAliasesTo(n, target *yaml.Node) {
	for i, child := range n.Content {
		if child.Kind == yaml.AliasNode {
			resolved := child
			for resolved.Kind == yaml.AliasNode && resolved.Alias != nil {
				resolved = resolved.Alias
			}
			if resolved == target {
				n.Content[i] = cloneYAMLValue(resolved)
			}
			continue
		}
		detachAliasesTo(child, target)
	}
}

func cloneYAMLValue(n *yaml.Node) *yaml.Node {
	// This tree has already been decoded, so aliases have valid targets.
	for n.Kind == yaml.AliasNode && n.Alias != nil {
		n = n.Alias
	}
	copyNode := *n
	copyNode.Anchor = ""
	copyNode.Content = make([]*yaml.Node, len(n.Content))
	for i, child := range n.Content {
		copyNode.Content[i] = cloneYAMLValue(child)
	}
	return &copyNode
}

func checkManagedSkill(full string, src []byte, fix bool, by string) ([]string, bool, error) {
	d, err := okf.Parse(src)
	if err != nil {
		return []string{err.Error()}, false, nil //nolint:nilerr // Invalid skill metadata is a finding.
	}
	problems := skillProblems(d)
	if !fix {
		return problems, false, nil
	}
	changed, notes := fixSkill(d, by)
	if !changed {
		used := make(map[string]bool, len(notes))
		for i, p := range problems {
			key := strings.Fields(p)[0]
			if msg, ok := notes[key]; ok {
				problems[i] = msg
				used[key] = true
			}
		}
		var extraKeys []string
		for k := range notes {
			if !used[k] {
				extraKeys = append(extraKeys, k)
			}
		}
		slices.Sort(extraKeys)
		for _, k := range extraKeys {
			problems = append(problems, notes[k])
		}
		return problems, false, nil
	}
	data, err := d.Marshal()
	if err != nil {
		return nil, false, err
	}
	if err := atomicfile.WriteFile(full, data, atomicfile.WithPreserveMode(), atomicfile.WithFollowLink()); err != nil {
		return nil, false, err
	}
	return nil, true, nil
}
