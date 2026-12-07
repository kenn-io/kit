// Package mcptoolschema checks the tool schemas of a built MCP server.
package mcptoolschema

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Check lists server's tools through an in-memory client and returns an error
// for each tool schema that strict MCP clients reject.
//
// Specifically, it checks that:
//   - inputSchema is a JSON object with "type": "object",
//   - outputSchema, when present (including an explicit JSON null), is a JSON
//     object with "type": "object",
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
	recorder := &toolsListRecorder{base: clientTransport}
	client := mcp.NewClient(&mcp.Implementation{Name: "mcptoolschema", Version: "1"}, nil)
	session, err := client.Connect(ctx, recorder, nil)
	if err != nil {
		return fmt.Errorf("connect MCP client: %w", err)
	}
	defer func() { _ = session.Close() }()
	for _, err := range session.Tools(ctx, nil) {
		if err != nil {
			return fmt.Errorf("list MCP tools: %w", err)
		}
	}

	var invalid []error
	for _, page := range recorder.rawPages() {
		var result rawListToolsResult
		if err := json.Unmarshal(page, &result); err != nil {
			return fmt.Errorf("decode MCP tools/list result: %w", err)
		}
		for _, tool := range result.Tools {
			if tool == nil {
				continue
			}
			errs, err := checkRawSchema(tool.Name, "inputSchema", tool.InputSchema, true)
			if err != nil {
				return err
			}
			invalid = append(invalid, errs...)
			errs, err = checkRawSchema(tool.Name, "outputSchema", tool.OutputSchema, false)
			if err != nil {
				return err
			}
			invalid = append(invalid, errs...)
		}
	}
	return errors.Join(invalid...)
}

type rawListToolsResult struct {
	Tools []*rawTool `json:"tools"`
}

type rawTool struct {
	Name         string      `json:"name"`
	InputSchema  optionalRaw `json:"inputSchema"`
	OutputSchema optionalRaw `json:"outputSchema"`
}

type optionalRaw struct {
	present bool
	raw     json.RawMessage
}

func (o *optionalRaw) UnmarshalJSON(data []byte) error {
	o.present = true
	o.raw = bytes.Clone(data)
	return nil
}

// toolsListRecorder wraps an MCP client transport to capture the raw JSON
// result of every tools/list response, preserving explicit JSON null fields
// that decoding into Go any values would conflate with omission.
type toolsListRecorder struct {
	base       mcp.Transport
	mu         sync.Mutex
	listReqIDs map[jsonrpc.ID]struct{}
	pages      []json.RawMessage
}

func (r *toolsListRecorder) Connect(ctx context.Context) (mcp.Connection, error) {
	conn, err := r.base.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &recordingConn{Connection: conn, recorder: r}, nil
}

func (r *toolsListRecorder) rawPages() []json.RawMessage {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.pages)
}

type recordingConn struct {
	mcp.Connection
	recorder *toolsListRecorder
}

func (c *recordingConn) Write(ctx context.Context, msg jsonrpc.Message) error {
	req, track := msg.(*jsonrpc.Request)
	track = track && req != nil && req.Method == "tools/list" && req.ID.IsValid()
	if track {
		c.recorder.mu.Lock()
		if c.recorder.listReqIDs == nil {
			c.recorder.listReqIDs = make(map[jsonrpc.ID]struct{})
		}
		c.recorder.listReqIDs[req.ID] = struct{}{}
		c.recorder.mu.Unlock()
	}
	if err := c.Connection.Write(ctx, msg); err != nil {
		if track {
			c.recorder.mu.Lock()
			delete(c.recorder.listReqIDs, req.ID)
			c.recorder.mu.Unlock()
		}
		return err
	}
	return nil
}

func (c *recordingConn) Read(ctx context.Context) (jsonrpc.Message, error) {
	msg, err := c.Connection.Read(ctx)
	if err != nil {
		return nil, err
	}
	if resp, ok := msg.(*jsonrpc.Response); ok && resp != nil && resp.Error == nil && resp.ID.IsValid() {
		c.recorder.mu.Lock()
		if _, listed := c.recorder.listReqIDs[resp.ID]; listed {
			delete(c.recorder.listReqIDs, resp.ID)
			c.recorder.pages = append(c.recorder.pages, bytes.Clone(resp.Result))
		}
		c.recorder.mu.Unlock()
	}
	return msg, nil
}

func checkRawSchema(toolName, field string, raw optionalRaw, required bool) ([]error, error) {
	if !raw.present {
		if required {
			return []error{fmt.Errorf("MCP tool %q: %s is missing", toolName, field)}, nil
		}
		return nil, nil
	}
	var val any
	if err := json.Unmarshal(raw.raw, &val); err != nil {
		return nil, fmt.Errorf("decode MCP tool %q %s: %w", toolName, field, err)
	}
	return checkSchema(toolName, field, val), nil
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
