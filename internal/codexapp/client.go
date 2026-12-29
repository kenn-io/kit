// Package codexapp implements sequential calls to the local Codex app-server.
package codexapp

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"go.kenn.io/kit/consolewindow"
)

// DefaultLimit bounds a standard Codex client session.
const DefaultLimit = 10 * time.Second

// ColdStartLimit bounds a session that may include Codex's first start.
const ColdStartLimit = 22 * time.Second

// Client owns one app-server child. Calls must be serialized.
// https://developers.openai.com/codex/app-server
type Client struct {
	ctx    context.Context
	close  func()
	input  io.Writer
	output *jsontext.Decoder
	id     int
}

// Start launches Codex and completes its initialization handshake.
// The caller context and limit bound the whole client lifetime.
func Start(ctx context.Context, executable, cwd string, limit time.Duration) (*Client, error) {
	if !filepath.IsAbs(executable) && strings.ContainsAny(executable, string(filepath.Separator)+"/") {
		path, err := filepath.Abs(executable)
		if err != nil {
			return nil, fmt.Errorf("resolve Codex executable: %w", err)
		}
		executable = path
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	cmd := consolewindow.CommandContext(ctx, executable, "app-server", "--stdio")
	cmd.Dir = cwd
	input, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		_ = input.Close()
		cancel()
		return nil, err
	}
	// The npm launcher has a child process that inherits these pipes. Close
	// them on cancellation so a blocked RPC read does not outlive the launcher.
	kill := cmd.Cancel
	cmd.Cancel = func() error {
		_ = input.Close()
		_ = output.Close()
		return kill()
	}
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, err
	}
	closeClient := func() {
		// EOF lets the npm launcher reap its child before cancellation.
		_ = input.Close()
		_ = cmd.Wait()
		cancel()
	}
	c := &Client{ctx: ctx, input: input, output: jsontext.NewDecoder(output)}
	if err := c.initialize(); err != nil {
		closeClient()
		return nil, err
	}
	c.close = closeClient
	return c, nil
}

// StartStream initializes a client over an existing request/response stream.
// The caller context and limit bound the whole client lifetime; cancellation
// closes both sides before Close waits for wait to return.
func StartStream(ctx context.Context, limit time.Duration, input io.WriteCloser, output io.ReadCloser, wait func()) (*Client, error) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	afterDone := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(afterDone)
		_ = input.Close()
		_ = output.Close()
	})
	closeClient := func() {
		_ = input.Close()
		_ = output.Close()
		if wait != nil {
			wait()
		}
		if !stop() {
			<-afterDone
		}
		cancel()
	}
	c := &Client{ctx: ctx, input: input, output: jsontext.NewDecoder(output)}
	if err := c.initialize(); err != nil {
		closeClient()
		return nil, err
	}
	c.close = closeClient
	return c, nil
}

func (c *Client) initialize() error {
	if err := c.Call("initialize", map[string]any{
		"clientInfo":   map[string]string{"name": "kit-agent-check", "version": "1"},
		"capabilities": map[string]bool{"experimentalApi": true},
	}, nil); err != nil {
		return err
	}
	if _, err := io.WriteString(c.input, "{\"method\":\"initialized\",\"params\":{}}\n"); err != nil {
		return fmt.Errorf("codex initialized: %w", cmp.Or(c.ctx.Err(), err))
	}
	return nil
}

// Call sends one request and skips notifications until its response arrives.
func (c *Client) Call(method string, params, result any) error {
	c.id++
	request, err := json.Marshal(map[string]any{"id": c.id, "method": method, "params": params})
	if err != nil {
		return err
	}
	if _, err := c.input.Write(append(request, '\n')); err != nil {
		return fmt.Errorf("codex %s: %w", method, cmp.Or(c.ctx.Err(), err))
	}
	for {
		var response struct {
			ID     int            `json:"id"`
			Result jsontext.Value `json:"result"`
			Error  *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.UnmarshalDecode(c.output, &response); err != nil {
			return fmt.Errorf("codex %s: %w", method, cmp.Or(c.ctx.Err(), err))
		}
		if response.ID != c.id {
			continue
		}
		if response.Error != nil {
			return fmt.Errorf("codex %s: %s", method, response.Error.Message)
		}
		if result == nil {
			return nil
		}
		if len(response.Result) == 0 {
			return fmt.Errorf("codex %s: missing result", method)
		}
		return json.Unmarshal(response.Result, result)
	}
}

// Close sends EOF and waits for the child, bounded by the client context.
func (c *Client) Close() { c.close() }
