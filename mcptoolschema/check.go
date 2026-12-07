// Package mcptoolschema checks the tool schemas of a built MCP server.
package mcptoolschema

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Check lists server's tools through an in-memory client and returns an error
// for each tool schema that strict MCP clients reject.
//
// Specifically, it checks that:
//   - inputSchema is a JSON object with "type": "object",
//   - outputSchema, when present, is a JSON object with "type": "object",
//   - properties, when present directly under inputSchema or outputSchema, is a
//     JSON object, and
//   - every direct property schema (inputSchema.properties.<name> and
//     outputSchema.properties.<name>) is a JSON object rather than a boolean
//     schema (such as true inferred from an unrestricted struct field like any)
//     or another non-object value.
//
// Only registered tools are listed, so load lazy sections and enable optional
// tools first.
func Check(ctx context.Context, server *mcp.Server) error {
	if server == nil {
		return errors.New("MCP server is nil")
	}
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		return fmt.Errorf("connect MCP server: %w", err)
	}
	defer func() { _ = serverSession.Close() }()
	client := mcp.NewClient(&mcp.Implementation{Name: "mcptoolschema", Version: "1"}, nil)
	session, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		return fmt.Errorf("connect MCP client: %w", err)
	}
	defer func() { _ = session.Close() }()
	var invalid []error
	for tool, err := range session.Tools(ctx, nil) {
		if err != nil {
			return fmt.Errorf("list MCP tools: %w", err)
		}
		if tool == nil {
			continue
		}
		invalid = append(invalid, checkSchema(tool.Name, "inputSchema", tool.InputSchema)...)
		if tool.OutputSchema != nil {
			invalid = append(invalid, checkSchema(tool.Name, "outputSchema", tool.OutputSchema)...)
		}
	}
	return errors.Join(invalid...)
}

func checkSchema(toolName, field string, raw any) []error {
	schema, ok := raw.(map[string]any)
	if !ok || schema == nil {
		return []error{fmt.Errorf("MCP tool %q: %s must be a JSON object, got %s", toolName, field, describeJSONValue(raw))}
	}
	var errs []error
	typ, hasType := schema["type"]
	if !hasType {
		errs = append(errs, fmt.Errorf(`MCP tool %q: %s must have "type": "object"`, toolName, field))
	} else if s, ok := typ.(string); !ok || s != "object" {
		errs = append(errs, fmt.Errorf(`MCP tool %q: %s must have "type": "object", got %s`, toolName, field, describeJSONValue(typ)))
	}
	rawProps, hasProps := schema["properties"]
	if !hasProps {
		return errs
	}
	props, ok := rawProps.(map[string]any)
	if !ok || props == nil {
		errs = append(errs, fmt.Errorf("MCP tool %q: %s.properties must be a JSON object, got %s", toolName, field, describeJSONValue(rawProps)))
		return errs
	}
	for _, propName := range slices.Sorted(maps.Keys(props)) {
		propSchema := props[propName]
		propObj, ok := propSchema.(map[string]any)
		if !ok || propObj == nil {
			errs = append(errs, fmt.Errorf("MCP tool %q: %s.properties.%s must be a JSON object, got %s", toolName, field, propName, describeJSONValue(propSchema)))
		}
	}
	return errs
}

func describeJSONValue(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case bool:
		return fmt.Sprintf("boolean %t", x)
	case string:
		return fmt.Sprintf("string %q", x)
	case float64:
		return fmt.Sprintf("number %g", x)
	case []any:
		return "array"
	case map[string]any:
		if x == nil {
			return "null"
		}
		return "object"
	default:
		return fmt.Sprintf("%T", v)
	}
}
