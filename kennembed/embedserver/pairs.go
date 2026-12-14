package embedserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"go.kenn.io/kit/embedconfig"
	"go.kenn.io/kit/embedmodel"
	"go.kenn.io/kit/fsname"
	"go.kenn.io/kit/internal/contextio"
	"go.kenn.io/kit/internal/embedassets"
)

// ModelPair declares two encoders trained for the same retrieval space.
// The operator attests to alignment. Hashes identify the exact exports.
type ModelPair struct {
	Name         string `mapstructure:"name"`
	Recipe       string `mapstructure:"recipe"`
	Text         string `mapstructure:"text"`
	TextSHA256   string `mapstructure:"text_sha256"`
	Vision       string `mapstructure:"vision"`
	VisionSHA256 string `mapstructure:"vision_sha256"`
}

const (
	nomicPair      = "nomic-embed-multimodal-v1.5"
	pairWidth      = 768
	queryPrefix    = "search_query: "
	documentPrefix = "search_document: "
)

var nomicVision = embedassets.Asset{
	Name: "model.onnx", Size: 374487555,
	URL:    "https://huggingface.co/nomic-ai/nomic-embed-vision-v1.5/resolve/e3a725bce72db07ca4adb1d83da08903f3ee02f8/onnx/model.onnx",
	Digest: "53b4287e459193019bed6e094014344d4f3c892bd22b7159bf398d71eb82d750",
}

var (
	pairName   = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,127}$`)
	pairDigest = regexp.MustCompile(`^[a-f0-9]{64}$`)
	splitGGUF  = regexp.MustCompile(`(?i)-[0-9]{5}-of-[0-9]{5}\.gguf$`)
)

type modelPair struct {
	ModelPair
	id string
}

// SetModelPairs adds configured pairs to the built-in catalog. Relative
// paths are resolved against the configuration directory. No weights load.
func (o *Options) SetModelPairs(extra []ModelPair, dir string) error {
	builtin := ModelPair{
		Name: nomicPair, Recipe: "nomic-768-v1",
		Text: embedassets.DefaultTextHFRef, TextSHA256: "f7af6f66802f4df86eda10fe9bbcfc75c39562bed48ef6ace719a251cf1c2fdb",
		VisionSHA256: nomicVision.Digest,
	}
	pairs := make(map[string]modelPair, len(extra)+1)
	for i, p := range append([]ModelPair{builtin}, extra...) {
		if !pairName.MatchString(p.Name) || embedassets.IsDefaultTextAlias(p.Name) || embedassets.IsFaceModel(p.Name) || embedassets.IsLocalGGUFPath(p.Name) {
			return fmt.Errorf("invalid or reserved model_pairs name %q", p.Name)
		}
		if _, exists := pairs[p.Name]; exists {
			return fmt.Errorf("duplicate model_pairs name %q", p.Name)
		}
		if p.Recipe != "nomic-768-v1" {
			return fmt.Errorf("unknown recipe for %s", p.Name)
		}
		if !pairDigest.MatchString(p.TextSHA256) || !pairDigest.MatchString(p.VisionSHA256) {
			return fmt.Errorf("invalid SHA-256 for %s", p.Name)
		}
		if i > 0 {
			if strings.TrimSpace(p.Text) == "" || strings.TrimSpace(p.Vision) == "" {
				return fmt.Errorf("%s needs text and vision", p.Name)
			}
			var err error
			p.Vision, err = pairPath(dir, p.Vision)
			if err != nil {
				return fmt.Errorf("%s vision: %w", p.Name, err)
			}
			if _, local, err := embedassets.LocalModelPath(p.Text); err != nil {
				return err
			} else if local {
				p.Text, err = pairPath(dir, p.Text)
				if err != nil {
					return err
				}
			}
			p.Text, err = embedassets.CanonicalTextModel(p.Text)
			if err != nil {
				return fmt.Errorf("%s text: %w", p.Name, err)
			}
		}
		d := embedmodel.Descriptor{
			Model: embedconfig.Model{
				Name: p.Name, Revision: strings.Join([]string{p.Recipe, p.TextSHA256, p.VisionSHA256}, "/"),
				Dimensions: pairWidth, Pooling: "mean/cls", Metric: embedconfig.MetricCosine, Normalization: embedconfig.NormalizationL2,
			},
			Roles:      embedconfig.Roles{DocumentPrefix: documentPrefix, QueryPrefix: queryPrefix},
			Deployment: embedconfig.Deployment{API: embedconfig.APIKit},
		}
		id, err := d.VectorIdentity()
		if err != nil {
			return err
		}
		pairs[p.Name] = modelPair{p, p.Name + "@" + id}
	}
	o.pairs = pairs
	return nil
}

func pairPath(dir, name string) (string, error) {
	path, err := embedassets.ExpandHome(name)
	if err != nil {
		return "", err
	}
	if err := fsname.CheckPath(path, fsname.AllowLongPath(), fsname.AllowShortName()); err != nil {
		return "", err
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(dir, path)
	}
	return filepath.Abs(path)
}

// ResolveModel returns a verified pair's immutable ID or a text model's GGUF path.
// Only explicit online resolution can download missing pair assets.
func (opts *Options) ResolveModel(ctx context.Context, ref string, offline bool) (string, error) {
	o := *opts
	if o.pairs == nil {
		if err := o.SetModelPairs(nil, ""); err != nil {
			return "", err
		}
	}
	p, ok := o.pairs[ref]
	if !ok {
		return ResolveModel(ctx, o.Library, ref, offline)
	}
	if o.DataDir == "" {
		dir, err := DefaultDir()
		if err != nil {
			return "", err
		}
		o.DataDir = dir
	}
	if _, _, err := p.resolve(ctx, o.DataDir, o.Library, offline); err != nil {
		return "", err
	}
	return p.id, nil
}

func (p modelPair) resolve(ctx context.Context, dir, library string, offline bool) (string, string, error) {
	text, err := ResolveModel(ctx, library, p.Text, offline)
	if err != nil {
		return "", "", err
	}
	// llama.cpp loads the other shards by filename. The pair ID covers
	// only one text file, so check the resolved path for every selector.
	if splitGGUF.MatchString(text) {
		return "", "", fmt.Errorf("%s text: model pairs require a single-file GGUF", p.Name)
	}
	if err := verifyEncoder(ctx, text, p.TextSHA256); err != nil {
		return "", "", fmt.Errorf("%s text: %w", p.Name, err)
	}
	vision := p.Vision
	if p.Name == nomicPair {
		vision, err = resolveBuiltinVision(ctx, dir, nomicVision, offline)
	} else {
		err = verifyEncoder(ctx, vision, p.VisionSHA256)
	}
	if err != nil {
		return "", "", fmt.Errorf("%s vision: %w", p.Name, err)
	}
	if err := ctx.Err(); err != nil {
		return "", "", err
	}
	return text, vision, nil
}

func resolveBuiltinVision(ctx context.Context, dir string, asset embedassets.Asset, offline bool) (string, error) {
	cache := filepath.Join(dir, nomicPair)
	path := filepath.Join(cache, asset.Name)
	switch strings.ToLower(strings.TrimSpace(os.Getenv("LLAMA_ARG_OFFLINE"))) {
	case "1", "true", "yes", "y", "on":
		offline = true
	}
	err := verifyEncoder(ctx, path, asset.Digest)
	if err == nil {
		return path, nil
	}
	repairable := errors.Is(err, os.ErrNotExist) || errors.Is(err, errEncoderMismatch)
	if offline || !repairable {
		return "", err
	}
	if err := os.MkdirAll(cache, 0o700); err != nil {
		return "", err
	}
	return path, embedassets.DownloadAsset(ctx, embedassets.DownloadClient(), cache, asset, nil)
}

var errEncoderMismatch = errors.New("does not match configured SHA-256")

func verifyEncoder(ctx context.Context, path, digest string) error {
	if err := fsname.CheckPath(path, fsname.AllowLongPath(), fsname.AllowShortName()); err != nil {
		return err
	}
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
	hash := sha256.New()
	if _, err := io.Copy(hash, &contextio.Reader{Context: ctx, Reader: f}); err != nil {
		return err
	}
	if hex.EncodeToString(hash.Sum(nil)) != digest {
		return fmt.Errorf("%s %w", path, errEncoderMismatch)
	}
	return nil
}
