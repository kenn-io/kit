package embedassets

import (
	"cmp"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"go.kenn.io/kit/fsname"
	"go.kenn.io/kit/pathresolve"
)

const (
	// OllamaPrefix introduces an explicit Ollama store model selector
	// ("ollama:<name>[:tag]") so Ollama names never collide with Hugging Face
	// references or the built-in default text alias.
	OllamaPrefix = "ollama:"

	ollamaDefaultHost      = "registry.ollama.ai"
	ollamaV2CanonicalHost  = "ollama.com"
	ollamaDefaultNamespace = "library"
	ollamaDefaultTag       = "latest"

	ollamaMediaTypeManifest     = "application/vnd.docker.distribution.manifest.v2+json"
	ollamaMediaTypeManifestList = "application/vnd.ollama.manifest.list.v2+json"
	ollamaMediaTypeModel        = "application/vnd.ollama.image.model"
	ollamaMediaTypeAdapter      = "application/vnd.ollama.image.adapter"
	ollamaMediaTypeTensor       = "application/vnd.ollama.image.tensor"
)

var (
	ollamaDigestPattern       = regexp.MustCompile(`^sha256[:-][0-9a-fA-F]{64}$`)
	ollamaBlobFilenamePattern = regexp.MustCompile(`^sha256-[0-9a-fA-F]{64}$`)
	ggufMagic                 = [4]byte{'G', 'G', 'U', 'F'}
)

// ValidateGGUFFile checks that path refers to a regular file whose first four
// bytes are the GGUF magic header ("GGUF"). It does not check file extension so
// extensionless blobs (such as Ollama's sha256-* blobs) load cleanly.
func ValidateGGUFFile(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	var magic [4]byte
	if _, err := io.ReadFull(f, magic[:]); err != nil {
		return fmt.Errorf("%s is not a GGUF file: %w", path, err)
	}
	if magic != ggufMagic {
		return fmt.Errorf("%s is not a GGUF file (missing GGUF magic header)", path)
	}
	return nil
}

// IsOllamaRef reports whether name uses the explicit "ollama:" prefix.
func IsOllamaRef(name string) bool {
	return strings.HasPrefix(name, OllamaPrefix)
}

// OllamaModelsDir returns the local Ollama model store directory, honoring
// OLLAMA_MODELS (matching Ollama's envconfig.Models, including trimming outer
// quotes) and falling back to ~/.ollama/models. It never creates directories.
func OllamaModelsDir() (string, error) {
	if s := strings.Trim(strings.TrimSpace(os.Getenv("OLLAMA_MODELS")), `"'`); s != "" {
		return s, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".ollama", "models"), nil
}

// OllamaName is a parsed Ollama model reference mirroring
// github.com/ollama/ollama/types/model.Name.
type OllamaName struct {
	Host      string
	Namespace string
	Model     string
	Tag       string
}

const ollamaMissingPart = "!MISSING!"

// ParseOllamaName parses an Ollama model name (with or without the "ollama:"
// prefix) using Ollama's exact parsing and defaulting rules
// (host=registry.ollama.ai, namespace=library, tag=latest).
func ParseOllamaName(raw string) (OllamaName, error) {
	s := strings.TrimPrefix(raw, OllamaPrefix)
	n := parseOllamaNameBare(s)
	n.Host = cmp.Or(n.Host, ollamaDefaultHost)
	n.Namespace = cmp.Or(n.Namespace, ollamaDefaultNamespace)
	n.Tag = cmp.Or(n.Tag, ollamaDefaultTag)
	if !n.isValid() {
		return OllamaName{}, fmt.Errorf("invalid Ollama model name %q", raw)
	}
	return n, nil
}

func parseOllamaNameBare(s string) OllamaName {
	var n OllamaName
	var promised bool

	if strings.LastIndex(s, ":") > strings.LastIndex(s, "/") {
		s, n.Tag, _ = ollamaCutPromised(s, ":")
	}
	s, n.Model, promised = ollamaCutPromised(s, "/")
	if !promised {
		n.Model = s
		return n
	}
	s, n.Namespace, promised = ollamaCutPromised(s, "/")
	if !promised {
		n.Namespace = s
		return n
	}
	if _, host, ok := strings.Cut(s, "://"); ok {
		n.Host = host
	} else {
		n.Host = s
	}
	return n
}

func ollamaCutPromised(s, sep string) (before, after string, ok bool) {
	b, a, found := strings.CutLast(s, sep)
	if !found {
		return s, "", false
	}
	return cmp.Or(b, ollamaMissingPart), cmp.Or(a, ollamaMissingPart), true
}

func (n OllamaName) isValid() bool {
	// Namespace, model and tag become path elements of the manifest path, so
	// they must also be portable names: no device names such as CON and no
	// trailing dots. The host is excluded because legacy stores keep
	// "localhost:5000" as a directory name on Unix.
	return isValidOllamaPart("host", n.Host) &&
		isValidOllamaPart("namespace", n.Namespace) && fsname.Check(n.Namespace) == nil &&
		isValidOllamaPart("model", n.Model) && fsname.Check(n.Model) == nil &&
		isValidOllamaPart("tag", n.Tag) && fsname.Check(n.Tag) == nil
}

func isValidOllamaPart(kind, s string) bool {
	maxLen := 80
	if kind == "host" {
		maxLen = 350
	}
	if len(s) < 1 || len(s) > maxLen {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if i == 0 {
			if !isOllamaAlnumOrUnderscore(c) {
				return false
			}
			continue
		}
		switch c {
		case '_', '-':
		case '.':
			if kind == "namespace" {
				return false
			}
		case ':':
			if kind != "host" {
				return false
			}
		default:
			if !isOllamaAlnumOrUnderscore(c) {
				return false
			}
		}
	}
	return true
}

func isOllamaAlnumOrUnderscore(c byte) bool {
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_'
}

func (n OllamaName) legacyFilepath() string {
	return filepath.Join(n.Host, n.Namespace, n.Model, n.Tag)
}

func (n OllamaName) v2Filepath() string {
	host := n.Host
	if isOllamaDefaultPublicHost(host) {
		host = ollamaV2CanonicalHost
	}
	host = strings.ReplaceAll(host, ":", "%3A")
	return filepath.Join(host, n.Namespace, n.Model, n.Tag)
}

func isOllamaDefaultPublicHost(host string) bool {
	return strings.EqualFold(host, ollamaDefaultHost) || strings.EqualFold(host, ollamaV2CanonicalHost)
}

type ollamaLayer struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
	Size      int64  `json:"size"`
}

type ollamaManifest struct {
	SchemaVersion int              `json:"schemaVersion"`
	MediaType     string           `json:"mediaType"`
	Config        ollamaLayer      `json:"config"`
	Layers        []ollamaLayer    `json:"layers"`
	Runner        string           `json:"runner"`
	Format        string           `json:"format"`
	Digest        string           `json:"digest"`
	Manifests     []ollamaManifest `json:"manifests"`
}

// ResolveOllamaModel resolves an "ollama:<name>[:tag]" reference directly from
// the local Ollama store at modelsDir (or OllamaModelsDir() when modelsDir is
// empty) without writing to, locking, or copying into the store. It returns the
// absolute path to the verified GGUF model blob.
func ResolveOllamaModel(modelsDir, ref string) (string, error) {
	name, err := ParseOllamaName(ref)
	if err != nil {
		return "", err
	}
	if modelsDir == "" {
		modelsDir, err = OllamaModelsDir()
		if err != nil {
			return "", fmt.Errorf("locate Ollama models directory: %w", err)
		}
	}
	manifestPath, err := findOllamaManifestPath(modelsDir, name)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("ollama model %q not found in %s; set OLLAMA_MODELS if Ollama stores its models elsewhere", strings.TrimPrefix(ref, OllamaPrefix), modelsDir)
		}
		return "", err
	}
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		return "", fmt.Errorf("read Ollama manifest %s: %w", manifestPath, err)
	}
	var mf ollamaManifest
	if err := json.Unmarshal(data, &mf); err != nil {
		return "", fmt.Errorf("parse Ollama manifest %s: %w", manifestPath, err)
	}
	selected, err := selectOllamaGGUFManifest(modelsDir, &mf, ref)
	if err != nil {
		return "", err
	}
	if strings.EqualFold(selected.Format, "safetensors") || strings.EqualFold(selected.Runner, "mlx") {
		return "", fmt.Errorf("ollama model %q uses %s/%s weights, not GGUF", strings.TrimPrefix(ref, OllamaPrefix), cmp.Or(selected.Format, "non-GGUF"), cmp.Or(selected.Runner, "unknown"))
	}
	var modelDigest string
	hasTensorLayer := false
	for _, layer := range selected.Layers {
		switch layer.MediaType {
		case ollamaMediaTypeAdapter:
			return "", fmt.Errorf("ollama model %q includes an adapter layer (%s), which is not supported", strings.TrimPrefix(ref, OllamaPrefix), ollamaMediaTypeAdapter)
		case ollamaMediaTypeModel:
			if modelDigest == "" {
				modelDigest = layer.Digest
			}
		case ollamaMediaTypeTensor:
			hasTensorLayer = true
		}
	}
	if modelDigest == "" {
		if hasTensorLayer {
			return "", fmt.Errorf("ollama model %q uses safetensors/tensor layers, not GGUF", strings.TrimPrefix(ref, OllamaPrefix))
		}
		return "", fmt.Errorf("ollama model %q has no GGUF model layer (%s)", strings.TrimPrefix(ref, OllamaPrefix), ollamaMediaTypeModel)
	}
	blobPath, err := ollamaBlobPath(modelsDir, modelDigest)
	if err != nil {
		return "", fmt.Errorf("ollama model %q: %w", strings.TrimPrefix(ref, OllamaPrefix), err)
	}
	if err := ValidateGGUFFile(blobPath); err != nil {
		return "", fmt.Errorf("ollama model %q model blob is not GGUF: %w", strings.TrimPrefix(ref, OllamaPrefix), err)
	}
	return filepath.Abs(blobPath)
}

func selectOllamaGGUFManifest(modelsDir string, mf *ollamaManifest, ref string) (*ollamaManifest, error) {
	if mf.MediaType != ollamaMediaTypeManifestList {
		return mf, nil
	}
	// Prefer llamacpp/ggml/gguf child manifests; skip MLX/safetensors.
	for _, wantRunner := range []string{"llamacpp", "ggml", ""} {
		for i := range mf.Manifests {
			child := mf.Manifests[i]
			if child.MediaType != "" && child.MediaType != ollamaMediaTypeManifest {
				continue
			}
			runner := strings.ToLower(strings.TrimSpace(child.Runner))
			format := strings.ToLower(strings.TrimSpace(child.Format))
			if format == "safetensors" || runner == "mlx" {
				continue
			}
			if wantRunner != "" && runner != wantRunner {
				continue
			}
			if wantRunner == "" && format != "gguf" && runner != "" {
				continue
			}
			if child.Digest != "" && len(child.Layers) == 0 {
				blobPath, err := ollamaBlobPath(modelsDir, child.Digest)
				if err != nil {
					continue
				}
				raw, err := os.ReadFile(blobPath)
				if err != nil {
					continue
				}
				var resolved ollamaManifest
				if err := json.Unmarshal(raw, &resolved); err != nil {
					continue
				}
				if resolved.Runner == "" {
					resolved.Runner = child.Runner
				}
				if resolved.Format == "" {
					resolved.Format = child.Format
				}
				return &resolved, nil
			}
			return &child, nil
		}
	}
	return nil, fmt.Errorf("ollama model %q has no GGUF manifest in manifest list (only non-GGUF formats such as safetensors/MLX)", strings.TrimPrefix(ref, OllamaPrefix))
}

func findOllamaManifestPath(modelsDir string, name OllamaName) (string, error) {
	// 1. Check v2 layout: manifests-v2/<host>/<namespace>/<model>/<tag>
	v2Path := filepath.Join(modelsDir, "manifests-v2", name.v2Filepath())
	var err error
	if runtime.GOOS == "windows" {
		_, err = pathresolve.EvalSymlinks(v2Path)
	} else {
		_, err = os.Stat(v2Path)
	}
	if err == nil {
		return v2Path, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}

	// 2. Check legacy layout: manifests/<host>/<namespace>/<model>/<tag>
	candidates := []OllamaName{name}
	if isOllamaDefaultPublicHost(name.Host) {
		alt := name
		if strings.EqualFold(name.Host, ollamaDefaultHost) {
			alt.Host = ollamaV2CanonicalHost
		} else {
			alt.Host = ollamaDefaultHost
		}
		candidates = append(candidates, alt)
	}
	for _, cand := range candidates {
		if runtime.GOOS == "windows" && strings.Contains(cand.Host, ":") {
			continue
		}
		p := filepath.Join(modelsDir, "manifests", cand.legacyFilepath())
		if _, statErr := os.Stat(p); statErr == nil {
			return p, nil
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return "", statErr
		}
	}
	return "", os.ErrNotExist
}

func ollamaBlobPath(modelsDir, digest string) (string, error) {
	if !ollamaDigestPattern.MatchString(digest) {
		return "", fmt.Errorf("invalid Ollama blob digest %q", digest)
	}
	filename := strings.ToLower(strings.Replace(digest, ":", "-", 1))
	if !ollamaBlobFilenamePattern.MatchString(filename) {
		return "", fmt.Errorf("invalid Ollama blob filename %q", filename)
	}
	return filepath.Join(modelsDir, "blobs", filename), nil
}
