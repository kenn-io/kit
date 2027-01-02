//go:build unix

package gitworktree

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gittest "go.kenn.io/kit/git/test"
)

func TestApplyPatchFinishesAfterCancelOnceStarted(t *testing.T) {
	repo := gittest.NewRepoWithCommit(t)
	wt := newTestWorktree(t, repo, Options{})
	require.NoError(t, os.WriteFile(filepath.Join(wt.Dir, "first.txt"), []byte("one\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(wt.Dir, "second.txt"), []byte("two\n"), 0o644))
	patch, err := wt.CapturePatch(t.Context())
	require.NoError(t, err)

	realGit, err := exec.LookPath("git")
	require.NoError(t, err)
	testBin, err := os.Executable()
	require.NoError(t, err)

	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	binDir := t.TempDir()
	wrapper := filepath.Join(binDir, "git")
	script := fmt.Sprintf("#!/bin/sh\nexec %q \"$@\"\n", testBin)
	require.NoError(t, os.WriteFile(wrapper, []byte(script), 0o700))

	t.Setenv("KIT_TEST_APPLY_GATE_ADDR", ln.Addr().String())
	t.Setenv("KIT_TEST_REAL_GIT", realGit)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	type acceptResult struct {
		conn net.Conn
		err  error
	}
	acceptedCh := make(chan acceptResult, 1)
	go func() {
		conn, acceptErr := ln.Accept()
		acceptedCh <- acceptResult{conn: conn, err: acceptErr}
	}()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- ApplyPatch(ctx, repo.Root, patch)
	}()

	var gateConn net.Conn
	select {
	case res := <-acceptedCh:
		require.NoError(t, res.err)
		gateConn = res.conn
	case err := <-done:
		_ = ln.Close()
		<-acceptedCh
		require.FailNowf(t, "ApplyPatch returned before git apply started", "err=%v", err)
	}

	cancel()
	require.NoError(t, gateConn.Close())

	require.NoError(t, <-done)
	assert.FileExists(t, filepath.Join(repo.Root, "first.txt"))
	assert.FileExists(t, filepath.Join(repo.Root, "second.txt"))
}

func TestApplyPatchCancelDuringLastConfigReadLeavesCheckoutUntouched(t *testing.T) {
	repo := gittest.NewRepoWithCommit(t)
	wt := newTestWorktree(t, repo, Options{})
	require.NoError(t, os.WriteFile(filepath.Join(wt.Dir, "written.txt"), []byte("should not land\n"), 0o644))
	patch, err := wt.CapturePatch(t.Context())
	require.NoError(t, err)

	// An [include] directive in global config forces git/cmd's trust cache to
	// run a fresh git config --global probe right before git apply.
	cfgDir := t.TempDir()
	included := filepath.Join(cfgDir, "extra.gitconfig")
	globalCfg := filepath.Join(cfgDir, "gitconfig")
	require.NoError(t, os.WriteFile(included, []byte("[safe]\n\tdirectory = "+filepath.ToSlash(repo.Root)+"\n"), 0o600))
	require.NoError(t, os.WriteFile(globalCfg, []byte("[include]\n\tpath = "+filepath.ToSlash(included)+"\n"), 0o600))
	t.Setenv("GIT_CONFIG_GLOBAL", globalCfg)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

	realGit, err := exec.LookPath("git")
	require.NoError(t, err)
	testBin, err := os.Executable()
	require.NoError(t, err)

	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	binDir := t.TempDir()
	wrapper := filepath.Join(binDir, "git")
	script := fmt.Sprintf("#!/bin/sh\nexec %q \"$@\"\n", testBin)
	require.NoError(t, os.WriteFile(wrapper, []byte(script), 0o700))

	t.Setenv("KIT_TEST_APPLY_GATE_ADDR", ln.Addr().String())
	t.Setenv("KIT_TEST_APPLY_GATE_ALL", "1")
	t.Setenv("KIT_TEST_REAL_GIT", realGit)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	serverDone := make(chan struct{})
	canceledOnLastConfig := make(chan struct{}, 1)
	sawApply := make(chan struct{}, 1)
	go func() {
		defer close(serverDone)
		sawCoreEOL := false
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			line, _ := bufio.NewReader(conn).ReadString('\n')
			if strings.Contains(line, "core.eol") {
				sawCoreEOL = true
			}
			if strings.Contains(line, "apply ") {
				select {
				case sawApply <- struct{}{}:
				default:
				}
			}
			if sawCoreEOL && strings.Contains(line, "--get-regexp") {
				cancel()
				_ = conn.Close()
				canceledOnLastConfig <- struct{}{}
				return
			}
			_ = conn.Close()
		}
	}()

	err = ApplyPatch(ctx, repo.Root, patch)
	_ = ln.Close()
	<-serverDone
	require.Len(t, canceledOnLastConfig, 1, "test must cancel during the last safe.directory config read")
	require.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, sawApply, "git apply must not start after cancellation during the last config read")
	assert.NoFileExists(t, filepath.Join(repo.Root, "written.txt"))
}
