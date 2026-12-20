// Package baseline records one occurrence per accepted lint finding.
// Rule IDs are linter names, linter/analyzer pairs, or external/name.
package baseline

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// File maps rule IDs to their remaining findings. An empty list records a
// fully adopted rule, so generation cannot silently start it over.
type File map[string][]Entry

// Entry matches an exact repository-relative path and optional literal
// diagnostic and source line. Repeated entries represent distinct findings.
type Entry struct {
	Path   string `yaml:"path"`
	Text   string `yaml:"text,omitempty"`
	Source string `yaml:"source,omitempty"`
}

func validRule(rule string) bool {
	linter, name, grouped := strings.Cut(rule, "/")
	return linter != "" && (!grouped || name != "") && !strings.ContainsAny(rule, " \t\r\n") && !strings.Contains(name, "/")
}

func (e Entry) validate() error {
	if !fs.ValidPath(e.Path) || e.Path == "." || strings.ContainsAny(e.Path, "\\:") {
		return fmt.Errorf("expected a repository-relative slash path, got %q", e.Path)
	}
	return nil
}

// Parse reads the checked-in YAML and rejects misspelled selectors.
func Parse(data []byte) (File, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	if err := dec.Decode(&doc); err != nil {
		return nil, err
	}
	if err := dec.Decode(new(yaml.Node)); !errors.Is(err, io.EOF) {
		return nil, errors.New("expected one baseline document")
	}
	if len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, errors.New("expected a mapping of rules to entries")
	}
	if err := validateBaselineYAMLNode(doc.Content[0]); err != nil {
		return nil, err
	}
	var f File
	strict := yaml.NewDecoder(bytes.NewReader(data))
	strict.KnownFields(true)
	if err := strict.Decode(&f); err != nil {
		return nil, err
	}
	if f == nil {
		return nil, errors.New("expected a mapping of rules to entries")
	}
	return f, f.validate()
}

func validateBaselineYAMLNode(root *yaml.Node) error {
	var walk func(n *yaml.Node) error
	walk = func(n *yaml.Node) error {
		if n == nil {
			return nil
		}
		switch n.Kind {
		case yaml.AliasNode:
			return errors.New("YAML aliases are not supported in baseline files")
		case yaml.MappingNode:
			if len(n.Content)%2 != 0 {
				return errors.New("malformed YAML mapping")
			}
			seen := make(map[string]struct{}, len(n.Content)/2)
			for i := 0; i < len(n.Content); i += 2 {
				k, v := n.Content[i], n.Content[i+1]
				if k.Kind != yaml.ScalarNode {
					return errors.New("YAML mapping keys must be scalar")
				}
				if k.Tag == "!!merge" {
					return errors.New("YAML merge keys are not supported in baseline files")
				}
				if _, dup := seen[k.Value]; dup {
					return fmt.Errorf("mapping key %q already defined", k.Value)
				}
				seen[k.Value] = struct{}{}
				if err := walk(v); err != nil {
					return err
				}
			}
		case yaml.SequenceNode, yaml.DocumentNode:
			for _, child := range n.Content {
				if err := walk(child); err != nil {
					return err
				}
			}
		case yaml.ScalarNode:
		}
		return nil
	}
	return walk(root)
}

func (f File) validate() error {
	for rule, entries := range f {
		if !validRule(rule) {
			return fmt.Errorf("invalid rule ID %q", rule)
		}
		if linter, _, grouped := strings.Cut(rule, "/"); grouped {
			if _, exists := f[linter]; exists {
				return fmt.Errorf("overlapping baseline rules %q and %q", linter, rule)
			}
		}
		// A finding must have an unambiguous key. For example, a path-only
		// exemption cannot coexist with a text exemption for that same file.
		shapes := map[string]Entry{}
		for _, e := range entries {
			if err := e.validate(); err != nil {
				return fmt.Errorf("%s: %w", rule, err)
			}
			if first, ok := shapes[e.Path]; ok && ((first.Text == "") != (e.Text == "") || (first.Source == "") != (e.Source == "")) {
				return fmt.Errorf("%s in %s: use the same selectors for each occurrence", rule, e.Path)
			}
			shapes[e.Path] = e
		}
	}
	return nil
}

// Exclusions returns golangci-lint rules in reproducible order. The checker
// enforces occurrence counts, which golangci's regexes cannot express.
func (f File) Exclusions() []map[string]any {
	var rules []map[string]any
	for _, id := range slices.Sorted(maps.Keys(f)) {
		linter, name, grouped := strings.Cut(id, "/")
		if linter == "external" {
			continue
		}
		seen := map[Entry]bool{}
		for _, e := range f[id] {
			if seen[e] {
				continue
			}
			seen[e] = true
			r := map[string]any{"linters": []string{linter}, "path": "^" + regexp.QuoteMeta(e.Path) + "$"}
			prefix := ""
			if grouped {
				prefix = regexp.QuoteMeta(name + ": ")
				r["text"] = "^" + prefix
			}
			if e.Text != "" {
				r["text"] = "^" + prefix + regexp.QuoteMeta(e.Text) + "$"
			}
			if e.Source != "" {
				r["source"] = "^" + regexp.QuoteMeta(e.Source) + "$"
			}
			rules = append(rules, r)
		}
	}
	return rules
}

func compare(a, b Entry) int {
	return cmp.Or(strings.Compare(a.Path, b.Path), strings.Compare(a.Text, b.Text), strings.Compare(a.Source, b.Source))
}

// Add records findings for a newly adopted rule, once.
func (f File) Add(rule string, findings []Entry) error {
	if !validRule(rule) {
		return fmt.Errorf("invalid rule ID %q", rule)
	}
	if _, ok := f[rule]; ok {
		return fmt.Errorf("%s already has a baseline; remove cleaned entries by hand or use -refresh", rule)
	}
	slices.SortFunc(findings, compare)
	f[rule] = findings
	if err := f.validate(); err != nil {
		delete(f, rule)
		return err
	}
	return nil
}

// Refresh rewrites selectors for an already-adopted rule (for example after
// re-indentation, file renames, or reworded diagnostics) without allowing the
// entry count to grow.
func (f File) Refresh(rule string, findings []Entry) error {
	if !validRule(rule) {
		return fmt.Errorf("invalid rule ID %q", rule)
	}
	old, ok := f[rule]
	if !ok {
		return fmt.Errorf("%s has no baseline to refresh; omit -refresh to adopt it", rule)
	}
	if len(findings) > len(old) {
		return fmt.Errorf("baseline grew for %s (%d -> %d)", rule, len(old), len(findings))
	}
	slices.SortFunc(findings, compare)
	f[rule] = findings
	if err := f.validate(); err != nil {
		f[rule] = old
		return err
	}
	return nil
}

// Check compares unsuppressed findings with the baseline. Each entry excuses one occurrence.
func (f File) Check(current File) error {
	var problems []error
	for _, rule := range slices.Sorted(maps.Keys(f)) {
		counts := make(map[Entry]int)
		for _, e := range f[rule] {
			counts[e]++
		}
		for _, e := range current[rule] {
			matched := false
			for _, key := range []Entry{e, {Path: e.Path, Text: e.Text}, {Path: e.Path, Source: e.Source}, {Path: e.Path}} {
				if counts[key] > 0 {
					counts[key]--
					matched = true
					break
				}
			}
			if !matched {
				problems = append(problems, fmt.Errorf("new %s in %s: %s %s", rule, e.Path, e.Text, e.Source))
			}
		}
		for _, e := range f[rule] {
			if counts[e] > 0 {
				problems = append(problems, fmt.Errorf("stale %s in %s: %s %s", rule, e.Path, e.Text, e.Source))
				counts[e]--
			}
		}
	}
	return errors.Join(problems...)
}

// CheckPrevious permits new rules and selector refreshes (such as re-indented
// source lines, file renames, or reworded diagnostics) while rejecting any
// increase in an existing rule's entry count or deletion of an adopted rule.
func (f File) CheckPrevious(previous File) error {
	for _, rule := range slices.Sorted(maps.Keys(previous)) {
		entries, ok := f[rule]
		if !ok {
			return fmt.Errorf("keep the empty baseline list for %s", rule)
		}
		if len(entries) > len(previous[rule]) {
			return fmt.Errorf("baseline grew for %s (%d -> %d)", rule, len(previous[rule]), len(entries))
		}
	}
	return nil
}
