//go:build unix

package gitworktree

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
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
