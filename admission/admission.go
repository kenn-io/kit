package admission

import (
	"cmp"
	"container/list"
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
)

var (
	// ErrTooLarge means this reservation alone would exceed a capacity.
	ErrTooLarge = errors.New("admission: work exceeds capacity")
	// ErrBusy means the work fits alone but must wait for earlier work.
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
	mu        sync.Mutex
	resources map[string]resource
	waiters   list.List
	active    int
	drained   chan struct{} // Created on Close, closed after the last release.
}

type resource struct {
	limit, used int
}

// New copies the pool's capacities. Zero tracks usage without imposing a cap.
// Work may only name resources declared here.
func New(limits Weights) (*Pool, error) {
	if len(limits) == 0 {
		return nil, errors.New("admission: no capacities")
	}
	p := &Pool{resources: make(map[string]resource, len(limits))}
	for name, n := range limits {
		if name == "" || n < 0 {
			return nil, fmt.Errorf("admission: invalid capacity %q: %d", name, n)
		}
		p.resources[name] = resource{limit: cmp.Or(n, math.MaxInt)}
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

// Grow adds all weights immediately or leaves the entire reservation unchanged.
// Like Try, it cannot pass a queued request.
func (r *Reservation) Grow(w Weights) error {
	p := r.pool
	p.mu.Lock()
	defer p.mu.Unlock()
	if r.held == nil {
		return ErrReleased
	}
	if err := p.check(w, r.held); err != nil {
		return err
	}
	r.add(w)
	return nil
}

// Check permanent limits before contention so oversized work never queues.
func (p *Pool) check(w, held Weights) error {
	if p.drained != nil {
		return ErrClosed
	}
	for name, n := range w {
		res, ok := p.resources[name]
		if !ok || n < 0 {
			return fmt.Errorf("admission: invalid weight %q: %d", name, n)
		}
		if n > res.limit-held[name] {
			return ErrTooLarge
		}
	}
	if p.waiters.Len() != 0 || !p.fits(w) {
		return ErrBusy
	}
	return nil
}

func (p *Pool) fits(w Weights) bool {
	for name, n := range w {
		res := p.resources[name]
		if n > res.limit-res.used {
			return false
		}
	}
	return true
}

func (p *Pool) reserve(w Weights) *Reservation {
	r := &Reservation{&charge{pool: p, held: make(Weights, len(w))}}
	r.add(w)
	p.active++
	return r
}

func (r *Reservation) add(w Weights) {
	for name, n := range w {
		res := r.pool.resources[name]
		res.used += n
		r.pool.resources[name] = res
		r.held[name] += n
	}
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
		res := p.resources[name]
		res.used -= n
		p.resources[name] = res
	}
	r.held = nil
	p.active--
	if p.drained != nil && p.active == 0 {
		close(p.drained)
	}
	p.notifyWaiters()
}

// Snapshot returns an independent copy of current charges for all resources.
func (p *Pool) Snapshot() Weights {
	p.mu.Lock()
	defer p.mu.Unlock()
	used := make(Weights, len(p.resources))
	for name, res := range p.resources {
		used[name] = res.used
	}
	return used
}

// Close refuses new reservations and growth, wakes waiters and waits for all
// current reservations to release. A canceled wait leaves the pool closed;
// another Close may wait for the remaining work.
func (p *Pool) Close(ctx context.Context) error {
	p.mu.Lock()
	if p.drained == nil {
		p.drained = make(chan struct{})
		for p.waiters.Len() > 0 {
			w := p.waiters.Remove(p.waiters.Front()).(*waiter)
			close(w.ready)
		}
	}
	if p.active == 0 {
		p.mu.Unlock()
		return nil
	}
	p.mu.Unlock()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-p.drained:
		return nil
	}
}
