// Package embedlocal installs a shared local embedding server without loading ONNX Runtime.
//
// Call Install with the shared directory chosen by server discovery and startup
// and an app-owned Confirm callback. The callback receives approximate missing bytes
// before network access. A fresh install needs about 275 MB of model files plus
// a 20 MB bundle allowance. When only an older complete bundle is cached, an
// approved install downloads the pinned bundle. If the model files are complete,
// Install returns the older bundle when approval is absent or the bundle
// download fails. Optional model files (such as the GGUF model Linux, Windows
// x64, and Apple silicon run on a GPU) and optional NVIDIA GPU runtime packs
// (TensorRT RTX on bare-metal RTX, or llama.cpp CUDA for text on other NVIDIA
// GPUs and WSL2) need approval too, but declining them or a failed download of
// only those keeps a usable installation. Failed confirmation or bundle download
// returns an error if the context is canceled. Missing model files need approval. Set Progress to
// draw a progress bar while files download. Launch
// Installation.Executable with --data-dir Installation.DataDir; both paths are
// absolute.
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

	"go.kenn.io/kit/atomicfile"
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
	// Model selects TextModel (the default), ArcticXSModel, or FaceModel.
	Model string
	// Confirm runs before base network downloads with the approximate missing
	// bytes, including missing model files, the bundle allowance when
	// installing or upgrading a bundle, and missing optional GPU runtime packs
	// when the pinned bundle is already installed. A missing callback, refusal,
	// or error prevents downloads; Install then returns the complete cached
	// bundle, older or current, when no required model files are missing (even
	// if optional ones are), and an error otherwise.
	//
	// On a fresh installation or bundle upgrade, once the bundle is extracted,
	// Install probes host GPU hardware and may call Confirm a second time with
	// the exact byte count of any missing optional GPU runtime packs. Declining
	// that second request, or returning a non-cancellation error, skips GPU
	// packs and returns the usable base installation without error.
	Confirm func(context.Context, int64) (bool, error)
	// Progress, when set, receives the bytes downloaded so far and the exact
	// total across the bundle and every missing model file (plus missing GPU
	// packs when the pinned bundle is already cached). The first call reports
	// zero with the total download size, and later calls follow each chunk read
	// from the network. When GPU packs are approved after a fresh install or
	// upgrade, total increases by the approved pack bytes before pack downloads
	// start. If an optional bundle upgrade, optional model file, or optional GPU
	// pack fails, its abandoned bytes are removed from total so a successful
	// install ends with downloaded equal to total. Progress runs on the
	// installing goroutine and should return quickly.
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

const (
	installLockPrefix  = "kit-embed-install"
	installStagePrefix = ".install-"
)

// Install reuses the pinned server offline or confirms before downloading missing
// model files or the pinned bundle. When an older complete bundle is cached and
// the model files are complete, Install returns the older bundle if the upgrade
// isn't approved or fails.
// Concurrent callers share one installation. Use the shared DataDir from the
// caller's server discovery and startup integration. Pass the returned paths to
// the launcher; the installation lock is released before return.
func Install(ctx context.Context, opts InstallOptions) (Installation, error) {
	_, assets, err := embedassets.SelectedModel(opts.DataDir, opts.Model)
	if err != nil {
		return Installation{}, err
	}
	return install(ctx, opts, nil, embedassets.CurrentBundle, assets)
}

func install(ctx context.Context, opts InstallOptions, client *http.Client, resolveBundle func() (embedassets.Bundle, error), assets []embedassets.Asset) (Installation, error) {
	return installWithPackPlanner(ctx, opts, client, resolveBundle, assets, func(ctx context.Context, bundle string) (packPlan, error) {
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
		return planPacksFromList(bundle, embedassets.PacksForModel(opts.Model, report)), nil
	})
}

func installWithPackPlanner(
	ctx context.Context,
	opts InstallOptions,
	client *http.Client,
	resolveBundle func() (embedassets.Bundle, error),
	assets []embedassets.Asset,
	planPacks func(context.Context, string) (packPlan, error),
) (Installation, error) {
	if opts.DataDir == "" {
		return Installation{}, errors.New("install embeddings: DataDir is required")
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
	modelDir, _, err := embedassets.SelectedModel(dir, opts.Model)
	if err != nil {
		return Installation{}, err
	}
	missing, err := embedassets.MissingModel(modelDir, assets, true)
	if err != nil {
		return Installation{}, err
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
	// A complete bundle with every required model file runs without the
	// optional ones, such as the GGUF GPU model, GPU packs, or an upgraded bundle.
	canFallback := ready && len(embedassets.RequiredAssets(missing)) == 0
	if ready && !older && len(missing) == 0 && len(packs.missing) == 0 {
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
	size := modelBytes + packs.bytes
	if !ready || older {
		size += bundleDownloadBytes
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
	httpClient := cmp.Or(client, embedassets.DownloadClient())
	defer httpClient.CloseIdleConnections()
	var progress io.Writer
	var counter *downloadProgress
	var packsCounted bool
	downloadBundle := func() error {
		if bundleErr != nil {
			return bundleErr
		}
		bundleAsset := pinnedBundle.Asset
		if opts.Progress != nil {
			counter = &downloadProgress{report: opts.Progress, total: modelBytes + bundleAsset.Size}
			opts.Progress(0, counter.total)
			progress = counter
		}
		if err := embedassets.DownloadAsset(ctx, httpClient, stage, bundleAsset, progress); err != nil {
			return fmt.Errorf("download kennembed: %w", err)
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
		if err := downloadBundle(); err != nil {
			if !older || ctx.Err() != nil {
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
			if err := embedassets.DownloadAsset(ctx, httpClient, modelDir, a, progress, atomicfile.WithStagingDir(stage)); err != nil {
				if a.Optional && ctx.Err() == nil {
					if counter != nil {
						abandoned := a.Size - (counter.downloaded - before)
						if abandoned > 0 {
							counter.total -= abandoned
							counter.report(counter.downloaded, counter.total)
						}
					}
					continue
				}
				return Installation{}, err
			}
		}
	}
	activeBundle := filepath.Dir(result.Executable)
	// When a bundle was just installed or upgraded, probe hardware now so
	// optional NVIDIA packs can be offered before returning.
	if (!ready || older) && planPacks != nil {
		packs, err = planPacks(ctx, activeBundle)
		if err != nil {
			return Installation{}, err
		}
		if len(packs.missing) > 0 {
			if opts.Confirm == nil {
				return result, nil
			}
			ok, confirmErr := opts.Confirm(ctx, packs.bytes)
			if confirmErr != nil {
				if ctx.Err() != nil {
					return Installation{}, confirmErr
				}
				return result, nil
			}
			if !ok {
				return result, nil
			}
		}
	}
	if len(packs.missing) > 0 {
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
		if err := installPacks(ctx, httpClient, activeBundle, stage, packs, progress); err != nil {
			if ctx.Err() != nil {
				return Installation{}, err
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
			return result, nil
		}
	}
	return result, nil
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
	if model == "" {
		model = TextModel
	} else if spec, ok := embedassets.LookupModel(model); ok {
		model = spec.Name
	}
	pinned := filepath.Join(dir, "bin", embedassets.BundleTag)
	bundle, older := pinned, false
	if _, err := os.Stat(pinned); errors.Is(err, os.ErrNotExist) && model == TextModel {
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
