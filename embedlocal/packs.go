package embedlocal

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"runtime"
	"time"

	"go.kenn.io/kit/consolewindow"
	"go.kenn.io/kit/internal/embedassets"
	"go.kenn.io/kit/internal/embedgpu"
)

type packPlan struct {
	missing []embedassets.GPUPack
	bytes   int64
}

// probeBundleGPU runs kennembed --probe-gpu in a bounded disposable child
// process so embedlocal never loads native GPU drivers into callers.
func probeBundleGPU(ctx context.Context, bundle string) (embedgpu.Report, error) {
	probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := consolewindow.CommandContext(probeCtx, filepath.Join(bundle, embedassets.ExecutableName()), "--probe-gpu")
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return embedgpu.Report{}, ctx.Err()
		}
		return embedgpu.Report{}, err
	}
	var report embedgpu.Report
	if err := json.Unmarshal(out, &report); err != nil {
		return embedgpu.Report{}, err
	}
	if report.Schema != embedgpu.Schema || report.GOOS != runtime.GOOS || report.GOARCH != runtime.GOARCH {
		return embedgpu.Report{}, errors.New("GPU probe platform or schema mismatch")
	}
	return report, nil
}

func planPacksFromList(bundle string, packs []embedassets.GPUPack) packPlan {
	var plan packPlan
	for _, pack := range packs {
		installed, err := embedassets.PackInstalled(bundle, pack, true)
		if err != nil || !installed {
			// An unreadable or corrupt optional pack counts as unavailable so
			// it does not block reuse of a complete base installation.
			// embedassets.VerifyPack still rejects it before GPU use.
			plan.missing = append(plan.missing, pack)
			plan.bytes += pack.TotalSize()
		}
	}
	return plan
}

func installPacks(ctx context.Context, client *http.Client, bundle, stage string, plan packPlan, progress io.Writer) error {
	for _, pack := range plan.missing {
		if err := embedassets.DownloadAndExtractPack(ctx, client, bundle, stage, pack, progress); err != nil {
			return err
		}
	}
	return nil
}

func installPacksFromDir(ctx context.Context, sourceDir, bundle, stage string, plan packPlan, progress io.Writer) error {
	for _, pack := range plan.missing {
		if err := embedassets.ExtractPackFromDir(ctx, sourceDir, bundle, stage, pack, progress); err != nil {
			return err
		}
	}
	return nil
}
