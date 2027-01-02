package agenthook

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"maps"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"mvdan.cc/sh/v3/syntax"

	ownstore "go.kenn.io/kit/internal/ownership"
)

// ErrForeignHook reports marker hooks the application did not write; the
// returned Result lists them in Foreign.
var ErrForeignHook = errors.New("agent hook config holds hooks this application did not write")

// ForeignHook is a marker registration the application did not write. Event
// is the agent's native event name. CommandWindows is the handler's Windows
// command when it holds the marker. ManagedBy names the manager a trailing
// " # <manager>:<entry>" command comment or "_managedBy" field declares.
type ForeignHook struct {
	Event          string
	Matcher        string
	Command        string
	CommandWindows string
	ManagedBy      string
}

// String names the hook by event, commands, matcher, and manager, so entries
// that differ only by matcher stay distinguishable.
func (h ForeignHook) String() string {
	s := fmt.Sprintf("%s %q", printable(h.Event), h.Command)
	if h.CommandWindows != "" {
		s += fmt.Sprintf(" (Windows %q)", h.CommandWindows)
	}
	if h.Matcher != "" {
		s += fmt.Sprintf(" (matcher %q)", h.Matcher)
	}
	if h.ManagedBy != "" {
		s += " (managed by " + printable(h.ManagedBy) + ")"
	}
	return s
}

// printable quotes text that could change a terminal. A project's config can
// hold any characters.
func printable(text string) string {
	if quoted := strconv.Quote(text); quoted != `"`+text+`"` {
		return quoted
	}
	return text
}

// ownership decides which marker entries install and uninstall may replace or
// remove, and collects the others in foreign.
type ownership struct {
	marker        string
	path          string              // sidecar path; empty when none is kept
	owned         map[string][]string // every marker's record, as loaded
	adoptable     map[string]bool
	adoptableArgs map[string]bool
	matchArgs     bool
	former        map[string]any // handler fields earlier kit versions wrote
	claimed       map[string]bool
	kept          map[string]bool
	replace       bool
	foreign       []ForeignHook
}

func ownershipPath(configPath string) string { return ownstore.Path(configPath, ".agenthook") }

// newOwnership reads the sidecar beside configPath; a missing one is empty.
// Script profiles own their whole module, so they keep no sidecar.
func newOwnership(spec profileSpec, configPath string, opts InstallOptions) (*ownership, error) {
	if spec.format == formatScript {
		return &ownership{marker: opts.Marker, replace: true}, nil
	}
	path := ownershipPath(configPath)
	owned, err := ownstore.Load(path, "agent hook")
	if err != nil {
		return nil, err
	}
	return &ownership{marker: opts.Marker, path: path, owned: owned, replace: opts.ReplaceForeign, matchArgs: opts.AdoptMatchingArguments, former: formerHandler(spec, opts)}, nil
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
func (o *ownership) adopt(event, matcher string, text hookText) {
	o.adoptable = addHash(o.adoptable, event, matcher, text.print())
	if o.matchArgs {
		if key, ok := text.argsKey(); ok {
			o.adoptableArgs = addHash(o.adoptableArgs, event, matcher, key)
		}
	}
}

func (o *ownership) keep(event, matcher, command string) {
	o.kept = addHash(o.kept, event, matcher, command)
}

func (o *ownership) want(event, matcher string, text hookText) {
	o.adopt(event, matcher, text)
	o.keep(event, matcher, text.print())
}

// hookText is an entry's command text in the forms ownership reads.
type hookText struct {
	variants []func() ([]string, error)
	fold     []bool   // fold[i] marks variant i a Windows command, whose executable names ignore case and extension
	command  string   // shown to callers in ForeignHook.Command
	printKey string   // typed fingerprint text; falls back to command + windows
	windows  string   // a nested handler's commandWindows
	markers  []string // each tested for the marker on its own
	shell    []string // POSIX/PowerShell commands, whose trailing comment may name a manager
}

func shellText(command string) hookText {
	return hookText{command: command, markers: []string{command}, shell: []string{command}, fold: []bool{runtime.GOOS == "windows"}, variants: []func() ([]string, error){func() ([]string, error) { return nativeHookWords(command) }}}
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

// commandVariant returns nil only for an absent command field.
func commandVariant(entry map[string]any, field string, parse func(string) ([]string, error)) func() ([]string, error) {
	value, present := entry[field]
	if !present {
		return nil
	}
	return func() ([]string, error) {
		command, _ := value.(string)
		return parse(command)
	}
}

// argsKey preserves slot and argument boundaries, and names each executable
// by its file name so a moved install keeps its identity.
func (t hookText) argsKey() (string, bool) {
	args := make([][]string, len(t.variants))
	for i, parse := range t.variants {
		if parse == nil {
			continue
		}
		words, err := parse()
		if err != nil || len(words) == 0 || words[0] == "" {
			return "", false
		}
		for _, word := range words {
			if strings.ContainsRune(word, 0) {
				return "", false
			}
		}
		args[i] = append([]string{executableName(words[0], i < len(t.fold) && t.fold[i])}, words[1:]...)
	}
	key, err := json.Marshal(args)
	return string(key), err == nil
}

// marked reports whether text holds the marker, reading parsed words when
// adoption is on or the entry's fingerprint is recorded.
func (o *ownership) marked(event, scope string, text hookText) bool {
	return text.contains(o.marker) || (o.matchArgs || o.recorded(event, scope, text)) && text.parsedContains(o.marker)
}

func (o *ownership) recorded(event, scope string, text hookText) bool {
	return slices.Contains(o.owned[o.marker], entryHash(event, scope, text.print()))
}

// parsedContains tests marker against the entry's parsed words.
func (t hookText) parsedContains(marker string) bool {
	for _, parse := range t.variants {
		if parse == nil {
			continue
		}
		words, err := parse()
		if err == nil && strings.Contains(strings.Join(slices.Collect(expansionBoundaries(words)), " "), marker) {
			return true
		}
	}
	return false
}

// expansionBoundaries yields words with each expanded one, tagged by a leading
// NUL, replaced by a lone NUL so its source text never matches a marker.
func expansionBoundaries(words []string) iter.Seq[string] {
	return func(yield func(string) bool) {
		for _, word := range words {
			if strings.HasPrefix(word, "\x00") {
				word = "\x00"
			}
			if !yield(word) {
				return
			}
		}
	}
}

// foreign names the entry as a ForeignHook, showing its Windows command when selected.
func (t hookText) foreign(event, matcher, manager string, showWindows bool) ForeignHook {
	h := ForeignHook{Event: event, Matcher: matcher, Command: t.command, ManagedBy: manager}
	if showWindows && t.windows != "" {
		h.CommandWindows = t.windows
	}
	return h
}

// previouslyOwned reports whether a marker entry already belonged to the
// application before ReplaceForeign is applied.
func (o *ownership) previouslyOwned(event, scope string, text hookText, hook, group map[string]any) bool {
	if !o.marked(event, scope, text) || managedBy(text, hook, group) != "" {
		return false
	}
	hash := entryHash(event, scope, text.print())
	if hashes, recorded := o.owned[o.marker]; recorded && (len(hashes) == 0 || slices.Contains(hashes, hash) || !o.matchArgs) {
		return slices.Contains(hashes, hash)
	}
	if o.adoptable[hash] {
		return true
	}
	if o.matchArgs {
		if key, ok := text.argsKey(); ok {
			return o.adoptableArgs[entryHash(event, scope, key)]
		}
	}
	return false
}

// claims reports whether a marker entry belongs to the application. hook and
// group are read for _managedBy keys. scope distinguishes namespaces such as
// Antigravity group names without altering ForeignHook.Matcher.
func (o *ownership) claims(event, scope string, text hookText, hook, group map[string]any) bool {
	if !o.marked(event, scope, text) {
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
	if o.marked(event, scope, text) {
		o.foreign = append(o.foreign, text.foreign(event, matcher, managedBy(text, hook, group), o.matchArgs || strings.Contains(text.windows, o.marker)))
	}
	return false
}

// ManagedBy returns the manager declared by a native hook entry and its
// enclosing matcher group, or an empty string if neither declares one. Pass
// the decoded entry as hook and its group as group; group may be nil. Shell
// comments take precedence over the entry's _managedBy field, which takes
// precedence over the group's. Antigravity on Windows ignores shell comments.
// This does not consult ownership sidecars, so an
// empty result does not establish that a hook belongs to the caller.
// Hermes scalar manager values are converted to text; YAML null becomes "null".
// Script profiles own their module and do not use manager tags.
func ManagedBy(agent Agent, hook, group map[string]any) (string, error) {
	spec, ok := profiles[agent]
	if !ok {
		return "", fmt.Errorf("unsupported agent hook integration %q", agent)
	}
	var text hookText
	switch spec.format {
	case formatNestedJSON:
		text = nestedText(hook)
	case formatDirectJSON:
		text = directText(hook)
	case formatHermesYAML:
		command, _ := hook["command"].(string)
		text = shellText(command)
	case formatAgyJSON:
		text = agyText(hook)
	case formatScript:
		return "", nil
	}
	return managedBy(text, managerFields(agent, hook), group), nil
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
	if manager := ownstore.ManagedBy(hook); manager != "" {
		return manager
	}
	return ownstore.ManagedBy(group)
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
	before := ownstore.Encode(o.owned)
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
	union := slices.Compact(slices.Sorted(slices.Values(slices.Concat(o.owned[o.marker], kept, slices.Sorted(maps.Keys(o.claimed))))))
	return ownershipState{o.path, before, o.record(union), o.record(kept)}
}

// record encodes the sidecar with hashes as the marker's record. A nil slice
// deletes the marker's entry; a non-nil empty slice records zero owned hooks.
func (o *ownership) record(hashes []string) []byte {
	return ownstore.Record(o.owned, o.marker, hashes)
}

// write replaces the sidecar contents from with to, deleting it for nil.
func (s ownershipState) write(from, to []byte) error {
	return ownstore.Write(s.path, "agent hook", from, to, func(path string, data []byte) error {
		return writeConfig(path, data, false)
	})
}
