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

func TestServerChoice(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	dir := filepath.Join(home, ".kenn", "embeddings")
	_, ok, err := ServerFor("app-a")
	require.NoError(t, err)
	assert.False(t, ok)
	_, err = os.Stat(dir)
	require.ErrorIs(t, err, os.ErrNotExist)

	server := Server{URL: "http://127.0.0.1:4600/", Model: "model-a", Dimensions: 768, Apps: []string{"app-a", "app-b"}}
	require.NoError(t, RecordServer(server))
	chosen, err := ChoiceRecorded()
	require.NoError(t, err)
	assert.False(t, chosen)
	server.URL = "http://127.0.0.1:4600"
	for _, app := range server.Apps {
		got, ok, err := ServerFor(app)
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Equal(t, server, got)
	}
	got, ok, err := ServerFor("app-c")
	require.NoError(t, err)
	assert.False(t, ok)
	assert.Equal(t, Server{}, got)

	require.NoError(t, RecordChoice())
	got, ok, err = ServerFor("app-a")
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, server, got)
	replacement := Server{URL: "https://example.com/v1", Model: "model-b", Dimensions: 512, Apps: []string{"app-c"}}
	require.NoError(t, RecordServer(replacement))
	marker, err := os.ReadFile(filepath.Join(dir, "search-by-meaning"))
	require.NoError(t, err)
	assert.Equal(t, "yes\n", string(marker))
	_, ok, err = ServerFor("app-a")
	require.NoError(t, err)
	assert.False(t, ok)
	got, ok, err = ServerFor("app-c")
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, replacement, got)

	revoked := replacement
	revoked.Apps = nil
	require.NoError(t, RecordServer(revoked))
	for _, app := range []string{"app-a", "app-b", "app-c"} {
		got, ok, err := ServerFor(app)
		require.NoError(t, err)
		assert.False(t, ok)
		assert.Equal(t, Server{}, got)
	}
}

func TestServerChoiceInvalid(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	valid := Server{URL: "https://example.com", Model: "model-a", Dimensions: 768, Apps: []string{"app-a"}}
	require.NoError(t, RecordServer(valid))
	for _, tc := range []struct {
		name   string
		server Server
	}{
		{"bad URL", Server{URL: "://", Model: "model-a", Dimensions: 768, Apps: []string{"app-a"}}},
		{"plaintext public host", Server{URL: "http://example.com", Model: "model-a", Dimensions: 768, Apps: []string{"app-a"}}},
		{"plaintext private address", Server{URL: "http://10.0.0.1:4600", Model: "model-a", Dimensions: 768, Apps: []string{"app-a"}}},
		{"credentials", Server{URL: "https://user:pass@example.com", Model: "model-a", Dimensions: 768, Apps: []string{"app-a"}}},
		{"empty model", Server{URL: valid.URL, Dimensions: 768, Apps: valid.Apps}},
		{"zero dimensions", Server{URL: valid.URL, Model: valid.Model, Apps: valid.Apps}},
		{"padded model", Server{URL: valid.URL, Model: " model-a", Dimensions: 768, Apps: valid.Apps}},
		{"blank app", Server{URL: valid.URL, Model: valid.Model, Dimensions: 768, Apps: []string{" "}}},
		{"padded app", Server{URL: valid.URL, Model: valid.Model, Dimensions: 768, Apps: []string{"app-a "}}},
		{"duplicate app", Server{URL: valid.URL, Model: valid.Model, Dimensions: 768, Apps: []string{"app-a", "app-a"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Error(t, RecordServer(tc.server))
			got, ok, err := ServerFor("app-a")
			require.NoError(t, err)
			assert.True(t, ok)
			assert.Equal(t, valid, got)
		})
	}
	path := filepath.Join(home, ".kenn", "embeddings", serverChoiceFile)
	for _, contents := range []string{
		"{",
		`{"url":"https://example.com","model":"model-a","dimensions":0,"apps":["app-a"]}`,
		`{"url":"https://example.com","model":"model-a","dimensions":768,"apps":["app-a"],"kind":"image"}`,
		`{"url":"https://example.com","model":"model-a","dimensions":768,"apps":["app-a"]} {}`,
		`{"url":"http://example.com","model":"model-a","dimensions":768,"apps":["app-a"]}`,
	} {
		require.NoError(t, os.WriteFile(path, []byte(contents), 0o600))
		_, ok, err := ServerFor("app-a")
		require.Error(t, err)
		assert.False(t, ok)
	}
	for _, contents := range []string{
		`{"url":"https://example.com","model":"model-a","dimensions":768}`,
		`{"url":"https://example.com","model":"model-a","dimensions":768,"apps":null}`,
	} {
		require.NoError(t, os.WriteFile(path, []byte(contents), 0o600))
		got, ok, err := ServerFor("app-a")
		require.NoError(t, err)
		assert.False(t, ok)
		assert.Equal(t, Server{}, got)
	}
}
