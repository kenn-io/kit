package embedassets

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"

	"go.kenn.io/kit/atomicfile"
	"go.kenn.io/kit/fsname"
	"go.kenn.io/kit/internal/contextio"
)

// LocalModelPath reports whether ref names a local model file and returns its
// absolute path. A ref is local when it reads as a file system path (absolute,
// ./ or ../ or ~/ prefix, a backslash, a drive letter, or a .gguf suffix) or
// names an existing regular file, such as an extensionless Ollama blob.
//
// A local ref must pass fsname.CheckPath before any file system call. On
// Windows that refuses network shares (\\server\share\x.gguf), so a request
// cannot make the server open a share and send the user's NTLM credentials to
// it. Long-path (\\?\C:\) and 8.3 short-name forms still name local files and
// are allowed: kennembed only opens the file and decides nothing from its name.
func LocalModelPath(ref string) (string, bool, error) {
	trimmed := strings.TrimSpace(ref)
	if trimmed == "" || IsOllamaRef(trimmed) {
		return "", false, nil
	}
	if looksLikeLocalPath(trimmed) {
		expanded, err := ExpandHome(trimmed)
		if err != nil {
			return "", true, fmt.Errorf("model path: %w", err)
		}
		trimmed = expanded
		if err := checkModelPath(trimmed); err != nil {
			return "", true, fmt.Errorf("model path: %w", err)
		}
	} else if !isRegularFile(trimmed) {
		return "", false, nil
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil {
		return "", true, err
	}
	return abs, true, nil
}

// ExpandHome replaces a leading ~, ~/ or (on Windows) ~\ with the user's home
// directory and returns any other path unchanged. A model path in a config
// file never passes through a shell that would expand it.
func ExpandHome(path string) (string, error) {
	if path != "~" && !strings.HasPrefix(path, "~/") && (runtime.GOOS != "windows" || !strings.HasPrefix(path, `~\`)) {
		return path, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, path[1:]), nil
}

func checkModelPath(path string) error {
	return fsname.CheckPath(path, fsname.AllowLongPath(), fsname.AllowShortName())
}

// isRegularFile checks path with checkModelPath before it stats it.
func isRegularFile(path string) bool {
	if checkModelPath(path) != nil {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && info != nil && info.Mode().IsRegular()
}

func looksLikeLocalPath(trimmed string) bool {
	if filepath.IsAbs(trimmed) || strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, "./") ||
		strings.HasPrefix(trimmed, "../") || strings.HasPrefix(trimmed, ".\\") || strings.HasPrefix(trimmed, "..\\") ||
		strings.HasPrefix(trimmed, "~/") || strings.HasPrefix(trimmed, "~\\") || strings.Contains(trimmed, "\\") {
		return true
	}
	// Windows drive letter path (e.g. C:/models/x) even when running on non-Windows.
	if len(trimmed) >= 3 && ((trimmed[0] >= 'A' && trimmed[0] <= 'Z') || (trimmed[0] >= 'a' && trimmed[0] <= 'z')) &&
		trimmed[1] == ':' && (trimmed[2] == '/' || trimmed[2] == '\\') {
		return true
	}
	return IsLocalGGUFPath(trimmed)
}

// UpstreamFileName returns the upstream download filename for asset a (the
// basename of a.URL when present, falling back to a.Name).
func UpstreamFileName(a Asset) string {
	if a.URL != "" {
		if u, err := url.Parse(a.URL); err == nil {
			if base := path.Base(u.Path); base != "" && base != "." && base != "/" {
				return base
			}
		}
	}
	return a.Name
}

// FindSourceAsset locates asset a inside sourceDir, checking its upstream URL
// basename first and then its local asset Name.
func FindSourceAsset(sourceDir string, a Asset) (string, bool, error) {
	candidates := []string{UpstreamFileName(a)}
	if a.Name != "" && a.Name != candidates[0] {
		candidates = append(candidates, a.Name)
	}
	for _, name := range candidates {
		if fsname.Check(name) != nil {
			continue
		}
		p := filepath.Join(sourceDir, name)
		info, err := os.Stat(p)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", false, err
		}
		if info.Mode().IsRegular() {
			return p, true, nil
		}
	}
	return "", false, nil
}

// MissingSourceAssetsError lists the exact upstream file names and URLs that
// must be placed in a local offline source directory before retrying.
type MissingSourceAssetsError struct {
	SourceDir string
	Missing   []Asset
}

func (e *MissingSourceAssetsError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "offline install from %s is missing %d required file(s); fetch and place them in that directory:", e.SourceDir, len(e.Missing))
	for _, a := range e.Missing {
		name := UpstreamFileName(a)
		if a.URL != "" {
			fmt.Fprintf(&b, "\n  - %s (%s)", name, a.URL)
		} else {
			fmt.Fprintf(&b, "\n  - %s", name)
		}
	}
	return b.String()
}

// CopyVerifiedAsset copies asset a from sourceDir into destDir/a.Name while
// verifying its pinned size and SHA-256 digest before atomically publishing.
func CopyVerifiedAsset(ctx context.Context, sourceDir, destDir string, a Asset, progress io.Writer, opts ...atomicfile.Option) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	srcPath, ok, err := FindSourceAsset(sourceDir, a)
	if err != nil {
		return fmt.Errorf("%s: %w", a.Name, err)
	}
	if !ok {
		return &MissingSourceAssetsError{SourceDir: sourceDir, Missing: []Asset{a}}
	}
	src, err := os.Open(srcPath)
	if err != nil {
		return fmt.Errorf("%s: %w", a.Name, err)
	}
	defer src.Close()
	dstPath := filepath.Join(destDir, a.Name)
	dst, err := atomicfile.Create(dstPath, append(opts, atomicfile.WithPrivate())...)
	if err != nil {
		return fmt.Errorf("%s: %w", a.Name, err)
	}
	defer func() { err = errors.Join(err, dst.Abort()) }()
	var reader io.Reader = &contextio.Reader{Context: ctx, Reader: src}
	if progress != nil {
		reader = io.TeeReader(reader, progress)
	}
	if err := verify(reader, dst, a); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return fmt.Errorf("%s: %w", a.Name, err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := dst.Commit(); err != nil {
		return fmt.Errorf("%s: %w", a.Name, err)
	}
	return nil
}
