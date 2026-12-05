package embedlocal

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

func TestServerForRejectsNonLoopbackHTTP(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	dir := filepath.Join(home, ".kenn", "embeddings")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	record := `{"url":"http://192.0.2.1:4600","model":"m","dimensions":768,"apps":["app"]}`
	require.NoError(t, os.WriteFile(filepath.Join(dir, serverChoiceFile), []byte(record), 0o600))

	server, ok, err := ServerFor("app")
	require.Error(t, err)
	assert.False(t, ok)
	assert.Equal(t, Server{}, server)
}

func TestServerChoiceRejectsStaleUpdate(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	server := Server{URL: "http://127.0.0.1:4600", Model: "gemini-embedding-2", Dimensions: 768, Apps: []string{"agentsview", "kata"}}
	require.NoError(t, RecordServer(server))

	revoking, ok, err := ServerFor("kata")
	require.NoError(t, err)
	require.True(t, ok)
	stale, ok, err := ServerFor("kata")
	require.NoError(t, err)
	require.True(t, ok)

	revoking.Apps = []string{"kata"}
	require.NoError(t, RecordServer(revoking))
	stale.Apps = append(stale.Apps, "forge")
	require.ErrorIs(t, RecordServer(stale), ErrServerChanged)
	_, ok, err = ServerFor("agentsview")
	require.NoError(t, err)
	assert.False(t, ok)
}

func TestServerChoiceCanBeRestoredAfterLastAppRevoked(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	server := Server{URL: "http://127.0.0.1:4600", Model: "gemini-embedding-2", Dimensions: 768, Apps: []string{"kata"}}
	require.NoError(t, RecordServer(server))

	current, ok, err := ServerFor("kata")
	require.NoError(t, err)
	require.True(t, ok)
	current.Apps = nil
	require.NoError(t, RecordServer(current))

	choice, ok, err := ServerFor("forge")
	require.NoError(t, err)
	assert.False(t, ok)
	assert.Equal(t, Server{Revision: 2}, choice)

	// The user confirms a new server and the whole list of allowed apps.
	choice.URL = server.URL
	choice.Model = server.Model
	choice.Dimensions = server.Dimensions
	choice.Apps = []string{"forge"}
	require.NoError(t, RecordServer(choice))
	got, ok, err := ServerFor("forge")
	require.NoError(t, err)
	require.True(t, ok)
	choice.Revision++
	assert.Equal(t, choice, got)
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
	require.NoError(t, RecordServer(server))
	server.Revision = 1
	for _, app := range server.Apps {
		got, ok, err := ServerFor(app)
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Equal(t, server, got)
	}
	got, ok, err := ServerFor("later-app")
	require.NoError(t, err)
	assert.False(t, ok)
	assert.Equal(t, Server{Revision: 1}, got)
	updated := server
	updated.Apps = append(append([]string(nil), server.Apps...), "later-app")
	require.NoError(t, RecordServer(updated))
	for _, app := range updated.Apps {
		_, ok, err = ServerFor(app)
		require.NoError(t, err)
		assert.True(t, ok, app)
	}
	server.Revision = 2
	require.NoError(t, RecordServer(server))
	server.Revision = 3
	chosen, err := ChoiceRecorded()
	require.NoError(t, err)
	assert.False(t, chosen)

	require.NoError(t, RecordChoice())
	got, ok, err = ServerFor("agentsview")
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, server, got)
	marker, err := os.ReadFile(filepath.Join(dir, "search-by-meaning"))
	require.NoError(t, err)
	assert.Equal(t, "yes\n", string(marker))

	for _, bad := range []Server{
		{URL: server.URL, Model: " ", Dimensions: 768, Apps: server.Apps},
		{URL: server.URL, Model: server.Model, Dimensions: 0, Apps: server.Apps},
		{URL: server.URL, Model: server.Model, Dimensions: 768, Apps: []string{"kata", ""}},
	} {
		require.Error(t, RecordServer(bad))
	}
	got, ok, err = ServerFor("kata")
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, server, got)

	server.Apps = nil
	require.NoError(t, RecordServer(server))
	server.Revision = 4
	_, ok, err = ServerFor("agentsview")
	require.NoError(t, err)
	assert.False(t, ok)

	server.URL = "http://10.0.0.1:4600"
	require.Error(t, RecordServer(server))
	for _, record := range []string{
		"{",
		`{"url":"http://127.0.0.1:4600","model":"m","dimensions":768,"apps":["agentsview"],"version":2}`,
	} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, serverChoiceFile), []byte(record), 0o600))
		_, ok, err = ServerFor("agentsview")
		require.Error(t, err, record)
		assert.False(t, ok)
	}
}
