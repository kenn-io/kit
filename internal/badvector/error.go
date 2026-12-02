// Package badvector carries validation failures across encoder wrappers.
package badvector

type Error struct {
	Err     error
	Partial bool
}

func (e *Error) Error() string { return e.Err.Error() }
func (e *Error) Unwrap() error { return e.Err }
