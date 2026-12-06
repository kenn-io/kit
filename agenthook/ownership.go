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

// ErrForeignHook reports marker hooks the application did not write; the
// returned Result lists them in Foreign.
var ErrForeignHook = errors.New("agent hook config holds hooks this application did not write")

// ForeignHook is a marker registration the application did not write. Event
// is the agent's native event name. ManagedBy names the manager a trailing
// " # <manager>:<entry>" command comment or "_managedBy" field declares.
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

// ownership decides which marker entries install and uninstall may replace or
// remove, and collects the others in foreign.
type ownership struct {
	marker    string
	path      string              // sidecar path; empty when none is kept
	owned     map[string][]string // every marker's record, as loaded
	adoptable map[string]bool
	claimed   map[string]bool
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

func addHash(set map[string]bool, event, matcher, command string) map[string]bool {
	if set == nil {
		set = map[string]bool{}
	}
	set[entryHash(event, matcher, command)] = true
	return set
}

func (o *ownership) hasRecord() bool {
	_, recorded := o.owned[o.marker]
	return recorded
}

// adopt notes an entry the current registration writes, so an identical
// unrecorded entry is the application's; keep notes one the written config
// holds; want does both.
func (o *ownership) adopt(event, matcher, command string) {
	o.adoptable = addHash(o.adoptable, event, matcher, command)
}

func (o *ownership) keep(event, matcher, command string) {
	o.kept = addHash(o.kept, event, matcher, command)
}

func (o *ownership) want(event, matcher, command string) {
	o.adopt(event, matcher, command)
	o.keep(event, matcher, command)
}

// hookText is an entry's command text in the forms ownership reads.
type hookText struct {
	command  string   // shown to callers in ForeignHook.Command
	printKey string   // typed fingerprint text; falls back to command + windows
	windows  string   // a nested handler's commandWindows
	markers  []string // each tested for the marker on its own
	shell    []string // POSIX/PowerShell commands, whose trailing comment may name a manager
}

func shellText(command string) hookText {
	return hookText{command: command, markers: []string{command}, shell: []string{command}}
}

// print returns the text an entry's fingerprint covers.
func (t hookText) print() string {
	if t.printKey != "" {
		return t.printKey
	}
	if t.windows == "" {
		return t.command
	}
	return t.command + "\x00" + t.windows
}

func (t hookText) contains(marker string) bool {
	return slices.ContainsFunc(t.markers, func(text string) bool { return strings.Contains(text, marker) })
}

// previouslyOwned reports whether a marker entry already belonged to the
// application before ReplaceForeign is applied.
func (o *ownership) previouslyOwned(event, scope string, text hookText, hook, group map[string]any) bool {
	if !text.contains(o.marker) || managedBy(text, hook, group) != "" {
		return false
	}
	hash := entryHash(event, scope, text.print())
	if hashes, recorded := o.owned[o.marker]; recorded {
		return slices.Contains(hashes, hash)
	}
	return o.adoptable[hash]
}

// claims reports whether a marker entry belongs to the application. hook and
// group are read for _managedBy keys. scope distinguishes namespaces such as
// Antigravity group names without altering ForeignHook.Matcher.
func (o *ownership) claims(event, scope string, text hookText, hook, group map[string]any) bool {
	if !text.contains(o.marker) {
		return false
	}
	if !o.replace && !o.previouslyOwned(event, scope, text, hook, group) {
		return false
	}
	o.claimed = addHash(o.claimed, event, scope, text.print())
	return true
}

// owns is claims, noting a marker entry that is not the application's as
// foreign.
func (o *ownership) owns(event, matcher string, text hookText, hook, group map[string]any) bool {
	return o.ownsIn(event, matcher, matcher, text, hook, group)
}

func (o *ownership) ownsIn(event, matcher, scope string, text hookText, hook, group map[string]any) bool {
	if o.claims(event, scope, text, hook, group) {
		return true
	}
	if text.contains(o.marker) {
		o.foreign = append(o.foreign, ForeignHook{
			Event: event, Matcher: matcher, Command: text.command, ManagedBy: managedBy(text, hook, group),
		})
	}
	return false
}

// mapManagedBy returns the manager named by a "_managedBy" key on m (either
// "<manager>:<entry>" or a bare "<manager>"), or empty string when absent.
func mapManagedBy(m map[string]any) string {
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

// managedBy returns the manager named by a trailing " # <manager>:<entry>"
// comment on one of text's shell commands, never an exec-form argument, or
// else by a "<manager>:<entry>" _managedBy key on the hook entry or its
// enclosing group.
func managedBy(text hookText, hook, group map[string]any) string {
	for _, command := range text.shell {
		if manager, _, ok := strings.Cut(trailingComment(command), ":"); ok && manager != "" && !strings.ContainsAny(manager, " \t") {
			return manager
		}
	}
	if manager := mapManagedBy(hook); manager != "" {
		return manager
	}
	return mapManagedBy(group)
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

// state computes the sidecar contents. While install writes the config, the
// record holds the old and new entries, so a failed write leaves both owned.
// Uninstall drops the marker after the config is written unless foreign hooks
// remain, in which case an explicit empty record prevents a retry from
// adopting them without ReplaceForeign.
func (o *ownership) state(uninstall, changed bool) ownershipState {
	if o.path == "" {
		return ownershipState{}
	}
	before := encodeOwnership(o.owned)
	if uninstall {
		if len(o.foreign) > 0 && (o.hasRecord() || changed) {
			interim := before
			if !o.hasRecord() && changed {
				interim = o.record(slices.Sorted(maps.Keys(o.claimed)))
			}
			return ownershipState{o.path, before, interim, o.record([]string{})}
		}
		return ownershipState{o.path, before, before, o.record(nil)}
	}
	kept := slices.Sorted(maps.Keys(o.kept))
	union := slices.Compact(slices.Sorted(slices.Values(slices.Concat(o.owned[o.marker], kept))))
	return ownershipState{o.path, before, o.record(union), o.record(kept)}
}

// record encodes the sidecar with hashes as the marker's record. A nil slice
// deletes the marker's entry; a non-nil empty slice records zero owned hooks.
func (o *ownership) record(hashes []string) []byte {
	owned := maps.Clone(o.owned)
	delete(owned, o.marker)
	if hashes != nil {
		owned[o.marker] = hashes
	}
	return encodeOwnership(owned)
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
