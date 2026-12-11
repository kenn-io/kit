package embedserver

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"go.kenn.io/kit/consolewindow"
	"go.kenn.io/kit/internal/embedassets"
	"go.kenn.io/kit/internal/embedgpu"
)

// NativeWorkerArgument is a private subprocess entry point, not a provider
// setting. It isolates native runtime ABIs and faults from the HTTP server.
const NativeWorkerArgument = "__kennembed_native_worker_v1"

const nativeFrameLimit = 32 << 20

type nativeInit struct {
	Library, Model string
	TensorBuffer   string
	API            uint32
	Device         int
	Text           bool
	Diagnostics    bool // private hardware acceptance, never a provider-selection setting
}

type nativeRequest struct {
	Init         *nativeInit
	Tokens       []int
	TokenBatch   [][]int
	Input        string
	Shape        []int64
	Pixels       nativeFloats
	Names        []string
	Lengths      []int
	SharedPixels int
}

// Gob's ordinary float slice encoding expands every element through float64.
// Tensor payloads retain IEEE float32 bits instead, avoiding that IPC cost.
type nativeFloats []float32

func (p nativeFloats) GobEncode() ([]byte, error) {
	data := make([]byte, len(p)*4)
	for i, v := range p {
		binary.LittleEndian.PutUint32(data[i*4:], math.Float32bits(v))
	}
	return data, nil
}

func (p *nativeFloats) GobDecode(data []byte) error {
	if len(data)%4 != 0 {
		return errors.New("invalid native tensor size")
	}
	*p = make(nativeFloats, len(data)/4)
	for i := range *p {
		(*p)[i] = math.Float32frombits(binary.LittleEndian.Uint32(data[i*4:]))
	}
	return nil
}

type nativeReply struct {
	Values        [][]float32
	Error         string
	Provider      string
	Assignment    string
	SharedLengths []int
}

func writeNativeFrame(w io.Writer, value any) error {
	var buffer bytes.Buffer
	if err := gob.NewEncoder(&buffer).Encode(value); err != nil {
		return err
	}
	if buffer.Len() > nativeFrameLimit {
		return errors.New("native worker frame is too large")
	}
	if err := binary.Write(w, binary.LittleEndian, uint32(buffer.Len())); err != nil {
		return err
	}
	_, err := io.Copy(w, &buffer)
	return err
}

func readNativeFrame(r io.Reader, value any) error {
	var length uint32
	if err := binary.Read(r, binary.LittleEndian, &length); err != nil {
		return err
	}
	if length == 0 || length > nativeFrameLimit {
		return errors.New("invalid native worker frame length")
	}
	data := make([]byte, length)
	if _, err := io.ReadFull(r, data); err != nil {
		return err
	}
	return gob.NewDecoder(bytes.NewReader(data)).Decode(value)
}

// ServeNativeWorker runs one CUDA model on a private framed stdin/stdout stream.
// The parent owns its lifetime; canceling a request terminates the worker.
func ServeNativeWorker(ctx context.Context, input io.Reader, output io.Writer) error {
	var request nativeRequest
	if err := readNativeFrame(input, &request); err != nil {
		return err
	}
	if request.Init == nil || !filepath.IsAbs(request.Init.Library) || !filepath.IsAbs(request.Init.Model) ||
		request.Init.API < 22 || request.Init.API > 24 || request.Init.Device < 0 {
		return errors.New("invalid native worker initialization")
	}
	init := request.Init
	var shared *nativeTensorBuffer
	if init.TensorBuffer != "" {
		var err error
		shared, err = openNativeTensorBuffer(init.TensorBuffer)
		if err != nil {
			return writeNativeFrame(output, nativeReply{Error: err.Error()})
		}
		defer shared.Close()
	}
	o, err := openORTConfigured(ctx, init.Library, init.Model, init.Text, init.API, true, init.Device, init.Diagnostics)
	if err != nil {
		return writeNativeFrame(output, nativeReply{Error: err.Error()})
	}
	defer o.Close()
	if init.Text {
		_, err = o.infer(ctx, []int{101, 102})
	} else {
		warmup, ok := nativeImageRequest(init.Model, 1)
		if !ok {
			return writeNativeFrame(output, nativeReply{Error: "unsupported native image model"})
		}
		warmup.Pixels = make(nativeFloats, int(warmup.Shape[0]*warmup.Shape[1]*warmup.Shape[2]*warmup.Shape[3]))
		_, err = o.inferFloat(ctx, warmup.Input, warmup.Shape, warmup.Pixels, warmup.Names, warmup.Lengths)
	}
	if err != nil {
		return writeNativeFrame(output, nativeReply{Error: fmt.Sprintf("CUDA warmup: %v", err)})
	}
	if err := writeNativeFrame(output, nativeReply{Provider: "CUDAExecutionProvider", Assignment: o.platformAssignment()}); err != nil {
		return err
	}
	for {
		request = nativeRequest{}
		if err := readNativeFrame(input, &request); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		var reply nativeReply
		if request.SharedPixels != 0 {
			if shared == nil {
				return errors.New("no shared tensor buffer")
			}
			request.Pixels, err = shared.floats(request.SharedPixels)
			if err != nil {
				return err
			}
		}
		if init.Text {
			if request.TokenBatch != nil {
				if batch, ok := any(o).(batchRuntime); ok {
					reply.Values, err = batch.inferBatch(ctx, request.TokenBatch)
				} else {
					err = errors.New("native text batching unavailable")
				}
			} else if len(request.Tokens) < 1 || len(request.Tokens) > 2048 {
				err = errors.New("invalid native text input")
			} else {
				var vector []float32
				vector, err = o.infer(ctx, request.Tokens)
				reply.Values = [][]float32{vector}
			}
		} else if !validNativeImage(init.Model, request) {
			err = errors.New("invalid native image input")
		} else {
			reply.Values, err = o.inferFloat(ctx, request.Input, request.Shape, request.Pixels, request.Names, request.Lengths)
		}
		if err != nil {
			reply.Error = err.Error()
		} else if shared != nil && !init.Text {
			var count int
			for _, value := range reply.Values {
				count += len(value)
				reply.SharedLengths = append(reply.SharedLengths, len(value))
			}
			target, mapErr := shared.floats(count)
			if mapErr != nil {
				return mapErr
			}
			for _, value := range reply.Values {
				copy(target, value)
				target = target[len(value):]
			}
			reply.Values = nil
		}
		if err := writeNativeFrame(output, reply); err != nil {
			return err
		}
	}
}

func validateNativeTextBatch(ids [][]int) error {
	if len(ids) == 0 || len(ids) > maxBatchInputs {
		return errors.New("invalid native text batch size")
	}
	tokens := 0
	for _, input := range ids {
		if len(input) == 0 || len(input) > 2048 {
			return errors.New("invalid native text batch input")
		}
		tokens += len(input)
	}
	if tokens > 4096 {
		return errors.New("native text batch exceeds token budget")
	}
	return nil
}

func nativeImageRequest(model string, batch int64) (nativeRequest, bool) {
	var r nativeRequest
	switch filepath.Base(model) {
	case "glintr100.onnx":
		if batch < 1 || batch > 16 {
			return r, false
		}
		r.Input = "data"
		r.Shape = []int64{batch, 3, 112, 112}
		r.Names = []string{"1333"}
		r.Lengths = []int{int(batch) * 512}
	case "yunet.onnx":
		if batch != 1 {
			return r, false
		}
		r.Input = "input"
		r.Shape = []int64{1, 3, 640, 640}
		for _, kind := range []struct {
			name     string
			channels int
		}{{"cls", 1}, {"obj", 1}, {"bbox", 4}, {"kps", 10}} {
			for _, stride := range []int{8, 16, 32} {
				r.Names = append(r.Names, fmt.Sprintf("%s_%d", kind.name, stride))
				r.Lengths = append(r.Lengths, (640/stride)*(640/stride)*kind.channels)
			}
		}
	default:
		return r, false
	}
	return r, true
}

func validNativeImage(model string, r nativeRequest) bool {
	if len(r.Shape) != 4 {
		return false
	}
	expected, ok := nativeImageRequest(model, r.Shape[0])
	return ok && expected.Input == r.Input && slices.Equal(expected.Shape, r.Shape) && slices.Equal(expected.Names, r.Names) && slices.Equal(expected.Lengths, r.Lengths) && int(r.Shape[0]*r.Shape[1]*r.Shape[2]*r.Shape[3]) == len(r.Pixels)
}

type nativeClient struct {
	mu     sync.Mutex
	input  io.WriteCloser
	output io.ReadCloser
	cancel context.CancelFunc
	done   chan struct{}
	closed bool
	shared *nativeTensorBuffer
}

func startNativeClient(ctx context.Context, executable string, init nativeInit) (*nativeClient, nativeReply, error) {
	var shared *nativeTensorBuffer
	if !init.Text {
		var err error
		shared, err = createNativeTensorBuffer()
		if err != nil {
			return nil, nativeReply{}, err
		}
		init.TensorBuffer = shared.name
	}
	started := false
	defer func() {
		if !started && shared != nil {
			_ = shared.Close()
		}
	}()
	// A model worker outlives the request that loaded it. Its own cancellation
	// closes the lifetime on model close or on any canceled/failed IPC call.
	lifetime, cancel := context.WithCancel(context.WithoutCancel(ctx))
	command := consolewindow.CommandContext(lifetime, executable, NativeWorkerArgument)
	command.Dir = filepath.Dir(init.Library)
	command.Stderr = os.Stderr
	command.WaitDelay = 5 * time.Second
	input, err := command.StdinPipe()
	if err != nil {
		cancel()
		return nil, nativeReply{}, err
	}
	output, err := command.StdoutPipe()
	if err != nil {
		cancel()
		_ = input.Close()
		return nil, nativeReply{}, err
	}
	if err := command.Start(); err != nil {
		cancel()
		_ = input.Close()
		_ = output.Close()
		return nil, nativeReply{}, err
	}
	c := &nativeClient{input: input, output: output, cancel: cancel, done: make(chan struct{}), shared: shared}
	started = true
	go func() { _ = command.Wait(); close(c.done) }()
	startup, cancelStartup := context.WithTimeout(ctx, 2*time.Minute)
	defer cancelStartup()
	reply, err := c.call(startup, nativeRequest{Init: &init})
	if err != nil {
		return nil, reply, errors.Join(err, c.Close())
	}
	return c, reply, nil
}

func (c *nativeClient) call(ctx context.Context, request nativeRequest) (nativeReply, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nativeReply{}, err
	}
	if c.closed {
		return nativeReply{}, errors.New("native worker is closed")
	}
	if c.shared != nil && len(request.Pixels) > 0 {
		target, err := c.shared.floats(len(request.Pixels))
		if err != nil {
			return nativeReply{}, err
		}
		copy(target, request.Pixels)
		request.SharedPixels = len(request.Pixels)
		request.Pixels = nil
	}
	type result struct {
		reply nativeReply
		err   error
	}
	completed := make(chan result, 1)
	go func() {
		var reply nativeReply
		err := writeNativeFrame(c.input, request)
		if err == nil {
			err = readNativeFrame(c.output, &reply)
		}
		if err == nil && reply.Error != "" {
			err = errors.New(reply.Error)
		}
		completed <- result{reply, err}
	}()
	select {
	case result := <-completed:
		if result.err != nil {
			c.cancel()
		}
		if result.err == nil && len(result.reply.SharedLengths) > 0 {
			if c.shared == nil {
				return nativeReply{}, errors.New("unexpected shared tensor response")
			}
			var offset int
			for _, length := range result.reply.SharedLengths {
				if length < 0 || length > nativeFrameLimit/4-offset {
					return nativeReply{}, errors.New("invalid shared tensor response length")
				}
				tensor, err := c.shared.floats(offset + length)
				if err != nil {
					return nativeReply{}, err
				}
				result.reply.Values = append(result.reply.Values, append([]float32(nil), tensor[offset:]...))
				offset += length
			}
		}
		return result.reply, result.err
	case <-ctx.Done():
		c.cancel()
		_ = c.input.Close()
		_ = c.output.Close()
		return nativeReply{}, ctx.Err()
	}
}

func (c *nativeClient) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	c.closed = true
	c.cancel()
	_ = c.input.Close()
	_ = c.output.Close()
	// Teardown must finish after the last inference request is canceled.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	select {
	case <-c.done:
		if c.shared != nil {
			return c.shared.Close()
		}
		return nil // Terminating this owned subprocess is the expected close.
	case <-ctx.Done():
		return errors.New("native worker did not terminate")
	}
}

func (o *ort) tryCUDAPack(ctx context.Context, library, model string, text bool) (string, error) {
	bundle := filepath.Dir(library)
	selection, err := embedassets.ReadGPUSelection(bundle)
	if err != nil {
		return "", err
	}
	var failures error
	if selection.Probe.NVIDIA.Error != "" {
		failures = errors.New(selection.Probe.NVIDIA.Error)
	}
	for _, pack := range selection.Packs {
		if pack.Name != "nvidia-cuda12" {
			continue
		}
		root := embedassets.GPUPackDir(bundle, pack.Name)
		missing, err := embedassets.MissingModel(root, pack.Files, true)
		if err != nil || len(missing) != 0 {
			if err == nil {
				err = fmt.Errorf("%d files missing or corrupt", len(missing))
			}
			failures = errors.Join(failures, fmt.Errorf("%s: runtime pack is incomplete: %w", pack.Name, err))
			continue
		}
		for _, device := range selection.Probe.NVIDIA.Devices {
			probe := selection.Probe
			probe.NVIDIA.Devices = []embedgpu.Device{device}
			choices, _ := embedgpu.SelectPacks(probe)
			if !slices.Contains(choices, pack.Name) {
				continue
			}
			client, reply, err := startNativeClient(ctx, filepath.Join(bundle, embedassets.ExecutableName()), nativeInit{
				Library: filepath.Join(root, pack.Library), Model: model, API: pack.APIVersion, Device: device.Index, Text: text,
			})
			if err != nil {
				failures = errors.Join(failures, fmt.Errorf("%s (%s): %w", pack.Name, device.Name, err))
				continue
			}
			o.remote = client
			return fmt.Sprintf("%s (%s); %s", reply.Provider, device.Name, reply.Assignment), nil
		}
	}
	return "", failures
}
