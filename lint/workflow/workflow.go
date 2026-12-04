// Package workflow checks GitHub Actions workflow YAML files.
package workflow

import (
	"bytes"
	"errors"
	"io"
	"maps"
	"strings"

	"gopkg.in/yaml.v3"

	"go.kenn.io/kit/lint/internal/yamlnode"
)

const (
	forbiddenTrigger        = "pull_request_target"
	forbiddenTriggerMessage = "pull_request_target: forbidden workflow trigger; use pull_request"
)

// Finding identifies a disallowed GitHub Actions workflow construct.
// Line and Column are 1-based positions pointing at the offending YAML node.
type Finding struct {
	Line, Column int
	Message      string
}

// Scan checks every YAML document in src for disallowed GitHub Actions workflow
// triggers. Non-workflow YAML documents (including action metadata files and
// any document without a top-level jobs mapping) return no findings.
func Scan(src []byte) ([]Finding, error) {
	dec := yaml.NewDecoder(bytes.NewReader(src))
	var findings []Finding
	reported := map[*yaml.Node]bool{}
	report := func(node *yaml.Node) {
		if reported[node] {
			return
		}
		reported[node] = true
		findings = append(findings, Finding{
			Line:    node.Line,
			Column:  node.Column,
			Message: forbiddenTriggerMessage,
		})
	}

	for {
		var doc yaml.Node
		err := dec.Decode(&doc)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if len(doc.Content) != 1 {
			continue
		}
		root := yamlnode.ResolveAlias(doc.Content[0])
		if root == nil || root.Kind != yaml.MappingNode || !hasJobs(root) {
			continue
		}
		walkMapping(root, func(key, val *yaml.Node) {
			rk := yamlnode.ResolveAlias(key)
			if rk == nil || rk.Kind != yaml.ScalarNode || !matchWord(rk.Value, "on") {
				return
			}
			scanTriggerNode(val, report)
		})
	}
	return findings, nil
}

func scanTriggerNode(node *yaml.Node, report func(*yaml.Node)) {
	target := yamlnode.ResolveAlias(node)
	if target == nil {
		return
	}
	switch target.Kind {
	case yaml.ScalarNode:
		if matchWord(target.Value, forbiddenTrigger) {
			report(target)
		}
	case yaml.SequenceNode:
		for _, item := range target.Content {
			resolved := yamlnode.ResolveAlias(item)
			if resolved != nil && resolved.Kind == yaml.ScalarNode && matchWord(resolved.Value, forbiddenTrigger) {
				report(resolved)
			}
		}
	case yaml.MappingNode:
		walkMapping(target, func(key, _ *yaml.Node) {
			rk := yamlnode.ResolveAlias(key)
			if rk != nil && rk.Kind == yaml.ScalarNode && matchWord(rk.Value, forbiddenTrigger) {
				report(rk)
			}
		})
	default:
	}
}

func matchWord(value, want string) bool {
	return strings.EqualFold(strings.TrimSpace(value), want)
}

func hasJobs(root *yaml.Node) bool {
	var found bool
	walkMapping(root, func(k, v *yaml.Node) {
		if found {
			return
		}
		rk := yamlnode.ResolveAlias(k)
		if rk == nil || rk.Kind != yaml.ScalarNode || !matchWord(rk.Value, "jobs") {
			return
		}
		rv := yamlnode.ResolveAlias(v)
		found = rv != nil && rv.Kind == yaml.MappingNode
	})
	return found
}

// walkMapping visits effective key/value pairs in node, following YAML aliases
// and merge keys (<<) while guarding against cycles. Explicit keys take
// precedence over merged keys, and earlier merge sources take precedence over
// later ones.
func walkMapping(node *yaml.Node, visit func(key, val *yaml.Node)) {
	var walk func(n *yaml.Node, active map[*yaml.Node]bool, overridden map[string]bool) map[string]bool
	walk = func(n *yaml.Node, active map[*yaml.Node]bool, overridden map[string]bool) map[string]bool {
		n = yamlnode.ResolveAlias(n)
		if n == nil || n.Kind != yaml.MappingNode || active[n] {
			return nil
		}
		active[n] = true
		defer delete(active, n)

		emitted := make(map[string]bool)
		var merges []*yaml.Node
		for i := 0; i+1 < len(n.Content); i += 2 {
			key, val := n.Content[i], n.Content[i+1]
			if key.Kind == yaml.ScalarNode && key.Tag == "!!merge" {
				merges = append(merges, val)
				continue
			}
			rk := yamlnode.ResolveAlias(key)
			if rk != nil && rk.Kind == yaml.ScalarNode {
				if overridden[rk.Value] {
					continue
				}
				emitted[rk.Value] = true
			}
			visit(key, val)
		}

		if len(merges) == 0 {
			return emitted
		}

		merged := make(map[string]bool, len(overridden)+len(emitted))
		maps.Copy(merged, overridden)
		maps.Copy(merged, emitted)

		mergeMapping := func(target *yaml.Node) {
			added := walk(target, active, merged)
			maps.Copy(merged, added)
			maps.Copy(emitted, added)
		}
		for _, val := range merges {
			target := yamlnode.ResolveAlias(val)
			if target == nil {
				continue
			}
			switch target.Kind {
			case yaml.MappingNode:
				mergeMapping(target)
			case yaml.SequenceNode:
				for _, elem := range target.Content {
					mergeMapping(elem)
				}
			default:
			}
		}
		return emitted
	}
	walk(node, map[*yaml.Node]bool{}, nil)
}
