package embedassets

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/hometest"
)

func TestParseOllamaName(t *testing.T) {
	for _, tc := range []struct {
		raw       string
		want      OllamaName
		wantError bool
	}{
		{
			raw:  "ollama:nomic-embed-text",
			want: OllamaName{Host: "registry.ollama.ai", Namespace: "library", Model: "nomic-embed-text", Tag: "latest"},
		},
		{
			raw:  "ollama:nomic-embed-text:v1.5",
			want: OllamaName{Host: "registry.ollama.ai", Namespace: "library", Model: "nomic-embed-text", Tag: "v1.5"},
		},
		{
			raw:  "ollama:user/my-embed:q8_0",
			want: OllamaName{Host: "registry.ollama.ai", Namespace: "user", Model: "my-embed", Tag: "q8_0"},
		},
		{
			raw:  "ollama:hf.co/nomic-ai/nomic-embed-text-v1.5-GGUF:F16",
			want: OllamaName{Host: "hf.co", Namespace: "nomic-ai", Model: "nomic-embed-text-v1.5-GGUF", Tag: "F16"},
		},
		{
			raw:  "ollama:hf.co/nomic-ai/nomic-embed-text-v1.5-GGUF",
			want: OllamaName{Host: "hf.co", Namespace: "nomic-ai", Model: "nomic-embed-text-v1.5-GGUF", Tag: "latest"},
		},
		{
			raw:  "ollama:localhost:5000/org/embed:latest",
			want: OllamaName{Host: "localhost:5000", Namespace: "org", Model: "embed", Tag: "latest"},
		},
		{raw: "ollama:", wantError: true},
		{raw: "ollama:nomic-embed-text:", wantError: true},
		{raw: "ollama:/bad", wantError: true},
		{raw: "ollama:../escape", wantError: true},
		{raw: "ollama:ns.dot/model", wantError: true},
		// These parts become manifest path elements; Windows reserves device names.
		{raw: "ollama:CON", wantError: true},
		{raw: "ollama:aux/model", wantError: true},
		{raw: "ollama:model:nul", wantError: true},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			got, err := ParseOllamaName(tc.raw)
			if tc.wantError {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestResolveOllamaModelStore(t *testing.T) {
	store := t.TempDir()
	blobsDir := filepath.Join(store, "blobs")
	require.NoError(t, os.MkdirAll(blobsDir, 0o700))

	writeBlob := func(content []byte) (digest, path string) {
		sum := sha256.Sum256(content)
		hexSum := hex.EncodeToString(sum[:])
		path = filepath.Join(blobsDir, "sha256-"+hexSum)
		require.NoError(t, os.WriteFile(path, content, 0o600))
		return "sha256:" + hexSum, path
	}

	writeManifest := func(relPath string, mf ollamaManifest) {
		p := filepath.Join(store, relPath)
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o700))
		data, err := json.Marshal(mf)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(p, data, 0o600))
	}

	ggufDigest, ggufBlobPath := writeBlob([]byte("GGUF\x03\x00\x00\x00fake-gguf-payload"))
	nonGGUFDigest, _ := writeBlob([]byte("SAFETENSORS_NOT_GGUF"))

	// 1. Legacy manifest with implicit :latest tag.
	writeManifest(filepath.Join("manifests", "registry.ollama.ai", "library", "nomic-embed-text", "latest"), ollamaManifest{
		SchemaVersion: 2,
		MediaType:     ollamaMediaTypeManifest,
		Layers: []ollamaLayer{
			{MediaType: ollamaMediaTypeModel, Digest: ggufDigest, Size: 24},
		},
	})
	// 2. hf.co namespaced manifest under manifests-v2.
	writeManifest(filepath.Join("manifests-v2", "hf.co", "nomic-ai", "nomic-embed-text-v1.5-GGUF", "F16"), ollamaManifest{
		SchemaVersion: 2,
		MediaType:     ollamaMediaTypeManifest,
		Layers: []ollamaLayer{
			{MediaType: ollamaMediaTypeModel, Digest: ggufDigest, Size: 24},
		},
	})
	// 3. Non-GGUF safetensors/tensor-layer model.
	writeManifest(filepath.Join("manifests", "registry.ollama.ai", "library", "mlx-only", "latest"), ollamaManifest{
		SchemaVersion: 2,
		MediaType:     ollamaMediaTypeManifest,
		Runner:        "mlx",
		Format:        "safetensors",
		Layers: []ollamaLayer{
			{MediaType: ollamaMediaTypeTensor, Digest: nonGGUFDigest, Size: 20},
		},
	})
	// 4. Model layer whose blob does not have GGUF magic bytes.
	writeManifest(filepath.Join("manifests", "registry.ollama.ai", "library", "corrupt-blob", "latest"), ollamaManifest{
		SchemaVersion: 2,
		MediaType:     ollamaMediaTypeManifest,
		Layers: []ollamaLayer{
			{MediaType: ollamaMediaTypeModel, Digest: nonGGUFDigest, Size: 20},
		},
	})
	// 5. Manifest list with both MLX and llamacpp GGUF children.
	childBytes, err := json.Marshal(ollamaManifest{
		SchemaVersion: 2,
		MediaType:     ollamaMediaTypeManifest,
		Runner:        "llamacpp",
		Format:        "gguf",
		Layers:        []ollamaLayer{{MediaType: ollamaMediaTypeModel, Digest: ggufDigest, Size: 24}},
	})
	require.NoError(t, err)
	childDigest, _ := writeBlob(childBytes)
	writeManifest(filepath.Join("manifests-v2", "ollama.com", "library", "dual-runner", "latest"), ollamaManifest{
		SchemaVersion: 2,
		MediaType:     ollamaMediaTypeManifestList,
		Manifests: []ollamaManifest{
			{MediaType: ollamaMediaTypeManifest, Runner: "mlx", Format: "safetensors", Digest: nonGGUFDigest},
			{MediaType: ollamaMediaTypeManifest, Runner: "llamacpp", Format: "gguf", Digest: childDigest},
		},
	})

	t.Setenv("OLLAMA_MODELS", store)

	// Default tag ("latest") and explicit tag resolve to the blob in place.
	got, err := ResolveOllamaModel("", "ollama:nomic-embed-text")
	require.NoError(t, err)
	assert.Equal(t, ggufBlobPath, got)

	got, err = ResolveOllamaModel("", "ollama:nomic-embed-text:latest")
	require.NoError(t, err)
	assert.Equal(t, ggufBlobPath, got)

	// hf.co registry + manifests-v2 layout.
	got, err = ResolveOllamaModel("", "ollama:hf.co/nomic-ai/nomic-embed-text-v1.5-GGUF:F16")
	require.NoError(t, err)
	assert.Equal(t, ggufBlobPath, got)

	// Manifest list picks the GGUF/llamacpp child over MLX/safetensors.
	got, err = ResolveOllamaModel("", "ollama:dual-runner")
	require.NoError(t, err)
	assert.Equal(t, ggufBlobPath, got)

	// Missing model returns clear error.
	_, err = ResolveOllamaModel("", "ollama:does-not-exist")
	require.ErrorContains(t, err, "not found")

	// Non-GGUF safetensors/MLX model is rejected.
	_, err = ResolveOllamaModel("", "ollama:mlx-only")
	require.ErrorContains(t, err, "not GGUF")

	// Corrupt/non-GGUF blob is rejected by magic check.
	_, err = ResolveOllamaModel("", "ollama:corrupt-blob")
	require.ErrorContains(t, err, "not GGUF")

	// Model with an adapter layer must be refused instead of silently serving the base model.
	adapterDigest, _ := writeBlob([]byte("GGUF\x03\x00\x00\x00fake-adapter"))
	writeManifest(filepath.Join("manifests", "registry.ollama.ai", "library", "tuned", "latest"), ollamaManifest{
		SchemaVersion: 2,
		MediaType:     ollamaMediaTypeManifest,
		Layers: []ollamaLayer{
			{MediaType: ollamaMediaTypeModel, Digest: ggufDigest, Size: 24},
			{MediaType: ollamaMediaTypeAdapter, Digest: adapterDigest, Size: 20},
		},
	})
	_, err = ResolveOllamaModel("", "ollama:tuned")
	require.ErrorContains(t, err, "adapter")
}

func TestOllamaModelsDirTrimsQuotes(t *testing.T) {
	home := hometest.Isolate(t)
	defaultDir := filepath.Join(home, ".ollama", "models")

	for _, tc := range []struct {
		name string
		env  string
		want string
	}{
		{name: "double quoted", env: `"/srv/ollama/models"`, want: "/srv/ollama/models"},
		{name: "single quoted", env: `'/srv/ollama/models'`, want: "/srv/ollama/models"},
		{name: "quoted with internal spaces", env: `  "/srv/my models/ollama"  `, want: "/srv/my models/ollama"},
		{name: "quoted empty falls back to home", env: `""`, want: defaultDir},
		{name: "single quoted empty falls back to home", env: `''`, want: defaultDir},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("OLLAMA_MODELS", tc.env)
			got, err := OllamaModelsDir()
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestValidateGGUFFileExtensionless(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "sha256-deadbeef")
	require.NoError(t, os.WriteFile(good, []byte("GGUF\x03\x00\x00\x00"), 0o600))
	require.NoError(t, ValidateGGUFFile(good))

	bad := filepath.Join(dir, "model.gguf")
	require.NoError(t, os.WriteFile(bad, []byte("NOTG\x00\x00\x00\x00"), 0o600))
	require.ErrorContains(t, ValidateGGUFFile(bad), "not a GGUF file")
}

func TestCopyVerifiedAssetFromSourceDir(t *testing.T) {
	src := t.TempDir()
	dst := t.TempDir()
	content := []byte("verified-offline-payload")
	sum := sha256.Sum256(content)
	asset := Asset{
		Name:   "yunet.onnx",
		URL:    "https://example.invalid/models/face_detection_yunet_2023mar.onnx",
		Digest: hex.EncodeToString(sum[:]),
		Size:   int64(len(content)),
	}

	// Missing file returns MissingSourceAssetsError listing upstream filename and URL.
	err := CopyVerifiedAsset(t.Context(), src, dst, asset, nil)
	var missingErr *MissingSourceAssetsError
	require.ErrorAs(t, err, &missingErr)
	assert.Contains(t, err.Error(), "face_detection_yunet_2023mar.onnx")
	assert.Contains(t, err.Error(), asset.URL)

	// Wrong digest in sourceDir is rejected without publishing.
	upstreamPath := filepath.Join(src, "face_detection_yunet_2023mar.onnx")
	require.NoError(t, os.WriteFile(upstreamPath, []byte("tampered-offline-payload"), 0o600))
	err = CopyVerifiedAsset(t.Context(), src, dst, asset, nil)
	require.ErrorContains(t, err, "SHA-256 mismatch")
	assert.NoFileExists(t, filepath.Join(dst, asset.Name))

	// Exact verified file under upstream name succeeds and publishes under asset.Name.
	require.NoError(t, os.WriteFile(upstreamPath, content, 0o600))
	require.NoError(t, CopyVerifiedAsset(t.Context(), src, dst, asset, nil))
	got, err := os.ReadFile(filepath.Join(dst, asset.Name))
	require.NoError(t, err)
	assert.Equal(t, content, got)
}
