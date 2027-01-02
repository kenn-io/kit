package agentmcp

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"go.kenn.io/kit/atomicfile"
	"go.kenn.io/kit/internal/configfile"
	"go.kenn.io/kit/pathresolve"
	"go.kenn.io/kit/safefileio"
)

// InstallOptions registers one caller-owned server name. A same-named entry is
// the application's when it declares no other manager and either Install
// recorded writing it in a .<config name>.agentmcp sidecar beside the config
// or, with no record, its launch fields (for other agents, the whole entry)
// match the current registration. Any other same-named entry is foreign:
// Install leaves it and returns ErrForeignServer unless ReplaceForeign is set,
// which replaces it whole. An owned entry for Claude Code and Codex keeps user
// settings when updated, including across a switch between a local command and
// a URL, which drops only the old kind's fields. Supplied env and header values
// override matching user values. Other entries are replaced.
// PreviousBearerTokenEnvVar identifies an old bearer setting to remove.
// ConfigPath overrides the user config path with a file using the same top-level
// schema. Nested Claude local-scope entries and Copilot bare server maps are not
// handled by this option. Use a stable, application-namespaced Name.
// WorkspaceDir bounds ConfigPath and any symlinks it traverses to that workspace
// directory; it requires ConfigPath. When ConfigPath targets a non-user file and
// WorkspaceDir is empty, links must stay within ConfigPath's directory.
type InstallOptions struct {
	WorkspaceDir   string
	ConfigPath     string
	Name           string
	Server         Server
	ReplaceForeign bool
	// AllowInPlaceOnBusy falls back to overwriting an existing regular config
	// file in place when atomic replacement fails with EBUSY (for example, on
	// a single-file container bind mount). By default atomic replacement fails
	// closed. When the config holds a literal credential, the existing file
	// must already satisfy private current-user permissions before it is
	// modified in place.
	AllowInPlaceOnBusy bool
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

	state             recordState
	allowedRoot       string
	literalCredential bool
}

// MarshalConfig returns a complete standalone client configuration document
// containing one named server for the caller to save or merge. It reads and
// writes no client files. Data can include credentials.
func MarshalConfig(agent Agent, name string, server Server) ([]byte, error) {
	entry, err := prepareConfig(agent, name, server)
	if err != nil {
		return nil, err
	}
	p, err := planConfig(agent, nil, name, entry, server.PreviousBearerTokenEnvVar, false, false)
	return p.data, err
}

var errInvalidCodexServerName = errors.New("codex rejects MCP server name")

func prepareConfig(agent Agent, name string, server Server) (map[string]any, error) {
	if _, ok := LookupProfile(agent); !ok {
		return nil, fmt.Errorf("unsupported MCP agent %q", agent)
	}
	if strings.TrimSpace(name) == "" {
		return nil, errors.New("MCP server name is required")
	}
	entry, err := server.native(agent)
	if err != nil {
		return nil, err
	}
	if agent == AgentCodex && !validCodexServerName(name) {
		return nil, fmt.Errorf("%w %q: must match ^[a-zA-Z0-9_:@/.-]+$", errInvalidCodexServerName, name)
	}
	return entry, nil
}

func validCodexServerName(name string) bool {
	const allowed = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-:@/."
	return name != "" && !strings.ContainsFunc(name, func(r rune) bool {
		return !strings.ContainsRune(allowed, r)
	})
}

// plan is a computed registration. previous is the entry found under the
// name before merging, manager the manager it declares, and written the entry
// the config holds afterward.
type plan struct {
	data                 []byte
	changed, present     bool
	previous, written    map[string]any
	manager              string
	hasLiteralCredential bool
}

// planConfig computes the config with entry under name. replace writes entry
// whole instead of keeping user settings; checkOnly skips encoding the config.
func planConfig(agent Agent, original []byte, name string, entry map[string]any, owned string, replace, checkOnly bool) (plan, error) {
	if agent == AgentCodex || agent == AgentHermes {
		return planDocument(agent, original, name, entry, owned, replace, checkOnly)
	}
	return planJSON(agent, original, name, entry, owned, replace, checkOnly)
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
	path, allowedRoot, err := resolveInstallPath(agent, opts)
	if err != nil {
		return Result{}, err
	}
	if allowedRoot != "" {
		if err := checkConfinedPath(path, allowedRoot, "MCP config"); err != nil {
			return Result{}, err
		}
		if err := checkConfinedPath(ownershipPath(path), allowedRoot, "MCP ownership"); err != nil {
			return Result{}, err
		}
	}
	original, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return Result{}, fmt.Errorf("read MCP config %s: %w", path, err)
	}
	p, err := planConfig(agent, original, opts.Name, entry, opts.Server.PreviousBearerTokenEnvVar, false, false)
	if err != nil {
		return Result{}, fmt.Errorf("plan MCP config %s: %w", path, err)
	}
	sidecar, records, err := loadOwnership(path)
	if err != nil {
		return Result{}, err
	}
	record, recorded := records[opts.Name]
	old, foreign, err := classify(agent, opts.Name, p, record, recorded, registrations(agent, opts.Server, entry))
	if err != nil {
		return Result{}, err
	}
	if foreign != nil {
		if !opts.ReplaceForeign {
			return Result{Agent: agent, ConfigPath: path, Foreign: foreign}, ErrForeignServer
		}
		if p, err = planConfig(agent, original, opts.Name, entry, opts.Server.PreviousBearerTokenEnvVar, true, false); err != nil {
			return Result{}, fmt.Errorf("plan MCP config %s: %w", path, err)
		}
	}
	written, err := fingerprint(agent, p.written)
	if err != nil {
		return Result{}, err
	}
	state := newRecordState(sidecar, records, opts.Name, old, written, foreign != nil)
	return Result{
		Agent:             agent,
		ConfigPath:        path,
		Changed:           p.changed,
		Data:              p.data,
		state:             state,
		allowedRoot:       allowedRoot,
		literalCredential: p.hasLiteralCredential,
	}, nil
}

type atomicWriter func(path string, data []byte, opts ...atomicfile.Option) error

// Install registers a named server atomically. Callers must serialize changes
// to the same config file. It preserves existing modes unless the resulting
// config contains a literal credential, in which case it writes with private
// current-user permissions, and follows an existing config symlink. Recording
// an adopted entry needs a writable sidecar directory. An error wrapping
// atomicfile.ErrPublished returns the populated result because the config
// mutation has already become visible.
func Install(agent Agent, opts InstallOptions) (Result, error) {
	return install(agent, opts, atomicfile.WriteFile)
}

func install(agent Agent, opts InstallOptions, writeFile atomicWriter) (Result, error) {
	result, err := PlanInstall(agent, opts)
	if err != nil {
		return result, err
	}
	// Record the old and new entries before the config. A record published
	// without being durable still lets the config write proceed.
	state := result.state
	var published error
	if err := state.write(state.before, state.interim, writeFile); err != nil {
		if !errors.Is(err, atomicfile.ErrPublished) {
			return Result{}, err
		}
		published = err
	}
	if result.Changed || result.literalCredential && !isPrivate(result.ConfigPath) {
		preserveMode := !result.literalCredential
		if err := writeConfig(result.ConfigPath, result.allowedRoot, result.Data, preserveMode, opts.AllowInPlaceOnBusy, writeFile); err != nil {
			if errors.Is(err, atomicfile.ErrPublished) {
				if finErr := state.write(state.interim, state.after, writeFile); finErr != nil {
					return result, errors.Join(err, finErr)
				}
				return result, err
			}
			if errors.Is(err, configfile.ErrUncertainState) {
				// File contents on disk are uncertain; keep the interim
				// sidecar covering both old and new entries.
				return Result{}, err
			}
			// Config was not published; roll back the interim record so the
			// unwritten entry is not claimed.
			if rbErr := state.write(state.interim, state.before, writeFile); rbErr != nil {
				return Result{}, errors.Join(err, rbErr)
			}
			return Result{}, err
		}
	}
	if err := state.write(state.interim, state.after, writeFile); err != nil {
		if result.Changed && !errors.Is(err, atomicfile.ErrPublished) {
			err = fmt.Errorf("MCP config written (%w), but %w", atomicfile.ErrPublished, err)
		}
		return result, err
	}
	return result, published
}

func isPrivate(path string) bool {
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	return safefileio.ValidatePrivateCurrentUserFile(file) == nil
}

func writeConfig(path, allowedRoot string, data []byte, preserveMode, allowInPlaceOnBusy bool, writeFile atomicWriter) error {
	if allowedRoot != "" {
		if err := checkConfinedPath(path, allowedRoot, "MCP config"); err != nil {
			return err
		}
	}
	writePath := path
	followLink := false
	var targetInfo fs.FileInfo
	var options []atomicfile.Option
	if preserveMode {
		options = []atomicfile.Option{
			atomicfile.WithPerm(0o600),
			atomicfile.WithPreserveMode(),
			atomicfile.WithPreserveOwner(),
		}
	} else {
		options = []atomicfile.Option{atomicfile.WithPrivate()}
	}
	info, err := os.Lstat(writePath)
	switch {
	case err == nil && info.Mode()&os.ModeSymlink != 0:
		followLink = true
		options = append(options, atomicfile.WithFollowLink())
		writePath, err = pathresolve.EvalSymlinks(writePath)
		if err != nil {
			return fmt.Errorf("resolve MCP config link: %w", err)
		}
		if allowedRoot != "" {
			if err := checkConfinedPath(writePath, allowedRoot, "MCP config"); err != nil {
				return err
			}
		}
		if resolvedInfo, statErr := os.Lstat(writePath); statErr == nil && resolvedInfo.Mode().IsRegular() {
			targetInfo = resolvedInfo
		}
	case err == nil && info.Mode().IsRegular():
		targetInfo = info
	case err != nil && !errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("inspect MCP config: %w", err)
	}
	if err := configfile.MkdirAllPreserveOwner(filepath.Dir(writePath), 0o700); err != nil {
		return fmt.Errorf("create MCP config directory: %w", err)
	}
	if err := writeFile(path, data, options...); err != nil {
		if allowInPlaceOnBusy && configfile.IsReplaceBusyError(err) {
			if allowedRoot != "" {
				if confErr := checkConfinedPath(path, allowedRoot, "MCP config"); confErr != nil {
					return confErr
				}
			}
			var validate func(*os.File) error
			if !preserveMode {
				validate = safefileio.ValidatePrivateCurrentUserFile
			}
			if ipErr := configfile.WriteInPlace(path, data, followLink, writePath, targetInfo, validate); ipErr != nil {
				return fmt.Errorf("write MCP config in place after EBUSY: %w", ipErr)
			}
			return nil
		}
		return fmt.Errorf("write MCP config: %w", err)
	}
	return nil
}

// resolveInstallPath chooses the target config path and, for non-user or
// workspace-scoped installs, the canonical directory that symlinks must stay
// inside. User-global configs return an empty allowedRoot so dotfile symlinks
// continue to work.
func resolveInstallPath(agent Agent, opts InstallOptions) (string, string, error) {
	if opts.WorkspaceDir != "" && opts.ConfigPath == "" {
		return "", "", errors.New("MCP WorkspaceDir requires ConfigPath")
	}
	if opts.ConfigPath == "" {
		path, err := ConfigPath(agent)
		return path, "", err
	}
	path := opts.ConfigPath
	if opts.WorkspaceDir != "" {
		root, err := pathresolve.EvalSymlinksAllowMissing(opts.WorkspaceDir)
		if err != nil {
			return "", "", fmt.Errorf("resolve MCP workspace %s: %w", opts.WorkspaceDir, err)
		}
		return path, root, nil
	}
	if userPath, err := ConfigPath(agent); err == nil && sameConfigLocation(path, userPath) {
		return path, "", nil
	}
	root, err := pathresolve.EvalSymlinksAllowMissing(filepath.Dir(path))
	if err != nil {
		return "", "", fmt.Errorf("resolve MCP config directory %s: %w", filepath.Dir(path), err)
	}
	return path, root, nil
}

func sameConfigLocation(a, b string) bool {
	dirA, errA := pathresolve.EvalSymlinksAllowMissing(filepath.Dir(a))
	dirB, errB := pathresolve.EvalSymlinksAllowMissing(filepath.Dir(b))
	if errA != nil || errB != nil {
		return false
	}
	pathA := filepath.Join(dirA, filepath.Base(a))
	pathB := filepath.Join(dirB, filepath.Base(b))
	if runtime.GOOS == "windows" {
		return strings.EqualFold(pathA, pathB)
	}
	return pathA == pathB
}

func checkConfinedPath(path, allowedRoot, label string) error {
	resolved, err := pathresolve.EvalSymlinksAllowMissing(path)
	if err != nil {
		return fmt.Errorf("resolve %s %s: %w", label, path, err)
	}
	if !isWithinDir(allowedRoot, resolved) {
		return fmt.Errorf("%s %s resolves outside %s", label, path, allowedRoot)
	}
	return nil
}

func isWithinDir(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}
