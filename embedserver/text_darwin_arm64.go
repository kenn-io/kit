//go:build darwin && arm64

package embedserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"unsafe"

	"github.com/ebitengine/purego"
)

// coreMLLengths are the static sequence lengths compiled for CoreML, in
// ascending order. CoreML runs a dynamic sequence length far slower than a
// fixed one, so each length gets its own session and an input pads to the
// shortest that holds it. The last length is the tokenizer's limit.
var coreMLLengths = []int{128, 512, 2048}

// openText runs the text model through CoreML on the GPU and Neural Engine,
// falling back to the CPU only when CoreML cannot load it.
func openText(library, model, dir string) (textRunner, error) {
	r, err := openCoreML(library, model, dir)
	if err == nil {
		return r, nil
	}
	fmt.Fprintf(os.Stderr, "CoreML is unavailable, running nomic-embed-text on the CPU: %v\n", err)
	return openORT(library, model)
}

// lengthSessions holds one static session per entry of coreMLLengths.
type lengthSessions []*ort

func openCoreML(library, model, dir string) (_ lengthSessions, err error) {
	version, err := runtimeVersion(library)
	if err != nil {
		return nil, err
	}
	source, err := os.ReadFile(model)
	if err != nil {
		return nil, err
	}
	graph, err := rewriteRotary(source, coreMLLengths[len(coreMLLengths)-1])
	if err != nil {
		return nil, err
	}
	// CoreML keys its compiled models by graph structure, not weights or
	// input shapes. Key the cache by graph content and runtime version, and
	// give each length its own directory.
	sum := sha256.Sum256(graph)
	root := filepath.Join(dir, "coreml")
	key := hex.EncodeToString(sum[:8]) + "-ort-" + version
	if err := removeStaleCaches(root, key); err != nil {
		return nil, err
	}
	var sessions lengthSessions
	defer func() {
		if err != nil {
			err = errors.Join(err, sessions.Close())
		}
	}()
	for _, length := range coreMLLengths {
		cache := filepath.Join(root, key, strconv.Itoa(length))
		if err := os.MkdirAll(cache, 0o700); err != nil {
			return nil, err
		}
		o, err := openSession(library, model, &sessionSpec{
			model:    graph,
			length:   length,
			threads:  1,
			provider: "CoreML",
			options: [][2]string{
				{"ModelFormat", "MLProgram"},
				{"MLComputeUnits", "ALL"},
				{"ModelCacheDirectory", cache},
			},
			config: [][2]string{
				// Fail instead of splitting the graph with CPU partitions.
				{"session.disable_cpu_ep_fallback", "1"},
				// Idle ORT workers otherwise spin while CoreML computes.
				{"session.intra_op.allow_spinning", "0"},
			},
		})
		if err != nil {
			return nil, fmt.Errorf("%d-token CoreML session: %w", length, err)
		}
		sessions = append(sessions, o)
	}
	return sessions, nil
}

func (s lengthSessions) infer(ctx context.Context, ids []int) ([]float32, error) {
	for _, o := range s {
		if len(ids) <= o.length {
			return o.infer(ctx, ids)
		}
	}
	return nil, fmt.Errorf("%d tokens exceed the %d-token limit", len(ids), s[len(s)-1].length)
}

func (s lengthSessions) Close() error {
	var err error
	for _, o := range s {
		err = errors.Join(err, o.Close())
	}
	return err
}

// removeStaleCaches deletes compiled models other runtimes or graphs left
// under root. Each is as large as the model.
func removeStaleCaches(root, keep string) error {
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() != keep {
			if err := os.RemoveAll(filepath.Join(root, entry.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

func runtimeVersion(library string) (_ string, err error) {
	h, err := openLibrary(library)
	if err != nil {
		return "", fmt.Errorf("load ONNX Runtime: %w", err)
	}
	defer func() { err = errors.Join(err, closeLibrary(h)) }()
	symbol, err := librarySymbol(h, "OrtGetApiBase")
	if err != nil {
		return "", err
	}
	var base func() unsafe.Pointer
	purego.RegisterFunc(&base, symbol)
	var version func() string
	purego.RegisterFunc(&version, *(*uintptr)(unsafe.Add(base(), unsafe.Sizeof(uintptr(0)))))
	return version(), nil
}
