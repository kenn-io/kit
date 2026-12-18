package embedgpu

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLinuxDependenciesExcludePurego(t *testing.T) {
	t.Setenv("GOOS", "linux")
	t.Setenv("CGO_ENABLED", "0")
	cmd := exec.CommandContext(t.Context(), "go", "list", "-f", "{{join .Deps \"\\n\"}}", "./embedlocal", "./embedlocal/embedassets", "./embedlocal/embedgpu")
	cmd.Dir = "../.."
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)
	for dependency := range strings.FieldsSeq(string(output)) {
		assert.NotEqual(t, "github.com/ebitengine/purego", dependency)
	}
}
