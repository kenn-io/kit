package agentsetup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"

	"go.kenn.io/kit/agenthook"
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
}

// Item describes one independently installed and checked piece of setup.
// Install must be idempotent and complete its item before returning nil. Check is required by Run.
type Item struct {
	Name       string
	Install    func(context.Context) error
	Check      func(context.Context) (Status, error)
	Commands   func() (agenthook.Commands, error)
	retrySetup bool
}

type entry struct {
	agent agenthook.Agent
	name  string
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
		names = detectedAgents()
		if len(names) == 0 {
			return nil, errors.New("no supported agent found; install Claude Code or Codex, or pass --agent")
		}
	}
	names, err := normalizeAgents(names)
	if err != nil {
		return nil, err
	}
	var entries []entry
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
			entries = append(entries, entry{agent, profile.DisplayName, item})
		}
	}
	return entries, nil
}

func detectedAgents() []string {
	var names []string
	for _, name := range []string{"claude", "codex"} {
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
	interactive := !opts.CheckOnly && terminal(in) && terminal(errOut)
	baselines := make([]map[owner]codexapp.Observation, len(entries))
	success := make([]bool, len(entries))
	failedOwners := make(map[owner]bool)
	unknownHookFailure := false
	for i, e := range entries {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		if e.item.Install != nil && !opts.CheckOnly {
			installCtx := ctx
			if interactive && e.agent == agenthook.AgentCodex {
				baselines[i] = make(map[owner]codexapp.Observation)
				installCtx = codexapp.WithObserver(ctx, func(o codexapp.Observation) {
					key := ownerOf(o)
					if _, exists := baselines[i][key]; !exists {
						baselines[i][key] = o
					}
				})
				if e.item.Name == "hooks" {
					status, err := e.item.Check(installCtx)
					if err != nil || status.State == StateUnknown || status.State == StateFailed {
						for key, observation := range baselines[i] {
							observation.Known = false
							baselines[i][key] = observation
						}
					}
				}
			}
			if err := ctx.Err(); err != nil {
				return report, err
			}
			if err := e.item.Install(installCtx); err != nil {
				report.Rows[i].State, report.Rows[i].Reason = StateFailed, err.Error()
				if e.agent == agenthook.AgentCodex {
					if e.item.Name == "hooks" && len(baselines[i]) == 0 {
						unknownHookFailure = true
					}
					for key := range baselines[i] {
						failedOwners[key] = true
					}
				}
			} else {
				success[i] = true
			}
		}
	}
	var candidates []codexapp.Hook
	affected := make(map[int]bool)
	check := func(i int, e entry, checkCtx context.Context) error {
		status, err := e.item.Check(checkCtx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			status.State, status.Reason = StateFailed, err.Error()
		}
		if status.State != StateOK && (status.NextStep == "" || e.item.retrySetup && (status.State == StateMissing || status.State == StateOutdated)) {
			status.NextStep = opts.repairCommand()
		} else if (status.State == StateMissing || status.State == StateOutdated) && e.item.Install != nil && status.NextStep != opts.repairCommand() {
			status.NextStep += "; " + opts.repairCommand()
		}
		if row := report.Rows[i]; row.State == StateFailed {
			if status.NextStep == "" || status.Reason == "" || !strings.Contains(row.Reason, status.Reason) {
				status.NextStep = row.NextStep
			}
			status.State, status.Reason = StateFailed, row.Reason
		}
		report.Rows[i].Status = status
		return nil
	}
	for i, e := range entries {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		checkCtx := ctx
		var observations []codexapp.Observation
		if success[i] && len(baselines[i]) > 0 {
			checkCtx = codexapp.WithObserver(ctx, func(o codexapp.Observation) { observations = append(observations, o) })
		}
		if err := check(i, e, checkCtx); err != nil {
			return report, err
		}
		for _, o := range observations {
			before, ok := baselines[i][ownerOf(o)]
			if ok && before.Known && o.Known && !failedOwners[ownerOf(o)] {
				hooks := written(before.Hooks, o.Hooks)
				if len(hooks) > 0 {
					affected[i] = true
					candidates = append(candidates, hooks...)
				}
			}
		}
	}
	candidates = uniqueHooks(candidates)
	if !unknownHookFailure && len(candidates) > 0 && confirmHooks(ctx, in, errOut, opts.SetupCommand, candidates) {
		trustErr := trustHooks(ctx, candidates)
		for i := range affected {
			if err := check(i, entries[i], ctx); err != nil {
				return report, err
			}
			if trustErr != nil {
				report.Rows[i].State = StateFailed
				report.Rows[i].Reason = "Could not record Codex hook trust: " + trustErr.Error()
				if report.Rows[i].NextStep == "" {
					report.Rows[i].NextStep = "Open Codex and run /hooks to review the hooks"
				}
			}
		}
	}
	return report, ctx.Err()
}
