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
// or remove: those recorded in the sidecar; when the sidecar has no record for
// the marker, those that declare no other manager and are identical to the
// current registration or run its absolute executable; or any of them when
// replace is set. Other marker entries are collected in foreign.
type ownership struct {
	marker    string
	path      string              // sidecar path; empty when none is kept
	owned     map[string][]string // every marker's record, as loaded
	recorded  map[string]bool     // nil when the marker has no record
	adoptable map[string]bool
	// executable holds the written forms of the requested absolute
	// executable, which an unrecorded entry may start with to be adopted.
	executable []string
	kept       map[string]bool
	replace    bool
	foreign    []ForeignHook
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

// adoptExecutable lets an unrecorded entry that runs the requested absolute
// executable, in any of the forms kit writes it, be adopted whatever its
// arguments. A relative or moved executable stays foreign.
func (o *ownership) adoptExecutable(executable string) {
	executable = strings.TrimSpace(executable)
	if !filepath.IsAbs(executable) {
		return
	}
	o.executable = []string{
		executable, quotePOSIXArgument(executable), quoteWindowsArgument(executable),
		"& " + quotePowerShellArgument(executable),
	}
}

// adopt notes an entry the current registration writes, which may adopt an
// identical unrecorded entry.
func (o *ownership) adopt(event, command string) {
	if o.adoptable == nil {
		o.adoptable = map[string]bool{}
	}
	o.adoptable[entryHash(event, command)] = true
}

// want notes an entry install appends: adoptable and recorded.
func (o *ownership) want(event, command string) {
	o.adopt(event, command)
	o.keep(event, command)
}

// keep records an entry the written config holds.
func (o *ownership) keep(event, command string) {
	if o.kept == nil {
		o.kept = map[string]bool{}
	}
	o.kept[entryHash(event, command)] = true
}

// claims reports whether a command containing the marker belongs to the
// application. An entry declaring another manager is never adopted.
func (o *ownership) claims(event, command, manager string) bool {
	if o.replace {
		return true
	}
	hash := entryHash(event, command)
	if o.recorded != nil {
		return o.recorded[hash]
	}
	if manager != "" {
		return false
	}
	return o.adoptable[hash] || slices.ContainsFunc(o.executable, func(executable string) bool {
		return command == executable || strings.HasPrefix(command, executable+" ")
	})
}

// owns reports whether a registration belongs to the application, noting a
// marker entry that does not as foreign. fields holds the entry's maps, most
// specific first, for the managed-by key.
func (o *ownership) owns(event, matcher, command string, fields ...map[string]any) bool {
	if !strings.Contains(command, o.marker) {
		return false
	}
	manager := managedBy(command, fields...)
	if o.claims(event, command, manager) {
		return true
	}
	o.foreign = append(o.foreign, ForeignHook{Event: event, Matcher: matcher, Command: command, ManagedBy: manager})
	return false
}

// managedBy returns the manager named by a trailing " # <manager>:<entry>"
// comment on command, or else by a "<manager>:<entry>" _managedBy key in the
// first of fields that has one.
func managedBy(command string, fields ...map[string]any) string {
	key := ""
	for _, field := range fields {
		if value, ok := field["_managedBy"].(string); ok {
			key = value
			break
		}
	}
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

// ownershipState holds the sidecar contents before a mutation, while the
// config is written, and after it. Nil contents mean no sidecar.
type ownershipState struct {
	path                   string
	before, interim, after []byte
}

// state computes the sidecar contents. Install records the entries the
// written config holds, and while it writes the config also keeps the old
// record, so a failed write leaves those entries owned. Uninstall drops the
// marker after the config is written.
func (o *ownership) state(uninstall bool) (ownershipState, error) {
	if o.path == "" {
		return ownershipState{}, nil
	}
	state := ownershipState{path: o.path}
	var err error
	if state.before, err = encodeOwnership(o.owned); err != nil {
		return ownershipState{}, err
	}
	owned := maps.Clone(o.owned)
	delete(owned, o.marker)
	if !uninstall && len(o.kept) > 0 {
		owned[o.marker] = slices.Sorted(maps.Keys(o.kept))
	}
	if state.after, err = encodeOwnership(owned); err != nil {
		return ownershipState{}, err
	}
	state.interim = state.before
	if !uninstall {
		hashes := map[string]bool{}
		maps.Copy(hashes, o.kept)
		for _, hash := range o.owned[o.marker] {
			hashes[hash] = true
		}
		owned[o.marker] = slices.Sorted(maps.Keys(hashes))
		if state.interim, err = encodeOwnership(owned); err != nil {
			return ownershipState{}, err
		}
	}
	return state, nil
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

// write replaces the sidecar contents from with to, deleting it for nil.
func (s ownershipState) write(from, to []byte) error {
	if s.path == "" || bytes.Equal(from, to) {
		return nil
	}
	if to != nil {
		return writeConfig(s.path, to)
	}
	if err := os.Remove(s.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove agent hook ownership %s: %w", s.path, err)
	}
	return nil
}
