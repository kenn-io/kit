package embedserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"go.kenn.io/kit/internal/embedassets"
	"go.kenn.io/kit/internal/embedgpu"
)

const (
	// CoreML compute units for face models. YuNet runs fastest on ALL
	// (including Neural Engine); AuraFace has an unbounded batch dimension
	// that the Neural Engine rejects, so it uses CPUAndGPU.
	coreMLDetectorUnits   = "ALL"
	coreMLRecognizerUnits = "CPUAndGPU"

	packTensorRTRTX = embedassets.PackTensorRTRTX
	packLlamaCUDA   = embedassets.PackLlamaCUDA
)

// engineEnv carries host hardware facts, installed paths, and logging into the
// data-driven engine selection tables.
type engineEnv struct {
	dir            string
	modelName      string
	modelFile      string
	library        string
	packLibrary    func(string) (string, error)
	batchCap       int
	offline        bool
	resolveHF      hfResolver
	probe          embedgpu.Report
	log            io.Writer
	allowedEngines []string
	dynamicBatch   bool
	coreMLUnits    string
}

type textEngineSpec struct {
	name  string
	match func(embedgpu.Report) bool
	open  func(context.Context, engineEnv, error) (textRuntime, error)
}

type faceEngineSpec struct {
	name  string
	match func(embedgpu.Report) bool
	open  func(context.Context, engineEnv) (*ort, error)
}

func defaultEngineEnv(dir, library string, probe embedgpu.Report, log io.Writer) engineEnv {
	bundleDir := filepath.Dir(library)
	// A second app can install a pack while this server is running. Verify
	// on first use and share only successes across model loads. Verification
	// hashes every library, including the large CUDA and TensorRT binaries.
	var mu sync.Mutex
	verified := make(map[string]string)
	return engineEnv{
		dir: dir, library: library, probe: probe, log: log,
		packLibrary: func(name string) (string, error) {
			mu.Lock()
			defer mu.Unlock()
			if path := verified[name]; path != "" {
				return path, nil
			}
			pack, ok := embedassets.GPUPackByName(name, probe.GOOS, probe.GOARCH)
			if !ok {
				return "", fmt.Errorf("no pack %s for %s/%s", name, probe.GOOS, probe.GOARCH)
			}
			path, err := embedassets.VerifyPack(bundleDir, pack)
			if err != nil {
				return "", fmt.Errorf("verify %s: %w", name, err)
			}
			verified[name] = path
			return path, nil
		},
	}
}

// Hardware matchers driven strictly by factual embedgpu.Report fields.

func matchTensorRTRTX(r embedgpu.Report) bool {
	return embedassets.SupportsTensorRTRTX(r)
}

func matchLlamaCUDA(r embedgpu.Report) bool {
	return embedassets.SupportsLlamaCUDA(r)
}

func matchLlamaMetal(r embedgpu.Report) bool {
	return r.GOOS == "darwin" && r.GOARCH == "arm64"
}

func matchLlamaVulkan(r embedgpu.Report) bool {
	if r.NVIDIA.WSL {
		return false
	}
	return r.GOOS == "linux" || r.GOOS == "windows"
}

func matchCoreML(r embedgpu.Report) bool {
	return r.GOOS == "darwin"
}

func matchAlways(embedgpu.Report) bool { return true }

// Ordered text engine selection table. All text inference runs on llama.cpp:
// CUDA on all eligible NVIDIA GPUs (RTX included), Metal on Apple silicon,
// Vulkan on bare-metal Linux/Windows (AMD, Intel, or CUDA fallback), and
// ggml-cpu as the last resort everywhere.
var defaultTextEngines = []textEngineSpec{
	{
		name:  "llama-cuda",
		match: matchLlamaCUDA,
		open: func(_ context.Context, env engineEnv, _ error) (textRuntime, error) {
			library, err := env.packLibrary(packLlamaCUDA)
			if err != nil {
				return nil, err
			}
			return openLlamaCUDATextRuntime(env.modelFile, env.library, library, env.batchCap)
		},
	},
	{
		name:  "llama-metal",
		match: matchLlamaMetal,
		open: func(_ context.Context, env engineEnv, _ error) (textRuntime, error) {
			return openLlamaTextRuntime(env.modelFile, env.library, env.batchCap)
		},
	},
	{
		name:  "llama-vulkan",
		match: matchLlamaVulkan,
		open: func(_ context.Context, env engineEnv, _ error) (textRuntime, error) {
			return openLlamaTextRuntime(env.modelFile, env.library, env.batchCap)
		},
	},
	{
		name:  "cpu",
		match: matchAlways,
		open: func(_ context.Context, env engineEnv, priorErr error) (textRuntime, error) {
			return openLlamaCPUTextRuntime(env.modelFile, env.library, priorErr)
		},
	},
}

// Ordered face engine selection table. ONNX Runtime runs faces only.
var defaultFaceEngines = []faceEngineSpec{
	{
		name:  "coreml",
		match: matchCoreML,
		open: func(_ context.Context, env engineEnv) (*ort, error) {
			units := env.coreMLUnits
			if units == "" {
				units = coreMLDetectorUnits
				if env.dynamicBatch {
					units = coreMLRecognizerUnits
				}
			}
			return openORTWith(env.library, env.modelFile, coreML(units))
		},
	},
	{
		name:  "tensorrt-rtx",
		match: matchTensorRTRTX,
		open: func(_ context.Context, env engineEnv) (*ort, error) {
			library, err := env.packLibrary(packTensorRTRTX)
			if err != nil {
				return nil, err
			}
			return openORTTensorRTRTX(env.library, env.modelFile, filepath.Dir(library), env.log)
		},
	},
	{
		name:  "cpu",
		match: matchAlways,
		open: func(_ context.Context, env engineEnv) (*ort, error) {
			return openORT(env.library, env.modelFile)
		},
	},
}

func coreML(units string) *provider {
	return &provider{name: "CoreML", options: [][2]string{
		{"ModelFormat", "MLProgram"},
		{"MLComputeUnits", units},
	}}
}

// selectTextEngine walks specs in order, trying each engine matching env.probe
// until one opens, passing joined prior failures into the CPU fallback.
// Model-level rejections (such as errNotEmbeddingModel) stop immediately
// instead of retrying the same incompatible GGUF on fallback engines.
func selectTextEngine(ctx context.Context, env engineEnv, specs []textEngineSpec) (textRuntime, error) {
	var failures error
	for _, spec := range specs {
		if len(env.allowedEngines) > 0 && !slices.Contains(env.allowedEngines, spec.name) {
			continue
		}
		if !spec.match(env.probe) {
			continue
		}
		// Each attempt loads the model natively, so a canceled caller must
		// not start the next fallback.
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		rt, err := spec.open(ctx, env, failures)
		if err == nil {
			return rt, nil
		}
		if errors.Is(err, errNotEmbeddingModel) {
			return nil, err
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		failures = errors.Join(failures, err)
	}
	if failures == nil {
		return nil, errors.New("no text engine matched this host")
	}
	return nil, failures
}

// selectFaceEngine walks specs in order, trying each engine matching env.probe
// until one opens. Falling back to CPU after an accelerated engine failed logs
// one single-line explanation.
func selectFaceEngine(ctx context.Context, env engineEnv, specs []faceEngineSpec) (*ort, error) {
	var failures error
	var failedName string
	for _, spec := range specs {
		if len(env.allowedEngines) > 0 && !slices.Contains(env.allowedEngines, spec.name) {
			continue
		}
		if !spec.match(env.probe) {
			continue
		}
		o, err := spec.open(ctx, env)
		if err == nil {
			if spec.name == "cpu" && failures != nil && env.log != nil {
				reason := strings.Join(strings.Fields(failures.Error()), " ")
				label := failedName
				if label == "coreml" {
					label = "CoreML"
				}
				_, _ = fmt.Fprintf(env.log, "%s is unavailable, running %s on the CPU: %s\n", label, filepath.Base(env.modelFile), reason)
			}
			return o, nil
		}
		if failedName == "" {
			failedName = spec.name
		}
		failures = errors.Join(failures, err)
	}
	if failures == nil {
		return nil, errors.New("no face engine matched this host")
	}
	return nil, failures
}

func openTextRuntime(ctx context.Context, env engineEnv) (textRuntime, error) {
	return selectTextEngine(ctx, env, defaultTextEngines)
}

func openFaceRuntime(ctx context.Context, env engineEnv) (*ort, error) {
	return selectFaceEngine(ctx, env, defaultFaceEngines)
}
