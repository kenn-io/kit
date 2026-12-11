package embedserver

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"image"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/internal/embedassets"
	"go.kenn.io/kit/internal/embedgpu"
)

type textSlot struct {
	spec embedassets.ModelSpec
	// lock guards model and m.closed for this slot, and is held across the load
	// so Close waits for a load in progress and frees what it produced.
	// It is a one-slot channel so tests can observe cancellation while waiting.
	lock  chan struct{}
	model *model
}

type faceSlot struct {
	spec  embedassets.ModelSpec
	lock  chan struct{}
	model *faceModel
}

// models owns per-model lazy state keyed by canonical catalog model name.
// Faces run behind the handler's shared inference gate; text runs in batches
// loading each model once under its slot lock.
type models struct {
	dir, library string
	env          engineEnv
	// log receives one line naming the device that runs each loaded model.
	log       io.Writer
	closed    bool
	textSlots map[string]*textSlot
	faceSlots map[string]*faceSlot
	// cpuRun prevents CPU text models from each consuming the full thread budget.
	cpuRun chan struct{}
	// openText loads a text model; tests replace it.
	openText func(dir, library string, spec embedassets.ModelSpec) (*model, error)
	// textLoad serializes placement and priority decisions across model loads.
	textLoad                   chan struct{}
	gpuTextLoaded, nomicLoaded bool
	llamaGPUAvailable          func(string) bool
	// onCPUText lowers priority when CPU inference will not compete with a GPU model.
	onCPUText     func()
	onCPUTextOnce sync.Once
}

var errModelsClosed = errors.New("embedding models are closed")

func loadModels(ctx context.Context, dir, library string) (engine, error) {
	return openModelsContext(ctx, dir, library, io.Discard)
}

func openModels(dir, library string, log io.Writer) (*models, error) {
	// Compatibility entry point for callers without a context.
	return openModelsContext(context.Background(), dir, library, log)
}

func openModelsContext(ctx context.Context, dir, library string, log io.Writer) (*models, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	path, err := filepath.Abs(library)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	probe, err := probeHostGPU(ctx, path)
	if err != nil {
		return nil, err
	}
	return openModelsWithProbe(ctx, dir, path, probe, log)
}

func openModelsWithProbe(ctx context.Context, dir, library string, probe embedgpu.Report, log io.Writer) (*models, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if log == nil {
		log = io.Discard
	}
	path, err := filepath.Abs(library)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	env := defaultEngineEnv(dir, path, probe, log)
	m := &models{
		dir:               dir,
		library:           path,
		env:               env,
		log:               log,
		textSlots:         make(map[string]*textSlot),
		faceSlots:         make(map[string]*faceSlot),
		cpuRun:            make(chan struct{}, 1),
		textLoad:          make(chan struct{}, 1),
		llamaGPUAvailable: llamaGPUAvailable,
	}
	for _, spec := range embedassets.Catalog() {
		switch spec.Kind {
		case embedassets.ModelKindText:
			m.textSlots[spec.Name] = &textSlot{spec: spec, lock: make(chan struct{}, 1)}
		case embedassets.ModelKindFace:
			m.faceSlots[spec.Name] = &faceSlot{spec: spec, lock: make(chan struct{}, 1)}
		}
	}
	m.openText = func(d, lib string, spec embedassets.ModelSpec) (*model, error) {
		e := m.env
		e.dir, e.library = d, lib
		// Model load outlives any single request; textModelFor checks ctx before and after.
		return openTextModelWithEnv(context.Background(), e, spec)
	}
	return m, nil
}

func (m *models) textModel(ctx context.Context) (*model, error) {
	return m.textModelFor(ctx, embedassets.TextModel)
}

func (m *models) textModelFor(ctx context.Context, name string) (*model, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	spec, ok := embedassets.LookupModel(name)
	if !ok || spec.Kind != embedassets.ModelKindText {
		return nil, fmt.Errorf("unknown text model %q", name)
	}
	slot := m.textSlots[spec.Name]
	if slot == nil {
		return nil, fmt.Errorf("unknown text model %q", name)
	}
	select {
	case slot.lock <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-slot.lock }()
	if m.closed {
		return nil, errModelsClosed
	}
	if slot.model == nil {
		select {
		case m.textLoad <- struct{}{}:
			defer func() { <-m.textLoad }()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		loaded, err := m.openText(m.dir, m.library, spec)
		if err != nil {
			return nil, &modelLoadError{err}
		}
		_, _ = fmt.Fprintln(m.log, spec.Name+" runs on "+loaded.runtime.placement())
		slot.model = loaded
		if !loaded.cpu {
			m.gpuTextLoaded = true
		}
		if spec.Name == embedassets.TextModel {
			m.nomicLoaded = true
		}
		if loaded.cpu && m.onCPUText != nil && !m.gpuTextLoaded && (m.nomicLoaded || !m.nomicGPUAvailable()) {
			m.onCPUTextOnce.Do(m.onCPUText)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return slot.model, nil
}

// nomicGPUAvailable checks the engines Nomic can actually select before an
// Arctic-first load lowers process priority, which cannot be restored later.
func (m *models) nomicGPUAvailable() bool {
	spec, ok := embedassets.LookupModel(embedassets.TextModel)
	if !ok {
		return false
	}
	for _, engine := range defaultTextEngines {
		if !slices.Contains(spec.Engines, engine.name) || !engine.match(m.env.probe) {
			continue
		}
		switch engine.name {
		case "tensorrt-rtx":
			if m.env.trtrtxDir != "" {
				return true
			}
		case "cuda":
			if m.env.cudaLibrary != "" {
				return true
			}
		case "llama-metal", "llama-vulkan":
			if m.llamaGPUAvailable(filepath.Dir(m.library)) {
				return true
			}
		}
	}
	return false
}

func (m *models) embed(ctx context.Context, text string) ([]float32, int, error) {
	t, err := m.textModel(ctx)
	if err != nil {
		return nil, 0, err
	}
	return t.embed(ctx, text)
}

func (m *models) tokenize(ctx context.Context, name, text string) ([]int, error) {
	t, err := m.textModelFor(ctx, name)
	if err != nil {
		return nil, err
	}
	return t.tokenizer.encode(text), nil
}

func (m *models) embedBatch(ctx context.Context, name string, ids [][]int) ([][]float32, error) {
	t, err := m.textModelFor(ctx, name)
	if err != nil {
		return nil, err
	}
	if t.cpu {
		select {
		case m.cpuRun <- struct{}{}:
			defer func() { <-m.cpuRun }()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return t.inferBatch(ctx, ids)
}

func (m *models) batchTokens(name string) int {
	slot := m.textSlots[name]
	if slot == nil {
		return 0
	}
	slot.lock <- struct{}{}
	defer func() { <-slot.lock }()
	if slot.model == nil {
		return 0
	}
	return slot.model.batchTokens()
}

func (m *models) batchItemsHint() int {
	return m.batchItemsHintFor(embedassets.TextModel)
}

func (m *models) batchItemsHintFor(name string) int {
	slot := m.textSlots[name]
	if slot == nil {
		return 0
	}
	slot.lock <- struct{}{}
	defer func() { <-slot.lock }()
	if slot.model == nil {
		return 0
	}
	return slot.model.batchItemsHint()
}

func (m *models) face(ctx context.Context) (*faceModel, error) {
	return m.faceModelFor(ctx, embedassets.FaceModel)
}

func (m *models) faceModelFor(ctx context.Context, name string) (*faceModel, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	spec, ok := embedassets.LookupModel(name)
	if !ok || spec.Kind != embedassets.ModelKindFace || spec.Face == nil {
		return nil, fmt.Errorf("unknown face model %q", name)
	}
	slot := m.faceSlots[spec.Name]
	if slot == nil {
		return nil, fmt.Errorf("unknown face model %q", name)
	}
	select {
	case slot.lock <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-slot.lock }()
	if m.closed {
		return nil, errModelsClosed
	}
	if slot.model == nil {
		dir, err := embedassets.InstalledModel(m.dir, spec.Name)
		if err != nil {
			return nil, &modelLoadError{err}
		}
		detEnv := m.env
		detEnv.modelFile = filepath.Join(dir, spec.Face.Detector.File)
		detEnv.dynamicBatch = spec.Face.Detector.DynamicBatch
		detEnv.allowedEngines = spec.Engines
		detector, err := openFaceRuntime(ctx, detEnv)
		if err != nil {
			return nil, &modelLoadError{err}
		}
		recEnv := m.env
		recEnv.modelFile = filepath.Join(dir, spec.Face.Recognizer.File)
		recEnv.dynamicBatch = spec.Face.Recognizer.DynamicBatch
		recEnv.allowedEngines = spec.Engines
		recognizer, err := openFaceRuntime(ctx, recEnv)
		if err != nil {
			return nil, &modelLoadError{errors.Join(err, detector.Close())}
		}
		slot.model = &faceModel{detector: detector, recognizer: recognizer}
	}
	return slot.model, ctx.Err()
}

func (m *models) Close() error {
	textSlots := make([]*textSlot, 0, len(m.textSlots))
	for _, slot := range m.textSlots {
		if slot != nil {
			textSlots = append(textSlots, slot)
		}
	}
	slices.SortFunc(textSlots, func(a, b *textSlot) int { return cmp.Compare(a.spec.Name, b.spec.Name) })
	faceSlots := make([]*faceSlot, 0, len(m.faceSlots))
	for _, slot := range m.faceSlots {
		if slot != nil {
			faceSlots = append(faceSlots, slot)
		}
	}
	slices.SortFunc(faceSlots, func(a, b *faceSlot) int { return cmp.Compare(a.spec.Name, b.spec.Name) })

	for _, slot := range textSlots {
		slot.lock <- struct{}{}
	}
	for _, slot := range faceSlots {
		slot.lock <- struct{}{}
	}
	m.closed = true
	var loadedText []*model
	for _, slot := range textSlots {
		if slot.model != nil {
			loadedText = append(loadedText, slot.model)
			slot.model = nil
		}
		<-slot.lock
	}
	var loadedFace []*faceModel
	for _, slot := range faceSlots {
		if slot.model != nil {
			loadedFace = append(loadedFace, slot.model)
			slot.model = nil
		}
		<-slot.lock
	}
	var err error
	for _, t := range loadedText {
		err = errors.Join(err, t.Close())
	}
	for _, f := range loadedFace {
		err = errors.Join(err, f.detector.Close(), f.recognizer.Close())
	}
	return err
}

func (m *models) embedFace(ctx context.Context, preview image.Image, box embedclient.FaceBox) ([]float32, error) {
	face, err := m.face(ctx)
	if err != nil {
		return nil, err
	}
	return face.embed(ctx, preview, box)
}

// modelLoadError requires an installation or runtime repair before retrying.
type modelLoadError struct{ error }

func (e *modelLoadError) Unwrap() error { return e.error }
