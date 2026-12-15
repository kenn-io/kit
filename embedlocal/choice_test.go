package embedlocal

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/daemon"
)

func TestChoiceRecorded(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	dir := filepath.Join(home, ".kenn", "embeddings")
	got, err := ChoiceRecorded()
	require.NoError(t, err)
	assert.False(t, got)
	_, err = os.Stat(dir)
	require.ErrorIs(t, err, os.ErrNotExist)

	require.NoError(t, os.MkdirAll(dir, 0o700))
	for _, tc := range []struct {
		name, contents string
		want           bool
	}{
		{"partial", "yes", false},
		{"unknown", "yes\nextra", false},
		{"chosen", "yes\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(filepath.Join(dir, "search-by-meaning"), []byte(tc.contents), 0o600))
			got, err := ChoiceRecorded()
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}

	require.NoError(t, os.Remove(filepath.Join(dir, "search-by-meaning")))
	require.NoError(t, os.Mkdir(filepath.Join(dir, "search-by-meaning"), 0o700))
	got, err = ChoiceRecorded()
	require.ErrorContains(t, err, "read search by meaning choice")
	var pathErr *os.PathError
	require.ErrorAs(t, err, &pathErr)
	assert.False(t, got)
}

func TestRecordChoice(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for range 2 {
		require.NoError(t, RecordChoice())
		data, err := os.ReadFile(filepath.Join(home, ".kenn", "embeddings", "search-by-meaning"))
		require.NoError(t, err)
		assert.Equal(t, "yes\n", string(data))
	}
}

func TestServerChoiceRejectsStaleUpdate(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	server := Server{URL: "http://127.0.0.1:4600", Model: "gemini-embedding-2", Dimensions: 768, Apps: []string{"agentsview", "kata"}}
	require.NoError(t, RecordServer(t.Context(), server))

	revoking, ok, err := ServerFor("kata")
	require.NoError(t, err)
	require.True(t, ok)
	stale, ok, err := ServerFor("kata")
	require.NoError(t, err)
	require.True(t, ok)

	revoking.Apps = []string{"kata"}
	require.NoError(t, RecordServer(t.Context(), revoking))
	stale.Apps = append(stale.Apps, "forge")
	require.ErrorIs(t, RecordServer(t.Context(), stale), ErrServerChanged)
	_, ok, err = ServerFor("agentsview")
	require.NoError(t, err)
	assert.False(t, ok)
}

func TestRecordServerStopsWhenCanceled(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	dir := filepath.Join(home, ".kenn", "embeddings")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	release, err := (daemon.RuntimeStore{Dir: dir, Prefix: serverChoiceLockPrefix}).AcquireStartLock(t.Context())
	require.NoError(t, err)
	defer release()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err = RecordServer(ctx, Server{URL: "http://127.0.0.1:4600", Model: "m", Dimensions: 768, Apps: []string{"kata"}})
	require.ErrorIs(t, err, context.Canceled)
	_, ok, err := ServerFor("kata")
	require.NoError(t, err)
	assert.False(t, ok)
}

func TestServerChoiceRejectsRecreatedRecord(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	server := Server{URL: "http://127.0.0.1:4600", Model: "gemini-embedding-2", Dimensions: 768, Apps: []string{"agentsview"}}
	require.NoError(t, RecordServer(t.Context(), server))
	stale, ok, err := ServerFor("agentsview")
	require.NoError(t, err)
	require.True(t, ok)

	require.NoError(t, os.Remove(filepath.Join(home, ".kenn", "embeddings", serverChoiceFile)))
	require.NoError(t, RecordServer(t.Context(), server))
	stale.Apps = append(stale.Apps, "forge")
	require.ErrorIs(t, RecordServer(t.Context(), stale), ErrServerChanged)
	_, ok, err = ServerFor("forge")
	require.NoError(t, err)
	assert.False(t, ok)
}

func TestReadServer(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	got, ok, err := ReadServer()
	require.NoError(t, err)
	assert.False(t, ok)
	assert.Equal(t, Server{}, got)

	server := Server{URL: "http://127.0.0.1:4600", Model: "m", Dimensions: 768, Apps: []string{"other-app"}}
	require.NoError(t, RecordServer(t.Context(), server))
	got, ok, err = ReadServer()
	require.NoError(t, err)
	require.True(t, ok)
	require.NotEmpty(t, got.Revision)
	server.Revision = got.Revision
	assert.Equal(t, server, got)

	got.Apps = append(got.Apps, "new-app")
	require.NoError(t, RecordServer(t.Context(), got))
	updated, ok, err := ReadServer()
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, []string{"other-app", "new-app"}, updated.Apps)
	assert.NotEqual(t, got.Revision, updated.Revision)
	assert.ErrorIs(t, RecordServer(t.Context(), got), ErrServerChanged)

	path := filepath.Join(home, ".kenn", "embeddings", serverChoiceFile)
	for _, record := range []string{
		`{"url":"http://127.0.0.1:4600","model":"m","dimensions":768,"apps":["other-app"],"revision":"r","extra":true}`,
		`{"url":"http://192.0.2.1:4600","model":"m","dimensions":768,"apps":["other-app"],"revision":"r"}`,
		`{"url":"http://127.0.0.1:4600","model":"m","dimensions":768,"apps":["other-app"]}`,
	} {
		require.NoError(t, os.WriteFile(path, []byte(record), 0o600))
		got, ok, err = ReadServer()
		require.Error(t, err)
		assert.False(t, ok)
		assert.Equal(t, Server{}, got)
	}
}

func TestServerChoice(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	dir := filepath.Join(home, ".kenn", "embeddings")
	_, ok, err := ServerFor("agentsview")
	require.NoError(t, err)
	assert.False(t, ok)

	server := Server{URL: "http://127.0.0.1:4600", Model: "gemini-embedding-2", Dimensions: 768, Apps: []string{"agentsview", "kata"}}
	require.NoError(t, RecordServer(t.Context(), server))
	first, ok, err := ServerFor("agentsview")
	require.NoError(t, err)
	require.True(t, ok)
	require.NotEmpty(t, first.Revision)
	server.Revision = first.Revision
	for _, app := range server.Apps {
		got, ok, err := ServerFor(app)
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Equal(t, server, got)
	}
	got, ok, err := ServerFor("later-app")
	require.NoError(t, err)
	assert.False(t, ok)
	assert.Equal(t, Server{Revision: server.Revision}, got)
	chosen, err := ChoiceRecorded()
	require.NoError(t, err)
	assert.False(t, chosen)

	require.NoError(t, RecordChoice())
	got, ok, err = ServerFor("agentsview")
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, server, got)
	for _, bad := range []Server{
		{URL: server.URL, Model: " ", Dimensions: 768, Apps: server.Apps, Revision: server.Revision},
		{URL: server.URL, Model: server.Model, Dimensions: 0, Apps: server.Apps, Revision: server.Revision},
		{URL: server.URL, Model: server.Model, Dimensions: 768, Apps: []string{"kata", ""}, Revision: server.Revision},
		{URL: "http://192.0.2.1:4600", Model: server.Model, Dimensions: 768, Apps: server.Apps, Revision: server.Revision},
	} {
		err := RecordServer(t.Context(), bad)
		require.Error(t, err)
		require.NotErrorIs(t, err, ErrServerChanged)
	}
	got, ok, err = ServerFor("kata")
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, server, got)

	server.Apps = nil
	require.NoError(t, RecordServer(t.Context(), server))
	marker, err := os.ReadFile(filepath.Join(dir, "search-by-meaning"))
	require.NoError(t, err)
	assert.Equal(t, "yes\n", string(marker))
	choice, ok, err := ServerFor("agentsview")
	require.NoError(t, err)
	assert.False(t, ok)
	assert.NotEqual(t, server.Revision, choice.Revision)
	assert.Equal(t, Server{Revision: choice.Revision}, choice)

	choice.URL = server.URL
	choice.Model = server.Model
	choice.Dimensions = server.Dimensions
	choice.Apps = []string{"forge"}
	require.NoError(t, RecordServer(t.Context(), choice))
	got, ok, err = ServerFor("forge")
	require.NoError(t, err)
	require.True(t, ok)
	assert.NotEqual(t, choice.Revision, got.Revision)
	choice.Revision = got.Revision
	assert.Equal(t, choice, got)

	for _, record := range []string{
		"{",
		`{"url":"http://127.0.0.1:4600","model":"m","dimensions":768,"apps":["agentsview"],"revision":"r","version":2}`,
		`{"url":"http://192.0.2.1:4600","model":"m","dimensions":768,"apps":["app"],"revision":"r"}`,
		`{"url":"http://127.0.0.1:4600","model":"m","dimensions":768,"apps":["agentsview"]}`,
	} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, serverChoiceFile), []byte(record), 0o600))
		got, ok, err = ServerFor("agentsview")
		require.Error(t, err, record)
		assert.False(t, ok)
		assert.Equal(t, Server{}, got)
	}
}
