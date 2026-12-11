//go:build darwin

package embedserver

import (
	"bytes"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/internal/embedassets"
)

type faceCase struct {
	file, units, input, output string
	shape                      []int64
	length                     int
}

var faceCases = []faceCase{
	{"yunet.onnx", detectorUnits, "input", "bbox_8", []int64{1, 3, 640, 640}, 6400 * 4},
	{"glintr100.onnx", recognizerUnits, "data", "1333", []int64{1, 3, 112, 112}, 512},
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

// TestNativeFacesCoreML requires the shipped runtime to run each face model
// through CoreML itself, with no CPU retry, and to agree with the CPU.
func TestNativeFacesCoreML(t *testing.T) {
	library, dir := nativeFaceDir(t)
	for _, c := range faceCases {
		t.Run(c.file, func(t *testing.T) {
			path := filepath.Join(dir, c.file)
			cpu, err := openORT(library, path)
			require.NoError(t, err)
			closeORT(t, cpu)
			accel, err := openORTWith(library, path, coreML(c.units))
			require.NoError(t, err)
			closeORT(t, accel)
			want, got := c.run(t, cpu), c.run(t, accel)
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

// Not parallel: it replaces faceFallbackLog.
func TestNativeFaceCPUFallback(t *testing.T) {
	library, dir := nativeFaceDir(t)
	var log bytes.Buffer
	faceFallbackLog = &log
	t.Cleanup(func() { faceFallbackLog = os.Stderr })
	c := faceCases[0]
	path := filepath.Join(dir, c.file)

	_, err := openORTWith(library, path, coreML("NoSuchUnits"))
	require.Error(t, err, "precondition: CoreML refuses the session")

	o, err := openFace(library, path, "NoSuchUnits")
	require.NoError(t, err)
	closeORT(t, o)
	assert.Len(t, c.run(t, o), c.length)
	assert.Equal(t, 1, bytes.Count(log.Bytes(), []byte("\n")))
	assert.Contains(t, log.String(), "running yunet.onnx on the CPU")

	_, err = openFace(library, filepath.Join(t.TempDir(), "missing.onnx"), detectorUnits)
	assert.Error(t, err)
}
