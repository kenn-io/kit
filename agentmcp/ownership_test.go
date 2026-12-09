package agentmcp_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/agentmcp"
	"gopkg.in/yaml.v3"
)

var ownershipAgents = []agentmcp.Agent{agentmcp.AgentClaude, agentmcp.AgentCodex, agentmcp.AgentGemini, agentmcp.AgentHermes}

func TestCodexInnerManagerCommentsStayOwned(t *testing.T) {
	for _, tc := range []struct{ name, config string }{
		{"field", "[mcp_servers.example]\ncommand = 'old' # managed by someone: x\n"},
		{"nested table", "[mcp_servers.example]\ncommand = 'old'\n[mcp_servers.example.env] # managed by someone: x\nMODE = 'test'\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := agentHome(t, agentmcp.AgentCodex)
			_, err := agentmcp.Install(agentmcp.AgentCodex, agentmcp.InstallOptions{Name: "example", Server: agentmcp.Server{Command: "old"}})
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(path, []byte(tc.config), 0o600))
			server := agentmcp.Server{Command: "new"}
			opts := agentmcp.InstallOptions{Name: "example", Server: server}
			_, err = agentmcp.Install(agentmcp.AgentCodex, opts)
			require.NoError(t, err)
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Contains(t, string(data), "# managed by someone: x")
			check, err := agentmcp.Check(t.Context(), agentmcp.AgentCodex, "example", server)
			require.NoError(t, err)
			assert.NotEqual(t, agentmcp.CheckForeign, check.State, check.Reason)
			_, err = agentmcp.Install(agentmcp.AgentCodex, opts)
			require.NoError(t, err)
		})
	}
}

// agentHome points every agent at a fresh config home, so Check reads the
// same file Install writes, and returns agent's config path.
func agentHome(t *testing.T, agent agentmcp.Agent) string {
	t.Helper()
	dir := t.TempDir()
	for _, variable := range []string{"CLAUDE_CONFIG_DIR", "CODEX_HOME", "GEMINI_CLI_HOME", "HERMES_HOME"} {
		t.Setenv(variable, dir)
	}
	t.Setenv("HOME", dir)
	t.Setenv("PATH", t.TempDir()) // Ownership outcomes must precede starting an agent.
	path, err := agentmcp.ConfigPath(agent)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	return path
}

func sidecarPath(path string) string {
	return filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".agentmcp")
}

func serversKey(agent agentmcp.Agent) string {
	if agent == agentmcp.AgentCodex || agent == agentmcp.AgentHermes {
		return "mcp_servers"
	}
	return "mcpServers"
}

// readEntry returns the server named example in the config at path.
func readEntry(t *testing.T, agent agentmcp.Agent, path string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	servers, ok := decodeConfig(t, agent, data)[serversKey(agent)].(map[string]any)
	require.True(t, ok)
	entry, ok := servers["example"].(map[string]any)
	require.True(t, ok)
	return entry
}

func TestAdoptUnrecordedCodexBearerWithAuthorizationHeader(t *testing.T) {
	for _, header := range []string{"Authorization", "authorization"} {
		t.Run(header, func(t *testing.T) {
			path := agentHome(t, agentmcp.AgentCodex)
			require.NoError(t, os.WriteFile(path, []byte("[mcp_servers.example]\nurl = 'https://example.com/mcp'\nbearer_token_env_var = 'OLD_TOKEN'\nenabled = false\n"), 0o600))
			assert.NoFileExists(t, sidecarPath(path))
			server := agentmcp.Server{URL: "https://example.com/mcp", Headers: map[string]string{header: "Bearer new"}, PreviousBearerTokenEnvVar: "OLD_TOKEN"}
			check, err := agentmcp.Check(t.Context(), agentmcp.AgentCodex, "example", server)
			require.NoError(t, err)
			assert.NotEqual(t, agentmcp.CheckForeign, check.State, check.Reason)
			result, err := agentmcp.Install(agentmcp.AgentCodex, agentmcp.InstallOptions{Name: "example", Server: server})
			require.NoError(t, err)
			assert.Nil(t, result.Foreign)
			entry := readEntry(t, agentmcp.AgentCodex, path)
			assert.Equal(t, false, entry["enabled"])
			assert.NotContains(t, entry, "bearer_token_env_var")
			assert.Equal(t, map[string]any{header: "Bearer new"}, entry["http_headers"])
			assert.Equal(t, map[string]string{header: "Bearer new"}, server.Headers)
			check, err = agentmcp.Check(t.Context(), agentmcp.AgentCodex, "example", server)
			require.NoError(t, err)
			assert.NotEqual(t, agentmcp.CheckForeign, check.State, check.Reason)
		})
	}
}

// editEntry changes the server named example the way a person or another
// manager would, outside Install.
func editEntry(t *testing.T, agent agentmcp.Agent, path string, edit func(map[string]any)) {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	doc := decodeConfig(t, agent, data)
	edit(doc[serversKey(agent)].(map[string]any)["example"].(map[string]any))
	var buf bytes.Buffer
	switch agent {
	case agentmcp.AgentCodex:
		require.NoError(t, toml.NewEncoder(&buf).Encode(doc))
	case agentmcp.AgentHermes:
		require.NoError(t, yaml.NewEncoder(&buf).Encode(doc))
	default:
		require.NoError(t, json.NewEncoder(&buf).Encode(doc))
	}
	require.NoError(t, os.WriteFile(path, buf.Bytes(), 0o600))
}

// requireForeign checks that PlanInstall, Install and Check all leave the
// config at path untouched and report the server as foreign.
func requireForeign(t *testing.T, agent agentmcp.Agent, path string, server agentmcp.Server, manager string) {
	t.Helper()
	before, err := os.ReadFile(path)
	require.NoError(t, err)
	sidecar, sidecarErr := os.ReadFile(sidecarPath(path))
	opts := agentmcp.InstallOptions{Name: "example", Server: server}
	for _, run := range []func(agentmcp.Agent, agentmcp.InstallOptions) (agentmcp.Result, error){agentmcp.PlanInstall, agentmcp.Install} {
		result, err := run(agent, opts)
		require.ErrorIs(t, err, agentmcp.ErrForeignServer)
		require.NotNil(t, result.Foreign)
		assert.Equal(t, agentmcp.ForeignServer{Name: "example", ManagedBy: manager}, *result.Foreign)
		assert.False(t, result.Changed)
		assert.Empty(t, result.Data)
	}
	check, err := agentmcp.Check(t.Context(), agent, "example", server)
	require.NoError(t, err)
	assert.Equal(t, agentmcp.CheckForeign, check.State, check.Reason)
	assert.Contains(t, check.Reason, `"example"`)
	if manager != "" {
		assert.Contains(t, check.Reason, "(managed by "+manager+")")
	}
	assert.Equal(t, "Remove it, or reinstall with --replace to take it over", check.NextStep)
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, before, after)
	afterSidecar, afterErr := os.ReadFile(sidecarPath(path))
	assert.Equal(t, sidecar, afterSidecar)
	assert.Equal(t, sidecarErr == nil, afterErr == nil)
}

// TestUnrecordedServerIsForeign reproduces #455: a same-named server another
// manager wrote is left alone instead of rewritten.
func TestUnrecordedServerIsForeign(t *testing.T) {
	for agent, config := range map[agentmcp.Agent]string{
		agentmcp.AgentClaude: `{"mcpServers":{"example":{"type":"stdio","command":"manager-app","args":["serve"]}}}`,
		agentmcp.AgentCodex:  "[mcp_servers.example]\ncommand = 'manager-app'\nargs = ['serve']\n",
		agentmcp.AgentGemini: `{"mcpServers":{"example":{"command":"manager-app"}}}`,
		agentmcp.AgentHermes: "mcp_servers:\n  example:\n    command: manager-app\n",
	} {
		t.Run(string(agent), func(t *testing.T) {
			path := agentHome(t, agent)
			require.NoError(t, os.WriteFile(path, []byte(config), 0o600))
			requireForeign(t, agent, path, agentmcp.Server{Command: "app"}, "")
			assert.NoFileExists(t, sidecarPath(path))
		})
	}
}

func TestOutsideEditsMakeServerForeign(t *testing.T) {
	stdio := agentmcp.Server{Command: "app", Args: []string{"serve"}, Env: map[string]string{"APP": "1"}}
	for _, tc := range []struct {
		name                 string
		agents               []agentmcp.Agent
		server, registration agentmcp.Server
		edit                 func(map[string]any)
	}{
		{"command", ownershipAgents, stdio, stdio, func(e map[string]any) { e["command"] = "other" }},
		{"args added", ownershipAgents, stdio, stdio, func(e map[string]any) { e["args"] = []any{"serve", "--debug"} }},
		{"args removed", ownershipAgents, stdio, stdio, func(e map[string]any) { delete(e, "args") }},
		{"env added", []agentmcp.Agent{agentmcp.AgentGemini, agentmcp.AgentHermes}, stdio, stdio, func(e map[string]any) { e["env"].(map[string]any)["DEBUG"] = "1" }},
		{"matches new registration", []agentmcp.Agent{agentmcp.AgentClaude}, agentmcp.Server{Command: "v1"}, agentmcp.Server{Command: "v2"}, func(e map[string]any) { e["command"] = "v2" }},
		{"claude url", []agentmcp.Agent{agentmcp.AgentClaude}, agentmcp.Server{URL: "https://example.com"}, agentmcp.Server{URL: "https://example.com"}, func(e map[string]any) { e["url"] = "https://other.example" }},
		{"claude type", []agentmcp.Agent{agentmcp.AgentClaude}, agentmcp.Server{URL: "https://example.com"}, agentmcp.Server{URL: "https://example.com"}, func(e map[string]any) { e["type"] = "sse" }},
		{"codex bearer", []agentmcp.Agent{agentmcp.AgentCodex}, agentmcp.Server{URL: "https://example.com", BearerTokenEnvVar: "TOKEN"}, agentmcp.Server{URL: "https://example.com", BearerTokenEnvVar: "TOKEN"}, func(e map[string]any) { e["bearer_token_env_var"] = "OTHER" }},
	} {
		for _, agent := range tc.agents {
			t.Run(tc.name+"/"+string(agent), func(t *testing.T) {
				path := agentHome(t, agent)
				_, err := agentmcp.Install(agent, agentmcp.InstallOptions{Name: "example", Server: tc.server})
				require.NoError(t, err)
				editEntry(t, agent, path, tc.edit)
				requireForeign(t, agent, path, tc.registration, "")
			})
		}
	}
}

// TestAppDroppingArgsUpdatesOwnedServer updates an entry whose recorded args
// the application no longer supplies.
func TestAppDroppingArgsUpdatesOwnedServer(t *testing.T) {
	for _, agent := range ownershipAgents {
		t.Run(string(agent), func(t *testing.T) {
			path := agentHome(t, agent)
			_, err := agentmcp.Install(agent, agentmcp.InstallOptions{Name: "example", Server: agentmcp.Server{Command: "app", Args: []string{"serve"}}})
			require.NoError(t, err)
			opts := agentmcp.InstallOptions{Name: "example", Server: agentmcp.Server{Command: "app"}}
			result, err := agentmcp.Install(agent, opts)
			require.NoError(t, err)
			assert.True(t, result.Changed)
			assert.NotContains(t, readEntry(t, agent, path), "args")
			again, err := agentmcp.Install(agent, opts)
			require.NoError(t, err)
			assert.False(t, again.Changed)
		})
	}
}

func TestUnrecordedExactMatchIsAdopted(t *testing.T) {
	server := agentmcp.Server{Command: "app", Args: []string{"serve"}, Env: map[string]string{"APP": "1"}}
	for _, tc := range []struct {
		name, config string
		agent        agentmcp.Agent
		server       agentmcp.Server
		changed      bool
	}{
		{"claude exact", `{"mcpServers":{"example":{"type":"stdio","command":"app","args":["serve"],"env":{"APP":"1"}}}}`, agentmcp.AgentClaude, server, false},
		{"codex extra settings", "[mcp_servers.example]\ncommand = 'app'\nargs = ['serve']\nenv = { APP = '1' }\nenabled = false\n", agentmcp.AgentCodex, server, false},
		{"codex previous bearer", "[mcp_servers.example]\nurl = 'https://example.com/mcp'\nbearer_token_env_var = 'OLD_TOKEN'\n", agentmcp.AgentCodex, agentmcp.Server{URL: "https://example.com/mcp", PreviousBearerTokenEnvVar: "OLD_TOKEN"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := agentHome(t, tc.agent)
			require.NoError(t, os.WriteFile(path, []byte(tc.config), 0o600))
			result, err := agentmcp.Install(tc.agent, agentmcp.InstallOptions{Name: "example", Server: tc.server})
			require.NoError(t, err)
			assert.FileExists(t, sidecarPath(path))
			assert.Equal(t, tc.changed, result.Changed)
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			if !tc.changed {
				assert.Equal(t, tc.config, string(data))
			}
			// The adopted entry is recorded, so a later app change updates it.
			upgraded := tc.server
			if upgraded.URL != "" {
				upgraded.URL += "/v2"
			} else {
				upgraded.Args = []string{"serve", "--v2"}
			}
			result, err = agentmcp.Install(tc.agent, agentmcp.InstallOptions{Name: "example", Server: upgraded})
			require.NoError(t, err)
			assert.True(t, result.Changed)
		})
	}
}

func TestReplaceForeignTakesOver(t *testing.T) {
	server := agentmcp.Server{Command: "app"}
	for _, tc := range []struct {
		name, config string
		agent        agentmcp.Agent
		manager      string
		kept         []string
		dropped      []string
	}{
		{"claude managed key", `{"mcpServers":{"example":{"command":"other","timeout":30,"_managedBy":"manager:example"},"sibling":{"command":"sibling"}}}`, agentmcp.AgentClaude, "manager", []string{`"sibling"`}, []string{"_managedBy", "timeout", "other"}},
		{"codex comment", "# keep this note\n# managed by manager\n[mcp_servers.example]\ncommand = 'app'\n\n[mcp_servers.sibling]\ncommand = 'sibling'\n", agentmcp.AgentCodex, "manager", []string{"# keep this note", "sibling"}, []string{"managed by"}},
		{"codex comment with entry", "# managed by manager: example\n[mcp_servers.example]\ncommand = 'other'\nenabled = false\n", agentmcp.AgentCodex, "manager", nil, []string{"managed by", "other", "enabled"}},
		{"codex header comment", "[mcp_servers.example] # managed by manager\ncommand = 'app'\n", agentmcp.AgentCodex, "manager", nil, []string{"managed by"}},
		{"codex managed key", "[mcp_servers.example]\ncommand = 'app'\n_managedBy = 'manager:example'\n", agentmcp.AgentCodex, "manager", nil, []string{"_managedBy"}},
		{"gemini unmarked", `{"mcpServers":{"example":{"command":"other"}}}`, agentmcp.AgentGemini, "", nil, []string{"other"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := agentHome(t, tc.agent)
			require.NoError(t, os.WriteFile(path, []byte(tc.config), 0o600))
			if tc.manager != "" {
				requireForeign(t, tc.agent, path, server, tc.manager)
			}
			result, err := agentmcp.Install(tc.agent, agentmcp.InstallOptions{Name: "example", Server: server, ReplaceForeign: true})
			require.NoError(t, err)
			assert.True(t, result.Changed)
			assert.Nil(t, result.Foreign)
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			for _, text := range tc.kept {
				assert.Contains(t, string(data), text)
			}
			for _, text := range tc.dropped {
				assert.NotContains(t, string(data), text)
			}
			assert.FileExists(t, sidecarPath(path))
			// The server is now recorded, so a later app change updates it.
			result, err = agentmcp.Install(tc.agent, agentmcp.InstallOptions{Name: "example", Server: agentmcp.Server{Command: "app", Args: []string{"--v2"}}})
			require.NoError(t, err)
			assert.True(t, result.Changed)
		})
	}
}

func TestManagerMarkerBeatsRecord(t *testing.T) {
	path := agentHome(t, agentmcp.AgentClaude)
	server := agentmcp.Server{Command: "app"}
	_, err := agentmcp.Install(agentmcp.AgentClaude, agentmcp.InstallOptions{Name: "example", Server: server})
	require.NoError(t, err)
	editEntry(t, agentmcp.AgentClaude, path, func(entry map[string]any) { entry["_managedBy"] = "manager" })
	requireForeign(t, agentmcp.AgentClaude, path, server, "manager")
}

func TestNewerOwnershipVersionBlocks(t *testing.T) {
	path := agentHome(t, agentmcp.AgentClaude)
	config := []byte(`{"mcpServers":{"example":{"type":"stdio","command":"app"}}}`)
	require.NoError(t, os.WriteFile(path, config, 0o600))
	require.NoError(t, os.WriteFile(sidecarPath(path), []byte(`{"version":2,"owned":{}}`), 0o600))
	_, err := agentmcp.Install(agentmcp.AgentClaude, agentmcp.InstallOptions{Name: "example", Server: agentmcp.Server{Command: "new"}})
	require.ErrorContains(t, err, "unsupported version 2")
	check, err := agentmcp.Check(t.Context(), agentmcp.AgentClaude, "example", agentmcp.Server{Command: "new"})
	require.NoError(t, err)
	assert.Equal(t, agentmcp.CheckUnknown, check.State)
	assert.Contains(t, check.Reason, "unsupported version 2")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, config, data)
}

func TestEmptyRecordDoesNotAdopt(t *testing.T) {
	path := agentHome(t, agentmcp.AgentClaude)
	require.NoError(t, os.WriteFile(path, []byte(`{"mcpServers":{"example":{"type":"stdio","command":"app"}}}`), 0o600))
	require.NoError(t, os.WriteFile(sidecarPath(path), []byte(`{"version":1,"owned":{"example":[]}}`), 0o600))
	requireForeign(t, agentmcp.AgentClaude, path, agentmcp.Server{Command: "app"}, "")
}
