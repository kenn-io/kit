package agentsetup

import (
	"bufio"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/internal/codexapp/testserver"
	"go.kenn.io/kit/internal/systempath"
)

func TestMain(m *testing.M) {
	if os.Getenv("SETUP_HELPER") != "" {
		if path := os.Getenv("SETUP_LAUNCHES"); path != "" {
			f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
			if err != nil {
				os.Exit(1)
			}
			_, _ = f.WriteString("x")
			_ = f.Close()
		}
		os.Exit(runHelper())
	}
	systempath.ReadOverride = func() (string, error) { return "", nil }
	os.Exit(m.Run())
}

func runHelper() int {
	if len(os.Args) == 5 && os.Args[1] == "mcp" && os.Args[2] == "get" && os.Args[3] == "--" && os.Args[4] == "example" {
		fmt.Print("Scope: User config\nStatus: Connected\n")
		return 0
	}
	input := bufio.NewScanner(os.Stdin)
	if delay, err := time.ParseDuration(os.Getenv("SETUP_START_DELAY")); err == nil {
		time.Sleep(delay) //nolint:kennlint // sleeptest: simulate a slow Codex startup
	}
	if testserver.Handshake(input, os.Stdout) != nil {
		return 2
	}
	for {
		request, err := testserver.Read(input)
		if errors.Is(err, io.EOF) {
			return 0
		}
		if err != nil {
			return 3
		}
		switch request.Method {
		case "config/read":
			// Model a workspace override that disables Codex hooks outside the selected workspace.
			cwd, _ := os.Getwd()
			workspace := os.Getenv("SETUP_HOOKS_ENABLED_WORKSPACE")
			enabled := workspace == "" || workspace == cwd
			fmt.Printf("{\"id\":%d,\"result\":{\"config\":{\"features\":{\"hooks\":%t}}}}\n", request.ID, enabled)
		case "hooks/list":
			if marker := os.Getenv("SETUP_CONSENT_MARKER"); marker != "" {
				var hooks []any
				cwd, _ := os.Getwd()
				workspace := os.Getenv("SETUP_HOOKS_ENABLED_WORKSPACE")
				if _, err := os.Stat(marker); err == nil && (workspace == "" || workspace == cwd) {
					path := filepath.Join(os.Getenv("CODEX_HOME"), "hooks.json")
					var config struct {
						Hooks struct {
							Stop []struct {
								Hooks []struct {
									Command string `json:"command"`
								} `json:"hooks"`
							} `json:"Stop"`
						} `json:"hooks"`
					}
					data, _ := os.ReadFile(path)
					_ = json.Unmarshal(data, &config)
					for i, group := range config.Hooks.Stop {
						if len(group.Hooks) > 0 {
							hooks = append(hooks, map[string]any{"source": "user", "sourcePath": path, "key": fmt.Sprintf("%s:stop:%d:0", path, i), "eventName": "Stop", "command": group.Hooks[0].Command, "currentHash": "new", "trustStatus": "untrusted", "enabled": true})
						}
					}
				}
				data, _ := json.Marshal(map[string]any{"data": []any{map[string]any{"hooks": hooks, "errors": []any{}}}})
				fmt.Printf("{\"id\":%d,\"result\":%s}\n", request.ID, data)
				continue
			}
			path := filepath.Join(os.Getenv("CODEX_HOME"), "hooks.json")
			trust := os.Getenv("SETUP_TRUST")
			if trust == "" {
				trust = "untrusted"
			}
			var hooks []any
			for _, event := range []string{"stop", "sessionstart", "sessionend"} {
				hooks = append(hooks, map[string]any{"source": "user", "sourcePath": path, "key": path + ":" + event + ":0:0", "trustStatus": trust, "enabled": true})
			}
			data, _ := json.Marshal(map[string]any{"data": []any{map[string]any{"hooks": hooks, "errors": []any{}}}})
			fmt.Printf("{\"id\":%d,\"result\":%s}\n", request.ID, string(data))
		case "config/batchWrite":
			if path := os.Getenv("SETUP_TRUST_WRITE_LOG"); path != "" {
				data, _ := json.Marshal(request.Params)
				_ = os.WriteFile(path, data, 0o600)
			}
			if os.Getenv("SETUP_TRUST_WRITE_SUCCESS") == "1" {
				fmt.Printf("{\"id\":%d,\"result\":{}}\n", request.ID)
			} else {
				fmt.Printf("{\"id\":%d,\"error\":{\"code\":-1,\"message\":\"write failed\"}}\n", request.ID)
			}
		case "thread/start":
			fmt.Printf("{\"id\":%d,\"result\":{\"thread\":{\"id\":\"thread-1\"}}}\n", request.ID)
		case "mcpServerStatus/list":
			fmt.Printf("{\"id\":%d,\"result\":%s}\n", request.ID, `{"data":[{"name":"example","tools":{},"toolsError":null}]}`)
		default:
			return 4
		}
	}
}

func TestTextCellStripsTerminalEscapes(t *testing.T) {
	got := textCell("ok\x1b[31mred\x1b[0m\x1b]0;title\a\tline2\nline3")
	assert.Equal(t, "okred line2 line3", got)
	assert.NotContains(t, got, "\x1b")

	// Unterminated OSC must stop at newline and must not swallow NextStep.
	var report strings.Builder
	err := (Report{Rows: []Row{{
		AgentName: "Claude",
		Piece:     "mcp",
		State:     StateFailed,
		Reason:    "bad\x1b]0;unterminated\nsecond line",
		NextStep:  "run app repair",
	}}}).WriteText(&report, "")
	require.NoError(t, err)
	assert.Contains(t, report.String(), "bad second line: run app repair")
	assert.NotContains(t, report.String(), "\x1b")
}
