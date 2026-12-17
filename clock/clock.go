// Package clock gives code a replaceable source of the current time.
//
// Production code calls System. Tests and reproducible captures pass Fixed,
// ParseFixed, or Func, so output that prints or stores the time comes out the
// same on every run.
package clock

import (
	"errors"
	"fmt"
	"time"
)

// Clock reports the current time.
type Clock interface {
	Now() time.Time
}

type funcClock func() time.Time

func (f funcClock) Now() time.Time { return f() }

// System returns a Clock backed by time.Now.
func System() Clock {
	return funcClock(time.Now)
}

// Fixed returns a Clock whose Now always returns t in UTC.
func Fixed(t time.Time) Clock {
	t = t.UTC()
	return funcClock(func() time.Time { return t })
}

// Func returns a Clock backed by fn, or System when fn is nil.
func Func(fn func() time.Time) Clock {
	if fn == nil {
		return System()
	}
	return funcClock(fn)
}

// ParseFixed parses an RFC 3339 timestamp, with or without fractional
// seconds, and returns a Fixed clock at that instant in UTC. It rejects an
// empty string and any other format.
func ParseFixed(raw string) (Clock, error) {
	t, err := parseFixed(raw)
	if err != nil {
		return nil, fmt.Errorf("clock: %w", err)
	}
	return Fixed(t), nil
}

func parseFixed(raw string) (time.Time, error) {
	if raw == "" {
		return time.Time{}, errors.New("fixed time is empty; want an RFC 3339 timestamp such as 2026-01-02T15:04:05Z")
	}
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}, fmt.Errorf("fixed time %q is not an RFC 3339 timestamp: %w", raw, err)
	}
	return t, nil
}
