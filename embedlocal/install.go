// Package embedlocal installs a shared local embedding server without loading native inference libraries.
//
// Call Install with the shared directory chosen by server discovery and startup
// and an app-owned Confirm callback. Text models are fetched through llama.cpp's
// Hugging Face cache (at install for Nomic, Granite 30M, and Nemotron 3.5 8B
// when selected, or on first use for other models) or loaded directly from a
// local GGUF file or Ollama store. Face models use pinned ONNX downloads.
// Install and Endpoint keep search and image chat GGUFs in DataDir/hf,
// including snapshots from the default Hugging Face cache. A server run
// by hand uses that cache unless given Installation.Environ or an explicit
// LLAMA_CACHE, HF_HUB_CACHE, HUGGINGFACE_HUB_CACHE, or HF_HOME.
// Set SourceDir to install completely offline from a local directory
// containing the pinned upstream files.
package embedlocal

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"go.kenn.io/kit/atomicfile"
	"go.kenn.io/kit/consolewindow"
	"go.kenn.io/kit/daemon"
	"go.kenn.io/kit/embedlocal/embedassets"
	"go.kenn.io/kit/internal/renamebusy"
	"go.kenn.io/kit/safefileio"
	"go.kenn.io/kit/selfupdate"
)

// InstallOptions controls installation and repair. Apps share DataDir,
// conventionally ~/.kenn/embeddings, and own the confirmation prompt.
type InstallOptions struct {
	DataDir string
	// Model selects TextModel (Nomic), FaceModel, or any valid text model
	// reference (local GGUF path, ollama:<name>[:tag], or HF <user>/<repo>[:quant]).
	// Empty falls back to TextModel. Kenn apps pass Granite30MModel explicitly.
	Model string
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
	// bundle, face model files, and GPU packs. It excludes model prefetches,
	// whose approximate size is included in Confirm.
	Progress func(downloaded, total int64)
	// SkipGPUPacks skips installing missing optional GPU packs instead of
	// prompting for, downloading, or requiring and extracting them from
	// SourceDir. Already-installed or reusable packs are still reported as
	// cached; missing packs are reported as declined.
	SkipGPUPacks bool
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
type Installation struct {
	Executable, DataDir string
	// GPUPack describes the optional accelerator for the selected workload.
	// Its zero value means the host needs no separate pack.
	GPUPack GPUPackResult
}

// Environ returns the environment for running Executable, or nil to inherit
// the caller's model directory settings. Assign it to exec.Cmd.Env.
func (i Installation) Environ() []string { return modelEnv(i.DataDir) }

// GPUPackResult reports installation, not which engine a running model uses.
// When Err is set the base installation is still usable.
type GPUPackResult struct {
	Name   string
	Status GPUPackStatus
	Err    error
}

// GPUPackStatus identifies the outcome of an optional GPU pack installation.
type GPUPackStatus string

const (
	GPUPackCached        GPUPackStatus = "cached"
	GPUPackInstalled     GPUPackStatus = "installed"
	GPUPackNeedsApproval GPUPackStatus = "needs_approval"
	GPUPackDeclined      GPUPackStatus = "declined"
	GPUPackFailed        GPUPackStatus = "failed"
)

// Known GGUF download sizes for confirmation prompts before --resolve-model.
const (
	visionModelDownloadBytes        = 2_279_480_640
	defaultModelDownloadBytes       = 274_290_560
	granite30MDownloadBytes         = 62_523_136
	embeddingGemma300MDownloadBytes = 333_590_944
	nemotron35Embed1BDownloadBytes  = 749_355_104
	nemotron35Embed8BDownloadBytes  = 4_896_392_704
)

const (
	installLockPrefix  = "kit-embed-install"
	installStagePrefix = ".install-"
)

// bundlePublishTimeout bounds the wait for an antivirus scanner to close the
// freshly extracted bundle files, which can outlast renamebusy.DefaultTimeout.
const bundlePublishTimeout = 30 * time.Second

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
			// Bundles without --probe-gpu still provide base inference.
			return packPlan{result: GPUPackResult{Status: GPUPackFailed, Err: fmt.Errorf("probe GPU: %w", err)}}, nil
		}
		// Reusing a pack can take a while; do not report a canceled one as done.
		return planPacksFromList(ctx, bundle, embedassets.PacksForModel(model, report)), ctx.Err()
	}
}

func install(ctx context.Context, opts InstallOptions, client *http.Client, resolveBundle func() (embedassets.Bundle, error), assets []embedassets.Asset) (Installation, error) {
	return installWithHooks(ctx, opts, client, resolveBundle, assets, defaultPackPlanner(opts.Model), nil)
}

type modelResolver func(ctx context.Context, executable, ref string, offline bool, env []string) error

// Inspect can count an old copy without writing. Install must have made it
// available to the server before it can report success.
func textModelMissing(ctx context.Context, resolve modelResolver, ready bool, inst Installation, ref string, carryErr error) (bool, error) {
	if !ready {
		return true, nil
	}
	env := inst.Environ()
	for _, probe := range [][]string{env, nil} {
		missing, err := probeModel(ctx, resolve, inst, ref, probe)
		if err != nil {
			return missing, err
		}
		if !missing {
			if probe == nil && env != nil {
				return false, carryErr
			}
			return false, nil
		}
		if probe == nil || !canReuseOld(inst.DataDir, ref) {
			break
		}
	}
	return true, ctx.Err()
}

func probeModel(ctx context.Context, resolve modelResolver, inst Installation, ref string, env []string) (bool, error) {
	err := resolve(ctx, inst.Executable, ref, true, env)
	if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() == 2 {
		return false, err
	}
	return err != nil, ctx.Err()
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
	prefetchModel modelResolver,
) (Installation, error) {
	if opts.DataDir == "" {
		return Installation{}, errors.New("install embeddings: DataDir is required")
	}
	if err := validateModelSelector(opts.Model); err != nil {
		return Installation{}, err
	}
	if opts.SkipGPUPacks && planPacks != nil {
		basePlanPacks := planPacks
		planPacks = func(ctx context.Context, bundle string) (packPlan, error) {
			plan, err := basePlanPacks(ctx, bundle)
			if len(plan.missing) > 0 {
				plan.missing = nil
				plan.bytes = 0
				plan.result.Status = GPUPackDeclined
			}
			return plan, err
		}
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
	result := Installation{Executable: filepath.Join(bundle, embedassets.ExecutableName()), DataDir: dir}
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
		result.GPUPack = packs.result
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
	carryErr := keepModels(ctx, dir)
	if ctx.Err() != nil {
		return Installation{}, ctx.Err()
	}
	// A model added during the scan may only resolve in the old folder.
	if carryErr == nil {
		carryErr = errors.New("install embeddings: model still available only in the old Hugging Face cache")
	}
	prefetchRef := prefetchModelRef(opts)
	needPrefetch := false
	if prefetchModel != nil && prefetchRef != "" {
		needPrefetch, err = textModelMissing(ctx, prefetchModel, ready, result, prefetchRef, carryErr)
		if err != nil {
			return Installation{}, err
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
			size += pinnedBundle.Asset.Size
		}
		if needPrefetch {
			size += prefetchDownloadBytes(prefetchRef)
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
				if len(packs.missing) > 0 {
					result.GPUPack.Status, result.GPUPack.Err = GPUPackFailed, err
				}
				return result, nil
			}
			return Installation{}, err
		}
		if !approved {
			if canFallback && ctx.Err() == nil {
				if len(packs.missing) > 0 {
					result.GPUPack.Status = GPUPackDeclined
				}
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
		if err := safefileio.EnsurePrivateDir(filepath.Dir(pinned)); err != nil {
			return err
		}
		if err := renamebusy.ReplaceDir(ctx, stagedBundle, pinned, bundlePublishTimeout); err != nil {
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
		result.GPUPack = packs.result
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
					result.GPUPack.Status, result.GPUPack.Err = GPUPackFailed, confirmErr
					skipPacks = true
				} else if !ok {
					result.GPUPack.Status = GPUPackDeclined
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
		if packErr == nil {
			result.GPUPack.Status = GPUPackInstalled
		} else {
			result.GPUPack.Status, result.GPUPack.Err = GPUPackFailed, packErr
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
		if !ready {
			needPrefetch, err = textModelMissing(ctx, prefetchModel, true, result, prefetchRef, carryErr)
			if err != nil {
				return Installation{}, err
			}
		}
		if needPrefetch {
			if err := downloadModel(ctx, prefetchModel, result, prefetchRef); err != nil {
				return Installation{}, err
			}
		}
	}
	return result, nil
}

func downloadModel(ctx context.Context, resolve modelResolver, inst Installation, ref string) error {
	// An already running server may still read the default Hugging Face cache.
	if err := resolve(ctx, inst.Executable, ref, false, nil); err != nil {
		return err
	}
	env := inst.Environ()
	if env == nil {
		return nil
	}
	// Other repositories can fail to copy. Check the requested model directly.
	_ = keepModels(ctx, inst.DataDir)
	if err := ctx.Err(); err != nil {
		return err
	}
	missing, err := probeModel(ctx, resolve, inst, ref, env)
	if err != nil || !missing {
		return err
	}
	// An existing ref may select a different revision. Let llama.cpp update it.
	return resolve(ctx, inst.Executable, ref, false, env)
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
// into llama.cpp's cache, or "" when none applies. Only built-in models with
// known download sizes are prefetched; other models download on first use.
func prefetchModelRef(opts InstallOptions) string {
	if strings.TrimSpace(opts.SourceDir) != "" || isOfflineEnv() {
		return ""
	}
	mod := strings.TrimSpace(opts.Model)
	if mod == VisionModel {
		return VisionModel
	}
	if embedassets.IsDefaultTextAlias(mod) || mod == embedassets.DefaultTextHFRef {
		return embedassets.DefaultTextHFRef
	}
	if _, ok := TextInfoFor(mod); ok {
		return mod
	}
	return ""
}

// prefetchDownloadBytes approximates the download size of a reference returned
// by prefetchModelRef.
func prefetchDownloadBytes(ref string) int64 {
	if ref == VisionModel {
		return visionModelDownloadBytes
	}
	info, ok := TextInfoFor(ref)
	if !ok {
		return 0
	}
	return info.DownloadBytes
}

func resolveModelSubprocess(ctx context.Context, executable, ref string, offline bool, env []string) error {
	args := []string{"--resolve-model", ref}
	if offline {
		args = append(args, "--offline")
	}
	exe := executable
	if !filepath.IsAbs(exe) && strings.ContainsAny(exe, `/\`) {
		if abs, err := filepath.Abs(exe); err == nil {
			exe = abs
		}
	}
	cmd := consolewindow.CommandContext(ctx, exe, args...)
	cmd.Env = env
	if filepath.IsAbs(exe) {
		cmd.Dir = filepath.Dir(exe)
	} else {
		cmd.Dir = os.TempDir()
	}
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
	if strings.TrimSpace(model) == VisionModel {
		files, err := embedassets.CurrentBundleNativeFiles()
		if err != nil {
			return "", false, false, err
		}
		// Check the release manifest before offering a download or reusing a cached server.
		if !slices.ContainsFunc(files, isMTMD) {
			return "", false, false, fmt.Errorf("kennembed %s does not support image chat; upgrade to a bundle with image chat support", embedassets.BundleTag)
		}
		return pinned, checkBundleFiles(pinned, files) == nil, false, nil
	}
	bundle, older := pinned, false
	if _, err := os.Stat(pinned); errors.Is(err, os.ErrNotExist) && !isFace {
		cached, err := os.ReadDir(filepath.Join(dir, "bin"))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", false, false, err
		}
		for _, entry := range cached {
			candidate := filepath.Join(dir, "bin", entry.Name())
			files := embedassets.NativeFiles()
			if !entry.IsDir() || checkBundleFiles(candidate, files) != nil {
				continue
			}
			older = older || selfupdate.IsNewer(embedassets.BundleTag, entry.Name())
			if bundle == pinned || selfupdate.IsNewer(entry.Name(), filepath.Base(bundle)) {
				bundle = candidate
			}
		}
	}
	if bundle == pinned {
		return bundle, checkBundle(bundle) == nil, older, nil
	}
	return bundle, true, older, nil
}

func isMTMD(name string) bool { return strings.Contains(name, "mtmd") }

func checkBundle(dir string) error {
	nativeFiles, err := embedassets.CurrentBundleNativeFiles()
	if err != nil {
		return err
	}
	return checkBundleFiles(dir, nativeFiles)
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
