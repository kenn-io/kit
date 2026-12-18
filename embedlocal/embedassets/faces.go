package embedassets

import (
	"fmt"
	"runtime"
)

const (
	TextModel        = "nomic-embed-text"
	FaceModel        = "auraface-v1"
	FaceRevision     = "af6d057c9b0ec4071d4c49c80e3539258798b609"
	DetectorRevision = "f12e12798e8314f7c074a6656816c048dcc95b7a"
	FaceRecipe       = "yunet-" + DetectorRevision + "-0.6-320-arcface5-bgr-127.5-128-v1"
)

// SelectedModel returns the installed directory and exact downloads for a
// pinned catalog model (such as FaceModel). Text models are not pinned in the
// catalog; callers resolve them via llama.cpp's Hugging Face cache.
func SelectedModel(dir, model string) (string, []Asset, error) {
	spec, ok := LookupModel(model)
	if !ok {
		return "", nil, fmt.Errorf("unknown catalog model %q", model)
	}
	return spec.Dir(dir), spec.AssetsFor(runtime.GOOS, runtime.GOARCH), nil
}

// InstalledModel verifies the required installed bytes of a pinned catalog
// model without downloading anything.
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

// ModelAvailable checks installed file sizes of a pinned catalog model for
// discovery. Loading still verifies digests.
func ModelAvailable(dir, model string) bool {
	path, assets, err := SelectedModel(dir, model)
	if err != nil {
		return false
	}
	missing, err := MissingModel(path, RequiredAssets(assets), false)
	return err == nil && len(missing) == 0
}
