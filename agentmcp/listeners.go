package agentmcp

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"go.kenn.io/kit/daemon"
	"go.kenn.io/kit/safefileio"
)

// ListenerStore publishes and lists HTTP MCP servers for one service.
type ListenerStore struct {
	Dir     string // The application's private MCP directory. Relative paths resolve against the current directory on each call.
	Service string
}

func (s ListenerStore) runtimeStore() (daemon.RuntimeStore, error) {
	if s.Dir == "" {
		return daemon.RuntimeStore{}, errors.New("runtime dir is empty")
	}
	dir, err := filepath.Abs(s.Dir)
	if err != nil {
		return daemon.RuntimeStore{}, err
	}
	return daemon.RuntimeStore{Dir: dir, Prefix: "mcp"}, nil
}

// Serialize record changes across store instances.
var (
	listenerMu sync.Mutex
	// Pointer identity distinguishes publications even when their start times match.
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
	store, err := s.runtimeStore()
	if err != nil {
		return nil, err
	}
	rec := daemon.NewRuntimeRecord(s.Service, "", ep)
	rec.Metadata = map[string]string{"url": base + "/mcp", "backend_url": backendURL, "goos": runtime.GOOS}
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
	start := rec.StartedAt
	listenerStarts[path] = &start
	return func() error {
		listenerMu.Lock()
		defer listenerMu.Unlock()
		if listenerStarts[path] == &start {
			delete(listenerStarts, path)
		}
		return cleanup()
	}, nil
}

// List returns published listeners that may still be running, without reading tokens.
func (s ListenerStore) List() ([]Listener, error) {
	store, err := s.runtimeStore()
	if err != nil {
		return nil, err
	}
	if err := safefileio.ValidatePrivateDir(store.Dir); errors.Is(err, os.ErrNotExist) {
		return []Listener{}, nil
	} else if err != nil {
		return nil, err
	}
	records, err := store.List()
	if err != nil {
		return nil, err
	}
	listeners := make([]Listener, 0, len(records))
	for _, rec := range records {
		if rec.Service != s.Service {
			continue
		}
		unchecked := true
		if origin := rec.Metadata["goos"]; origin == "" || origin == runtime.GOOS {
			scope, live := daemon.RuntimeRecordLive(rec)
			if !live {
				continue
			}
			if scope == daemon.ProcessScopeLocal {
				identity := daemon.CompareRuntimeProcessIdentity(rec)
				// The PID may have changed hands since RuntimeRecordLive.
				if identity == daemon.ProcessIdentityMismatch {
					continue
				}
				unchecked = identity != daemon.ProcessIdentityMatch
			}
		}
		listeners = append(listeners, Listener{
			PID:          rec.PID,
			PIDUnchecked: unchecked,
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
	store, err := s.runtimeStore()
	if err != nil {
		return err
	}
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
	if err != nil {
		return err
	}
	if rec.Service != s.Service || !rec.StartedAt.Equal(*start) {
		return nil
	}
	rec.Metadata["backend_url"] = backendURL
	_, err = store.Write(rec)
	return err
}
