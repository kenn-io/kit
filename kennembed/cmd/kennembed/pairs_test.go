package main

import (
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/kennembed/embedserver"
)

func TestResolveConfiguredPair(t *testing.T) {
	dir := filepath.Join(isolate(t), ".kenn")
	t.Chdir(t.TempDir())
	file := filepath.Join(dir, "kennembed.toml")
	text, vision := "GGUF text", "vision"
	writeConfig(t, filepath.Join(dir, "Text.GGUF"), text)
	writeConfig(t, filepath.Join(dir, "vision.onnx"), vision)
	body := fmt.Sprintf(`[[model_pairs]]
name="photos.v1"
recipe="nomic-768-v1"
text="./Text.GGUF"
text_sha256="%x"
vision="./vision.onnx"
vision_sha256="%x"
`, sha256.Sum256([]byte(text)), sha256.Sum256([]byte(vision)))
	writeConfig(t, file, body+strings.Replace(body, "photos.v1", "photos.v2", 1))
	resolve := func(path string) string {
		t.Helper()
		code, out, stderr := execute(t, []string{"--config", path, "--offline", "--resolve-model", "photos.v1"}, nil)
		require.Equal(t, 0, code, stderr)
		require.Regexp(t, `^photos\.v1@[0-9a-f]{64}$`, strings.TrimSpace(out))
		return out
	}
	first := resolve(file)
	t.Run("split GGUF is only valid for standalone text", func(t *testing.T) {
		shard := "Text-00001-of-00002.gguf"
		writeConfig(t, filepath.Join(dir, shard), text)
		config := filepath.Join(dir, "split.toml")
		writeConfig(t, config, strings.Replace(body, "Text.GGUF", shard, 1))
		code, out, stderr := execute(t, []string{"--config", config, "--offline", "--resolve-model", "photos.v1"}, nil)
		require.Equal(t, 1, code, stderr)
		require.Empty(t, out)
		require.Contains(t, stderr, "single-file GGUF")
	})
	v := viper.New()
	v.SetConfigFile(file)
	require.NoError(t, v.ReadInConfig())
	saved := filepath.Join(dir, "saved.toml")
	require.NoError(t, v.SafeWriteConfigAs(saved))
	require.Equal(t, first, resolve(saved))

	writeConfig(t, filepath.Join(dir, "other.onnx"), vision)
	writeConfig(t, file, strings.Replace(body, "vision.onnx", "other.onnx", 1))
	require.Equal(t, first, resolve(file))
	writeConfig(t, filepath.Join(dir, "other.onnx"), text)
	code, out, stderr := execute(t, []string{"--offline", "--resolve-model", "photos.v1"}, nil)
	require.Equal(t, 1, code)
	require.Empty(t, out)
	require.Contains(t, stderr, "SHA-256")
	moved := strings.Replace(body, "vision.onnx", "other.onnx", 1)
	hash := func(s string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }
	writeConfig(t, file, strings.Replace(moved, hash(vision), hash(text), 1))
	require.NotEqual(t, first, resolve(file))

	for title, bad := range map[string]string{
		"typo":           body + "visoin='oops'\n",
		"missing vision": strings.Replace(body, "./vision.onnx", "", 1),
		"duplicate":      body + body,
		"built-in":       strings.Replace(body, "photos.v1", "nomic-embed-multimodal-v1.5", 1),
		"text alias":     strings.Replace(body, "photos.v1", "nomic-embed-text", 1),
		"face alias":     strings.Replace(body, "photos.v1", "auraface-v1", 1),
		"bad hash":       strings.Replace(body, "sha256=\"", "sha256=\"bad", 1),
		"wrong recipe":   strings.Replace(body, "nomic-768-v1", "unsupported", 1),
	} {
		t.Run(title, func(t *testing.T) {
			writeConfig(t, file, bad)
			code, _, stderr := execute(t, nil, capture(new(embedserver.Options)))
			require.Equal(t, 2, code, stderr)
		})
	}
}
