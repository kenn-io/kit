package agentmcp_test

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tailscale/hujson"

	"go.kenn.io/kit/agentmcp"
)

func TestDocumentCommentsSurviveRegistration(t *testing.T) {
	for _, tt := range []struct {
		name     string
		agent    agentmcp.Agent
		original string
		comments []string
	}{
		{"toml sections", agentmcp.AgentCodex, `# user preferences
model   =    'example-model' # model note

# service description
[mcp_servers.example] # section note
command = "old" # command note
args = [
  "serve", # argument note
  # final argument note
]
[mcp_servers.example.env] # env note
MODE = "test" # variable note

# another service
[mcp_servers.other]
command = 'other' # other note
`, []string{"# user preferences", "model   =    'example-model' # model note", "# service description", "# section note", "# command note", "# argument note", "# final argument note", "# env note", "# variable note", "# another service", "# other note"}},
		{"toml inline", agentmcp.AgentCodex, `# user preferences
model = 'example-model'
mcp_servers = { example = { command = "old", args = [
  "serve", # nested argument note
] }, other = { command = 'other' } } # inline note
`, []string{"# user preferences", "# nested argument note", "# inline note"}},
		{"toml dotted", agentmcp.AgentCodex, `# user preferences
model = 'example-model'
mcp_servers.example.command = "old" # dotted command note
mcp_servers.example.env.MODE = "test" # dotted env note
mcp_servers.other.command = 'other' # other note
`, []string{"# user preferences", "# dotted command note", "# dotted env note", "# other note"}},
		{"toml parent", agentmcp.AgentCodex, `# user preferences
model = 'example-model'
[mcp_servers] # parent note
example = { command = "old", args = [
  "serve", # nested argument note
] } # inline note
other = { command = 'other' }
`, []string{"# user preferences", "# parent note", "# nested argument note", "# inline note"}},
		{"yaml", agentmcp.AgentHermes, `# user preferences
model: 'example-model' # model note
defaults: &defaults
  message: |-
    this # is literal text
copy: *defaults # alias note
mcp_servers:
  # service description
  example:
    command: old # command note
    args:
      - serve # argument note
    env:
      MODE: test # variable note
  # another service
  other:
    command: 'other' # other note
# final note
`, []string{"# user preferences", "# model note", "# alias note", "# service description", "# command note", "# argument note", "# variable note", "# another service", "# other note", "# final note"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config")
			require.NoError(t, os.WriteFile(path, []byte(tt.original), 0o600))
			before := decodeConfig(t, tt.agent, []byte(tt.original))
			opts := agentmcp.InstallOptions{ConfigPath: path, Name: "example", ReplaceForeign: true, Server: agentmcp.Server{URL: "https://example.com/mcp", Headers: map[string]string{"Authorization": "Bearer example"}}}
			result, err := agentmcp.Install(tt.agent, opts)
			require.NoError(t, err)
			for _, comment := range tt.comments {
				assert.Contains(t, string(result.Data), comment)
			}
			after := decodeConfig(t, tt.agent, result.Data)
			assert.Equal(t, before["model"], after["model"])
			assert.Contains(t, string(result.Data), "'example-model'")
			servers, ok := after["mcp_servers"].(map[string]any)
			require.True(t, ok)
			assert.Equal(t, map[string]any{"command": "other"}, servers["other"])
			headerKey := "headers"
			if tt.agent == agentmcp.AgentCodex {
				headerKey = "http_headers"
			}
			assert.Equal(t, map[string]any{"url": "https://example.com/mcp", headerKey: map[string]any{"Authorization": "Bearer example"}}, servers["example"])
			if tt.agent == agentmcp.AgentHermes {
				assert.Equal(t, before["defaults"], after["defaults"])
				assert.Equal(t, before["copy"], after["copy"])
				assert.Contains(t, string(result.Data), "&defaults")
				assert.Contains(t, string(result.Data), "*defaults")
				assert.Contains(t, string(result.Data), "|-")
			}
			second, err := agentmcp.Install(tt.agent, opts)
			require.NoError(t, err)
			assert.False(t, second.Changed)
			assert.Equal(t, result.Data, second.Data)
		})
	}
}

func TestJSONCReplacementKeepsFieldComments(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	original := []byte(`{
  "mcpServers": {
    // server note
    "example": {
      "command": "old", // command note
      "args": [
        "serve" // argument note
      ],
      "env": { /* env note */ "MODE": "test" }
      // final field note
    }
  }
}`)
	require.NoError(t, os.WriteFile(path, original, 0o600))
	opts := agentmcp.InstallOptions{ConfigPath: path, Name: "example", ReplaceForeign: true, Server: agentmcp.Server{URL: "https://example.com/mcp"}}
	result, err := agentmcp.Install(agentmcp.AgentGemini, opts)
	require.NoError(t, err)
	for _, comment := range []string{"// server note", "// command note", "// argument note", "/* env note */", "// final field note"} {
		assert.Contains(t, string(result.Data), comment)
		assert.Equal(t, 1, bytes.Count(result.Data, []byte(comment)))
	}
	parsed, err := hujson.Parse(bytes.Clone(result.Data))
	require.NoError(t, err)
	parsed.Standardize()
	doc := decodeConfig(t, agentmcp.AgentGemini, parsed.Pack())
	assert.Equal(t, map[string]any{"mcpServers": map[string]any{"example": map[string]any{"httpUrl": "https://example.com/mcp"}}}, doc)
	second, err := agentmcp.Install(agentmcp.AgentGemini, opts)
	require.NoError(t, err)
	assert.False(t, second.Changed)
	assert.Equal(t, result.Data, second.Data)
}

func TestCommentsOnlyDocument(t *testing.T) {
	for _, agent := range []agentmcp.Agent{agentmcp.AgentCodex, agentmcp.AgentHermes} {
		t.Run(string(agent), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config")
			require.NoError(t, os.WriteFile(path, []byte("# keep this configuration note"), 0o600))
			result, err := agentmcp.Install(agent, agentmcp.InstallOptions{ConfigPath: path, Name: "example", Server: agentmcp.Server{Command: "example"}})
			require.NoError(t, err)
			assert.Contains(t, string(result.Data), "# keep this configuration note")
			assert.Equal(t, map[string]any{"mcp_servers": map[string]any{"example": map[string]any{"command": "example"}}}, decodeConfig(t, agent, result.Data))
		})
	}
}

func TestEmptyServersSection(t *testing.T) {
	for _, tt := range []struct {
		agent agentmcp.Agent
		data  string
		keeps string
	}{
		{agentmcp.AgentClaude, `{"theme":"dark","mcpServers":null}`, `"theme"`},
		{agentmcp.AgentHermes, "mcp_servers:\n  # kata:\n  #   command: kata\nmodel: example\n", "#   command: kata"},
		{agentmcp.AgentHermes, "mcp_servers: &servers null # disabled\nold: *servers\n", "# disabled"},
		{agentmcp.AgentCodex, "\ufeffmodel = \"example\"\n", "\ufeffmodel"},
	} {
		t.Run(string(tt.agent)+tt.keeps, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config")
			require.NoError(t, os.WriteFile(path, []byte(tt.data), 0o600))
			for _, changed := range []bool{true, false} {
				result, err := agentmcp.Install(tt.agent, agentmcp.InstallOptions{ConfigPath: path, Name: "example", Server: agentmcp.Server{Command: "example"}})
				require.NoError(t, err)
				assert.Equal(t, changed, result.Changed)
				assert.Contains(t, string(result.Data), tt.keeps)
			}
		})
	}
}

func TestYAMLInheritedServers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	original := []byte(`defaults: &defaults
  # inherited service note
  mcp_servers:
    other:
      command: other
<<: *defaults
`)
	require.NoError(t, os.WriteFile(path, original, 0o600))
	result, err := agentmcp.Install(agentmcp.AgentHermes, agentmcp.InstallOptions{ConfigPath: path, Name: "example", Server: agentmcp.Server{Command: "example"}})
	require.NoError(t, err)
	before := decodeConfig(t, agentmcp.AgentHermes, original)
	after := decodeConfig(t, agentmcp.AgentHermes, result.Data)
	assert.Equal(t, before["defaults"], after["defaults"])
	assert.Equal(t, map[string]any{"example": map[string]any{"command": "example"}, "other": map[string]any{"command": "other"}}, after["mcp_servers"])
	assert.Contains(t, string(result.Data), "# inherited service note")
}

func TestCodexUpdateKeepsLocalTimes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	opts := agentmcp.InstallOptions{ConfigPath: path, Name: "example", Server: agentmcp.Server{Command: "old"}}
	_, err := agentmcp.Install(agentmcp.AgentCodex, opts)
	require.NoError(t, err)
	const header = "\ufeff[mcp_servers.example]\n"
	const settings = "since = 1979-05-27 # keep\nat=07:32:00\nlocal=1979-05-27T07:32:00\n"
	require.NoError(t, os.WriteFile(path, []byte(header+"command='old'\n"+settings), 0o600))
	opts.Server.Command = "new"
	result, err := agentmcp.Install(agentmcp.AgentCodex, opts)
	require.NoError(t, err)
	assert.Equal(t, header+"command='new'\n"+settings, string(result.Data))
}

func TestBadCodexConfigNamesLine(t *testing.T) {
	for _, input := range []string{"a=1\nb=2\nc=\n", "a=1\nb=2\na=3\n"} {
		path := filepath.Join(t.TempDir(), "config.toml")
		require.NoError(t, os.WriteFile(path, []byte(input), 0o600))
		_, err := agentmcp.Install(agentmcp.AgentCodex, agentmcp.InstallOptions{ConfigPath: path, Name: "example", Server: agentmcp.Server{Command: "example"}})
		require.ErrorContains(t, err, "line 3")
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, input, string(data))
	}
}

func TestHermesYAMLPreservesEmojiAndFlowValues(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	original := []byte("hype: \"ship it 🔥 🚀\"\nflags: {draft}\nq: [1:30, off]\n")
	require.NoError(t, os.WriteFile(path, original, 0o600))

	result, err := agentmcp.Install(agentmcp.AgentHermes, agentmcp.InstallOptions{
		ConfigPath: path,
		Name:       "example",
		Server:     agentmcp.Server{Command: "example"},
	})
	require.NoError(t, err)
	text := string(result.Data)
	assert.Contains(t, text, "hype: \"ship it 🔥 🚀\"\n")
	assert.NotContains(t, text, `\U0001F525`)
	assert.NotContains(t, text, `\U0001F680`)
	assert.Contains(t, text, "flags: {draft: null}\n")
	assert.Contains(t, text, "q: [1:30, off]\n")

	decoded := decodeConfig(t, agentmcp.AgentHermes, result.Data)
	flags, ok := decoded["flags"].(map[string]any)
	require.True(t, ok)
	assert.Nil(t, flags["draft"])
}

func TestHermesYAMLRefusesReplacingAliasedServer(t *testing.T) {
	for _, tc := range []struct {
		name string
		yaml string
	}{
		{
			name: "sibling server alias",
			yaml: "mcp_servers:\n  kata: &k\n    command: old\n  other: *k\n",
		},
		{
			name: "nested anchor alias",
			yaml: "mcp_servers:\n  kata:\n    command: old\n    env: &e\n      MODE: test\n  other:\n    command: other\n    env: *e\n",
		},
		{
			name: "merge key alias",
			yaml: "mcp_servers:\n  kata: &k\n    command: old\n  other:\n    <<: *k\n    args: [\"--extra\"]\n",
		},
		{
			name: "top-level alias outside mcp_servers",
			yaml: "mcp_servers:\n  kata: &k\n    command: old\nbackup: *k\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			require.NoError(t, os.WriteFile(path, []byte(tc.yaml), 0o600))

			_, err := agentmcp.Install(agentmcp.AgentHermes, agentmcp.InstallOptions{
				ConfigPath:     path,
				Name:           "kata",
				ReplaceForeign: true,
				Server:         agentmcp.Server{Command: "new"},
			})
			require.ErrorContains(t, err, "YAML alias")

			onDisk, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, tc.yaml, string(onDisk))
		})
	}

	t.Run("unreferenced anchor and alias target still work", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.yaml")
		original := "defaults: &shared\n  command: shared\nmcp_servers:\n  kata: *shared\n  other: *shared\n  unused: &u\n    command: old\n"
		require.NoError(t, os.WriteFile(path, []byte(original), 0o600))

		res, err := agentmcp.Install(agentmcp.AgentHermes, agentmcp.InstallOptions{
			ConfigPath:     path,
			Name:           "kata",
			ReplaceForeign: true,
			Server:         agentmcp.Server{Command: "new"},
		})
		require.NoError(t, err)
		decoded := decodeConfig(t, agentmcp.AgentHermes, res.Data)
		servers := decoded["mcp_servers"].(map[string]any)
		assert.Equal(t, map[string]any{"command": "new"}, servers["kata"])
		assert.Equal(t, map[string]any{"command": "shared"}, servers["other"])
	})
}
