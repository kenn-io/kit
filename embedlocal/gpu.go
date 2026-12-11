package embedlocal

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"go.kenn.io/kit/atomicfile"
	"go.kenn.io/kit/consolewindow"
	"go.kenn.io/kit/internal/embedassets"
	"go.kenn.io/kit/internal/embedgpu"
	"go.kenn.io/kit/internal/renamebusy"
	"go.kenn.io/kit/selfupdate"
)

type gpuPlan struct {
	selection embedassets.GPUSelection
	missing   []embedassets.GPUPack
	bytes     int64
	enabled   bool
}

// Native probing stays in a bounded child. In particular the installer never
// loads nvcuda, ORT, a vendor runtime, or the server's models into its process.
func planGPU(ctx context.Context, bundle string) (gpuPlan, error) {
	manifest, err := embedassets.ReadGPUPacks(bundle)
	if errors.Is(err, os.ErrNotExist) {
		return gpuPlan{}, nil
	}
	if err != nil {
		return gpuPlan{}, err
	}
	probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	command := consolewindow.CommandContext(probeCtx, filepath.Join(bundle, embedassets.ExecutableName()), "--probe-gpu")
	command.WaitDelay = time.Second
	data, err := command.Output()
	if err != nil {
		if ctx.Err() != nil {
			return gpuPlan{}, ctx.Err()
		}
		// A driver probe that cannot initialize must not prevent the base
		// runtime from trying DirectML. Preserve its reason in the selection.
		probe := embedgpu.Report{Schema: embedgpu.Schema, GOOS: runtime.GOOS, GOARCH: runtime.GOARCH, NVIDIA: embedgpu.NVIDIA{Error: fmt.Sprintf("GPU probe failed: %v", err)}}
		return planGPUReport(bundle, manifest, probe)
	}
	var probe embedgpu.Report
	if err := json.Unmarshal(data, &probe); err != nil {
		return gpuPlan{}, err
	}
	if probe.Schema != embedgpu.Schema || probe.GOOS != runtime.GOOS || probe.GOARCH != runtime.GOARCH {
		return gpuPlan{}, errors.New("GPU probe platform or schema mismatch")
	}
	return planGPUReport(bundle, manifest, probe)
}

func planGPUReport(bundle string, manifest embedassets.GPUPackManifest, probe embedgpu.Report) (gpuPlan, error) {
	// Derive choices locally rather than trusting a stale cached selection.
	choices, _ := embedgpu.SelectPacks(probe)
	plan := gpuPlan{enabled: true, selection: embedassets.GPUSelection{Schema: embedgpu.Schema, Probe: probe}}
	for _, name := range choices {
		for _, pack := range manifest.Packs {
			if pack.Name != name || pack.GOOS != runtime.GOOS || pack.GOARCH != runtime.GOARCH {
				continue
			}
			plan.selection.Packs = append(plan.selection.Packs, pack)
			missing, err := embedassets.MissingModel(embedassets.GPUPackDir(bundle, name), pack.Files, true)
			if err != nil {
				return gpuPlan{}, err
			}
			if len(missing) != 0 {
				plan.missing = append(plan.missing, pack)
				plan.bytes += pack.Asset.Size
			}
		}
	}
	return plan, nil
}

func installGPU(ctx context.Context, client *http.Client, bundle, stage string, plan gpuPlan, progress io.Writer) error {
	if !plan.enabled {
		return nil
	}
	for i, pack := range plan.missing {
		if err := embedassets.DownloadAsset(ctx, client, stage, pack.Asset, progress); err != nil {
			return fmt.Errorf("download GPU runtime %s: %w", pack.Name, err)
		}
		unpacked := filepath.Join(stage, fmt.Sprintf("gpu-%d", i))
		archive := filepath.Join(stage, pack.Asset.Name)
		var err error
		if runtime.GOOS == "windows" {
			err = selfupdate.ExtractZip(archive, unpacked)
		} else {
			err = selfupdate.ExtractTarGz(archive, unpacked)
		}
		if err != nil {
			return err
		}
		missing, err := embedassets.MissingModel(unpacked, pack.Files, true)
		if err != nil {
			return err
		}
		if len(missing) != 0 {
			return fmt.Errorf("GPU runtime %s failed file verification", pack.Name)
		}
		destination := embedassets.GPUPackDir(bundle, pack.Name)
		if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
			return err
		}
		if err := os.RemoveAll(destination); err != nil {
			return err
		}
		if err := renamebusy.Replace(unpacked, destination, renamebusy.DefaultTimeout); err != nil {
			return err
		}
	}
	data, err := json.Marshal(plan.selection)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(bundle, "packs"), 0o700); err != nil {
		return err
	}
	return atomicfile.WriteFile(filepath.Join(bundle, "packs", "selected.json"), data)
}
