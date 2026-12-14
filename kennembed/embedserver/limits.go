package embedserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sync"
	"sync/atomic"

	"golang.org/x/time/rate"
)

// Limits applies to one Serve instance across all local inference routes.
// Zero selects two GPU batches, one load, one resident model and no admission caps.
// Pending work includes requests currently executing.
type Limits struct {
	MaxGPUBatches      int `mapstructure:"max_gpu_batches"`
	MaxResidentModels  int `mapstructure:"max_resident_models"`
	MaxConcurrentLoads int `mapstructure:"max_concurrent_loads"`
	MaxPendingRequests int `mapstructure:"max_pending_requests"`
	MaxPendingInputs   int `mapstructure:"max_pending_inputs"`
	MaxPendingTokens   int `mapstructure:"max_pending_tokens"`
	RequestsPerSecond  int `mapstructure:"requests_per_second"`
}

// Validate rejects invalid limits before opening a listener or native runtime.
func (l Limits) Validate() error {
	if min(l.MaxGPUBatches, l.MaxResidentModels, l.MaxConcurrentLoads, l.MaxPendingRequests, l.MaxPendingInputs, l.MaxPendingTokens, l.RequestsPerSecond) < 0 {
		return errors.New("throughput limits must be non-negative")
	}
	return nil
}

type admission struct {
	limits                   Limits
	rate                     *rate.Limiter
	tokenizing               slots
	rejected                 atomic.Uint64
	mu                       sync.Mutex
	requests, inputs, tokens int
}

func newAdmission(l Limits) *admission {
	a := &admission{limits: l}
	if l.MaxPendingTokens > 0 {
		a.tokenizing = make(slots, 1)
	}
	if n := l.RequestsPerSecond; n > 0 {
		a.rate = rate.NewLimiter(rate.Limit(n), n)
	}
	return a
}

var (
	errBusy     = errors.New("kennembed is busy, retry later")
	errTooLarge = errors.New("request exceeds the server's input or token limit")
)

// The HTTP handler owns the reservation until it finishes writing the response.
// A native batch can outlive a canceled request and retains its own GPU slot.
type reservation struct {
	releaseModel   func()
	server         *admission
	inputs, tokens int
}

type reservationKey struct{}

func (a *admission) begin() (*reservation, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if n := a.limits.MaxPendingRequests; n > 0 && a.requests >= n {
		return nil, errBusy
	}
	if a.rate != nil && !a.rate.Allow() {
		return nil, errBusy
	}
	a.requests++
	return &reservation{server: a}, nil
}

func (r *reservation) release() {
	if r.releaseModel != nil {
		r.releaseModel()
	}
	a := r.server
	a.mu.Lock()
	defer a.mu.Unlock()
	a.requests--
	a.inputs -= r.inputs
	a.tokens -= r.tokens
}

// Charge inputs before model lookup and tokens before queueing the batch.
// Refuse an oversized request permanently, so clients can split it.
func reserve(ctx context.Context, inputs, tokens int) error {
	r, _ := ctx.Value(reservationKey{}).(*reservation)
	if r == nil {
		return nil
	}
	a := r.server
	mi, mt := a.limits.MaxPendingInputs, a.limits.MaxPendingTokens
	a.mu.Lock()
	defer a.mu.Unlock()
	if (mi > 0 && inputs > mi-r.inputs) || (mt > 0 && tokens > mt-r.tokens) {
		return errTooLarge
	}
	if (mi > 0 && inputs > mi-a.inputs) || (mt > 0 && tokens > mt-a.tokens) {
		return errBusy
	}
	a.inputs += inputs
	a.tokens += tokens
	r.inputs += inputs
	r.tokens += tokens
	return nil
}

func (a *admission) reject(err error) {
	// Log the first refusal and each doubling without flooding stderr.
	if n := a.rejected.Add(1); n&(n-1) == 0 {
		_, _ = fmt.Fprintf(os.Stderr, "kennembed: %d rejected requests, latest: %v\n", n, err)
	}
}

func writeLimitError(w http.ResponseWriter, r *http.Request, err error) bool {
	if err == nil {
		return false
	}
	var status int
	var code string
	switch {
	case errors.Is(err, errBusy):
		status, code = http.StatusTooManyRequests, "rate_limited"
		w.Header().Set("Server", "kennembed")
		w.Header().Set("Retry-After", "1")
	case errors.Is(err, errTooLarge):
		status, code = http.StatusRequestEntityTooLarge, "input_too_long"
	default:
		return false
	}
	if work, ok := r.Context().Value(reservationKey{}).(*reservation); ok {
		work.server.reject(err)
	}
	if r.URL.Path == "/v1/embed" {
		writeError(w, status, code, err.Error())
	} else {
		http.Error(w, err.Error(), status)
	}
	return true
}

// slots limits native work separately from HTTP admission.
type slots chan struct{}

func (s slots) acquire(ctx context.Context) error {
	if s == nil {
		return ctx.Err()
	}
	select {
	case s <- struct{}{}:
		if err := ctx.Err(); err != nil {
			s.release()
			return err
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s slots) release() {
	if s != nil {
		<-s
	}
}

type pressure struct {
	PendingRequests  int    `json:"pending_requests"`
	PendingInputs    int    `json:"pending_inputs"`
	PendingTokens    int    `json:"pending_tokens"`
	QueuedInputs     int    `json:"queued_inputs"`
	QueuedTokens     int    `json:"queued_tokens"`
	ActiveGPUBatches int    `json:"active_gpu_batches"`
	ActiveLoads      int    `json:"active_loads"`
	LoadedModels     int    `json:"loaded_models"`
	Evictions        uint64 `json:"evictions"`
	RejectedRequests uint64 `json:"rejected_requests"`
}

// Snapshot the waiting text inputs separately from whole-request reservations.
// Never take a load lock or wait for native inference on the ping path.
func (a *admission) snapshot(engine engine) pressure {
	a.mu.Lock()
	p := pressure{PendingRequests: a.requests, PendingInputs: a.inputs, PendingTokens: a.tokens, RejectedRequests: a.rejected.Load()}
	a.mu.Unlock()
	m, ok := engine.(*models)
	if !ok {
		return p
	}
	m.slotsMu.Lock()
	defer m.slotsMu.Unlock()
	p.ActiveGPUBatches, p.ActiveLoads, p.Evictions = len(m.gpu), len(m.loads), m.evictions
	if m.closed {
		return p
	}
	for _, slot := range m.textSlots {
		if slot.model == nil {
			continue
		}
		p.LoadedModels++
		if b := slot.model.batches; b != nil {
			b.mu.Lock()
			for _, job := range b.pending {
				for _, seq := range job.ids[job.next:] {
					p.QueuedInputs++
					p.QueuedTokens += len(seq)
				}
			}
			b.mu.Unlock()
		}
	}
	return p
}
