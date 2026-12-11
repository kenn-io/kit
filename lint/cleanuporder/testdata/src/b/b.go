package b

import "testing"

func Start(t *testing.T, resource any) {
	t.Cleanup(func() { _ = resource })
}
