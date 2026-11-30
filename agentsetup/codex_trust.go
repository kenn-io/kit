package agentsetup

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	uv "github.com/charmbracelet/ultraviolet"
	"go.kenn.io/kit/internal/codexapp"
	"golang.org/x/term"
)

var isTerminal = term.IsTerminal

func terminal(v any) bool {
	f, ok := v.(*os.File)
	return ok && isTerminal(int(f.Fd()))
}

func snapshot(ctx context.Context) ([]codexapp.Hook, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return nil, err
	}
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
