package embedassets

import (
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/kit/internal/embedgpu"
)

// GPUPack describes one independently verified native runtime. Its core and
// dependencies load only in a worker, never alongside another ORT version.
type GPUPack struct {
	Name       string  `json:"name"`
	GOOS       string  `json:"goos"`
	GOARCH     string  `json:"goarch"`
	Asset      Asset   `json:"asset"`
	Library    string  `json:"library"`
	APIVersion uint32  `json:"api_version"`
	Files      []Asset `json:"files"`
}

// GPUPackManifest is assembled with the release archives, without changing the
// consumer's BundleTag until the reviewed release is published.
type GPUPackManifest struct {
	Schema int       `json:"schema"`
	Packs  []GPUPack `json:"packs"`
}

// GPUSelection records the hardware probe and the installed candidate packs.
type GPUSelection struct {
	Schema int             `json:"schema"`
	Probe  embedgpu.Report `json:"probe"`
	Packs  []GPUPack       `json:"packs"`
}

// GPUPackManifestName is the release-generated runtime catalog beside kennembed.
const GPUPackManifestName = "gpu-packs.json"

func validPackName(name string) bool {
	if name == "" || strings.Trim(name, "abcdefghijklmnopqrstuvwxyz0123456789-") != "" {
		return false
	}
	return !strings.HasPrefix(name, "-")
}

// ReadGPUPacks reads release metadata without loading any native code.
func ReadGPUPacks(bundle string) (GPUPackManifest, error) {
	var manifest GPUPackManifest
	data, err := os.ReadFile(filepath.Join(bundle, GPUPackManifestName))
	if err != nil {
		return manifest, err
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		return manifest, err
	}
	if manifest.Schema != embedgpu.Schema {
		return manifest, fmt.Errorf("unsupported GPU manifest schema %d", manifest.Schema)
	}
	for _, pack := range manifest.Packs {
		if err := pack.Validate(); err != nil {
			return manifest, err
		}
	}
	return manifest, nil
}

// Validate rejects incomplete metadata and paths outside a pack's directory.
func (p GPUPack) Validate() error {
	if !validPackName(p.Name) || p.Library == "" || filepath.Base(p.Library) != p.Library ||
		p.APIVersion < 22 || p.APIVersion > 24 || p.GOOS == "" || p.GOARCH == "" || len(p.Files) == 0 {
		return errors.New("invalid GPU pack metadata")
	}
	if p.Asset.Name != "" && (filepath.Base(p.Asset.Name) != p.Asset.Name || strings.ContainsAny(p.Asset.Name, "/\\:") || p.Asset.Size <= 0 || !validPackDigest(p.Asset.Digest)) {
		return errors.New("invalid GPU pack archive")
	}
	var library bool
	seen := make(map[string]bool)
	for _, file := range p.Files {
		name := strings.ToLower(file.Name)
		if file.Name == "" || filepath.Base(file.Name) != file.Name || file.Name == "." ||
			strings.ContainsAny(file.Name, "/\\:") || file.Size <= 0 || !validPackDigest(file.Digest) || seen[name] {
			return fmt.Errorf("invalid GPU pack file %q", file.Name)
		}
		seen[name] = true
		library = library || file.Name == p.Library
	}
	if !library {
		return errors.New("GPU pack has no runtime core")
	}
	return nil
}

func validPackDigest(value string) bool {
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == 32 && value == strings.ToLower(value)
}

// ReadGPUSelection returns the installed runtime candidates beside a bundle.
// Older bundles have no selection record and retain their existing behavior.
func ReadGPUSelection(bundle string) (GPUSelection, error) {
	var selection GPUSelection
	data, err := os.ReadFile(filepath.Join(bundle, "packs", "selected.json"))
	if errors.Is(err, os.ErrNotExist) {
		return selection, nil
	}
	if err != nil {
		return selection, err
	}
	if err := json.Unmarshal(data, &selection); err != nil {
		return selection, err
	}
	if selection.Schema != embedgpu.Schema {
		return selection, errors.New("unsupported GPU selection schema")
	}
	for _, pack := range selection.Packs {
		if err := pack.Validate(); err != nil {
			return selection, err
		}
	}
	return selection, nil
}

// GPUPackDir is a pack's private version-specific installation directory.
func GPUPackDir(bundle, name string) string { return filepath.Join(bundle, "packs", name) }
