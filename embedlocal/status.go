package embedlocal

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.kenn.io/kit/daemon"
	"go.kenn.io/kit/embedlocal/embedassets"
)

// Status describes shared local files and Ollama independently of app settings.
type Status struct {
	OllamaAvailable bool
	// Installing means an installer holds the lock and has staged approved work.
	Installing bool
	// Installed means Inspect found a usable server and the required model
	// files. Install still verifies them.
	Installed bool
	// ModelBlocked means the server's files are present, the model check
	// didn't find a Hugging Face model, and offline mode
	// (LLAMA_ARG_OFFLINE) stops the download. A server that fails to run
	// the check counts as not finding the model. Local paths, Ollama
	// references, missing server files, and timed-out checks leave this false.
	ModelBlocked bool
	// DownloadBytes estimates missing files and any server upgrade, even
	// when Installed is true. It excludes GPU files and models that
	// Install doesn't prefetch. Use the byte count
	// passed to Confirm for approval, which can exceed this estimate.
	// After a server upgrade, until the new server is installed, both counts
	// include an image reader's full size even if it is already on disk.
	// Only missing files are downloaded.
	DownloadBytes int64
}

// Inspect checks the selected model without waiting for an installer or downloading.
// It probes local Ollama for at most 500 milliseconds when Model is empty or a
// nomic-embed-text* alias, DefaultModel is empty or Nomic, and SkipOllama is
// false. A full Nomic Hugging Face reference does not trigger the probe.
// For models other than faces, it runs the installed server offline for up
// to 10 seconds and counts the model as missing on timeout.
// The snapshot is advisory; another installer can publish files later. DataDir
// defaults to DefaultDir. Executable is ignored.
func Inspect(ctx context.Context, opts Options) (Status, error) {
	return inspect(ctx, opts, "http://127.0.0.1:11434", 10*time.Second)
}

func inspect(ctx context.Context, opts Options, ollama string, modelTimeout time.Duration) (Status, error) {
	if err := ctx.Err(); err != nil {
		return Status{}, err
	}
	dir := opts.DataDir
	var err error
	if dir == "" {
		dir, err = DefaultDir()
		if err != nil {
			return Status{}, err
		}
	}
	dir, err = filepath.Abs(dir)
	if err != nil {
		return Status{}, err
	}
	modelDir, assets, err := pinnedAssetsForInstall(dir, opts.Model)
	if err != nil {
		return Status{}, err
	}
	held, err := (daemon.RuntimeStore{Dir: dir, Prefix: installLockPrefix}).StartLockHeld(ctx)
	if err != nil {
		return Status{}, err
	}
	var status Status
	if held {
		entries, err := os.ReadDir(dir)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return Status{}, err
		}
		for _, entry := range entries {
			if entry.IsDir() && strings.HasPrefix(entry.Name(), installStagePrefix) {
				status.Installing = true
				break
			}
		}
	}
	bundle, ready, older, err := selectBundle(dir, opts.Model)
	if err != nil {
		return Status{}, err
	}
	status.Installed = ready
	if !ready || older {
		asset, err := embedassets.CurrentBundleAsset()
		if err != nil {
			return Status{}, err
		}
		status.DownloadBytes += asset.Size
	}
	if len(assets) > 0 {
		missing, err := embedassets.MissingModel(modelDir, assets, false)
		if err != nil {
			return Status{}, err
		}
		if len(embedassets.RequiredAssets(missing)) > 0 {
			status.Installed = false
		}
		for _, asset := range missing {
			status.DownloadBytes += asset.Size
		}
	} else {
		ref, _ := embedassets.ResolveTextModelRef(strings.TrimSpace(opts.Model))
		executable := filepath.Join(bundle, embedassets.ExecutableName())
		probeCtx, cancel := context.WithTimeout(ctx, modelTimeout)
		defer cancel()
		// A timed-out check reports missing; caller cancellation is returned below.
		missing, err := textModelMissing(probeCtx, resolveModelSubprocess, ready, Installation{DataDir: dir, Executable: executable}, ref, nil)
		if err != nil && probeCtx.Err() == nil {
			return Status{}, err
		}
		if missing {
			status.Installed = false
			if ready && probeCtx.Err() == nil && isOfflineEnv() {
				status.ModelBlocked = embedassets.IsValidHFRef(ref) && !embedassets.IsLocalGGUFPath(ref)
			}
			if prefetch := prefetchModelRef(InstallOptions{Model: opts.Model}); prefetch != "" {
				status.DownloadBytes += prefetchDownloadBytes(prefetch)
			}
		}
	}
	wantDefault, err := canonicalDefault(opts.DefaultModel)
	if err != nil {
		return Status{}, err
	}
	if embedassets.IsDefaultTextAlias(opts.Model) && nomicDefault(wantDefault) && !opts.SkipOllama {
		status.OllamaAvailable = probeOllama(ctx, ollama, opts.Model)
	}
	if err := ctx.Err(); err != nil {
		return Status{}, err
	}
	return status, nil
}
