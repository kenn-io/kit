package agentmcp

import "testing"

func TestTOMLValue(t *testing.T) {
	value, err := TOMLValue(map[string]any{"args": []any{"run", int64(2)}, "enabled": true})
	if err != nil {
		t.Fatal(err)
	}
	if got := value.X.String(); got != `{args = ["run", 2], enabled = true}` {
		t.Fatal(got)
	}
}
