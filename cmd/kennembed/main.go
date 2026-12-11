package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"runtime"
	"syscall"

	"go.kenn.io/kit/embedlocal"
	"go.kenn.io/kit/embedserver"
)

func main() {
	os.Exit(start(os.Args[1:], embedserver.Serve))
}

func start(args []string, serve func(context.Context, embedserver.Options) error) int {
	lowerToBackground()
	return run(args, withCores(serve))
}

// withCores sets GOMAXPROCS from the cpu-cores file in the data directory the
// flags resolved, before serve starts.
func withCores(serve func(context.Context, embedserver.Options) error) func(context.Context, embedserver.Options) error {
	return func(ctx context.Context, opts embedserver.Options) error {
		applyCores(opts.DataDir)
		return serve(ctx, opts)
	}
}

// applyCores caps the file's count at the machine's CPUs. An unreadable file
// is reported and gives one core.
func applyCores(dir string) {
	if dir == "" {
		var err error
		if dir, err = embedlocal.DefaultDir(); err != nil {
			return
		}
	}
	n, err := embedlocal.Cores(dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "kennembed:", err)
	}
	runtime.GOMAXPROCS(min(n, runtime.NumCPU()))
}

// lowerToBackground starts on one core at the lowest OS priority; withCores
// raises the core count once the data directory is known. On Linux,
// SCHED_IDLE yields only to work in kennembed's own cgroup.
// A failed priority change is reported and serving continues.
func lowerToBackground() {
	runtime.GOMAXPROCS(1)
	if err := background(); err != nil {
		fmt.Fprintln(os.Stderr, "kennembed: lower priority:", err)
	}
}

func run(args []string, serve func(context.Context, embedserver.Options) error) int {
	flags := flag.NewFlagSet("kennembed", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	var opts embedserver.Options
	flags.StringVar(&opts.Listen, "listen", "", "loopback listen address (default 127.0.0.1:0)")
	flags.StringVar(&opts.DataDir, "data-dir", "", "data directory (default embedserver.DefaultDir)")
	flags.StringVar(&opts.Library, "library", "", "ONNX Runtime library path (default beside the executable)")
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

	if err := serve(ctx, opts); err != nil {
		return 1
	}
	return 0
}
