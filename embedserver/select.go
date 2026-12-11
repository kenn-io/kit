package embedserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"go.kenn.io/kit/internal/embedgpu"
)

const (
	// CoreML compute units for face models. YuNet runs fastest on ALL
	// (including Neural Engine); AuraFace has an unbounded batch dimension
	// that the Neural Engine rejects, so it uses CPUAndGPU.
	coreMLDetectorUnits   = "ALL"
	coreMLRecognizerUnits = "CPUAndGPU"

	packTensorRTRTX = "nvidia-trtrtx"
	packCUDA13      = "nvidia-cuda13"
)

// engineEnv carries host hardware facts, installed paths, and logging into the
// data-driven engine selection tables.
type engineEnv struct {
	dir          string
	modelDir     string
	modelFile    string
	library      string
	cudaLibrary  string
	trtrtxDir    string
	probe        embedgpu.Report
	log          io.Writer
	dynamicBatch bool
	coreMLUnits  string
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
	if trtDir := filepath.Join(bundleDir, "packs", packTensorRTRTX); dirExists(trtDir) {
		env.trtrtxDir = trtDir
	}
	if cudaLib := findCUDALibrary(filepath.Join(bundleDir, "packs", packCUDA13)); cudaLib != "" {
		env.cudaLibrary = cudaLib
	}
	return env
}

// prepareProcessRuntime preloads conda-forge's GCC 15 libstdc++ (Linux) or sets
// the pack DLL search path (Windows) before any engine opens, when a verified
// CUDA 13.4 pack is present and eligible on this host.
func prepareProcessRuntime(env engineEnv) {
	if env.cudaLibrary != "" && matchCUDA(env.probe) {
		_ = prepareLibraryDir(filepath.Dir(env.cudaLibrary))
	}
}

func dirExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func findCUDALibrary(packDir string) string {
	var candidates []string
	switch runtime.GOOS {
	case "windows":
		candidates = []string{"onnxruntime.dll"}
	case "linux":
		candidates = []string{"libonnxruntime.so.1.32.0", "libonnxruntime.so"}
	default:
		return ""
	}
	for _, name := range candidates {
		path := filepath.Join(packDir, name)
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
			return path
		}
	}
	return ""
}

// Hardware matchers driven strictly by factual embedgpu.Report fields.

func nvidiaDriverReady(r embedgpu.Report) bool {
	if r.NVIDIA.CUDADriver < 13000 {
		return false
	}
	if r.NVIDIA.Driver != "" && embedgpu.CompareVersion(r.NVIDIA.Driver, "580") < 0 {
		return false
	}
	return true
}

func supportsNVIDIAPacks(r embedgpu.Report) bool {
	return (r.GOOS == "windows" && r.GOARCH == "amd64") ||
		(r.GOOS == "linux" && (r.GOARCH == "amd64" || r.GOARCH == "arm64"))
}

// matchTensorRTRTX matches NVIDIA CC 8.6, 8.9, and 12.0+ cards on bare-metal
// Windows x64 and Linux x64/arm64 with a CUDA 13 (driver 580+) driver.
func matchTensorRTRTX(r embedgpu.Report) bool {
	if !supportsNVIDIAPacks(r) || r.NVIDIA.WSL || !nvidiaDriverReady(r) {
		return false
	}
	for _, dev := range r.NVIDIA.Devices {
		if dev.TCC {
			continue
		}
		cc, ok := embedgpu.Capability(dev.CC)
		if ok && (cc == 86 || cc == 89 || cc >= 120) {
			return true
		}
	}
	return false
}

// matchCUDA matches NVIDIA CC 7.5+ cards (Turing through Blackwell/Grace) on
// Windows x64 and Linux x64/arm64, including WSL2, with a CUDA 13 driver.
func matchCUDA(r embedgpu.Report) bool {
	_, ok := cudaDeviceIndex(r)
	return ok
}

func cudaDeviceIndex(r embedgpu.Report) (int, bool) {
	if !supportsNVIDIAPacks(r) || !nvidiaDriverReady(r) {
		return 0, false
	}
	for _, dev := range r.NVIDIA.Devices {
		cc, ok := embedgpu.Capability(dev.CC)
		if ok && cc >= 75 {
			return dev.Index, true
		}
	}
	return 0, false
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
		name:  "cuda",
		pack:  packCUDA13,
		match: matchCUDA,
		open: func(_ context.Context, env engineEnv, _ error) (textRuntime, error) {
			if env.cudaLibrary == "" {
				return nil, fmt.Errorf("pack %s is not installed", packCUDA13)
			}
			devIndex, ok := cudaDeviceIndex(env.probe)
			if !ok {
				return nil, errors.New("no compatible CUDA device")
			}
			return openORTCUDA(env.cudaLibrary, filepath.Join(env.modelDir, "model.onnx"), devIndex, defaultCUDAMemLimit, true, env.log)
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
		name:  "cuda",
		pack:  packCUDA13,
		match: matchCUDA,
		open: func(_ context.Context, env engineEnv) (*ort, error) {
			if env.cudaLibrary == "" {
				return nil, fmt.Errorf("pack %s is not installed", packCUDA13)
			}
			devIndex, ok := cudaDeviceIndex(env.probe)
			if !ok {
				return nil, errors.New("no compatible CUDA device")
			}
			return openORTCUDA(env.cudaLibrary, env.modelFile, devIndex, defaultCUDAMemLimit, false, env.log)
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
		if !spec.match(env.probe) {
			continue
		}
		rt, err := spec.open(ctx, env, failures)
		if err == nil {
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
