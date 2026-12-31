package agentmcp_test

import (
	"os"
	"path/filepath"
	"runtime"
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
	foreign := dead
	foreign.Metadata = map[string]string{"url": current.Metadata["url"], "goos": "darwin"}
	if runtime.GOOS == "darwin" {
		foreign.Metadata["goos"] = "linux"
	}
	unknown := dead
	unknown.ProcessIdentityV2 = "future-v1:unavailable"
	missing := current
	missing.ProcessIdentity = ""
	missing.ProcessIdentityV2 = ""
	reused := current
	if reused.ProcessIdentityV2 != "" {
		reused.ProcessIdentityV2 += "0"
	} else {
		reused.ProcessIdentity += "0"
	}
	other := current
	other.Service = "other"
	type listCase struct {
		name string
		rec  daemon.RuntimeRecord
		want []agentmcp.Listener
	}
	cases := []listCase{
		{"other OS", foreign, []agentmcp.Listener{{PID: deadPID, PIDUnchecked: true, Transport: "http", URL: current.Metadata["url"]}}},
		{"unknown scope", unknown, []agentmcp.Listener{{PID: deadPID, PIDUnchecked: true, Transport: "http", URL: current.Metadata["url"]}}},
		{"dead", dead, []agentmcp.Listener{}},
		{"no identity", missing, []agentmcp.Listener{{PID: current.PID, PIDUnchecked: true, Transport: "http", URL: current.Metadata["url"]}}},
		{"other service", other, []agentmcp.Listener{}},
	}
	if current.ProcessIdentityV2 != "" || current.ProcessIdentity != "" {
		cases = append(cases, listCase{"reused PID", reused, []agentmcp.Listener{}})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, store := listenerStores(t)
			path, err := store.Write(tc.rec)
			require.NoError(t, err)
			rows, err := s.List()
			require.NoError(t, err)
			assert.FileExists(t, path)
			assert.Equal(t, tc.want, rows)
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
	assert.Equal(t, runtime.GOOS, rec.Metadata["goos"])
	assert.Equal(t, "0.0.0.0:8080", rec.Address)
	tokenPath := rec.Metadata["token_path"]
	assert.FileExists(t, tokenPath)
	rows, err := s.List()
	require.NoError(t, err)
	assert.Equal(t, []agentmcp.Listener{{PID: os.Getpid(), PIDUnchecked: rec.ProcessIdentity == "" && rec.ProcessIdentityV2 == "", Transport: "http", URL: "http://127.0.0.1:8080/mcp", BackendURL: "http://old", TokenPath: tokenPath}}, rows)

	require.NoError(t, s.UpdateBackendURL("http://new"))
	updated, err := store.Read(path)
	require.NoError(t, err)
	rec.Metadata["backend_url"] = "http://new"
	assert.Equal(t, rec, updated)

	updated.StartedAt = updated.StartedAt.Add(time.Second)
	_, err = store.Write(updated)
	require.NoError(t, err)
	require.NoError(t, s.UpdateBackendURL("http://foreign"))
	after, err := store.Read(path)
	require.NoError(t, err)
	assert.Equal(t, updated, after)

	require.NoError(t, cleanup())
	assert.NoFileExists(t, tokenPath)
	require.NoError(t, s.UpdateBackendURL("http://later"))
	assert.NoFileExists(t, path)
	rows, err = s.List()
	require.NoError(t, err)
	assert.Equal(t, []agentmcp.Listener{}, rows)
}

func TestListenerStorePublishWithoutToken(t *testing.T) {
	s, _ := listenerStores(t)
	cleanup, err := s.Publish("localhost:8080", "", "")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, cleanup()) })
	rows, err := s.List()
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, "http://localhost:8080/mcp", rows[0].URL)
}

func TestListenerStoreUpdateOtherService(t *testing.T) {
	first, _ := listenerStores(t)
	stopFirst, err := first.Publish("localhost:8080", "", "")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, stopFirst()) })
	second := agentmcp.ListenerStore{Dir: first.Dir, Service: "other"}
	stopSecond, err := second.Publish("localhost:8081", "", "http://second")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, stopSecond()) })

	require.NoError(t, first.UpdateBackendURL("http://first"))
	rows, err := second.List()
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, "http://second", rows[0].BackendURL)
}

func TestListenerStoreUpdateForeignRecord(t *testing.T) {
	s, store := listenerStores(t)
	foreign := daemon.NewRuntimeRecord(s.Service, "", daemon.Endpoint{Network: daemon.NetworkTCP, Address: "localhost:8080"})
	foreign.Metadata = map[string]string{"backend_url": "http://old"}
	path, err := store.Write(foreign)
	require.NoError(t, err)
	before, err := store.Read(path)
	require.NoError(t, err)
	require.NoError(t, s.UpdateBackendURL("http://new"))
	after, err := store.Read(path)
	require.NoError(t, err)
	assert.Equal(t, before, after)
}

func TestListenerStoreRelativeDir(t *testing.T) {
	t.Chdir(t.TempDir())
	relative := agentmcp.ListenerStore{Dir: "mcp", Service: "test-mcp"}
	absolute := relative
	dir, err := filepath.Abs(relative.Dir)
	require.NoError(t, err)
	absolute.Dir = dir

	stop, err := relative.Publish("localhost:8080", "secret-token", "http://old")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, stop()) })
	require.NoError(t, absolute.UpdateBackendURL("http://new"))
	rows, err := relative.List()
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, "http://new", rows[0].BackendURL)
	assert.True(t, filepath.IsAbs(rows[0].TokenPath))
	other, err := absolute.List()
	require.NoError(t, err)
	assert.Equal(t, rows, other)

	stopNext, err := absolute.Publish("localhost:8081", "", "")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, stopNext()) })
	rows, err = relative.List()
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, "http://localhost:8081/mcp", rows[0].URL, "republishing the same service through the absolute path must replace the original listener")

	_, err = (agentmcp.ListenerStore{Service: relative.Service}).Publish("localhost:8082", "", "")
	require.Error(t, err)
}

func TestListenerStoreMissingDir(t *testing.T) {
	s, _ := listenerStores(t)
	rows, err := s.List()
	require.NoError(t, err)
	assert.Equal(t, []agentmcp.Listener{}, rows)
	assert.NoDirExists(t, s.Dir)
}
