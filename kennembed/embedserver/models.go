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
	"strings"
	"sync"

	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/internal/embedassets"
	"go.kenn.io/kit/internal/embedgpu"
)

type textSlot struct {
	key string
	// slotsMu protects users and lastUse. Requests pin the slot through
	// response generation, including any wait for a shared load.
	users   int
	lastUse uint64
	// lock guards model and m.closed for this slot, and is held across the load
	// so Close waits for a load in progress and frees what it produced.
	// It is a one-slot channel so tests can observe cancellation while waiting.
	lock   chan struct{}
	model  *model
	vision *ort // non-nil only for a bound model pair
}

type faceSlot struct {
	spec  embedassets.ModelSpec
	lock  chan struct{}
	model *faceModel
}

// models owns per-model lazy state. Text models are keyed dynamically by
// canonical reference and share the server’s residency budget;
// face models are keyed by pinned catalog name.
type models struct {
	dir, library string
	// defaultModel is the canonical model a request with no model name gets.
	defaultModel string
	env          engineEnv
	// log receives one line naming the device that runs each loaded model.
	log       io.Writer
	slotsMu   sync.Mutex
	closed    bool
	textSlots map[string]*textSlot
	faceSlots map[string]*faceSlot
	// openText loads a named text model; tests replace it.
	openText func(ctx context.Context, dir, library, name string) (*model, error)
	// onCPUText runs once when a text model loads on the CPU rather than a GPU.
	onCPUText     func()
	onCPUTextOnce sync.Once
	// cpuSlot lets one CPU inference run at a time across all CPU text
	// models and face inference, so the cpu-cores budget holds when several
	// models run on the CPU. The handler uses it as its face gate.
	cpuSlot          chan struct{}
	gpu, loads       slots
	maxResident      int
	clock, evictions uint64
}

var errModelsClosed = errors.New("embedding models are closed")

func loadModels(ctx context.Context, dir, library string) (engine, error) {
	return openModelsContext(ctx, dir, library, "", io.Discard)
}

func openModels(dir, library string, log io.Writer) (*models, error) {
	// Compatibility entry point for callers without a context.
	return openModelsContext(context.Background(), dir, library, "", log)
}

func openModelsContext(ctx context.Context, dir, library, defaultModel string, log io.Writer) (*models, error) {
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
	return openModelsWithProbe(ctx, dir, path, defaultModel, probe, log)
}

func openModelsWithProbe(ctx context.Context, dir, library, defaultModel string, probe embedgpu.Report, log io.Writer) (*models, error) {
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
	defaultModel, err = embedassets.CanonicalTextModel(defaultModel)
	if err != nil {
		return nil, fmt.Errorf("default model: %w", err)
	}
	env := defaultEngineEnv(dir, path, probe, log)
	m := &models{
		dir:          dir,
		library:      path,
		defaultModel: defaultModel,
		env:          env,
		log:          log,
		textSlots:    make(map[string]*textSlot),
		cpuSlot:      make(chan struct{}, 1),
		faceSlots:    make(map[string]*faceSlot),
	}
	for _, spec := range embedassets.Catalog() {
		if spec.Kind == embedassets.ModelKindFace {
			m.faceSlots[spec.Name] = &faceSlot{spec: spec, lock: make(chan struct{}, 1)}
		}
	}
	m.openText = func(loadCtx context.Context, d, lib, name string) (*model, error) {
		e := m.env
		e.dir, e.library, e.modelName = d, lib, name
		return openTextModelWithEnv(loadCtx, e)
	}
	return m, nil
}

func canonicalTextSlotKey(name string) string {
	if key, err := embedassets.CanonicalTextModel(name); err == nil {
		return key
	}
	return strings.TrimSpace(name)
}

// getOrCreateTextSlot pins a canonical model for one HTTP request. Local
// callers outside Serve retain their original lifetime (until Local.Close).
func (m *models) getOrCreateTextSlot(ctx context.Context, key string) (*textSlot, error) {
	r, _ := ctx.Value(reservationKey{}).(*reservation)
	m.slotsMu.Lock()
	if m.closed {
		m.slotsMu.Unlock()
		return nil, errModelsClosed
	}
	slot := m.textSlots[key]
	var victim *textSlot
	if slot == nil {
		if r != nil && m.maxResident > 0 && len(m.textSlots) >= m.maxResident {
			for _, candidate := range m.textSlots {
				if candidate.users == 0 && (victim == nil || candidate.lastUse < victim.lastUse) {
					victim = candidate
				}
			}
			if victim == nil {
				m.slotsMu.Unlock()
				return nil, errBusy
			}
			delete(m.textSlots, victim.key)
			m.evictions++
		}
		slot = &textSlot{key: key, lock: make(chan struct{}, 1)}
		if victim != nil {
			// Publish the replacement locked. Other callers share its load,
			// and shutdown waits for the previous runtime to drain.
			slot.lock <- struct{}{}
		}
		m.textSlots[key] = slot
	}
	if r != nil {
		slot.users++
		r.releaseModel = func() {
			m.slotsMu.Lock()
			defer m.slotsMu.Unlock()
			slot.users--
			m.clock++
			slot.lastUse = m.clock
			if !m.closed && slot.users == 0 && slot.model == nil {
				delete(m.textSlots, key)
			}
		}
	}
	m.slotsMu.Unlock()
	if victim != nil {
		defer func() { <-slot.lock }()
		// A canceled request may still have a native batch draining. Close
		// waits for that work without blocking ping or other model lookups.
		if err := victim.close(); err != nil {
			return nil, &modelLoadError{err}
		}
	}
	return slot, nil
}

func (s *textSlot) close() error {
	s.lock <- struct{}{}
	defer func() { <-s.lock }()
	var err error
	if s.vision != nil {
		err = s.vision.Close()
		s.vision = nil
	}
	if s.model != nil {
		err = errors.Join(err, s.model.Close())
		s.model = nil
	}
	return err
}

func (m *models) textModel(ctx context.Context) (*model, error) {
	return m.textModelFor(ctx, "")
}

// Only an empty name selects the configured default. Explicit aliases
// always identify nomic, including when choosing the response batch hint.
func (m *models) textModelName(name string) string {
	if strings.TrimSpace(name) == "" {
		return m.defaultModel
	}
	return name
}

func (m *models) textModelFor(ctx context.Context, name string) (*model, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	name = m.textModelName(name)
	if !embedassets.ValidTextModelName(name) {
		return nil, fmt.Errorf("unknown text model %q", name)
	}
	key := canonicalTextSlotKey(name)
	slot, err := m.getOrCreateTextSlot(ctx, key)
	if err != nil {
		return nil, err
	}
	select {
	case slot.lock <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-slot.lock }()
	m.slotsMu.Lock()
	closed := m.closed
	m.slotsMu.Unlock()
	if closed {
		return nil, errModelsClosed
	}
	if slot.model == nil {
		if err := m.loads.acquire(ctx); err != nil {
			return nil, err
		}
		defer m.loads.release()
		// Model load outlives any single request cancellation once started if
		// downloading/loading is shared, while still honoring cancellation before
		// and after. Pass ctx so a canceled caller interrupts HF downloads.
		loaded, err := m.openText(ctx, m.dir, m.library, name)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil, err
			}
			if errors.Is(err, errNotEmbeddingModel) {
				return nil, err
			}
			return nil, &modelLoadError{err}
		}
		m.installText(slot, name, loaded)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return slot.model, nil
}

func (m *models) setLimits(l Limits) {
	n := l.MaxGPUBatches
	if n == 0 {
		n = batchWorkers
	}
	m.maxResident = max(1, l.MaxResidentModels)
	m.gpu = make(slots, n)
	m.loads = make(slots, max(1, l.MaxConcurrentLoads))
}

func (m *models) installText(slot *textSlot, name string, loaded *model) {
	_, _ = fmt.Fprintln(m.log, name+" runs on "+loaded.runtime.placement())
	if loaded.batches != nil {
		loaded.batches.gpu = m.gpu
	}
	if loaded.isCPU() {
		loaded.serial = m.cpuSlot
		if m.onCPUText != nil {
			m.onCPUTextOnce.Do(m.onCPUText)
		}
	}
	m.slotsMu.Lock()
	slot.model = loaded
	m.slotsMu.Unlock()
}

func (m *models) embed(ctx context.Context, text string) ([]float32, int, error) {
	t, err := m.textModel(ctx)
	if err != nil {
		return nil, 0, err
	}
	return t.embed(ctx, text)
}

func (m *models) embedAllFor(ctx context.Context, name string, dims int, inputs []string) ([][]float32, []int, int, error) {
	t, err := m.textModelFor(ctx, name)
	if err != nil {
		return nil, nil, 0, err
	}
	modelDims := t.dimensions()
	var recipe shorteningRecipe
	if r, ok := t.runtime.(interface{ shorteningRecipe() shorteningRecipe }); ok {
		recipe = r.shorteningRecipe()
	}
	if dims < 0 || dims > modelDims || (dims > 0 && dims < recipe.minDims) {
		return nil, nil, modelDims, &invalidDimensionsError{min: recipe.minDims, max: modelDims}
	}
	if dims == 0 {
		dims = modelDims
	}
	vectors, tokens, err := t.embedAll(ctx, inputs)
	if err != nil {
		return nil, nil, modelDims, err
	}
	if err := normalizeVectors(vectors, dims, recipe.center && dims < modelDims); err != nil {
		return nil, nil, modelDims, err
	}
	return vectors, tokens, dims, nil
}

func (m *models) tokenize(ctx context.Context, text string) ([]int, error) {
	t, err := m.textModel(ctx)
	if err != nil {
		return nil, err
	}
	return t.tokenize(ctx, text)
}

func (m *models) embedBatch(ctx context.Context, ids [][]int) ([][]float32, error) {
	t, err := m.textModel(ctx)
	if err != nil {
		return nil, err
	}
	return t.inferBatch(ctx, ids)
}

func (m *models) batchTokens() int {
	key := canonicalTextSlotKey(m.defaultModel)
	m.slotsMu.Lock()
	slot := m.textSlots[key]
	m.slotsMu.Unlock()
	if slot == nil {
		return 0
	}
	slot.lock <- struct{}{}
	t := slot.model
	<-slot.lock
	if t == nil {
		return 0
	}
	return t.batchTokens()
}

// batchItemsHint asks clients to send one input per request to a model that
// runs on the CPU. GPU models in the same server keep full batches.
func (m *models) batchItemsHint(name string) int {
	if m.isCPUFor(name) {
		return 1
	}
	return 0
}

// isCPU reports whether any loaded text model is running on the CPU engine.
func (m *models) isCPU() bool {
	m.slotsMu.Lock()
	slots := make([]*textSlot, 0, len(m.textSlots))
	for _, slot := range m.textSlots {
		slots = append(slots, slot)
	}
	m.slotsMu.Unlock()
	for _, slot := range slots {
		slot.lock <- struct{}{}
		t := slot.model
		<-slot.lock
		if t != nil && t.isCPU() {
			return true
		}
	}
	return false
}

// isCPUFor reports whether the named loaded text model is running on CPU.
func (m *models) isCPUFor(name string) bool {
	key := canonicalTextSlotKey(m.textModelName(name))
	m.slotsMu.Lock()
	slot := m.textSlots[key]
	m.slotsMu.Unlock()
	if slot == nil {
		return false
	}
	slot.lock <- struct{}{}
	t := slot.model
	<-slot.lock
	return t != nil && t.isCPU()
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
	m.slotsMu.Lock()
	closed := m.closed
	m.slotsMu.Unlock()
	if closed {
		return nil, errModelsClosed
	}
	if slot.model == nil {
		if err := m.loads.acquire(ctx); err != nil {
			return nil, err
		}
		defer m.loads.release()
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
		detector.gpu, recognizer.gpu = m.gpu, m.gpu
		slot.model = &faceModel{detector: detector, recognizer: recognizer}
	}
	return slot.model, ctx.Err()
}

func (m *models) Close() error {
	m.slotsMu.Lock()
	m.closed = true
	textSlots := make([]*textSlot, 0, len(m.textSlots))
	for _, slot := range m.textSlots {
		if slot != nil {
			textSlots = append(textSlots, slot)
		}
	}
	faceSlots := make([]*faceSlot, 0, len(m.faceSlots))
	for _, slot := range m.faceSlots {
		if slot != nil {
			faceSlots = append(faceSlots, slot)
		}
	}
	m.slotsMu.Unlock()

	slices.SortFunc(textSlots, func(a, b *textSlot) int { return cmp.Compare(a.key, b.key) })
	slices.SortFunc(faceSlots, func(a, b *faceSlot) int { return cmp.Compare(a.spec.Name, b.spec.Name) })

	for _, slot := range textSlots {
		slot.lock <- struct{}{}
	}
	for _, slot := range faceSlots {
		slot.lock <- struct{}{}
	}
	var loadedText []*model
	var err error
	for _, slot := range textSlots {
		if slot.model != nil {
			loadedText = append(loadedText, slot.model)
			if slot.vision != nil {
				err = errors.Join(err, slot.vision.Close())
				slot.vision = nil
			}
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

// modelLoadError requires an installation, download, or runtime repair before retrying.
type modelLoadError struct{ error }

func (e *modelLoadError) Unwrap() error { return e.error }

// invalidDimensionsError reports that requested dimensions are outside the model's output range.
type invalidDimensionsError struct{ min, max int }

func (e *invalidDimensionsError) Error() string {
	if e.min > 0 {
		return fmt.Sprintf("dimensions must be 0 or between %d and %d", e.min, e.max)
	}
	return fmt.Sprintf("dimensions must be between 0 and %d", e.max)
}
