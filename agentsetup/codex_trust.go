package agentsetup

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	uv "github.com/charmbracelet/ultraviolet"
	"go.kenn.io/kit/agenthook"
	"go.kenn.io/kit/internal/codexapp"
	"golang.org/x/term"
)

var (
	isTerminal    = term.IsTerminal
	snapshotLimit = codexapp.ColdStartLimit
)

func terminal(v any) bool {
	f, ok := v.(*os.File)
	return ok && isTerminal(int(f.Fd()))
}

func snapshot(ctx context.Context, cwd string) ([]codexapp.Hook, error) {
	client, err := codexapp.Start(ctx, codexapp.Executable(ctx), cwd, snapshotLimit)
	if err != nil {
		return nil, err
	}
	defer client.Close()
	hooks, loadErrors, err := codexapp.ListHooks(client, cwd)
	if err != nil {
		return nil, err
	}
	if len(loadErrors) > 0 {
		return nil, fmt.Errorf("discover Codex hooks: %s", loadErrors)
	}
	return hooks, nil
}

// WithCodexExecutable selects the Codex executable used for hook checks and approval.
// An empty path uses codex on PATH. Relative paths are resolved from the process
// directory when approval starts.
func WithCodexExecutable(ctx context.Context, path string) context.Context {
	return codexapp.WithExecutable(ctx, path)
}

// ApproveNewCodexHooks records trust for newly installed, owned hooks after the
// application has obtained consent. Callers must serialize hook config edits.
// The check must report the same workspace as workspace. For Hooks items, set
// InstallOptions.WorkspaceDir to workspace.
// The check must run in this process; a subprocess check cannot report, so
// approval returns an error and the hooks stay for review in /hooks.
// The returned status reports any hooks that still need review in /hooks.
// If the check or trust write fails after installation, a retry treats those
// hooks as pre-existing; review them in Codex with /hooks.
func ApproveNewCodexHooks(ctx context.Context, workspace string, install func(context.Context) error, check func(context.Context) (Status, error)) (Status, error) {
	executable := codexapp.Executable(ctx)
	if !filepath.IsAbs(executable) && strings.ContainsAny(executable, string(filepath.Separator)+"/") {
		path, err := filepath.Abs(executable)
		if err != nil {
			return Status{}, fmt.Errorf("resolve Codex executable: %w", err)
		}
		ctx = codexapp.WithExecutable(ctx, path)
	}
	cwd, err := filepath.Abs(workspace)
	if err != nil {
		return Status{}, fmt.Errorf("resolve workspace: %w", err)
	}
	before, err := snapshot(ctx, cwd)
	if err != nil {
		return Status{}, fmt.Errorf("snapshot Codex hooks: %w", err)
	}
	if err := install(ctx); err != nil {
		return Status{}, err
	}
	var reported []codexapp.Hook
	saw := false
	status, err := check(codexapp.WithHookReport(ctx, func(path string, hooks []codexapp.Hook) {
		if path == cwd {
			saw = true
			reported = append(reported, hooks...)
		}
	}))
	if err != nil {
		return status, err
	}
	if !saw {
		return status, fmt.Errorf("check did not report workspace %q", cwd)
	}
	if status.State != StateOK && status.State != StateUntrusted && status.State != StateModified {
		return status, nil
	}
	type identity struct{ path, hash string }
	// An identical pre-existing hook may have moved, so a count alone cannot
	// distinguish it from a new duplicate. Leave both for review in /hooks.
	existing := make(map[identity]bool, len(before))
	for _, hook := range before {
		existing[identity{hook.SourcePath, hook.CurrentHash}] = true
	}
	var fresh []codexapp.Hook
	for _, hook := range newHooks(before, reported) {
		if !existing[identity{hook.SourcePath, hook.CurrentHash}] {
			fresh = append(fresh, hook)
		}
	}
	if len(fresh) == 0 {
		return status, nil
	}
	if err := trustHooks(ctx, fresh); err != nil {
		return status, fmt.Errorf("trust Codex hooks: %w", err)
	}
	return check(ctx)
}

// checkWorkspaces returns the workspaces an item's Codex check reports hooks from. A
// declared workspace is used as is; otherwise the check runs once, before install, so
// the baseline comes from the workspace it reports, falling back to the process directory.
func checkWorkspaces(ctx context.Context, item Item) ([]string, error) {
	if item.workspaceDir != "" {
		cwd, err := filepath.Abs(item.workspaceDir)
		return []string{cwd}, err
	}
	var cwds []string
	_, _ = item.Check(codexapp.WithHookReport(ctx, func(cwd string, _ []codexapp.Hook) { cwds = append(cwds, cwd) }))
	if len(cwds) > 0 {
		return cwds, nil
	}
	// No workspace reported: snapshot the process directory so a failure still surfaces.
	// Consent only counts hooks reported from a snapshotted workspace, so this baseline
	// cannot authorize a different workspace.
	cwd, err := filepath.Abs("")
	return []string{cwd}, err
}

// snapshotNew reads each workspace not yet attempted into before.
func snapshotNew(ctx context.Context, cwds []string, attempted map[string]bool, before map[string][]codexapp.Hook) error {
	var errs []error
	for _, cwd := range cwds {
		if attempted[cwd] {
			continue
		}
		attempted[cwd] = true
		hooks, err := snapshot(ctx, cwd)
		if err != nil {
			errs = append(errs, fmt.Errorf("workspace %q: %w", cwd, err))
			continue
		}
		before[cwd] = hooks
	}
	return errors.Join(errs...)
}

// hookSnapshots reads each workspace an installer's check reports before any installer runs.
func hookSnapshots(ctx context.Context, entries []entry, skip bool, out io.Writer) map[string][]codexapp.Hook {
	before := make(map[string][]codexapp.Hook)
	attempted := make(map[string]bool)
	if skip {
		return before
	}
	failed := false
	for _, e := range entries {
		if e.agent != agenthook.AgentCodex || e.item.Install == nil || e.item.noHooks {
			continue
		}
		cwds, err := checkWorkspaces(ctx, e.item)
		err = errors.Join(err, snapshotNew(ctx, cwds, attempted, before))
		if err != nil {
			_, _ = fmt.Fprintf(out, "Could not inspect Codex hooks: %v\n", err)
			failed = true
		}
	}
	if failed {
		_, _ = fmt.Fprintln(out, "Setup won't offer to trust hooks in workspaces it couldn't inspect. Open Codex and run /hooks to review untrusted hooks.")
	}
	return before
}

type hookReports struct {
	before map[string][]codexapp.Hook
	items  [][]codexapp.Hook
}

func newHookReports(before map[string][]codexapp.Hook, count int) *hookReports {
	return &hookReports{before: before, items: make([][]codexapp.Hook, count)}
}

func (r *hookReports) callback(index int) func(string, []codexapp.Hook) {
	return func(cwd string, hooks []codexapp.Hook) {
		if _, ok := r.before[cwd]; ok {
			r.items[index] = append(r.items[index], hooks...)
		}
	}
}

func (r *hookReports) newHooks() []codexapp.Hook {
	type identity struct{ path, hash string }
	maxCount := make(map[identity]int)
	var before, reported []codexapp.Hook
	for _, hooks := range r.before {
		counts := make(map[identity]int)
		for _, hook := range hooks {
			key := identity{hook.SourcePath, hook.CurrentHash}
			counts[key]++
			if counts[key] > maxCount[key] {
				before = append(before, hook)
				maxCount[key] = counts[key]
			}
		}
	}
	for _, hooks := range r.items {
		reported = append(reported, hooks...)
	}
	return newHooks(before, reported)
}

func newHooks(before, reported []codexapp.Hook) []codexapp.Hook {
	type identity struct{ path, hash string }
	counts := make(map[identity]int)
	for _, hook := range before {
		counts[identity{hook.SourcePath, hook.CurrentHash}]++
	}
	seen := make(map[string]bool)
	var result []codexapp.Hook
	for _, hook := range reported {
		if seen[hook.Key] {
			continue
		}
		seen[hook.Key] = true
		key := identity{hook.SourcePath, hook.CurrentHash}
		if counts[key] > 0 {
			counts[key]--
			continue
		}
		if hook.Enabled && (hook.TrustStatus == "untrusted" || hook.TrustStatus == "modified") && hook.CurrentHash != "" {
			result = append(result, hook)
		}
	}
	return result
}

func confirmHooks(ctx context.Context, in io.Reader, out io.Writer, setupCommand string, hooks []codexapp.Hook) bool {
	for _, hook := range hooks {
		if _, err := fmt.Fprintf(out, "%s: %q\n", hook.EventName, hook.Command); err != nil {
			return false
		}
	}
	fields := strings.Fields(setupCommand)
	if _, err := fmt.Fprintf(out, "Trust these %d %s hooks in Codex? [y/N] ", len(hooks), fields[0]); err != nil {
		return false
	}
	reader, err := uv.NewCancelReader(in)
	if err != nil {
		return false
	}
	if err := setConsentInputMode(in); err != nil {
		_ = reader.Close()
		return false
	}
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { reader.Cancel(); close(done) })
	line, err := bufio.NewReader(reader).ReadString('\n')
	if !stop() {
		<-done
	}
	_ = reader.Close()
	if err != nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(line), "y") || strings.EqualFold(strings.TrimSpace(line), "yes")
}

func trustHooks(ctx context.Context, hooks []codexapp.Hook) error {
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	client, err := codexapp.Start(ctx, codexapp.Executable(ctx), cwd, codexapp.DefaultLimit)
	if err != nil {
		return err
	}
	defer client.Close()
	return codexapp.TrustHooks(client, hooks)
}
