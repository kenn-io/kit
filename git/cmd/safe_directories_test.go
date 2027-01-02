package gitcmd

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCachedTrustFilesystemBound(t *testing.T) {
	for _, mode := range []string{"cancel", "timeout", "contention"} {
		t.Run(mode, func(t *testing.T) {
			probeDir := t.TempDir()
			probePaths := []string{filepath.Join(probeDir, "a"), filepath.Join(probeDir, "b")}
			for _, p := range probePaths {
				require.NoError(t, os.WriteFile(p, []byte("[safe]\n directory = /a\n"), 0o600))
			}
			synctest.Test(t, func(t *testing.T) {
				originalAdmission := safeDirectoryFilesystem
				safeDirectoryFilesystem = &safeDirectoryFilesystemAdmission{}
				t.Cleanup(func() { safeDirectoryFilesystem = originalAdmission })
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				started, release := make(chan struct{}), make(chan struct{})
				result := make(chan bool, 3)
				var callbackErr error
				followed := false
				go func() {
					result <- evaluateFilesystem(ctx, func(checkCtx context.Context) {
						close(started)
						<-release
						callbackErr = checkCtx.Err()
						if callbackErr == nil {
							followed = true
						}
					})
				}()
				<-started
				if mode == "contention" {
					completed := make(chan struct{}, 2)
					for range 2 {
						go func() {
							result <- evaluateFilesystem(t.Context(), func(context.Context) { completed <- struct{}{} })
						}()
					}
					synctest.Wait()
					assert.Empty(t, completed)
					assert.Empty(t, result)
					close(release)
					for range 3 {
						assert.True(t, <-result)
					}
					synctest.Wait()
					assert.Len(t, completed, 2)
					require.NoError(t, callbackErr)
					assert.True(t, followed)
					return
				}
				called := false
				go func() {
					result <- evaluateFilesystem(t.Context(), func(context.Context) { called = true })
				}()
				synctest.Wait()
				assert.Empty(t, result)
				endedAt := time.Now()
				if mode == "cancel" {
					cancel()
				} else {
					time.Sleep(safeDirectoryProbeTimeout)
				}
				synctest.Wait()
				require.False(t, <-result)
				require.False(t, <-result)
				if mode == "cancel" {
					assert.Zero(t, time.Since(endedAt))
				}
				before := time.Now()
				assert.False(t, evaluateFilesystem(t.Context(), func(context.Context) { called = true }))
				assert.Zero(t, time.Since(before))
				assert.False(t, called)
				_, _, abandonErr := readSafeDirectoryFiles(t.Context(), nil, "", probePaths)
				require.ErrorIs(t, abandonErr, errFilesystemAbandoned)
				assert.Zero(t, time.Since(before))
				close(release)
				synctest.Wait()
				require.Error(t, callbackErr)
				assert.False(t, followed)
				assert.True(t, evaluateFilesystem(t.Context(), func(context.Context) { called = true }))
				assert.True(t, called)
			})
		})
	}
}

func TestAbandonedGlobalProbeDiscardsSystemTrust(t *testing.T) {
	dir := t.TempDir()
	systemCfg := filepath.Join(dir, "system")
	home := filepath.Join(dir, "home")
	xdg := filepath.Join(dir, "xdg")
	require.NoError(t, os.MkdirAll(filepath.Join(xdg, "git"), 0o700))
	require.NoError(t, os.MkdirAll(home, 0o700))
	require.NoError(t, os.WriteFile(systemCfg, []byte("[safe]\n directory = /system\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(xdg, "git", "config"), []byte("[safe]\n directory =\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(home, ".gitconfig"), []byte("[safe]\n directory =\n"), 0o600))

	originalAdmission := safeDirectoryFilesystem
	safeDirectoryFilesystem = &safeDirectoryFilesystemAdmission{}
	t.Cleanup(func() { safeDirectoryFilesystem = originalAdmission })

	started, release := make(chan struct{}), make(chan struct{})
	done := make(chan struct{})
	blockCtx, cancel := context.WithCancel(t.Context())
	go func() {
		defer close(done)
		evaluateFilesystem(blockCtx, func(context.Context) {
			close(started)
			<-release
		})
	}()
	t.Cleanup(func() {
		close(release)
		<-done
	})
	<-started
	cancel()
	// Wait until evaluateFilesystem's owner context is canceled so the admission
	// slot is occupied by an abandoned probe.
	<-blockCtx.Done()

	runner := New()
	env := slices.DeleteFunc(safeDirectoryTestEnv(t, ""), func(entry string) bool {
		return strings.HasPrefix(entry, "GIT_CONFIG_GLOBAL=") ||
			strings.HasPrefix(entry, "GIT_CONFIG_NOSYSTEM=") ||
			strings.HasPrefix(entry, "GIT_CONFIG_SYSTEM=")
	})
	runner.Env = append(slices.Clone(env), "GIT_CONFIG_SYSTEM="+systemCfg, "HOME="+home, "XDG_CONFIG_HOME="+xdg)

	// Because global config evaluation is abandoned, system trust must not be
	// forwarded on its own (global config revoked /system).
	cmd := runner.Command(t.Context(), dir, "status")
	assert.Empty(t, gitConfigValues(strings.Join(cmd.Env, "\n"), "safe.directory"))
	assert.Empty(t, readSafeDirectories(t.Context(), runner.Env, dir))
}

func TestFailedCombinedGlobalReadDiscardsSystemTrust(t *testing.T) {
	dir := t.TempDir()
	systemCfg := filepath.Join(dir, "system")
	home := filepath.Join(dir, "home")
	xdg := filepath.Join(dir, "xdg")
	extra := filepath.Join(dir, "extra")
	require.NoError(t, os.MkdirAll(filepath.Join(xdg, "git"), 0o700))
	require.NoError(t, os.MkdirAll(home, 0o700))
	require.NoError(t, os.WriteFile(systemCfg, []byte("[safe]\n directory = /system\n"), 0o600))
	require.NoError(t, os.WriteFile(extra, []byte("[safe]\n directory =\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(xdg, "git", "config"), []byte("[include]\n path = "+filepath.ToSlash(extra)+"\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(home, ".gitconfig"), []byte("[safe]\n directory = /after\n"), 0o600))

	env := slices.DeleteFunc(safeDirectoryTestEnv(t, ""), func(entry string) bool {
		return strings.HasPrefix(entry, "GIT_CONFIG_GLOBAL=") ||
			strings.HasPrefix(entry, "GIT_CONFIG_NOSYSTEM=") ||
			strings.HasPrefix(entry, "GIT_CONFIG_SYSTEM=")
	})
	env = append(env, "GIT_CONFIG_SYSTEM="+systemCfg, "HOME="+home, "XDG_CONFIG_HOME="+xdg)

	// Warm a runner cache while TMPDIR is healthy so global scope has readWithGit=true.
	warmRunner := New()
	warmRunner.Env = slices.Clone(env)
	for range 2 {
		assert.Equal(t, []string{"/system", "", "/after"}, warmRunner.trust.read(t.Context(), warmRunner.Env, dir))
	}

	// Point os.TempDir at a missing path so os.CreateTemp fails on combined global reads.
	missingTmp := filepath.Join(dir, "no-such-tmp")
	t.Setenv("TMPDIR", missingTmp)
	t.Setenv("TMP", missingTmp)
	t.Setenv("TEMP", missingTmp)

	coldRunner := New()
	coldRunner.Env = slices.Clone(env)
	assert.Empty(t, gitConfigValues(strings.Join(coldRunner.Command(t.Context(), dir, "status").Env, "\n"), "safe.directory"))
	assert.Empty(t, gitConfigValues(strings.Join(warmRunner.Command(t.Context(), dir, "status").Env, "\n"), "safe.directory"))
	assert.Empty(t, readSafeDirectories(t.Context(), env, dir))
}

func TestRelativeTempDirPreservesHomeRevocation(t *testing.T) {
	base := t.TempDir()
	workDir := filepath.Join(base, "work")
	repoDir := filepath.Join(base, "other-repo")
	relTmp := filepath.Join(workDir, "reltmp")
	systemCfg := filepath.Join(base, "system")
	home := filepath.Join(base, "home")
	xdg := filepath.Join(base, "xdg")
	extra := filepath.Join(base, "extra")
	for _, d := range []string{workDir, repoDir, relTmp, home, filepath.Join(xdg, "git")} {
		require.NoError(t, os.MkdirAll(d, 0o700))
	}
	require.NoError(t, os.WriteFile(systemCfg, []byte("[safe]\n directory = /revoked\n"), 0o600))
	require.NoError(t, os.WriteFile(extra, []byte("[safe]\n directory = /from-xdg\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(xdg, "git", "config"), []byte("[include]\n path = "+filepath.ToSlash(extra)+"\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(home, ".gitconfig"), []byte("[safe]\n directory =\n"), 0o600))

	t.Chdir(workDir)
	t.Setenv("TMPDIR", "reltmp")
	t.Setenv("TMP", "reltmp")
	t.Setenv("TEMP", "reltmp")

	env := slices.DeleteFunc(safeDirectoryTestEnv(t, ""), func(entry string) bool {
		key, _, _ := strings.Cut(entry, "=")
		return strings.EqualFold(key, "GIT_CONFIG_GLOBAL") ||
			strings.EqualFold(key, "GIT_CONFIG_NOSYSTEM") ||
			strings.EqualFold(key, "GIT_CONFIG_SYSTEM") ||
			strings.EqualFold(key, "HOME") ||
			strings.EqualFold(key, "XDG_CONFIG_HOME")
	})
	env = append(env, "GIT_CONFIG_SYSTEM="+systemCfg, "HOME="+home, "XDG_CONFIG_HOME="+xdg)

	runner := New()
	runner.Env = slices.Clone(env)
	for range 3 {
		cmd := runner.Command(t.Context(), repoDir, "status")
		assert.Equal(t, []string{"/revoked", "/from-xdg", ""}, gitConfigValues(strings.Join(cmd.Env, "\n"), "safe.directory"))
	}
	assert.Equal(t, []string{"/revoked", "/from-xdg", ""}, readSafeDirectories(t.Context(), env, repoDir))

	leftovers, err := os.ReadDir(relTmp)
	require.NoError(t, err)
	assert.Empty(t, leftovers)

	if runtime.GOOS != "windows" {
		realParent := filepath.Join(workDir, "real-tmp-parent")
		realSub := filepath.Join(realParent, "sub")
		require.NoError(t, os.MkdirAll(realSub, 0o700))
		require.NoError(t, os.Symlink(realSub, filepath.Join(workDir, "tmp-link")))
		t.Setenv("TMPDIR", filepath.Join("tmp-link", ".."))
		assert.Equal(t, []string{"/revoked", "/from-xdg", ""}, readSafeDirectories(t.Context(), env, repoDir))
	}
}

func TestGlobalConfigDiscovery(t *testing.T) {
	baseEnv := func(t *testing.T, systemCfg string) []string {
		t.Helper()
		env := slices.DeleteFunc(safeDirectoryTestEnv(t, ""), func(entry string) bool {
			key, _, _ := strings.Cut(entry, "=")
			return strings.EqualFold(key, "GIT_CONFIG_GLOBAL") ||
				strings.EqualFold(key, "GIT_CONFIG_NOSYSTEM") ||
				strings.EqualFold(key, "GIT_CONFIG_SYSTEM") ||
				strings.EqualFold(key, "HOME") ||
				strings.EqualFold(key, "HOMEDRIVE") ||
				strings.EqualFold(key, "HOMEPATH") ||
				strings.EqualFold(key, "USERPROFILE") ||
				strings.EqualFold(key, "XDG_CONFIG_HOME")
		})
		return append(env, "GIT_CONFIG_SYSTEM="+systemCfg)
	}

	t.Run("git var exit codes", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("requires POSIX wrapper script")
		}
		realGit, err := exec.LookPath("git")
		require.NoError(t, err)

		dir := t.TempDir()
		systemCfg := filepath.Join(dir, "system")
		home := filepath.Join(dir, "home")
		xdg := filepath.Join(dir, "xdg")
		require.NoError(t, os.MkdirAll(home, 0o700))
		require.NoError(t, os.MkdirAll(filepath.Join(xdg, "git"), 0o700))
		require.NoError(t, os.WriteFile(systemCfg, []byte("[safe]\n directory = /system\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(xdg, "git", "config"), []byte("[safe]\n directory =\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(home, ".gitconfig"), []byte("[safe]\n directory = /home\n"), 0o600))

		binDir := t.TempDir()
		wrapper := filepath.Join(binDir, "git")
		script := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = \"var\" ] && [ \"$2\" = \"GIT_CONFIG_GLOBAL\" ]; then\n  echo 'fatal: simulated discovery failure' >&2\n  exit \"$PROBE_EXIT\"\nfi\nif [ \"$1\" = \"status\" ]; then\n  echo 'fatal: detected dubious ownership in repository' >&2\n  exit 128\nfi\nexec %q \"$@\"\n", realGit)
		require.NoError(t, os.WriteFile(wrapper, []byte(script), 0o700))
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		env := append(baseEnv(t, systemCfg), "HOME="+home, "XDG_CONFIG_HOME="+xdg)
		t.Run("unknown variable uses both global files", func(t *testing.T) {
			runner := New()
			runner.Env = append(slices.Clone(env), "PROBE_EXIT=129")
			want := []string{"/system", "", "/home"}
			for range 2 {
				cmd := runner.Command(t.Context(), dir, "status")
				assert.Equal(t, want, gitConfigValues(strings.Join(cmd.Env, "\n"), "safe.directory"))
			}
			dirs, readErr := readSafeDirectoriesWithError(t.Context(), runner.Env, dir)
			require.NoError(t, readErr)
			assert.Equal(t, want, dirs)
		})

		env = append(env, "PROBE_EXIT=128")
		runner := New()
		runner.Env = slices.Clone(env)
		assert.Empty(t, gitConfigValues(strings.Join(runner.Command(t.Context(), dir, "status").Env, "\n"), "safe.directory"))
		assert.Empty(t, readSafeDirectories(t.Context(), env, dir))

		_, _, runErr := runner.Run(t.Context(), dir, nil, "status")
		require.Error(t, runErr)
		assert.True(t, IsExitCode(runErr, 128))
		require.ErrorIs(t, runErr, errGlobalReadFailed)
		msg := runErr.Error()
		assert.Contains(t, msg, "dubious ownership")
		assert.Contains(t, msg, "simulated discovery failure")
		assert.Less(t, strings.Index(msg, "dubious ownership"), strings.Index(msg, "simulated discovery failure"),
			"requested command stderr must precede the safe.directory discovery error")
	})

	t.Run("Windows home without git var", func(t *testing.T) {
		if runtime.GOOS != "windows" {
			t.Skip("requires Git for Windows HOME selection")
		}
		dir := t.TempDir()
		env, share, _ := trustHomeShare(t, baseEnv(t, filepath.Join(dir, "system")))
		// A parent component forces environment discovery even on newer Git.
		env = append(env, "XDG_CONFIG_HOME="+appendRawPath(share, "..", "xdg"))
		assert.Equal(t, []string{"/share"}, readSafeDirectories(t.Context(), env, dir))
		require.NoError(t, os.Rename(share, share+"-offline"))
		assert.Equal(t, []string{"/profile"}, readSafeDirectories(t.Context(), env, dir))
	})

	t.Run("malformed GIT_CONFIG_GLOBAL discards system trust and surfaces error", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("requires POSIX wrapper script")
		}
		realGit, err := exec.LookPath("git")
		require.NoError(t, err)

		dir := t.TempDir()
		systemCfg := filepath.Join(dir, "system")
		badGlobal := filepath.Join(dir, "bad-global")
		require.NoError(t, os.WriteFile(systemCfg, []byte("[safe]\n directory = /system\n"), 0o600))
		require.NoError(t, os.WriteFile(badGlobal, []byte("[broken\n"), 0o600))

		binDir := t.TempDir()
		wrapper := filepath.Join(binDir, "git")
		script := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = \"status\" ]; then\n  echo 'fatal: detected dubious ownership in repository' >&2\n  exit 128\nfi\nexec %q \"$@\"\n", realGit)
		require.NoError(t, os.WriteFile(wrapper, []byte(script), 0o700))
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		env := append(baseEnv(t, systemCfg), "GIT_CONFIG_GLOBAL="+badGlobal)
		dirs, readErr := readSafeDirectoriesWithError(t.Context(), env, dir)
		assert.Empty(t, dirs)
		require.ErrorIs(t, readErr, errGlobalReadFailed)

		runner := New()
		runner.Env = slices.Clone(env)
		for range 2 {
			assert.Empty(t, gitConfigValues(strings.Join(runner.Command(t.Context(), dir, "status").Env, "\n"), "safe.directory"))
			_, _, runErr := runner.Run(t.Context(), dir, nil, "status")
			require.Error(t, runErr)
			assert.True(t, IsExitCode(runErr, 128))
			require.ErrorIs(t, runErr, errGlobalReadFailed)
			msg := runErr.Error()
			assert.Contains(t, msg, "dubious ownership")
			assert.Contains(t, msg, "bad config line")
			assert.Less(t, strings.Index(msg, "dubious ownership"), strings.Index(msg, "bad config line"))
		}
	})

	t.Run("corrupted GIT_CONFIG_GLOBAL resets trust when NullGlobalConfig or NoSystemConfig is false", func(t *testing.T) {
		dir := t.TempDir()
		systemCfg := filepath.Join(dir, "system")
		home := filepath.Join(dir, "home")
		override := filepath.Join(dir, "override")
		require.NoError(t, os.MkdirAll(home, 0o700))
		require.NoError(t, os.WriteFile(systemCfg, []byte("[safe]\n directory =\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(home, ".gitconfig"), []byte("[safe]\n directory = /home-trusted\n"), 0o600))
		require.NoError(t, os.WriteFile(override, []byte("[safe]\n directory =\n"), 0o600))

		env := append(baseEnv(t, systemCfg), "HOME="+home, "GIT_CONFIG_GLOBAL="+override)
		for _, tc := range []struct {
			name             string
			noSystemConfig   bool
			nullGlobalConfig bool
			wantSafeDirs     []string
		}{
			{name: "both disabled", noSystemConfig: true, nullGlobalConfig: true, wantSafeDirs: nil},
			{name: "system active", noSystemConfig: false, nullGlobalConfig: true, wantSafeDirs: []string{""}},
			{name: "global active", noSystemConfig: true, nullGlobalConfig: false, wantSafeDirs: []string{""}},
			{name: "both active", noSystemConfig: false, nullGlobalConfig: false, wantSafeDirs: []string{""}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				require.NoError(t, os.WriteFile(override, []byte("[safe]\n directory =\n"), 0o600))
				runner := New()
				runner.Env = slices.Clone(env)
				runner.NoSystemConfig = tc.noSystemConfig
				runner.NullGlobalConfig = tc.nullGlobalConfig

				// Warm the runner cache twice while override is valid.
				for range 2 {
					assert.Equal(t, []string{"", ""}, gitConfigValues(strings.Join(runner.Command(t.Context(), dir, "status").Env, "\n"), "safe.directory"))
				}

				// Corrupt GIT_CONFIG_GLOBAL: StripEnv removes GIT_CONFIG_GLOBAL,
				// so when NullGlobalConfig is false Git reads ~/.gitconfig unless
				// safe.directory is explicitly reset at command scope.
				require.NoError(t, os.WriteFile(override, []byte("[broken\n"), 0o600))
				assert.Equal(t, tc.wantSafeDirs, gitConfigValues(strings.Join(runner.Command(t.Context(), dir, "status").Env, "\n"), "safe.directory"))
			})
		}
	})

	t.Run("disappearing wrapper exit 1 discards system trust and surfaces error", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("requires POSIX wrapper script")
		}
		realGit, err := exec.LookPath("git")
		require.NoError(t, err)

		dir := t.TempDir()
		systemCfg := filepath.Join(dir, "system")
		home := filepath.Join(dir, "home")
		xdg := filepath.Join(dir, "xdg")
		require.NoError(t, os.MkdirAll(home, 0o700))
		require.NoError(t, os.MkdirAll(filepath.Join(xdg, "git"), 0o700))
		require.NoError(t, os.WriteFile(systemCfg, []byte("[safe]\n directory = /system\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(xdg, "git", "config"), []byte("[safe]\n directory = /xdg\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(home, ".gitconfig"), []byte("[safe]\n directory =\n"), 0o600))

		binDir := t.TempDir()
		wrapper := filepath.Join(binDir, "git")
		// Delete the temporary wrapper file right before real git reads it so
		// git config --file exits 1 (missing file).
		script := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = \"config\" ] && [ \"$2\" = \"--file\" ]; then\n  case \"$3\" in\n    *kit-gitconfig-*) rm -f \"$3\" ;;\n  esac\nfi\nif [ \"$1\" = \"status\" ]; then\n  echo 'fatal: detected dubious ownership in repository' >&2\n  exit 128\nfi\nexec %q \"$@\"\n", realGit)
		require.NoError(t, os.WriteFile(wrapper, []byte(script), 0o700))
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		env := append(baseEnv(t, systemCfg), "HOME="+home, "XDG_CONFIG_HOME="+xdg)
		dirs, readErr := readSafeDirectoriesWithError(t.Context(), env, dir)
		assert.Empty(t, dirs)
		require.ErrorIs(t, readErr, errGlobalReadFailed)

		runner := New()
		runner.Env = slices.Clone(env)
		assert.Empty(t, gitConfigValues(strings.Join(runner.Command(t.Context(), dir, "status").Env, "\n"), "safe.directory"))

		_, _, runErr := runner.Run(t.Context(), dir, nil, "status")
		require.Error(t, runErr)
		assert.True(t, IsExitCode(runErr, 128))
		require.ErrorIs(t, runErr, errGlobalReadFailed)
		assert.Contains(t, runErr.Error(), "exit status 1")
		assert.Contains(t, runErr.Error(), "dubious ownership")

		// Even when NoSystemConfig is false, a failed global read clears
		// safe.directory at command scope so revoked system trust is not used.
		systemRunner := runner
		systemRunner.NoSystemConfig = false
		assert.Equal(t, []string{""}, gitConfigValues(strings.Join(systemRunner.Command(t.Context(), dir, "status").Env, "\n"), "safe.directory"))
	})

	t.Run("no global paths configured preserves system trust", func(t *testing.T) {
		dir := t.TempDir()
		systemCfg := filepath.Join(dir, "system")
		require.NoError(t, os.WriteFile(systemCfg, []byte("[safe]\n directory = /system\n"), 0o600))

		env := baseEnv(t, systemCfg)
		runner := New()
		runner.Env = slices.Clone(env)
		for range 3 {
			assert.Equal(t, []string{"/system"}, runner.trust.read(t.Context(), runner.Env, dir))
		}
		assert.Equal(t, []string{"/system"}, gitConfigValues(strings.Join(runner.Command(t.Context(), dir, "status").Env, "\n"), "safe.directory"))
	})
}

func TestUnreachableGlobalConfigPreservesSystemTrust(t *testing.T) {
	baseEnv := func(t *testing.T, systemCfg string) []string {
		t.Helper()
		env := slices.DeleteFunc(safeDirectoryTestEnv(t, ""), func(entry string) bool {
			key, _, _ := strings.Cut(entry, "=")
			return strings.EqualFold(key, "GIT_CONFIG_GLOBAL") ||
				strings.EqualFold(key, "GIT_CONFIG_NOSYSTEM") ||
				strings.EqualFold(key, "GIT_CONFIG_SYSTEM") ||
				strings.EqualFold(key, "HOME") ||
				strings.EqualFold(key, "XDG_CONFIG_HOME")
		})
		return append(env, "GIT_CONFIG_SYSTEM="+systemCfg)
	}

	t.Run("XDG_CONFIG_HOME is not a directory", func(t *testing.T) {
		dir := t.TempDir()
		systemCfg := filepath.Join(dir, "system")
		home := filepath.Join(dir, "home")
		require.NoError(t, os.MkdirAll(home, 0o700))
		require.NoError(t, os.WriteFile(systemCfg, []byte("[safe]\n directory = /system\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(home, ".gitconfig"), []byte("[safe]\n directory = /home\n"), 0o600))

		xdg := filepath.Join(dir, "not-a-dir")
		require.NoError(t, os.WriteFile(xdg, nil, 0o600))
		if runtime.GOOS != "windows" {
			xdg = "/dev/null"
		}

		runner := New()
		runner.Env = append(baseEnv(t, systemCfg), "HOME="+home, "XDG_CONFIG_HOME="+xdg)
		for range 3 {
			assert.Equal(t, []string{"/system", "/home"}, runner.trust.read(t.Context(), runner.Env, dir))
		}
		cmd := runner.Command(t.Context(), dir, "status")
		assert.Equal(t, []string{"/system", "/home"}, gitConfigValues(strings.Join(cmd.Env, "\n"), "safe.directory"))
	})

	t.Run("unreadable HOME directory", func(t *testing.T) {
		dir := t.TempDir()
		systemCfg := filepath.Join(dir, "system")
		home := filepath.Join(dir, "unreadable-home")
		require.NoError(t, os.MkdirAll(home, 0o700))
		require.NoError(t, os.WriteFile(systemCfg, []byte("[safe]\n directory = /system\n"), 0o600))
		require.NoError(t, os.Chmod(home, 0o000))
		t.Cleanup(func() { _ = os.Chmod(home, 0o700) })

		if _, err := os.Stat(filepath.Join(home, ".gitconfig")); !errors.Is(err, os.ErrPermission) {
			t.Skip("filesystem does not enforce 0000 directory permissions for current user")
		}

		runner := New()
		runner.Env = append(baseEnv(t, systemCfg), "HOME="+home)
		for range 3 {
			assert.Equal(t, []string{"/system"}, runner.trust.read(t.Context(), runner.Env, dir))
		}
		cmd := runner.Command(t.Context(), dir, "status")
		assert.Equal(t, []string{"/system"}, gitConfigValues(strings.Join(cmd.Env, "\n"), "safe.directory"))
	})

	t.Run("unreadable gitconfig file", func(t *testing.T) {
		dir := t.TempDir()
		systemCfg := filepath.Join(dir, "system")
		home := filepath.Join(dir, "home")
		gitconfig := filepath.Join(home, ".gitconfig")
		require.NoError(t, os.MkdirAll(home, 0o700))
		require.NoError(t, os.WriteFile(systemCfg, []byte("[safe]\n directory = /system\n"), 0o600))
		require.NoError(t, os.WriteFile(gitconfig, []byte("[safe]\n directory = /home\n"), 0o600))
		require.NoError(t, os.Chmod(gitconfig, 0o000))
		t.Cleanup(func() { _ = os.Chmod(gitconfig, 0o600) })

		if f, err := os.Open(gitconfig); err == nil {
			_ = f.Close()
			t.Skip("filesystem does not enforce 0000 file permissions for current user")
		} else if !errors.Is(err, os.ErrPermission) {
			t.Skipf("unexpected open error: %v", err)
		}

		runner := New()
		runner.Env = append(baseEnv(t, systemCfg), "HOME="+home)
		for range 3 {
			assert.Equal(t, []string{"/system"}, runner.trust.read(t.Context(), runner.Env, dir))
		}
		cmd := runner.Command(t.Context(), dir, "status")
		assert.Equal(t, []string{"/system"}, gitConfigValues(strings.Join(cmd.Env, "\n"), "safe.directory"))
	})
}

func TestSafeDirectoryFingerprintStreaming(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gitconfig")
	env := safeDirectoryTestEnv(t, path)
	fingerprint := func() ([32]byte, error) {
		snapshot, err := readSafeDirectorySnapshot(t.Context(), env, "", "global", safeDirectoryScope{paths: []string{path}})
		return snapshot.fingerprint, err
	}
	missing, err := fingerprint()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, []byte(strings.Repeat("# comment\n", 1<<15)), 0o600))
	before, err := fingerprint()
	require.NoError(t, err)
	again, err := fingerprint()
	require.NoError(t, err)
	assert.Equal(t, before, again)
	assert.NotEqual(t, missing, before)
	require.NoError(t, os.WriteFile(path, []byte(strings.Repeat("# changed\n", 1<<15)), 0o600))
	after, err := fingerprint()
	require.NoError(t, err)
	assert.NotEqual(t, before, after)
	require.NoError(t, os.Remove(path))
	after, err = fingerprint()
	require.NoError(t, err)
	assert.Equal(t, missing, after)
}

func extendTrustProbeTimeout(t *testing.T) {
	t.Helper()
	originalTimeout := safeDirectoryProbeTimeout
	safeDirectoryProbeTimeout = 30 * time.Second
	t.Cleanup(func() { safeDirectoryProbeTimeout = originalTimeout })
}

func trustTrace(t *testing.T, path string) func(int) {
	t.Helper()
	count := func() int {
		contents, err := os.ReadFile(path)
		if !os.IsNotExist(err) {
			require.NoError(t, err)
		}
		return strings.Count(string(contents), "built-in:")
	}
	previous := count()
	return func(increment int) {
		t.Helper()
		actual := count()
		assert.Equal(t, previous+increment, actual)
		previous = actual
	}
}

func TestRunnerWithEnvKeepsIndependentTrustCaches(t *testing.T) {
	extendTrustProbeTimeout(t)
	dir := t.TempDir()
	config, otherConfig := filepath.Join(dir, "global"), filepath.Join(dir, "other")
	trace := filepath.Join(dir, "trace")
	require.NoError(t, os.WriteFile(config, []byte("[safe]\n directory = /original\n"), 0o600))
	require.NoError(t, os.WriteFile(otherConfig, []byte("[safe]\n directory = /other\n"), 0o600))
	runner := New()
	runner.Env = append(safeDirectoryTestEnv(t, config), "GIT_CONFIG_NOSYSTEM=1", "GIT_TRACE="+filepath.ToSlash(trace))
	checkTrace := trustTrace(t, trace)
	check := func(r Runner, want string, probes int) {
		t.Helper()
		out, err := r.Output(t.Context(), dir, "config", "--get-all", "safe.directory")
		require.NoError(t, err)
		assert.Equal(t, want+"\n", string(out))
		checkTrace(probes)
	}
	check(runner, "/original", 1)
	check(runner, "/original", 2)
	check(runner, "/original", 0)
	env := append(slices.Clone(runner.Env), "GIT_CONFIG_GLOBAL="+otherConfig)
	other := runner.WithEnv(env)
	// WithEnv takes a snapshot, so later caller edits cannot change it.
	env[len(env)-1] = "GIT_CONFIG_GLOBAL=" + config
	check(other, "/other", 1)
	check(other, "/other", 2)
	check(other, "/other", 0)
	check(runner, "/original", 0)
	require.NoError(t, os.WriteFile(otherConfig, []byte("[safe]\n directory = /edited\n"), 0o600))
	check(other, "/edited", 1)
	check(other, "/edited", 0)
	check(runner, "/original", 0)
}

func trustHomeShare(t *testing.T, env []string) ([]string, string, string) {
	t.Helper()
	dir := t.TempDir()
	share, profile := filepath.Join(dir, "share"), filepath.Join(dir, "profile")
	for _, home := range []string{share, profile} {
		require.NoError(t, os.Mkdir(home, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(home, ".gitconfig"), []byte("[safe]\n directory = /"+filepath.Base(home)+"\n"), 0o600))
	}
	env = slices.DeleteFunc(env, func(entry string) bool {
		key, _, _ := strings.Cut(entry, "=")
		return strings.EqualFold(key, "HOME") || strings.EqualFold(key, "GIT_CONFIG_GLOBAL") || strings.EqualFold(key, "XDG_CONFIG_HOME")
	})
	drive := filepath.VolumeName(share)
	env = append(env, "GIT_CONFIG_NOSYSTEM=1", "HOMEDRIVE="+drive, "HOMEPATH="+strings.TrimPrefix(share, drive), "USERPROFILE="+profile)
	return env, share, profile
}

func TestCachedTrustWithGitConfig(t *testing.T) {
	extendTrustProbeTimeout(t)
	for _, mode := range []string{"file", "empty"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			config, trace := filepath.Join(dir, "global"), filepath.Join(dir, "trace")
			require.NoError(t, os.WriteFile(config, []byte("[safe]\n directory = *\n"), 0o600))
			runner := New()
			runner.Env = safeDirectoryTestEnv(t, config)
			init := gitCommand(t.Context(), true, "init", dir)
			init.Env = runner.Env
			require.NoError(t, init.Run())
			control := New()
			control.Env = runner.Env
			trusted := control.Command(t.Context(), dir, "status")
			trusted.Env = append(trusted.Env, "GIT_TEST_ASSUME_DIFFERENT_OWNER=1")
			require.NoError(t, trusted.Run())
			value := config
			if mode == "empty" {
				value = ""
			}
			runner.Env = append(runner.Env, "GIT_CONFIG="+value, "GIT_TRACE="+filepath.ToSlash(trace))
			checkTrace := trustTrace(t, trace)
			for range 3 {
				cmd := runner.Command(t.Context(), dir, "status")
				assert.Empty(t, gitConfigValue(strings.Join(cmd.Env, "\n"), "safe.directory"))
				checkTrace(2)
				cmd.Env = append(cmd.Env, "GIT_TEST_ASSUME_DIFFERENT_OWNER=1")
				output, err := cmd.CombinedOutput()
				require.Error(t, err)
				assert.Contains(t, string(output), "detected dubious ownership")
				checkTrace(0)
			}
		})
	}
}

func TestCachedTrust(t *testing.T) {
	extendTrustProbeTimeout(t)
	for _, tc := range []struct {
		name, noSystem string
	}{{"no system 0", "0"}, {"no system 1", "1"}} {
		t.Run(tc.name, func(t *testing.T) {
			noSystem := tc.noSystem
			dir := t.TempDir()
			config, otherConfig := filepath.Join(dir, "config..old"), filepath.Join(dir, "other")
			trace := filepath.Join(dir, "trace")
			require.NoError(t, os.WriteFile(config, []byte("[safe]\n directory = /trusted\n"), 0o600))
			require.NoError(t, os.WriteFile(otherConfig, []byte("[safe]\n directory = /other\n"), 0o600))
			runner := New()
			runner.Env = append(safeDirectoryTestEnv(t, config), "GIT_TRACE="+filepath.ToSlash(trace), "GIT_CONFIG_NOSYSTEM="+noSystem, "HOME="+dir+"/unused/..\n", "XDG_CONFIG_HOME="+dir+"/unused/..\r")
			system, _ := envValue(runner.Env, "GIT_CONFIG_SYSTEM")
			if noSystem == "0" {
				system = filepath.Dir(system) + "/unused/../" + filepath.Base(system)
			} else {
				system = "/inactive\nconfig\r"
			}
			runner.Env = append(runner.Env, "GIT_CONFIG_SYSTEM="+system)
			other := runner
			other.Env = append(append([]string(nil), runner.Env...), "GIT_CONFIG_GLOBAL="+otherConfig)
			checkTrace := trustTrace(t, trace)
			check := func(r Runner, want string, increment int) {
				assert.Equal(t, []string{want}, r.trust.read(t.Context(), r.Env, dir))
				checkTrace(increment)
			}
			baseline := 2
			if noSystem == "1" {
				baseline = 1
			}
			check(runner, "/trusted", baseline)
			check(other, "/other", baseline)
			check(runner, "/trusted", 2*baseline)
			check(other, "/other", baseline)
			check(runner, "/trusted", 0)
			var calls sync.WaitGroup
			start := make(chan struct{})
			for range 8 {
				calls.Go(func() {
					<-start
					for range 2 {
						cmd := runner.Command(t.Context(), dir, "status")
						assert.Equal(t, "/trusted", gitConfigValue(strings.Join(cmd.Env, "\n"), "safe.directory"))
					}
				})
			}
			close(start)
			calls.Wait()
			check(runner, "/trusted", 0)
			require.NoError(t, os.WriteFile(config, []byte("[safe]\n directory = /trusted\n"), 0o600))
			check(runner, "/trusted", 0)
			check(runner.WithConfig("gc.auto", "1"), "/trusted", 0)
			fresh := New()
			fresh.Env = runner.Env
			check(fresh, "/trusted", baseline)
		})
	}
	t.Run("discovery recovery", func(t *testing.T) {
		for _, mode := range []string{"deleted directory", "repaired config"} {
			t.Run(mode, func(t *testing.T) {
				dir := t.TempDir()
				config, trace := filepath.Join(dir, "global"), filepath.Join(dir, "trace")
				require.NoError(t, os.WriteFile(config, []byte("[safe]\n directory = /trusted\n"), 0o600))
				runner := New()
				runner.Env = append(safeDirectoryTestEnv(t, config), "GIT_TRACE="+filepath.ToSlash(trace))
				bad := filepath.Join(dir, "bad")
				var original []byte
				if mode == "repaired config" {
					cmd := gitCommand(t.Context(), true, "init", bad)
					cmd.Env = runner.Env
					require.NoError(t, cmd.Run())
					var err error
					original, err = os.ReadFile(filepath.Join(bad, ".git", "config"))
					require.NoError(t, err)
				}
				require.NoError(t, os.WriteFile(trace, nil, 0o600))
				checkTrace := trustTrace(t, trace)
				check := func(cwd string, want []string, increment int) {
					assert.Equal(t, want, runner.trust.read(t.Context(), runner.Env, cwd))
					checkTrace(increment)
				}
				check(dir, []string{"/trusted"}, 2)
				if mode == "deleted directory" {
					require.NoError(t, os.Mkdir(bad, 0o700))
					require.NoError(t, os.Remove(bad))
					check(bad, nil, 0)
				} else {
					require.NoError(t, os.WriteFile(filepath.Join(bad, ".git", "config"), append(slices.Clone(original), []byte("\n[core]\n autocrlf = garbage\n")...), 0o600))
					check(bad, []string{"/trusted"}, 3)
					check(bad, []string{"/trusted"}, 3)
					require.NoError(t, os.WriteFile(filepath.Join(bad, ".git", "config"), original, 0o600))
				}
				check(dir, []string{"/trusted"}, 4)
				check(dir, []string{"/trusted"}, 0)
				require.NoError(t, os.WriteFile(config, []byte("[safe]\n directory = /updated\n"), 0o600))
				check(dir, []string{"/updated"}, 1)
			})
		}
	})
	t.Run("global selection", func(t *testing.T) {
		dir := t.TempDir()
		home, xdg := filepath.Join(dir, "home"), filepath.Join(dir, "xdg")
		user, fallback := filepath.Join(home, ".gitconfig"), filepath.Join(xdg, "git", "config")
		for _, path := range []string{user, fallback} {
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		}
		require.NoError(t, os.WriteFile(user, []byte("[safe]\n directory = /home\n directory =\n directory = /after\n"), 0o600))
		require.NoError(t, os.WriteFile(fallback, []byte("[safe]\n directory = /xdg\n"), 0o600))
		runner := New()
		runner.Env = slices.DeleteFunc(safeDirectoryTestEnv(t, ""), func(entry string) bool { return strings.HasPrefix(entry, "GIT_CONFIG_GLOBAL=") })
		runner.Env = append(runner.Env, "HOME="+home, "XDG_CONFIG_HOME="+xdg, "GIT_CONFIG_NOSYSTEM=1")
		for range 3 {
			assert.Equal(t, []string{"/xdg", "/home", "", "/after"}, runner.trust.read(t.Context(), runner.Env, dir))
		}
		require.NoError(t, os.WriteFile(user, []byte("[safe]\n directory = /home\n"), 0o600))
		for range 2 {
			assert.Equal(t, []string{"/xdg", "/home"}, runner.trust.read(t.Context(), runner.Env, dir))
		}
		require.NoError(t, os.WriteFile(fallback, []byte("[safe]\n directory = /xdg-updated\n"), 0o600))
		assert.Equal(t, []string{"/xdg-updated", "/home"}, runner.trust.read(t.Context(), runner.Env, dir))
		require.NoError(t, os.Remove(user))
		assert.Equal(t, []string{"/xdg-updated"}, runner.trust.read(t.Context(), runner.Env, dir))
		require.NoError(t, os.WriteFile(user, []byte("[safe]\n directory = /preferred\n"), 0o600))
		assert.Equal(t, []string{"/xdg-updated", "/preferred"}, runner.trust.read(t.Context(), runner.Env, dir))
		require.NoError(t, os.Remove(user))
		require.NoError(t, os.Remove(fallback))
		assert.Empty(t, runner.trust.read(t.Context(), runner.Env, dir))
	})
	t.Run("GIT_CONFIG suppresses global forwarding without GIT_CONFIG_GLOBAL", func(t *testing.T) {
		dir := t.TempDir()
		home, xdg := filepath.Join(dir, "home"), filepath.Join(dir, "xdg")
		user, fallback := filepath.Join(home, ".gitconfig"), filepath.Join(xdg, "git", "config")
		for _, path := range []string{user, fallback} {
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		}
		require.NoError(t, os.WriteFile(user, []byte("[safe]\n directory = /home\n"), 0o600))
		require.NoError(t, os.WriteFile(fallback, []byte("[safe]\n directory = /xdg\n"), 0o600))
		for _, gitConfig := range []string{"", filepath.Join(dir, "override")} {
			if gitConfig != "" {
				require.NoError(t, os.WriteFile(gitConfig, []byte("[user]\n name = Test\n"), 0o600))
			}
			runner := New()
			env := slices.DeleteFunc(safeDirectoryTestEnv(t, ""), func(entry string) bool {
				return strings.HasPrefix(entry, "GIT_CONFIG_GLOBAL=") || strings.HasPrefix(entry, "GIT_CONFIG=")
			})
			env = append(env, "HOME="+home, "XDG_CONFIG_HOME="+xdg, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG="+gitConfig)
			assert.Empty(t, runner.trust.read(t.Context(), env, dir))
		}
	})
	t.Run("HOME symlink parent traversal preserves real target", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlink creation requires privileges on Windows")
		}
		dir := t.TempDir()
		realParent := filepath.Join(dir, "real-parent")
		realSub := filepath.Join(realParent, "sub")
		require.NoError(t, os.MkdirAll(realSub, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(realParent, ".gitconfig"), []byte("[safe]\n directory = /from-real-parent\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".gitconfig"), []byte("[safe]\n directory = /from-lexical-parent\n"), 0o600))
		link := filepath.Join(dir, "link")
		require.NoError(t, os.Symlink(realSub, link))

		runner := New()
		env := slices.DeleteFunc(safeDirectoryTestEnv(t, ""), func(entry string) bool {
			return strings.HasPrefix(entry, "GIT_CONFIG_GLOBAL=")
		})
		env = append(env, "HOME="+link+"/..", "XDG_CONFIG_HOME="+filepath.Join(dir, "empty-xdg"), "GIT_CONFIG_NOSYSTEM=1")
		assert.Equal(t, []string{"/from-real-parent"}, runner.trust.read(t.Context(), env, dir))
	})
	t.Run("cross-file hasconfig include across XDG and .gitconfig", func(t *testing.T) {
		dir := t.TempDir()
		home, xdg := filepath.Join(dir, "home"), filepath.Join(dir, "xdg")
		require.NoError(t, os.MkdirAll(home, 0o700))
		require.NoError(t, os.MkdirAll(filepath.Join(xdg, "git"), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(xdg, "git", "inc.gitconfig"), []byte("[safe]\n directory = /middle\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(xdg, "git", "config"), []byte("[safe]\n directory = /first\n[includeIf \"hasconfig:remote.*.url:https://example.com/repo.git\"]\n path = inc.gitconfig\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(home, ".gitconfig"), []byte("[remote \"origin\"]\n url = https://example.com/repo.git\n[safe]\n directory =\n directory = /last\n"), 0o600))

		runner := New()
		env := slices.DeleteFunc(safeDirectoryTestEnv(t, ""), func(entry string) bool {
			return strings.HasPrefix(entry, "GIT_CONFIG_GLOBAL=")
		})
		env = append(env, "HOME="+home, "XDG_CONFIG_HOME="+xdg, "GIT_CONFIG_NOSYSTEM=1")
		for range 3 {
			assert.Equal(t, []string{"/first", "/middle", "", "/last"}, runner.trust.read(t.Context(), env, dir))
		}
	})
	t.Run("relative HOME with relative repo dir", func(t *testing.T) {
		dir := t.TempDir()
		repoDir := filepath.Join(dir, "repo")
		homeDir := filepath.Join(repoDir, "home")
		require.NoError(t, os.MkdirAll(filepath.Join(homeDir, ".config", "git"), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(homeDir, ".config", "git", "config"), []byte("[safe]\n directory = /rel-xdg\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(homeDir, ".gitconfig"), []byte("[safe]\n directory = /rel-home\n"), 0o600))

		t.Chdir(dir)
		runner := New()
		env := slices.DeleteFunc(safeDirectoryTestEnv(t, ""), func(entry string) bool {
			return strings.HasPrefix(entry, "GIT_CONFIG_GLOBAL=") || strings.HasPrefix(entry, "XDG_CONFIG_HOME=")
		})
		env = append(env, "HOME=home", "GIT_CONFIG_NOSYSTEM=1")
		assert.Equal(t, []string{"/rel-xdg", "/rel-home"}, runner.trust.read(t.Context(), env, "repo"))
	})
	t.Run("XDG only without HOME", func(t *testing.T) {
		dir := t.TempDir()
		xdg := filepath.Join(dir, "xdg")
		require.NoError(t, os.MkdirAll(filepath.Join(xdg, "git"), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(xdg, "git", "config"), []byte("[safe]\n directory = /xdg-only\n"), 0o600))
		runner := New()
		env := slices.DeleteFunc(safeDirectoryTestEnv(t, ""), func(entry string) bool {
			key, _, _ := strings.Cut(entry, "=")
			return strings.EqualFold(key, "GIT_CONFIG_GLOBAL") ||
				strings.EqualFold(key, "HOME") ||
				strings.EqualFold(key, "HOMEDRIVE") ||
				strings.EqualFold(key, "HOMEPATH") ||
				strings.EqualFold(key, "USERPROFILE") ||
				strings.EqualFold(key, "XDG_CONFIG_HOME")
		})
		env = append(env, "XDG_CONFIG_HOME="+xdg, "GIT_CONFIG_NOSYSTEM=1")
		for range 3 {
			assert.Equal(t, []string{"/xdg-only"}, runner.trust.read(t.Context(), env, dir))
		}
	})
	t.Run("relative symlinked dir with relative HOME", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("requires native Unix symlink parent traversal")
		}
		dir := t.TempDir()
		realParent := filepath.Join(dir, "real")
		realSub := filepath.Join(realParent, "sub")
		require.NoError(t, os.MkdirAll(realSub, 0o700))
		require.NoError(t, os.Symlink(realSub, filepath.Join(dir, "alias")))

		// Lexical parent decoy vs real symlink parent target.
		decoyHome := filepath.Join(dir, "home")
		realHome := filepath.Join(realParent, "home")
		for _, pair := range []struct {
			home, val string
		}{
			{decoyHome, "/decoy"},
			{realHome, "/real"},
		} {
			require.NoError(t, os.MkdirAll(filepath.Join(pair.home, ".config", "git"), 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(pair.home, ".config", "git", "config"), []byte("[safe]\n directory = "+pair.val+"-xdg\n"), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(pair.home, ".gitconfig"), []byte("[safe]\n directory = "+pair.val+"\n"), 0o600))
		}

		t.Chdir(dir)
		runner := New()
		env := slices.DeleteFunc(safeDirectoryTestEnv(t, ""), func(entry string) bool {
			return strings.HasPrefix(entry, "GIT_CONFIG_GLOBAL=") || strings.HasPrefix(entry, "XDG_CONFIG_HOME=")
		})
		env = append(env, "HOME=home", "GIT_CONFIG_NOSYSTEM=1")
		for range 3 {
			assert.Equal(t, []string{"/real-xdg", "/real"}, runner.trust.read(t.Context(), env, "alias/.."))
		}
	})
	t.Run("home share", func(t *testing.T) {
		if runtime.GOOS != "windows" {
			t.Skip("requires Git for Windows HOME selection")
		}
		dir := t.TempDir()
		runner := New()
		var share, profile string
		runner.Env, share, profile = trustHomeShare(t, safeDirectoryTestEnv(t, ""))
		read := func(want string) {
			assert.Equal(t, []string{want}, runner.trust.read(t.Context(), runner.Env, dir))
		}
		for range 3 {
			read("/share")
		}
		require.NoError(t, os.Rename(share, share+"-offline"))
		read("/profile")
		require.NoError(t, os.WriteFile(filepath.Join(profile, ".gitconfig"), []byte("[safe]\n directory = /updated\n"), 0o600))
		read("/updated")
		require.NoError(t, os.Rename(share+"-offline", share))
		read("/share")
	})
	t.Run("invalidation", func(t *testing.T) {
		dir := t.TempDir()
		config := filepath.Join(dir, "gitconfig")
		trace := filepath.Join(dir, "trace")
		realGit, err := exec.LookPath("git")
		require.NoError(t, err)
		bin := buildTestGit(t)
		t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
		runner := New()
		runner.Env = append(safeDirectoryTestEnv(t, config), "TRUST_TEST_TRACE="+trace, "TRUST_TEST_GIT="+realGit)
		read := func() []string {
			return runner.trust.read(t.Context(), runner.Env, dir)
		}
		assert.Empty(t, read())
		require.NoError(t, os.WriteFile(config, []byte("[safe]\n directory = /first\n"), 0o600))
		assert.Equal(t, []string{"/first"}, read())
		info, err := os.Stat(config)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(config, []byte("[safe]\n directory = /other\n"), 0o600))
		require.NoError(t, os.Chtimes(config, info.ModTime(), info.ModTime()))
		assert.Equal(t, []string{"/other"}, read())
		contents, err := os.ReadFile(trace)
		require.NoError(t, err)
		count := strings.Count(string(contents), "start\n")
		check := func(want []string, increment int) {
			assert.Equal(t, want, read())
			contents, err := os.ReadFile(trace)
			require.NoError(t, err)
			actual := strings.Count(string(contents), "start\n")
			assert.Equal(t, count+increment, actual)
			count = actual
		}
		require.NoError(t, os.WriteFile(config, []byte("[safe]\n directory = /untrusted\n[broken\n"), 0o600))
		check(nil, 2)
		check(nil, 1)
		require.NoError(t, os.WriteFile(config, []byte("[safe]\n directory = /repaired\n"), 0o600))
		check([]string{"/repaired"}, 1)
		check([]string{"/repaired"}, 1)
		check([]string{"/repaired"}, 0)
	})
	t.Run("includes", func(t *testing.T) {
		dir := t.TempDir()
		config := filepath.Join(dir, "gitconfig")
		trace := filepath.Join(dir, "trace")
		included := filepath.Join(dir, "included")
		require.NoError(t, os.WriteFile(config, []byte("[include]\n path = included\n"), 0o600))
		runner := New()
		runner.Env = append(safeDirectoryTestEnv(t, config), "GIT_TRACE="+filepath.ToSlash(trace))
		assert.Empty(t, runner.trust.read(t.Context(), runner.Env, dir))
		for _, trust := range []string{"/first", "/other"} {
			require.NoError(t, os.WriteFile(included, []byte("[safe]\n directory = "+trust+"\n"), 0o600))
			assert.Equal(t, []string{trust}, runner.trust.read(t.Context(), runner.Env, dir))
		}
		require.NoError(t, os.WriteFile(config, []byte("[includeIf \"onbranch:trusted\"]\n path = included\n"), 0o600))
		require.NoError(t, os.WriteFile(included, []byte("[safe]\n directory = /branch\n"), 0o600))
		_, err := runner.Output(t.Context(), dir, "init", "-b", "trusted")
		require.NoError(t, err)
		assert.Equal(t, []string{"/branch"}, runner.trust.read(t.Context(), runner.Env, dir))
		_, err = runner.Output(t.Context(), dir, "symbolic-ref", "HEAD", "refs/heads/other")
		require.NoError(t, err)
		assert.Empty(t, runner.trust.read(t.Context(), runner.Env, dir))
		checkTrace := trustTrace(t, trace)
		require.NoError(t, os.WriteFile(config, []byte("[safe]\n directory = /direct\n"), 0o600))
		for _, increment := range []int{1, 1, 0} {
			assert.Equal(t, []string{"/direct"}, runner.trust.read(t.Context(), runner.Env, dir))
			checkTrace(increment)
		}
	})
	t.Run("ambiguous paths", func(t *testing.T) {
		for _, tc := range []struct{ key, suffix, component string }{
			{"GIT_CONFIG_GLOBAL", "gitconfig", "sub"},
			{"GIT_CONFIG_GLOBAL", "config", "link/.."},
			{"GIT_CONFIG_GLOBAL", "config", "line\npart"},
			{"HOME", ".gitconfig", "line\npart"},
			{"XDG_CONFIG_HOME", "git/config", "line\npart"},
			{"GIT_CONFIG_SYSTEM", "config", "line\npart"},
			{"GIT_CONFIG_GLOBAL", "config", "line\rpart"},
			{"GIT_CONFIG_SYSTEM", "config", "line\rpart"},
		} {
			t.Run(tc.key+" "+strings.ReplaceAll(strings.ReplaceAll(tc.component, "\n", "LF"), "\r", "CR"), func(t *testing.T) {
				relative := tc.component == "sub"
				if !relative && runtime.GOOS == "windows" {
					t.Skip("requires native Unix path resolution")
				}
				dir := t.TempDir()
				cwd := dir
				target := filepath.Join(dir, tc.component)
				if tc.component == "link/.." {
					target = filepath.Join(dir, "target")
					require.NoError(t, os.MkdirAll(filepath.Join(target, "nested"), 0o700))
					require.NoError(t, os.Symlink(filepath.Join(target, "nested"), filepath.Join(dir, "link")))
				}
				actual, decoy := filepath.Join(target, tc.suffix), filepath.Join(dir, tc.suffix)
				if relative {
					actual, decoy, cwd = decoy, actual, target
				}
				for _, path := range []string{actual, decoy} {
					require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
					require.NoError(t, os.WriteFile(path, []byte("[safe]\n directory = /trusted\n"), 0o600))
				}
				raw := dir + "/" + tc.component
				if tc.key == "GIT_CONFIG_GLOBAL" || tc.key == "GIT_CONFIG_SYSTEM" {
					raw += "/" + tc.suffix
				}
				if relative {
					raw = tc.suffix
				}
				env := slices.DeleteFunc(safeDirectoryTestEnv(t, actual), func(entry string) bool { return strings.HasPrefix(entry, "GIT_CONFIG_GLOBAL=") })
				env = append(env, "HOME="+dir, "XDG_CONFIG_HOME="+filepath.Join(dir, "xdg"), tc.key+"="+raw)
				if tc.key == "GIT_CONFIG_SYSTEM" {
					env = append(env, "GIT_CONFIG_GLOBAL="+filepath.Join(dir, "absent"))
				}
				runner := New()
				if relative {
					env = append(env, "GIT_CONFIG_NOSYSTEM=1")
					runner.DisableSafeDirectoryForward = true
				}
				runner.Env = env
				if relative {
					_, err := runner.Output(t.Context(), dir, "init")
					require.NoError(t, err)
				}
				for range 3 {
					assert.Equal(t, []string{"/trusted"}, runner.trust.read(t.Context(), env, cwd))
				}
				require.NoError(t, os.WriteFile(actual, nil, 0o600))
				fresh := readSafeDirectories(t.Context(), env, cwd)
				assert.Empty(t, fresh)
				assert.Equal(t, fresh, runner.trust.read(t.Context(), env, cwd))
			})
		}
	})
}

func coordinatedTrustGit(t *testing.T) (Runner, chan chan struct{}) {
	t.Helper()
	extendTrustProbeTimeout(t)
	realGit, err := exec.LookPath("git")
	require.NoError(t, err)
	started := make(chan chan struct{}, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		release := make(chan struct{})
		started <- release
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(server.Close)
	bin := buildTestGit(t)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	config := filepath.Join(t.TempDir(), "gitconfig")
	require.NoError(t, os.WriteFile(config, []byte("[safe]\n directory = /trusted\n"), 0o600))
	runner := New()
	runner.Env = append(safeDirectoryTestEnv(t, config), "GIT_CONFIG_NOSYSTEM=1", "TRUST_TEST_URL="+server.URL, "TRUST_TEST_GIT="+realGit)
	return runner, started
}

func TestCachedTrustConcurrentEvaluation(t *testing.T) {
	for _, mode := range []string{"canceled fill", "canceled discovery", "competing environments", "reverted edit", "reverted missing", "home interruption"} {
		t.Run(mode, func(t *testing.T) {
			if mode == "home interruption" && runtime.GOOS != "windows" {
				t.Skip("requires Git for Windows HOME selection")
			}
			runner, started := coordinatedTrustGit(t)
			if mode == "home interruption" {
				dir := t.TempDir()
				var share string
				runner.Env, share, _ = trustHomeShare(t, runner.Env)
				trace := filepath.Join(dir, "trace")
				runner.Env = append(runner.Env, "GIT_TRACE="+filepath.ToSlash(trace), "TRUST_TEST_BLOCK_VAR=1", "TRUST_TEST_BLOCK_VAR_AFTER=1")
				result := make(chan []string, 1)
				read := func() { go func() { result <- runner.trust.read(t.Context(), runner.Env, dir) }() }
				read()
				close(<-started)
				close(<-started)
				close(<-started)
				assert.Equal(t, []string{"/share"}, <-result)
				read()
				before := <-started
				require.NoError(t, os.Rename(share, share+"-offline"))
				close(before)
				after := <-started
				require.NoError(t, os.Rename(share+"-offline", share))
				close(after)
				close(<-started)
				close(<-started)
				close(<-started)
				assert.Equal(t, []string{"/share"}, <-result)
				require.Nil(t, runner.trust.current.scopes)
				read()
				close(<-started)
				close(<-started)
				close(<-started)
				assert.Equal(t, []string{"/share"}, <-result)
				beforeTrace, err := os.ReadFile(trace)
				require.NoError(t, err)
				assert.Equal(t, []string{"/share"}, runner.trust.read(t.Context(), runner.Env, dir))
				afterTrace, err := os.ReadFile(trace)
				require.NoError(t, err)
				assert.Equal(t, beforeTrace, afterTrace)
				return
			}
			missing := mode == "reverted missing"
			if missing {
				config, _ := envValue(runner.Env, "GIT_CONFIG_GLOBAL")
				require.NoError(t, os.Remove(config))
			}

			if mode != "competing environments" {
				if strings.HasPrefix(mode, "reverted") {
					runner.Env = append(runner.Env, "TRUST_TEST_BLOCK_AFTER=1")
				}
				if mode == "canceled discovery" {
					runner.Env = append(runner.Env, "TRUST_TEST_BLOCK_VAR=1")
				}
				result := make(chan []string, 1)
				go func() { result <- runner.trust.read(t.Context(), runner.Env, "") }()
				close(<-started)
				if strings.HasPrefix(mode, "reverted") && !missing {
					close(<-started)
				}
				want := []string{"/trusted"}
				if missing {
					want = nil
				}
				assert.Equal(t, want, <-result)
				require.NotNil(t, runner.trust.current)
				if strings.HasPrefix(mode, "reverted") {
					config, _ := envValue(runner.Env, "GIT_CONFIG_GLOBAL")
					go func() { result <- runner.trust.read(t.Context(), runner.Env, "") }()
					if !missing {
						close(<-started)
						close(<-started)
					}
					assert.Equal(t, want, <-result)
					if !missing {
						require.NoError(t, os.Rename(config, config+".original"))
					}
					require.NoError(t, os.WriteFile(config, []byte("[safe]\n directory = /b\n"), 0o600))
					go func() { result <- runner.trust.read(t.Context(), runner.Env, "") }()
					close(<-started)
					after := <-started
					require.NoError(t, os.Remove(config))
					if !missing {
						require.NoError(t, os.Rename(config+".original", config))
					}
					close(after)
					assert.Equal(t, []string{"/b"}, <-result)
					go func() { result <- runner.trust.read(t.Context(), runner.Env, "") }()
					if !missing {
						close(<-started)
						close(<-started)
					}
					assert.Equal(t, want, <-result)
					return
				}
				if mode == "canceled fill" {
					config, _ := envValue(runner.Env, "GIT_CONFIG_GLOBAL")
					require.NoError(t, os.WriteFile(config, []byte(strings.Repeat("# comment\n", 1<<15)+"[safe]\n directory = /trusted\n"), 0o600))
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				go func() { result <- runner.trust.read(ctx, runner.Env, "") }()
				<-started
				safeDirectoryFilesystem.mu.Lock()
				pending := safeDirectoryFilesystem.done
				safeDirectoryFilesystem.mu.Unlock()
				cancel()
				assert.Empty(t, <-result)
				assert.Nil(t, runner.trust.current.scopes)
				// Cancellation returns before the filesystem check and its Git
				// process finish. Let them release admission before testing reuse.
				if pending != nil {
					<-pending
				}
				go func() { result <- runner.trust.read(t.Context(), runner.Env, "") }()
				close(<-started)
				if mode == "canceled discovery" {
					close(<-started)
				}
				assert.Equal(t, []string{"/trusted"}, <-result)
				return
			}
			other := runner
			config := filepath.Join(t.TempDir(), "gitconfig")
			require.NoError(t, os.WriteFile(config, []byte("[safe]\n directory = /other\n"), 0o600))
			other.Env = append(append([]string(nil), runner.Env...), "GIT_CONFIG_GLOBAL="+config)
			one, two := make(chan []string, 1), make(chan []string, 1)
			go func() { one <- runner.trust.read(t.Context(), runner.Env, "") }()
			close(<-started)
			assert.Equal(t, []string{"/trusted"}, <-one)
			go func() { one <- runner.trust.read(t.Context(), runner.Env, "") }()
			first := <-started
			go func() { two <- other.trust.read(t.Context(), other.Env, "") }()
			close(first)
			assert.Equal(t, []string{"/trusted"}, <-one)
			second := <-started
			close(second)
			assert.Equal(t, []string{"/other"}, <-two)
			go func() { one <- runner.trust.read(t.Context(), runner.Env, "") }()
			assert.Equal(t, []string{"/trusted"}, <-one)
		})
	}
}
