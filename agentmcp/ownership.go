package agentmcp

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"go.kenn.io/kit/atomicfile"
	"go.kenn.io/kit/internal/ownership"
)

// ErrForeignServer reports a same-named server the application did not write;
// the server stays in place unless InstallOptions.ReplaceForeign is set.
var ErrForeignServer = errors.New("agent MCP config holds a same-named server this application did not write")

// ForeignServer names a server the application did not write, without its
// configuration values. ManagedBy names the manager the entry declares, if any.
type ForeignServer struct {
	Name      string
	ManagedBy string
}

// replacedKeys are the launch fields tracked for Claude Code and Codex. Changing this list or the
// fingerprint encoding needs a new sidecar version.
var replacedKeys = []string{
	"args", "bearer_token_env_var", "command", "type", "url",
}

// mergesEntries reports whether an install keeps the user's other keys in an
// existing entry. Other agents' entries are replaced whole.
func mergesEntries(agent Agent) bool {
	return agent == AgentClaude || agent == AgentCodex
}

// fingerprint hashes launch fields for merging agents and the whole entry for
// other agents, storing only the hash.
func fingerprint(agent Agent, entry map[string]any) (string, error) {
	values := maps.Clone(entry)
	if mergesEntries(agent) {
		maps.DeleteFunc(values, func(key string, _ any) bool { return !slices.Contains(replacedKeys, key) })
	}
	dropEmptyFields(values)
	data, err := encodeJSON(values)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// registrations returns the entries the application would write today: entry,
// and the entry PreviousBearerTokenEnvVar would have produced, so an install
// from before a bearer change is adopted.
func registrations(agent Agent, server Server, entry map[string]any) []map[string]any {
	entries := []map[string]any{entry}
	if server.PreviousBearerTokenEnvVar != "" {
		server.BearerTokenEnvVar, server.PreviousBearerTokenEnvVar = server.PreviousBearerTokenEnvVar, ""
		if previous, err := server.native(agent); err == nil {
			entries = append(entries, previous)
		}
	}
	return entries
}

// classify decides whether the entry p found under name is the application's.
// It is when it declares no manager and either its fingerprint is in record,
// or it has no record and matches a current registration. It returns the owned
// entry's fingerprint, or the foreign server.
func classify(agent Agent, name string, p plan, record []string, current []map[string]any) (string, *ForeignServer, error) {
	if !p.present {
		return "", nil, nil
	}
	if p.manager != "" || p.previous == nil {
		return "", &ForeignServer{Name: name, ManagedBy: p.manager}, nil
	}
	old, err := fingerprint(agent, p.previous)
	if err != nil {
		return "", nil, err
	}
	if slices.Contains(record, old) {
		return old, nil, nil
	}
	for i := 0; len(record) == 0 && i < len(current); i++ {
		want, err := fingerprint(agent, current[i])
		if err != nil {
			return "", nil, err
		}
		if old == want {
			return old, nil, nil
		}
	}
	return "", &ForeignServer{Name: name}, nil
}

// recordState holds the sidecar contents before an install, while it writes
// the config, and after. While the config is written the record holds the old
// and new fingerprints for owned updates; takeovers remain unrecorded until
// their config write succeeds.
type recordState struct {
	path                   string
	before, interim, after []byte
}

func newRecordState(path string, records map[string][]string, name, old, written string) recordState {
	before := ownership.Encode(records)
	interim := before
	if old != "" {
		hashes := append(slices.Clone(records[name]), old, written)
		hashes = slices.Compact(slices.Sorted(slices.Values(hashes)))
		interim = ownership.Record(records, name, hashes)
	}
	return recordState{
		path:    path,
		before:  before,
		interim: interim,
		after:   ownership.Record(records, name, []string{written}),
	}
}

func (s recordState) write(from, to []byte) error {
	return ownership.Write(s.path, "agent MCP", from, to, func(path string, data []byte) error {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return err
		}
		return atomicfile.WriteFile(path, data, atomicfile.WithPerm(0o600), atomicfile.WithPreserveMode())
	})
}

func loadOwnership(configPath string) (string, map[string][]string, error) {
	path := ownership.Path(configPath, ".agentmcp")
	records, err := ownership.Load(path, "agent MCP")
	return path, records, err
}
