package agentsetup

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/BurntSushi/toml"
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
	hooks, errs, err := codexapp.ListHooks(client, cwd)
	if err != nil {
		return nil, err
	}
	if len(errs) != 0 {
		return nil, fmt.Errorf("Codex hook discovery: %s", errs)
	}
	return hooks, nil
}

func written(before, after []codexapp.Hook) []codexapp.Hook {
	counts := make(map[string]int)
	for _, hook := range before {
		if hook.Source == "user" {
			counts[hook.CurrentHash]++
		}
	}
	var result []codexapp.Hook
	for _, hook := range after {
		if hook.Source != "user" {
			continue
		}
		if counts[hook.CurrentHash] > 0 {
			counts[hook.CurrentHash]--
			continue
		}
		if hook.Source == "user" && hook.Enabled && (hook.TrustStatus == "untrusted" || hook.TrustStatus == "modified") && hook.Command != "" && hook.CurrentHash != "" && hook.Key != "" {
			result = append(result, hook)
		}
	}
	return result
}

func confirmHooks(in io.Reader, out io.Writer, setupCommand string, hooks []codexapp.Hook) bool {
	for _, hook := range hooks {
		if _, err := fmt.Fprintf(out, "%s: %q\n", hook.EventName, hook.Command); err != nil {
			return false
		}
	}
	fields := strings.Fields(setupCommand)
	if len(fields) == 0 {
		return false
	}
	if _, err := fmt.Fprintf(out, "Trust these %d %s hooks in Codex? [y/N] ", len(hooks), fields[0]); err != nil {
		return false
	}
	line, err := bufio.NewReader(in).ReadString('\n')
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
	edits := make([]any, 0, len(hooks))
	for _, hook := range hooks {
		edits = append(edits, map[string]any{"keyPath": toml.Key{"hooks", "state", hook.Key, "trusted_hash"}.String(), "value": hook.CurrentHash, "mergeStrategy": "replace"})
	}
	return client.Call("config/batchWrite", map[string]any{"edits": edits}, nil)
}
