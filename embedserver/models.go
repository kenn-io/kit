package embedserver

import (
	"context"
	"errors"
	"fmt"
	"image"
	"io"
	"os"
	"path/filepath"

	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/internal/embedassets"
	"go.kenn.io/kit/internal/embedgpu"
)

// models runs faces only while the shared inference gate is held. Text runs
// in batches, which load the text model once under textLock.
type models struct {
	dir, library string
	env          engineEnv
	// log receives one line naming the device that runs the text model.
	log io.Writer
	// textLock guards text and closed, and is held for the whole load so Close
	// waits for a load in progress and frees what it produced.
	// It is a one-slot channel, so tests can see a goroutine wait for it.
	textLock chan struct{}
	text     *model
	closed   bool
	faces    *faceModel
	// openText loads the text model; tests replace it.
	openText func(dir, library string) (*model, error)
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
	env := defaultEngineEnv(dir, path, embedgpu.Probe(ctx), log)
	// Resolve and preload conda-forge's libstdc++ / CUDA DLL directory before
	// any engine (llama.cpp or base ORT) opens.
	prepareProcessRuntime(env)
	m := &models{dir: dir, library: path, env: env, log: log, textLock: make(chan struct{}, 1)}
	m.openText = func(d, lib string) (*model, error) {
		e := m.env
		e.dir, e.library = d, lib
		// Model load outlives any single request; textModel checks ctx before and after.
		return openTextModelWithEnv(context.Background(), e)
	}
	return m, nil
}

func (m *models) textModel(ctx context.Context) (*model, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case m.textLock <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-m.textLock }()
	if m.closed {
		return nil, errModelsClosed
	}
	if m.text == nil {
		model, err := m.openText(m.dir, m.library)
		if err != nil {
			return nil, &modelLoadError{err}
		}
		_, _ = fmt.Fprintln(m.log, "nomic-embed-text runs on "+model.runtime.placement())
		m.text = model
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return m.text, nil
}

func (m *models) embed(ctx context.Context, text string) ([]float32, int, error) {
	t, err := m.textModel(ctx)
	if err != nil {
		return nil, 0, err
	}
	return t.embed(ctx, text)
}

func (m *models) tokenize(ctx context.Context, text string) ([]int, error) {
	t, err := m.textModel(ctx)
	if err != nil {
		return nil, err
	}
	return t.tokenizer.encode(text), nil
}

func (m *models) embedBatch(ctx context.Context, ids [][]int) ([][]float32, error) {
	t, err := m.textModel(ctx)
	if err != nil {
		return nil, err
	}
	return t.inferBatch(ctx, ids)
}

func (m *models) batchTokens() int {
	m.textLock <- struct{}{}
	t := m.text
	<-m.textLock
	if t == nil {
		return 0
	}
	return t.batchTokens()
}

func (m *models) face(ctx context.Context) (*faceModel, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if m.closed {
		return nil, errModelsClosed
	}
	if m.faces == nil {
		dir, err := embedassets.InstalledModel(m.dir, embedassets.FaceModel)
		if err != nil {
			return nil, &modelLoadError{err}
		}
		detEnv := m.env
		detEnv.modelFile = filepath.Join(dir, "yunet.onnx")
		detEnv.dynamicBatch = false
		detector, err := openFaceRuntime(ctx, detEnv)
		if err != nil {
			return nil, &modelLoadError{err}
		}
		recEnv := m.env
		recEnv.modelFile = filepath.Join(dir, "glintr100.onnx")
		recEnv.dynamicBatch = true
		recognizer, err := openFaceRuntime(ctx, recEnv)
		if err != nil {
			return nil, &modelLoadError{errors.Join(err, detector.Close())}
		}
		m.faces = &faceModel{detector: detector, recognizer: recognizer}
	}
	return m.faces, ctx.Err()
}

func (m *models) Close() error {
	m.textLock <- struct{}{}
	m.closed = true
	text := m.text
	m.text = nil
	<-m.textLock
	var err error
	if text != nil {
		err = text.Close()
	}
	if m.faces != nil {
		err = errors.Join(err, m.faces.detector.Close(), m.faces.recognizer.Close())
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
