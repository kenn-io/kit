//go:build linux || darwin

package embedserver

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLibrarySymbolErrorsIdentifyTheMissingSymbol(t *testing.T) {
	compiler, err := exec.LookPath("cc")
	if err != nil {
		t.Skip("C compiler required for the library fixture")
	}
	dir := t.TempDir()
	source := filepath.Join(dir, "empty.c")
	library := filepath.Join(dir, "empty.so")
	require.NoError(t, os.WriteFile(source, []byte("int unrelated(void) { return 0; }\n"), 0o600))
	out, err := exec.CommandContext(t.Context(), compiler, "-shared", "-fPIC", "-o", library, source).CombinedOutput()
	require.NoError(t, err, "%s", out)
	handle, err := openLibrary(library)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, closeLibrary(handle)) })

	var workers sync.WaitGroup
	failures := make(chan string, 16)
	for i := range 16 {
		workers.Go(func() {
			name := fmt.Sprintf("missing_symbol_%d", i)
			for range 1000 {
				_, err := librarySymbol(handle, name)
				if err == nil || !strings.Contains(err.Error(), name) {
					failures <- fmt.Sprintf("lookup %s: %v", name, err)
					return
				}
			}
		})
	}
	workers.Wait()
	close(failures)
	var errors []string
	for failure := range failures {
		errors = append(errors, failure)
	}
	require.Empty(t, errors)
}
