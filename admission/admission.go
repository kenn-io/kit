// Package admission accounts for named capacities shared by concurrent work.
// It has no scheduling, queue order, retry, or workload policy.
package admission

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"sync"
)

var (
	// ErrTooLarge means this reservation alone would exceed a capacity.
	ErrTooLarge = errors.New("admission: work exceeds capacity")
	// ErrBusy means the work fits alone, but not alongside current work.
	ErrBusy = errors.New("admission: capacity in use")
	// ErrClosed means the pool is draining or closed.
	ErrClosed = errors.New("admission: pool closed")
	// ErrReleased means a released reservation cannot grow.
	ErrReleased = errors.New("admission: reservation released")
)

// Weights maps resource names to non-negative units.
type Weights map[string]int

// Pool is a set of capacities. Construct it with New and do not copy it.
type Pool struct {
	mu           sync.Mutex
	limits, used Weights
	active       int
	closed       bool
	changed      *sync.Cond
}

// New copies the pool's capacities. Zero tracks usage without imposing a cap.
// Work may only name resources declared here.
func New(limits Weights) (*Pool, error) {
	if len(limits) == 0 {
		return nil, errors.New("admission: no capacities")
	}
	p := &Pool{limits: make(Weights, len(limits)), used: make(Weights, len(limits))}
	p.changed = sync.NewCond(&p.mu)
	for name, n := range limits {
		if name == "" || n < 0 {
			return nil, fmt.Errorf("admission: invalid capacity %q: %d", name, n)
		}
		p.limits[name] = cmp.Or(n, math.MaxInt)
		p.used[name] = 0
	}
	return p, nil
}

// Reservation owns a single charge, including subsequent increases.
// Always defer Release after successful admission, even on cancellation.
type Reservation struct{ *charge }

// Copies of the handle share release state under the pool lock.
type charge struct {
	pool *Pool
	held Weights
}

// Try reserves all weights immediately or returns an error without charging.
func (p *Pool) Try(w Weights) (*Reservation, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.try(w)
}

func (p *Pool) try(w Weights) (*Reservation, error) {
	r := &Reservation{&charge{pool: p, held: make(Weights, len(w))}}
	if err := r.grow(w); err != nil {
		return nil, err
	}
	p.active++
	return r, nil
}

// Acquire waits only for temporary contention. Waiting consumes no capacity
// and provides no ordering guarantee. Cancellation after success does not
// release the charge: only the caller knows when the work has actually ended.
func (p *Pool) Acquire(ctx context.Context, w Weights) (*Reservation, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		r, err := p.try(w)
		if !errors.Is(err, ErrBusy) {
			return r, err
		}
		if err := p.wait(ctx); err != nil {
			return nil, err
		}
	}
}

// Grow adds all weights immediately or leaves the entire reservation unchanged.
// Permanent oversize includes previous charges to the same reservation.
func (r *Reservation) Grow(w Weights) error {
	r.pool.mu.Lock()
	defer r.pool.mu.Unlock()
	return r.grow(w)
}

func (r *Reservation) grow(w Weights) error {
	p := r.pool
	if r.held == nil {
		return ErrReleased
	}
	if p.closed {
		return ErrClosed
	}
	busy := false
	for name, n := range w {
		limit, ok := p.limits[name]
		if !ok || n < 0 {
			return fmt.Errorf("admission: invalid weight %q: %d", name, n)
		}
		if n > limit-r.held[name] {
			return ErrTooLarge
		}
		// Check every resource for permanent refusal before reporting busy.
		if n > limit-p.used[name] {
			busy = true
		}
	}
	if busy {
		return ErrBusy
	}
	for name, n := range w {
		p.used[name] += n
		r.held[name] += n
	}
	return nil
}

// Release returns every charge exactly once. Repeated calls are safe.
func (r *Reservation) Release() {
	p := r.pool
	p.mu.Lock()
	defer p.mu.Unlock()
	if r.held == nil {
		return
	}
	for name, n := range r.held {
		p.used[name] -= n
	}
	r.held = nil
	p.active--
	p.changed.Broadcast()
}

// Snapshot returns an independent copy of current charges for all resources.
func (p *Pool) Snapshot() Weights {
	p.mu.Lock()
	defer p.mu.Unlock()
	return maps.Clone(p.used)
}

// Close refuses new reservations and growth, wakes waiters and waits for all
// current reservations to release. A canceled wait leaves the pool closed;
// another Close may wait for the remaining work.
func (p *Pool) Close(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.closed {
		p.closed = true
		p.changed.Broadcast()
	}
	for p.active != 0 {
		if err := p.wait(ctx); err != nil {
			return err
		}
	}
	return nil
}

// Take the same lock on cancellation so the wakeup cannot race ahead of Wait.
func (p *Pool) wait(ctx context.Context) error {
	stop := context.AfterFunc(ctx, func() {
		p.mu.Lock()
		p.changed.Broadcast()
		p.mu.Unlock()
	})
	defer stop()
	p.changed.Wait()
	return ctx.Err()
}
