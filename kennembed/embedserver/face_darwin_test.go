//go:build darwin

package embedserver

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/internal/embedassets"
	"go.kenn.io/kit/kennembed/internal/gpuprobe"
)

type faceCase struct {
	file, units, input, output string
	shape                      []int64
	length                     int
}

var faceCases = []faceCase{
	{"yunet.onnx", coreMLDetectorUnits, "input", "bbox_8", []int64{1, 3, 640, 640}, 6400 * 4},
	{"glintr100.onnx", coreMLRecognizerUnits, "data", "1333", []int64{1, 3, 112, 112}, 512},
}

func nativeFaceDir(t *testing.T) (library, dir string) {
	t.Helper()
	dir, library = os.Getenv("KIT_EMBED_TEST_DIR"), os.Getenv("KIT_EMBED_TEST_LIBRARY")
	if dir == "" || library == "" {
		t.Skip("native face fixture is unset")
	}
	installed, err := embedassets.InstalledModel(dir, embedassets.FaceModel)
	require.NoError(t, err)
	return library, installed
}

func (c faceCase) pixels() []float32 {
	rng := rand.New(rand.NewPCG(1, 2))
	pixels := make([]float32, c.shape[1]*c.shape[2]*c.shape[3])
	for i := range pixels {
		pixels[i] = float32(rng.Float64()*2 - 1)
	}
	return pixels
}

func (c faceCase) run(t *testing.T, o *ort) []float32 {
	t.Helper()
	out, err := o.inferFloat(t.Context(), c.input, c.shape, c.pixels(), []string{c.output}, []int{c.length})
	require.NoError(t, err)
	return out[0]
}

func closeORT(t *testing.T, o *ort) {
	t.Helper()
	t.Cleanup(func() { require.NoError(t, o.Close()) })
}

// stopProfiling writes the profile of a session opened with provider.profile
// and returns the file's path.
func (o *ort) stopProfiling() (string, error) {
	var name *byte
	if err := o.rt.check(o.rt.endProfiling(o.session, o.rt.allocator, &name)); err != nil {
		return "", err
	}
	if name == nil {
		return "", errors.New("ONNX Runtime returned no profile file")
	}
	path := cString(name)
	return path, o.rt.check(o.rt.allocatorFree(o.rt.allocator, unsafe.Pointer(name)))
}

// TestNativeFacesCoreML requires the shipped runtime to run each face model
// through CoreML itself, with no CPU retry, and to agree with the CPU. The
// session profile shows which provider ran each node, since a session whose
// nodes CoreML all rejected would still agree with the CPU.
func TestNativeFacesCoreML(t *testing.T) {
	library, dir := nativeFaceDir(t)
	for _, c := range faceCases {
		t.Run(c.file, func(t *testing.T) {
			path := filepath.Join(dir, c.file)
			cpu, err := openORT(library, path)
			require.NoError(t, err)
			closeORT(t, cpu)
			accel := coreML(c.units)
			accel.profile = filepath.Join(t.TempDir(), "profile")
			o, err := openORTWith(library, path, accel)
			require.NoError(t, err)
			closeORT(t, o)
			want, got := c.run(t, cpu), c.run(t, o)
			profile, err := o.stopProfiling()
			require.NoError(t, err)
			nodes := providerNodes(t, profile)
			assert.Positive(t, nodes["CoreMLExecutionProvider"], "nodes per provider: %v", nodes)
			// AuraFace leaves two small nodes to the CPU.
			assert.LessOrEqual(t, nodes["CPUExecutionProvider"], 2, "nodes per provider: %v", nodes)
			var dot, left, right float64
			for i := range want {
				dot += float64(want[i]) * float64(got[i])
				left += float64(want[i]) * float64(want[i])
				right += float64(got[i]) * float64(got[i])
			}
			assert.GreaterOrEqual(t, dot/math.Sqrt(left*right), 0.9999)
		})
	}
}

// providerNodes counts the distinct graph nodes each execution provider ran,
// from an ONNX Runtime profile.
func providerNodes(t *testing.T, profile string) map[string]int {
	t.Helper()
	data, err := os.ReadFile(profile)
	require.NoError(t, err)
	var events []struct {
		Category string `json:"cat"`
		Name     string `json:"name"`
		Args     struct {
			Provider string `json:"provider"`
		} `json:"args"`
	}
	require.NoError(t, json.Unmarshal(data, &events))
	seen := map[string]map[string]bool{}
	for _, e := range events {
		if e.Category != "Node" || e.Args.Provider == "" {
			continue
		}
		if seen[e.Args.Provider] == nil {
			seen[e.Args.Provider] = map[string]bool{}
		}
		seen[e.Args.Provider][strings.TrimSuffix(strings.TrimSuffix(e.Name, "_kernel_time"), "_fence_before")] = true
	}
	counts := map[string]int{}
	for provider, nodes := range seen {
		counts[provider] = len(nodes)
	}
	return counts
}

func TestNativeFaceCPUFallback(t *testing.T) {
	library, dir := nativeFaceDir(t)
	var log bytes.Buffer
	c := faceCases[0]
	path := filepath.Join(dir, c.file)

	_, err := openORTWith(library, path, coreML("NoSuchUnits"))
	require.Error(t, err, "precondition: CoreML refuses the session")

	env := engineEnv{
		library:     library,
		modelFile:   path,
		probe:       gpuprobe.Probe(t.Context()),
		log:         &log,
		coreMLUnits: "NoSuchUnits",
	}
	o, err := openFaceRuntime(t.Context(), env)
	require.NoError(t, err)
	closeORT(t, o)
	assert.Len(t, c.run(t, o), c.length)
	assert.Equal(t, 1, bytes.Count(log.Bytes(), []byte("\n")))
	assert.Contains(t, log.String(), "running yunet.onnx on the CPU")

	env.modelFile = filepath.Join(t.TempDir(), "missing.onnx")
	env.coreMLUnits = coreMLDetectorUnits
	_, err = openFaceRuntime(t.Context(), env)
	require.Error(t, err)
	assert.Equal(t, 1, bytes.Count(log.Bytes(), []byte("\n")), "failed CPU load must not log a fallback notice")
}
