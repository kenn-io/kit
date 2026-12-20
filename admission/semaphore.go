// Copyright 2017 The Go Authors. All rights reserved.
// The FIFO queue and cancellation logic are adapted from
// golang.org/x/sync/semaphore v0.25.0 under the BSD license in LICENSE.x-sync.

package admission

import (
	"context"
	"errors"
)

type waiter struct {
	weights Weights
	ready   chan struct{}
	result  *Reservation // nil when Close wakes the waiter
}

// Acquire waits in FIFO order for all weights to fit together. Waiting consumes
// no capacity. Cancellation after success leaves release to the caller.
func (p *Pool) Acquire(ctx context.Context, w Weights) (*Reservation, error) {
	p.mu.Lock()
	if err := ctx.Err(); err != nil {
		p.mu.Unlock()
		return nil, err
	}
	r, err := p.try(w)
	if !errors.Is(err, ErrBusy) {
		p.mu.Unlock()
		return r, err
	}
	pending := &waiter{weights: w, ready: make(chan struct{})}
	elem := p.waiters.PushBack(pending)
	p.mu.Unlock()

	select {
	case <-ctx.Done():
		p.mu.Lock()
		first := p.waiters.Front() == elem
		p.waiters.Remove(elem)
		if first {
			p.notifyWaiters()
		}
		p.mu.Unlock()
	case <-pending.ready:
	}

	// A grant can race with cancellation even if the select chose ready.
	if err := ctx.Err(); err != nil {
		if pending.result != nil {
			pending.result.Release()
		}
		return nil, err
	}
	if pending.result == nil {
		return nil, ErrClosed
	}
	return pending.result, nil
}

// Try reserves all weights immediately or returns an error without charging.
// It returns ErrBusy if an earlier Acquire is waiting.
func (p *Pool) Try(w Weights) (*Reservation, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.try(w)
}

func (p *Pool) try(w Weights) (*Reservation, error) {
	if err := p.check(w, nil); err != nil {
		return nil, err
	}
	return p.reserve(w), nil
}

func (p *Pool) notifyWaiters() {
	for p.waiters.Len() > 0 {
		elem := p.waiters.Front()
		w := elem.Value.(*waiter)
		if !p.fits(w.weights) {
			// Skipping the first waiter could starve large requests.
			return
		}
		p.waiters.Remove(elem)
		w.result = p.reserve(w.weights)
		close(w.ready)
	}
}
