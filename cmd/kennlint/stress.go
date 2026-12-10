package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.kenn.io/kit/consolewindow"
)

// stressRuns is how often each changed test runs when the cap allows. A test
// that fails 1 run in 10 passes all 30 about 4% of the time.
const stressRuns = 30

// stressPackage is a built test binary and its progress.
type stressPackage struct {
	dir, binary, filter string
	runs                int
	used                time.Duration
}

// stressFlags parses the arguments and returns the base ref and the cap.
func stressFlags(args []string, stderr io.Writer) (string, time.Duration, error) {
	flags := flag.NewFlagSet("kennlint stress", flag.ContinueOnError)
	flags.SetOutput(stderr)
	base := flags.String("base", "", "repeat tests added or edited since this ref (required)")
	limit := flags.Duration("cap", 10*time.Minute, "time budget for repeating tests, not counting builds")
	if err := flags.Parse(args); err != nil {
		return "", 0, err
	}
	if flags.NArg() > 0 {
		return "", 0, fmt.Errorf("unexpected argument %q; set build flags such as -tags through GOFLAGS", flags.Arg(0))
	}
	if *base == "" {
		return "", 0, errors.New("-base is required, such as -base origin/main")
	}
	if *limit <= 0 {
		return "", 0, fmt.Errorf("-cap must be more than zero, such as -cap 10m; %s leaves no time to repeat tests", *limit)
	}
	return *base, *limit, nil
}

// runStress repeats the tests added or edited since -base under the race
// detector. It returns the number of directories that failed.
func runStress(ctx context.Context, args []string, stdout, stderr io.Writer) (int, error) {
	base, limit, err := stressFlags(args, stderr)
	if err != nil {
		return 0, err
	}
	rootBytes, err := frontmatterGit(ctx, "", "rev-parse", "--show-toplevel")
	if err != nil {
		return 0, err
	}
	root := strings.TrimSpace(string(rootBytes))
	changed, err := stressChanged(ctx, root, base)
	if err != nil {
		return 0, err
	}
	if err := stressCommitted(ctx, root, slices.Collect(maps.Keys(changed))); err != nil {
		return 0, err
	}
	selected, err := stressSelect(ctx, root, changed, stdout)
	if err != nil {
		return 0, err
	}
	if len(selected) == 0 {
		fmt.Fprintln(stdout, "no added or edited tests to repeat")
		return 0, nil
	}
	temp, err := os.MkdirTemp("", "kennlint-stress-*")
	if err != nil {
		return 0, err
	}
	defer func() { _ = os.RemoveAll(temp) }()

	failed := 0
	var pending []*stressPackage
	for i, dir := range slices.Sorted(maps.Keys(selected)) {
		fmt.Fprintf(stdout, "%s: repeating %s\n", dir, strings.Join(selected[dir], " "))
		p := &stressPackage{
			dir:    dir,
			binary: filepath.Join(temp, fmt.Sprintf("%d.test.exe", i)),
			filter: "^(" + strings.Join(selected[dir], "|") + ")$",
		}
		cmd := consolewindow.CommandContext(ctx, "go", "test", "-race", "-c", "-o", p.binary, ".")
		cmd.Dir = filepath.Join(root, filepath.FromSlash(dir))
		cmd.Stdout, cmd.Stderr = stdout, stderr
		err := cmd.Run()
		if ctx.Err() != nil {
			return failed, ctx.Err()
		}
		if err != nil {
			fmt.Fprintf(stderr, "%s: build failed: %v\n", dir, err)
			failed++
			continue
		}
		pending = append(pending, p)
	}

	// The race detector otherwise sleeps for a second as each process exits.
	gorace := strings.TrimSpace(os.Getenv("GORACE") + " atexit_sleep_ms=0")
	deadline := time.Now().Add(limit)
	// The package that has used the least time goes next, so each one runs at
	// least once and slow ones get the time that quick ones don't need.
	for len(pending) > 0 {
		p := slices.MinFunc(pending, func(a, b *stressPackage) int { return cmp.Compare(a.used, b.used) })
		done := true
		if p.runs > 0 && !time.Now().Before(deadline) {
			fmt.Fprintf(stdout, "%s: passed %s; the %s cap ran out\n", p.dir, stressCount(p.runs), limit)
		} else {
			out, err := p.run(ctx, root, gorace)
			if ctx.Err() != nil {
				return failed, ctx.Err()
			}
			p.runs++
			switch {
			case err != nil:
				fmt.Fprintf(stdout, "%s%s: failed on run %d: %v\n", out, p.dir, p.runs, err)
				failed++
			case p.runs == stressRuns:
				fmt.Fprintf(stdout, "%s: passed all %d runs\n", p.dir, p.runs)
			default:
				done = false
			}
		}
		if done {
			pending = slices.DeleteFunc(pending, func(other *stressPackage) bool { return other == p })
		}
	}
	return failed, nil
}

// run runs the package's tests once and adds the time to p.used.
func (p *stressPackage) run(ctx context.Context, root, gorace string) ([]byte, error) {
	// -test.paniconexit0, -test.timeout, and WaitDelay match go test.
	cmd := consolewindow.CommandContext(ctx, p.binary, "-test.run="+p.filter, "-test.shuffle=on", "-test.paniconexit0", "-test.timeout=10m")
	cmd.Dir = filepath.Join(root, filepath.FromSlash(p.dir))
	cmd.Env = append(os.Environ(), "GORACE="+gorace)
	// A child that outlives the test holds the output open; fail instead of waiting for it.
	cmd.WaitDelay = 5 * time.Second
	start := time.Now()
	out, err := cmd.CombinedOutput()
	p.used += time.Since(start)
	return out, err
}

// stressCount spells n runs, such as "1 run" or "4 runs".
func stressCount(n int) string {
	if n == 1 {
		return "1 run"
	}
	return fmt.Sprintf("%d runs", n)
}

// stressChanged maps test files to the names of the tests added or edited
// between the merge base with ref and HEAD. A test that its file didn't have
// is unchanged if any base test file in the directory had the same source, so
// renaming or splitting a file selects nothing.
func stressChanged(ctx context.Context, root, ref string) (map[string][]string, error) {
	baseBytes, err := frontmatterGit(ctx, root, "merge-base", "HEAD", ref)
	if err != nil {
		return nil, err
	}
	base := strings.TrimSpace(string(baseBytes))
	diff, err := frontmatterGit(ctx, root, "diff", "--name-status", "-z", "--no-renames", "--diff-filter=AMD", base, "HEAD", "--", "*_test.go")
	if err != nil {
		return nil, err
	}
	parse := func(rev, file string) (map[string]string, error) {
		src, err := frontmatterGit(ctx, root, "cat-file", "blob", rev+":"+file)
		if err != nil {
			return nil, err
		}
		return stressParse(file, src)
	}

	before := make(map[string]map[string]bool)     // directory to base sources
	previous := make(map[string]map[string]string) // file to base tests
	var current []string
	// The output alternates status and path, each NUL-terminated.
	fields := strings.Split(string(diff), "\x00")
	for i := 0; i+1 < len(fields); i += 2 {
		status, file := fields[i], fields[i+1]
		if stressFixture(file) {
			continue
		}
		if status != "D" {
			current = append(current, file)
		}
		if status == "A" {
			continue
		}
		// A base file that does not parse leaves its tests counted as new.
		tests, err := parse(base, file)
		if err != nil {
			continue
		}
		previous[file] = tests
		dir := path.Dir(file)
		if before[dir] == nil {
			before[dir] = make(map[string]bool)
		}
		for _, source := range tests {
			before[dir][source] = true
		}
	}

	changed := make(map[string][]string)
	for _, file := range current {
		tests, err := parse("HEAD", file)
		if err != nil {
			return nil, err
		}
		for name, source := range tests {
			edited := !before[path.Dir(file)][source]
			// An edit can copy the source of another platform's variant.
			if old, ok := previous[file][name]; ok {
				edited = old != source
			}
			if edited {
				changed[file] = append(changed[file], name)
			}
		}
	}
	return changed, nil
}

// stressCommitted refuses test files that differ from HEAD: tests are selected
// from HEAD but built from the working tree.
func stressCommitted(ctx context.Context, root string, files []string) error {
	// With no paths, git diff would list every changed file.
	if len(files) == 0 {
		return nil
	}
	slices.Sort(files)
	out, err := frontmatterGit(ctx, root, append([]string{"diff", "--name-only", "HEAD", "--"}, files...)...)
	if err != nil {
		return err
	}
	if dirty := strings.Fields(string(out)); len(dirty) > 0 {
		return fmt.Errorf("uncommitted changes in %s; commit or stash them so the tests that run match HEAD", strings.Join(dirty, ", "))
	}
	return nil
}

// stressFixture reports paths under directories that the go command leaves out
// of ./... patterns.
func stressFixture(file string) bool {
	for part := range strings.SplitSeq(path.Dir(file), "/") {
		if part == "testdata" || part == "vendor" || (part != "." && (strings.HasPrefix(part, ".") || strings.HasPrefix(part, "_"))) {
			return true
		}
	}
	return false
}

// stressParse maps the names of a Go file's top-level tests to their package
// name and source.
func stressParse(file string, src []byte) (map[string]string, error) {
	fset := token.NewFileSet()
	parsed, err := parser.ParseFile(fset, file, src, parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	tests := make(map[string]string)
	for _, decl := range parsed.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv != nil || fn.Name.Name == "TestMain" {
			continue
		}
		rest, ok := strings.CutPrefix(fn.Name.Name, "Test")
		if next, _ := utf8.DecodeRuneInString(rest); !ok || unicode.IsLower(next) {
			continue
		}
		tests[fn.Name.Name] = parsed.Name.Name + " " + string(src[fset.Position(fn.Pos()).Offset:fset.Position(fn.End()).Offset])
	}
	return tests, nil
}

// stressSelect groups the changed tests by directory, dropping files that this
// platform and the build tags in GOFLAGS leave out.
func stressSelect(ctx context.Context, root string, changed map[string][]string, stdout io.Writer) (map[string][]string, error) {
	built := make(map[string][]string)
	selected := make(map[string][]string)
	for _, file := range slices.Sorted(maps.Keys(changed)) {
		dir := path.Dir(file)
		files, ok := built[dir]
		if !ok {
			cmd := consolewindow.CommandContext(ctx, "go", "list", "-e", "-race", "-f", `{{range .TestGoFiles}}{{println .}}{{end}}{{range .XTestGoFiles}}{{println .}}{{end}}`, ".")
			cmd.Dir = filepath.Join(root, filepath.FromSlash(dir))
			var errOut bytes.Buffer
			cmd.Stderr = &errOut
			out, err := cmd.Output()
			if err != nil {
				return nil, fmt.Errorf("go list in %s: %w: %s", dir, err, strings.TrimSpace(errOut.String()))
			}
			files = strings.Split(strings.ReplaceAll(string(out), "\r", ""), "\n")
			built[dir] = files
		}
		if !slices.Contains(files, path.Base(file)) {
			fmt.Fprintf(stdout, "skipping %s: not built on this platform with the build tags in GOFLAGS\n", file)
			continue
		}
		selected[dir] = append(selected[dir], changed[file]...)
	}
	for dir, names := range selected {
		slices.Sort(names)
		selected[dir] = slices.Compact(names)
	}
	return selected, nil
}
