// Package embedlocal installs a shared local embedding server without loading native inference libraries.
//
// Call Install with the shared directory chosen by server discovery and startup
// and an app-owned Confirm callback. Text models are fetched through llama.cpp's
// Hugging Face cache (at install for the default model, or on first use for
// other models) or loaded directly from a local GGUF file or Ollama store. Face
// models use pinned ONNX downloads. Set SourceDir to install completely offline
// from a local directory containing the pinned upstream files.
package embedlocal

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"go.kenn.io/kit/atomicfile"
	"go.kenn.io/kit/consolewindow"
	"go.kenn.io/kit/daemon"
	"go.kenn.io/kit/internal/embedassets"
	"go.kenn.io/kit/internal/renamebusy"
	"go.kenn.io/kit/safefileio"
	"go.kenn.io/kit/selfupdate"
)

// InstallOptions controls installation and repair. Apps share DataDir,
// conventionally ~/.kenn/embeddings, and own the confirmation prompt.
type InstallOptions struct {
	DataDir string
	// Model selects TextModel (the default), FaceModel, or any valid text model
	// reference (local GGUF path, ollama:<name>[:tag], or HF <user>/<repo>[:quant]).
	Model string
	// DefaultModel selects the default text model to verify locally (for a local
	// GGUF file path or ollama:<name>[:tag]) instead of the built-in nomic
	// default, which Install prefetches. A Hugging Face reference other than
	// nomic is not prefetched: its size is unknown before download, so it
	// downloads on first use. DefaultModel does not configure the served model
	// at runtime; pass Options.DefaultModel when starting the server.
	DefaultModel string
	// SourceDir installs completely offline from a local directory holding the
	// pinned bundle, face model, and GPU pack files under their upstream file
	// names. Every file is verified against its pinned size and SHA-256 digest.
	// If required files are missing, Install returns an error listing the exact
	// file names and URLs to fetch.
	SourceDir string
	// Confirm runs before network downloads with the approximate missing bytes.
	// Not required for offline SourceDir installs.
	Confirm func(context.Context, int64) (bool, error)
	// Progress, when set, receives bytes transferred so far and the total across
	// bundle, face model files, and GPU packs.
	Progress func(downloaded, total int64)
}

// downloadProgress reports bytes written through it to an app's callback.
type downloadProgress struct {
	report            func(downloaded, total int64)
	downloaded, total int64
}

func (p *downloadProgress) Write(b []byte) (int, error) {
	p.downloaded += int64(len(b))
	p.report(p.downloaded, p.total)
	return len(b), nil
}

// Installation contains absolute paths to pass to the server launcher.
type Installation struct{ Executable, DataDir string }

// Bundle downloads include a platform-dependent native runtime and executable.
const bundleDownloadBytes = 20_000_000

// defaultModelDownloadBytes approximates the default nomic GGUF model download
// size for confirmation prompts before running kennembed -resolve-model.
const defaultModelDownloadBytes = 274_290_560

const (
	installLockPrefix  = "kit-embed-install"
	installStagePrefix = ".install-"
)

func validateModelSelector(model string) error {
	if model == "" || embedassets.IsFaceModel(model) || embedassets.ValidTextModelName(model) {
		return nil
	}
	return fmt.Errorf("unknown embedding model %q", model)
}

func pinnedAssetsForInstall(dir, model string) (modelDir string, assets []embedassets.Asset, err error) {
	if err := validateModelSelector(model); err != nil {
		return "", nil, err
	}
	if embedassets.IsFaceModel(model) {
		return embedassets.SelectedModel(dir, model)
	}
	return "", nil, nil
}

// Install reuses the pinned server offline or confirms before downloading missing
// files or the pinned bundle. When SourceDir is set, Install reads and verifies
// all required files from SourceDir with no network access.
func Install(ctx context.Context, opts InstallOptions) (Installation, error) {
	_, assets, err := pinnedAssetsForInstall(opts.DataDir, opts.Model)
	if err != nil {
		return Installation{}, err
	}
	return installWithHooks(ctx, opts, nil, embedassets.CurrentBundle, assets, defaultPackPlanner(opts.Model), resolveModelSubprocess)
}

func defaultPackPlanner(model string) func(context.Context, string) (packPlan, error) {
	return func(ctx context.Context, bundle string) (packPlan, error) {
		report, err := probeBundleGPU(ctx, bundle)
		if err != nil {
			if ctx.Err() != nil {
				return packPlan{}, ctx.Err()
			}
			// Older pinned bundles (such as v0.48.2-face.7) do not implement
			// --probe-gpu; treat a probe failure as an empty pack plan so GPU
			// packs stay unavailable until a newer bundle is pinned, while the
			// base bundle remains usable and the server falls back to CPU.
			return packPlan{}, nil
		}
		return planPacksFromList(bundle, embedassets.PacksForModel(model, report)), nil
	}
}

func install(ctx context.Context, opts InstallOptions, client *http.Client, resolveBundle func() (embedassets.Bundle, error), assets []embedassets.Asset) (Installation, error) {
	return installWithHooks(ctx, opts, client, resolveBundle, assets, defaultPackPlanner(opts.Model), nil)
}

func installWithPackPlanner(
	ctx context.Context,
	opts InstallOptions,
	client *http.Client,
	resolveBundle func() (embedassets.Bundle, error),
	assets []embedassets.Asset,
	planPacks func(context.Context, string) (packPlan, error),
) (Installation, error) {
	return installWithHooks(ctx, opts, client, resolveBundle, assets, planPacks, nil)
}

func installWithHooks(
	ctx context.Context,
	opts InstallOptions,
	client *http.Client,
	resolveBundle func() (embedassets.Bundle, error),
	assets []embedassets.Asset,
	planPacks func(context.Context, string) (packPlan, error),
	prefetchModel func(ctx context.Context, executable, ref string, offline bool) error,
) (Installation, error) {
	if opts.DataDir == "" {
		return Installation{}, errors.New("install embeddings: DataDir is required")
	}
	if err := validateModelSelector(opts.Model); err != nil {
		return Installation{}, err
	}
	if err := validateLocalOverride(opts.DefaultModel); err != nil {
		return Installation{}, err
	}
	dir, err := filepath.Abs(opts.DataDir)
	if err != nil {
		return Installation{}, err
	}
	release, err := (daemon.RuntimeStore{Dir: dir, Prefix: installLockPrefix}).AcquireStartLock(ctx)
	if err != nil {
		return Installation{}, err
	}
	defer release()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return Installation{}, err
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), installStagePrefix) {
			if err := os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
				return Installation{}, err
			}
		}
	}
	bundle, ready, older, err := selectBundle(dir, opts.Model)
	if err != nil {
		return Installation{}, err
	}
	result := Installation{filepath.Join(bundle, embedassets.ExecutableName()), dir}
	pinned := filepath.Join(dir, "bin", embedassets.BundleTag)
	var modelDir string
	if embedassets.IsFaceModel(opts.Model) {
		modelDir, _, err = embedassets.SelectedModel(dir, opts.Model)
		if err != nil {
			return Installation{}, err
		}
	} else if len(assets) > 0 {
		// Internal tests may supply synthetic assets for non-face installs.
		modelDir = filepath.Join(dir, "models")
	}
	var missing []embedassets.Asset
	if len(assets) > 0 {
		missing, err = embedassets.MissingModel(modelDir, assets, true)
		if err != nil {
			return Installation{}, err
		}
	}
	var modelBytes int64
	for _, a := range missing {
		modelBytes += a.Size
	}
	var packs packPlan
	if ready && !older && planPacks != nil {
		packs, err = planPacks(ctx, bundle)
		if err != nil {
			return Installation{}, err
		}
	}
	offlineSource := strings.TrimSpace(opts.SourceDir)
	if offlineSource != "" {
		offlineSource, err = filepath.Abs(offlineSource)
		if err != nil {
			return Installation{}, err
		}
	}
	prefetchRef := prefetchModelRef(opts)
	needPrefetch := false
	if prefetchModel != nil && prefetchRef != "" {
		if ready {
			if err := prefetchModel(ctx, result.Executable, prefetchRef, true); err != nil {
				if ctx.Err() != nil {
					return Installation{}, ctx.Err()
				}
				needPrefetch = true
			}
		} else {
			needPrefetch = true
		}
	}
	// A complete bundle with every required model file runs without the
	// optional ones, such as GPU packs or an upgraded bundle.
	canFallback := ready && len(embedassets.RequiredAssets(missing)) == 0 && !needPrefetch
	if ready && !older && len(missing) == 0 && len(packs.missing) == 0 && !needPrefetch {
		return result, nil
	}
	var pinnedBundle embedassets.Bundle
	var bundleErr error
	if !ready || older {
		if resolveBundle == nil {
			resolveBundle = embedassets.CurrentBundle
		}
		pinnedBundle, bundleErr = resolveBundle()
		if bundleErr != nil && !older {
			return Installation{}, bundleErr
		}
	}
	if offlineSource != "" {
		if err := checkSourceDirAssets(offlineSource, !ready || older, pinnedBundle, bundleErr, missing, packs.missing); err != nil {
			return Installation{}, err
		}
	} else {
		size := modelBytes + packs.bytes
		if !ready || older {
			size += bundleDownloadBytes
		}
		if needPrefetch {
			size += defaultModelDownloadBytes
		}
		if opts.Confirm == nil {
			if canFallback {
				return result, nil
			}
			return Installation{}, fmt.Errorf("install embeddings: provide Confirm to approve approximately %d download bytes", size)
		}
		approved, err := opts.Confirm(ctx, size)
		if err != nil {
			if canFallback && ctx.Err() == nil {
				return result, nil
			}
			return Installation{}, err
		}
		if !approved {
			if canFallback && ctx.Err() == nil {
				return result, nil
			}
			return Installation{}, errors.New("embedding download declined; approve installation to use local embeddings")
		}
	}
	if !ready {
		if err := os.RemoveAll(bundle); err != nil {
			return Installation{}, err
		}
	}
	stage, err := os.MkdirTemp(dir, installStagePrefix+"*")
	if err != nil {
		return Installation{}, err
	}
	defer os.RemoveAll(stage)
	var httpClient *http.Client
	if offlineSource == "" {
		httpClient = cmp.Or(client, embedassets.DownloadClient())
		defer httpClient.CloseIdleConnections()
	}
	var progress io.Writer
	var counter *downloadProgress
	var packsCounted bool
	installBundle := func() error {
		if bundleErr != nil {
			return bundleErr
		}
		bundleAsset := pinnedBundle.Asset
		if opts.Progress != nil {
			counter = &downloadProgress{report: opts.Progress, total: modelBytes + bundleAsset.Size}
			opts.Progress(0, counter.total)
			progress = counter
		}
		if offlineSource != "" {
			if err := embedassets.CopyVerifiedAsset(ctx, offlineSource, stage, bundleAsset, progress, atomicfile.WithStagingDir(stage)); err != nil {
				return fmt.Errorf("stage kennembed: %w", err)
			}
		} else {
			if err := embedassets.DownloadAsset(ctx, httpClient, stage, bundleAsset, progress); err != nil {
				return fmt.Errorf("download kennembed: %w", err)
			}
		}
		archive := filepath.Join(stage, bundleAsset.Name)
		stagedBundle := filepath.Join(stage, "bin")
		if strings.HasSuffix(bundleAsset.Name, ".zip") {
			err = selfupdate.ExtractZip(archive, stagedBundle)
		} else {
			err = selfupdate.ExtractTarGz(archive, stagedBundle)
		}
		if err != nil {
			return err
		}
		if len(pinnedBundle.NativeFiles) > 0 {
			if err := checkBundleFiles(stagedBundle, pinnedBundle.NativeFiles); err != nil {
				return err
			}
		} else if err := checkBundle(stagedBundle); err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(pinned), 0o700); err != nil {
			return err
		}
		if err := renamebusy.Replace(stagedBundle, pinned, renamebusy.DefaultTimeout); err != nil {
			return fmt.Errorf("publish kennembed: %w", err)
		}
		result.Executable = filepath.Join(pinned, embedassets.ExecutableName())
		return nil
	}
	if !ready || older {
		if err := installBundle(); err != nil {
			if !older || ctx.Err() != nil || offlineSource != "" {
				return Installation{}, err
			}
			if counter != nil && counter.downloaded+modelBytes > 0 {
				counter.total = counter.downloaded + modelBytes
				counter.report(counter.downloaded, counter.total)
			}
		}
	}
	if len(missing) > 0 {
		if counter == nil && opts.Progress != nil {
			counter = &downloadProgress{report: opts.Progress, total: modelBytes + packs.bytes}
			opts.Progress(0, counter.total)
			progress = counter
			packsCounted = true
		}
		if err := safefileio.EnsurePrivateDir(modelDir); err != nil {
			return Installation{}, err
		}
		// Required files first, so a failed optional download leaves a
		// usable installation while still allowing GPU pack installation.
		for _, a := range orderRequiredFirst(missing) {
			var before int64
			if counter != nil {
				before = counter.downloaded
			}
			var assetErr error
			if offlineSource != "" {
				assetErr = embedassets.CopyVerifiedAsset(ctx, offlineSource, modelDir, a, progress, atomicfile.WithStagingDir(stage))
			} else {
				assetErr = embedassets.DownloadAsset(ctx, httpClient, modelDir, a, progress, atomicfile.WithStagingDir(stage))
			}
			if assetErr != nil {
				if a.Optional && ctx.Err() == nil && offlineSource == "" {
					if counter != nil {
						abandoned := a.Size - (counter.downloaded - before)
						if abandoned > 0 {
							counter.total -= abandoned
							counter.report(counter.downloaded, counter.total)
						}
					}
					continue
				}
				return Installation{}, assetErr
			}
		}
	}
	activeBundle := filepath.Dir(result.Executable)
	// When a bundle was just installed or upgraded, probe hardware now so
	// optional NVIDIA packs can be offered before returning.
	skipPacks := false
	if (!ready || older) && planPacks != nil {
		packs, err = planPacks(ctx, activeBundle)
		if err != nil {
			return Installation{}, err
		}
		if len(packs.missing) > 0 && offlineSource == "" {
			if opts.Confirm == nil {
				skipPacks = true
			} else {
				ok, confirmErr := opts.Confirm(ctx, packs.bytes)
				if confirmErr != nil {
					if ctx.Err() != nil {
						return Installation{}, confirmErr
					}
					skipPacks = true
				} else if !ok {
					skipPacks = true
				}
			}
		}
	}
	if !skipPacks && len(packs.missing) > 0 {
		if offlineSource != "" {
			if err := checkSourceDirAssets(offlineSource, false, embedassets.Bundle{}, nil, nil, packs.missing); err != nil {
				return Installation{}, err
			}
		}
		if opts.Progress != nil {
			if counter == nil {
				counter = &downloadProgress{report: opts.Progress, total: packs.bytes}
				opts.Progress(0, counter.total)
				progress = counter
			} else if !packsCounted {
				counter.total += packs.bytes
				counter.report(counter.downloaded, counter.total)
			}
		}
		var before int64
		if counter != nil {
			before = counter.downloaded
		}
		var packErr error
		if offlineSource != "" {
			packErr = installPacksFromDir(ctx, offlineSource, activeBundle, stage, packs, progress)
		} else {
			packErr = installPacks(ctx, httpClient, activeBundle, stage, packs, progress)
		}
		if packErr != nil {
			if ctx.Err() != nil || offlineSource != "" {
				return Installation{}, packErr
			}
			// GPU packs are optional; drop abandoned pack bytes and keep the
			// base CPU/Vulkan installation usable.
			if counter != nil {
				abandoned := packs.bytes - (counter.downloaded - before)
				if abandoned > 0 {
					counter.total -= abandoned
					counter.report(counter.downloaded, counter.total)
				}
			}
		}
	}
	if needPrefetch {
		// On a fresh install the bundle was not yet available for the initial
		// offline check; re-check offline before downloading in case the HF
		// cache already holds the model.
		alreadyCached := false
		if !ready {
			if err := prefetchModel(ctx, result.Executable, prefetchRef, true); err == nil {
				alreadyCached = true
			} else if ctx.Err() != nil {
				return Installation{}, ctx.Err()
			}
		}
		if !alreadyCached {
			if err := prefetchModel(ctx, result.Executable, prefetchRef, false); err != nil {
				return Installation{}, err
			}
		}
	}
	return result, nil
}

func isOfflineEnv() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("LLAMA_ARG_OFFLINE"))) {
	case "1", "true", "yes", "y", "on":
		return true
	default:
		return false
	}
}

// prefetchModelRef returns the Hugging Face reference Install should prefetch
// into llama.cpp's cache, or "" when no network prefetch applies (face installs,
// offline/SourceDir installs, local GGUF paths, or ollama: names).
func prefetchModelRef(opts InstallOptions) string {
	if strings.TrimSpace(opts.SourceDir) != "" || isOfflineEnv() {
		return ""
	}
	if embedassets.IsFaceModel(opts.Model) {
		return ""
	}
	if def := strings.TrimSpace(opts.DefaultModel); def != "" {
		if embedassets.IsOllamaRef(def) || embedassets.LooksLikeLocalPath(def) || embedassets.IsExistingLocalFile(def) {
			return ""
		}
		if embedassets.IsDefaultTextAlias(def) || def == embedassets.DefaultTextHFRef {
			return embedassets.DefaultTextHFRef
		}
		// llama.cpp's download plan carries no file sizes, so Confirm could
		// not be told what a custom model costs. It downloads on first use.
		return ""
	}
	if mod := strings.TrimSpace(opts.Model); mod != "" {
		if embedassets.IsOllamaRef(mod) || embedassets.LooksLikeLocalPath(mod) || embedassets.IsExistingLocalFile(mod) {
			return ""
		}
	}
	return embedassets.DefaultTextHFRef
}

func resolveModelSubprocess(ctx context.Context, executable, ref string, offline bool) error {
	args := []string{"-resolve-model", ref}
	if offline {
		args = append(args, "-offline")
	}
	cmd := consolewindow.CommandContext(ctx, executable, args...)
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		detail := strings.TrimSpace(string(out))
		if detail != "" {
			return fmt.Errorf("resolve model %s: %w: %s", ref, err, detail)
		}
		return fmt.Errorf("resolve model %s: %w", ref, err)
	}
	return nil
}

func validateLocalOverride(defaultModel string) error {
	trimmed := strings.TrimSpace(defaultModel)
	if trimmed == "" {
		return nil
	}
	if embedassets.IsOllamaRef(trimmed) {
		_, err := embedassets.ResolveOllamaModel("", trimmed)
		return err
	}
	if embedassets.LooksLikeLocalPath(trimmed) || embedassets.IsExistingLocalFile(trimmed) {
		return embedassets.ValidateGGUFFile(trimmed)
	}
	if embedassets.IsValidHFRef(trimmed) {
		return nil
	}
	return fmt.Errorf("invalid DefaultModel %q", defaultModel)
}

func checkSourceDirAssets(sourceDir string, needBundle bool, pinnedBundle embedassets.Bundle, bundleErr error, missingModels []embedassets.Asset, missingPacks []embedassets.GPUPack) error {
	var needed []embedassets.Asset
	if needBundle {
		if bundleErr != nil {
			return bundleErr
		}
		needed = append(needed, pinnedBundle.Asset)
	}
	needed = append(needed, missingModels...)
	for _, pack := range missingPacks {
		needed = append(needed, pack.Archives...)
	}
	var absent []embedassets.Asset
	for _, a := range needed {
		_, ok, err := embedassets.FindSourceAsset(sourceDir, a)
		if err != nil {
			return err
		}
		if !ok {
			absent = append(absent, a)
		}
	}
	if len(absent) > 0 {
		return &embedassets.MissingSourceAssetsError{SourceDir: sourceDir, Missing: absent}
	}
	return nil
}

// orderRequiredFirst returns a copy of assets with required entries before
// optional ones, preserving relative order within each group.
func orderRequiredFirst(assets []embedassets.Asset) []embedassets.Asset {
	ordered := make([]embedassets.Asset, 0, len(assets))
	for _, a := range assets {
		if !a.Optional {
			ordered = append(ordered, a)
		}
	}
	for _, a := range assets {
		if a.Optional {
			ordered = append(ordered, a)
		}
	}
	return ordered
}

// selectBundle prefers the pinned server, reusing the highest complete cached bundle
// for text only when the pinned directory is absent. It also reports whether a cached
// bundle older than the pinned one makes an upgrade worth offering. An incomplete
// pinned bundle needs repair.
func selectBundle(dir, model string) (string, bool, bool, error) {
	isFace := embedassets.IsFaceModel(model)
	pinned := filepath.Join(dir, "bin", embedassets.BundleTag)
	bundle, older := pinned, false
	if _, err := os.Stat(pinned); errors.Is(err, os.ErrNotExist) && !isFace {
		cached, err := os.ReadDir(filepath.Join(dir, "bin"))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", false, false, err
		}
		for _, entry := range cached {
			candidate := filepath.Join(dir, "bin", entry.Name())
			older = older || entry.IsDir() && selfupdate.IsNewer(embedassets.BundleTag, entry.Name()) && checkCachedBundle(candidate) == nil
			if entry.IsDir() && (bundle == pinned || selfupdate.IsNewer(entry.Name(), filepath.Base(bundle))) && checkCachedBundle(candidate) == nil {
				bundle = candidate
			}
		}
	}
	if bundle == pinned {
		return bundle, checkBundle(bundle) == nil, older, nil
	}
	return bundle, checkCachedBundle(bundle) == nil, older, nil
}

func checkBundle(dir string) error {
	nativeFiles, err := embedassets.CurrentBundleNativeFiles()
	if err != nil {
		return err
	}
	return checkBundleFiles(dir, nativeFiles)
}

func checkCachedBundle(dir string) error {
	var lastErr error
	for _, nativeFiles := range embedassets.CachedBundleNativeFiles(runtime.GOOS, runtime.GOARCH) {
		if err := checkBundleFiles(dir, nativeFiles); err == nil {
			return nil
		} else {
			lastErr = err
		}
	}
	if lastErr == nil {
		return checkBundle(dir)
	}
	return lastErr
}

func checkBundleFiles(dir string, nativeFiles []string) error {
	for _, name := range append(slices.Clone(nativeFiles), embedassets.ExecutableName()) {
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Size() == 0 {
			return fmt.Errorf("bundle file is not regular or is empty: %s", name)
		}
		if name == embedassets.ExecutableName() && runtime.GOOS != "windows" && info.Mode().Perm()&0o111 == 0 {
			return errors.New("kennembed has no execute permission")
		}
	}
	return nil
}
