// Package require is a stub of testify/require for the benchtest fixtures.
package require

import (
	"time"

	"github.com/stretchr/testify/assert"
)

type TestingT interface{ Errorf(string, ...any) }

type Assertions struct{}

func New(t TestingT) *Assertions { return &Assertions{} }

func Eventually(t TestingT, cond func() bool, waitFor, tick time.Duration, msgAndArgs ...any) {}
func EventuallyWithT(t TestingT, cond func(*assert.CollectT), waitFor, tick time.Duration, msgAndArgs ...any) {
}
func FailNow(t TestingT, failureMessage string, msgAndArgs ...any) {}

func Less(t TestingT, e1 any, e2 any, msgAndArgs ...any)                  {}
func Lessf(t TestingT, e1 any, e2 any, msg string, args ...any)           {}
func LessOrEqual(t TestingT, e1 any, e2 any, msgAndArgs ...any)           {}
func LessOrEqualf(t TestingT, e1 any, e2 any, msg string, args ...any)    {}
func Greater(t TestingT, e1 any, e2 any, msgAndArgs ...any)               {}
func Greaterf(t TestingT, e1 any, e2 any, msg string, args ...any)        {}
func GreaterOrEqual(t TestingT, e1 any, e2 any, msgAndArgs ...any)        {}
func GreaterOrEqualf(t TestingT, e1 any, e2 any, msg string, args ...any) {}

func (a *Assertions) Eventually(cond func() bool, waitFor, tick time.Duration, msgAndArgs ...any) {}
func (a *Assertions) Less(e1 any, e2 any, msgAndArgs ...any)                                      {}
func (a *Assertions) Lessf(e1 any, e2 any, msg string, args ...any)           {}
func (a *Assertions) LessOrEqual(e1 any, e2 any, msgAndArgs ...any)           {}
func (a *Assertions) LessOrEqualf(e1 any, e2 any, msg string, args ...any)    {}
func (a *Assertions) Greater(e1 any, e2 any, msgAndArgs ...any)               {}
func (a *Assertions) Greaterf(e1 any, e2 any, msg string, args ...any)        {}
func (a *Assertions) GreaterOrEqual(e1 any, e2 any, msgAndArgs ...any)        {}
func (a *Assertions) GreaterOrEqualf(e1 any, e2 any, msg string, args ...any) {}
