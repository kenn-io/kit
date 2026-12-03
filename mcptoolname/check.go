// Package mcptoolname checks the tool names of a built MCP server.
package mcptoolname

import (
	"context"
	"errors"
	"fmt"
	"regexp"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var validName = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

// Check lists server's tools through an in-memory client and returns an error
// naming each one Antigravity rejects. Only registered tools are listed, so
// load lazy sections and enable optional tools first.
func Check(ctx context.Context, server *mcp.Server) error {
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		return fmt.Errorf("connect MCP server: %w", err)
	}
	defer func() { _ = serverSession.Close() }()
	client := mcp.NewClient(&mcp.Implementation{Name: "mcptoolname", Version: "1"}, nil)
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
		if !validName.MatchString(tool.Name) {
			invalid = append(invalid, fmt.Errorf("MCP tool name %q must match %s", tool.Name, validName))
		}
	}
	return errors.Join(invalid...)
}
