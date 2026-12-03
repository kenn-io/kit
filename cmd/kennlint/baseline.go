package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"

	"go.kenn.io/kit/atomicfile"
	"go.kenn.io/kit/lint/baseline"
	"gopkg.in/yaml.v3"
)

func readBaseline(path string) (baseline.File, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	f, err := baseline.Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return f, nil
}

func runBaseline(args []string, stderr io.Writer) error {
	if len(args) == 0 || (args[0] != "generate" && args[0] != "check") {
		return errors.New("expected generate or check")
	}
	generate := args[0] == "generate"
	flags := flag.NewFlagSet("baseline "+args[0], flag.ContinueOnError)
	flags.SetOutput(stderr)
	path := flags.String("file", ".lint-baseline.yml", "repository baseline")
	var rule, previous string
	var refresh bool
	if generate {
		flags.StringVar(&rule, "rule", "", "rule to baseline")
		flags.BoolVar(&refresh, "refresh", false, "rewrite selectors for an existing rule without increasing its count")
	} else {
		flags.StringVar(&previous, "previous", "", "previous baseline to enforce non-growing counts")
	}
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if flags.NArg() == 0 {
		return errors.New("provide at least one unsuppressed JSON report")
	}
	f, err := readBaseline(*path)
	if generate && errors.Is(err, fs.ErrNotExist) {
		f, err = baseline.File{}, nil
	}
	if err != nil {
		return err
	}
	rules := f
	if generate {
		if rule == "" {
			return errors.New("generate requires -rule")
		}
		rules = baseline.File{rule: nil}
	}
	current := baseline.File{}
	for _, name := range flags.Args() {
		data, err := os.ReadFile(name)
		if err != nil {
			return err
		}
		findings, err := baseline.Findings(data, rules)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		for id, entries := range findings {
			current[id] = append(current[id], entries...)
		}
	}
	if generate {
		var updateErr error
		if refresh {
			updateErr = f.Refresh(rule, current[rule])
		} else {
			updateErr = f.Add(rule, current[rule])
		}
		if updateErr != nil {
			return updateErr
		}
		data, err := yaml.Marshal(f)
		if err != nil {
			return err
		}
		return atomicfile.WriteFile(*path, data, atomicfile.WithCreatePerm(0o644))
	}
	if previous != "" {
		old, err := readBaseline(previous)
		if err != nil {
			return err
		}
		if err := f.CheckPrevious(old); err != nil {
			return err
		}
	}
	return f.Check(current)
}
