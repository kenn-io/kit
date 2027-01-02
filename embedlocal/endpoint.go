package embedlocal

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.kenn.io/kit/daemon"
	"go.kenn.io/kit/embedlocal/embedassets"
	"go.kenn.io/kit/fslink"
	"go.kenn.io/kit/internal/renamebusy"
)

// Service identifies the shared embeddings server and its runtime records.
const Service = "kit-embed"

// Version identifies the server runtime protocol.
const Version = "2"

// TextModel selects Nomic, the fallback for an empty model and the target of
// nomic-embed-text* aliases. FaceModel selects face model assets and capabilities.
const (
	VisionModel             = embedassets.VisionModel
	OCRModel                = embedassets.OCRModel
	TinyOCRModel            = embedassets.TinyOCRModel
	TextModel               = embedassets.TextModel
	FaceModel               = embedassets.FaceModel
	Granite30MModel         = embedassets.Granite30MModel
	EmbeddingGemma300MModel = embedassets.EmbeddingGemma300MModel
	Nemotron35Embed1BModel  = embedassets.Nemotron35Embed1BModel
	// Nemotron35Embed8BModel selects the Q4_K_M text model.
	Nemotron35Embed8BModel = embedassets.Nemotron35Embed8BModel
)

// Recommended models for CPU and GPU indexing.
const (
	CPUDefaultModel = Granite30MModel
	GPUDefaultModel = EmbeddingGemma300MModel
	// GPUDefaultMemoryBytes is the free VRAM floor for GPUDefaultModel. Callers
	// choosing it also need GPU indexing to be faster than CPUDefaultModel.
	GPUDefaultMemoryBytes = 1 << 30
)

// RestartRequiredError identifies a running server that lacks a requested capability.
type RestartRequiredError struct{ PID int }

func (e *RestartRequiredError) Error() string {
	return fmt.Sprintf("stop kennembed PID %d so a server with the requested capability can start", e.PID)
}

// DefaultModelError identifies a running kennembed whose default text model
// differs from Options.DefaultModel. A request that names no model would get
// the running server's default, so Endpoint does not reuse it.
type DefaultModelError struct {
	PID           int
	Running, Want string
}

func (e *DefaultModelError) Error() string {
	return fmt.Sprintf("kennembed PID %d uses default model %q, not %q; stop it or name the model in each request", e.PID, e.Running, e.Want)
}

// ErrNotFound means no local server was found and no executable was supplied.
var ErrNotFound = errors.New("local embeddings server not found")

// Options configures discovery and optional startup. DataDir defaults to
// DefaultDir. Executable is the installed kennembed binary; leaving it empty
// permits discovery without starting a server.
type Options struct {
	DataDir, Executable string
	// Model selects VisionModel, OCRModel, or TinyOCRModel for image chat, FaceModel for faces, or a text model
	// reference (local GGUF path, ollama:<name>[:tag], or HF <user>/<repo>[:quant]).
	// Empty falls back to TextModel. Kenn apps pass Granite30MModel explicitly.
	Model string
	// DefaultModel is the text model a request that names no model gets from
	// a kennembed this call starts (passed as --model). Empty leaves the
	// server's own configuration in charge. When set, Endpoint refuses a
	// running server with another default (DefaultModelError) and does not
	// use Ollama unless it names the built-in nomic model. The
	// nomic-embed-text names always mean nomic either way.
	DefaultModel string
	// SkipOllama skips Ollama and discovers kennembed, starting it only when
	// Executable is supplied.
	SkipOllama bool
	// EphemeralPort starts kennembed on a free loopback port instead of the
	// user's configured address. Use a separate DataDir to run alongside the
	// shared server. Endpoint reuses a server already running in DataDir
	// regardless of its port.
	EphemeralPort bool
}

// DefaultDir returns the shared per-user embeddings data directory.
func DefaultDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".kenn", "embeddings"), nil
}

// Endpoint returns a /v1 base URL, preferring a running Ollama to kennembed
// when Model is empty or a nomic-embed-text* alias, DefaultModel is empty or
// Nomic, and SkipOllama is false. A full Nomic Hugging Face reference does not
// trigger the probe.
// With SkipOllama set, an empty Executable and no running kennembed return
// ErrNotFound.
// Startup follows ctx's deadline, or waits at most two minutes without one.
// A started server continues loading after ctx is canceled.
//
// The URL is valid only while that server process runs, because a new one
// usually gets another port. Call Endpoint again after an
// embedclient.TransportError.
func Endpoint(ctx context.Context, opts Options) (string, error) {
	return endpoint(ctx, opts, "http://127.0.0.1:11434", 2*time.Minute)
}

func isImageReader(model string) bool {
	return model == VisionModel || model == OCRModel || model == TinyOCRModel
}

func endpoint(ctx context.Context, opts Options, ollama string, timeout time.Duration) (string, error) {
	if err := validateModelSelector(opts.Model); err != nil {
		return "", err
	}
	wantDefault, err := canonicalDefault(opts.DefaultModel)
	if err != nil {
		return "", err
	}
	isFace := embedassets.IsFaceModel(opts.Model)
	discoveryModel := TextModel
	if isFace {
		discoveryModel = FaceModel
	} else if model := strings.TrimSpace(opts.Model); isImageReader(model) {
		discoveryModel = model
	}
	if !isFace && embedassets.IsDefaultTextAlias(opts.Model) && nomicDefault(wantDefault) && !opts.SkipOllama && probeOllama(ctx, ollama, opts.Model) {
		return ollama + "/v1", nil
	}
	if opts.DataDir == "" {
		opts.DataDir, err = DefaultDir()
		if err != nil {
			return "", err
		}
	}
	opts.DataDir, err = filepath.Abs(opts.DataDir)
	if err != nil {
		return "", err
	}
	manager := daemon.Manager{
		Store: daemon.RuntimeStore{Dir: opts.DataDir, Prefix: Service},
		Discover: daemon.DiscoverOptions{
			RequirePIDAlive: true,
			Probe:           daemon.ProbeOptions{ExpectedService: Service},
		},
		Compatible: func(_ daemon.RuntimeRecord, info daemon.PingInfo) bool {
			return info.Version == Version
		},
	}
	if deadline, ok := ctx.Deadline(); ok {
		timeout = time.Until(deadline)
	}
	if opts.Executable == "" {
		findCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		rec, _, ok, err := findSettled(findCtx, manager)
		if err != nil {
			return "", err
		}
		if !ok {
			return "", ErrNotFound
		}
		return modelEndpoint(ctx, rec, discoveryModel, wantDefault)
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	path := filepath.Join(opts.DataDir, "kennembed.log")
	discovery := manager
	// joining means another process holds the owner lock. waiting and launched
	// tell how this call's start went: it left it to that process, or it ran
	// its own server.
	joining, waiting, launched, current := false, false, false, false
	exited := make(chan error, 1)
	var start func(context.Context) error
	manager.FindFunc = func(ctx context.Context) (daemon.RuntimeRecord, daemon.PingInfo, bool, error) {
		rec, info, ok, err := findSettled(ctx, discovery)
		if err == nil && !ok {
			held, probeErr := ownerHeld(ctx, manager.Store)
			if probeErr != nil {
				err = probeErr
			} else if held {
				// A held owner lock means startup is in progress, unless a
				// server of another protocol already holds it for its lifetime.
				if err = incompatibleServer(ctx, discovery); err != nil {
					cancel(err)
					return rec, info, ok, err
				}
				joining, current = true, true
			} else if joining && !launched {
				// That server was stopping, or failed to start. Take over.
				joining, current = false, false
				if waiting {
					if err = start(ctx); err != nil {
						cancel(err)
					}
				}
			} else if err = startupFailure(joining, exited); err != nil {
				cancel(err)
			}
		}
		return rec, info, ok, err
	}
	manager.Start = func(ctx context.Context) error {
		if joining {
			waiting = true
			return nil
		}
		return start(ctx)
	}
	start = func(ctx context.Context) error {
		launched = true
		// Keep the last log: it can hold the reason that server crashed. When
		// another process blocks the rename, the new server appends to it.
		if info, err := os.Lstat(path); err == nil && info.Size() > 0 {
			wait := renamebusy.DefaultTimeout
			if deadline, ok := ctx.Deadline(); ok {
				wait = min(wait, time.Until(deadline)/4) // Leave time for the start.
			}
			if wait > 0 { // Replace would otherwise retry without a limit.
				_ = renamebusy.Replace(path, path+".1", wait)
			}
		}
		log, err := fslink.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if current = err == nil; !current {
			return fmt.Errorf("open embeddings log: %w", err)
		}
		args := []string{"--data-dir", opts.DataDir}
		// Pass --listen only on request: it overrides the user's configured address.
		if opts.EphemeralPort {
			args = append(args, "--listen", "127.0.0.1:0")
		}
		if wantDefault != "" {
			args = append(args, "--model", wantDefault)
		}
		executable := opts.Executable
		if !filepath.IsAbs(executable) && strings.ContainsAny(executable, `/\`) {
			absExecutable, absErr := filepath.Abs(executable)
			if absErr != nil {
				return errors.Join(fmt.Errorf("resolve embeddings executable: %w", absErr), log.Close())
			}
			executable = absExecutable
		}
		// A failure in one repository must not block unrelated models.
		_ = keepModels(ctx, opts.DataDir)
		err = daemon.StartDetached(ctx, daemon.StartDetachedOptions{
			Executable: executable,
			Args:       args,
			Dir:        opts.DataDir,
			Env:        modelEnv(opts.DataDir),
			Stderr:     log,
			Exited:     func(err error) { exited <- err },
		})
		return errors.Join(err, log.Close())
	}
	rec, _, err := manager.Ensure(ctx, timeout)
	if err != nil {
		if cause := context.Cause(ctx); cause != nil && !errors.Is(err, daemon.ErrDaemonUnreachable) {
			err = cause
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			err = fmt.Errorf("waiting for embeddings server readiness: %w", err)
		}
		return "", startupError(path, err, current)
	}
	return modelEndpoint(ctx, rec, discoveryModel, wantDefault)
}

func probeOllama(ctx context.Context, origin, model string) bool {
	ctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	payload, err := json.Marshal(struct {
		Model string `json:"model"`
	}{Model: cmp.Or(model, TextModel)})
	if err != nil {
		return false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, origin+"/api/show", strings.NewReader(string(payload)))
	if err != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// findSettled looks for a running server. A server that is stopping closes its
// listener before it removes its record and releases the owner lock, so an
// unreachable one that still holds the lock is awaited until ctx ends.
// If the lock was free, treat an unanswered record as not found unless
// the second lookup also reports a damaged record.
func findSettled(ctx context.Context, m daemon.Manager) (daemon.RuntimeRecord, daemon.PingInfo, bool, error) {
	var unreachable error
	for {
		rec, info, ok, err := m.Find(ctx)
		if !errors.Is(err, daemon.ErrDaemonUnreachable) {
			if err != nil && ctx.Err() != nil {
				// Keep the PID and address of the server that never answered.
				err = errors.Join(unreachable, err)
			}
			return rec, info, ok, err
		}
		unreachable = err
		held, probeErr := ownerHeld(ctx, m.Store)
		if probeErr != nil {
			return rec, info, ok, errors.Join(err, probeErr)
		}
		if !held {
			rec, info, ok, err = m.Find(ctx)
			if errors.Is(err, daemon.ErrDaemonUnreachable) && !errors.Is(err, daemon.ErrRuntimeRecordDamaged) {
				return daemon.RuntimeRecord{}, daemon.PingInfo{}, false, nil
			}
			return rec, info, ok, err
		}
	}
}

func ownerHeld(ctx context.Context, store daemon.RuntimeStore) (bool, error) {
	probe, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	release, err := store.AcquireOwnerLock(probe)
	if err == nil {
		release()
		return false, nil
	}
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		return true, nil
	}
	return false, err
}

// incompatibleServer reports a running kennembed that answers pings with
// another protocol version. It owns the data directory until it stops, so
// waiting for it to become compatible would only time out.
func incompatibleServer(ctx context.Context, m daemon.Manager) error {
	// An unreachable record belongs to a server still starting, which is the
	// joining case, so only a live answer counts.
	// A compatible server that became ready after the first lookup is found
	// on the next poll.
	rec, info, ok, _ := daemon.Discover(ctx, m.Store, m.Discover)
	if !ok || info.Version == Version {
		return ctx.Err()
	}
	return fmt.Errorf("kennembed protocol %q (pid %d) is running at %v; stop it so protocol %q can start", info.Version, info.PID, rec.Endpoint(), Version)
}

func startupFailure(joining bool, exited <-chan error) error {
	select {
	case err := <-exited:
		if err == nil {
			err = errors.New("server exited before readiness")
		}
		return fmt.Errorf("embeddings server exited: %w", err)
	default:
	}
	if joining {
		return errors.New("embeddings startup owner released before readiness")
	}
	return nil
}

func startupError(path string, cause error, current bool) error {
	failure := fmt.Errorf("%w; log %s", cause, path)
	if !current {
		return failure
	}
	log, err := fslink.OpenRegular(path)
	if err != nil {
		return failure
	}
	defer log.Close()
	info, err := log.Stat()
	if err != nil {
		return errors.Join(failure, err)
	}
	tail, err := io.ReadAll(io.NewSectionReader(log, max(0, info.Size()-2048), 2048))
	return errors.Join(fmt.Errorf("%w:\n%s", failure, strings.TrimSpace(string(tail))), err)
}

// Old text servers retain their existing contract when no default model is
// requested; faces and default-model checks require capability discovery.
func modelEndpoint(ctx context.Context, rec daemon.RuntimeRecord, model, wantDefault string) (string, error) {
	base := rec.Endpoint().BaseURL() + "/v1"
	ctx, cancel := context.WithTimeout(ctx, time.Second*5)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/models", nil)
	if err != nil {
		return "", err
	}
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		if model == TextModel && wantDefault == "" {
			return base, nil
		}
		return "", &RestartRequiredError{PID: rec.PID}
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("model discovery: HTTP %d", resp.StatusCode)
	}
	var available struct {
		Models  []string `json:"models"`
		Default string   `json:"default"`
	}
	if err := json.UnmarshalRead(io.LimitReader(resp.Body, 4096), &available); err != nil {
		return "", fmt.Errorf("model discovery: %w", err)
	}
	if !slices.Contains(available.Models, model) {
		if isImageReader(model) {
			return "", &RestartRequiredError{PID: rec.PID}
		}
		return "", ErrNotFound
	}
	if model != FaceModel && wantDefault != "" && available.Default != wantDefault {
		return "", &DefaultModelError{PID: rec.PID, Running: available.Default, Want: wantDefault}
	}
	return base, nil
}

// canonicalDefault returns the canonical form of a DefaultModel option, or ""
// when none is set.
func canonicalDefault(model string) (string, error) {
	if strings.TrimSpace(model) == "" {
		return "", nil
	}
	canonical, err := embedassets.CanonicalTextModel(model)
	if err != nil {
		return "", fmt.Errorf("DefaultModel: %w", err)
	}
	return canonical, nil
}

// nomicDefault reports whether a canonical DefaultModel leaves requests
// without a model name on the built-in nomic model, which Ollama also serves.
func nomicDefault(canonical string) bool {
	return canonical == "" || canonical == embedassets.DefaultTextHFRef
}
