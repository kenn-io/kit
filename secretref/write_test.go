package secretref_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/secretref"
)

func TestWriteFile(t *testing.T) {
	dir := privateTempDir(t)
	path := filepath.Join(dir, "key")
	for _, value := range []string{"old", "new", strings.Repeat("x", (64<<10)-1)} {
		require.NoError(t, secretref.WriteFile(path, value))
		got, err := (secretref.Ref{File: path}).Resolve()
		require.NoError(t, err)
		assert.Equal(t, value, got.Value)
	}
	for _, value := range []string{"  ", "secret\x00value", "secret\r", "secret\n", strings.Repeat("x", 64<<10)} {
		err := secretref.WriteFile(path, value)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), value)
		got, err := (secretref.Ref{File: path}).Resolve()
		require.NoError(t, err)
		assert.Equal(t, strings.Repeat("x", (64<<10)-1), got.Value)
	}
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, "key", entries[0].Name())
}

func TestEnsureFile(t *testing.T) {
	path := filepath.Join(privateTempDir(t), "token")
	calls := 0
	generate := func() (string, error) { calls++; return "token", nil }
	for range 2 {
		got, err := secretref.EnsureFile(path, generate)
		require.NoError(t, err)
		assert.Equal(t, "token", got.Value)
	}
	assert.Equal(t, 1, calls)
}

func TestEnsureFileGeneratorErrorAndRace(t *testing.T) {
	path := filepath.Join(privateTempDir(t), "token")
	failure := errors.New("sensitive generator output")
	_, err := secretref.EnsureFile(path, func() (string, error) { return "", failure })
	require.Error(t, err)
	assert.NotContains(t, err.Error(), failure.Error())
	assert.NotContains(t, err.Error(), path)
	_, err = os.Lstat(path)
	require.ErrorIs(t, err, os.ErrNotExist)
	got, err := secretref.EnsureFile(path, func() (string, error) {
		require.NoError(t, secretref.WriteFile(path, "winner"))
		return "loser", nil
	})
	require.NoError(t, err)
	assert.Equal(t, "winner", got.Value)
}

func TestWriteErrorsHidePathsAndExplainMissingParent(t *testing.T) {
	path := filepath.Join(privateTempDir(t), "missing", "key")
	err := secretref.WriteFile(path, "secret")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), path)
	assert.Contains(t, err.Error(), "parent directory is missing")
	_, err = (secretref.Ref{File: path}).Resolve()
	require.Error(t, err)
	assert.NotContains(t, err.Error(), path)
}

func TestEnsureFileConcurrent(t *testing.T) {
	path := filepath.Join(privateTempDir(t), "token")
	const count = 8
	var generating sync.WaitGroup
	generating.Add(count)
	type result struct {
		secret secretref.Secret
		err    error
	}
	results := make(chan result, count)
	for i := range count {
		go func() {
			secret, err := secretref.EnsureFile(path, func() (string, error) {
				generating.Done()
				generating.Wait()
				return strings.Repeat("x", i+1), nil
			})
			results <- result{secret, err}
		}()
	}
	first := <-results
	require.NoError(t, first.err)
	for range count - 1 {
		got := <-results
		require.NoError(t, got.err)
		assert.Equal(t, first.secret.Value, got.secret.Value)
	}
}

func TestWriteHomePath(t *testing.T) {
	home := privateTempDir(t)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	require.NoError(t, secretref.WriteFile("~/key", "home secret"))
	got, err := (secretref.Ref{File: "~/key"}).Resolve()
	require.NoError(t, err)
	assert.Equal(t, "home secret", got.Value)
}
