package agentsetup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"go.kenn.io/kit/agenthook"
	"go.kenn.io/kit/agentmcp"
	"go.kenn.io/kit/internal/codexapp"
)

// Options describes agent selection and the items each agent needs.
// Items is required. SetupCommand is required by Run and supplies the default repair command.
type Options struct {
	Agents       []string
	CheckOnly    bool
	SetupCommand string
	// RepairCommand is shown as written for repairable missing or outdated items.
	RepairCommand string
	Items         func(agent string) ([]Item, error)
	// ReplaceForeign lets hook items take over hooks containing the
	// application's marker, and MCP items same-named servers, that the
	// application did not write. Run passes it to each
	// Install through its context, so a caller's wrapper still applies.
	ReplaceForeign bool
	// ReplaceOnly is ReplaceForeign limited to the items with these IDs. An
	// ID is the agent, a colon, and the item name, such as "claude:hooks",
	// with "#2", "#3" and so on added to repeats of a name for one agent.
	ReplaceOnly []string
}

// Item describes one independently installed and checked piece of setup.
// Install must be idempotent and complete its item before returning nil. Check is required by Run.
type Item struct {
	Name         string
	Install      func(context.Context) error
	Check        func(context.Context) (Status, error)
	Commands     func() (agenthook.Commands, error)
	retrySetup   bool
	noHooks      bool
	workspaceDir string
	// owner identifies the registration Hooks or MCP installs, so Run can
	// tell which item a refusal came from and take over only that one.
	owner *byte
}

// replaceForeignKey's context value is true to take over every registration,
// or the owner of the one registration to take over.
type replaceForeignKey struct{}

func replacing(ctx context.Context, owner *byte) bool {
	v := ctx.Value(replaceForeignKey{})
	return v == true || v == any(owner)
}

// refusal marks a foreign-registration error with the item that refused.
type refusal struct {
	owner *byte
	err   error
}

func (r *refusal) Error() string { return r.err.Error() }
func (r *refusal) Unwrap() error { return r.err }

type entry struct {
	agent agenthook.Agent
	name  string
	id    string
	item  Item
}

func normalizeAgents(names []string) ([]string, error) {
	var result []string
	for _, name := range names {
		name = strings.ToLower(strings.TrimSpace(name))
		if name == "" || strings.Trim(name, "abcdefghijklmnopqrstuvwxyz0123456789_-") != "" || name[0] == '-' {
			return nil, fmt.Errorf("invalid agent name %q", name)
		}
		if !slices.Contains(result, name) {
			result = append(result, name)
		}
	}
	return result, nil
}

func resolve(opts Options) ([]entry, error) {
	if opts.Items == nil {
		return nil, errors.New("items callback is required")
	}
	names := opts.Agents
	if len(names) == 0 {
		names = detectedAgents("claude", "codex", "agy")
		if len(names) == 0 {
			return nil, errors.New("no supported agent found on PATH. Install Claude Code, Codex, or Antigravity CLI, or pass --agent")
		}
	}
	names, err := normalizeAgents(names)
	if err != nil {
		return nil, err
	}
	var entries []entry
	ids := make(map[string]bool)
	for _, name := range names {
		agent := agenthook.Agent(name)
		profile, ok := agenthook.LookupProfile(agent)
		if !ok {
			profile.DisplayName = name
		}
		items, err := opts.Items(string(agent))
		if err != nil {
			return nil, fmt.Errorf("%s items: %w", profile.DisplayName, err)
		}
		for _, item := range items {
			id := name + ":" + item.Name
			for n := 2; ids[id]; n++ {
				id = name + ":" + item.Name + "#" + strconv.Itoa(n)
			}
			ids[id] = true
			entries = append(entries, entry{agent, profile.DisplayName, id, item})
		}
	}
	return entries, nil
}

func detectedAgents(candidates ...string) []string {
	var names []string
	for _, name := range candidates {
		if _, err := exec.LookPath(name); err == nil {
			names = append(names, name)
		}
	}
	return names
}

func (opts Options) setupCommand() string {
	if len(opts.Agents) == 0 {
		return opts.SetupCommand
	}
	names, _ := normalizeAgents(opts.Agents)
	return opts.SetupCommand + " --agent " + strings.Join(names, ",")
}

func (opts Options) replaceCommand(id string) string {
	quoted := agenthook.QuoteArguments(id)
	if runtime.GOOS == "windows" {
		return opts.setupCommand() + " --replace-only " + quoted.PowerShell
	}
	return opts.setupCommand() + " --replace-only " + quoted.POSIX
}

func (opts Options) repairCommand() string {
	if opts.RepairCommand != "" {
		return opts.RepairCommand
	}
	return opts.setupCommand()
}

// Run installs each item once in order, then checks final readiness. On cancellation,
// it returns completed checks and marks unchecked items unknown. On a terminal,
// it may read a consent answer from standard input and write the prompt to stderr.
func Run(ctx context.Context, opts Options) (Report, error) {
	return run(ctx, opts, os.Stdin, os.Stderr)
}

func run(ctx context.Context, opts Options, in io.Reader, errOut io.Writer) (Report, error) {
	if strings.TrimSpace(opts.SetupCommand) == "" {
		return Report{}, errors.New("setup command is required")
	}
	entries, err := resolve(opts)
	if err != nil {
		return Report{}, err
	}
	report := Report{Rows: make([]Row, len(entries))}
	for i, e := range entries {
		if e.item.Check == nil {
			return Report{}, fmt.Errorf("%s %s: check callback is required", e.name, e.item.Name)
		}
		report.Rows[i] = Row{Agent: string(e.agent), AgentName: e.name, Piece: e.item.Name, State: StateUnknown, Reason: "Setup interrupted; readiness was not checked", NextStep: opts.repairCommand()}
	}
	before := hookSnapshots(ctx, entries, opts.CheckOnly || !terminal(in) || !terminal(errOut), errOut)
	installFailed := make([]bool, len(entries))
	installForeign := make([]error, len(entries))
	owners := make(map[*byte]int)
	for i, e := range entries {
		if e.item.owner != nil {
			owners[e.item.owner] = i
		}
	}
	for i, e := range entries {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		if e.item.Install != nil && !opts.CheckOnly {
			installCtx := ctx
			if opts.ReplaceForeign {
				installCtx = context.WithValue(ctx, replaceForeignKey{}, true)
			} else if e.item.owner != nil && slices.Contains(opts.ReplaceOnly, e.id) {
				installCtx = context.WithValue(ctx, replaceForeignKey{}, any(e.item.owner))
			}
			if err := e.item.Install(installCtx); err != nil {
				if errors.Is(err, agenthook.ErrForeignHook) || errors.Is(err, agentmcp.ErrForeignServer) {
					installForeign[i] = err
				} else {
					installFailed[i] = true
					report.Rows[i].State, report.Rows[i].Reason = StateFailed, err.Error()
				}
			}
		}
	}
	check := func(i int, e entry, checkCtx context.Context) error {
		status, err := e.item.Check(checkCtx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			status.State, status.Reason = StateFailed, err.Error()
		}
		// The registration to take over: this item's, unless a wrapped Install
		// returned a refusal from another item or from no item Run knows.
		target, known := i, e.item.owner != nil
		if installForeign[i] != nil {
			target, known = -1, false
			if r, ok := errors.AsType[*refusal](installForeign[i]); ok {
				target, known = owners[r.owner]
			}
			if status.State != StateForeign {
				status.State = StateForeign
				status.Reason = installForeign[i].Error()
			}
		}
		if status.State == StateForeign && e.item.Install != nil {
			if known {
				status.NextStep = opts.replaceCommand(entries[target].id)
			} else {
				status.NextStep = "Remove or rename the conflicting entry, then run " + opts.setupCommand()
			}
		} else if status.State != StateOK && (status.NextStep == "" || e.item.retrySetup && (status.State == StateMissing || status.State == StateOutdated)) {
			status.NextStep = opts.repairCommand()
		} else if (status.State == StateMissing || status.State == StateOutdated) && e.item.Install != nil && status.NextStep != opts.repairCommand() {
			status.NextStep += "; " + opts.repairCommand()
		}
		if installFailed[i] {
			row := report.Rows[i]
			if status.NextStep == "" || status.Reason == "" || !strings.Contains(row.Reason, status.Reason) {
				status.NextStep = row.NextStep
			}
			status.State, status.Reason = StateFailed, row.Reason
		}
		report.Rows[i].Status = status
		return nil
	}
	reports := newHookReports(before, len(entries))
	for i, e := range entries {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		checkCtx := ctx
		if len(before) > 0 && e.item.Install != nil && !installFailed[i] && e.agent == agenthook.AgentCodex {
			checkCtx = codexapp.WithHookReport(ctx, reports.callback(i))
		}
		if err := check(i, e, checkCtx); err != nil {
			return report, err
		}
	}
	hooks := reports.newHooks()
	if len(hooks) > 0 && confirmHooks(ctx, in, errOut, opts.SetupCommand, hooks) {
		if err := trustHooks(ctx, hooks); err != nil {
			_, _ = fmt.Fprintf(errOut, "Could not record Codex hook trust: %v\n", err)
		} else {
			trusted := make(map[string]bool)
			for _, hook := range hooks {
				trusted[hook.Key] = true
			}
			for i, entry := range entries {
				for _, hook := range reports.items[i] {
					if trusted[hook.Key] {
						if err := check(i, entry, ctx); err != nil {
							return report, err
						}
						break
					}
				}
			}
		}
	}
	return report, ctx.Err()
}
