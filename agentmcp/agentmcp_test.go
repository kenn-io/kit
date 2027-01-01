package agentmcp_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tailscale/hujson"
	"gopkg.in/yaml.v3"

	"go.kenn.io/kit/agentmcp"
	"go.kenn.io/kit/internal/systempath"
	"go.kenn.io/kit/safefileio"
)

func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == "kit-mcp-stdio" {
		server := mcp.NewServer(&mcp.Implementation{Name: "kit-test", Version: "1"}, nil)
		mcp.AddTool(server, &mcp.Tool{Name: "ping", Description: "Test tool"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, struct{}, error) {
			return &mcp.CallToolResult{}, struct{}{}, nil
		})
		// This standalone fixture runs until the agent closes its input.
		if err := server.Run(context.Background(), &mcp.StdioTransport{}); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	if mode := os.Getenv("KIT_MCP_CHECK_HELPER"); mode != "" {
		os.Exit(runCheckHelper(mode))
	}
	if response := os.Getenv("KIT_MCP_TEST_RESPONSE"); response != "" {
		if len(os.Args) != 4 || os.Args[1] != "mcp" || os.Args[2] != "status" || os.Args[3] != "--json" {
			os.Exit(2)
		}
		fmt.Print(response)
		os.Exit(0)
	}
	systempath.ReadOverride = func() (string, error) { return "", nil }
	os.Exit(m.Run())
}

func TestMarshalConfig(t *testing.T) {
	forward := agentmcp.Server{Command: "app", EnvVars: []string{"EXAMPLE_TOKEN", "EXAMPLE_HOME"}}
	stdio := agentmcp.Server{Command: `C:\Program Files\example.exe`, Args: []string{"mcp", "--vault", `C:\Data Files\vault`}, Env: map[string]string{"EXAMPLE_HOME": `C:\Data Files\vault`}}
	headers := map[string]string{"X-Client": "example"}
	http := agentmcp.Server{URL: "https://example.com/mcp", Headers: headers, BearerTokenEnvVar: "EXAMPLE_TOKEN"}
	for _, tt := range []struct {
		name, key, expected string
		agent               agentmcp.Agent
		server              agentmcp.Server
	}{
		{"codex stdio", "mcp_servers", `{"command":"C:\\Program Files\\example.exe","args":["mcp","--vault","C:\\Data Files\\vault"],"env":{"EXAMPLE_HOME":"C:\\Data Files\\vault"}}`, agentmcp.AgentCodex, stdio},
		{"codex env vars", "mcp_servers", `{"command":"app","env_vars":["EXAMPLE_TOKEN","EXAMPLE_HOME"]}`, agentmcp.AgentCodex, forward},
		{"claude ignores env vars", "mcpServers", `{"command":"app","type":"stdio"}`, agentmcp.AgentClaude, forward},
		{"claude http", "mcpServers", `{"type":"http","url":"https://example.com/mcp","headers":{"X-Client":"example","Authorization":"Bearer ${EXAMPLE_TOKEN}"}}`, agentmcp.AgentClaude, http},
		{"codex http", "mcp_servers", `{"url":"https://example.com/mcp","http_headers":{"X-Client":"example"},"bearer_token_env_var":"EXAMPLE_TOKEN"}`, agentmcp.AgentCodex, http},
		{"claude bearer only", "mcpServers", `{"type":"http","url":"https://example.com/mcp","headers":{"Authorization":"Bearer ${EXAMPLE_TOKEN}"}}`, agentmcp.AgentClaude, agentmcp.Server{URL: "https://example.com/mcp", BearerTokenEnvVar: "EXAMPLE_TOKEN"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("CLAUDE_CONFIG_DIR", dir)
			t.Setenv("CODEX_HOME", dir)
			t.Setenv("EXAMPLE_TOKEN", "test-token-value")
			path, err := agentmcp.ConfigPath(tt.agent)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(path, []byte("invalid client config"), 0o600))
			data, err := agentmcp.MarshalConfig(tt.agent, "example.with.dot", tt.server)
			require.NoError(t, err)
			doc := decodeConfig(t, tt.agent, data)
			servers, ok := doc[tt.key].(map[string]any)
			require.True(t, ok)
			entry, err := json.Marshal(servers["example.with.dot"])
			require.NoError(t, err)
			assert.JSONEq(t, tt.expected, string(entry))
			assert.Len(t, doc, 1)
			original, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, "invalid client config", string(original))
		})
	}
	assert.Equal(t, map[string]string{"X-Client": "example"}, headers)
}

func TestMarshalConfigDeterministicJSON(t *testing.T) {
	server := agentmcp.Server{URL: "https://example.com/mcp", Headers: map[string]string{"X-Client": "example", "Authorization": "Bearer example"}}
	expected, err := agentmcp.MarshalConfig(agentmcp.AgentClaude, "example", server)
	require.NoError(t, err)
	for range 20 {
		data, err := agentmcp.MarshalConfig(agentmcp.AgentClaude, "example", server)
		require.NoError(t, err)
		require.Equal(t, string(expected), string(data))
	}
}

func TestMarshalConfigInvalid(t *testing.T) {
	for _, tt := range []struct {
		label, name string
		agent       agentmcp.Agent
		server      agentmcp.Server
	}{
		{"unknown agent", "example", "unknown", agentmcp.Server{Command: "example"}},
		{"empty env name", "example", agentmcp.AgentCodex, agentmcp.Server{Command: "app", EnvVars: []string{""}}},
		{"invalid env name", "example", agentmcp.AgentCodex, agentmcp.Server{Command: "app", EnvVars: []string{"TOKEN=value"}}},
		{"remote env vars", "example", agentmcp.AgentCodex, agentmcp.Server{URL: "https://example.com", EnvVars: []string{"TOKEN"}}},
		{"empty name", " ", agentmcp.AgentClaude, agentmcp.Server{Command: "example"}},
		{"stdio bearer", "example", agentmcp.AgentClaude, agentmcp.Server{Command: "example", BearerTokenEnvVar: "TOKEN"}},
		{"invalid bearer name", "example", agentmcp.AgentClaude, agentmcp.Server{URL: "https://example.com/mcp", BearerTokenEnvVar: "TOKEN:-literal-secret"}},
		{"invalid previous bearer name", "example", agentmcp.AgentCodex, agentmcp.Server{URL: "https://example.com/mcp", PreviousBearerTokenEnvVar: "${APP_TOKEN}"}},
		{"unsupported bearer", "example", agentmcp.AgentCursor, agentmcp.Server{URL: "https://example.com/mcp", BearerTokenEnvVar: "TOKEN"}},
		{"conflicting bearer", "example", agentmcp.AgentClaude, agentmcp.Server{URL: "https://example.com/mcp", BearerTokenEnvVar: "TOKEN", Headers: map[string]string{"authorization": "Bearer literal"}}},
		{"gemini expands a password", "example", agentmcp.AgentGemini, agentmcp.Server{Command: "example", Env: map[string]string{"PASSWORD": "pa$word-123"}}},
		{"qwen expands an argument", "example", agentmcp.AgentQwen, agentmcp.Server{Command: "example", Args: []string{"cost-$HOME"}}},
		{"codex rejects space in server name", "Sample Server", agentmcp.AgentCodex, agentmcp.Server{Command: "example"}},
		{"codex rejects hash in server name", "a#b", agentmcp.AgentCodex, agentmcp.Server{Command: "example"}},
		{"codex rejects non-ASCII server name", "café", agentmcp.AgentCodex, agentmcp.Server{Command: "example"}},
		{"invalid transport", "example", agentmcp.AgentCodex, agentmcp.Server{Transport: "unknown", URL: "https://example.com/mcp"}},
	} {
		t.Run(tt.label, func(t *testing.T) {
			data, err := agentmcp.MarshalConfig(tt.agent, tt.name, tt.server)
			require.Error(t, err)
			assert.Empty(t, data)
		})
	}
}

func TestInstall(t *testing.T) {
	t.Run("claude empty fields", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config")
		original := []byte(`{"mcpServers":{"example":{"type":"stdio","command":"example","args":[],"env":{}}}}`)
		require.NoError(t, os.WriteFile(path, original, 0o600))
		opts := agentmcp.InstallOptions{ConfigPath: path, Name: "example", Server: agentmcp.Server{Command: "example"}}
		plan, err := agentmcp.PlanInstall(agentmcp.AgentClaude, opts)
		require.NoError(t, err)
		assert.False(t, plan.Changed)
	})
	for _, tt := range []struct {
		agent   agentmcp.Agent
		initial string
		key     string
		http    string
		stdio   string
	}{
		{agentmcp.AgentClaude, `{"keep":9007199254740993,"mcpServers":{"other":{"command":"other"}}}`, "mcpServers", `{"type":"http","url":"http://localhost:1234/mcp","headers":{"Authorization":"Bearer test"}}`, `{"type":"stdio","command":"example","args":["mcp","serve"],"env":{"EXAMPLE_MODE":"local"}}`},
		{agentmcp.AgentCodex, "keep = 9007199254740993\n[mcp_servers.other]\ncommand = 'other'\n", "mcp_servers", `{"url":"http://localhost:1234/mcp","http_headers":{"Authorization":"Bearer test"}}`, `{"command":"example","args":["mcp","serve"],"env":{"EXAMPLE_MODE":"local"}}`},
		{agentmcp.AgentCopilot, `{"keep":9007199254740993,"mcpServers":{"other":{"command":"other"}}}`, "mcpServers", `{"type":"http","url":"http://localhost:1234/mcp","headers":{"Authorization":"Bearer test"},"tools":["*"]}`, `{"type":"local","command":"example","args":["mcp","serve"],"env":{"EXAMPLE_MODE":"local"},"tools":["*"]}`},
		{agentmcp.AgentCursor, `{"keep":9007199254740993,"mcpServers":{"other":{"command":"other"}}}`, "mcpServers", `{"url":"http://localhost:1234/mcp","headers":{"Authorization":"Bearer test"}}`, `{"command":"example","args":["mcp","serve"],"env":{"EXAMPLE_MODE":"local"}}`},
		{agentmcp.AgentDroid, `{"keep":9007199254740993,"mcpServers":{"other":{"command":"other"}}}`, "mcpServers", `{"type":"http","url":"http://localhost:1234/mcp","headers":{"Authorization":"Bearer test"}}`, `{"type":"stdio","command":"example","args":["mcp","serve"],"env":{"EXAMPLE_MODE":"local"}}`},
		{agentmcp.AgentGemini, `{"keep":9007199254740993,"mcpServers":{"other":{"command":"other"}}}`, "mcpServers", `{"httpUrl":"http://localhost:1234/mcp","headers":{"Authorization":"Bearer test"}}`, `{"command":"example","args":["mcp","serve"],"env":{"EXAMPLE_MODE":"local"}}`},
		{agentmcp.AgentHermes, "keep: 9007199254740993\nmcp_servers:\n  other:\n    command: other\n", "mcp_servers", `{"url":"http://localhost:1234/mcp","headers":{"Authorization":"Bearer test"}}`, `{"command":"example","args":["mcp","serve"],"env":{"EXAMPLE_MODE":"local"}}`},
		{agentmcp.AgentQwen, `{"keep":9007199254740993,"mcpServers":{"other":{"command":"other"}}}`, "mcpServers", `{"httpUrl":"http://localhost:1234/mcp","headers":{"Authorization":"Bearer test"}}`, `{"command":"example","args":["mcp","serve"],"env":{"EXAMPLE_MODE":"local"}}`},
	} {
		t.Run(string(tt.agent), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config")
			require.NoError(t, os.WriteFile(path, []byte(tt.initial), 0o640))
			opts := agentmcp.InstallOptions{ConfigPath: path, Name: "example.with.dot", Server: agentmcp.Server{URL: "http://localhost:1234/mcp", Headers: map[string]string{"Authorization": "Bearer test"}}}
			plan, err := agentmcp.PlanInstall(tt.agent, opts)
			require.NoError(t, err)
			assert.True(t, plan.Changed)
			original, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, tt.initial, string(original))
			for _, expected := range []string{tt.http, tt.stdio} {
				result, err := agentmcp.Install(tt.agent, opts)
				require.NoError(t, err)
				assert.True(t, result.Changed)
				data, err := os.ReadFile(path)
				require.NoError(t, err)
				assert.Equal(t, result.Data, data)
				doc := decodeConfig(t, tt.agent, data)
				servers, ok := doc[tt.key].(map[string]any)
				require.True(t, ok)
				entry, err := json.Marshal(servers[opts.Name])
				require.NoError(t, err)
				assert.JSONEq(t, expected, string(entry))
				assert.Equal(t, map[string]any{"command": "other"}, servers["other"])
				assert.Contains(t, string(data), "9007199254740993")
				second, err := agentmcp.Install(tt.agent, opts)
				require.NoError(t, err)
				assert.False(t, second.Changed)
				assert.Equal(t, data, second.Data)
				opts.Server = agentmcp.Server{Command: "example", Args: []string{"mcp", "serve"}, Env: map[string]string{"EXAMPLE_MODE": "local"}}
			}
			if runtime.GOOS != "windows" {
				info, err := os.Stat(path)
				require.NoError(t, err)
				// Writing a literal Authorization header tightened the config mode to 0600.
				assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
			}
		})
	}
	t.Run("non-credential install preserves existing mode", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX permission bits are not enforced on Windows")
		}
		path := filepath.Join(t.TempDir(), "config.json")
		require.NoError(t, os.WriteFile(path, []byte(`{"mcpServers":{}}`), 0o640))
		_, err := agentmcp.Install(agentmcp.AgentClaude, agentmcp.InstallOptions{
			ConfigPath: path,
			Name:       "example",
			Server: agentmcp.Server{Command: "example", Args: []string{"mcp"}, Env: map[string]string{
				"GIT_AUTHOR_NAME": "Ada", "MAX_TOKENS": "4096", "SSH_AUTH_SOCK": "/run/agent.sock", "API_TOKEN": "${API_TOKEN}",
			}},
		})
		require.NoError(t, err)
		info, err := os.Stat(path)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o640), info.Mode().Perm())
	})
	t.Run("pure env reference preserves mode while fallback literal tightens", func(t *testing.T) {
		purePath := filepath.Join(t.TempDir(), "pure.json")
		require.NoError(t, os.WriteFile(purePath, []byte(`{"mcpServers":{}}`), 0o640))
		_, err := agentmcp.Install(agentmcp.AgentClaude, agentmcp.InstallOptions{
			ConfigPath: purePath,
			Name:       "example",
			Server: agentmcp.Server{
				URL:     "https://example.com/mcp?mode=fast&token=${API_TOKEN}",
				Headers: map[string]string{"Authorization": "Bearer ${API_TOKEN}"},
			},
		})
		require.NoError(t, err)
		_, err = agentmcp.Install(agentmcp.AgentClaude, agentmcp.InstallOptions{
			ConfigPath: purePath,
			Name:       "arguments",
			Server:     agentmcp.Server{Command: "example", Args: []string{"--token=${API_TOKEN}", "--token", "${API_TOKEN}", "--token", "--verbose"}},
		})
		require.NoError(t, err)
		if runtime.GOOS != "windows" {
			info, err := os.Stat(purePath)
			require.NoError(t, err)
			assert.Equal(t, os.FileMode(0o640), info.Mode().Perm())
		}

		fallbackPath := filepath.Join(t.TempDir(), "fallback.json")
		require.NoError(t, os.WriteFile(fallbackPath, []byte(`{"mcpServers":{}}`), 0o640))
		_, err = agentmcp.Install(agentmcp.AgentClaude, agentmcp.InstallOptions{
			ConfigPath: fallbackPath,
			Name:       "example",
			Server: agentmcp.Server{
				URL:     "https://example.com/mcp",
				Headers: map[string]string{"Authorization": "Bearer ${API_TOKEN:-literal-secret}"},
			},
		})
		require.NoError(t, err)
		assertPrivateConfigFile(t, fallbackPath)
	})
	t.Run("literal secret outside Authorization tightens permissions", func(t *testing.T) {
		for name, server := range map[string]agentmcp.Server{
			"environment": {Command: "example", Env: map[string]string{"GITHUB_TOKEN": "literal-secret"}},
			"URL":         {Command: "example", Env: map[string]string{"DATABASE": "postgres://alice:literal-secret@localhost/db"}},
			"socket":      {Command: "example", Env: map[string]string{"DATABASE": "postgres:///db?host=/run/pg&password=literal-secret"}},
			"header":      {URL: "https://example.com/mcp", Headers: map[string]string{"X-API-Key": "literal-secret"}},
			"argument":    {Command: "example", Args: []string{"--mode=fast", "postgres://alice:literal-secret@localhost/db"}},
			"flag":        {Command: "example", Args: []string{"--api-key", "literal-secret"}},
			"query":       {URL: "https://example.com/mcp?mode=fast&api_key=literal-secret"},
		} {
			path := filepath.Join(t.TempDir(), "config.json")
			require.NoError(t, os.WriteFile(path, []byte(`{"mcpServers":{}}`), 0o640))
			opts := agentmcp.InstallOptions{ConfigPath: path, Name: "example", Server: server}
			_, err := agentmcp.Install(agentmcp.AgentClaude, opts)
			require.NoError(t, err, name)
			assertPrivateConfigFile(t, path)

			if runtime.GOOS != "windows" {
				require.NoError(t, os.Chmod(path, 0o640))
			}
			result, err := agentmcp.Install(agentmcp.AgentClaude, opts)
			require.NoError(t, err, name)
			assert.False(t, result.Changed)
			assertPrivateConfigFile(t, path)
		}
	})
	t.Run("merged update retaining literal authorization tightens permissions", func(t *testing.T) {
		for _, tc := range []struct {
			agent     agentmcp.Agent
			fileName  string
			serverKey string
			headerKey string
		}{
			{agentmcp.AgentClaude, "claude.json", "mcpServers", "headers"},
			{agentmcp.AgentCodex, "codex.toml", "mcp_servers", "http_headers"},
		} {
			t.Run(string(tc.agent), func(t *testing.T) {
				path := filepath.Join(t.TempDir(), tc.fileName)
				_, err := agentmcp.Install(tc.agent, agentmcp.InstallOptions{
					ConfigPath: path,
					Name:       "example",
					Server: agentmcp.Server{
						URL:     "https://example.com/mcp",
						Headers: map[string]string{"Authorization": "Bearer saved-secret"},
					},
				})
				require.NoError(t, err)
				if runtime.GOOS != "windows" {
					require.NoError(t, os.Chmod(path, 0o640))
				}

				res, err := agentmcp.Install(tc.agent, agentmcp.InstallOptions{
					ConfigPath: path,
					Name:       "example",
					Server: agentmcp.Server{
						URL:     "https://example.com/mcp",
						Headers: map[string]string{"X-Client": "example"},
					},
				})
				require.NoError(t, err)
				require.True(t, res.Changed)
				assertPrivateConfigFile(t, path)

				doc := decodeConfig(t, tc.agent, res.Data)
				servers, ok := doc[tc.serverKey].(map[string]any)
				require.True(t, ok)
				entry, ok := servers["example"].(map[string]any)
				require.True(t, ok)
				headers, ok := entry[tc.headerKey].(map[string]any)
				require.True(t, ok)
				assert.Equal(t, "Bearer saved-secret", headers["Authorization"])
				assert.Equal(t, "example", headers["X-Client"])
			})
		}
	})
	t.Run("adding credential-free server keeps config private when another server holds literal credentials", func(t *testing.T) {
		for _, tc := range []struct {
			agent     agentmcp.Agent
			fileName  string
			serverKey string
		}{
			{agentmcp.AgentClaude, "claude.json", "mcpServers"},
			{agentmcp.AgentCodex, "codex.toml", "mcp_servers"},
		} {
			t.Run(string(tc.agent), func(t *testing.T) {
				path := filepath.Join(t.TempDir(), tc.fileName)
				_, err := agentmcp.Install(tc.agent, agentmcp.InstallOptions{
					ConfigPath: path,
					Name:       "secret-server",
					Server: agentmcp.Server{
						URL:     "https://example.com/mcp",
						Headers: map[string]string{"Authorization": "Bearer saved-secret"},
					},
				})
				require.NoError(t, err)
				assertPrivateConfigFile(t, path)
				if runtime.GOOS != "windows" {
					require.NoError(t, os.Chmod(path, 0o640))
				}

				res, err := agentmcp.Install(tc.agent, agentmcp.InstallOptions{
					ConfigPath: path,
					Name:       "plain-server",
					Server:     agentmcp.Server{Command: "example"},
				})
				require.NoError(t, err)
				require.True(t, res.Changed)
				assertPrivateConfigFile(t, path)

				doc := decodeConfig(t, tc.agent, res.Data)
				servers, ok := doc[tc.serverKey].(map[string]any)
				require.True(t, ok)
				assert.Contains(t, servers, "secret-server")
				assert.Contains(t, servers, "plain-server")
			})
		}
	})
}

func assertPrivateConfigFile(t *testing.T, path string) {
	t.Helper()
	f, err := os.Open(path)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	require.NoError(t, safefileio.ValidatePrivateCurrentUserFile(f))
	if runtime.GOOS != "windows" {
		info, err := f.Stat()
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}
}

func decodeConfig(t *testing.T, agent agentmcp.Agent, data []byte) map[string]any {
	t.Helper()
	var doc map[string]any
	switch agent {
	case agentmcp.AgentCodex:
		_, err := toml.Decode(string(data), &doc)
		require.NoError(t, err)
	case agentmcp.AgentHermes:
		require.NoError(t, yaml.Unmarshal(data, &doc))
	default:
		require.NoError(t, json.Unmarshal(data, &doc))
	}
	return doc
}

func TestConfigPath(t *testing.T) {
	for _, tt := range []struct {
		agent              agentmcp.Agent
		variable, filename string
	}{
		{agentmcp.AgentClaude, "CLAUDE_CONFIG_DIR", ".claude.json"},
		{agentmcp.AgentCodex, "CODEX_HOME", "config.toml"},
		{agentmcp.AgentCopilot, "COPILOT_HOME", "mcp-config.json"},
		{agentmcp.AgentGemini, "GEMINI_CLI_HOME", filepath.Join(".gemini", "settings.json")},
		{agentmcp.AgentHermes, "HERMES_HOME", "config.yaml"},
		{agentmcp.AgentQwen, "QWEN_HOME", "settings.json"},
	} {
		t.Run(string(tt.agent), func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv(tt.variable, dir)
			path, err := agentmcp.ConfigPath(tt.agent)
			require.NoError(t, err)
			assert.Equal(t, filepath.Join(dir, tt.filename), path)
		})
	}
}

func TestDiscover(t *testing.T) {
	executable, err := os.Executable()
	require.NoError(t, err)
	tokenPath := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(tokenPath, []byte("test-token\n"), 0o600))
	want := []agentmcp.Listener{{PID: 123, PIDUnchecked: true, Transport: "http", URL: "http://127.0.0.1:1234/mcp", BackendURL: "unix:///example.sock", TokenPath: tokenPath}, {Transport: "http", URL: "http://127.0.0.1:5678/mcp"}}
	data, err := json.Marshal(want)
	require.NoError(t, err)
	assert.Equal(t, 1, bytes.Count(data, []byte(`"pid_unchecked"`)))
	t.Setenv("KIT_MCP_TEST_RESPONSE", string(data))
	listeners, err := agentmcp.Discover(t.Context(), executable)
	require.NoError(t, err)
	require.Equal(t, want, listeners)
	server, err := listeners[0].Server()
	require.NoError(t, err)
	assert.Equal(t, agentmcp.Server{URL: want[0].URL, Headers: map[string]string{"Authorization": "Bearer test-token"}}, server)
	for _, response := range []string{"null", "{}", "usage: mcp", `[{"transport":"stdio"}]`, `[{"transport":"http","url":"file:///tmp/a"}]`} {
		t.Setenv("KIT_MCP_TEST_RESPONSE", response)
		_, err := agentmcp.Discover(t.Context(), executable)
		require.Error(t, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = agentmcp.Discover(ctx, executable)
	assert.ErrorIs(t, err, context.Canceled)
}

func TestInvalidConfigUnchanged(t *testing.T) {
	for _, tt := range []struct {
		agent agentmcp.Agent
		data  string
	}{
		{agentmcp.AgentClaude, "null"},
		{agentmcp.AgentClaude, `{"mcpServers":[]}`},
		{agentmcp.AgentCodex, "mcp_servers = 12"},
		{agentmcp.AgentHermes, "mcp_servers: []"},
	} {
		t.Run(string(tt.agent)+tt.data, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config")
			require.NoError(t, os.WriteFile(path, []byte(tt.data), 0o600))
			_, err := agentmcp.Install(tt.agent, agentmcp.InstallOptions{ConfigPath: path, Name: "example", Server: agentmcp.Server{Command: "example"}})
			require.Error(t, err)
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, tt.data, string(data))
		})
	}
}

func TestInstallSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires privileges on Windows")
	}
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	link := filepath.Join(dir, "config")
	require.NoError(t, os.WriteFile(target, []byte("{}"), 0o600))
	require.NoError(t, os.Symlink(target, link))
	result, err := agentmcp.Install(agentmcp.AgentClaude, agentmcp.InstallOptions{ConfigPath: link, Name: "example", Server: agentmcp.Server{Command: "example"}})
	require.NoError(t, err)
	info, err := os.Lstat(link)
	require.NoError(t, err)
	assert.NotZero(t, info.Mode()&os.ModeSymlink)
	data, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, result.Data, data)
}

func TestInstallRefusesWorkspaceSymlinkEscape(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires privileges on Windows")
	}
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "outside.json")
	const original = `{"keep":"outside"}`
	require.NoError(t, os.WriteFile(outsideFile, []byte(original), 0o600))

	t.Run("direct workspace config symlink without WorkspaceDir", func(t *testing.T) {
		workspace := t.TempDir()
		link := filepath.Join(workspace, ".mcp.json")
		require.NoError(t, os.Symlink(outsideFile, link))

		opts := agentmcp.InstallOptions{ConfigPath: link, Name: "example", Server: agentmcp.Server{Command: "example"}}
		_, err := agentmcp.PlanInstall(agentmcp.AgentClaude, opts)
		require.ErrorContains(t, err, "outside")
		_, err = agentmcp.Install(agentmcp.AgentClaude, opts)
		require.ErrorContains(t, err, "outside")

		data, err := os.ReadFile(outsideFile)
		require.NoError(t, err)
		assert.Equal(t, original, string(data))
	})

	t.Run("parent directory symlink inside WorkspaceDir", func(t *testing.T) {
		workspace := t.TempDir()
		require.NoError(t, os.Symlink(outsideDir, filepath.Join(workspace, ".cursor")))
		opts := agentmcp.InstallOptions{
			WorkspaceDir: workspace,
			ConfigPath:   filepath.Join(workspace, ".cursor", "mcp.json"),
			Name:         "example",
			Server:       agentmcp.Server{Command: "example"},
		}
		_, err := agentmcp.Install(agentmcp.AgentCursor, opts)
		require.ErrorContains(t, err, "outside")
		assert.NoFileExists(t, filepath.Join(outsideDir, "mcp.json"))
	})

	t.Run("dangling workspace config symlink outside workspace", func(t *testing.T) {
		workspace := t.TempDir()
		missingOutside := filepath.Join(outsideDir, "new-outside.json")
		link := filepath.Join(workspace, ".mcp.json")
		require.NoError(t, os.Symlink(missingOutside, link))

		opts := agentmcp.InstallOptions{WorkspaceDir: workspace, ConfigPath: link, Name: "example", Server: agentmcp.Server{Command: "example"}}
		_, err := agentmcp.Install(agentmcp.AgentClaude, opts)
		require.ErrorContains(t, err, "outside")
		assert.NoFileExists(t, missingOutside)
	})

	t.Run("symlink staying inside WorkspaceDir is allowed", func(t *testing.T) {
		workspace := t.TempDir()
		shared := filepath.Join(workspace, "shared")
		require.NoError(t, os.MkdirAll(shared, 0o700))
		target := filepath.Join(shared, "mcp.json")
		require.NoError(t, os.WriteFile(target, []byte("{}"), 0o600))
		cursorDir := filepath.Join(workspace, ".cursor")
		require.NoError(t, os.MkdirAll(cursorDir, 0o700))
		link := filepath.Join(cursorDir, "mcp.json")
		require.NoError(t, os.Symlink(filepath.Join("..", "shared", "mcp.json"), link))

		opts := agentmcp.InstallOptions{WorkspaceDir: workspace, ConfigPath: link, Name: "example", Server: agentmcp.Server{Command: "example"}}
		res, err := agentmcp.Install(agentmcp.AgentCursor, opts)
		require.NoError(t, err)
		assert.True(t, res.Changed)
		data, err := os.ReadFile(target)
		require.NoError(t, err)
		assert.Equal(t, res.Data, data)
	})

	t.Run("relative path symlink staying inside WorkspaceDir is allowed", func(t *testing.T) {
		workspace := t.TempDir()
		shared := filepath.Join(workspace, "shared")
		require.NoError(t, os.MkdirAll(shared, 0o700))
		target := filepath.Join(shared, "mcp.json")
		require.NoError(t, os.WriteFile(target, []byte("{}"), 0o600))
		cursorDir := filepath.Join(workspace, ".cursor")
		require.NoError(t, os.MkdirAll(cursorDir, 0o700))
		link := filepath.Join(cursorDir, "mcp.json")
		require.NoError(t, os.Symlink(filepath.Join("..", "shared", "mcp.json"), link))

		t.Chdir(workspace)
		opts := agentmcp.InstallOptions{WorkspaceDir: ".", ConfigPath: filepath.Join(".cursor", "mcp.json"), Name: "example", Server: agentmcp.Server{Command: "example"}}
		res, err := agentmcp.Install(agentmcp.AgentCursor, opts)
		require.NoError(t, err)
		assert.True(t, res.Changed)
		data, err := os.ReadFile(target)
		require.NoError(t, err)
		assert.Equal(t, res.Data, data)
	})

	t.Run("relative path symlink inside symlinked cwd is allowed", func(t *testing.T) {
		// Reproduces macOS (/var -> /private/var) where os.Getwd() returns a
		// symlinked path while allowedRoot is canonicalized.
		realWorkspace := filepath.Join(t.TempDir(), "real")
		shared := filepath.Join(realWorkspace, "shared")
		require.NoError(t, os.MkdirAll(shared, 0o700))
		target := filepath.Join(shared, "mcp.json")
		require.NoError(t, os.WriteFile(target, []byte("{}"), 0o600))
		cursorDir := filepath.Join(realWorkspace, ".cursor")
		require.NoError(t, os.MkdirAll(cursorDir, 0o700))
		require.NoError(t, os.Symlink(filepath.Join("..", "shared", "mcp.json"), filepath.Join(cursorDir, "mcp.json")))

		symlinkedWorkspace := filepath.Join(t.TempDir(), "cwd-link")
		require.NoError(t, os.Symlink(realWorkspace, symlinkedWorkspace))

		t.Chdir(symlinkedWorkspace)
		t.Setenv("PWD", symlinkedWorkspace)
		opts := agentmcp.InstallOptions{WorkspaceDir: ".", ConfigPath: filepath.Join(".cursor", "mcp.json"), Name: "example", Server: agentmcp.Server{Command: "example"}}
		res, err := agentmcp.Install(agentmcp.AgentCursor, opts)
		require.NoError(t, err)
		assert.True(t, res.Changed)
		data, err := os.ReadFile(target)
		require.NoError(t, err)
		assert.Equal(t, res.Data, data)
	})

	t.Run("relative path traversing symlinked parent inside WorkspaceDir is allowed", func(t *testing.T) {
		workspace := t.TempDir()
		nested := filepath.Join(workspace, "nested")
		require.NoError(t, os.MkdirAll(filepath.Join(nested, "sub"), 0o700))
		target := filepath.Join(nested, "real.json")
		require.NoError(t, os.WriteFile(target, []byte("{}"), 0o600))
		require.NoError(t, os.Symlink("real.json", filepath.Join(nested, "mcp.json")))
		require.NoError(t, os.Symlink(filepath.Join("nested", "sub"), filepath.Join(workspace, "alias")))

		t.Chdir(workspace)
		opts := agentmcp.InstallOptions{WorkspaceDir: ".", ConfigPath: "alias" + string(filepath.Separator) + ".." + string(filepath.Separator) + "mcp.json", Name: "example", Server: agentmcp.Server{Command: "example"}}
		res, err := agentmcp.Install(agentmcp.AgentClaude, opts)
		require.NoError(t, err)
		assert.True(t, res.Changed)
		data, err := os.ReadFile(target)
		require.NoError(t, err)
		assert.Equal(t, res.Data, data)
	})

	t.Run("user global config still follows dotfile symlink", func(t *testing.T) {
		claudeDir := t.TempDir()
		t.Setenv("CLAUDE_CONFIG_DIR", claudeDir)
		dotfile := filepath.Join(t.TempDir(), "claude.json")
		require.NoError(t, os.WriteFile(dotfile, []byte("{}"), 0o600))
		link := filepath.Join(claudeDir, ".claude.json")
		require.NoError(t, os.Symlink(dotfile, link))

		res, err := agentmcp.Install(agentmcp.AgentClaude, agentmcp.InstallOptions{Name: "example", Server: agentmcp.Server{Command: "example"}})
		require.NoError(t, err)
		assert.True(t, res.Changed)
		data, err := os.ReadFile(dotfile)
		require.NoError(t, err)
		assert.Equal(t, res.Data, data)
	})

	t.Run("WorkspaceDir requires ConfigPath", func(t *testing.T) {
		_, err := agentmcp.Install(agentmcp.AgentClaude, agentmcp.InstallOptions{WorkspaceDir: t.TempDir(), Name: "example", Server: agentmcp.Server{Command: "example"}})
		require.ErrorContains(t, err, "ConfigPath")
	})
}

func TestInstallLoneSurrogateJSON(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".claude.json")
	original := `{"history":"cut \ud83d","mcpServers":{"other":{"command":"other","args":["half \ud83d"]}}}`
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))

	opts := agentmcp.InstallOptions{ConfigPath: path, Name: "example", Server: agentmcp.Server{Command: "example"}}
	res, err := agentmcp.Install(agentmcp.AgentClaude, opts)
	require.NoError(t, err)
	assert.True(t, res.Changed)
	assert.Contains(t, string(res.Data), `"history":"cut \ud83d"`)
	assert.Contains(t, string(res.Data), `"half \ud83d"`)
	assert.Contains(t, string(res.Data), `"example"`)

	again, err := agentmcp.Install(agentmcp.AgentClaude, opts)
	require.NoError(t, err)
	assert.False(t, again.Changed)
	assert.Equal(t, res.Data, again.Data)

	badPath := filepath.Join(t.TempDir(), ".claude.json")
	badOriginal := []byte("{\"history\":\"bad \xff\",\"mcpServers\":{}}")
	require.NoError(t, os.WriteFile(badPath, badOriginal, 0o600))
	_, err = agentmcp.Install(agentmcp.AgentClaude, agentmcp.InstallOptions{ConfigPath: badPath, Name: "example", Server: agentmcp.Server{Command: "example"}})
	require.ErrorContains(t, err, "UTF-8")
	after, err := os.ReadFile(badPath)
	require.NoError(t, err)
	assert.Equal(t, badOriginal, after)
}

func TestInstallWhitespaceOnlyConfig(t *testing.T) {
	for _, tc := range []struct {
		name  string
		agent agentmcp.Agent
		data  []byte
	}{
		{"claude newline", agentmcp.AgentClaude, []byte("\n")},
		{"cursor spaces", agentmcp.AgentCursor, []byte("  \t\r\n")},
		{"gemini bom newline", agentmcp.AgentGemini, append([]byte{0xef, 0xbb, 0xbf}, []byte("\n")...)},
		{"codex newline", agentmcp.AgentCodex, []byte("\n  \n")},
		{"hermes newline", agentmcp.AgentHermes, []byte("\n  \n")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config")
			require.NoError(t, os.WriteFile(path, tc.data, 0o600))
			res, err := agentmcp.Install(tc.agent, agentmcp.InstallOptions{
				ConfigPath: path,
				Name:       "example",
				Server:     agentmcp.Server{Command: "example"},
			})
			require.NoError(t, err)
			assert.True(t, res.Changed)
			doc := decodeConfig(t, tc.agent, bytes.TrimPrefix(res.Data, []byte{0xef, 0xbb, 0xbf}))
			key := "mcpServers"
			if tc.agent == agentmcp.AgentCodex || tc.agent == agentmcp.AgentHermes {
				key = "mcp_servers"
			}
			servers, ok := doc[key].(map[string]any)
			require.True(t, ok)
			assert.Contains(t, servers, "example")
		})
	}
}

func TestCommentedConfig(t *testing.T) {
	for _, agent := range []agentmcp.Agent{agentmcp.AgentGemini, agentmcp.AgentQwen, agentmcp.AgentCursor} {
		t.Run(string(agent), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "settings.json")
			original := []byte(`{
  // Keep the user's model choice.
  "model": "example",
  "endpoint": "https://example.com/path//not-a-comment",
  "mcpServers": {
    /* Keep this server's notes. */
    "other": {"command": "other"}
  }
}`)
			if agent == agentmcp.AgentGemini {
				original = append([]byte{0xef, 0xbb, 0xbf}, original...)
			}
			require.NoError(t, os.WriteFile(path, original, 0o600))
			opts := agentmcp.InstallOptions{ConfigPath: path, Name: "example/~service", Server: agentmcp.Server{Command: "example"}}
			result, err := agentmcp.Install(agent, opts)
			require.NoError(t, err)
			assert.Contains(t, string(result.Data), "// Keep the user's model choice.")
			assert.Contains(t, string(result.Data), "/* Keep this server's notes. */")
			data := result.Data
			if agent == agentmcp.AgentGemini {
				require.Equal(t, []byte{0xef, 0xbb, 0xbf}, data[:3])
				data = data[3:]
			}
			value, err := hujson.Parse(data)
			require.NoError(t, err)
			value = value.Clone()
			value.Standardize()
			doc := decodeConfig(t, agent, value.Pack())
			assert.Equal(t, "https://example.com/path//not-a-comment", doc["endpoint"])
			servers, ok := doc["mcpServers"].(map[string]any)
			require.True(t, ok)
			assert.Equal(t, map[string]any{"command": "example"}, servers[opts.Name])
			assert.Equal(t, map[string]any{"command": "other"}, servers["other"])
			second, err := agentmcp.Install(agent, opts)
			require.NoError(t, err)
			assert.False(t, second.Changed)
			assert.Equal(t, result.Data, second.Data)
		})
	}
}

func TestSSE(t *testing.T) {
	for _, tt := range []struct {
		agent    agentmcp.Agent
		expected string
	}{
		{agentmcp.AgentClaude, `{"type":"sse","url":"https://example.com/events"}`},
		{agentmcp.AgentCopilot, `{"type":"sse","url":"https://example.com/events","tools":["*"]}`},
		{agentmcp.AgentCursor, `{"url":"https://example.com/events"}`},
		{agentmcp.AgentDroid, `{"type":"sse","url":"https://example.com/events"}`},
		{agentmcp.AgentGemini, `{"type":"sse","url":"https://example.com/events"}`},
		{agentmcp.AgentHermes, `{"transport":"sse","url":"https://example.com/events"}`},
		{agentmcp.AgentQwen, `{"url":"https://example.com/events"}`},
	} {
		t.Run(string(tt.agent), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "nested", "config")
			result, err := agentmcp.Install(tt.agent, agentmcp.InstallOptions{ConfigPath: path, Name: "example", Server: agentmcp.Server{Transport: agentmcp.TransportSSE, URL: "https://example.com/events"}})
			require.NoError(t, err)
			doc := decodeConfig(t, tt.agent, result.Data)
			key := "mcpServers"
			if tt.agent == agentmcp.AgentHermes {
				key = "mcp_servers"
			}
			servers, ok := doc[key].(map[string]any)
			require.True(t, ok)
			entry, err := json.Marshal(servers["example"])
			require.NoError(t, err)
			assert.JSONEq(t, tt.expected, string(entry))
		})
	}
	path := filepath.Join(t.TempDir(), "config.toml")
	_, err := agentmcp.Install(agentmcp.AgentCodex, agentmcp.InstallOptions{ConfigPath: path, Name: "example", Server: agentmcp.Server{Transport: agentmcp.TransportSSE, URL: "https://example.com/events"}})
	require.Error(t, err)
	assert.NoFileExists(t, path)
}

func TestInstallQuotesYAML11SpecialStrings(t *testing.T) {
	for _, initial := range []string{
		"", "# comment\n", "mcp_servers:\n  other:\n    command: other\n",
		"defaults: &defaults\n  mcp_servers:\n    other:\n      args: ['=', '<<']\n<<: *defaults\n",
	} {
		path := filepath.Join(t.TempDir(), "config.yaml")
		require.NoError(t, os.WriteFile(path, []byte(initial), 0o600))
		result, err := agentmcp.Install(agentmcp.AgentHermes, agentmcp.InstallOptions{
			ConfigPath: path, Name: "example", Server: agentmcp.Server{Command: "example", Args: []string{"=", "<<"}},
		})
		require.NoError(t, err)
		// PyYAML gives a bare = or << a special meaning and rejects the !!merge tag.
		assert.NotRegexp(t, `(?m)- (?:=|<<|!!)`, string(result.Data))
		assert.Contains(t, string(result.Data), `- "<<"`)
	}
}
