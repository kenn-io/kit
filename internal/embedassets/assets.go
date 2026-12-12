// Package embedassets owns verified embedding downloads and the pinned model cache.
package embedassets

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/cenkalti/backoff/v7"
	"go.kenn.io/kit/atomicfile"
)

const revision = "e9b6763023c676ca8431644204f50c2b100d9aab"

// Asset describes a download with an exact size and SHA-256 digest. Install
// downloads optional assets, but a model is usable without them.
type Asset struct {
	Name, URL, Digest string
	Size              int64
	Optional          bool
}

var modelAssets = []Asset{
	{Name: "model.onnx", URL: "onnx/model_fp16.onnx", Digest: "cf5b5a86edb00f895561803cfc04729090a958340b8ca2ad76c143f565f6bb04", Size: 273859028},
	{Name: "tokenizer.json", URL: "tokenizer.json", Digest: "d241a60d5e8f04cc1b2b3e9ef7a4921b27bf526d9f6050ab90f9267a1f9e5c66", Size: 711396},
}

var errShortAsset = errors.New("asset size or SHA-256 mismatch")

func verify(r io.Reader, w io.Writer, a Asset) error {
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(w, hash), io.LimitReader(r, a.Size+1))
	if err != nil {
		return err
	}
	if n < a.Size {
		return errShortAsset
	}
	if n != a.Size || hex.EncodeToString(hash.Sum(nil)) != a.Digest {
		return errors.New("asset size or SHA-256 mismatch")
	}
	return nil
}

// DownloadClient bounds response headers while the caller controls download lifetime.
func DownloadClient() *http.Client {
	client := &http.Client{}
	if defaults, ok := http.DefaultTransport.(*http.Transport); ok {
		transport := defaults.Clone()
		transport.ResponseHeaderTimeout = 30 * time.Second
		client.Transport = transport
	}
	return client
}

func valid(path string, a Asset) (bool, error) {
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	verified := verify(file, io.Discard, a) == nil
	return verified, file.Close()
}

// CacheAsset reuses a verified file or atomically replaces it with a verified download.
func CacheAsset(ctx context.Context, client *http.Client, dir string, a Asset, opts ...atomicfile.Option) (err error) {
	path := filepath.Join(dir, a.Name)
	if verified, err := valid(path, a); err != nil || verified {
		return err
	}
	return DownloadAsset(ctx, client, dir, a, nil, opts...)
}

// DownloadAsset verifies and publishes a download after the caller inspected the cache.
// A non-nil progress writer receives each byte position at most once, before verification.
func DownloadAsset(ctx context.Context, client *http.Client, dir string, a Asset, progress io.Writer, opts ...atomicfile.Option) error {
	policy := backoff.NewExponentialBackOff()
	policy.InitialInterval = 500 * time.Millisecond
	policy.MaxInterval = 2 * time.Second
	var highWater int64
	_, err := backoff.Retry(ctx, func() (struct{}, error) {
		var writer io.Writer
		if progress != nil {
			writer = &downloadProgress{writer: progress, highWater: &highWater, size: a.Size}
		}
		return struct{}{}, downloadOnce(ctx, client, dir, a, writer, opts...)
	}, backoff.WithBackOff(policy), backoff.WithMaxTries(4), backoff.WithMaxElapsedTime(0))
	if retryErr := backoff.AsRetryError(err); retryErr != nil {
		err = retryErr.LastErr
		if errors.Is(retryErr.Cause, backoff.ErrExhausted) {
			err = fmt.Errorf("gave up after 4 tries: %w", err)
		}
		if ctx.Err() != nil {
			err = errors.Join(err, ctx.Err())
		}
	}
	if err != nil {
		return fmt.Errorf("%s: %w", a.Name, err)
	}
	return nil
}

type downloadProgress struct {
	writer       io.Writer
	highWater    *int64
	offset, size int64
}

func (p *downloadProgress) Write(b []byte) (int, error) {
	start := p.offset
	p.offset += int64(len(b))
	from, end := max(start, *p.highWater), min(p.offset, p.size)
	if from < end {
		if _, err := p.writer.Write(b[from-start : end-start]); err != nil {
			return 0, err
		}
		*p.highWater = end
	}
	return len(b), nil
}

type bodyError struct{ err error }

func (e bodyError) Error() string { return e.err.Error() }
func (e bodyError) Unwrap() error { return e.err }

type downloadBody struct{ io.Reader }

func (b downloadBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if err != nil && err != io.EOF {
		return n, bodyError{err}
	}
	return n, err
}

// statusExpiredRedirect is returned by GitHub's release CDN when a signed
// redirect token is expired; retrying from the original release URL obtains a
// fresh redirect.
const statusExpiredRedirect = 618

func isRetryableStatus(code int) bool {
	return code == http.StatusRequestTimeout ||
		code == http.StatusTooManyRequests ||
		code >= 500 && code <= 599 ||
		code == statusExpiredRedirect
}

func downloadOnce(ctx context.Context, client *http.Client, dir string, a Asset, progress io.Writer, opts ...atomicfile.Option) (err error) {
	path := filepath.Join(dir, a.Name)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.URL, nil)
	if err != nil {
		return backoff.Permanent(err)
	}
	res, err := client.Do(req)
	if err != nil {
		return downloadRequestError(ctx, err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		err := fmt.Errorf("HTTP %s", res.Status)
		if isRetryableStatus(res.StatusCode) {
			wait, ok := retryWait(res)
			if ok && wait > 0 {
				if wait > time.Minute {
					err = fmt.Errorf("%w; server asked to wait %s", err, wait.Round(time.Second))
					wait = time.Minute
				}
				return backoff.RetryAfter(wait, err)
			}
			return err
		}
		return backoff.Permanent(err)
	}
	file, err := atomicfile.Create(path, append(opts, atomicfile.WithPrivate())...)
	if err != nil {
		return backoff.Permanent(err)
	}
	defer func() { err = errors.Join(err, file.Abort()) }()
	var body io.Reader = downloadBody{res.Body}
	if progress != nil {
		body = io.TeeReader(body, progress)
	}
	if err := verify(body, file, a); err != nil {
		_, readErr := errors.AsType[bodyError](err)
		if ctx.Err() == nil && (readErr || errors.Is(err, errShortAsset)) {
			return err
		}
		return backoff.Permanent(err)
	}
	if err := file.Commit(); err != nil {
		return backoff.Permanent(err)
	}
	return nil
}

func retryWait(res *http.Response) (time.Duration, bool) {
	wait, ok := retryAfter(res.Header.Get("Retry-After"))
	if res.StatusCode == http.StatusTooManyRequests {
		for _, field := range res.Header.Values("RateLimit") {
			for limit := range strings.SplitSeq(field, ",") {
				var remaining, reset string
				for part := range strings.SplitSeq(limit, ";") {
					key, value, _ := strings.Cut(strings.TrimSpace(part), "=")
					switch key {
					case "r":
						remaining = value
					case "t":
						reset = value
					}
				}
				if remaining == "0" {
					if delay, valid := retryAfter(reset); valid && (!ok || delay > wait) {
						wait, ok = delay, true
					}
				}
			}
		}
	}
	return wait, ok
}

func downloadRequestError(ctx context.Context, err error) error {
	netErr, isNetError := errors.AsType[net.Error](err)
	if ctx.Err() == nil && (errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET) || isNetError && netErr.Timeout() || isReadError(err)) {
		return err
	}
	return backoff.Permanent(err)
}

func isReadError(err error) bool {
	opErr, ok := errors.AsType[*net.OpError](err)
	return ok && opErr.Op == "read"
}

func retryAfter(header string) (time.Duration, bool) {
	if delay, ok := retrySeconds(header); ok {
		return delay, true
	}
	until, err := http.ParseTime(header)
	if err != nil {
		return 0, false
	}
	return time.Until(until), true
}

func retrySeconds(header string) (time.Duration, bool) {
	seconds, err := strconv.ParseUint(header, 10, 64)
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return 0, false
	}
	if seconds > uint64(math.MaxInt64/int64(time.Second)) {
		return time.Duration(math.MaxInt64), true
	}
	return time.Duration(seconds) * time.Second, true
}

// ModelDir is the revision-specific cache directory shared with the server.
func ModelDir(dir string) string { return filepath.Join(dir, "nomic-embed-text-v1.5", revision) }

// ggufRevision pins the llama.cpp conversion of the same weights, which Linux
// and Apple silicon servers run on a GPU.
const ggufRevision = "0188c9bf409793f810680a5a431e7b899c46104c"

// ggufAsset is optional, so installations made before it keep serving text on
// the CPU until Install downloads it.
var ggufAsset = Asset{
	Name:     "model.gguf",
	URL:      "https://huggingface.co/nomic-ai/nomic-embed-text-v1.5-GGUF/resolve/" + ggufRevision + "/nomic-embed-text-v1.5.f16.gguf",
	Digest:   "f7af6f66802f4df86eda10fe9bbcfc75c39562bed48ef6ace719a251cf1c2fdb",
	Size:     274290560,
	Optional: true,
}

// ModelAssets returns the pinned downloads with their absolute URLs. Linux and
// Apple silicon add the optional GGUF model for GPU inference and keep the ONNX
// model for the CPU.
func ModelAssets() []Asset {
	return modelAssetsFor(runtime.GOOS, runtime.GOARCH)
}

func supportsGGUF(goos, goarch string) bool {
	return goos == "linux" || (goos == "darwin" && goarch == "arm64")
}

func modelAssetsFor(goos, goarch string) []Asset {
	assets := append([]Asset(nil), modelAssets...)
	for i := range assets {
		assets[i].URL = "https://huggingface.co/nomic-ai/nomic-embed-text-v1.5/resolve/" + revision + "/" + assets[i].URL
	}
	if supportsGGUF(goos, goarch) {
		assets = append(assets, ggufAsset)
	}
	return assets
}

// RequiredAssets returns the assets a model cannot run without.
func RequiredAssets(assets []Asset) []Asset {
	var required []Asset
	for _, a := range assets {
		if !a.Optional {
			required = append(required, a)
		}
	}
	return required
}

// MissingModel inspects files once without writing or making network requests.
// It returns assets that are missing, nonregular, or incorrectly sized.
// With verifyContent, it also checks SHA-256 before reusing cached bytes.
func MissingModel(dir string, assets []Asset, verifyContent bool) ([]Asset, error) {
	var missing []Asset
	for _, a := range assets {
		path := filepath.Join(dir, a.Name)
		info, err := os.Stat(path)
		if errors.Is(err, os.ErrNotExist) {
			missing = append(missing, a)
			continue
		}
		if err != nil {
			return nil, err
		}
		verified := info.Mode().IsRegular() && info.Size() == a.Size
		if verified && verifyContent {
			verified, err = valid(path, a)
			if err != nil {
				return nil, err
			}
		}
		if !verified {
			missing = append(missing, a)
		}
	}
	return missing, nil
}
