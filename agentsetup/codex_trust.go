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

type owner struct{ path, marker, workspace string }

func ownerOf(o codexapp.Observation) owner { return owner{o.Path, o.Marker, o.Workspace} }

func uniqueHooks(hooks []codexapp.Hook) []codexapp.Hook {
	seen := make(map[string]bool)
	var result []codexapp.Hook
	for _, hook := range hooks {
		if !seen[hook.Key] {
			seen[hook.Key] = true
			result = append(result, hook)
		}
	}
	return result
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

func confirmHooks(ctx context.Context, in io.Reader, out io.Writer, setupCommand string, hooks []codexapp.Hook) bool {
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
	reader, err := uv.NewCancelReader(in)
	if err != nil {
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
