package agentmcp_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/agentmcp"
)

// TestInstallEntryOwnership updates an entry kit wrote and the user then
// extended with settings outside the values kit writes.
func TestInstallEntryOwnership(t *testing.T) {
	url := "https://example.com"
	for _, tc := range []struct {
		name            string
		agent           agentmcp.Agent
		initial, server agentmcp.Server
		original        string
		want, exact     string
	}{
		{"codex bearer keeps settings", agentmcp.AgentCodex, agentmcp.Server{URL: url}, agentmcp.Server{URL: url, BearerTokenEnvVar: "TOKEN"}, "[mcp_servers.example]\nurl='https://example.com'\nenabled=false\ntool_timeout_sec=20\n", `{"url":"https://example.com","bearer_token_env_var":"TOKEN","enabled":false,"tool_timeout_sec":20}`, ""},
		{"codex owned bearer", agentmcp.AgentCodex, agentmcp.Server{URL: url, BearerTokenEnvVar: "APP_TOKEN"}, agentmcp.Server{URL: url, PreviousBearerTokenEnvVar: "APP_TOKEN"}, "[mcp_servers.example]\nurl='https://example.com'\nbearer_token_env_var='APP_TOKEN'\nenabled=false\ntool_timeout_sec=20\n", `{"url":"https://example.com","enabled":false,"tool_timeout_sec":20}`, ""},
		{"codex same bearer", agentmcp.AgentCodex, agentmcp.Server{URL: url, BearerTokenEnvVar: "APP_TOKEN"}, agentmcp.Server{URL: url, BearerTokenEnvVar: "APP_TOKEN", PreviousBearerTokenEnvVar: "APP_TOKEN"}, "", `{"url":"https://example.com","bearer_token_env_var":"APP_TOKEN"}`, ""},
		{"codex authorization replaces bearer", agentmcp.AgentCodex, agentmcp.Server{URL: url, BearerTokenEnvVar: "APP_TOKEN"}, agentmcp.Server{URL: url, Headers: map[string]string{"authorization": "Bearer app"}}, "[mcp_servers.example]\nurl='https://example.com'\nbearer_token_env_var='APP_TOKEN'\nenabled=false\n", `{"url":"https://example.com","enabled":false,"http_headers":{"authorization":"Bearer app"}}`, ""},
		{"codex bearer replaces authorization", agentmcp.AgentCodex, agentmcp.Server{URL: url, Headers: map[string]string{"authorization": "Bearer x"}}, agentmcp.Server{URL: url, BearerTokenEnvVar: "TOKEN"}, "[mcp_servers.example]\nurl='https://example.com'\nhttp_headers={authorization='Bearer x'}\nenv_http_headers={Authorization='USER_TOKEN'}\n", `{"url":"https://example.com","bearer_token_env_var":"TOKEN"}`, ""},
		{"codex supplied header overrides environment header", agentmcp.AgentCodex, agentmcp.Server{URL: url}, agentmcp.Server{URL: url, Headers: map[string]string{"X-App": "new"}}, "[mcp_servers.example]\nurl='https://example.com'\nenv_http_headers={x-app='OLD_TOKEN', USER='KEEP_TOKEN'}\n", `{"url":"https://example.com","http_headers":{"X-App":"new"},"env_http_headers":{"USER":"KEEP_TOKEN"}}`, ""},
		{"claude unowned bearer", agentmcp.AgentClaude, agentmcp.Server{URL: url}, agentmcp.Server{URL: url}, `{"mcpServers":{"example":{"type":"http","url":"https://example.com","headers":{"Authorization":"Bearer ${USER_TOKEN}"}}}}`, `{"type":"http","url":"https://example.com","headers":{"Authorization":"Bearer ${USER_TOKEN}"}}`, ""},
		{"claude different bearer", agentmcp.AgentClaude, agentmcp.Server{URL: url}, agentmcp.Server{URL: url, PreviousBearerTokenEnvVar: "APP_TOKEN"}, `{"mcpServers":{"example":{"type":"http","url":"https://example.com","headers":{"Authorization":"Bearer ${USER_TOKEN}"}}}}`, `{"type":"http","url":"https://example.com","headers":{"Authorization":"Bearer ${USER_TOKEN}"}}`, ""},
		{"claude supplied env", agentmcp.AgentClaude, agentmcp.Server{Command: "app", Env: map[string]string{"APP": "old"}}, agentmcp.Server{Command: "app", Args: []string{"v2"}, Env: map[string]string{"APP": "new"}}, `{"mcpServers":{"example":{"type":"stdio","command":"app","env":{"APP":"old","USER":"keep"}}}}`, `{"type":"stdio","command":"app","args":["v2"],"env":{"APP":"new","USER":"keep"}}`, ""},
		{"claude supplied headers", agentmcp.AgentClaude, agentmcp.Server{URL: url, Headers: map[string]string{"X-App": "old"}}, agentmcp.Server{URL: "https://example.com/new", Headers: map[string]string{"X-App": "new"}}, `{"mcpServers":{"example":{"type":"http","url":"https://example.com","headers":{"X-App":"old","USER":"keep"}}}}`, `{"type":"http","url":"https://example.com/new","headers":{"X-App":"new","USER":"keep"}}`, ""},
		{"claude bearer keeps settings", agentmcp.AgentClaude, agentmcp.Server{URL: url}, agentmcp.Server{URL: url, BearerTokenEnvVar: "TOKEN"}, `{"mcpServers":{"example":{"type":"http","url":"https://example.com","timeout":20}}}`, `{"type":"http","url":"https://example.com","headers":{"Authorization":"Bearer ${TOKEN}"},"timeout":20}`, ""},
		{"claude owned bearer", agentmcp.AgentClaude, agentmcp.Server{URL: url, BearerTokenEnvVar: "APP_TOKEN"}, agentmcp.Server{URL: url, PreviousBearerTokenEnvVar: "APP_TOKEN"}, `{"mcpServers":{"example":{"type":"http","url":"https://example.com","headers":{"Authorization":"Bearer ${APP_TOKEN}"},"timeout":20}}}`, `{"type":"http","url":"https://example.com","timeout":20}`, ""},
		{"claude owned bearer with supplied header", agentmcp.AgentClaude, agentmcp.Server{URL: url, BearerTokenEnvVar: "APP_TOKEN"}, agentmcp.Server{URL: url, PreviousBearerTokenEnvVar: "APP_TOKEN", Headers: map[string]string{"X-App": "value"}}, "", `{"type":"http","url":"https://example.com","headers":{"X-App":"value"}}`, ""},
		{"claude same bearer", agentmcp.AgentClaude, agentmcp.Server{URL: url, BearerTokenEnvVar: "APP_TOKEN"}, agentmcp.Server{URL: url, BearerTokenEnvVar: "APP_TOKEN", PreviousBearerTokenEnvVar: "APP_TOKEN"}, "", `{"type":"http","url":"https://example.com","headers":{"Authorization":"Bearer ${APP_TOKEN}"}}`, ""},
		{"claude launch", agentmcp.AgentClaude, agentmcp.Server{Command: "old", Env: map[string]string{"APP": "old"}}, agentmcp.Server{Command: "new"}, `{"mcpServers":{"example":{"type":"stdio","command":"old","env":{"APP":"old","USER":"keep"},"timeout":9007199254740993}}}`, `{"type":"stdio","command":"new","env":{"APP":"old","USER":"keep"},"timeout":9007199254740993}`, "9007199254740993"},
		{"claude transport", agentmcp.AgentClaude, agentmcp.Server{Command: "old"}, agentmcp.Server{URL: url}, `{"mcpServers":{"example":{"type":"stdio","command":"old","env":{"USER":"keep"},"timeout":20}}}`, `{"type":"http","url":"https://example.com","timeout":20}`, ""},
		{"claude url to local", agentmcp.AgentClaude, agentmcp.Server{URL: url}, agentmcp.Server{Command: "new"}, `{"mcpServers":{"example":{"type":"http","url":"https://example.com","headers":{"X":"y"},"headersHelper":"h","oauth":{"clientId":"c"},"timeout":20}}}`, `{"type":"stdio","command":"new","timeout":20}`, ""},
		{"codex local to url", agentmcp.AgentCodex, agentmcp.Server{Command: "old"}, agentmcp.Server{URL: url}, "[mcp_servers.example]\ncommand='old'\nenv_vars=['A']\ncwd='/x'\nenabled=false\ntool_timeout_sec=20\n[mcp_servers.example.env]\nUSER='keep'\n", `{"url":"https://example.com","enabled":false,"tool_timeout_sec":20}`, ""},
		{"codex url to local", agentmcp.AgentCodex, agentmcp.Server{URL: url, BearerTokenEnvVar: "T"}, agentmcp.Server{Command: "new", Env: map[string]string{"APP": "v"}}, "[mcp_servers.example]\nurl='https://example.com'\nbearer_token_env_var='T'\nauth='x'\nhttp_headers_helper='h'\nhttp_headers_helper_env_vars=['V']\noauth_resource='r'\nenabled=false\nscopes=['s']\n[mcp_servers.example.http_headers]\nX='y'\n[mcp_servers.example.env_http_headers]\nY='Z'\n", `{"command":"new","env":{"APP":"v"},"enabled":false,"scopes":["s"]}`, ""},
		{"claude http to sse", agentmcp.AgentClaude, agentmcp.Server{URL: url}, agentmcp.Server{URL: url, Transport: agentmcp.TransportSSE}, `{"mcpServers":{"example":{"type":"http","url":"https://example.com","timeout":20,"headers":{"USER":"keep"},"oauth":{"clientId":"c"}}}}`, `{"type":"sse","url":"https://example.com","headers":{"USER":"keep"},"oauth":{"clientId":"c"},"timeout":20}`, ""},
		{"claude sse to http", agentmcp.AgentClaude, agentmcp.Server{URL: url, Transport: agentmcp.TransportSSE}, agentmcp.Server{URL: url}, `{"mcpServers":{"example":{"type":"sse","url":"https://example.com","timeout":20,"headers":{"USER":"keep"},"oauth":{"clientId":"c"}}}}`, `{"type":"http","url":"https://example.com","headers":{"USER":"keep"},"oauth":{"clientId":"c"},"timeout":20}`, ""},
		{"claude url ampersand", agentmcp.AgentClaude, agentmcp.Server{URL: "https://example.com/?a=1&b=2"}, agentmcp.Server{URL: "https://example.com/?a=1&b=3"}, `{"mcpServers":{"example":{"type":"http","url":"https://example.com/?a=1&b=2","timeout":9007199254740993}}}`, `{"type":"http","url":"https://example.com/?a=1&b=3","timeout":9007199254740993}`, "a=1&b=3"},
		{"other agent", agentmcp.AgentGemini, agentmcp.Server{Command: "old", Env: map[string]string{"APP": "old"}}, agentmcp.Server{Command: "new"}, "", `{"command":"new"}`, ""},
		{"codex section", agentmcp.AgentCodex, agentmcp.Server{Command: "old", Env: map[string]string{"MODE": "test"}}, agentmcp.Server{Command: "new", Env: map[string]string{"MODE": "test"}}, "[mcp_servers.example]\ncommand='old'\nenabled=false\n[mcp_servers.example.env]\nMODE='test'\n", `{"command":"new","enabled":false,"env":{"MODE":"test"}}`, ""},
		{"codex dotted", agentmcp.AgentCodex, agentmcp.Server{Command: "old", Env: map[string]string{"MODE": "test"}}, agentmcp.Server{Command: "new"}, "mcp_servers.example.command='old'\nmcp_servers.example.env.MODE='test'\nmcp_servers.example.enabled=false\n", `{"command":"new","enabled":false,"env":{"MODE":"test"}}`, ""},
		{"codex inline root", agentmcp.AgentCodex, agentmcp.Server{Command: "old", Env: map[string]string{"K": "v"}}, agentmcp.Server{Command: "new", Env: map[string]string{"K": "v"}}, `mcp_servers = { example = { command = "old", enabled = false, env = {K = "v"}, nested = { x = { y = 2 } }, list = [{ name = "one" }] }, other = { command = "other" } }`, `{"command":"new","enabled":false,"env":{"K":"v"},"nested":{"x":{"y":2}},"list":[{"name":"one"}]}`, ""},
		{"codex inline parent", agentmcp.AgentCodex, agentmcp.Server{Command: "old", Env: map[string]string{"K": "v"}}, agentmcp.Server{Command: "new", Env: map[string]string{"K": "v"}}, "[mcp_servers]\nexample = { command = 'old', enabled = false, env = {K = 'v'}, nested = { x = { y = 2 } }, list = [{ name = 'one' }] }\nother = { command = 'other' }\n", `{"command":"new","enabled":false,"env":{"K":"v"},"nested":{"x":{"y":2}},"list":[{"name":"one"}]}`, ""},
		{"codex env", agentmcp.AgentCodex, agentmcp.Server{Command: "old", Args: []string{"serve", "--write"}, Env: map[string]string{"APP": "old", "GONE": "x"}}, agentmcp.Server{Command: "new", Args: []string{"serve"}, Env: map[string]string{"APP": "new", "NEW": "value"}}, "[mcp_servers.example]\ncommand='old'\nargs=['serve','--write']\nenabled=true\nstartup_timeout_sec=20\n[mcp_servers.example.env]\nAPP='old'\nGONE='x'\nUSER='keep'\n", `{"command":"new","args":["serve"],"env":{"APP":"new","NEW":"value","GONE":"x","USER":"keep"},"enabled":true,"startup_timeout_sec":20}`, ""},
		{"codex headers", agentmcp.AgentCodex, agentmcp.Server{URL: "https://example.com/old", Headers: map[string]string{"app": "old"}}, agentmcp.Server{URL: "https://example.com/new", Headers: map[string]string{"App": "new"}}, "[mcp_servers.example]\nurl='https://example.com/old'\ntool_timeout_sec=20\n[mcp_servers.example.http_headers]\napp='old'\nUSER='keep'\n", `{"url":"https://example.com/new","http_headers":{"App":"new","USER":"keep"},"tool_timeout_sec":20}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config")
			_, err := agentmcp.Install(tc.agent, agentmcp.InstallOptions{ConfigPath: path, Name: "example", Server: tc.initial})
			require.NoError(t, err)
			if tc.original != "" {
				require.NoError(t, os.WriteFile(path, []byte(tc.original), 0o600))
			}
			opts := agentmcp.InstallOptions{ConfigPath: path, Name: "example", Server: tc.server}
			result, err := agentmcp.Install(tc.agent, opts)
			require.NoError(t, err)
			if tc.exact != "" {
				assert.Contains(t, string(result.Data), tc.exact)
				assert.Contains(t, string(result.Data), "9007199254740993")
			}
			key := "mcpServers"
			if tc.agent == agentmcp.AgentCodex {
				key = "mcp_servers"
			}
			servers := decodeConfig(t, tc.agent, result.Data)[key].(map[string]any)
			entry, err := json.Marshal(servers["example"])
			require.NoError(t, err)
			assert.JSONEq(t, tc.want, string(entry))
			if other, ok := servers["other"]; ok {
				assert.Equal(t, map[string]any{"command": "other"}, other)
			}
			second, err := agentmcp.Install(tc.agent, opts)
			require.NoError(t, err)
			assert.False(t, second.Changed)
			assert.Equal(t, result.Data, second.Data)
		})
	}
}

// TestCodexHeaderHelperGrantSwitch has the installed Codex accept an entry
// with a header helper and helper environment grant after a URL-to-command
// switch.
func TestCodexHeaderHelperGrantSwitch(t *testing.T) {
	setupInstalledAgent(t, agentmcp.AgentCodex)
	path := filepath.Join(os.Getenv("CODEX_HOME"), "config.toml")
	original := "[mcp_servers.other]\ncommand='other'\n[mcp_servers.example]\nurl='https://example.com'\nhttp_headers_helper='/bin/true'\nhttp_headers_helper_env_vars=['HELPER_TOKEN']\n"
	_, err := agentmcp.Install(agentmcp.AgentCodex, agentmcp.InstallOptions{ConfigPath: path, Name: "example", Server: agentmcp.Server{URL: "https://example.com"}})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	_, err = agentmcp.Install(agentmcp.AgentCodex, agentmcp.InstallOptions{ConfigPath: path, Name: "example", Server: agentmcp.Server{Command: "new"}})
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	output, err := exec.CommandContext(ctx, "codex", "mcp", "list").CombinedOutput()
	require.NoError(t, err, string(output))
	assert.Contains(t, string(output), "example")
}
