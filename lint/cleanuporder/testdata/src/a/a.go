package a

import "testing"

type otherAgent struct{ path string }

func newOtherAgent(t *testing.T) *otherAgent { t.Cleanup(func() {}); return &otherAgent{} }
func ordinary(t *testing.T)                  { a := newOtherAgent(t); a.path = t.TempDir() }
