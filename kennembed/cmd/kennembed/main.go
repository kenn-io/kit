package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"

	"go.kenn.io/kit/embedlocal"
	"go.kenn.io/kit/internal/embedassets"
	"go.kenn.io/kit/kennembed/embedserver"
	"go.kenn.io/kit/kennembed/internal/gpuprobe"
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
// directory, whatever --data-dir says, capped at the machine's CPUs. An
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

// configSettings maps each config file key to the flag that overrides it.
// The environment variable KENNEMBED_<KEY> overrides the file too.
var configSettings = []struct{ key, flag string }{
	{"listen", "listen"},
	{"data_dir", "data-dir"},
	{"library", "library"},
	{"model", "model"},
	{"max_gpu_batches", "max-gpu-batches"},
	{"max_resident_models", "max-resident-models"},
	{"max_concurrent_loads", "max-concurrent-loads"},
	{"max_pending_requests", "max-pending-requests"},
	{"max_pending_inputs", "max-pending-inputs"},
	{"max_pending_tokens", "max-pending-tokens"},
	{"requests_per_second", "requests-per-second"},
}

// usageError marks a command-line mistake, which exits with status 2.
type usageError struct{ error }

// run executes kennembed and returns its exit status: 0 on success, 1 when
// the command fails, and 2 for a usage or configuration error.
func run(args []string, serve func(context.Context, embedserver.Options) error) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cmd := newCommand(serve)
	cmd.SetArgs(args)
	return exitCode(cmd, cmd.ExecuteContext(ctx))
}

func exitCode(cmd *cobra.Command, err error) int {
	if err == nil {
		return 0
	}
	if _, ok := errors.AsType[usageError](err); ok {
		fmt.Fprintln(cmd.ErrOrStderr(), "kennembed:", err)
		return 2
	}
	return 1
}

func newCommand(serve func(context.Context, embedserver.Options) error) *cobra.Command {
	var probeGPU, offline, versionJSON bool
	var resolveModel string
	cmd := &cobra.Command{
		Use:   "kennembed",
		Short: "Serve local text, image and face embeddings on loopback",
		Long: "kennembed serves text embeddings with llama.cpp and image and face embeddings with ONNX Runtime on a loopback HTTP port.\n\n" +
			"Settings come from flags, then KENNEMBED_<KEY> environment variables, then the config file (default ~/.kenn/kennembed.toml) " +
			"with top-level server and throughput settings and optional model_pairs tables.",
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) != 0 {
				return usageError{errors.New("unexpected positional arguments")}
			}
			return nil
		},
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if versionJSON {
				if err := writeVersion(cmd.OutOrStdout()); err != nil {
					fmt.Fprintln(cmd.ErrOrStderr(), "kennembed:", err)
					return err
				}
				return nil
			}
			// The probe needs no settings, so a broken config file must not
			// make it fail and silently disable GPU acceleration.
			if probeGPU {
				if err := json.MarshalWrite(cmd.OutOrStdout(), gpuprobe.Probe(ctx)); err != nil {
					fmt.Fprintln(cmd.ErrOrStderr(), err)
					return err
				}
				return nil
			}
			opts, err := loadOptions(cmd)
			if err != nil {
				return usageError{err}
			}
			if resolveModel != "" {
				return runResolveModel(cmd, opts, resolveModel, offline)
			}
			// Serve prints its own errors.
			return serve(ctx, opts)
		},
	}
	cmd.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return usageError{err} })
	flags := cmd.Flags()
	flags.String("config", "", "config file (default ~/.kenn/kennembed.toml)")
	flags.String("listen", "", "loopback listen address (default 127.0.0.1:0)")
	flags.String("data-dir", "", "data directory (default ~/.kenn/embeddings)")
	flags.String("library", "", "ONNX Runtime library path (default beside the executable)")
	flags.String("model", "", "text model for requests that name none: local GGUF path, ollama:<name>[:tag], or HF <user>/<repo>[:quant] (falls back to nomic-embed-text when empty)")
	flags.Int("max-gpu-batches", 0, "concurrent GPU inference batches across models (default 2)")
	flags.Int("max-resident-models", 0, "resident text models or text/image pairs (default 1)")
	flags.Int("max-concurrent-loads", 0, "concurrent model loads (default 1)")
	flags.Int("max-pending-requests", 0, "in-flight inference requests (0 for unlimited)")
	flags.Int("max-pending-inputs", 0, "total in-flight inputs including images and face boxes (0 for unlimited)")
	flags.Int("max-pending-tokens", 0, "total in-flight text tokens (0 for unlimited)")
	flags.Int("requests-per-second", 0, "average inference requests per second, with a one-second burst (0 for unlimited)")
	flags.BoolVar(&versionJSON, "version-json", false, "print bundle provenance as JSON and exit")
	flags.BoolVar(&probeGPU, "probe-gpu", false, "print host GPU facts as JSON and exit")
	flags.StringVar(&resolveModel, "resolve-model", "", "resolve (and download unless --offline) a text model to its GGUF path or a model pair to its ID and exit")
	flags.BoolVar(&offline, "offline", false, "disable network access during --resolve-model")
	return cmd
}

func runResolveModel(cmd *cobra.Command, opts embedserver.Options, ref string, offline bool) error {
	if opts.Library == "" {
		exe, err := os.Executable()
		if err != nil {
			fmt.Fprintln(cmd.ErrOrStderr(), err)
			return err
		}
		opts.Library = filepath.Join(filepath.Dir(exe), embedassets.LibraryName())
	}
	resolved, err := opts.ResolveModel(cmd.Context(), ref, offline)
	if err != nil {
		fmt.Fprintln(cmd.ErrOrStderr(), err)
		return err
	}
	if _, err := fmt.Fprintln(cmd.OutOrStdout(), resolved); err != nil {
		fmt.Fprintln(cmd.ErrOrStderr(), err)
		return err
	}
	return nil
}

// loadOptions merges the server settings. A flag beats its KENNEMBED_*
// environment variable, which beats the config file. A missing default
// config file is fine; a missing --config file or an unknown key is an error.
func loadOptions(cmd *cobra.Command) (embedserver.Options, error) {
	flags := cmd.Flags()
	v := viper.New()
	v.SetEnvPrefix("KENNEMBED")
	for _, s := range configSettings {
		if err := v.BindPFlag(s.key, flags.Lookup(s.flag)); err != nil {
			return embedserver.Options{}, err
		}
		if err := v.BindEnv(s.key); err != nil {
			return embedserver.Options{}, err
		}
	}
	path, err := flags.GetString("config")
	if err != nil {
		return embedserver.Options{}, err
	}
	explicit := path != ""
	if !explicit {
		home, err := os.UserHomeDir()
		if err != nil {
			return embedserver.Options{}, fmt.Errorf("locate config file: %w", err)
		}
		path = filepath.Join(home, ".kenn", "kennembed.toml")
	}
	v.SetConfigFile(path)
	v.SetConfigType("toml")
	if err := v.ReadInConfig(); err != nil {
		if explicit || !errors.Is(err, fs.ErrNotExist) {
			return embedserver.Options{}, fmt.Errorf("read config %s: %w", path, err)
		}
	}
	// Viper otherwise silently converts fractional TOML values and booleans
	// to integers, which could disable a limit.
	for _, setting := range configSettings {
		if flags.Lookup(setting.flag).Value.Type() == "int" {
			switch v.Get(setting.key).(type) {
			case int, int64, string:
			default:
				return embedserver.Options{}, fmt.Errorf("%s must be a non-negative integer", setting.key)
			}
		}
	}
	var cfg struct {
		Limits     embedserver.Limits      `mapstructure:",squash"`
		ModelPairs []embedserver.ModelPair `mapstructure:"model_pairs"`
		Listen     string                  `mapstructure:"listen"`
		DataDir    string                  `mapstructure:"data_dir"`
		Library    string                  `mapstructure:"library"`
		Model      string                  `mapstructure:"model"`
	}
	if err := v.UnmarshalExact(&cfg); err != nil {
		return embedserver.Options{}, fmt.Errorf("config %s: %w", path, err)
	}
	if err := cfg.Limits.Validate(); err != nil {
		return embedserver.Options{}, fmt.Errorf("config %s: %w", path, err)
	}
	// A daemon has no meaningful working directory, so a relative path that
	// came from the file is relative to the file.
	dir := filepath.Dir(path)
	fromFile := func(key, flag string) bool {
		_, env := os.LookupEnv("KENNEMBED_" + strings.ToUpper(key))
		return v.InConfig(key) && !flags.Changed(flag) && !env
	}
	if fromFile("data_dir", "data-dir") && cfg.DataDir != "" && !filepath.IsAbs(cfg.DataDir) {
		cfg.DataDir = filepath.Join(dir, cfg.DataDir)
	}
	if fromFile("library", "library") && cfg.Library != "" && !filepath.IsAbs(cfg.Library) {
		cfg.Library = filepath.Join(dir, cfg.Library)
	}
	if fromFile("model", "model") && cfg.Model != "" {
		if err := anchorModel(&cfg.Model, dir); err != nil {
			return embedserver.Options{}, fmt.Errorf("config %s: model: %w", path, err)
		}
	}
	opts := embedserver.Options{Listen: cfg.Listen, DataDir: cfg.DataDir, Library: cfg.Library, DefaultModel: cfg.Model, Limits: cfg.Limits}
	if len(cfg.ModelPairs) > 0 {
		if err := opts.SetModelPairs(cfg.ModelPairs, dir); err != nil {
			return embedserver.Options{}, fmt.Errorf("config %s: %w", path, err)
		}
	}
	return opts, nil
}

// anchorModel resolves a model named in the config file. A home path expands;
// another relative path is relative to the file when it reads as a path or
// names a file there, such as an extensionless blobs/sha256-<hex>. Hugging
// Face and Ollama references stay as they are.
func anchorModel(model *string, dir string) error {
	expanded, err := embedassets.ExpandHome(*model)
	if err != nil {
		return err
	}
	if expanded != *model || filepath.IsAbs(expanded) {
		*model = expanded
		return nil
	}
	anchored := filepath.Join(dir, *model)
	if _, local, _ := embedassets.LocalModelPath(*model); local || regularFile(anchored) {
		*model = anchored
	}
	return nil
}

func regularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info != nil && info.Mode().IsRegular()
}
