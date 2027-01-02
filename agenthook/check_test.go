package agenthook

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gittest "go.kenn.io/kit/git/test"
	"go.kenn.io/kit/internal/codexapp"
	"go.kenn.io/kit/internal/codexapp/testserver"
	"go.kenn.io/kit/internal/systempath"
)

func TestMain(m *testing.M) {
	if mode := os.Getenv("KIT_HOOK_CHECK_HELPER"); mode != "" {
		os.Exit(runHookCheckHelper(mode))
	}
	os.Exit(m.Run())
}

// Native read replies use literal frames independent of the checker's types.
func runHookCheckHelper(mode string) int {
	input := bufio.NewScanner(os.Stdin)
	if record := os.Getenv("KIT_HOOK_CHECK_LAUNCHES"); record != "" {
		f, err := os.OpenFile(record, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return 14
		}
		info, err := f.Stat()
		if err != nil {
			return 15
		}
		_, _ = f.WriteString("x")
		_ = f.Close()
		if mode == "different-failures" {
			if info.Size() == 0 {
				mode = "initialize-eof"
			} else {
				mode = "config-eof"
			}
		}
		if firstMode, ok := strings.CutPrefix(mode, "first-"); ok {
			if info.Size() > 0 {
				mode = "normal"
			} else {
				mode = firstMode
			}
		}
	}
	// Startup and every workspace RPC must use the exact requested workspace.
	cwd, _ := os.Getwd()
	if want := os.Getenv("KIT_HOOK_CHECK_CWD"); want != "" && cwd != want {
		return 16
	}
	if mode == "initialize-eof" {
		_, _ = testserver.Read(input)
		return 0
	}
	if mode == "delayed-init" {
		time.Sleep(3 * time.Second) //nolint:kennlint // sleeptest: simulate a slow subprocess startup
	}
	if err := testserver.Handshake(input, os.Stdout); err != nil {
		return 6
	}
	for {
		request, err := testserver.Read(input)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return 9
		}
		if mode == "truncated" {
			fmt.Printf(`{"id":%d,"result":`, request.ID)
			return 0
		}
		if mode == "discovery-no-result" && request.Method == "hooks/list" {
			fmt.Printf("{\"id\":%d}\n", request.ID)
			continue
		}
		if mode == "cancel-eof" {
			_ = os.Stdout.Close()
			return waitHookCleanup(input)
		}
		if mode == "rpc-error" || mode == "error-cleanup" {
			fmt.Printf("{\"id\":%d,\"error\":{\"message\":\"native failure\"}}\n", request.ID)
			if mode == "error-cleanup" {
				return waitHookCleanup(input)
			}
			continue
		}
		if mode == "malformed" {
			fmt.Printf("{\"id\":%d,\"result\":}\n", request.ID)
			return 0
		}
		if (mode == "config-eof" && request.Method == "config/read") || (mode == "discovery-eof" && request.Method == "hooks/list") {
			return 0
		}
		if mode == "rpc-timeout" || (mode == "discovery-timeout" && request.Method == "hooks/list") {
			if event := os.Getenv("KIT_HOOK_CHECK_EVENT"); event != "" {
				if err := os.WriteFile(event, []byte("blocked"), 0o600); err != nil {
					return 10
				}
			}
			input.Scan()
			return 0
		}
		switch request.Method {
		case "config/read":
			if mode == "delayed-init" {
				time.Sleep(1200 * time.Millisecond) //nolint:kennlint // sleeptest: simulate a slow subprocess response
			}
			if request.Params["includeLayers"] != false || request.Params["cwd"] != cwd {
				return 11
			}
			feature := `"hooks":true`
			if mode == "feature-disabled" {
				feature = `"hooks":false`
			}
			if mode == "feature-default" {
				feature = ""
			}
			if mode == "feature-table" {
				feature = `"hooks":true,"context_management":{"experimental_mode":false}`
			}
			fmt.Printf("{\"id\":%d,\"result\":{\"config\":{\"features\":{%s}}}}\n", request.ID, feature)
		case "hooks/list":
			args, _ := request.Params["cwds"].([]any)
			if len(args) != 1 || args[0] != cwd {
				return 12
			}
			response := strings.ReplaceAll(os.Getenv("KIT_HOOK_CHECK_REPLY"), "CWD", cwd)
			// Paths need JSON quoting on Windows.
			if runtime.GOOS == "windows" {
				response = strings.ReplaceAll(os.Getenv("KIT_HOOK_CHECK_REPLY"), "CWD", strings.ReplaceAll(cwd, `\`, `\\`))
			}
			fmt.Printf("{\"id\":%d,\"result\":%s}\n", request.ID, response)
			if mode == "success-cleanup" {
				return waitHookCleanup(input)
			}
		default:
			return 13
		}
	}

	return 0
}

func waitHookCleanup(input *bufio.Scanner) int {
	input.Scan()
	if err := testserver.WaitForInterrupt(os.Getenv("KIT_HOOK_CHECK_EVENT")); err != nil {
		return 10
	}
	return 0
}

// deadlineContext reports context.DeadlineExceeded when manually expired so
// timeout tests can wait until a helper blocks in the target RPC before
// tripping the caller's deadline.
type deadlineContext struct {
	parent context.Context
	done   chan struct{}
	once   sync.Once
	err    atomic.Pointer[error]
}

func withManualDeadline(parent context.Context) (*deadlineContext, func()) {
	dc := &deadlineContext{
		parent: parent,
		done:   make(chan struct{}),
	}
	stop := context.AfterFunc(parent, func() {
		dc.finish(parent.Err())
	})
	expire := func() {
		stop()
		dc.finish(context.DeadlineExceeded)
	}
	return dc, expire
}

func (c *deadlineContext) finish(err error) {
	c.once.Do(func() {
		c.err.Store(&err)
		close(c.done)
	})
}

func (c *deadlineContext) Deadline() (time.Time, bool) { return c.parent.Deadline() }
func (c *deadlineContext) Done() <-chan struct{}       { return c.done }
func (c *deadlineContext) Err() error {
	if p := c.err.Load(); p != nil {
		return *p
	}
	return nil
}
func (c *deadlineContext) Value(key any) any { return c.parent.Value(key) }

func setCodexTimeout(t *testing.T, attempt, timeout time.Duration) {
	t.Helper()
	previous := codexCheckTimeout
	previousAttempt := codexAttemptLimit
	codexCheckTimeout = timeout
	codexAttemptLimit = attempt
	t.Cleanup(func() { codexCheckTimeout, codexAttemptLimit = previous, previousAttempt })
}

func TestCodexTimingBudget(t *testing.T) {
	assert.GreaterOrEqual(t, codexCheckTimeout, 21*time.Second)
	assert.Less(t, codexCheckTimeout, 30*time.Second)
	assert.GreaterOrEqual(t, codexAttemptLimit, 22*time.Second)
	assert.Less(t, codexAttemptLimit, codexCheckTimeout)
}

func serveInProcessCodex(in io.Reader, out io.Writer, cwd, mode, reply string) {
	input := bufio.NewScanner(in)
	if err := testserver.HandshakeStream(input, out); err != nil {
		return
	}
	for {
		request, err := testserver.Read(input)
		if err != nil {
			return
		}
		if mode == "rpc-timeout" {
			input.Scan()
			return
		}
		switch request.Method {
		case "config/read":
			if request.Params["includeLayers"] != false || request.Params["cwd"] != cwd {
				return
			}
			_, _ = fmt.Fprintf(out, "{\"id\":%d,\"result\":{\"config\":{\"features\":{\"hooks\":true}}}}\n", request.ID)
		case "hooks/list":
			args, _ := request.Params["cwds"].([]any)
			if len(args) != 1 || args[0] != cwd {
				return
			}
			response := strings.ReplaceAll(reply, "CWD", cwd)
			if runtime.GOOS == "windows" {
				response = strings.ReplaceAll(reply, "CWD", strings.ReplaceAll(cwd, `\`, `\\`))
			}
			_, _ = fmt.Fprintf(out, "{\"id\":%d,\"result\":%s}\n", request.ID, response)
		default:
			return
		}
	}
}

func TestCheckCodexNativeStates(t *testing.T) {
	read := systempath.ReadOverride
	systempath.ReadOverride = func() (string, error) { return "", nil }
	t.Cleanup(func() { systempath.ReadOverride = read })
	executable := testserver.InstallExecutable(t, "codex")
	for _, tc := range []struct {
		name, mode, trust, extra string
		want                     CheckState
		reason, nextStep         string
		launches                 int
		cancelDuringCleanup      bool
		expireDuringRPC          bool
	}{
		{"discovery missing result", "discovery-no-result", "", "", CheckUnknown, "", "hooks in Codex", 1, false, false},
		{"custom cause during cleanup", "cancel-eof", "", "", CheckUnknown, "context canceled", "", 1, true, false},
		{"native error during cleanup", "error-cleanup", "", "", CheckUnknown, "native failure", "", 1, true, false},
		{"success during cleanup", "success-cleanup", "trusted", "", CheckOK, "", "", 1, true, false},
		{"retry initialization", "first-initialize-eof", "trusted", "", CheckOK, "", "", 2, false, false},
		{"retry config", "first-config-eof", "trusted", "", CheckOK, "", "", 2, false, false},
		{"retry truncated reply", "first-truncated", "trusted", "", CheckOK, "", "", 2, false, false},
		{"last failure step", "different-failures", "", "", CheckUnknown, "EOF", "Codex config", 2, false, false},
		{"retry discovery", "first-discovery-eof", "trusted", "", CheckOK, "", "", 2, false, false},
		{"retry first timeout", "first-rpc-timeout", "trusted", "", CheckOK, "", "", 2, false, false},
		{"delayed initialization", "first-delayed-init", "trusted", "", CheckOK, "", "", 1, false, false},
		{"retry deadline", "rpc-timeout", "", "", CheckUnknown, "context deadline exceeded", "Codex config", 2, false, false},
		{"native error is terminal", "rpc-error", "", "", CheckUnknown, "native failure", "", 1, false, false},
		{"malformed response is terminal", "malformed", "", "", CheckUnknown, "", "", 1, false, false},
		{"new hooks require review", "normal", "untrusted", "", CheckUntrusted, "", "", 1, false, false},
		{"default hooks feature", "feature-default", "untrusted", "", CheckUntrusted, "", "", 1, false, false},
		{"table-valued feature", "feature-table", "trusted", "", CheckOK, "", "", 1, false, false},
		{"reviewed", "normal", "trusted", "", CheckOK, "", "", 1, false, false},
		{"native source capitalization", "source-case", "trusted", "", CheckOK, "", "", 1, false, false},
		{"managed", "normal", "managed", "", CheckOK, "", "", 1, false, false},
		{"other applications and source files", "mixed", "trusted", "", CheckOK, "", "", 1, false, false},
		{"symlinked native source", "symlink", "untrusted", "", CheckUntrusted, "", "", 1, false, false},
		{"wrong native identity", "wrong-index", "trusted", "", CheckUnknown, "didn't list all", "", 1, false, false},
		{"partial discovery", "partial", "trusted", "", CheckUnknown, "didn't list all", "", 1, false, false},
		{"modified before outdated", "normal", "modified", ",\"async\":true", CheckModified, "", "", 1, false, false},
		{"reviewed but outdated", "normal", "trusted", ",\"async\":true", CheckOutdated, "", "", 1, false, false},
		{"outdated before untrusted", "normal", "untrusted", ",\"async\":true", CheckOutdated, "", "", 1, false, false},
		{"disabled handler", "disabled", "untrusted", "", CheckDisabled, "", "", 1, false, false},
		{"disabled feature before empty discovery", "feature-disabled", "", "", CheckDisabled, "", "", 1, false, false},
		{"unknown trust", "normal", "future", "", CheckUnknown, "unknown hook trust state", "", 1, false, false},
		{"discovery error", "discovery-error", "trusted", "", CheckUnknown, "invalid hooks", "", 1, false, false},
		{"missing discovery data", "missing-data", "", "", CheckUnknown, "didn't report hooks for this folder", "", 1, false, false},
		{"initialization EOF", "initialize-eof", "", "", CheckUnknown, "EOF", "", 2, false, false},
		{"config timeout", "rpc-timeout", "", "", CheckUnknown, "context deadline exceeded", "Codex config", 1, false, true},
		{"discovery timeout", "discovery-timeout", "", "", CheckUnknown, "context deadline exceeded", "hooks in Codex", 1, false, true},
		{"missing CLI on PATH", "missing-cli", "", "", CheckUnknown, "codex", "", 0, false, false},
		{"Windows command override", "windows-command", "trusted", "", CheckOK, "", "", 1, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "delayed initialization" {
				setCodexTimeout(t, 8*time.Second, 14*time.Second)
			}
			if tc.mode == "windows-command" && runtime.GOOS != "windows" {
				t.Skip("CommandWindows is selected on Windows")
			}
			dir := t.TempDir()
			t.Setenv("CODEX_HOME", dir)
			if tc.mode == "symlink" {
				link := filepath.Join(t.TempDir(), "linked-home")
				if err := os.Symlink(dir, link); err != nil {
					if runtime.GOOS == "windows" {
						t.Skip("symlink creation needs privileges")
					}
					require.NoError(t, err)
				}
				t.Setenv("CODEX_HOME", link)
			}
			commands, err := BuildCommand(executable, "example-marker")
			require.NoError(t, err)
			opts := InstallOptions{Command: commands.POSIX, Marker: "example-marker", Hooks: []Hook{{Event: EventStop}}}
			extra := tc.extra
			if tc.mode == "windows-command" {
				literal := filepath.Join(dir, "example (stable).exe")
				require.NoError(t, os.WriteFile(literal, []byte("not a program"), 0o700))
				command, err := BuildCommand(literal, "example-marker")
				require.NoError(t, err)
				opts.Command = "example-missing-hook-executable example-marker"
				opts.CommandPowerShell = command.PowerShell
				encoded, err := json.Marshal(opts.CommandPowerShell)
				require.NoError(t, err)
				extra += `,"commandWindows":` + string(encoded)
			}
			commandJSON, err := json.Marshal(opts.Command)
			require.NoError(t, err)
			config := fmt.Sprintf(`{"hooks":{"Stop":[{"hooks":[{"type":"command","command":%s%s}]}]}}`, commandJSON, extra)
			if tc.mode == "partial" {
				config = fmt.Sprintf(`{"hooks":{"Stop":[{"hooks":[{"type":"command","command":%s}]},{"hooks":[{"type":"command","command":%s}]}]}}`, commandJSON, commandJSON)
			}
			if tc.mode == "mixed" {
				config = fmt.Sprintf(`{"hooks":{"Stop":[{"hooks":[{"type":"command","command":%s}]},{"hooks":[{"type":"command","command":"other-app-hook"}]}]}}`, commandJSON)
			}
			path := filepath.Join(dir, "hooks.json")
			require.NoError(t, os.WriteFile(path, []byte(config), 0o600))
			enabled := `,"enabled":true`
			if tc.mode == "disabled" {
				enabled = `,"enabled":false`
			}
			source := path
			if tc.mode == "source-case" {
				alternate := filepath.Join(dir, "HOOKS.json")
				originalInfo, err := os.Stat(path)
				require.NoError(t, err)
				alternateInfo, err := os.Stat(alternate)
				if os.IsNotExist(err) {
					t.Skip("filesystem treats capitalization as distinct")
				}
				require.NoError(t, err)
				require.True(t, os.SameFile(originalInfo, alternateInfo))
				source = alternate
			}
			pathJSON, err := json.Marshal(source)
			require.NoError(t, err)
			keyJSON, err := json.Marshal(source + ":stop:0:0")
			require.NoError(t, err)
			reply := fmt.Sprintf(`{"data":[{"cwd":"CWD","hooks":[{"source":"user","sourcePath":%s,"key":%s,"trustStatus":%q%s}],"errors":[]}]}`, pathJSON, keyJSON, tc.trust, enabled)
			if tc.mode == "mixed" {
				inlinePath := filepath.Join(dir, "config.toml")
				foreign, err := json.Marshal([]map[string]any{
					{"source": "project", "sourcePath": path, "key": path + ":stop:0:0", "enabled": true, "trustStatus": "untrusted"},
					{"source": "user", "sourcePath": path, "key": path + ":stop:1:0", "enabled": true, "trustStatus": "untrusted"},
					{"source": "user", "sourcePath": inlinePath, "key": inlinePath + ":stop:0:0", "enabled": true, "trustStatus": "untrusted"},
				})
				require.NoError(t, err)
				reply = strings.Replace(reply, `"hooks":[`, `"hooks":[`+string(foreign[1:len(foreign)-1])+",", 1)
			}
			if tc.mode == "wrong-index" {
				reply = strings.ReplaceAll(reply, ":stop:0:0", ":stop:8:0")
			}
			if tc.mode == "discovery-error" {
				reply = `{"data":[{"cwd":"CWD","hooks":[],"errors":[{"message":"invalid hooks"}]}]}`
			}
			if tc.mode == "missing-data" {
				reply = `{}`
			}
			record := filepath.Join(dir, "launches")
			t.Setenv("KIT_HOOK_CHECK_LAUNCHES", record)
			event := filepath.Join(dir, "event")
			t.Setenv("KIT_HOOK_CHECK_EVENT", event)
			t.Setenv("KIT_HOOK_CHECK_HELPER", tc.mode)
			t.Setenv("KIT_HOOK_CHECK_REPLY", reply)
			if tc.mode == "missing-cli" {
				t.Setenv("PATH", t.TempDir())
			}
			ctx := t.Context()
			var result CheckResult
			if tc.name == "retry first timeout" || tc.name == "retry deadline" {
				// Run retry timeout budgets against an in-process app-server
				// stream under virtual time so production limits are exercised
				// without racing wall-clock stalls on CI runners.
				synctest.Test(t, func(t *testing.T) {
					start := codexStart
					defer func() { codexStart = start }()
					attempt := 0
					codexStart = func(ctx context.Context, _, cwd string, limit time.Duration) (*codexapp.Client, error) {
						attempt++
						f, err := os.OpenFile(record, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
						if err != nil {
							return nil, err
						}
						_, writeErr := f.WriteString("x")
						closeErr := f.Close()
						if err := cmp.Or(writeErr, closeErr); err != nil {
							return nil, err
						}
						mode := tc.mode
						if firstMode, ok := strings.CutPrefix(mode, "first-"); ok {
							if attempt > 1 {
								mode = "normal"
							} else {
								mode = firstMode
							}
						}
						serverIn, clientIn := io.Pipe()
						clientOut, serverOut := io.Pipe()
						done := make(chan struct{})
						go func() {
							defer close(done)
							defer serverIn.Close()
							defer serverOut.Close()
							serveInProcessCodex(serverIn, serverOut, cwd, mode, reply)
						}()
						return codexapp.StartStream(ctx, limit, clientIn, clientOut, func() { <-done })
					}
					checkCtx := t.Context()
					if tc.name == "retry deadline" {
						var cancel context.CancelFunc
						checkCtx, cancel = context.WithTimeout(checkCtx, codexCheckTimeout+10*time.Second)
						defer cancel()
					}
					started := time.Now()
					result, err = Check(checkCtx, AgentCodex, opts)
					elapsed := time.Since(started)
					if tc.name == "retry deadline" {
						require.NoError(t, checkCtx.Err())
						assert.Equal(t, codexCheckTimeout, elapsed)
					} else {
						assert.GreaterOrEqual(t, elapsed, codexAttemptLimit)
						assert.Less(t, elapsed, codexCheckTimeout)
					}
				})
			} else if tc.cancelDuringCleanup {
				var cancel context.CancelCauseFunc
				ctx, cancel = context.WithCancelCause(ctx)
				defer cancel(nil)
				finished := make(chan struct{})
				go func() {
					result, err = Check(ctx, AgentCodex, opts)
					close(finished)
				}()
				require.Eventually(t, func() bool { _, err := os.Stat(event); return err == nil }, 30*time.Second, 10*time.Millisecond)
				select {
				case <-finished:
					require.FailNow(t, "check returned before cancellation")
				default:
				}
				cancel(errors.New("caller stopped"))
				select {
				case <-finished:
				case <-time.After(30 * time.Second):
					require.FailNow(t, "cancellation must finish the check")
				}
			} else if tc.expireDuringRPC {
				var expire func()
				ctx, expire = withManualDeadline(ctx)
				finished := make(chan struct{})
				var checkResult CheckResult
				var checkErr error
				go func() {
					checkResult, checkErr = Check(ctx, AgentCodex, opts)
					close(finished)
				}()
				defer func() {
					expire()
					<-finished
				}()
				require.Eventually(t, func() bool { _, err := os.Stat(event); return err == nil }, 30*time.Second, 10*time.Millisecond)
				select {
				case <-finished:
					require.FailNow(t, "check returned before deadline")
				default:
				}
				expire()
				select {
				case <-finished:
				case <-time.After(15 * time.Second):
					require.FailNow(t, "the caller deadline must bound the native check")
				}
				result, err = checkResult, checkErr
				require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded, "the caller deadline must bound the native check")
			} else {
				result, err = Check(ctx, AgentCodex, opts)
			}
			require.NoError(t, err)
			if tc.launches > 0 {
				launches, err := os.ReadFile(record)
				require.NoError(t, err)
				assert.Len(t, launches, tc.launches)
			}
			if tc.nextStep != "" {
				assert.Contains(t, result.NextStep, tc.nextStep)
			}
			assert.Equal(t, tc.want, result.State, result.Reason)
			if tc.reason != "" {
				assert.Contains(t, result.Reason, tc.reason)
			}
			if tc.mode == "initialize-eof" {
				assert.Contains(t, result.NextStep, "app-server startup")
			}
			if tc.mode == "missing-cli" {
				assert.Equal(t, "Check the Codex executable path or PATH", result.NextStep)
			}
			if tc.want == CheckOK {
				assert.Contains(t, result.Reason, "this process can find their command")
			}
			count := 1
			if tc.mode == "partial" {
				count = 2
			}
			assert.Equal(t, count, result.HookCount)
			if tc.want != CheckOK {
				assert.NotEmpty(t, result.Reason)
				assert.NotEmpty(t, result.NextStep)
			}
		})
	}
}

func TestCheckAgyWorkspaceHooks(t *testing.T) {
	const marker = "example-marker"
	executable, err := os.Executable()
	require.NoError(t, err)
	commands, err := BuildCommand(executable, marker)
	require.NoError(t, err)
	command, err := json.Marshal(commands.Native)
	require.NoError(t, err)
	const group = `"example-marker":{%s"PreToolUse":[{"matcher":%q,"hooks":[{"type":"command","command":%s}]}]}`
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for _, tc := range []struct {
		name, config string
		// preinstall records the old "*" matcher through an earlier install.
		preinstall bool
		want       CheckState
		count      int
	}{
		{"ready", `{"foreign":{"Stop":[]},` + fmt.Sprintf(group, "", "run_command", command) + `}`, false, CheckOK, 1},
		{"disabled", `{` + fmt.Sprintf(group, `"enabled":false,`, "run_command", command) + `}`, false, CheckDisabled, 1},
		{"outdated matcher", ``, true, CheckOutdated, 1},
		{"missing", ``, false, CheckMissing, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workspace := t.TempDir()
			path := filepath.Join(workspace, ".agents", "hooks.json")
			if tc.config != "" {
				require.NoError(t, os.Mkdir(filepath.Dir(path), 0o700))
				require.NoError(t, os.WriteFile(path, []byte(tc.config), 0o600))
			}
			if tc.preinstall {
				_, err := Install(AgentAgy, InstallOptions{ConfigPath: path, Command: commands.Native, Marker: marker, Hooks: []Hook{{Event: EventPreToolUse}}})
				require.NoError(t, err)
			}
			result, err := Check(t.Context(), AgentAgy, InstallOptions{
				WorkspaceDir: workspace,
				ConfigPath:   path,
				Command:      commands.Native,
				Marker:       marker,
				Hooks:        []Hook{{Event: EventPreToolUse, Matcher: ToolBash}},
			})
			require.NoError(t, err)
			assert.Equal(t, tc.want, result.State, result.Reason)
			assert.Equal(t, tc.count, result.HookCount)
		})
	}
}

func TestCheckClaudeRegistrations(t *testing.T) {
	t.Chdir(t.TempDir())
	executable, err := os.Executable()
	require.NoError(t, err)
	commands, err := BuildCommand(executable, "example-marker")
	require.NoError(t, err)
	commandJSON, err := json.Marshal(commands.POSIX)
	require.NoError(t, err)
	// Raw commands preserve the same encoding on every platform in this table.
	handler := fmt.Sprintf(`{"type":"command","command":%s}`, commandJSON)
	for _, tc := range []struct {
		name, config string
		want         CheckState
		count        int
	}{
		{"current", `{"hooks":{"Stop":[{"hooks":[HANDLER]}]}}`, CheckOK, 1},
		{"empty matcher", `{"hooks":{"Stop":[{"matcher":"","hooks":[HANDLER]}]}}`, CheckOK, 1},
		{"foreign group after ours", `{"hooks":{"Stop":[{"hooks":[HANDLER]},{"hooks":[{"type":"command","command":"foreign"}]}]}}`, CheckOK, 1},
		{"mixed handlers", `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"foreign"},HANDLER]}]}}`, CheckOK, 1},
		{"missing before disabled", `{"disableAllHooks":true}`, CheckMissing, 0},
		{"duplicate", `{"hooks":{"Stop":[{"hooks":[HANDLER]},{"hooks":[HANDLER]}]}}`, CheckOutdated, 2},
		{"foreign marker hook", `{"hooks":{"Stop":[{"hooks":[HANDLER,{"type":"command","command":"example example-marker # manager:entry"}]}]}}`, CheckForeign, 1},
		{"invalid JSON", `invalid`, CheckUnknown, 0},
		{"invalid structure", `{"hooks":{"Stop":true}}`, CheckUnknown, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("CLAUDE_CONFIG_DIR", dir)
			path := filepath.Join(dir, "settings.json")
			config := strings.ReplaceAll(tc.config, "HANDLER", handler)
			require.NoError(t, os.WriteFile(path, []byte(config), 0o600))
			opts := InstallOptions{Command: commands.POSIX, Marker: "example-marker", Hooks: []Hook{{Event: EventStop}}}
			result, err := Check(t.Context(), AgentClaude, opts)
			require.NoError(t, err)
			assert.Equal(t, tc.want, result.State, result.Reason)
			if tc.want == CheckOK {
				assert.Contains(t, result.Reason, "this process can find their command")
			}
			assert.Equal(t, tc.count, result.HookCount)
		})
	}
}

func TestCheckClaudeSettingsPrecedence(t *testing.T) {
	executable, err := os.Executable()
	require.NoError(t, err)
	for _, tc := range []struct {
		name, user, project, local string
		want                       CheckState
	}{
		{"project disables", `{}`, `{"disableAllHooks":true}`, "", CheckDisabled},
		{"project cannot override user disable", `{"disableAllHooks":true}`, `{"disableAllHooks":false}`, "", CheckDisabled},
		{"local disables", `{}`, `{"disableAllHooks":false}`, `{"disableAllHooks":true}`, CheckDisabled},
		{"local enables", `{}`, `{"disableAllHooks":true}`, `{"disableAllHooks":false}`, CheckOK},
		{"local overrides user disable and project false", `{"disableAllHooks":true}`, `{"disableAllHooks":false}`, `{"disableAllHooks":false}`, CheckOK},
		{"local overrides user and project disable", `{"disableAllHooks":true}`, `{"disableAllHooks":true}`, `{"disableAllHooks":false}`, CheckOK},
		{"unset keeps user", `{"disableAllHooks":true}`, `{}`, `{}`, CheckDisabled},
		{"user string", `{"disableAllHooks":"true"}`, `{}`, "", CheckUnknown},
		{"user null", `{"disableAllHooks":null}`, `{}`, "", CheckUnknown},
		{"invalid project under user disable", `{"disableAllHooks":true}`, `{"disableAllHooks":"false"}`, "", CheckUnknown},
		{"invalid project", `{}`, `invalid`, "", CheckUnknown},
		{"invalid local", `{}`, `{}`, `invalid`, CheckUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, workspace := t.TempDir(), t.TempDir()
			t.Setenv("CLAUDE_CONFIG_DIR", dir)
			t.Chdir(workspace)
			require.NoError(t, os.Mkdir(filepath.Join(workspace, ".claude"), 0o700))
			for path, data := range map[string]string{
				filepath.Join(dir, "settings.json"):                        tc.user,
				filepath.Join(workspace, ".claude", "settings.json"):       tc.project,
				filepath.Join(workspace, ".claude", "settings.local.json"): tc.local,
			} {
				if data != "" {
					require.NoError(t, os.WriteFile(path, []byte(data), 0o600))
				}
			}
			opts := InstallOptions{Executable: executable, Arguments: []string{"example-marker"}, Marker: "example-marker", Hooks: []Hook{{Event: EventStop}}}
			_, err := Install(AgentClaude, opts)
			require.NoError(t, err)
			result, err := Check(t.Context(), AgentClaude, opts)
			require.NoError(t, err)
			assert.Equal(t, tc.want, result.State, result.Reason)
		})
	}
}

func TestClaudeMainRootAppleGit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell scripts require Unix")
	}
	for _, tc := range []struct {
		name       string
		appleGit   bool
		selectExit string
		cancel     bool
		wantGit    bool
		wantErr    error
	}{
		{"no developer tools", true, "2", false, false, exec.ErrNotFound},
		{"developer tools selected", true, "0", false, true, nil},
		{"other git", false, "2", false, true, nil},
		{"cancelled", true, "0", true, false, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			selectPath := filepath.Join(t.TempDir(), "xcode-select")
			gitMarker := filepath.Join(dir, "git-ran")
			probeMarker := filepath.Join(dir, "probe-ran")
			require.NoError(t, os.WriteFile(filepath.Join(dir, "git"), []byte(fmt.Sprintf("#!/bin/sh\n: > %q\nexit 0\n", gitMarker)), 0o700))
			script := "#!/bin/sh\nexit " + tc.selectExit + "\n"
			if tc.cancel {
				script = fmt.Sprintf("#!/bin/sh\n: > %q\nexec /bin/sleep 30\n", probeMarker)
			}
			require.NoError(t, os.WriteFile(selectPath, []byte(script), 0o700))
			t.Setenv("PATH", dir)
			var err error
			if tc.cancel {
				ctx, cancel := context.WithCancel(t.Context())
				t.Cleanup(cancel)
				result := make(chan error, 1)
				go func() { _, err := claudeMainRoot(ctx, dir, tc.appleGit, selectPath); result <- err }()
				require.Eventually(t, func() bool { _, err := os.Stat(probeMarker); return err == nil }, 5*time.Second, 10*time.Millisecond)
				cancel()
				err = <-result
			} else {
				_, err = claudeMainRoot(t.Context(), dir, tc.appleGit, selectPath)
			}
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
			}
			_, gitErr := os.Stat(gitMarker)
			assert.Equal(t, tc.wantGit, gitErr == nil)
		})
	}
}

func TestCheckClaudeLocalSettingsRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Claude keeps local settings in the starting directory on Windows")
	}
	executable, err := os.Executable()
	require.NoError(t, err)
	for _, tc := range []struct {
		name                            string
		linked, home, foreign, appleGit bool
		want                            CheckState
	}{{"subdirectory", false, false, false, false, CheckDisabled}, {"linked", true, false, false, false, CheckDisabled}, {"home", false, true, false, false, CheckOK}, {"foreign-owned", false, false, true, false, CheckDisabled}, {"Apple git finds disabled root settings with restricted PATH", false, false, false, true, CheckDisabled}} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.appleGit && (runtime.GOOS != "darwin" || exec.CommandContext(t.Context(), "/usr/bin/xcode-select", "--print-path").Run() != nil) {
				t.Skip("requires Apple's git and selected developer tools")
			}
			repo := gittest.NewRepoWithCommit(t)
			rootValue, localValue := `{"disableAllHooks":true}`, `{"disableAllHooks":false}`
			if tc.foreign {
				rootValue, localValue = localValue, rootValue
			}
			repo.WriteFile(".claude/settings.local.json", rootValue)
			if tc.foreign {
				rootSettings := filepath.Join(repo.Root, ".claude")
				uid := os.Geteuid()
				if err := os.Chown(rootSettings, uid+1, -1); os.IsPermission(err) {
					t.Skip("changing fixture ownership needs privileges")
				} else {
					require.NoError(t, err)
				}
				t.Cleanup(func() { require.NoError(t, os.Chown(rootSettings, uid, -1)) })
			}
			workspace := repo.Root
			if tc.linked {
				workspace = repo.AddWorktree("example")
			}
			if tc.home {
				t.Setenv("HOME", repo.Root)
			}
			workspace = filepath.Join(workspace, "subdir")
			require.NoError(t, os.MkdirAll(filepath.Join(workspace, ".claude"), 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(workspace, ".claude", "settings.local.json"), []byte(localValue), 0o600))
			t.Chdir(workspace)
			t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
			opts := InstallOptions{Executable: executable, Arguments: []string{"example-marker"}, Marker: "example-marker", Hooks: []Hook{{Event: EventStop}}}
			_, err := Install(AgentClaude, opts)
			require.NoError(t, err)
			if tc.appleGit {
				bin := t.TempDir()
				require.NoError(t, os.Symlink("/usr/bin/git", filepath.Join(bin, "git")))
				t.Setenv("PATH", bin)
				require.True(t, isAppleGit())
			}
			result, err := Check(t.Context(), AgentClaude, opts)
			require.NoError(t, err)
			assert.Equal(t, tc.want, result.State, result.Reason)
		})
	}
}

func TestCheckCommandResolution(t *testing.T) {
	t.Chdir(t.TempDir())
	executable, err := os.Executable()
	require.NoError(t, err)
	t.Setenv("PATH", filepath.Dir(executable))
	for _, tc := range []struct {
		name         string
		options      InstallOptions
		want         CheckState
		reason, step string
	}{
		{"bare executable", InstallOptions{Command: filepath.Base(executable) + " example-marker"}, CheckOK, "", ""},
		{"structured bare executable", InstallOptions{Executable: filepath.Base(executable), Arguments: []string{"example-marker"}}, CheckOK, "", ""},
		{"unresolved PATH name", InstallOptions{Command: "example-missing-hook-executable example-marker"}, CheckUnknown, "Can't find a usable hook command", "PATH"},
		{"shell compound", InstallOptions{Command: filepath.Base(executable) + " example-marker; echo other"}, CheckUnknown, "shell interpretation", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("CLAUDE_CONFIG_DIR", dir)
			opts := tc.options
			opts.Marker, opts.Hooks = "example-marker", []Hook{{Event: EventStop}}
			_, err := Install(AgentClaude, opts)
			require.NoError(t, err)
			result, err := Check(t.Context(), AgentClaude, opts)
			require.NoError(t, err)
			assert.Equal(t, tc.want, result.State, result.Reason)
			if tc.want != CheckOK {
				assert.NotEmpty(t, result.NextStep)
			}
			if tc.reason != "" {
				assert.Contains(t, result.Reason, tc.reason)
			}
			if tc.step != "" {
				assert.Contains(t, result.NextStep, tc.step)
			}
		})
	}
}

func TestCheckValidationAndConfigHome(t *testing.T) {
	t.Run("invalid options", func(t *testing.T) {
		_, err := Check(t.Context(), AgentCodex, InstallOptions{})
		require.ErrorContains(t, err, "agent hook command is required")
	})
	options := InstallOptions{Command: "echo example-marker", Marker: "example-marker", Hooks: []Hook{{Event: EventStop}}}
	t.Run("outside active config", func(t *testing.T) {
		t.Setenv("CODEX_HOME", t.TempDir())
		options := options
		options.ConfigPath = filepath.Join(t.TempDir(), "hooks.json")
		result, err := Check(t.Context(), AgentCodex, options)
		require.NoError(t, err)
		assert.Equal(t, CheckUnknown, result.State)
		assert.Contains(t, result.Reason, "outside the active user config")
	})
	t.Run("capitalization", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("CODEX_HOME", dir)
		active := filepath.Join(dir, "hooks.json")
		alternate := filepath.Join(dir, "HOOKS.json")
		require.NoError(t, os.WriteFile(active, []byte(`{}`), 0o600))
		file, err := os.OpenFile(alternate, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		want, reason := CheckUnknown, "outside the active user config"
		if os.IsExist(err) {
			originalInfo, err := os.Stat(active)
			require.NoError(t, err)
			alternateInfo, err := os.Stat(alternate)
			require.NoError(t, err)
			require.True(t, os.SameFile(originalInfo, alternateInfo))
			want, reason = CheckMissing, "This application's hooks are not installed"
		} else {
			require.NoError(t, err)
			require.NoError(t, file.Close())
		}
		options := options
		options.ConfigPath = alternate
		result, err := Check(t.Context(), AgentCodex, options)
		require.NoError(t, err)
		assert.Equal(t, want, result.State)
		assert.Contains(t, result.Reason, reason)
	})
}

func TestCheckCodexConformance(t *testing.T) {
	codex, err := exec.LookPath("codex")
	if err != nil {
		t.Skip("Codex CLI is required for native conformance")
	}
	dir := t.TempDir()
	for _, key := range []string{"HOME", "CODEX_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME"} {
		t.Setenv(key, dir)
	}
	t.Chdir(dir)
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(dir, "gitconfig"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	configPath := filepath.Join(dir, "config.toml")
	require.NoError(t, os.WriteFile(configPath, []byte("[features]\nplugins = false\n"), 0o600))
	executable, err := os.Executable()
	require.NoError(t, err)
	opts := InstallOptions{Executable: executable, Arguments: []string{"example-marker"}, Marker: "example-marker", Hooks: []Hook{{Event: EventStop}}}
	for _, want := range []CheckState{CheckMissing, CheckUntrusted, CheckOK, CheckModified} {
		before, err := os.ReadFile(configPath)
		require.NoError(t, err)
		result, err := Check(t.Context(), AgentCodex, opts)
		require.NoError(t, err)
		after, err := os.ReadFile(configPath)
		require.NoError(t, err)
		assert.Equal(t, before, after)
		require.Equal(t, want, result.State, result.Reason)
		switch want {
		case CheckMissing:
			_, err := Install(AgentCodex, opts)
			require.NoError(t, err)
		case CheckUntrusted:
			// Only this fixture records trust, through Codex's reported native hash.
			client, err := codexapp.Start(t.Context(), codex, dir, codexapp.DefaultLimit)
			require.NoError(t, err)
			defer client.Close()
			var listed struct {
				Data []struct {
					Hooks []struct {
						Key  string `json:"key"`
						Hash string `json:"currentHash"`
					} `json:"hooks"`
				} `json:"data"`
			}
			require.NoError(t, client.Call("hooks/list", map[string]any{"cwds": []string{dir}}, &listed))
			require.Len(t, listed.Data, 1)
			require.Len(t, listed.Data[0].Hooks, 1)
			hook := listed.Data[0].Hooks[0]
			require.NotEmpty(t, hook.Hash)
			err = client.Call("config/batchWrite", map[string]any{"edits": []any{map[string]any{"keyPath": toml.Key{"hooks", "state", hook.Key, "trusted_hash"}.String(), "value": hook.Hash, "mergeStrategy": "replace"}}}, nil)
			client.Close()
			require.NoError(t, err)
		case CheckOK:
			// Modify the owned hook via Install (different timeout) so the
			// sidecar records ownership while Codex's native hook hash changes.
			modified := opts
			modified.Hooks = []Hook{{Event: EventStop, Timeout: 15 * time.Second}}
			_, err := Install(AgentCodex, modified)
			require.NoError(t, err)
		case CheckModified:
		default:
			require.FailNow(t, "unexpected conformance transition", string(want))
		}
	}

	_, err = Install(AgentCodex, opts)
	require.NoError(t, err)
	workspace := filepath.Join(dir, "workspace")
	require.NoError(t, os.MkdirAll(filepath.Join(workspace, ".codex"), 0o700))
	t.Chdir(workspace)
	for _, userEnabled := range []bool{true, false} {
		config := fmt.Sprintf("[features]\nhooks = %t\nplugins = false\n[%s]\ntrust_level = \"trusted\"\n", userEnabled, toml.Key{"projects", workspace}.String())
		require.NoError(t, os.WriteFile(configPath, []byte(config), 0o600))
		workspaceConfig := fmt.Sprintf("[features]\nhooks = %t\n", !userEnabled)
		require.NoError(t, os.WriteFile(filepath.Join(workspace, ".codex", "config.toml"), []byte(workspaceConfig), 0o600))
		result, err := Check(t.Context(), AgentCodex, opts)
		require.NoError(t, err)
		want := CheckUntrusted
		if userEnabled {
			want = CheckDisabled
		}
		assert.Equal(t, want, result.State, result.Reason)
	}
}

func TestTransientCodexError(t *testing.T) {
	for _, tc := range []struct {
		name      string
		err       error
		transient bool
	}{
		{"pipe read", &os.PathError{Op: "read", Err: os.ErrClosed}, true},
		{"pipe write", &os.PathError{Op: "write", Err: syscall.EPIPE}, true},
		{"permission", &os.PathError{Op: "read", Err: os.ErrPermission}, false},
		{"canceled", context.Canceled, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.transient, transientCodexError(fmt.Errorf("codex: %w", tc.err)))
		})
	}
}

// A caller that names where its hooks should run moves them there, even while
// the old executable still exists.
func TestReplaceMovedRewritesAHookThatStillResolves(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("CODEX_HOME", t.TempDir())
	old, err := os.Executable()
	require.NoError(t, err)
	moved := filepath.Join(t.TempDir(), "moved-hook")
	for _, agent := range []Agent{AgentClaude, AgentCodex} {
		opts := InstallOptions{Executable: old, Arguments: []string{"example-marker"}, Marker: "example-marker", Hooks: []Hook{{Event: EventStop}}}
		_, err = Install(agent, opts)
		require.NoError(t, err)
		opts.Executable, opts.ReplaceMoved = moved, true

		result, err := Install(agent, opts)
		require.NoError(t, err)
		assert.True(t, result.Changed, agent)
		assert.Contains(t, string(result.Data), "moved-hook", agent)
		assert.NotContains(t, string(result.Data), old, agent)
		again, err := PlanInstall(agent, opts)
		require.NoError(t, err)
		assert.False(t, again.Changed, agent)
	}
}

func TestMovedHookCommandArguments(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	executable, err := os.Executable()
	require.NoError(t, err)
	installed := InstallOptions{Executable: executable, Arguments: []string{"example-marker"}, Marker: "example-marker", Hooks: []Hook{{Event: EventStop}}}
	first, err := Install(AgentClaude, installed)
	require.NoError(t, err)
	desired := installed
	desired.Executable = filepath.Join(t.TempDir(), "moved-hook")
	result, err := Check(t.Context(), AgentClaude, desired)
	require.NoError(t, err)
	assert.Equal(t, CheckOK, result.State, result.Reason)
	plan, err := Install(AgentClaude, desired)
	require.NoError(t, err)
	assert.False(t, plan.Changed)
	assert.Equal(t, first.Data, plan.Data)
	arguments, timeout := desired, desired
	arguments.Arguments = []string{"example-marker", "changed"}
	timeout.Hooks = []Hook{{Event: EventStop, Timeout: time.Second}}
	for _, changed := range []InstallOptions{arguments, timeout} {
		result, err := Check(t.Context(), AgentClaude, changed)
		require.NoError(t, err)
		assert.Equal(t, CheckOutdated, result.State)
		plan, err := PlanInstall(AgentClaude, changed)
		require.NoError(t, err)
		assert.True(t, plan.Changed)
		assert.Contains(t, string(plan.Data), "moved-hook")
	}

	missing := filepath.Join(t.TempDir(), "missing-hook")
	installed.Executable = missing
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	_, err = Install(AgentClaude, installed)
	require.NoError(t, err)
	installed.Executable = executable
	result, err = Check(t.Context(), AgentClaude, installed)
	require.NoError(t, err)
	assert.Equal(t, CheckOutdated, result.State)
	plan, err = Install(AgentClaude, installed)
	require.NoError(t, err)
	assert.True(t, plan.Changed)
	assert.NotContains(t, string(plan.Data), missing)

	t.Setenv("CODEX_HOME", t.TempDir())
	codex := testserver.InstallExecutable(t, "codex")
	codexOpts := InstallOptions{Executable: codex, Arguments: []string{"example-marker"}, Marker: "example-marker", Hooks: []Hook{{Event: EventStop}}}
	codexFirst, err := Install(AgentCodex, codexOpts)
	require.NoError(t, err)
	pathJSON, err := json.Marshal(codexFirst.ConfigPath)
	require.NoError(t, err)
	keyJSON, err := json.Marshal(codexFirst.ConfigPath + ":stop:0:0")
	require.NoError(t, err)
	t.Setenv("KIT_HOOK_CHECK_HELPER", "normal")
	t.Setenv("KIT_HOOK_CHECK_REPLY", fmt.Sprintf(`{"data":[{"cwd":"CWD","hooks":[{"source":"user","sourcePath":%s,"key":%s,"trustStatus":"trusted","enabled":true}],"errors":[]}]}`, pathJSON, keyJSON))
	codexOpts.Executable = filepath.Join(t.TempDir(), "moved-hook")
	result, err = Check(t.Context(), AgentCodex, codexOpts)
	require.NoError(t, err)
	assert.Equal(t, CheckOK, result.State, result.Reason)
	codexAgain, err := Install(AgentCodex, codexOpts)
	require.NoError(t, err)
	assert.False(t, codexAgain.Changed)
	assert.Equal(t, codexFirst.Data, codexAgain.Data)

	if runtime.GOOS == "windows" {
		return
	}
	command, err := BuildCommand(executable, "example-marker")
	require.NoError(t, err)
	opts := InstallOptions{Command: command.POSIX + " $HOME", Marker: "example-marker", Hooks: []Hook{{Event: EventStop}}}
	_, err = Install(AgentClaude, opts)
	require.NoError(t, err)
	moved, err := BuildCommand(filepath.Join(t.TempDir(), "moved-hook"), "example-marker")
	require.NoError(t, err)
	opts.Command = moved.POSIX + " $HOME"
	result, err = Check(t.Context(), AgentClaude, opts)
	require.NoError(t, err)
	assert.Equal(t, CheckOK, result.State, result.Reason)
	plan, err = PlanInstall(AgentClaude, opts)
	require.NoError(t, err)
	assert.False(t, plan.Changed)
	opts.Command = moved.POSIX + " $USER"
	result, err = Check(t.Context(), AgentClaude, opts)
	require.NoError(t, err)
	assert.Equal(t, CheckOutdated, result.State)
}

func TestCheckNamedWorkspace(t *testing.T) {
	start, workspace := t.TempDir(), t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(workspace, ".claude"), 0o700))
	t.Chdir(start)
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	require.NoError(t, os.WriteFile(filepath.Join(workspace, ".claude", "settings.json"), []byte(`{"disableAllHooks":true}`), 0o600))
	executable := testserver.InstallExecutable(t, "codex")
	opts := InstallOptions{Executable: executable, Arguments: []string{"example-marker"}, Marker: "example-marker", Hooks: []Hook{{Event: EventStop}}}
	_, err := Install(AgentClaude, opts)
	require.NoError(t, err)
	opts.WorkspaceDir = workspace
	result, err := Check(t.Context(), AgentClaude, opts)
	require.NoError(t, err)
	assert.Equal(t, CheckDisabled, result.State)

	t.Setenv("CODEX_HOME", t.TempDir())
	_, err = Install(AgentCodex, opts)
	require.NoError(t, err)
	path := filepath.Join(os.Getenv("CODEX_HOME"), "hooks.json")
	pathJSON, err := json.Marshal(path)
	require.NoError(t, err)
	keyJSON, err := json.Marshal(path + ":stop:0:0")
	require.NoError(t, err)
	reply := fmt.Sprintf(`{"data":[{"cwd":"CWD","hooks":[{"source":"user","sourcePath":%s,"key":%s,"trustStatus":"trusted","enabled":true}],"errors":[]}]}`, pathJSON, keyJSON)
	t.Setenv("KIT_HOOK_CHECK_HELPER", "normal")
	t.Setenv("KIT_HOOK_CHECK_REPLY", reply)
	t.Setenv("KIT_HOOK_CHECK_CWD", workspace)
	result, err = Check(t.Context(), AgentCodex, opts)
	require.NoError(t, err)
	assert.Equal(t, CheckOK, result.State, result.Reason)

	t.Run("relative PATH in workspace", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX executable fixture")
		}
		t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
		t.Setenv("PATH", "bin")
		workspace := t.TempDir()
		require.NoError(t, os.Mkdir(filepath.Join(workspace, "bin"), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(workspace, "bin", "example-hook"), []byte("#!/bin/sh\n"), 0o700))
		opts := InstallOptions{WorkspaceDir: workspace, Executable: "example-hook", Arguments: []string{"example-marker"}, Marker: "example-marker", Hooks: []Hook{{Event: EventStop}}}
		_, err := Install(AgentClaude, opts)
		require.NoError(t, err)
		opts.Executable = filepath.Join(t.TempDir(), "moved-hook")
		result, err := Check(t.Context(), AgentClaude, opts)
		require.NoError(t, err)
		assert.Equal(t, CheckOK, result.State, result.Reason)
		plan, err := PlanInstall(AgentClaude, opts)
		require.NoError(t, err)
		assert.False(t, plan.Changed)
	})
}

func TestCheckMovedHookWindowsCommand(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows command override")
	}
	t.Chdir(t.TempDir())
	dir := t.TempDir()
	t.Setenv("CODEX_HOME", dir)
	testserver.InstallExecutable(t, "codex")
	executable := filepath.Join(t.TempDir(), "hook $%`.exe")
	require.NoError(t, os.WriteFile(executable, []byte("hook"), 0o700))
	opts := InstallOptions{Executable: executable, Arguments: []string{"example-marker", "arg $%`"}, Marker: "example-marker", Hooks: []Hook{{Event: EventStop}}}
	first, err := Install(AgentCodex, opts)
	require.NoError(t, err)
	path := filepath.Join(dir, "hooks.json")
	pathJSON, err := json.Marshal(path)
	require.NoError(t, err)
	keyJSON, err := json.Marshal(path + ":stop:0:0")
	require.NoError(t, err)
	t.Setenv("KIT_HOOK_CHECK_HELPER", "normal")
	t.Setenv("KIT_HOOK_CHECK_REPLY", fmt.Sprintf(`{"data":[{"cwd":"CWD","hooks":[{"source":"user","sourcePath":%s,"key":%s,"trustStatus":"trusted","enabled":true}],"errors":[]}]}`, pathJSON, keyJSON))
	opts.Executable = filepath.Join(t.TempDir(), "moved $%`.exe")
	result, err := Check(t.Context(), AgentCodex, opts)
	require.NoError(t, err)
	assert.Equal(t, CheckOK, result.State, result.Reason)
	plan, err := PlanInstall(AgentCodex, opts)
	require.NoError(t, err)
	assert.False(t, plan.Changed)
	assert.Equal(t, first.Data, plan.Data)
}

func TestMovedCodexHookReplacesStaleInactiveCommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX command fixture")
	}
	executable, err := os.Executable()
	require.NoError(t, err)
	command, err := BuildCommand(executable, "example-marker")
	require.NoError(t, err)
	existing := map[string]any{"type": "command", "command": command.POSIX, "commandWindows": `"C:\\hook.exe" example-marker`}
	desired := map[string]any{"type": "command", "command": command.POSIX, "commandWindows": command.PowerShell}
	assert.False(t, sameMovedHook(existing, desired, ""))
	existing["commandWindows"] = `& 'C:\old.exe' 'example-marker'`
	desired["commandWindows"] = `& 'C:\new.exe' 'example-marker'`
	assert.False(t, sameMovedHook(existing, desired, ""))
}

func TestMovedExecHookIgnoresInactiveCommand(t *testing.T) {
	existing := map[string]any{"command": `C:\old\hook.exe`, "commandWindows": `C:\old\hook.exe`, "args": []any{"example-marker"}}
	desired := map[string]any{"command": `C:\new\hook.exe`, "commandWindows": `C:\new\hook.exe`, "args": []any{"example-marker"}}
	assert.True(t, sameInactiveArguments(existing, desired, `C:\old\hook.exe`, `C:\new\hook.exe`))
}

func TestMovedCodexHooksKeepMatchingPositions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX command fixture")
	}
	executable, err := os.Executable()
	require.NoError(t, err)
	old, err := BuildCommand(executable, "example-marker", "arg with space")
	require.NoError(t, err)
	moved, err := BuildCommand(filepath.Join(t.TempDir(), "new-hook"), "example-marker", "arg with space")
	require.NoError(t, err)
	first := map[string]any{"type": "command", "command": old.POSIX, "commandWindows": old.PowerShell, "timeout": 2}
	second := map[string]any{"type": "command", "command": old.POSIX, "commandWindows": old.PowerShell, "timeout": 1}
	hooks := map[string]any{"event": []any{
		map[string]any{"matcher": "same", "hooks": []any{first}},
		map[string]any{"matcher": "same", "hooks": []any{second}},
	}}
	desired := map[string][]map[string]any{"event": {
		{"matcher": "same", "hooks": []any{map[string]any{"type": "command", "command": moved.POSIX, "commandWindows": moved.PowerShell, "timeout": 1}}},
		{"matcher": "same", "hooks": []any{map[string]any{"type": "command", "command": moved.POSIX, "commandWindows": moved.PowerShell, "timeout": 2}}},
	}}
	owner := &ownership{
		marker: "example-marker",
		owned: map[string][]string{
			"example-marker": {entryHash("event", "same", nestedText(first).print())},
		},
	}
	require.NoError(t, reconcileOwnedJSONHooks(hooks, desired, owner, "hooks.json", "", nestedPolicy{preserveMoved: true}))
	entries := hooks["event"].([]any)
	assert.Equal(t, first, entries[0].(map[string]any)["hooks"].([]any)[0])
	assert.Equal(t, second, entries[1].(map[string]any)["hooks"].([]any)[0])
}

func TestCheckCodexReportsOwnedHooks(t *testing.T) {
	executable := testserver.InstallExecutable(t, "codex")
	dir := t.TempDir()
	t.Setenv("CODEX_HOME", dir)
	t.Setenv("KIT_HOOK_CHECK_HELPER", "normal")
	opts := InstallOptions{Executable: executable, Arguments: []string{"example-marker"}, Marker: "example-marker", Hooks: []Hook{{Event: EventStop}}}
	_, err := Install(AgentCodex, opts)
	require.NoError(t, err)
	path := filepath.Join(dir, "hooks.json")
	command, err := BuildCommand(executable, "example-marker")
	require.NoError(t, err)
	reply, err := json.Marshal(map[string]any{"data": []any{map[string]any{"hooks": []any{
		map[string]any{"source": "user", "sourcePath": path, "key": path + ":stop:0:0", "command": command.POSIX, "trustStatus": "untrusted", "enabled": true},
	}, "errors": []any{}}}})
	require.NoError(t, err)
	t.Setenv("KIT_HOOK_CHECK_REPLY", string(reply))
	var reported []codexapp.Hook
	var workspace string
	ctx := codexapp.WithHookReport(t.Context(), func(cwd string, hooks []codexapp.Hook) { workspace = cwd; reported = append(reported, hooks...) })
	opts.Hooks[0].StatusMessage = "Stop"
	result, err := Check(ctx, AgentCodex, opts)
	require.NoError(t, err)
	assert.Equal(t, CheckUntrusted, result.State)
	assert.Len(t, reported, 1)
	cwd, err := os.Getwd()
	require.NoError(t, err)
	assert.Equal(t, cwd, workspace)

	// A changed command at the same native key is not the owned registration.
	reply, err = json.Marshal(map[string]any{"data": []any{map[string]any{"hooks": []any{
		map[string]any{"source": "user", "sourcePath": path, "key": path + ":stop:0:0", "command": "foreign command", "trustStatus": "untrusted", "enabled": true},
	}, "errors": []any{}}}})
	require.NoError(t, err)
	t.Setenv("KIT_HOOK_CHECK_REPLY", string(reply))
	reported = nil
	_, err = Check(ctx, AgentCodex, opts)
	require.NoError(t, err)
	assert.Empty(t, reported)
}

func TestOpenCodeVersionRefusesV1AndAllowsV2OrMissing(t *testing.T) {
	orig := openCodeVersionProbe
	t.Cleanup(func() { openCodeVersionProbe = orig })

	for _, tc := range []struct {
		name         string
		output       string
		probeErr     error
		wantErr      bool
		wantContains string
		wantNextStep string
	}{
		{name: "1.x bare", output: "1.19.6\n", wantErr: true, wantContains: "OpenCode 1.19.6", wantNextStep: "@opencode/cli"},
		{name: "1.x prefixed", output: "opencode v1.4.2-beta.1\n", wantErr: true, wantContains: "OpenCode 1.4.2-beta.1", wantNextStep: "@opencode/cli"},
		{name: "0.x", output: "0.9.1\n", wantErr: true, wantContains: "OpenCode 0.9.1", wantNextStep: "@opencode/cli"},
		{name: "0.0.0 beta", output: "opencode v0.0.0-beta-19507\n"},
		{name: "0.0.0 dev", output: "0.0.0-dev-1659\n"},
		{name: "2.x", output: "2.0.24\n"},
		{name: "2.x canary", output: "v2.1.0-canary.0\n"},
		{name: "missing binary", probeErr: exec.ErrNotFound},
		{name: "unparseable", output: "opencode dev\n", wantErr: true, wantContains: "check OpenCode version", wantNextStep: "Check the opencode executable on PATH"},
		{name: "probe error", probeErr: errors.New("exit status 1"), wantErr: true, wantContains: "check OpenCode version", wantNextStep: "Check the opencode executable on PATH"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			openCodeVersionProbe = func(context.Context) (string, error) {
				return tc.output, tc.probeErr
			}
			configPath := filepath.Join(t.TempDir(), "plugins", "agenthook", "tui.js")
			opts := InstallOptions{
				ConfigPath: configPath,
				Executable: "/opt/example",
				Arguments:  []string{"example-marker"},
				Marker:     "example-marker",
			}

			_, err := InstallContext(t.Context(), AgentOpenCode, opts)
			if tc.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantContains)
				assert.NoFileExists(t, configPath)
			} else {
				require.NoError(t, err)
				assert.FileExists(t, configPath)
			}

			checkRes, err := Check(t.Context(), AgentOpenCode, opts)
			require.NoError(t, err)
			assert.Equal(t, CheckUnknown, checkRes.State)
			if tc.wantErr {
				assert.Contains(t, checkRes.Reason, tc.wantContains)
				assert.Contains(t, checkRes.NextStep, tc.wantNextStep)
			} else {
				assert.Equal(t, "Hook inspection is unavailable for this agent", checkRes.Reason)
			}
		})
	}

	t.Run("canceled context during probe", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		openCodeVersionProbe = func(context.Context) (string, error) {
			cancel()
			return "", errors.New("signal: killed")
		}
		configPath := filepath.Join(t.TempDir(), "plugins", "agenthook", "tui.js")
		opts := InstallOptions{
			ConfigPath: configPath,
			Executable: "/opt/example",
			Arguments:  []string{"example-marker"},
			Marker:     "example-marker",
		}
		_, err := InstallContext(ctx, AgentOpenCode, opts)
		require.ErrorIs(t, err, context.Canceled)
		assert.NoFileExists(t, configPath)
	})

	t.Run("PATH probe executes opencode --version", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX script fixture")
		}
		openCodeVersionProbe = probeOpenCodeVersion
		bin := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(bin, "opencode"), []byte("#!/bin/sh\necho 1.19.6\n"), 0o700))
		t.Setenv("PATH", bin)
		configPath := filepath.Join(t.TempDir(), "plugins", "agenthook", "tui.js")
		opts := InstallOptions{
			ConfigPath: configPath,
			Executable: "/opt/example",
			Arguments:  []string{"example-marker"},
			Marker:     "example-marker",
		}
		_, err := InstallContext(t.Context(), AgentOpenCode, opts)
		require.ErrorContains(t, err, "OpenCode 1.19.6")
		assert.NoFileExists(t, configPath)

		res, err := Check(t.Context(), AgentOpenCode, opts)
		require.NoError(t, err)
		assert.Equal(t, CheckUnknown, res.State)
		assert.Contains(t, res.Reason, "OpenCode 1.19.6")
		assert.Contains(t, res.NextStep, "@opencode/cli")
	})
}

func TestCodexShortLifecycleTimeoutLimit(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "hooks.json")
	base := InstallOptions{
		ConfigPath: configPath,
		Command:    "/opt/example example-marker",
		Marker:     "example-marker",
	}

	for _, event := range []Event{EventInterrupt, EventSessionEnd} {
		t.Run(string(event)+" rejects >3s", func(t *testing.T) {
			opts := base
			opts.Hooks = []Hook{{Event: event, Timeout: 4 * time.Second}}
			_, err := PlanInstall(AgentCodex, opts)
			require.ErrorContains(t, err, fmt.Sprintf("Codex %s hook timeout must not exceed 3 seconds", event))
		})
		t.Run(string(event)+" allows 3s", func(t *testing.T) {
			opts := base
			opts.Hooks = []Hook{{Event: event, Timeout: 3 * time.Second}}
			_, err := PlanInstall(AgentCodex, opts)
			require.NoError(t, err)
		})
	}

	t.Run("Stop allows >3s", func(t *testing.T) {
		opts := base
		opts.Hooks = []Hook{{Event: EventStop, Timeout: 10 * time.Second}}
		_, err := PlanInstall(AgentCodex, opts)
		require.NoError(t, err)
	})

	t.Run("Uninstall allows >3s on existing hooks", func(t *testing.T) {
		uninstallPath := filepath.Join(t.TempDir(), "hooks.json")
		existing := `{"hooks":{"SessionEnd":[{"hooks":[{"type":"command","command":"/opt/example example-marker","timeout":10}]}]}}`
		require.NoError(t, os.WriteFile(uninstallPath, []byte(existing), 0o600))
		opts := InstallOptions{
			ConfigPath: uninstallPath,
			Command:    "/opt/example example-marker",
			Marker:     "example-marker",
			Hooks:      []Hook{{Event: EventSessionEnd, Timeout: 10 * time.Second}},
		}
		res, err := Uninstall(AgentCodex, opts)
		require.NoError(t, err)
		assert.True(t, res.Changed)
		got, err := os.ReadFile(uninstallPath)
		require.NoError(t, err)
		assert.NotContains(t, string(got), "example-marker")
	})
}
