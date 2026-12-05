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

	"mvdan.cc/sh/v3/syntax"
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
// or remove: those recorded for the marker; with no record, those identical
// to the current registration; or any of them when replace is set. An entry
// declaring another manager is the application's only when replace is set.
// Other marker entries are collected in foreign.
type ownership struct {
	marker    string
	path      string              // sidecar path; empty when none is kept
	owned     map[string][]string // every marker's record, as loaded
	adoptable map[string]bool
	kept      map[string]bool
	replace   bool
	foreign   []ForeignHook
}

func ownershipPath(configPath string) string {
	dir, base := filepath.Split(configPath)
	return filepath.Join(dir, "."+base+".agenthook")
}

// newOwnership reads the sidecar beside configPath; a missing one is empty.
// Script profiles own their whole module, so they keep no sidecar.
func newOwnership(spec profileSpec, configPath string, opts InstallOptions) (*ownership, error) {
	if spec.format == formatScript {
		return &ownership{marker: opts.Marker, replace: true}, nil
	}
	o := &ownership{marker: opts.Marker, path: ownershipPath(configPath), owned: map[string][]string{}, replace: opts.ReplaceForeign}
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
	return o, nil
}

func entryHash(event, matcher, command string) string {
	sum := sha256.Sum256([]byte(event + "\x00" + matcher + "\x00" + command))
	return hex.EncodeToString(sum[:])
}

// adopt notes an entry the current registration writes, so an identical
// unrecorded entry is the application's.
func (o *ownership) adopt(event, matcher, command string) {
	if o.adoptable == nil {
		o.adoptable = map[string]bool{}
	}
	o.adoptable[entryHash(event, matcher, command)] = true
}

// keep records an entry the written config holds.
func (o *ownership) keep(event, matcher, command string) {
	if o.kept == nil {
		o.kept = map[string]bool{}
	}
	o.kept[entryHash(event, matcher, command)] = true
}

// want notes an entry install appends: adoptable and kept.
func (o *ownership) want(event, matcher, command string) {
	o.adopt(event, matcher, command)
	o.keep(event, matcher, command)
}

// hookText is an entry's command text in the forms ownership reads.
type hookText struct {
	command string   // shown, and with windows fingerprinted
	windows string   // a nested handler's commandWindows
	markers []string // each tested for the marker on its own
	shell   []string // shell commands, whose trailing comment may name a manager
}

func shellText(command string) hookText {
	return hookText{command: command, markers: []string{command}, shell: []string{command}}
}

// print returns the text an entry's fingerprint covers.
func (t hookText) print() string {
	if t.windows == "" {
		return t.command
	}
	return t.command + "\x00" + t.windows
}

func (t hookText) contains(marker string) bool {
	return slices.ContainsFunc(t.markers, func(text string) bool { return strings.Contains(text, marker) })
}

// claims reports whether a marker entry belongs to the application. fields
// holds the entry's maps, most specific first, for the _managedBy key.
func (o *ownership) claims(event, matcher string, text hookText, fields ...map[string]any) bool {
	if !text.contains(o.marker) {
		return false
	}
	if o.replace {
		return true
	}
	if managedBy(text, fields...) != "" {
		return false
	}
	hash := entryHash(event, matcher, text.print())
	if hashes, recorded := o.owned[o.marker]; recorded {
		return slices.Contains(hashes, hash)
	}
	return o.adoptable[hash]
}

// owns is claims, noting a marker entry that is not the application's as
// foreign.
func (o *ownership) owns(event, matcher string, text hookText, fields ...map[string]any) bool {
	if o.claims(event, matcher, text, fields...) {
		return true
	}
	if text.contains(o.marker) {
		o.foreign = append(o.foreign, ForeignHook{
			Event: event, Matcher: matcher, Command: text.command, ManagedBy: managedBy(text, fields...),
		})
	}
	return false
}

// managedBy returns the manager named by a trailing " # <manager>:<entry>"
// comment on one of text's shell commands, never an exec-form argument, or
// else by a "<manager>:<entry>" _managedBy key in the first of fields that
// has one.
func managedBy(text hookText, fields ...map[string]any) string {
	for _, command := range text.shell {
		if manager, _, ok := strings.Cut(trailingComment(command), ":"); ok && manager != "" && !strings.ContainsAny(manager, " \t") {
			return manager
		}
	}
	for _, field := range fields {
		if key, ok := field["_managedBy"].(string); ok {
			if manager, _, ok := strings.Cut(key, ":"); ok {
				return strings.TrimSpace(manager)
			}
			return ""
		}
	}
	return ""
}

// trailingComment returns the text of a shell comment that ends command, so a
// quoted "#" is never one. A PowerShell command's leading call operator is
// dropped; its quoting and comments otherwise parse as POSIX ones.
func trailingComment(command string) string {
	command = strings.TrimSpace(strings.TrimPrefix(command, "& "))
	parsed, err := syntax.NewParser(syntax.KeepComments(true)).Parse(strings.NewReader(command), "")
	if err != nil {
		return ""
	}
	comment := ""
	syntax.Walk(parsed, func(node syntax.Node) bool {
		if c, ok := node.(*syntax.Comment); ok && int(c.End().Offset()) == len(command) {
			comment = strings.TrimSpace(c.Text)
		}
		return true
	})
	return comment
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
func (o *ownership) state(uninstall bool) ownershipState {
	if o.path == "" {
		return ownershipState{}
	}
	record := func(hashes map[string]bool) []byte {
		owned := maps.Clone(o.owned)
		delete(owned, o.marker)
		if len(hashes) > 0 {
			owned[o.marker] = slices.Sorted(maps.Keys(hashes))
		}
		return encodeOwnership(owned)
	}
	state := ownershipState{path: o.path, before: encodeOwnership(o.owned)}
	if uninstall {
		state.interim, state.after = state.before, record(nil)
		return state
	}
	union := map[string]bool{}
	maps.Copy(union, o.kept)
	for _, hash := range o.owned[o.marker] {
		union[hash] = true
	}
	state.interim, state.after = record(union), record(o.kept)
	return state
}

func encodeOwnership(owned map[string][]string) []byte {
	if len(owned) == 0 {
		return nil
	}
	data, _ := json.MarshalIndent(ownershipFile{Version: ownershipVersion, Owned: owned}, "", "  ") //nolint:errchkjson // strings always encode as JSON
	return append(data, '\n')
}

// write replaces the sidecar contents from with to, deleting it for nil.
func (s ownershipState) write(from, to []byte) error {
	if s.path == "" || bytes.Equal(from, to) {
		return nil
	}
	if to != nil {
		if err := writeConfig(s.path, to); err != nil {
			return fmt.Errorf("write agent hook ownership %s: %w", s.path, err)
		}
		return nil
	}
	if err := os.Remove(s.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove agent hook ownership %s: %w", s.path, err)
	}
	return nil
}
