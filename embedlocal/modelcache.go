package embedlocal

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.kenn.io/kit/atomicfile"
	"go.kenn.io/kit/internal/contextio"
)

// Callers resolve dir before changing the subprocess working directory.
func modelEnv(dir string) []string {
	for _, key := range []string{"LLAMA_CACHE", "HF_HUB_CACHE", "HUGGINGFACE_HUB_CACHE", "HF_HOME"} {
		if os.Getenv(key) != "" {
			return nil
		}
	}
	return append(os.Environ(), "LLAMA_CACHE="+filepath.Join(dir, "hf"))
}

func oldHub() (string, error) {
	root := os.Getenv("XDG_CACHE_HOME")
	if root == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		root = filepath.Join(home, ".cache")
	}
	return filepath.Join(root, "huggingface", "hub"), nil
}

func modelFolder(ref string) string {
	repo, _, _ := strings.Cut(ref, ":")
	return "models--" + strings.ReplaceAll(repo, "/", "--")
}

// llama.cpp resolves main. A different published ref wins over the old snapshot.
func canReuseOld(dir, ref string) bool {
	old, err := oldHub()
	if err != nil {
		return false
	}
	name := filepath.Join(modelFolder(ref), "refs", "main")
	current, err := os.ReadFile(filepath.Join(dir, "hf", name))
	if err != nil {
		return true // A failed carry may have left the destination unreadable.
	}
	previous, err := os.ReadFile(filepath.Join(old, name))
	return err == nil && bytes.Equal(bytes.TrimSpace(current), bytes.TrimSpace(previous))
}

// Requests can name models the caller didn't know about at startup.
func keepModels(ctx context.Context, dir string) error {
	if modelEnv(dir) == nil {
		return nil
	}
	old, err := oldHub()
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(old)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var failures []error
	marks := filepath.Join(dir, "not-search")
	for _, entry := range entries {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		name := entry.Name()
		if strings.HasPrefix(name, "models--") {
			if err := keepRepo(ctx, filepath.Join(old, name), filepath.Join(dir, "hf", name), marks); err != nil {
				failures = append(failures, fmt.Errorf("keep %s: %w", name, err))
			}
		}
	}
	return errors.Join(failures...)
}

func keepRepo(ctx context.Context, src, dst, marks string) error {
	refs, err := os.ReadDir(filepath.Join(src, "refs"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	folder := filepath.Base(src)
	reader := folder == modelFolder(VisionModel) || folder == modelFolder(OCRModel)
	publish := make(map[string][]byte)
	for _, ref := range refs {
		data, err := os.ReadFile(filepath.Join(src, "refs", ref.Name()))
		if err != nil {
			continue // llama.cpp skips unreadable refs.
		}
		commit := strings.TrimSpace(string(data))
		if !filepath.IsLocal(commit) {
			continue
		}
		snapshot := filepath.Join("snapshots", commit)
		_, refErr := os.Stat(filepath.Join(dst, "refs", ref.Name()))
		files, err := modelFiles(ctx, filepath.Join(src, snapshot), filepath.Join(dst, snapshot), marks, reader, refErr == nil)
		if err != nil {
			continue
		}
		for name, target := range files {
			path := filepath.Join(dst, snapshot, name)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				return err
			}
			if err := os.Link(target, path); err != nil && !errors.Is(err, fs.ErrExist) {
				if _, err := os.Lstat(path); err != nil {
					if err := copyModel(ctx, target, path); err != nil {
						return err
					}
				}
			}
		}
		if len(files) > 0 {
			publish[ref.Name()] = data
		}
	}
	for name, data := range publish {
		if err := os.MkdirAll(filepath.Join(dst, "refs"), 0o700); err != nil {
			return err
		}
		if err := atomicfile.WriteNew(filepath.Join(dst, "refs", name), data); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
	}
	return nil
}

// Keep every shard and quantization when one file identifies the snapshot.
func modelFiles(ctx context.Context, root, dst, marks string, keep, complete bool) (map[string]string, error) {
	files := make(map[string]string)
	err := filepath.WalkDir(root+string(filepath.Separator), func(path string, entry fs.DirEntry, err error) error {
		if err != nil || ctx.Err() != nil {
			return errors.Join(err, ctx.Err())
		}
		if entry.IsDir() || !strings.EqualFold(filepath.Ext(path), ".gguf") {
			return nil
		}
		target, err := readableTarget(path)
		if err != nil {
			return nil //nolint:nilerr // A broken or unreadable file must not hide other files in the snapshot.
		}
		name := strings.TrimPrefix(path, root+string(filepath.Separator))
		files[name] = target
		if complete {
			_, err := os.Stat(filepath.Join(dst, name))
			complete = err == nil
		}
		return ctx.Err()
	})
	if err != nil || complete {
		return nil, err
	}
	if keep {
		return files, nil
	}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		if ctx.Err() != nil || isSearchModel(ctx, files[name], marks) {
			return files, ctx.Err()
		}
	}
	return nil, ctx.Err()
}

func readableTarget(path string) (string, error) {
	target, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	f, err := os.Open(target)
	if err != nil {
		return "", err
	}
	return target, f.Close()
}

func isSearchModel(ctx context.Context, target, marks string) bool {
	info, err := os.Stat(target)
	if err != nil {
		return false
	}
	key := fmt.Sprintf("%s\x00%d\x00%d", target, info.Size(), info.ModTime().UnixNano())
	mark := filepath.Join(marks, fmt.Sprintf("%x", sha256.Sum256([]byte(key))))
	if _, err := os.Stat(mark); err == nil {
		return false
	}
	pooled, err := hasPooling(ctx, target)
	// A failed scan must be retried. A missing mark only costs another scan.
	if err == nil && !pooled {
		if os.MkdirAll(marks, 0o700) == nil {
			_ = os.WriteFile(mark, nil, 0o600)
		}
	}
	return pooled
}

func hasPooling(ctx context.Context, path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	// GGUF metadata can put the vocabulary before the pooling key.
	r := io.LimitReader(&contextio.Reader{Context: ctx, Reader: f}, 64<<20)
	const key = ".pooling_type"
	buf := make([]byte, 64<<10)
	for start := 0; ; start = len(key) - 1 {
		n, err := io.ReadFull(r, buf[start:])
		if bytes.Contains(buf[:start+n], []byte(key)) {
			return true, nil
		}
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		copy(buf, buf[len(buf)-len(key)+1:])
	}
}

func copyModel(ctx context.Context, src, dst string) error {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".model-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = io.Copy(tmp, &contextio.Reader{Context: ctx, Reader: f})
	if err := errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	if err := atomicfile.PublishNoReplace(tmp.Name(), dst); !errors.Is(err, fs.ErrExist) {
		return err
	}
	return nil
}
