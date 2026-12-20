// Package ownership stores, in a sidecar beside a config, the fingerprints of
// the entries each application wrote there. The agent hook and MCP packages
// share its format: version 1 maps a key to the fingerprints recorded for it.
package ownership

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
)

const version = 1

type file struct {
	Version int                 `json:"version"`
	Owned   map[string][]string `json:"owned"`
}

// Path returns the sidecar for config: ".<config name><suffix>" beside it.
func Path(config, suffix string) string {
	dir, base := filepath.Split(config)
	return filepath.Join(dir, "."+base+suffix)
}

// Load reads the sidecar at path; a missing one is empty. label names the
// record kind in errors. Any version but the current one is an error.
func Load(path, label string) (map[string][]string, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return map[string][]string{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s ownership %s: %w", label, path, err)
	}
	var f file
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("decode %s ownership %s: %w", label, path, err)
	}
	if f.Version != version {
		return nil, fmt.Errorf("%s ownership %s has unsupported version %d", label, path, f.Version)
	}
	if f.Owned == nil {
		f.Owned = map[string][]string{}
	}
	return f.Owned, nil
}

// Encode returns the sidecar contents for owned, or nil when it is empty.
func Encode(owned map[string][]string) []byte {
	if len(owned) == 0 {
		return nil
	}
	data, _ := json.MarshalIndent(file{Version: version, Owned: owned}, "", "  ") //nolint:errchkjson // strings always encode as JSON
	return append(data, '\n')
}

// Record encodes owned with hashes as key's record. A nil slice deletes key;
// a non-nil empty slice records zero owned entries.
func Record(owned map[string][]string, key string, hashes []string) []byte {
	next := maps.Clone(owned)
	delete(next, key)
	if hashes != nil {
		if next == nil {
			next = map[string][]string{}
		}
		next[key] = hashes
	}
	return Encode(next)
}

// Write replaces the sidecar contents from with to through writer, deleting
// the sidecar for nil. Equal contents or an empty path write nothing.
func Write(path, label string, from, to []byte, writer func(string, []byte) error) error {
	if path == "" || bytes.Equal(from, to) {
		return nil
	}
	if to != nil {
		if err := writer(path, to); err != nil {
			return fmt.Errorf("write %s ownership %s: %w", label, path, err)
		}
		return nil
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove %s ownership %s: %w", label, path, err)
	}
	return nil
}

// ManagedBy returns the manager named by a "_managedBy" key on m (either
// "<manager>:<entry>" or a bare "<manager>"), or empty string when absent.
func ManagedBy(m map[string]any) string {
	key, _ := m["_managedBy"].(string)
	key = strings.TrimSpace(key)
	if key == "" {
		return ""
	}
	if manager, _, ok := strings.Cut(key, ":"); ok {
		if manager = strings.TrimSpace(manager); manager != "" {
			return manager
		}
	}
	return key
}
