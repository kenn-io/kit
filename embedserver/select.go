package embedserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"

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
	modelDir       string
	modelFile      string
	library        string
	llamaCUDALib   string
	trtrtxDir      string
	probe          embedgpu.Report
	log            io.Writer
	allowedEngines []string
	dynamicBatch   bool
	coreMLUnits    string
	text           *embedassets.TextSpec
}

type textEngineSpec struct {
	name  string
	pack  string
	match func(embedgpu.Report) bool
	open  func(context.Context, engineEnv, error) (textRuntime, error)
}

type faceEngineSpec struct {
	name  string
	pack  string
	match func(embedgpu.Report) bool
	open  func(context.Context, engineEnv) (*ort, error)
}

func defaultEngineEnv(dir, library string, probe embedgpu.Report, log io.Writer) engineEnv {
	bundleDir := filepath.Dir(library)
	env := engineEnv{
		dir:     dir,
		library: library,
		probe:   probe,
		log:     log,
	}
	if pack, ok := embedassets.GPUPackByName(packTensorRTRTX, probe.GOOS, probe.GOARCH); ok {
		if _, err := embedassets.VerifyPack(bundleDir, pack); err == nil {
			env.trtrtxDir = embedassets.GPUPackDir(bundleDir, pack.Name)
		}
	}
	if pack, ok := embedassets.GPUPackByName(packLlamaCUDA, probe.GOOS, probe.GOARCH); ok {
		if libPath, err := embedassets.VerifyPack(bundleDir, pack); err == nil {
			env.llamaCUDALib = libPath
		}
	}
	return env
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
	return r.GOOS == "linux" || (r.GOOS == "windows" && r.GOARCH == "amd64")
}

func matchCoreML(r embedgpu.Report) bool {
	return r.GOOS == "darwin"
}

func matchAlways(embedgpu.Report) bool { return true }

// Ordered text engine selection table.
var defaultTextEngines = []textEngineSpec{
	{
		name:  "tensorrt-rtx",
		pack:  packTensorRTRTX,
		match: matchTensorRTRTX,
		open: func(_ context.Context, env engineEnv, _ error) (textRuntime, error) {
			if env.trtrtxDir == "" {
				return nil, fmt.Errorf("pack %s is not installed", packTensorRTRTX)
			}
			return openORTTensorRTRTX(env.library, filepath.Join(env.modelDir, "model.onnx"), env.trtrtxDir, true, env.log)
		},
	},
	{
		name:  "llama-cuda",
		pack:  packLlamaCUDA,
		match: matchLlamaCUDA,
		open: func(_ context.Context, env engineEnv, _ error) (textRuntime, error) {
			if env.llamaCUDALib == "" {
				return nil, fmt.Errorf("pack %s is not installed", packLlamaCUDA)
			}
			return openLlamaCUDATextRuntime(env.dir, env.library, env.llamaCUDALib)
		},
	},
	{
		name:  "llama-metal",
		match: matchLlamaMetal,
		open: func(_ context.Context, env engineEnv, _ error) (textRuntime, error) {
			return openLlamaTextRuntime(env.dir, env.library)
		},
	},
	{
		name:  "llama-vulkan",
		match: matchLlamaVulkan,
		open: func(_ context.Context, env engineEnv, _ error) (textRuntime, error) {
			return openLlamaTextRuntime(env.dir, env.library)
		},
	},
	{
		name:  "cpu",
		match: matchAlways,
		open: func(_ context.Context, env engineEnv, priorErr error) (textRuntime, error) {
			return openCPUText(env.modelDir, env.library, priorErr)
		},
	},
}

// Ordered face engine selection table.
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
		pack:  packTensorRTRTX,
		match: matchTensorRTRTX,
		open: func(_ context.Context, env engineEnv) (*ort, error) {
			if env.trtrtxDir == "" {
				return nil, fmt.Errorf("pack %s is not installed", packTensorRTRTX)
			}
			return openORTTensorRTRTX(env.library, env.modelFile, env.trtrtxDir, false, env.log)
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
func selectTextEngine(ctx context.Context, env engineEnv, specs []textEngineSpec) (textRuntime, error) {
	var failures error
	for _, spec := range specs {
		if len(env.allowedEngines) > 0 && !slices.Contains(env.allowedEngines, spec.name) {
			continue
		}
		if !spec.match(env.probe) {
			continue
		}
		rt, err := spec.open(ctx, env, failures)
		if err == nil {
			if env.text != nil {
				switch o := rt.(type) {
				case *ort:
					o.dimensions, o.pooling = env.text.Dimensions, env.text.Pooling
				case *cpuText:
					o.dimensions, o.pooling = env.text.Dimensions, env.text.Pooling
				}
			}
			return rt, nil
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
