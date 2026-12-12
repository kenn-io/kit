package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"syscall"

	"go.kenn.io/kit/embedlocal"
	"go.kenn.io/kit/embedserver"
	"go.kenn.io/kit/internal/embedassets"
	"go.kenn.io/kit/internal/embedgpu"
)

func main() {
	os.Exit(start(os.Args[1:], embedserver.Serve))
}

func start(args []string, serve func(context.Context, embedserver.Options) error) int {
	return run(args, func(ctx context.Context, opts embedserver.Options) error {
		applyCores()
		opts.OnCPUText = lowerToBackground
		return serve(ctx, opts)
	})
}

// applyCores sets GOMAXPROCS from the cpu-cores file in the shared embeddings
// directory, whatever -data-dir says, capped at the machine's CPUs. An
// unreadable or invalid file is reported and gives one core.
func applyCores() {
	n := 1
	if dir, err := embedlocal.DefaultDir(); err == nil {
		n, err = embedlocal.Cores(dir)
		if err != nil {
			fmt.Fprintln(os.Stderr, "kennembed:", err)
		}
	}
	runtime.GOMAXPROCS(min(n, runtime.NumCPU()))
}

// lowerToBackground lowers the process to the lowest OS priority when the text
// model runs on the CPU. On Linux, SCHED_IDLE yields only to work in
// kennembed's own cgroup. A failed priority change is reported and serving
// continues.
func lowerToBackground() {
	if err := background(); err != nil {
		fmt.Fprintln(os.Stderr, "kennembed: lower priority:", err)
	}
}

func run(args []string, serve func(context.Context, embedserver.Options) error) int {
	flags := flag.NewFlagSet("kennembed", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	var opts embedserver.Options
	var probeGPU bool
	var resolveModel string
	var offline bool
	flags.StringVar(&opts.Listen, "listen", "", "loopback listen address (default 127.0.0.1:0)")
	flags.StringVar(&opts.DataDir, "data-dir", "", "data directory (default embedserver.DefaultDir)")
	flags.StringVar(&opts.Library, "library", "", "ONNX Runtime library path (default beside the executable)")
	flags.StringVar(&opts.DefaultModel, "model", "", "default text model (local GGUF path, ollama:<name>[:tag], or HF <user>/<repo>[:quant]; default $KENNEMBED_MODEL)")
	flags.BoolVar(&probeGPU, "probe-gpu", false, "print host GPU facts as JSON and exit")
	flags.StringVar(&resolveModel, "resolve-model", "", "resolve (and download unless -offline) a text model to its local GGUF path and exit")
	flags.BoolVar(&offline, "offline", false, "disable network access during -resolve-model")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if flags.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "kennembed: unexpected positional arguments")
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if probeGPU {
		if err := json.MarshalWrite(os.Stdout, embedgpu.Probe(ctx)); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	}

	if resolveModel != "" {
		library := opts.Library
		if library == "" {
			exe, err := os.Executable()
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
			library = filepath.Join(filepath.Dir(exe), embedassets.LibraryName())
		}
		resolved, err := embedserver.ResolveModel(ctx, library, resolveModel, offline)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		if _, err := fmt.Fprintln(os.Stdout, resolved); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	}

	if err := serve(ctx, opts); err != nil {
		return 1
	}
	return 0
}
