package gitcmd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"

	"go.kenn.io/kit/internal/contextio"
)

type safeDirectoryScope struct {
	paths       []string
	fingerprint [32]byte
	values      []string
	// valid reports that fingerprint and values describe the scope's file.
	valid bool
	// readWithGit makes the next read ask Git directly, because the scope has
	// includes or its last read failed.
	readWithGit bool
}

type safeDirectoryCache struct {
	mu      sync.Mutex
	current *safeDirectorySnapshot
}

// Admission bounds unfinished trust-cache filesystem checks to one per process.
var safeDirectoryFilesystem = &safeDirectoryFilesystemAdmission{}

type safeDirectoryFilesystemAdmission struct {
	mu         sync.Mutex
	done       chan struct{}
	ownerEnded <-chan struct{}
}

// evaluateFilesystem runs evaluate under the process-wide admission and a
// probe timeout. It returns false when the check was abandoned; evaluate may
// then still be running, so callers must not read anything it writes.
func evaluateFilesystem(ctx context.Context, evaluate func(context.Context)) bool {
	ctx, cancel := context.WithTimeout(ctx, safeDirectoryProbeTimeout)
	defer cancel()
	admission := safeDirectoryFilesystem
	for ctx.Err() == nil {
		admission.mu.Lock()
		if ctx.Err() != nil {
			admission.mu.Unlock()
			break
		}
		pending, ended := admission.done, admission.ownerEnded
		if pending == nil {
			done := make(chan struct{})
			admission.done, admission.ownerEnded = done, ctx.Done()
			admission.mu.Unlock()
			go func() {
				evaluate(ctx)
				admission.mu.Lock()
				admission.done, admission.ownerEnded = nil, nil
				close(done)
				admission.mu.Unlock()
			}()
			select {
			case <-done:
				return ctx.Err() == nil
			case <-ctx.Done():
				return false
			}
		}
		admission.mu.Unlock()
		select {
		case <-pending:
			continue
		case <-ended:
			select {
			case <-pending:
				continue
			default:
				return false
			}
		case <-ctx.Done():
			return false
		}
	}
	return false
}

type safeDirectorySnapshot struct {
	identity   [32]byte
	executable os.FileInfo
	scopes     map[string]safeDirectoryScope
}

// trustObservation is the per-call view of what a cached snapshot depends on.
type trustObservation struct {
	identity       [32]byte
	executable     os.FileInfo
	sameExecutable bool
	homeAvailable  bool
	homeApplicable bool
}

func safeDirectoryScopes(env []string) []string {
	if gitEnvBool(env, "GIT_CONFIG_NOSYSTEM") {
		return []string{"global"}
	}
	return []string{"system", "global"}
}

func configPathsReusable(env []string) bool {
	if _, set := envValue(env, "GIT_CONFIG"); set {
		return false
	}
	if !gitEnvBool(env, "GIT_CONFIG_NOSYSTEM") {
		system, _ := envValue(env, "GIT_CONFIG_SYSTEM")
		if strings.ContainsAny(system, "\r\n") {
			return false
		}
	}
	global, override := envValue(env, "GIT_CONFIG_GLOBAL")
	paths := []string{global}
	if !override {
		home, _ := envValue(env, "HOME")
		xdg, _ := envValue(env, "XDG_CONFIG_HOME")
		paths = []string{home, xdg}
	}
	for _, path := range paths {
		if strings.ContainsAny(path, "\r\n") || hasParentComponent(path) {
			return false
		}
	}
	return true
}

func hasParentComponent(path string) bool {
	isSeparator := func(r rune) bool {
		return r == '/' || os.PathSeparator == '\\' && r == '\\'
	}
	return slices.Contains(strings.FieldsFunc(path, isSeparator), "..")
}

func isLineBreak(r rune) bool {
	return r == '\n' || r == '\r'
}

func windowsHomeAvailable(ctx context.Context, env []string) (available, applicable bool) {
	_, homeSet := envValue(env, "HOME")
	_, globalSet := envValue(env, "GIT_CONFIG_GLOBAL")
	drive, driveSet := envValue(env, "HOMEDRIVE")
	path, pathSet := envValue(env, "HOMEPATH")
	if runtime.GOOS != "windows" || homeSet || globalSet || !driveSet || !pathSet {
		return false, false
	}
	if ctx.Err() != nil {
		return false, true
	}
	info, err := os.Stat(drive + path)
	if err != nil {
		return false, true
	}
	return info.IsDir(), true
}

// read reuses include-free scopes while their root bytes stay unchanged;
// includes always run Git.
func (c *safeDirectoryCache) read(ctx context.Context, env []string, dir string) []string {
	dirs, _ := c.readWithError(ctx, env, dir)
	return dirs
}

func (c *safeDirectoryCache) readWithError(ctx context.Context, env []string, dir string) ([]string, error) {
	if c == nil || !configPathsReusable(env) {
		return readSafeDirectoriesWithError(ctx, env, dir)
	}
	c.mu.Lock()
	previous := c.current
	c.mu.Unlock()
	observed, ok := observeTrust(ctx, env, previous)
	if !ok {
		return readSafeDirectoriesWithError(ctx, env, dir)
	}
	next := &safeDirectorySnapshot{identity: observed.identity, executable: observed.executable}
	var values []string
	var err error
	if previous == nil {
		values, err = readSafeDirectoriesWithError(ctx, env, dir)
	} else {
		var reused bool
		next.scopes, values, err, reused = reuseSafeDirectoryScopes(ctx, env, dir, observed, previous)
		if !reused {
			return readSafeDirectoriesWithError(ctx, env, dir)
		}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if !observed.homeUnchanged(ctx, env) {
		return readSafeDirectoriesWithError(ctx, env, dir)
	}
	if err != nil {
		if next.scopes != nil {
			c.mu.Lock()
			if c.current == previous && ctx.Err() == nil {
				c.current = next
			}
			c.mu.Unlock()
		}
		return nil, err
	}
	c.mu.Lock()
	if c.current == previous && ctx.Err() == nil {
		c.current = next
	}
	c.mu.Unlock()
	return values, nil
}

// reuseSafeDirectoryScopes reads every scope through the previous snapshot. It
// returns reused=false when the snapshot does not apply or a check was
// abandoned.
func reuseSafeDirectoryScopes(
	ctx context.Context,
	env []string,
	dir string,
	observed trustObservation,
	previous *safeDirectorySnapshot,
) (map[string]safeDirectoryScope, []string, error, bool) {
	if observed.identity != previous.identity || !observed.sameExecutable {
		return nil, nil, nil, false
	}
	scopes, ok := nextSafeDirectoryScopes(ctx, env, dir, observed, previous)
	if !ok {
		return nil, nil, nil, false
	}
	var values []string
	for _, scope := range safeDirectoryScopes(env) {
		var entries []string
		var scopeErr error
		scopes[scope], entries, scopeErr, ok = readCachedScope(ctx, env, dir, scope, scopes[scope])
		if !ok {
			return nil, nil, nil, false
		}
		if scopeErr != nil {
			return scopes, nil, scopeErr, true
		}
		values = append(values, entries...)
	}
	return scopes, values, nil, true
}

// observeTrust identifies the Git executable, environment, and Windows home
// selection that cached scopes depend on.
func observeTrust(
	ctx context.Context, env []string, previous *safeDirectorySnapshot,
) (trustObservation, bool) {
	var observed trustObservation
	var path string
	var err error
	if !evaluateFilesystem(ctx, func(checkCtx context.Context) {
		if checkCtx.Err() != nil {
			return
		}
		path = gitCommand(checkCtx, true).Path
		if checkCtx.Err() != nil {
			return
		}
		observed.executable, err = os.Stat(path)
		if checkCtx.Err() != nil || err != nil {
			return
		}
		observed.homeAvailable, observed.homeApplicable = windowsHomeAvailable(checkCtx, env)
		if checkCtx.Err() == nil && previous != nil {
			observed.sameExecutable = os.SameFile(observed.executable, previous.executable)
		}
	}) || err != nil || observed.executable == nil {
		return trustObservation{}, false
	}
	info := observed.executable
	observed.identity = sha256.Sum256(fmt.Appendf(nil, "%s\x00%d\x00%d\x00%s\x00%t",
		path, info.Size(), info.ModTime().UnixNano(), strings.Join(env, "\x00"), observed.homeAvailable))
	return observed, true
}

func (o trustObservation) homeUnchanged(ctx context.Context, env []string) bool {
	if !o.homeApplicable {
		return true
	}
	var available bool
	return evaluateFilesystem(ctx, func(checkCtx context.Context) {
		available, _ = windowsHomeAvailable(checkCtx, env)
	}) && available == o.homeAvailable
}

// nextSafeDirectoryScopes copies the previous scopes, discovering their file
// paths with git var on the first reuse.
func nextSafeDirectoryScopes(
	ctx context.Context,
	env []string,
	dir string,
	observed trustObservation,
	previous *safeDirectorySnapshot,
) (map[string]safeDirectoryScope, bool) {
	if previous.scopes != nil {
		return maps.Clone(previous.scopes), true
	}
	scopes := make(map[string]safeDirectoryScope)
	for _, scope := range safeDirectoryScopes(env) {
		out, err := safeDirectoryOutput(ctx, env, dir, "var", "GIT_CONFIG_"+strings.ToUpper(scope))
		if err != nil {
			return nil, false
		}
		paths := strings.FieldsFunc(string(out), isLineBreak)
		if scope == "global" && observed.homeApplicable &&
			!discoveredWindowsHome(env, observed.homeAvailable, paths) {
			return nil, false
		}
		scopes[scope] = safeDirectoryScope{paths: paths}
	}
	return scopes, true
}

// discoveredWindowsHome reports whether Git chose the home directory that
// Git for Windows selects from HOMEDRIVE/HOMEPATH or USERPROFILE.
func discoveredWindowsHome(env []string, homeAvailable bool, paths []string) bool {
	expected := filepath.Join(windowsHome(env, homeAvailable), ".gitconfig")
	return filepath.IsAbs(expected) && len(paths) == 2 &&
		filepath.ToSlash(filepath.Clean(paths[1])) == filepath.ToSlash(filepath.Clean(expected))
}

func windowsHome(env []string, homeAvailable bool) string {
	if homeAvailable {
		drive, _ := envValue(env, "HOMEDRIVE")
		path, _ := envValue(env, "HOMEPATH")
		return drive + path
	}
	home, _ := envValue(env, "USERPROFILE")
	return home
}

// readCachedScope returns the scope's next cache state and its entries. It
// returns false when the filesystem check was abandoned.
func readCachedScope(
	ctx context.Context, env []string, dir, scope string, previous safeDirectoryScope,
) (safeDirectoryScope, []string, error, bool) {
	if !previous.readWithGit {
		var cached safeDirectoryScope
		var err error
		if !evaluateFilesystem(ctx, func(checkCtx context.Context) {
			cached, err = readSafeDirectorySnapshot(checkCtx, env, dir, scope, previous)
		}) {
			return safeDirectoryScope{}, nil, nil, false
		}
		if err == nil && !cached.readWithGit {
			return cached, cached.values, nil, true
		}
	}
	entries, includes, err := readSafeDirectoryScope(ctx, env, dir, scope, previous.paths)
	if errors.Is(err, errFilesystemAbandoned) {
		return safeDirectoryScope{}, nil, nil, false
	}
	if errors.Is(err, errGlobalReadFailed) {
		return safeDirectoryScope{paths: previous.paths, readWithGit: true}, nil, err, true
	}
	if err != nil && !IsExitCode(err, 1) {
		return safeDirectoryScope{paths: previous.paths, readWithGit: true}, nil, nil, true
	}
	return safeDirectoryScope{paths: previous.paths, readWithGit: includes}, entries, nil, true
}

var (
	errFilesystemAbandoned = errors.New("safe.directory filesystem check abandoned")
	errGlobalReadFailed    = errors.New("safe.directory global config read failed")
)

const safeDirectoryKeys = `^(safe\.directory|include\.path|includeif\..*\.path)$`

func readSafeDirectoryScope(
	ctx context.Context, env []string, dir, scope string, paths []string,
) ([]string, bool, error) {
	// Per git/AGENTS.md: use native scoped reads whenever GIT_CONFIG is set
	// (including empty), or when GIT_CONFIG_GLOBAL selects a single global file.
	_, hasGitConfig := envValue(env, "GIT_CONFIG")
	_, hasGlobalOverride := envValue(env, "GIT_CONFIG_GLOBAL")
	if scope == "global" && !hasGitConfig && !hasGlobalOverride {
		globalPaths := paths
		if len(globalPaths) == 0 {
			var err error
			globalPaths, err = discoverGlobalConfigPaths(ctx, env, dir)
			if err != nil {
				return nil, false, err
			}
		}
		if len(globalPaths) == 0 {
			return nil, false, nil
		}
		return readSafeDirectoryFiles(ctx, env, dir, globalPaths)
	}
	out, err := safeDirectoryOutput(ctx, env, dir,
		"config", "--"+scope, "--includes", "-z", "--get-regexp", safeDirectoryKeys)
	if scope == "global" && !hasGitConfig && err != nil && !IsExitCode(err, 1) {
		return nil, false, fmt.Errorf("%w: %w", errGlobalReadFailed, err)
	}
	entries, includes := decodeSafeDirectoryOutput(out)
	return entries, includes, err
}

func globalPathsDiscoverableWithGit(env []string) bool {
	home, _ := envValue(env, "HOME")
	xdg, _ := envValue(env, "XDG_CONFIG_HOME")
	for _, path := range []string{home, xdg} {
		if strings.ContainsAny(path, "\r\n") || hasParentComponent(path) {
			return false
		}
	}
	return true
}

func discoverGlobalConfigPaths(ctx context.Context, env []string, dir string) ([]string, error) {
	if globalPathsDiscoverableWithGit(env) {
		out, err := safeDirectoryOutput(ctx, env, dir, "var", "GIT_CONFIG_GLOBAL")
		switch {
		case err == nil:
			return strings.FieldsFunc(string(out), isLineBreak), nil
		case IsExitCode(err, 1):
			return nil, nil // No global config paths.
		case IsExitCode(err, 129):
			// Git doesn't recognize the variable. Use the environment paths below.
		default:
			return nil, fmt.Errorf("%w: %w", errGlobalReadFailed, err)
		}
	}
	home, hasHome := envValue(env, "HOME")
	if runtime.GOOS == "windows" && !hasHome {
		var available bool
		if !evaluateFilesystem(ctx, func(checkCtx context.Context) {
			available, _ = windowsHomeAvailable(checkCtx, env)
		}) {
			return nil, errFilesystemAbandoned
		}
		home = windowsHome(env, available)
	}
	xdg, hasXDG := envValue(env, "XDG_CONFIG_HOME")
	var paths []string
	// Preserve raw path components (such as symlink/..) without filepath.Clean.
	if hasXDG && xdg != "" {
		paths = append(paths, appendRawPath(xdg, "git", "config"))
	} else if home != "" {
		paths = append(paths, appendRawPath(home, ".config", "git", "config"))
	}
	if home != "" {
		paths = append(paths, appendRawPath(home, ".gitconfig"))
	}
	return paths, nil
}

func anchorRawPath(dir, path string) (string, error) {
	if runtime.GOOS == "windows" && dir == "" && (filepath.VolumeName(path) != "" || strings.HasPrefix(path, `\`) || strings.HasPrefix(path, "/")) {
		return filepath.Abs(path)
	}
	base := dir
	if base == "" {
		var err error
		base, err = os.Getwd()
		if err != nil {
			return "", err
		}
	} else if !filepath.IsAbs(base) {
		if runtime.GOOS == "windows" && (filepath.VolumeName(base) != "" || strings.HasPrefix(base, `\`) || strings.HasPrefix(base, "/")) {
			var err error
			base, err = filepath.Abs(base)
			if err != nil {
				return "", err
			}
		} else {
			wd, err := os.Getwd()
			if err != nil {
				return "", err
			}
			base = appendRawPath(wd, base)
		}
	}
	return appendRawPath(base, path), nil
}

func appendRawPath(base string, elems ...string) string {
	out := base
	for _, elem := range elems {
		if !strings.HasSuffix(out, "/") && (os.PathSeparator != '\\' || !strings.HasSuffix(out, `\`)) {
			out += string(filepath.Separator)
		}
		out += elem
	}
	return out
}

// isMissingGlobalConfigErr reports whether err means an optional global Git
// config file cannot be reached (absent, non-directory parent such as
// XDG_CONFIG_HOME=/dev/null, or unreadable home directory/file). Native Git
// treats all of these as missing when checking safe.directory.
func isMissingGlobalConfigErr(err error) bool {
	return errors.Is(err, os.ErrNotExist) ||
		errors.Is(err, os.ErrPermission) ||
		errors.Is(err, syscall.ENOTDIR) ||
		errors.Is(err, syscall.EACCES) ||
		errors.Is(err, syscall.EPERM)
}

// readSafeDirectoryFiles reads all global config files in one Git invocation
// via a temporary wrapper config that includes them in Git's evaluation order,
// so cross-file includeIf hasconfig directives see keys from both files while
// ignoring the repository's .git/config.
func readSafeDirectoryFiles(
	ctx context.Context, env []string, dir string, paths []string,
) ([]string, bool, error) {
	fail := func(err error) ([]string, bool, error) {
		return nil, false, fmt.Errorf("%w: %w", errGlobalReadFailed, err)
	}
	candidates := make([]string, 0, len(paths))
	for _, path := range paths {
		if !filepath.IsAbs(path) {
			var err error
			// Relative include paths would resolve against the wrapper file's
			// directory; anchor to an absolute base without cleaning raw ..
			// components in dir or path.
			path, err = anchorRawPath(dir, path)
			if err != nil {
				return fail(err)
			}
		}
		candidates = append(candidates, path)
	}
	var existing []string
	var out []byte
	var wrapPath, wrapResolved string
	var readErr error
	if !evaluateFilesystem(ctx, func(checkCtx context.Context) {
		for _, path := range candidates {
			if checkCtx.Err() != nil {
				return
			}
			info, err := os.Stat(path)
			if isMissingGlobalConfigErr(err) {
				continue
			}
			if err != nil {
				readErr = err
				return
			}
			if info.Mode().IsRegular() {
				file, openErr := os.Open(path)
				if isMissingGlobalConfigErr(openErr) {
					continue
				}
				if openErr != nil {
					readErr = openErr
					return
				}
				_ = file.Close()
			}
			existing = append(existing, path)
		}
		if len(existing) < 2 || checkCtx.Err() != nil {
			return
		}
		tmpDir := os.TempDir()
		if !filepath.IsAbs(tmpDir) {
			absTmpDir, absErr := anchorRawPath("", tmpDir)
			if absErr != nil {
				readErr = absErr
				return
			}
			tmpDir = absTmpDir
		}
		wrap, err := os.CreateTemp(tmpDir, "kit-gitconfig-*")
		if err != nil {
			readErr = err
			return
		}
		createdPath := wrap.Name()
		closed := false
		defer func() {
			if !closed {
				_ = wrap.Close()
			}
			_ = os.Remove(createdPath)
		}()
		if checkCtx.Err() != nil {
			return
		}
		var buf strings.Builder
		buf.WriteString("[include]\n")
		for _, p := range existing {
			buf.WriteString("\tpath = \"")
			buf.WriteString(escapeGitConfigString(p))
			buf.WriteString("\"\n")
		}
		if _, err := wrap.WriteString(buf.String()); err != nil {
			readErr = err
			return
		}
		closed = true
		if err := wrap.Close(); err != nil {
			readErr = err
			return
		}
		if checkCtx.Err() != nil {
			return
		}
		wrapPath = createdPath
		wrapResolved = createdPath
		if resolved, err := filepath.EvalSymlinks(createdPath); err == nil {
			wrapResolved = resolved
		}
		if checkCtx.Err() != nil {
			return
		}
		wrapperArgs := []string{
			"config", "--file", createdPath, "--includes", "--show-origin", "-z", "--get-regexp", safeDirectoryKeys,
		}
		cmd := gitCommand(checkCtx, true, wrapperArgs...)
		cmd.Env, cmd.Dir = env, dir
		cmdOut, err := cmd.Output()
		if err != nil {
			readErr = newSafeDirectoryGitError(dir, wrapperArgs, err)
			return
		}
		out = cmdOut
	}) {
		return nil, false, errFilesystemAbandoned
	}
	if readErr != nil {
		return fail(readErr)
	}
	if len(existing) == 0 {
		return nil, false, nil
	}
	if len(existing) == 1 {
		out, err := safeDirectoryOutput(ctx, env, dir,
			"config", "--file", existing[0], "--includes", "-z", "--get-regexp", safeDirectoryKeys)
		if err != nil && !IsExitCode(err, 1) {
			return fail(err)
		}
		entries, includes := decodeSafeDirectoryOutput(out)
		return entries, includes, nil
	}
	if len(out) == 0 {
		return fail(errors.New("combined global git config returned empty output"))
	}
	entries, includes := decodeSafeDirectoryOriginOutput(out, wrapPath, wrapResolved)
	return entries, includes, nil
}

func escapeGitConfigString(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := range len(s) {
		switch s[i] {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '\b':
			b.WriteString(`\b`)
		default:
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

func decodeSafeDirectoryOriginOutput(out []byte, ignoreOriginPath, ignoreOriginResolved string) ([]string, bool) {
	var entries []string
	includes := false
	ignoreRaw := filepath.ToSlash(ignoreOriginPath)
	ignoreSlash := filepath.ToSlash(filepath.Clean(ignoreOriginPath))
	ignoreResolved := filepath.ToSlash(filepath.Clean(ignoreOriginResolved))
	sameOrigin := func(a, b string) bool {
		if runtime.GOOS == "windows" {
			return strings.EqualFold(a, b)
		}
		return a == b
	}
	fields := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
	for i := 0; i+1 < len(fields); i += 2 {
		origin := fields[i]
		key, value, _ := strings.Cut(fields[i+1], "\n")
		if key == "" {
			continue
		}
		if key == "safe.directory" {
			entries = append(entries, value)
			continue
		}
		if filePath, ok := strings.CutPrefix(origin, "file:"); ok {
			raw := filepath.ToSlash(filePath)
			cleaned := filepath.ToSlash(filepath.Clean(filePath))
			if sameOrigin(raw, ignoreRaw) || sameOrigin(cleaned, ignoreSlash) || sameOrigin(cleaned, ignoreResolved) {
				continue
			}
		}
		includes = true
	}
	return entries, includes
}

func decodeSafeDirectoryOutput(out []byte) ([]string, bool) {
	var entries []string
	includes := false
	for entry := range strings.SplitSeq(strings.TrimSuffix(string(out), "\x00"), "\x00") {
		key, value, _ := strings.Cut(entry, "\n")
		if key == "" {
			continue
		}
		if key == "safe.directory" {
			entries = append(entries, value)
		} else {
			includes = true
		}
	}
	return entries, includes
}

func safeDirectoryOutput(
	ctx context.Context, env []string, dir string, args ...string,
) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, safeDirectoryProbeTimeout)
	defer cancel()
	cmd := gitCommand(ctx, true, args...)
	cmd.Env, cmd.Dir = env, dir
	out, err := cmd.Output()
	if err != nil {
		return out, newSafeDirectoryGitError(dir, args, err)
	}
	return out, nil
}

func newSafeDirectoryGitError(dir string, args []string, err error) *GitError {
	var stderr string
	var state *os.ProcessState
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		stderr = strings.TrimSpace(string(exitErr.Stderr))
		state = exitErr.ProcessState
	}
	return &GitError{
		Dir:          dir,
		Args:         append([]string(nil), args...),
		Stderr:       stderr,
		Err:          err,
		processState: state,
	}
}

func readSafeDirectorySnapshot(
	ctx context.Context, env []string, dir, scope string, previous safeDirectoryScope,
) (safeDirectoryScope, error) {
	next := safeDirectoryScope{paths: previous.paths}
	_, hasGlobalOverride := envValue(env, "GIT_CONFIG_GLOBAL")
	implicitGlobal := scope == "global" && !hasGlobalOverride
	maxPaths := 1
	if implicitGlobal {
		maxPaths = 2
	}
	if len(previous.paths) == 0 || len(previous.paths) > maxPaths {
		return next, errors.ErrUnsupported
	}
	type openedFile struct {
		path string
		file *os.File
	}
	var opened []openedFile
	defer func() {
		for _, item := range opened {
			if item.file != nil {
				_ = item.file.Close()
			}
		}
	}()
	preHash := sha256.New()
	for _, candidate := range previous.paths {
		if err := ctx.Err(); err != nil {
			return next, err
		}
		if !filepath.IsAbs(candidate) {
			return next, errors.ErrUnsupported
		}
		info, err := os.Stat(candidate)
		if ctx.Err() != nil {
			return next, ctx.Err()
		}
		if errors.Is(err, os.ErrNotExist) || (implicitGlobal && isMissingGlobalConfigErr(err)) {
			_, _ = fmt.Fprintf(preHash, "%s\x00missing\x00", candidate)
			continue
		}
		if err != nil {
			return next, err
		}
		if !info.Mode().IsRegular() {
			return next, fmt.Errorf("%s: not a regular file", candidate)
		}
		file, err := os.Open(candidate)
		if errors.Is(err, os.ErrNotExist) || (implicitGlobal && isMissingGlobalConfigErr(err)) {
			_, _ = fmt.Fprintf(preHash, "%s\x00missing\x00", candidate)
			continue
		}
		if err != nil {
			return next, err
		}
		opened = append(opened, openedFile{path: candidate, file: file})
		fileHash := sha256.New()
		size, err := io.Copy(fileHash, &contextio.Reader{Context: ctx, Reader: file})
		if ctx.Err() != nil {
			return next, ctx.Err()
		}
		if err != nil {
			return next, err
		}
		_, _ = fmt.Fprintf(preHash, "%s\x00%d\x00%x\x00", candidate, size, fileHash.Sum(nil))
	}
	var fingerprint [32]byte
	copy(fingerprint[:], preHash.Sum(nil))
	if previous.valid && previous.fingerprint == fingerprint {
		return previous, nil
	}
	if len(opened) == 0 {
		next.fingerprint = fingerprint
		next.valid = ctx.Err() == nil
		return next, ctx.Err()
	}
	postHash := sha256.New()
	openIdx := 0
	var allValues []string
	hasIncludes := false
	for _, candidate := range previous.paths {
		if openIdx >= len(opened) || opened[openIdx].path != candidate {
			_, _ = fmt.Fprintf(postHash, "%s\x00missing\x00", candidate)
			continue
		}
		file := opened[openIdx].file
		opened[openIdx].file = nil
		openIdx++
		if _, err := file.Seek(0, io.SeekStart); err != nil {
			_ = file.Close()
			return next, err
		}
		if ctx.Err() != nil {
			_ = file.Close()
			return next, ctx.Err()
		}
		parseCtx, cancel := context.WithCancel(ctx)
		cmd := gitCommand(parseCtx, true,
			"config", "--no-includes", "--file", "-", "-z", "--get-regexp", safeDirectoryKeys)
		cmd.Env, cmd.Dir = env, dir
		var output bytes.Buffer
		cmd.Stdout = &output
		stdin, err := cmd.StdinPipe()
		if err != nil {
			cancel()
			_ = file.Close()
			return next, err
		}
		if err := cmd.Start(); err != nil {
			_ = stdin.Close()
			cancel()
			_ = file.Close()
			return next, err
		}
		fileHash := sha256.New()
		size, copyErr := io.Copy(stdin, io.TeeReader(&contextio.Reader{Context: ctx, Reader: file}, fileHash))
		copyErr = errors.Join(copyErr, file.Close(), stdin.Close())
		if copyErr != nil {
			cancel()
		}
		waitErr := cmd.Wait()
		cancel()
		if ctx.Err() != nil {
			return next, ctx.Err()
		}
		if copyErr != nil {
			return next, copyErr
		}
		if waitErr != nil && !IsExitCode(&GitError{Err: waitErr}, 1) {
			return next, waitErr
		}
		_, _ = fmt.Fprintf(postHash, "%s\x00%d\x00%x\x00", candidate, size, fileHash.Sum(nil))
		values, includes := decodeSafeDirectoryOutput(output.Bytes())
		allValues = append(allValues, values...)
		hasIncludes = hasIncludes || includes
	}
	copy(next.fingerprint[:], postHash.Sum(nil))
	next.values = allValues
	next.readWithGit = hasIncludes
	next.valid = true
	return next, nil
}
