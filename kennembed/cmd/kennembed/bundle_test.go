package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedconfig"
	"go.kenn.io/kit/embedlocal"
	"go.kenn.io/kit/internal/embedassets"
	"go.kenn.io/kit/internal/embedtest"
	"go.kenn.io/kit/provenance"
	"go.kenn.io/kit/selfupdate"
)

// CI supplies the final release archive for the runner's platform. The test
// extracts it as the installer does and runs it from a fresh directory, which
// catches missing companion libraries, packaging mistakes, and
// executable-relative lookup failures that model-only parity misses.
func TestBundleNativeParity(t *testing.T) {
	archive, dir := os.Getenv("KIT_EMBED_TEST_ARCHIVE"), os.Getenv("KIT_EMBED_TEST_DIR")
	if archive == "" || dir == "" {
		t.Skip("native bundle fixture is unset")
	}
	bundle := t.TempDir()
	if strings.HasSuffix(archive, ".zip") {
		require.NoError(t, selfupdate.ExtractZip(archive, bundle))
	} else {
		require.NoError(t, selfupdate.ExtractTarGz(archive, bundle))
	}
	executable := filepath.Join(bundle, embedassets.ExecutableName())
	t.Run("provenance", func(t *testing.T) {
		tag := os.Getenv("RELEASE_TAG")
		if tag == "" {
			t.Skip("not a bundle workflow build")
		}
		source, err := time.Parse(time.RFC3339, os.Getenv("KIT_EMBED_TEST_SOURCE_TIME"))
		require.NoError(t, err)
		require.NoError(t, provenance.Check(t.Context(), executable, []string{"--version-json"}, provenance.Info{
			SchemaVersion: provenance.SchemaVersion,
			Version:       strings.TrimPrefix(tag, "kennembed/v"),
			Commit:        os.Getenv("GITHUB_SHA"),
			SourceTime:    source,
			Distribution:  os.Getenv("RELEASE_DISTRIBUTION"),
		}))
	})
	t.Run("inference", func(t *testing.T) {
		runNativeBundle(t, bundle, executable, dir)
	})
}

func runNativeBundle(t *testing.T, bundle, executable, dir string) {
	t.Helper()
	for _, name := range embedassets.NativeFiles() {
		require.FileExists(t, filepath.Join(bundle, name))
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	args := []string{"--data-dir", dir}
	// Name CI's staged nomic GGUF so the test needs no download.
	textModel := embedassets.TextModel
	if staged := filepath.Join(dir, "nomic-embed-text-v1.5.f16.gguf"); fileExists(staged) {
		textModel = staged
	}
	command := exec.CommandContext(ctx, executable, args...)
	command.Dir = t.TempDir()
	stderr, err := command.StderrPipe()
	require.NoError(t, err)
	require.NoError(t, command.Start())

	drained := make(chan struct{})
	defer func() { cancel(); _ = command.Wait(); <-drained }()
	scanner := bufio.NewScanner(stderr)
	var endpoint string
	for scanner.Scan() {
		if strings.HasPrefix(scanner.Text(), "http://") {
			endpoint = scanner.Text()
			break
		}
	}
	go func() { _, _ = io.Copy(io.Discard, stderr); close(drained) }()
	require.NotEmpty(t, endpoint, "bundle exited before publishing its endpoint")
	client, err := embedclient.New(embedclient.Options{
		Model:      embedconfig.Model{Name: textModel, Dimensions: 768, Metric: embedconfig.MetricCosine, Normalization: embedconfig.NormalizationNone},
		Deployment: embedconfig.Deployment{BaseURL: endpoint},
	})
	require.NoError(t, err)

	sample := embedtest.Load(t, "../../embedserver/testdata/ollama.json")[0]
	actual, err := client.EncodeFunc(embedconfig.RoleQuery)(ctx, []string{sample.Input})
	require.NoError(t, err)
	require.Len(t, actual, 1)
	sample.AssertParity(t, actual[0])
	discovered, err := embedlocal.Endpoint(ctx, embedlocal.Options{DataDir: dir, Model: embedlocal.FaceModel})
	require.NoError(t, err)
	assert.Equal(t, endpoint, discovered)
	photo, err := os.ReadFile(filepath.Join(dir, "faces", "commons-armstrong-gemini8.jpg"))
	require.NoError(t, err)
	faces, err := client.EmbedFaces(ctx, photo, []embedclient.FaceBox{
		{X: .58, Y: 0, Width: .36, Height: .27},
	})
	require.NoError(t, err)
	require.Len(t, faces.Data, 1)
	require.NotNil(t, faces.Data[0].Embedding)
	if runtime.GOOS == "windows" {
		// Inspect the live process, so installed system copies cannot mask a missing
		// app-local dependency in the bundle under test.
		script := fmt.Sprintf("(Get-Process -Id %d).Modules | ForEach-Object { $_.FileName }", command.Process.Pid)
		output, err := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-Command", script).CombinedOutput()
		require.NoError(t, err, string(output))
		for _, name := range embedassets.ORTNativeFiles() {
			assert.Contains(t, strings.ToLower(string(output)), strings.ToLower(filepath.Join(filepath.Dir(executable), name)))
		}
	}
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
