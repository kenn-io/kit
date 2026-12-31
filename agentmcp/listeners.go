package agentmcp

import (
	"errors"
	"os"
	"sync"
	"time"

	"go.kenn.io/kit/daemon"
	"go.kenn.io/kit/safefileio"
)

// ListenerStore publishes and lists HTTP MCP servers for one service.
type ListenerStore struct {
	Dir     string // Absolute path to the application's private MCP directory.
	Service string
}

func (s ListenerStore) runtimeStore() daemon.RuntimeStore {
	return daemon.RuntimeStore{Dir: s.Dir, Prefix: "mcp"}
}

// Serialize record changes across store instances. Each publication has its
// own pointer so cleanup of an older one can't forget its replacement.
var (
	listenerMu     sync.Mutex
	listenerStarts = make(map[string]*time.Time)
)

// Publish advertises the bound TCP address and returns a cleanup for shutdown.
// A nonempty token goes in a separate private file.
func (s ListenerStore) Publish(address, token, backendURL string) (func() error, error) {
	ep := daemon.Endpoint{Network: daemon.NetworkTCP, Address: address}
	base, err := ep.LocalBaseURL()
	if err != nil {
		return nil, err
	}
	store := s.runtimeStore()
	rec := daemon.NewRuntimeRecord(s.Service, "", ep)
	rec.Metadata = map[string]string{"url": base + "/mcp", "backend_url": backendURL}
	path, err := store.Path(rec.PID)
	if err != nil {
		return nil, err
	}

	listenerMu.Lock()
	defer listenerMu.Unlock()
	cleanup, err := store.Publish(rec, token)
	if err != nil {
		return nil, err
	}
	listenerStarts[path] = &rec.StartedAt
	return func() error {
		listenerMu.Lock()
		defer listenerMu.Unlock()
		if listenerStarts[path] == &rec.StartedAt {
			delete(listenerStarts, path)
		}
		return cleanup()
	}, nil
}

// List returns published listeners that may still be running, without reading tokens.
func (s ListenerStore) List() ([]Listener, error) {
	if err := safefileio.ValidatePrivateDir(s.Dir); errors.Is(err, os.ErrNotExist) {
		return []Listener{}, nil
	} else if err != nil {
		return nil, err
	}
	records, err := s.runtimeStore().List()
	if err != nil {
		return nil, err
	}
	listeners := make([]Listener, 0, len(records))
	for _, rec := range records {
		if rec.Service != s.Service || !daemon.RuntimeProcessAlive(rec) || daemon.CompareRuntimeProcessIdentity(rec) == daemon.ProcessIdentityMismatch {
			continue
		}
		listeners = append(listeners, Listener{
			PID:          rec.PID,
			PIDUnchecked: daemon.RuntimeProcessScope(rec) != daemon.ProcessScopeLocal,
			Transport:    "http",
			URL:          rec.Metadata["url"],
			BackendURL:   rec.Metadata["backend_url"],
			TokenPath:    rec.Metadata["token_path"],
		})
	}
	return listeners, nil
}

// UpdateBackendURL changes this process's published backend, if any.
func (s ListenerStore) UpdateBackendURL(backendURL string) error {
	store := s.runtimeStore()
	path, err := store.Path(os.Getpid())
	if err != nil {
		return err
	}
	listenerMu.Lock()
	defer listenerMu.Unlock()
	start := listenerStarts[path]
	if start == nil {
		return nil
	}
	// Read prepares the directory. Don't recreate it after removal.
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	rec, err := store.Read(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if rec.PID != os.Getpid() || rec.Service != s.Service || !rec.StartedAt.Equal(*start) {
		return nil
	}
	if rec.Metadata == nil {
		rec.Metadata = make(map[string]string)
	}
	rec.Metadata["backend_url"] = backendURL
	_, err = store.Write(rec)
	return err
}
