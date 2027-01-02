package embedlocal

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.kenn.io/kit/daemon"
	"go.kenn.io/kit/embedlocal/embedassets"
	"go.kenn.io/kit/internal/binaryprobe"
	"go.kenn.io/kit/provenance"
	"go.kenn.io/kit/selfupdate"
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
	// RestartRequired means a compatible running kennembed server in DataDir
	// is older than the installed server executable. Stop RunningPID so the
	// newer installed build can start.
	RestartRequired bool
	// RunningPID is the PID of a compatible running kennembed server in
	// DataDir, or zero when none is found.
	RunningPID int
	// RunningBuild is the build provenance reported by the running server's
	// /api/ping endpoint, or zero when no server is running or the server
	// predates build reporting.
	RunningBuild provenance.Info
	// InstalledBuild is the build provenance of the installed server
	// executable when compared against a running server in DataDir, or zero
	// when no server is running or no complete bundle is installed.
	InstalledBuild provenance.Info
}

// Inspect checks the selected model without waiting for an installer or downloading.
// It probes local Ollama for at most 500 milliseconds when Model is empty or a
// nomic-embed-text* alias, DefaultModel is empty or Nomic, and SkipOllama is
// false. A full Nomic Hugging Face reference does not trigger the probe.
// For models other than faces, it runs the installed server offline for up
// to 10 seconds and counts the model as missing on timeout.
// When a compatible kennembed server is already running in DataDir, Inspect
// reads its /api/ping build provenance and compares it with the installed
// server's --version-json output (falling back to the bundle directory tag) to
// report whether a restart is needed.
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
	if err := inspectRunningServer(ctx, dir, bundle, ready, modelTimeout, &status); err != nil {
		return Status{}, err
	}
	if err := ctx.Err(); err != nil {
		return Status{}, err
	}
	return status, nil
}

// lastVersionWithoutPingBuild is the latest kennembed release whose /api/ping
// response omitted the build provenance field.
const lastVersionWithoutPingBuild = "v0.6.0"

func inspectRunningServer(ctx context.Context, dir, bundle string, ready bool, probeTimeout time.Duration, status *Status) error {
	// Inspect must leave missing data directories absent; daemon.Discover calls
	// RuntimeStore.List, which creates the directory when it does not exist.
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	store := daemon.RuntimeStore{Dir: dir, Prefix: Service}
	rec, _, ok, _ := daemon.Discover(ctx, store, daemon.DiscoverOptions{
		RequirePIDAlive: true,
		Probe: daemon.ProbeOptions{
			ExpectedService: Service,
			Timeout:         500 * time.Millisecond,
		},
		Accept: func(_ daemon.RuntimeRecord, info daemon.PingInfo) bool {
			return info.Version == Version
		},
	})
	if err := ctx.Err(); err != nil {
		return err
	}
	if !ok {
		return nil
	}
	runningPID, runningBuild, ok, err := probeRunningBuild(ctx, rec)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	status.RunningPID = runningPID
	status.RunningBuild = runningBuild
	if !ready {
		return nil
	}
	installedBuild, err := readInstalledBuild(ctx, bundle, min(probeTimeout, 5*time.Second))
	if err != nil {
		return err
	}
	status.InstalledBuild = installedBuild
	status.RestartRequired = buildIsNewer(installedBuild, runningBuild)
	return nil
}

func probeRunningBuild(ctx context.Context, rec daemon.RuntimeRecord) (int, provenance.Info, bool, error) {
	probeCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, rec.Endpoint().BaseURL()+daemon.DefaultPingPath, nil)
	if err != nil {
		return 0, provenance.Info{}, false, nil
	}
	client := rec.Endpoint().HTTPClient(daemon.HTTPClientOptions{
		Timeout:           500 * time.Millisecond,
		DisableKeepAlives: true,
	})
	resp, err := client.Do(req)
	if err != nil {
		return 0, provenance.Info{}, false, ctx.Err()
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, provenance.Info{}, false, nil
	}
	var ping struct {
		daemon.PingInfo
		Build provenance.Info `json:"build,omitzero"`
	}
	if err := json.UnmarshalRead(io.LimitReader(resp.Body, 64<<10), &ping); err != nil {
		return 0, provenance.Info{}, false, nil
	}
	if !ping.OK || ping.Service != Service || ping.Version != Version || ping.PID != rec.PID {
		return 0, provenance.Info{}, false, nil
	}
	return ping.PID, ping.Build, true, nil
}

func readInstalledBuild(ctx context.Context, bundle string, timeout time.Duration) (provenance.Info, error) {
	executable := filepath.Join(bundle, embedassets.ExecutableName())
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	out, err := binaryprobe.Run(probeCtx, executable, []string{"--version-json"})
	if err == nil {
		var info provenance.Info
		if json.Unmarshal(out, &info) == nil && (info.Version != "" || info.Commit != "") {
			return info, nil
		}
	}
	if err := ctx.Err(); err != nil {
		return provenance.Info{}, err
	}
	base := filepath.Base(bundle)
	if selfupdate.IsNewer(base, "v0.0.0") {
		return provenance.Info{Version: strings.TrimPrefix(base, "v")}, nil
	}
	return provenance.Info{}, nil
}

// buildIsNewer reports whether installed is strictly newer than running.
func buildIsNewer(installed, running provenance.Info) bool {
	if installed.Version != "" && running.Version != "" {
		if selfupdate.IsNewer(installed.Version, running.Version) {
			return true
		}
		if selfupdate.IsNewer(running.Version, installed.Version) {
			return false
		}
	} else if running.Version == "" && running.Commit == "" && running.SourceTime.IsZero() {
		return installed.Version != "" && selfupdate.IsNewer(installed.Version, lastVersionWithoutPingBuild)
	}
	if installed.Commit != "" && running.Commit != "" && !strings.EqualFold(installed.Commit, running.Commit) {
		if !installed.SourceTime.IsZero() && !running.SourceTime.IsZero() {
			return installed.SourceTime.After(running.SourceTime)
		}
	}
	return false
}
