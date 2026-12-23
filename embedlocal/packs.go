package embedlocal

import (
	"context"
	"io"
	"net/http"
	"path/filepath"
	"time"

	"go.kenn.io/kit/embedlocal/embedassets"
	"go.kenn.io/kit/embedlocal/embedgpu"
)

type packPlan struct {
	result  GPUPackResult
	missing []embedassets.GPUPack
	bytes   int64
}

// probeBundleGPU runs kennembed --probe-gpu in a bounded disposable child
// process so embedlocal never loads native GPU drivers into callers.
func probeBundleGPU(ctx context.Context, bundle string) (embedgpu.Report, error) {
	probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	report, err := embedgpu.Run(probeCtx, filepath.Join(bundle, embedassets.ExecutableName()), []string{"--probe-gpu"})
	if err != nil {
		if ctx.Err() != nil {
			return embedgpu.Report{}, ctx.Err()
		}
		return embedgpu.Report{}, err
	}
	return report, nil
}

func planPacksFromList(ctx context.Context, bundle string, packs []embedassets.GPUPack) packPlan {
	var plan packPlan
	for _, pack := range packs {
		// PacksForModel selects at most one pack per workload.
		plan.result = GPUPackResult{Name: pack.Name, Status: GPUPackCached}
		installed, err := embedassets.PackInstalled(bundle, pack, true)
		if (err != nil || !installed) && !embedassets.ReusePack(ctx, bundle, pack) {
			// An unreadable or corrupt optional pack counts as unavailable so
			// it does not block reuse of a complete base installation.
			// embedassets.VerifyPack still rejects it before GPU use.
			plan.result.Status = GPUPackNeedsApproval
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
