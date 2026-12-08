package agentmcp

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/kit/atomicfile"
)

// InstallOptions registers one caller-owned server name. A same-named entry is
// the application's when it declares no other manager and either Install
// recorded writing it or, with no record, it equals the current registration.
// Install records ownership in a .<config name>.agentmcp sidecar beside the
// config. Any other same-named entry is foreign: Install leaves it and returns
// ErrForeignServer unless ReplaceForeign is set, which replaces it whole.
// For Claude Code and Codex, updating an owned entry on the same transport
// replaces command, args, url, type, bearer_token_env_var, env and the header
// maps, and keeps the user's other settings. Other agents' entries are
// replaced whole, so any setting added to them makes the entry foreign.
// PreviousBearerTokenEnvVar names the bearer variable an earlier registration
// used, so an unrecorded entry using it is adopted.
// ConfigPath overrides the user config path with a file using the same top-level
// schema. Nested Claude local-scope entries and Copilot bare server maps are not
// handled by this option. Use a stable, application-namespaced Name.
type InstallOptions struct {
	ConfigPath     string
	Name           string
	Server         Server
	ReplaceForeign bool
}

// Result contains the planned or completed config mutation. Data can include
// credentials and must be handled like the original config file. Foreign names
// the same-named server the application did not write and left in place.
type Result struct {
	Agent      Agent
	ConfigPath string
	Changed    bool
	Data       []byte
	Foreign    *ForeignServer

	state recordState
}

// MarshalConfig returns a complete standalone client configuration document
// containing one named server for the caller to save or merge. It reads and
// writes no client files. Data can include credentials.
func MarshalConfig(agent Agent, name string, server Server) ([]byte, error) {
	entry, err := prepareConfig(agent, name, server)
	if err != nil {
		return nil, err
	}
	p, err := planConfig(agent, nil, name, entry, false, false)
	return p.data, err
}

func prepareConfig(agent Agent, name string, server Server) (map[string]any, error) {
	if _, ok := LookupProfile(agent); !ok {
		return nil, fmt.Errorf("unsupported MCP agent %q", agent)
	}
	if strings.TrimSpace(name) == "" {
		return nil, errors.New("MCP server name is required")
	}
	return server.native(agent)
}

// plan is a computed registration. previous is the entry found under the
// name before merging, manager the manager it declares, and written the entry
// the config holds afterward.
type plan struct {
	data              []byte
	changed, present  bool
	previous, written map[string]any
	manager           string
}

// planConfig computes the config with entry under name. replace writes entry
// whole instead of keeping user settings; checkOnly skips encoding the config.
func planConfig(agent Agent, original []byte, name string, entry map[string]any, replace, checkOnly bool) (plan, error) {
	if agent == AgentCodex || agent == AgentHermes {
		return planDocument(agent, original, name, entry, replace, checkOnly)
	}
	return planJSON(agent, original, name, entry, replace)
}

// PlanInstall computes a registration without writing files. Other server
// entries, settings, and comments are retained. Comments on replaced fields
// remain next to the replacement. Formatting may change; unchanged files retain
// all bytes. A same-named server the application did not write returns
// ErrForeignServer, named in Result.Foreign, unless ReplaceForeign is set.
func PlanInstall(agent Agent, opts InstallOptions) (Result, error) {
	entry, err := prepareConfig(agent, opts.Name, opts.Server)
	if err != nil {
		return Result{}, err
	}
	path := opts.ConfigPath
	if path == "" {
		path, err = ConfigPath(agent)
		if err != nil {
			return Result{}, err
		}
	}
	original, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return Result{}, fmt.Errorf("read MCP config %s: %w", path, err)
	}
	p, err := planConfig(agent, original, opts.Name, entry, false, false)
	if err != nil {
		return Result{}, fmt.Errorf("plan MCP config %s: %w", path, err)
	}
	sidecar, records, err := loadOwnership(path)
	if err != nil {
		return Result{}, err
	}
	old, foreign, err := classify(agent, opts.Name, p, records[opts.Name], registrations(agent, opts.Server, entry))
	if err != nil {
		return Result{}, err
	}
	if foreign != nil {
		if !opts.ReplaceForeign {
			return Result{Agent: agent, ConfigPath: path, Foreign: foreign}, ErrForeignServer
		}
		if p, err = planConfig(agent, original, opts.Name, entry, true, false); err != nil {
			return Result{}, fmt.Errorf("plan MCP config %s: %w", path, err)
		}
	}
	written, err := fingerprint(agent, p.written)
	if err != nil {
		return Result{}, err
	}
	state := newRecordState(sidecar, records, opts.Name, old, written)
	return Result{Agent: agent, ConfigPath: path, Changed: p.changed, Data: p.data, state: state}, nil
}

// Install registers a named server atomically. Callers must serialize changes
// to the same config file. It preserves existing modes and follows an existing
// config symlink. It records the old and new entries in the sidecar before the
// config write and the new entry alone after it, so the entry stays owned if a
// write fails; recording an adopted entry needs a writable sidecar directory.
// An error wrapping atomicfile.ErrPublished returns the populated result
// because the config mutation has already become visible.
func Install(agent Agent, opts InstallOptions) (Result, error) {
	result, err := PlanInstall(agent, opts)
	if err != nil {
		return result, err
	}
	state := result.state
	// A record published without being durable still lets the config write proceed.
	var published error
	if err := state.write(state.before, state.interim); err != nil {
		if !errors.Is(err, atomicfile.ErrPublished) {
			return Result{}, err
		}
		published = err
	}
	if result.Changed {
		if err := writeConfig(result.ConfigPath, result.Data); err != nil {
			if errors.Is(err, atomicfile.ErrPublished) {
				return result, err
			}
			// The interim record still holds the old entry, so it stays owned.
			return Result{}, err
		}
	}
	if err := state.write(state.interim, state.after); err != nil {
		if result.Changed && !errors.Is(err, atomicfile.ErrPublished) {
			err = fmt.Errorf("MCP config written (%w), but %w", atomicfile.ErrPublished, err)
		}
		return result, err
	}
	return result, published
}

func writeConfig(path string, data []byte) error {
	writePath := path
	options := []atomicfile.Option{atomicfile.WithPerm(0o600), atomicfile.WithPreserveMode()}
	info, err := os.Lstat(writePath)
	switch {
	case err == nil && info.Mode()&os.ModeSymlink != 0:
		options = append(options, atomicfile.WithFollowLink())
		writePath, err = filepath.EvalSymlinks(writePath)
		if err != nil {
			return fmt.Errorf("resolve MCP config link: %w", err)
		}
	case err != nil && !errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("inspect MCP config: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(writePath), 0o700); err != nil {
		return fmt.Errorf("create MCP config directory: %w", err)
	}
	if err := atomicfile.WriteFile(path, data, options...); err != nil {
		return fmt.Errorf("write MCP config: %w", err)
	}
	return nil
}
