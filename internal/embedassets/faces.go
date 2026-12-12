package embedassets

import (
	"fmt"
	"path/filepath"
	"runtime"
)

const (
	TextModel        = "nomic-embed-text"
	ArcticXSModel    = "snowflake-arctic-embed-xs"
	FaceModel        = "auraface-v1"
	FaceRevision     = "af6d057c9b0ec4071d4c49c80e3539258798b609"
	DetectorRevision = "f12e12798e8314f7c074a6656816c048dcc95b7a"
	FaceRecipe       = "yunet-" + DetectorRevision + "-0.6-320-arcface5-bgr-127.5-128-v1"
)

// SelectedModel returns the installed directory and exact downloads for a model.
func SelectedModel(dir, model string) (string, []Asset, error) {
	if model == "" {
		model = TextModel
	}
	spec, ok := LookupModel(model)
	if !ok {
		return "", nil, fmt.Errorf("unknown embedding model %q", model)
	}
	return spec.Dir(dir), spec.AssetsFor(runtime.GOOS, runtime.GOARCH), nil
}

// InstalledModel verifies the required installed bytes without downloading anything.
func InstalledModel(dir, model string) (string, error) {
	path, assets, err := SelectedModel(dir, model)
	if err != nil {
		return "", err
	}
	missing, err := MissingModel(path, RequiredAssets(assets), true)
	if err != nil {
		return "", err
	}
	if len(missing) != 0 {
		return "", fmt.Errorf("install %s: missing or corrupt %s", model, missing[0].Name)
	}
	return path, nil
}

// ModelAvailable checks installed file sizes for discovery. Loading still verifies digests.
func ModelAvailable(dir, model string) bool {
	path, assets, err := SelectedModel(dir, model)
	if err != nil {
		return false
	}
	missing, err := MissingModel(path, RequiredAssets(assets), false)
	return err == nil && len(missing) == 0
}

// InstalledAsset verifies one installed asset of model, optional or not, and
// returns its path.
func InstalledAsset(dir, model, name string) (string, error) {
	if model == "" {
		model = TextModel
	}
	path, assets, err := SelectedModel(dir, model)
	if err != nil {
		return "", err
	}
	for _, a := range assets {
		if a.Name != name {
			continue
		}
		missing, err := MissingModel(path, []Asset{a}, true)
		if err != nil {
			return "", err
		}
		if len(missing) != 0 {
			return "", fmt.Errorf("%s is missing or corrupt", name)
		}
		return filepath.Join(path, name), nil
	}
	return "", fmt.Errorf("%s pins no %s", model, name)
}
