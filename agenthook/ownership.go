package agenthook

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// ErrForeignHook reports that a config holds hooks containing the
// application's marker that the application did not write. The returned
// Result lists them in Foreign.
var ErrForeignHook = errors.New("agent hook config holds hooks this application did not write")

// ForeignHook is a registration containing the application's marker that
// the application did not write, such as one another hook manager owns.
// Event is the agent's native event name. ManagedBy names the manager when
// the entry declares one with a trailing " # <manager>:<entry>" comment on
// its command or a "_managedBy": "<manager>:<entry>" field.
type ForeignHook struct {
	Event     string
	Matcher   string
	Command   string
	ManagedBy string
}

const ownershipVersion = 1

// ownershipFile is the sidecar beside a config that records, per marker, the
// fingerprints of the entries each application wrote there.
type ownershipFile struct {
	Version int                 `json:"version"`
	Owned   map[string][]string `json:"owned"`
}

// ownership decides which marker entries an install or uninstall may replace
// or remove: those recorded in the sidecar, those identical to the current
// registration when the sidecar has no record for the marker, or any of them
// when replace is set. Other marker entries are collected in foreign.
type ownership struct {
	marker    string
	path      string              // sidecar path; empty when none is kept
	owned     map[string][]string // every marker's record, as loaded
	recorded  map[string]bool     // nil when the marker has no record
	adoptable map[string]bool
	kept      map[string]bool
	replace   bool
	foreign   []ForeignHook
}

func ownershipPath(configPath string) string {
	dir, base := filepath.Split(configPath)
	return filepath.Join(dir, "."+base+".agenthook")
}

// loadOwnership reads the sidecar beside configPath. A missing sidecar means
// no application has a record there.
func loadOwnership(configPath, marker string, replace bool) (*ownership, error) {
	o := &ownership{marker: marker, path: ownershipPath(configPath), owned: map[string][]string{}, replace: replace}
	data, err := os.ReadFile(o.path)
	if errors.Is(err, os.ErrNotExist) {
		return o, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read agent hook ownership %s: %w", o.path, err)
	}
	var file ownershipFile
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("decode agent hook ownership %s: %w", o.path, err)
	}
	if file.Version != ownershipVersion {
		return nil, fmt.Errorf("agent hook ownership %s has unsupported version %d", o.path, file.Version)
	}
	if file.Owned != nil {
		o.owned = file.Owned
	}
	if hashes, ok := o.owned[marker]; ok {
		o.recorded = make(map[string]bool, len(hashes))
		for _, hash := range hashes {
			o.recorded[hash] = true
		}
	}
	return o, nil
}

func entryHash(event, command string) string {
	sum := sha256.Sum256([]byte(event + "\x00" + command))
	return hex.EncodeToString(sum[:])
}

// want notes an entry the current registration writes, which may adopt an
// identical unrecorded entry and is recorded after install.
func (o *ownership) want(event, command string) {
	if o.adoptable == nil {
		o.adoptable = map[string]bool{}
	}
	o.adoptable[entryHash(event, command)] = true
	o.keep(event, command)
}

// keep records an existing entry that install leaves in place.
func (o *ownership) keep(event, command string) {
	if o.kept == nil {
		o.kept = map[string]bool{}
	}
	o.kept[entryHash(event, command)] = true
}

// claims reports whether a command containing the marker belongs to the
// application.
func (o *ownership) claims(event, command string) bool {
	if o.replace {
		return true
	}
	hash := entryHash(event, command)
	if o.recorded != nil {
		return o.recorded[hash]
	}
	return o.adoptable[hash]
}

// owns reports whether a registration belongs to the application, noting a
// marker entry that does not as foreign. fields holds the entry's maps, most
// specific first, for the managed-by key.
func (o *ownership) owns(event, matcher, command string, fields ...map[string]any) bool {
	if !strings.Contains(command, o.marker) {
		return false
	}
	if o.claims(event, command) {
		return true
	}
	key := ""
	for _, field := range fields {
		if value, ok := field["_managedBy"].(string); ok {
			key = value
			break
		}
	}
	o.foreign = append(o.foreign, ForeignHook{
		Event: event, Matcher: matcher, Command: command, ManagedBy: managedBy(command, key),
	})
	return false
}

// managedBy returns the manager named by a trailing " # <manager>:<entry>"
// comment on command, or else by a "<manager>:<entry>" key.
func managedBy(command, key string) string {
	if _, comment, ok := strings.CutLast(command, " # "); ok {
		if manager, _, ok := strings.Cut(comment, ":"); ok && manager != "" && !strings.ContainsAny(manager, " \t") {
			return manager
		}
	}
	if manager, _, ok := strings.Cut(key, ":"); ok {
		return strings.TrimSpace(manager)
	}
	return ""
}

// state returns the sidecar path, its new contents, and whether they differ
// from what was loaded. Install records the entries it wrote or kept;
// uninstall drops the marker. Nil contents mean the sidecar should be deleted.
func (o *ownership) state(uninstall bool) (string, []byte, bool, error) {
	if o.path == "" {
		return "", nil, false, nil
	}
	before, err := encodeOwnership(o.owned)
	if err != nil {
		return "", nil, false, err
	}
	owned := maps.Clone(o.owned)
	if uninstall || len(o.kept) == 0 {
		delete(owned, o.marker)
	} else {
		owned[o.marker] = slices.Sorted(maps.Keys(o.kept))
	}
	after, err := encodeOwnership(owned)
	if err != nil {
		return "", nil, false, err
	}
	return o.path, after, !bytes.Equal(before, after), nil
}

func encodeOwnership(owned map[string][]string) ([]byte, error) {
	if len(owned) == 0 {
		return nil, nil
	}
	data, err := json.MarshalIndent(ownershipFile{Version: ownershipVersion, Owned: owned}, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode agent hook ownership: %w", err)
	}
	return append(data, '\n'), nil
}

// writeOwnership writes or deletes the sidecar.
func writeOwnership(path string, data []byte) error {
	if data != nil {
		return writeConfig(path, data)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove agent hook ownership %s: %w", path, err)
	}
	return nil
}
