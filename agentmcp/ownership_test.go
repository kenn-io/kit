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

func TestRecordedServerMatchingNewRegistrationIsForeign(t *testing.T) {
	path := agentHome(t, agentmcp.AgentClaude)
	_, err := agentmcp.Install(agentmcp.AgentClaude, agentmcp.InstallOptions{Name: "example", Server: agentmcp.Server{Command: "v1"}})
	require.NoError(t, err)
	editEntry(t, agentmcp.AgentClaude, path, func(entry map[string]any) {
		entry["command"] = "v2"
		entry["env"] = map[string]any{"OWNER": "manager"}
	})
	server := agentmcp.Server{Command: "v2", Env: map[string]string{"OWNER": "app"}}
	before, err := os.ReadFile(path)
	require.NoError(t, err)
	check, err := agentmcp.Check(t.Context(), agentmcp.AgentClaude, "example", server)
	require.NoError(t, err)
	assert.Equal(t, agentmcp.CheckForeign, check.State)
	_, err = agentmcp.Install(agentmcp.AgentClaude, agentmcp.InstallOptions{Name: "example", Server: server})
	assert.ErrorIs(t, err, agentmcp.ErrForeignServer)
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, before, after)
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

func headersKey(agent agentmcp.Agent) string {
	if agent == agentmcp.AgentCodex {
		return "http_headers"
	}
	return "headers"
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

func TestPlansWriteNothing(t *testing.T) {
	path := agentHome(t, agentmcp.AgentClaude)
	result, err := agentmcp.PlanInstall(agentmcp.AgentClaude, agentmcp.InstallOptions{Name: "example", Server: agentmcp.Server{Command: "app"}})
	require.NoError(t, err)
	assert.True(t, result.Changed)
	_, err = agentmcp.Check(t.Context(), agentmcp.AgentClaude, "example", agentmcp.Server{Command: "app"})
	require.NoError(t, err)
	assert.NoFileExists(t, path)
	assert.NoFileExists(t, sidecarPath(path))
}

func TestOutsideEditsMakeServerForeign(t *testing.T) {
	stdio := agentmcp.Server{Command: "app", Args: []string{"serve"}, Env: map[string]string{"APP": "1"}}
	remote := agentmcp.Server{URL: "https://example.com/mcp", Headers: map[string]string{"X-App": "1"}}
	for _, tc := range []struct {
		name   string
		server agentmcp.Server
		edit   func(agentmcp.Agent, map[string]any) bool
	}{
		{"command", stdio, func(_ agentmcp.Agent, e map[string]any) bool { e["command"] = "other"; return true }},
		{"args added", stdio, func(_ agentmcp.Agent, e map[string]any) bool { e["args"] = []any{"serve", "--debug"}; return true }},
		{"args removed", stdio, func(_ agentmcp.Agent, e map[string]any) bool { delete(e, "args"); return true }},
		{"env value", stdio, func(a agentmcp.Agent, e map[string]any) bool {
			e["env"].(map[string]any)["APP"] = "2"
			return a != agentmcp.AgentClaude && a != agentmcp.AgentCodex
		}},
		{"env added", stdio, func(a agentmcp.Agent, e map[string]any) bool {
			e["env"].(map[string]any)["DEBUG"] = "1"
			return a != agentmcp.AgentClaude && a != agentmcp.AgentCodex
		}},
		{"env deleted", stdio, func(a agentmcp.Agent, e map[string]any) bool {
			delete(e["env"].(map[string]any), "APP")
			return a != agentmcp.AgentClaude && a != agentmcp.AgentCodex
		}},
		{"header value", remote, func(a agentmcp.Agent, e map[string]any) bool {
			e[headersKey(a)].(map[string]any)["X-App"] = "2"
			return a != agentmcp.AgentClaude && a != agentmcp.AgentCodex
		}},
		{"header added", remote, func(a agentmcp.Agent, e map[string]any) bool {
			e[headersKey(a)].(map[string]any)["Authorization"] = "Bearer user"
			return a != agentmcp.AgentClaude && a != agentmcp.AgentCodex
		}},
		{"bearer added", remote, func(a agentmcp.Agent, e map[string]any) bool {
			e["bearer_token_env_var"] = "USER_TOKEN"
			return a == agentmcp.AgentCodex
		}},
	} {
		for _, agent := range ownershipAgents {
			t.Run(tc.name+"/"+string(agent), func(t *testing.T) {
				path := agentHome(t, agent)
				_, err := agentmcp.Install(agent, agentmcp.InstallOptions{Name: "example", Server: tc.server})
				require.NoError(t, err)
				applies := true
				editEntry(t, agent, path, func(entry map[string]any) { applies = tc.edit(agent, entry) })
				if !applies {
					t.Skip("the edit does not apply to this agent")
				}
				requireForeign(t, agent, path, tc.server, "")
			})
		}
	}
}

// TestUserSettingsOnOwnedServers keeps settings outside the values kit writes
// on Claude Code and Codex entries, whose installs merge, and treats them as
// edits to an entry other agents' installs replace whole.
func TestUserSettingsOnOwnedServers(t *testing.T) {
	server := agentmcp.Server{Command: "app", Args: []string{"serve"}}
	upgraded := agentmcp.Server{Command: "app", Args: []string{"serve", "--v2"}}
	for _, agent := range ownershipAgents {
		t.Run(string(agent), func(t *testing.T) {
			path := agentHome(t, agent)
			_, err := agentmcp.Install(agent, agentmcp.InstallOptions{Name: "example", Server: server})
			require.NoError(t, err)
			editEntry(t, agent, path, func(entry map[string]any) {
				entry["enabled"] = false
				entry["timeout"] = 30
			})
			if agent != agentmcp.AgentClaude && agent != agentmcp.AgentCodex {
				requireForeign(t, agent, path, upgraded, "")
				return
			}
			result, err := agentmcp.Install(agent, agentmcp.InstallOptions{Name: "example", Server: upgraded})
			require.NoError(t, err)
			assert.True(t, result.Changed)
			entry := readEntry(t, agent, path)
			assert.Equal(t, []any{"serve", "--v2"}, entry["args"])
			assert.Equal(t, false, entry["enabled"])
			assert.EqualValues(t, 30, entry["timeout"])
			check, err := agentmcp.Check(t.Context(), agent, "example", upgraded)
			require.NoError(t, err)
			assert.NotEqual(t, agentmcp.CheckForeign, check.State, check.Reason)
		})
	}
}

func TestAppUpgradesUpdateOwnedServers(t *testing.T) {
	initial := agentmcp.Server{Command: "app", Args: []string{"serve"}, Env: map[string]string{"APP": "1"}}
	for _, tc := range []struct {
		name     string
		upgraded agentmcp.Server
		missing  string
	}{
		{"args changed", agentmcp.Server{Command: "app", Args: []string{"serve", "--v2"}, Env: map[string]string{"APP": "1"}}, ""},
		{"args dropped", agentmcp.Server{Command: "app", Env: map[string]string{"APP": "1"}}, "args"},
		{"env dropped", agentmcp.Server{Command: "app", Args: []string{"serve"}}, "env"},
	} {
		for _, agent := range ownershipAgents {
			t.Run(tc.name+"/"+string(agent), func(t *testing.T) {
				path := agentHome(t, agent)
				_, err := agentmcp.Install(agent, agentmcp.InstallOptions{Name: "example", Server: initial})
				require.NoError(t, err)
				opts := agentmcp.InstallOptions{Name: "example", Server: tc.upgraded}
				result, err := agentmcp.Install(agent, opts)
				require.NoError(t, err)
				if tc.missing != "env" || (agent != agentmcp.AgentClaude && agent != agentmcp.AgentCodex) {
					assert.True(t, result.Changed)
				}
				if tc.missing != "" && !(tc.missing == "env" && (agent == agentmcp.AgentClaude || agent == agentmcp.AgentCodex)) {
					assert.NotContains(t, readEntry(t, agent, path), tc.missing)
				}
				again, err := agentmcp.Install(agent, opts)
				require.NoError(t, err)
				assert.False(t, again.Changed)
			})
		}
	}
	for _, agent := range []agentmcp.Agent{agentmcp.AgentClaude, agentmcp.AgentCodex} {
		t.Run("bearer renamed/"+string(agent), func(t *testing.T) {
			path := agentHome(t, agent)
			_, err := agentmcp.Install(agent, agentmcp.InstallOptions{Name: "example", Server: agentmcp.Server{URL: "https://example.com/mcp", BearerTokenEnvVar: "OLD_TOKEN"}})
			require.NoError(t, err)
			server := agentmcp.Server{URL: "https://example.com/mcp", BearerTokenEnvVar: "NEW_TOKEN", PreviousBearerTokenEnvVar: "OLD_TOKEN"}
			result, err := agentmcp.Install(agent, agentmcp.InstallOptions{Name: "example", Server: server})
			require.NoError(t, err)
			assert.True(t, result.Changed)
			assert.Contains(t, string(result.Data), "NEW_TOKEN")
			assert.NotContains(t, readEntry(t, agent, path), "OLD_TOKEN")
		})
	}
}

func TestUnrecordedExactMatchIsAdopted(t *testing.T) {
	server := agentmcp.Server{Command: "app", Args: []string{"serve"}, Env: map[string]string{"APP": "1"}}
	for _, tc := range []struct {
		name, config string
		agent        agentmcp.Agent
		server       agentmcp.Server
		adopted      bool
	}{
		{"claude exact", `{"mcpServers":{"example":{"type":"stdio","command":"app","args":["serve"],"env":{"APP":"1"}}}}`, agentmcp.AgentClaude, server, true},
		{"codex exact", "[mcp_servers.example]\ncommand = 'app'\nargs = ['serve']\nenv = { APP = '1' }\n", agentmcp.AgentCodex, server, true},
		{"claude extra key", `{"mcpServers":{"example":{"type":"stdio","command":"app","args":["serve"],"env":{"APP":"1"},"timeout":30}}}`, agentmcp.AgentClaude, server, true},
		{"codex extra key", "[mcp_servers.example]\ncommand = 'app'\nargs = ['serve']\nenv = { APP = '1' }\nenabled = false\n", agentmcp.AgentCodex, server, true},
		{"codex other env value", "[mcp_servers.example]\ncommand = 'app'\nargs = ['serve']\nenv = { APP = '2' }\n", agentmcp.AgentCodex, server, true},
		{"claude previous bearer", `{"mcpServers":{"example":{"type":"http","url":"https://example.com/mcp","headers":{"Authorization":"Bearer ${OLD_TOKEN}"}}}}`, agentmcp.AgentClaude, agentmcp.Server{URL: "https://example.com/mcp", BearerTokenEnvVar: "NEW_TOKEN", PreviousBearerTokenEnvVar: "OLD_TOKEN"}, true},
		{"codex previous bearer", "[mcp_servers.example]\nurl = 'https://example.com/mcp'\nbearer_token_env_var = 'OLD_TOKEN'\n", agentmcp.AgentCodex, agentmcp.Server{URL: "https://example.com/mcp", PreviousBearerTokenEnvVar: "OLD_TOKEN"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := agentHome(t, tc.agent)
			require.NoError(t, os.WriteFile(path, []byte(tc.config), 0o600))
			if !tc.adopted {
				requireForeign(t, tc.agent, path, tc.server, "")
				return
			}
			result, err := agentmcp.Install(tc.agent, agentmcp.InstallOptions{Name: "example", Server: tc.server})
			require.NoError(t, err)
			assert.FileExists(t, sidecarPath(path))
			if result.Changed {
				return // The previous bearer was replaced.
			}
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, tc.config, string(data))
			// The adopted entry is recorded, so a later app change updates it.
			upgraded := tc.server
			upgraded.Args = []string{"serve", "--v2"}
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
			requireForeign(t, tc.agent, path, server, tc.manager)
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
	server := agentmcp.Server{Command: "app"}
	for agent, mark := range map[agentmcp.Agent]func(t *testing.T, path string){
		agentmcp.AgentClaude: func(t *testing.T, path string) {
			editEntry(t, agentmcp.AgentClaude, path, func(entry map[string]any) { entry["_managedBy"] = "manager" })
		},
		agentmcp.AgentCodex: func(t *testing.T, path string) {
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(path, append([]byte("# managed by manager: example\n"), data...), 0o600))
		},
	} {
		t.Run(string(agent), func(t *testing.T) {
			path := agentHome(t, agent)
			_, err := agentmcp.Install(agent, agentmcp.InstallOptions{Name: "example", Server: server})
			require.NoError(t, err)
			mark(t, path)
			requireForeign(t, agent, path, server, "manager")
		})
	}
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

// TestInterimRecordKeepsServerOwned starts from the record an interrupted
// install leaves, holding the old and new entries, with the config at either.
func TestInterimRecordKeepsServerOwned(t *testing.T) {
	old := agentmcp.Server{Command: "app", Args: []string{"v1"}}
	next := agentmcp.Server{Command: "app", Args: []string{"v2"}}
	for _, configAt := range []agentmcp.Server{old, next} {
		t.Run(configAt.Args[0], func(t *testing.T) {
			path := agentHome(t, agentmcp.AgentCodex)
			nextPath := filepath.Join(t.TempDir(), "config.toml")
			_, err := agentmcp.Install(agentmcp.AgentCodex, agentmcp.InstallOptions{ConfigPath: nextPath, Name: "example", Server: next})
			require.NoError(t, err)
			_, err = agentmcp.Install(agentmcp.AgentCodex, agentmcp.InstallOptions{Name: "example", Server: old})
			require.NoError(t, err)
			// Combine the two records Install wrote into the interim one.
			var owned []string
			for _, sidecar := range []string{sidecarPath(path), sidecarPath(nextPath)} {
				var record struct{ Owned map[string][]string }
				data, err := os.ReadFile(sidecar)
				require.NoError(t, err)
				require.NoError(t, json.Unmarshal(data, &record))
				owned = append(owned, record.Owned["example"]...)
			}
			require.Len(t, owned, 2)
			data, err := json.Marshal(map[string]any{"version": 1, "owned": map[string][]string{"example": owned}})
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(sidecarPath(path), data, 0o600))
			if configAt.Args[0] == "v2" {
				config, err := os.ReadFile(nextPath)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(path, config, 0o600))
			}
			_, err = agentmcp.Install(agentmcp.AgentCodex, agentmcp.InstallOptions{Name: "example", Server: next})
			require.NoError(t, err)
			// The new entry alone stays recorded.
			want, err := os.ReadFile(sidecarPath(nextPath))
			require.NoError(t, err)
			got, err := os.ReadFile(sidecarPath(path))
			require.NoError(t, err)
			assert.Equal(t, string(want), string(got))
		})
	}
}

func TestUserEnvAndHeadersSurviveUpdates(t *testing.T) {
	for _, agent := range []agentmcp.Agent{agentmcp.AgentClaude, agentmcp.AgentCodex} {
		for _, remote := range []bool{false, true} {
			name := "env"
			initial := agentmcp.Server{Command: "app", Env: map[string]string{"APP": "old"}}
			next := agentmcp.Server{Command: "app", Args: []string{"v2"}, Env: map[string]string{"APP": "new"}}
			if remote {
				name = "headers"
				initial = agentmcp.Server{URL: "https://example.com/old", Headers: map[string]string{"X-App": "old"}}
				next = agentmcp.Server{URL: "https://example.com/new", Headers: map[string]string{"X-App": "new"}}
			}
			t.Run(string(agent)+"/"+name, func(t *testing.T) {
				path := agentHome(t, agent)
				_, err := agentmcp.Install(agent, agentmcp.InstallOptions{Name: "example", Server: initial})
				require.NoError(t, err)
				field := "env"
				if remote {
					field = headersKey(agent)
				}
				editEntry(t, agent, path, func(e map[string]any) { e[field].(map[string]any)["USER"] = "keep" })
				_, err = agentmcp.Install(agent, agentmcp.InstallOptions{Name: "example", Server: next})
				require.NoError(t, err)
				values := readEntry(t, agent, path)[field].(map[string]any)
				assert.Equal(t, "keep", values["USER"])
				key := "APP"
				if remote {
					key = "X-App"
				}
				assert.Equal(t, "new", values[key])
			})
		}
	}
}

func TestLaunchFieldEditsAreForeign(t *testing.T) {
	for _, tc := range []struct {
		name   string
		agent  agentmcp.Agent
		server agentmcp.Server
		edit   func(map[string]any)
	}{
		{"claude url", agentmcp.AgentClaude, agentmcp.Server{URL: "https://example.com"}, func(e map[string]any) { e["url"] = "https://other.example" }},
		{"codex url", agentmcp.AgentCodex, agentmcp.Server{URL: "https://example.com"}, func(e map[string]any) { e["url"] = "https://other.example" }},
		{"claude type", agentmcp.AgentClaude, agentmcp.Server{URL: "https://example.com"}, func(e map[string]any) { e["type"] = "sse" }},
		{"codex bearer", agentmcp.AgentCodex, agentmcp.Server{URL: "https://example.com", BearerTokenEnvVar: "TOKEN"}, func(e map[string]any) { e["bearer_token_env_var"] = "OTHER" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := agentHome(t, tc.agent)
			_, err := agentmcp.Install(tc.agent, agentmcp.InstallOptions{Name: "example", Server: tc.server})
			require.NoError(t, err)
			editEntry(t, tc.agent, path, tc.edit)
			requireForeign(t, tc.agent, path, tc.server, "")
		})
	}
}

func TestAdoptUnrecordedLaunchWithExtraHeaders(t *testing.T) {
	for agent, config := range map[agentmcp.Agent]string{
		agentmcp.AgentClaude: `{"mcpServers":{"example":{"type":"http","url":"https://example.com","headers":{"X-User":"keep"}}}}`,
		agentmcp.AgentCodex:  "[mcp_servers.example]\nurl='https://example.com'\nhttp_headers={ X-User='keep' }\n",
	} {
		t.Run(string(agent), func(t *testing.T) {
			path := agentHome(t, agent)
			require.NoError(t, os.WriteFile(path, []byte(config), 0o600))
			server := agentmcp.Server{URL: "https://example.com"}
			_, err := agentmcp.Install(agent, agentmcp.InstallOptions{Name: "example", Server: server})
			require.NoError(t, err)
			assert.FileExists(t, sidecarPath(path))
			assert.Equal(t, "keep", readEntry(t, agent, path)[headersKey(agent)].(map[string]any)["X-User"])
		})
	}
}
