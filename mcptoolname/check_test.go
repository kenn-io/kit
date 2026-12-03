package mcptoolname_test

import (
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/mcptoolname"
)

func register(server *mcp.Server, name string) {
	server.AddTool(&mcp.Tool{Name: name, InputSchema: map[string]any{"type": "object"}}, nil)
}

func newServer(options *mcp.ServerOptions) *mcp.Server {
	return mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, options)
}

func TestCheck(t *testing.T) {
	t.Run("valid names", func(t *testing.T) {
		server := newServer(nil)
		for _, name := range []string{"a", "ABC_123-xyz", strings.Repeat("x", 64)} {
			register(server, name)
		}
		require.NoError(t, mcptoolname.Check(t.Context(), server))
	})

	t.Run("reports every invalid name", func(t *testing.T) {
		server := newServer(nil)
		invalid := []string{"kata.search", strings.Repeat("x", 65), "has space"}
		for _, name := range invalid {
			register(server, name)
		}
		err := mcptoolname.Check(t.Context(), server)
		require.Error(t, err)
		for _, name := range invalid {
			assert.Contains(t, err.Error(), "MCP tool name \""+name+"\" must match ^[a-zA-Z0-9_-]{1,64}$")
		}
	})

	t.Run("lists every page", func(t *testing.T) {
		server := newServer(&mcp.ServerOptions{PageSize: 1})
		register(server, "a_valid")
		register(server, "z.invalid")
		err := mcptoolname.Check(t.Context(), server)
		require.ErrorContains(t, err, "z.invalid")
	})
}
