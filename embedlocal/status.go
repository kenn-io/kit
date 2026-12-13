package embedlocal

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/kit/daemon"
	"go.kenn.io/kit/internal/embedassets"
)

// Status describes shared local files and Ollama independently of app settings.
type Status struct {
	OllamaAvailable bool
	// Installing means an installer holds the lock and has staged approved work.
	Installing bool
	// DownloadBytes estimates downloads for missing pinned files, a pinned
	// bundle upgrade, and a text model that Install would prefetch. Zero means
	// none are needed; Install still verifies contents before reuse. Other text
	// models are resolved through llama.cpp's Hugging Face cache on demand.
	DownloadBytes int64
}

// Inspect checks the selected model without waiting for an installer or downloading.
// For the default text model, it probes local Ollama for at most 500 milliseconds
// unless SkipOllama is set. For a text model that Install prefetches, it runs an
// installed server offline to look for the model for at most 10 seconds and
// returns an error on timeout. The
// snapshot is advisory; another installer can publish files later. DataDir
// defaults to DefaultDir. Executable is ignored.
func Inspect(ctx context.Context, opts Options) (Status, error) {
	return inspect(ctx, opts, "http://127.0.0.1:11434")
}

func inspect(ctx context.Context, opts Options, ollama string) (Status, error) {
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
		for _, asset := range missing {
			status.DownloadBytes += asset.Size
		}
	}
	if ref := prefetchModelRef(InstallOptions{Model: opts.Model}); ref != "" {
		executable := filepath.Join(bundle, embedassets.ExecutableName())
		probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
		defer cancel()
		missing, err := textModelMissing(probeCtx, resolveModelSubprocess, ready, executable, ref)
		if err != nil {
			return Status{}, err
		}
		if missing {
			status.DownloadBytes += prefetchDownloadBytes(ref)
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
