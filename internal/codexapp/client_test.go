package codexapp

import (
	"bufio"
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/consolewindow"
	"go.kenn.io/kit/internal/codexapp/testserver"
)

func TestMain(m *testing.M) {
	if mode := os.Getenv("KIT_CODEXAPP_TEST_HELPER"); mode != "" {
		os.Exit(runClientHelper(mode))
	}
	os.Exit(m.Run())
}

func runClientHelper(mode string) int {
	if mode == "hold-pipes" {
		// Only the test's cleanup releases stdout, so a blocked read cannot
		// accidentally finish because this descendant's timer expired.
		testserver.WaitForSignal()
		return 0
	}
	if file := os.Getenv("KIT_CODEXAPP_TEST_PID"); file != "" {
		if err := os.WriteFile(file, []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
			return 3
		}
	}
	input := bufio.NewScanner(os.Stdin)
	if mode == "initialize-eof" {
		_, _ = testserver.Read(input)
		return 0
	}
	if mode == "block" {
		// A launcher can exit while a descendant retains its stdout pipe.
		child := consolewindow.CommandContext(context.Background(), os.Args[0], "app-server", "--stdio")
		child.Env = append(os.Environ(), "KIT_CODEXAPP_TEST_HELPER=hold-pipes")
		child.Stdout = os.Stdout
		if err := child.Start(); err != nil {
			return 12
		}
		pid := []byte(strconv.Itoa(child.Process.Pid))
		if err := os.WriteFile(os.Getenv("KIT_CODEXAPP_TEST_DESCENDANT"), pid, 0o600); err != nil {
			_ = child.Process.Kill()
			_ = child.Wait()
			return 13
		}
		_ = child.Process.Release()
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
		if mode == "block" {
			break
		}
		if request.ID != 2 || request.Method != "example/read" || request.Params["example"] != "value" {
			return 11
		}
		if mode == "rpc-error" {
			fmt.Println(`{"id":2,"error":{"message":"native failure"}}`)
			continue
		}
		fmt.Println(`{"id":2,"result":{"ready":true}}`)
	}
	if mode == "block" || mode == "block-close" {
		if err := testserver.WaitForInterrupt(os.Getenv("KIT_CODEXAPP_TEST_EXIT")); err != nil {
			return 10
		}
	}
	if file := os.Getenv("KIT_CODEXAPP_TEST_EXIT"); file != "" {
		_ = os.WriteFile(file, []byte("EOF"), 0o600)
	}
	return 0
}

func TestClientCancellationAndEOF(t *testing.T) {
	for _, mode := range []string{"normal", "rpc-error", "block", "block-close", "initialize-eof"} {
		t.Run(mode, func(t *testing.T) {
			executable, err := os.Executable()
			require.NoError(t, err)
			dir := t.TempDir()
			pidFile, exitFile := filepath.Join(dir, "pid"), filepath.Join(dir, "exit")
			t.Setenv("KIT_CODEXAPP_TEST_HELPER", mode)
			t.Setenv("KIT_CODEXAPP_TEST_PID", pidFile)
			t.Setenv("KIT_CODEXAPP_TEST_EXIT", exitFile)
			if mode == "block" {
				descendantFile := filepath.Join(dir, "descendant")
				t.Setenv("KIT_CODEXAPP_TEST_DESCENDANT", descendantFile)
				t.Cleanup(func() {
					data, err := os.ReadFile(descendantFile)
					require.NoError(t, err)
					pid, err := strconv.Atoi(string(data))
					require.NoError(t, err)
					child, err := os.FindProcess(pid)
					require.NoError(t, err)
					assert.NoError(t, child.Kill(), "the descendant must hold stdout open until cleanup")
					_ = child.Release()
				})
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			client, startErr := Start(ctx, executable, dir, DefaultLimit)
			if mode == "initialize-eof" {
				require.Error(t, startErr)
			} else {
				require.NoError(t, startErr)
				var reply struct {
					Ready bool `json:"ready"`
				}
				var callErr error
				finished := make(chan struct{})
				go func() {
					if mode == "normal" || mode == "rpc-error" || mode == "block" {
						callErr = client.Call("example/read", map[string]any{"example": "value"}, &reply)
					}
					client.Close()
					close(finished)
				}()
				if mode == "block" || mode == "block-close" {
					// Cancel only after the helper reaches its blocked read or EOF path.
					require.Eventually(t, func() bool {
						data, err := os.ReadFile(exitFile)
						return err == nil && string(data) == "blocked"
					}, 30*time.Second, 10*time.Millisecond)
					cancel()
				}
				select {
				case <-finished:
				case <-time.After(30 * time.Second):
					require.FailNow(t, "caller cancellation must unblock calls and Close")
				}
				if mode == "block" {
					require.ErrorIs(t, callErr, context.Canceled)
				}
				if mode == "block" || mode == "block-close" {
					// Distinguish caller cancellation from the client limit.
					require.ErrorIs(t, client.ctx.Err(), context.Canceled)
				}
				if mode == "normal" {
					require.NoError(t, callErr)
					assert.True(t, reply.Ready)
				}
				if mode == "rpc-error" {
					require.ErrorContains(t, callErr, "native failure")
				}
			}
			if mode == "normal" {
				data, err := os.ReadFile(exitFile)
				require.NoError(t, err)
				assert.Equal(t, "EOF", string(data))
			}
			if runtime.GOOS != "windows" {
				data, err := os.ReadFile(pidFile)
				require.NoError(t, err)
				pid, err := strconv.Atoi(string(data))
				require.NoError(t, err)
				process, err := os.FindProcess(pid)
				require.NoError(t, err)
				require.Error(t, process.Signal(syscall.Signal(0)), "the exact child must be reaped before returning")
				_ = process.Release()
			}
		})
	}
}

func TestStartRelativeExecutable(t *testing.T) {
	executable, err := os.Executable()
	require.NoError(t, err)
	data, err := os.ReadFile(executable)
	require.NoError(t, err)
	processDir := t.TempDir()
	name := "codex"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	require.NoError(t, os.WriteFile(filepath.Join(processDir, name), data, 0o700))
	t.Chdir(processDir)
	t.Setenv("KIT_CODEXAPP_TEST_HELPER", "normal")
	client, err := Start(t.Context(), "."+string(filepath.Separator)+name, t.TempDir(), DefaultLimit)
	require.NoError(t, err)
	client.Close()
}

func TestClientCallResult(t *testing.T) {
	for _, tc := range []struct {
		name, frame        string
		discard, wantError bool
	}{
		{"missing result", `{"id":1}`, false, true},
		{"missing discarded result", `{"id":1}`, true, false},
		{"null result", `{"id":1,"result":null}`, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := Client{ctx: t.Context(), input: io.Discard, output: jsontext.NewDecoder(strings.NewReader(tc.frame))}
			var result any = "previous value"
			var destination any = &result
			if tc.discard {
				destination = nil
			}
			err := client.Call("example/read", nil, destination)
			if tc.wantError {
				require.ErrorContains(t, err, "codex example/read: missing result")
			} else {
				require.NoError(t, err)
				if !tc.discard {
					assert.Nil(t, result)
				}
			}
		})
	}
}

func TestStartStreamTimeoutAndClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		serverIn, clientIn := io.Pipe()
		clientOut, serverOut := io.Pipe()
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer serverIn.Close()
			defer serverOut.Close()
			input := bufio.NewScanner(serverIn)
			if err := testserver.HandshakeStream(input, serverOut); err != nil {
				return
			}
			// Read the request and hang until the client closes the pipe on deadline.
			_, _ = testserver.Read(input)
			input.Scan()
		}()
		started := time.Now()
		client, err := StartStream(t.Context(), DefaultLimit, clientIn, clientOut, func() { <-done })
		require.NoError(t, err)
		err = client.Call("example/read", nil, nil)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Equal(t, DefaultLimit, time.Since(started))
		client.Close()
	})
}
