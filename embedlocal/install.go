// Package embedlocal installs a shared local embedding server without loading ONNX Runtime.
//
// Call Install with the shared directory chosen by server discovery and startup
// and an app-owned Confirm callback. The callback receives approximate missing bytes
// before network access. A fresh install needs about 275 MB of model files plus
// a 20 MB bundle allowance. When only an older complete bundle is cached, an
// approved install downloads the pinned bundle. If the model files are complete,
// Install returns the older bundle when approval is absent or the bundle
// download fails. Optional model files, such as the GGUF model Linux and Apple
// silicon run on a GPU, need approval too, but declining them or a failed download of only
// those keeps a usable installation. Failed confirmation or bundle download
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
	// Model selects TextModel (the default) or FaceModel.
	Model string
	// Confirm runs once before any network request with the approximate download
	// bytes, including the pinned bundle when it would replace an older cached
	// one. A missing callback, refusal, or error prevents downloads. Install then
	// returns the complete cached bundle, older or current, when no required model
	// files are missing, even if optional ones are, and an error otherwise.
	Confirm func(context.Context, int64) (bool, error)
	// Progress, when set, receives the bytes downloaded so far and the exact
	// total across the bundle and every missing model file. The first call
	// reports zero with the total download size, and later calls follow each
	// chunk read from the network. If an optional bundle upgrade fails, the
	// total changes to bytes already downloaded plus remaining model bytes; if
	// an optional model file fails, the total changes to bytes already
	// downloaded. Progress runs on the installing goroutine and should return
	// quickly.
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
	return install(ctx, opts, nil, embedassets.CurrentBundleAsset, assets)
}

func install(ctx context.Context, opts InstallOptions, client *http.Client, resolveBundle func() (embedassets.Asset, error), assets []embedassets.Asset) (Installation, error) {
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
	// A complete bundle with every required model file runs without the
	// optional ones, such as the GGUF GPU model, or an upgraded bundle.
	canFallback := ready && len(embedassets.RequiredAssets(missing)) == 0
	if ready && !older && len(missing) == 0 {
		return result, nil
	}
	var bundleAsset embedassets.Asset
	var bundleErr error
	if !ready || older {
		if resolveBundle == nil {
			resolveBundle = embedassets.CurrentBundleAsset
		}
		bundleAsset, bundleErr = resolveBundle()
		if bundleErr != nil && !older {
			return Installation{}, bundleErr
		}
	}
	size := modelBytes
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
	downloadBundle := func() error {
		if bundleErr != nil {
			return bundleErr
		}
		if opts.Progress != nil {
			counter := &downloadProgress{report: opts.Progress, total: modelBytes + bundleAsset.Size}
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
		if err := checkBundle(stagedBundle); err != nil {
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
			if counter, ok := progress.(*downloadProgress); ok && counter.downloaded+modelBytes > 0 {
				counter.total = counter.downloaded + modelBytes
				counter.report(counter.downloaded, counter.total)
			}
		}
	}
	if len(missing) > 0 {
		if progress == nil && opts.Progress != nil {
			counter := &downloadProgress{report: opts.Progress, total: modelBytes}
			opts.Progress(0, counter.total)
			progress = counter
		}
		if err := safefileio.EnsurePrivateDir(modelDir); err != nil {
			return Installation{}, err
		}
		// Required files first, so a failed optional download leaves a
		// usable installation.
		for _, a := range orderRequiredFirst(missing) {
			if err := embedassets.DownloadAsset(ctx, httpClient, modelDir, a, progress, atomicfile.WithStagingDir(stage)); err != nil {
				if a.Optional && ctx.Err() == nil {
					// Optional files come last; drop their bytes from the total.
					if counter, ok := progress.(*downloadProgress); ok {
						counter.total = counter.downloaded
						counter.report(counter.downloaded, counter.total)
					}
					return result, nil
				}
				return Installation{}, err
			}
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
	bundle, older := filepath.Join(dir, "bin", embedassets.BundleTag), false
	if _, err := os.Stat(bundle); errors.Is(err, os.ErrNotExist) && (model == "" || model == TextModel) {
		cached, err := os.ReadDir(filepath.Join(dir, "bin"))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", false, false, err
		}
		for _, entry := range cached {
			candidate := filepath.Join(dir, "bin", entry.Name())
			older = older || entry.IsDir() && selfupdate.IsNewer(embedassets.BundleTag, entry.Name()) && checkBundle(candidate) == nil
			if entry.IsDir() && (checkBundle(bundle) != nil || selfupdate.IsNewer(entry.Name(), filepath.Base(bundle))) && checkBundle(candidate) == nil {
				bundle = candidate
			}
		}
	}
	return bundle, checkBundle(bundle) == nil, older, nil
}

func checkBundle(dir string) error {
	for _, name := range append(embedassets.NativeFiles(), embedassets.ExecutableName()) {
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
