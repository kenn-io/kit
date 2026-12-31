package agentmcp_test

import (
	"encoding/json/v2"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/agentmcp"
	"go.kenn.io/kit/daemon"
)

func listenerStores(t *testing.T) (agentmcp.ListenerStore, daemon.RuntimeStore) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "mcp")
	return agentmcp.ListenerStore{Dir: dir, Service: "test-mcp"}, daemon.RuntimeStore{Dir: dir, Prefix: "mcp"}
}

func TestListenerStoreList(t *testing.T) {
	const deadPID = 999999
	if daemon.ProcessAlive(deadPID) {
		t.Skipf("pid %d is alive on this host", deadPID)
	}
	current := daemon.NewRuntimeRecord("test-mcp", "", daemon.Endpoint{Network: daemon.NetworkTCP, Address: "localhost:8080"})
	current.Metadata = map[string]string{"url": "http://localhost:8080/mcp"}
	dead := daemon.RuntimeRecord{PID: deadPID, Service: current.Service, Address: current.Address, Metadata: current.Metadata}
	unknown := dead
	unknown.ProcessIdentityV2 = "future-v1:unavailable"
	reused := current
	if reused.ProcessIdentityV2 != "" {
		reused.ProcessIdentityV2 += "0"
	} else {
		reused.ProcessIdentity += "0"
	}
	other := current
	other.Service = "other"
	for _, tc := range []struct {
		name              string
		rec               daemon.RuntimeRecord
		listed, unchecked bool
	}{
		{"unknown scope", unknown, true, true},
		{"legacy publication", current, true, false},
		{"dead", dead, false, false},
		{"reused PID", reused, false, false},
		{"other service", other, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, store := listenerStores(t)
			path, err := store.Write(tc.rec)
			require.NoError(t, err)
			rows, err := s.List()
			require.NoError(t, err)
			assert.FileExists(t, path)
			if !tc.listed {
				assert.Empty(t, rows)
				return
			}
			assert.Equal(t, []agentmcp.Listener{{PID: tc.rec.PID, PIDUnchecked: tc.unchecked, Transport: "http", URL: current.Metadata["url"]}}, rows)
		})
	}
}

func TestListenerStorePublish(t *testing.T) {
	s, store := listenerStores(t)
	cleanup, err := s.Publish("0.0.0.0:8080", "secret-token", "http://old")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, cleanup()) })
	path, err := store.Path(os.Getpid())
	require.NoError(t, err)
	rec, err := store.Read(path)
	require.NoError(t, err)
	assert.Equal(t, s.Service, rec.Service)
	assert.Equal(t, "0.0.0.0:8080", rec.Address)
	tokenPath := rec.Metadata["token_path"]
	assert.FileExists(t, tokenPath)
	assert.NotEmpty(t, rec.Metadata["publication_id"])
	rows, err := s.List()
	require.NoError(t, err)
	assert.Equal(t, []agentmcp.Listener{{PID: os.Getpid(), Transport: "http", URL: "http://127.0.0.1:8080/mcp", BackendURL: "http://old", TokenPath: tokenPath}}, rows)
	data, err := json.Marshal(rows)
	require.NoError(t, err)
	assert.NotContains(t, string(data), "secret-token")

	rec.ProcessIdentity, rec.ProcessIdentityV2 = "", ""
	_, err = store.Write(rec)
	require.NoError(t, err)
	require.NoError(t, s.UpdateBackendURL("http://new"))
	updated, err := store.Read(path)
	require.NoError(t, err)
	rec.Metadata["backend_url"] = "http://new"
	assert.Equal(t, rec, updated)
	require.NoError(t, cleanup())
	assert.NoFileExists(t, tokenPath)
	require.NoError(t, s.UpdateBackendURL("http://later"))
	assert.NoFileExists(t, path)
	rows, err = s.List()
	require.NoError(t, err)
	assert.Equal(t, []agentmcp.Listener{}, rows)
}

func TestListenerStoreLocalURL(t *testing.T) {
	for addr, want := range map[string]string{"[::]:8080": "http://[::1]:8080/mcp", "localhost:8080": "http://localhost:8080/mcp"} {
		s, _ := listenerStores(t)
		cleanup, err := s.Publish(addr, "", "")
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, cleanup()) })
		rows, err := s.List()
		require.NoError(t, err)
		require.Len(t, rows, 1)
		assert.Equal(t, want, rows[0].URL)
	}
}

func TestListenerStoreUpdateForeignRecord(t *testing.T) {
	s, store := listenerStores(t)
	path, err := store.Path(os.Getpid())
	require.NoError(t, err)
	check := func() {
		t.Helper()
		before, err := os.ReadFile(path)
		require.NoError(t, err)
		require.NoError(t, s.UpdateBackendURL("http://new"))
		after, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, before, after)
	}
	foreign := daemon.RuntimeRecord{PID: os.Getpid(), Service: s.Service, Address: "localhost:8080"}
	_, err = store.Write(foreign)
	require.NoError(t, err)
	check()
	data, err := json.Marshal(foreign)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o600))
	check()

	cleanup, err := s.Publish("localhost:8080", "", "")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, cleanup()) })
	rec, err := store.Read(path)
	require.NoError(t, err)
	rec.StartedAt = rec.StartedAt.Add(time.Second)
	_, err = store.Write(rec)
	require.NoError(t, err)
	check()
}

func TestListenerStoreRelativeDir(t *testing.T) {
	s := agentmcp.ListenerStore{Dir: "missing-mcp", Service: "test-mcp"}
	_, err := s.List()
	assert.ErrorContains(t, err, "must be absolute")
	assert.ErrorContains(t, s.UpdateBackendURL("http://new"), "must be absolute")
	_, err = s.Publish("localhost:8080", "", "")
	assert.ErrorContains(t, err, "must be absolute")
}

func TestListenerStoreMissingDir(t *testing.T) {
	s, _ := listenerStores(t)
	rows, err := s.List()
	require.NoError(t, err)
	assert.Equal(t, []agentmcp.Listener{}, rows)
	require.NoError(t, s.UpdateBackendURL("http://new"))
	assert.NoDirExists(t, s.Dir)
}
