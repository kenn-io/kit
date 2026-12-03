// Package assert is a stub of testify/assert for the benchtest fixtures.
package assert

import "time"

type TestingT interface{ Errorf(string, ...any) }

type CollectT struct{}

func (*CollectT) Errorf(string, ...any) {}

type Assertions struct{}

func New(t TestingT) *Assertions { return &Assertions{} }

func Never(t TestingT, cond func() bool, waitFor, tick time.Duration, msgAndArgs ...any) bool {
	return true
}

func Less(t TestingT, e1 any, e2 any, msgAndArgs ...any) bool           { return true }
func Lessf(t TestingT, e1 any, e2 any, msg string, args ...any) bool    { return true }
func LessOrEqual(t TestingT, e1 any, e2 any, msgAndArgs ...any) bool    { return true }
func LessOrEqualf(t TestingT, e1 any, e2 any, msg string, args ...any) bool {
	return true
}
func Greater(t TestingT, e1 any, e2 any, msgAndArgs ...any) bool        { return true }
func Greaterf(t TestingT, e1 any, e2 any, msg string, args ...any) bool { return true }
func GreaterOrEqual(t TestingT, e1 any, e2 any, msgAndArgs ...any) bool {
	return true
}
func GreaterOrEqualf(t TestingT, e1 any, e2 any, msg string, args ...any) bool {
	return true
}
func Equal(t TestingT, expected, actual any, msgAndArgs ...any) bool { return true }

func (a *Assertions) Less(e1 any, e2 any, msgAndArgs ...any) bool           { return true }
func (a *Assertions) Lessf(e1 any, e2 any, msg string, args ...any) bool    { return true }
func (a *Assertions) LessOrEqual(e1 any, e2 any, msgAndArgs ...any) bool    { return true }
func (a *Assertions) LessOrEqualf(e1 any, e2 any, msg string, args ...any) bool {
	return true
}
func (a *Assertions) Greater(e1 any, e2 any, msgAndArgs ...any) bool        { return true }
func (a *Assertions) Greaterf(e1 any, e2 any, msg string, args ...any) bool { return true }
func (a *Assertions) GreaterOrEqual(e1 any, e2 any, msgAndArgs ...any) bool {
	return true
}
func (a *Assertions) GreaterOrEqualf(e1 any, e2 any, msg string, args ...any) bool {
	return true
}
