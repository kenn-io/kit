// Package humaschema walks Huma schema graphs without rewriting them.
package humaschema

import "github.com/danielgtaylor/huma/v2"

// Walk calls visit once per concrete schema pointer reachable from roots.
// A $ref stands for its target in reg; reference wrappers, unresolved references
// and nil schemas are skipped. Visit order is unspecified. The caller must not
// change the graph's edges during the walk.
func Walk(reg huma.Registry, roots []*huma.Schema, visit func(*huma.Schema)) {
	seen := make(map[*huma.Schema]struct{})
	var walk func(*huma.Schema)
	walk = func(s *huma.Schema) {
		if s == nil {
			return
		}
		if _, ok := seen[s]; ok {
			return
		}
		// Mark reference wrappers too: components can refer back to each other.
		seen[s] = struct{}{}
		if s.Ref != "" {
			walk(reg.SchemaFromRef(s.Ref))
			return
		}

		visit(s)
		for _, prop := range s.Properties {
			walk(prop)
		}
		walk(s.Items)
		walk(s.Not)
		if child, ok := s.AdditionalProperties.(*huma.Schema); ok {
			walk(child)
		}
		for _, alternatives := range [][]*huma.Schema{s.OneOf, s.AnyOf, s.AllOf} {
			for _, child := range alternatives {
				walk(child)
			}
		}
	}
	for _, root := range roots {
		walk(root)
	}
}
