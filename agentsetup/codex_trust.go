package agentsetup

import (
	"bufio"
	"context"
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

var isTerminal = term.IsTerminal

func terminal(v any) bool {
	f, ok := v.(*os.File)
	return ok && isTerminal(int(f.Fd()))
}

func snapshot(ctx context.Context, cwd string) ([]codexapp.Hook, error) {
	client, err := codexapp.Start(ctx, "codex", cwd)
	if err != nil {
		return nil, err
	}
	defer client.Close()
	hooks, loadErrors, err := codexapp.ListHooks(client, cwd)
	if err != nil {
		return nil, err
	}
	if len(loadErrors) > 0 {
		return nil, fmt.Errorf("Codex hook discovery: %s", loadErrors)
	}
	return hooks, nil
}

// hookSnapshots reads each declared workspace before any installer runs.
func hookSnapshots(ctx context.Context, entries []entry, skip bool, out io.Writer) map[string][]codexapp.Hook {
	before := make(map[string][]codexapp.Hook)
	attempted := make(map[string]bool)
	if skip {
		return before
	}
	for _, e := range entries {
		if e.agent != agenthook.AgentCodex || e.item.Install == nil || e.item.noHooks {
			continue
		}
		cwd, err := filepath.Abs(e.item.WorkspaceDir)
		if err == nil && !attempted[cwd] {
			attempted[cwd] = true
			var hooks []codexapp.Hook
			hooks, err = snapshot(ctx, cwd)
			if err == nil {
				before[cwd] = hooks
			}
		}
		if err != nil {
			_, _ = fmt.Fprintf(out, "Could not inspect Codex hooks: %v\n", err)
		}
	}
	return before
}

type hookReports struct {
	before      map[string][]codexapp.Hook
	items       [][]codexapp.Hook
	byWorkspace map[string][]codexapp.Hook
	order       []string
}

func newHookReports(before map[string][]codexapp.Hook, count int) *hookReports {
	return &hookReports{before: before, items: make([][]codexapp.Hook, count), byWorkspace: make(map[string][]codexapp.Hook)}
}

func (r *hookReports) callback(index int) func(string, []codexapp.Hook) {
	return func(cwd string, hooks []codexapp.Hook) {
		if _, ok := r.before[cwd]; !ok {
			return
		}
		if _, ok := r.byWorkspace[cwd]; !ok {
			r.order = append(r.order, cwd)
		}
		r.items[index] = append(r.items[index], hooks...)
		r.byWorkspace[cwd] = append(r.byWorkspace[cwd], hooks...)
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
	for _, cwd := range r.order {
		reported = append(reported, r.byWorkspace[cwd]...)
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
		if hook.Enabled && (hook.TrustStatus == "untrusted" || hook.TrustStatus == "modified") && hook.Key != "" && hook.CurrentHash != "" && hook.Command != "" {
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
	client, err := codexapp.Start(ctx, "codex", cwd)
	if err != nil {
		return err
	}
	defer client.Close()
	return codexapp.TrustHooks(client, hooks)
}
