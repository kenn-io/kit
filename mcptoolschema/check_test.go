package mcptoolschema_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/mcptoolschema"
)

func newServer(options *mcp.ServerOptions) *mcp.Server {
	return mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, options)
}

func noopHandler[In, Out any](_ context.Context, _ *mcp.CallToolRequest, _ In) (*mcp.CallToolResult, Out, error) {
	var zero Out
	return nil, zero, nil
}

func TestCheckValid(t *testing.T) {
	t.Run("typed structs with additionalProperties false and omitted outputSchema", func(t *testing.T) {
		type input struct {
			Query string `json:"query" jsonschema:"search query"`
			Limit int    `json:"limit,omitempty"`
		}
		type output struct {
			Count int      `json:"count"`
			Items []string `json:"items"`
		}

		server := newServer(nil)
		mcp.AddTool(server, &mcp.Tool{Name: "search"}, noopHandler[input, output])
		mcp.AddTool(server, &mcp.Tool{Name: "no_output"}, noopHandler[input, any])
		server.AddTool(&mcp.Tool{
			Name:        "empty_input",
			InputSchema: map[string]any{"type": "object"},
		}, nil)

		require.NoError(t, mcptoolschema.Check(t.Context(), server))
	})

	t.Run("empty object property schema and described any field", func(t *testing.T) {
		type input struct {
			Payload any `json:"payload" jsonschema:"arbitrary JSON payload"`
		}
		server := newServer(nil)
		mcp.AddTool(server, &mcp.Tool{Name: "described_any"}, noopHandler[input, any])
		server.AddTool(&mcp.Tool{
			Name: "empty_prop_object",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"payload": map[string]any{},
				},
			},
			OutputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"result": map[string]any{},
				},
			},
		}, nil)

		require.NoError(t, mcptoolschema.Check(t.Context(), server))
	})

	t.Run("boolean schema deeper than top-level properties is accepted", func(t *testing.T) {
		type event struct {
			Payload any `json:"payload"`
		}
		type output struct {
			Events []event `json:"events"`
		}
		type input struct{}

		server := newServer(nil)
		mcp.AddTool(server, &mcp.Tool{Name: "nested_any"}, noopHandler[input, output])
		server.AddTool(&mcp.Tool{
			Name: "nested_bool",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"events": map[string]any{
						"type": "array",
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"payload": true,
							},
						},
					},
				},
			},
		}, nil)

		require.NoError(t, mcptoolschema.Check(t.Context(), server))
	})
}

func TestCheckInferredBooleanProperty(t *testing.T) {
	t.Run("any field in input struct", func(t *testing.T) {
		type input struct {
			Payload any `json:"payload"`
		}
		server := newServer(nil)
		mcp.AddTool(server, &mcp.Tool{Name: "bad_input"}, noopHandler[input, any])

		err := mcptoolschema.Check(t.Context(), server)
		require.Error(t, err)
		assert.Contains(t, err.Error(), `MCP tool "bad_input": inputSchema.properties.payload must be a JSON object, got boolean true`)
	})

	t.Run("any field in output struct", func(t *testing.T) {
		type input struct{}
		type output struct {
			Definition any `json:"definition"`
		}
		server := newServer(nil)
		mcp.AddTool(server, &mcp.Tool{Name: "validate_job"}, noopHandler[input, output])

		err := mcptoolschema.Check(t.Context(), server)
		require.Error(t, err)
		assert.Contains(t, err.Error(), `MCP tool "validate_job": outputSchema.properties.definition must be a JSON object, got boolean true`)
	})

	t.Run("unrestricted jsonschema.Schema property marshals to true", func(t *testing.T) {
		server := newServer(nil)
		server.AddTool(&mcp.Tool{
			Name:        "saved_view",
			InputSchema: map[string]any{"type": "object"},
			OutputSchema: &jsonschema.Schema{
				Type: "object",
				Properties: map[string]*jsonschema.Schema{
					"canonical_state": {},
				},
			},
		}, nil)

		err := mcptoolschema.Check(t.Context(), server)
		require.Error(t, err)
		assert.Contains(t, err.Error(), `MCP tool "saved_view": outputSchema.properties.canonical_state must be a JSON object, got boolean true`)
	})
}

func TestCheckInvalidProperties(t *testing.T) {
	tests := []struct {
		name         string
		inputSchema  any
		outputSchema any
		wantContains string
	}{
		{
			name: "inputSchema property is true",
			inputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"payload": true},
			},
			wantContains: `MCP tool "t": inputSchema.properties.payload must be a JSON object, got boolean true`,
		},
		{
			name: "inputSchema property is false",
			inputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"payload": false},
			},
			wantContains: `MCP tool "t": inputSchema.properties.payload must be a JSON object, got boolean false`,
		},
		{
			name: "inputSchema property is null",
			inputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"payload": nil},
			},
			wantContains: `MCP tool "t": inputSchema.properties.payload must be a JSON object, got null`,
		},
		{
			name: "inputSchema property is array",
			inputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"payload": []any{"string"}},
			},
			wantContains: `MCP tool "t": inputSchema.properties.payload must be a JSON object, got array`,
		},
		{
			name: "inputSchema property is string",
			inputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"payload": "string"},
			},
			wantContains: `MCP tool "t": inputSchema.properties.payload must be a JSON object, got string "string"`,
		},
		{
			name: "inputSchema property is number",
			inputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"payload": 42},
			},
			wantContains: `MCP tool "t": inputSchema.properties.payload must be a JSON object, got number 42`,
		},
		{
			name:        "outputSchema property is true",
			inputSchema: map[string]any{"type": "object"},
			outputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"definition": true},
			},
			wantContains: `MCP tool "t": outputSchema.properties.definition must be a JSON object, got boolean true`,
		},
		{
			name: "inputSchema properties is null",
			inputSchema: map[string]any{
				"type":       "object",
				"properties": nil,
			},
			wantContains: `MCP tool "t": inputSchema.properties must be a JSON object, got null`,
		},
		{
			name:        "outputSchema properties is array",
			inputSchema: map[string]any{"type": "object"},
			outputSchema: map[string]any{
				"type":       "object",
				"properties": []any{},
			},
			wantContains: `MCP tool "t": outputSchema.properties must be a JSON object, got array`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server := newServer(nil)
			server.AddTool(&mcp.Tool{
				Name:         "t",
				InputSchema:  tc.inputSchema,
				OutputSchema: tc.outputSchema,
			}, nil)

			err := mcptoolschema.Check(t.Context(), server)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantContains)
		})
	}
}

func TestCheckInvalidRootSchemas(t *testing.T) {
	t.Run("outputSchema inferred from non-object Go types", func(t *testing.T) {
		type input struct{}
		server := newServer(nil)
		mcp.AddTool(server, &mcp.Tool{Name: "get_string"}, noopHandler[input, string])
		mcp.AddTool(server, &mcp.Tool{Name: "list_strings"}, noopHandler[input, []string])

		err := mcptoolschema.Check(t.Context(), server)
		require.Error(t, err)
		assert.Contains(t, err.Error(), `MCP tool "get_string": outputSchema must have "type": "object", got string "string"`)
		assert.Contains(t, err.Error(), `MCP tool "list_strings": outputSchema must have "type": "object", got array`)
	})

	t.Run("outputSchema is boolean or missing type or non-object", func(t *testing.T) {
		tests := []struct {
			name         string
			outputSchema any
			wantContains string
		}{
			{
				name:         "empty jsonschema marshals to true",
				outputSchema: &jsonschema.Schema{},
				wantContains: `MCP tool "t": outputSchema must be a JSON object, got boolean true`,
			},
			{
				name:         "boolean false",
				outputSchema: json.RawMessage(`false`),
				wantContains: `MCP tool "t": outputSchema must be a JSON object, got boolean false`,
			},
			{
				name:         "explicit JSON null",
				outputSchema: json.RawMessage(`null`),
				wantContains: `MCP tool "t": outputSchema must be a JSON object, got null`,
			},
			{
				name:         "missing type",
				outputSchema: map[string]any{"properties": map[string]any{"a": map[string]any{"type": "string"}}},
				wantContains: `MCP tool "t": outputSchema must have "type": "object"`,
			},
			{
				name:         "array type list",
				outputSchema: map[string]any{"type": []string{"object", "null"}},
				wantContains: `MCP tool "t": outputSchema must have "type": "object", got array`,
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				server := newServer(nil)
				server.AddTool(&mcp.Tool{
					Name:         "t",
					InputSchema:  map[string]any{"type": "object"},
					OutputSchema: tc.outputSchema,
				}, nil)

				err := mcptoolschema.Check(t.Context(), server)
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantContains)
			})
		}
	})

	t.Run("inputSchema non-object or wrong type on wire", func(t *testing.T) {
		tests := []struct {
			name         string
			inputSchema  any
			wantContains string
		}{
			{
				name:         "missing inputSchema",
				inputSchema:  nil,
				wantContains: `MCP tool "t": inputSchema must be a JSON object, got null`,
			},
			{
				name:         "boolean inputSchema",
				inputSchema:  true,
				wantContains: `MCP tool "t": inputSchema must be a JSON object, got boolean true`,
			},
			{
				name:         "missing type",
				inputSchema:  map[string]any{},
				wantContains: `MCP tool "t": inputSchema must have "type": "object"`,
			},
			{
				name:         "wrong type",
				inputSchema:  map[string]any{"type": "array"},
				wantContains: `MCP tool "t": inputSchema must have "type": "object", got string "array"`,
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				server := newServer(nil)
				server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
					return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
						if method == "tools/list" {
							return &mcp.ListToolsResult{
								Tools: []*mcp.Tool{{
									Name:        "t",
									InputSchema: tc.inputSchema,
								}},
							}, nil
						}
						return next(ctx, method, req)
					}
				})

				err := mcptoolschema.Check(t.Context(), server)
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantContains)
			})
		}
	})
}

func TestCheckReportsAllErrorsAndPages(t *testing.T) {
	t.Run("reports every invalid tool and property", func(t *testing.T) {
		server := newServer(nil)
		server.AddTool(&mcp.Tool{
			Name: "tool_a",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"ok":    map[string]any{"type": "string"},
					"alpha": true,
					"beta":  false,
				},
			},
			OutputSchema: map[string]any{
				"type": "array",
				"properties": map[string]any{
					"gamma": true,
				},
			},
		}, nil)
		server.AddTool(&mcp.Tool{
			Name:        "tool_b",
			InputSchema: map[string]any{"type": "object"},
			OutputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"delta": true},
			},
		}, nil)

		err := mcptoolschema.Check(t.Context(), server)
		require.Error(t, err)
		assert.Contains(t, err.Error(), `MCP tool "tool_a": inputSchema.properties.alpha must be a JSON object, got boolean true`)
		assert.Contains(t, err.Error(), `MCP tool "tool_a": inputSchema.properties.beta must be a JSON object, got boolean false`)
		assert.Contains(t, err.Error(), `MCP tool "tool_a": outputSchema must have "type": "object", got string "array"`)
		assert.Contains(t, err.Error(), `MCP tool "tool_a": outputSchema.properties.gamma must be a JSON object, got boolean true`)
		assert.Contains(t, err.Error(), `MCP tool "tool_b": outputSchema.properties.delta must be a JSON object, got boolean true`)
	})

	t.Run("lists every page", func(t *testing.T) {
		server := newServer(&mcp.ServerOptions{PageSize: 1})
		server.AddTool(&mcp.Tool{
			Name:        "a_valid",
			InputSchema: map[string]any{"type": "object"},
		}, nil)
		server.AddTool(&mcp.Tool{
			Name:        "z_invalid",
			InputSchema: map[string]any{"type": "object"},
			OutputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"payload": true},
			},
		}, nil)

		err := mcptoolschema.Check(t.Context(), server)
		require.Error(t, err)
		assert.Contains(t, err.Error(), `MCP tool "z_invalid": outputSchema.properties.payload`)
	})

	t.Run("nil server", func(t *testing.T) {
		err := mcptoolschema.Check(t.Context(), nil)
		require.ErrorContains(t, err, "nil")
	})
}
