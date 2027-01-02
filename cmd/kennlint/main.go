// Command kennlint runs the kit Go analyzers and renders the shared
// golangci-lint configuration.
//
//	kennlint run [-optional] [analysis flags] ./...
//	kennlint workflows [path ...]
//	kennlint workflow-retries [path ...]
//	kennlint script-pins [path ...]
//	kennlint tool-runners [path ...]
//	kennlint sql [path ...]
//	kennlint benchfiles [path ...]
//	kennlint frontmatter [-changed REF] [-fix] [-type-rule GLOB=TYPE] [-by ACTOR] [-description TEXT] [-exclude GLOB] [path ...]
//	kennlint stress -base REF [-cap 10m]
//	kennlint install-scripts [-config FILE] [-check]
//	kennlint config [-overlay FILE] [-out FILE] [-check]
//	kennlint baseline {generate|check} [flags] REPORT...
//	kennlint profile [-tags LIST] [-disable LIST] [-parallel] [-cpuprofile FILE] [packages]
//	kennlint analyzers
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/multichecker"

	"go.kenn.io/kit/atomicfile"
	"go.kenn.io/kit/installscript"
	"go.kenn.io/kit/lint"
	"go.kenn.io/kit/lint/config"
	"go.kenn.io/kit/lint/scriptpins"
	"go.kenn.io/kit/lint/sqlcheck"
)

const usage = `usage:
  kennlint run [-optional] [analysis flags] [packages]   run the kit analyzers (go vet style)
  kennlint workflows [path ...]              check workflow YAML for forbidden triggers and downloads missing retries (default: .github)
  kennlint workflow-retries [path ...]       alias for workflows (default: .github)
  kennlint script-pins [path ...]            report tool versions and checksums in tracked scripts, Makefiles,
                                             Dockerfiles, workflows, package.json, and hooks (default: .)
  kennlint tool-runners [path ...]           report npx, uvx, mise exec, and similar commands in the same files
                                             and mise.toml commands (default: .)
  kennlint sql [path ...]                    report CHECK constraints and enum types in .sql files (default: .)
  kennlint benchfiles [path ...]             report wall-clock and memory probes in TS/JS, Python, Rust, and Swift tests (default: .)
                                             Skips .git, .worktrees, .claude, .t3, node_modules, .venv, venv,
                                             target, .build, vendor, dist, build, and __pycache__. Name one
                                             as a path to scan it.
  kennlint frontmatter [flags] [path ...]    check tracked Markdown metadata
  kennlint stress -base REF [flags]          repeat tests added or edited since REF under the race detector
  kennlint install-scripts [flags]           write or check install.sh and install.ps1 from scripts/install.yml
  kennlint config [flags]                    render .golangci.yml from the canonical config and an overlay
  kennlint baseline {generate|check} [flags] REPORT...   record or check unsuppressed findings
  kennlint profile [flags] [packages]        time each analyzer, split between packages and dependencies
  kennlint analyzers                         list the analyzers and their documentation
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if os.Args[1] == "run" {
		// multichecker parses os.Args itself; drop the subcommand.
		analyzers, rest := runAnalyzers(os.Args[2:])
		os.Args = append(os.Args[:1], rest...)
		multichecker.Main(analyzers...)
		return
	}
	os.Exit(runCLI(os.Args[1:], os.Stdout, os.Stderr))
}

// runAnalyzers selects the analyzers for `kennlint run` and returns the
// arguments left for multichecker. The optional flag must come first:
// multichecker owns every later flag and rejects ones it does not define.
func runAnalyzers(args []string) ([]*analysis.Analyzer, []string) {
	analyzers := lint.Analyzers()
	if len(args) > 0 && (args[0] == "-optional" || args[0] == "--optional") {
		return append(analyzers, lint.OptionalAnalyzers()...), args[1:]
	}
	return analyzers, args
}

func runCLI(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	switch args[0] {
	case "sql":
		n, err := runSQL(args[1:], stdout)
		if err != nil {
			fmt.Fprintf(stderr, "kennlint sql: %v\n", err)
			return 2
		}
		if n > 0 {
			return 1
		}
	case "benchfiles":
		n, err := runBenchfiles(args[1:], stdout)
		if err != nil {
			fmt.Fprintf(stderr, "kennlint benchfiles: %v\n", err)
			return 2
		}
		if n > 0 {
			return 1
		}
	case "workflows", "workflow-retries":
		n, err := runWorkflows(args[1:], stdout)
		if err != nil {
			fmt.Fprintf(stderr, "kennlint %s: %v\n", args[0], err)
			return 2
		}
		if n > 0 {
			return 1
		}
	case "script-pins", "tool-runners":
		scan, message := scriptpins.Scan, scriptpins.Finding.Message
		if args[0] == "tool-runners" {
			scan, message = scriptpins.ScanRunners, scriptpins.Finding.RunnerMessage
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		n, err := runScriptCheck(ctx, args[0], args[1:], stdout, scan, message)
		stop()
		if err != nil {
			fmt.Fprintf(stderr, "kennlint %s: %v\n", args[0], err)
			return 2
		}
		if n > 0 {
			return 1
		}
	case "frontmatter":
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		n, err := runFrontmatter(ctx, args[1:], stdout, stderr)
		stop()
		if err != nil {
			fmt.Fprintf(stderr, "kennlint frontmatter: %v\n", err)
			return 2
		}
		if n > 0 {
			return 1
		}
	case "stress":
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		n, err := runStress(ctx, args[1:], stdout, stderr)
		stop()
		if err != nil {
			fmt.Fprintf(stderr, "kennlint stress: %v\n", err)
			return 2
		}
		if n > 0 {
			return 1
		}
	case "baseline":
		if err := runBaseline(args[1:], stderr); err != nil {
			fmt.Fprintf(stderr, "kennlint baseline: %v\n", err)
			return 1
		}
	case "install-scripts":
		if err := runInstallScripts(args[1:], stdout, stderr); err != nil {
			fmt.Fprintf(stderr, "kennlint install-scripts: %v\n", err)
			return 1
		}
	case "config":
		if err := runConfig(args[1:], stdout, stderr); err != nil {
			fmt.Fprintf(stderr, "kennlint config: %v\n", err)
			return 1
		}
	case "profile":
		if err := runProfile(args[1:], stdout, stderr); err != nil {
			fmt.Fprintf(stderr, "kennlint profile: %v\n", err)
			return 1
		}
	case "analyzers":
		for _, a := range append(lint.Analyzers(), lint.OptionalAnalyzers()...) {
			fmt.Fprintf(stdout, "%-14s %s\n", a.Name, a.Doc)
		}
	default:
		fmt.Fprint(stderr, usage)
		return 2
	}
	return 0
}

// errDrift reports that the committed configuration differs from the render.
var errDrift = errors.New("configuration is out of date")

func runConfig(args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("kennlint config", flag.ContinueOnError)
	flags.SetOutput(stderr)
	overlayPath := flags.String("overlay", ".golangci.overlay.yml", "repository overlay merged into the canonical config; skipped when absent")
	outPath := flags.String("out", ".golangci.yml", "file to write; - writes to stdout")
	raw := flags.Bool("no-baseline", false, "omit baseline exclusions to collect findings")
	check := flags.Bool("check", false, "exit non-zero when -out differs from the rendered config instead of writing it")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected arguments: %v", flags.Args())
	}

	overlay, err := os.ReadFile(*overlayPath)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("reading overlay %s: %w", *overlayPath, err)
	}
	files := os.DirFS(filepath.Dir(*overlayPath))
	if *raw {
		files = nil
	}
	rendered, err := config.RenderFS(overlay, files)
	if err != nil {
		return err
	}

	if *outPath == "-" {
		_, err := stdout.Write(rendered)
		return err
	}
	return generatedFile(stdout, *outPath, rendered, *check, true, 0o644, fmt.Errorf("%w; run kennlint config to regenerate it from %s", errDrift, *overlayPath))
}

func runInstallScripts(args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("kennlint install-scripts", flag.ContinueOnError)
	flags.SetOutput(stderr)
	path := flags.String("config", "scripts/install.yml", "installer settings file; install.sh and install.ps1 go in its directory")
	check := flags.Bool("check", false, "fail if either installer is out of date instead of writing them")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected arguments: %v", flags.Args())
	}
	data, err := os.ReadFile(*path)
	if err != nil {
		return err
	}
	unix, windows, err := installscript.Render(data)
	if err != nil {
		return fmt.Errorf("%s: %w", *path, err)
	}
	dir := filepath.Dir(*path)
	drift := fmt.Errorf("installer is out of date; run kennlint install-scripts -config %s to regenerate it", *path)
	if err := generatedFile(stdout, filepath.Join(dir, "install.sh"), unix, *check, false, 0o755, drift, atomicfile.WithPreserveMode()); err != nil {
		return err
	}
	return generatedFile(stdout, filepath.Join(dir, "install.ps1"), windows, *check, true, 0o644, drift, atomicfile.WithPreserveMode())
}

func generatedFile(stdout io.Writer, path string, rendered []byte, check, allowCRLF bool, mode fs.FileMode, drift error, opts ...atomicfile.Option) error {
	if check {
		current, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("reading %s: %w", path, err)
		}
		// Shell scripts need LF even on a CRLF checkout.
		if allowCRLF {
			current = bytes.ReplaceAll(current, []byte("\r\n"), []byte("\n"))
		}
		if !bytes.Equal(current, rendered) {
			return fmt.Errorf("%s: %w", path, drift)
		}
		return nil
	}
	if err := atomicfile.WriteFile(path, rendered, append(opts, atomicfile.WithCreatePerm(mode))...); err != nil {
		return fmt.Errorf("writing %s: %w", path, err)
	}
	fmt.Fprintf(stdout, "wrote %s\n", path)
	return nil
}

var defaultSkipDirs = []string{".git", "node_modules"}

// runSQL scans .sql files under each path (or the current directory) and
// prints one line per finding. It returns the number of findings.
func runSQL(paths []string, stdout io.Writer) (int, error) {
	if len(paths) == 0 {
		paths = []string{"."}
	}
	return scanFiles(paths, []string{".sql"}, defaultSkipDirs, func(path string, src []byte) (int, error) {
		findings := sqlcheck.Scan(string(src))
		for _, f := range findings {
			fmt.Fprintf(stdout, "%s:%d:%d: %s\n", filepath.ToSlash(path), f.Line, f.Column, f.Message())
		}
		return len(findings), nil
	})
}

// scanFiles shares path selection and error handling for non-Go checks.
func scanFiles(paths, extensions, skipDirs []string, scan func(string, []byte) (int, error)) (int, error) {
	total := 0
	for _, root := range paths {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if path != root && slices.Contains(skipDirs, d.Name()) {
					return filepath.SkipDir
				}
				return nil
			}
			if !slices.Contains(extensions, strings.ToLower(filepath.Ext(path))) {
				return nil
			}
			src, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			n, err := scan(path, src)
			total += n
			if err != nil {
				return fmt.Errorf("%s: %w", filepath.ToSlash(path), err)
			}
			return nil
		})
		if err != nil {
			return total, fmt.Errorf("scanning %s: %w", root, err)
		}
	}
	return total, nil
}
