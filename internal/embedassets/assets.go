// Package embedassets owns verified embedding downloads and the pinned model cache.
package embedassets

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/cenkalti/backoff/v7"
	"go.kenn.io/kit/atomicfile"
)

const revision = "e9b6763023c676ca8431644204f50c2b100d9aab"

// Asset describes a download with an exact size and SHA-256 digest.
type Asset struct {
	Name, URL, Digest string
	Size              int64
}

var modelAssets = []Asset{
	{"model.onnx", "onnx/model_fp16.onnx", "cf5b5a86edb00f895561803cfc04729090a958340b8ca2ad76c143f565f6bb04", 273859028},
	{"tokenizer.json", "tokenizer.json", "d241a60d5e8f04cc1b2b3e9ef7a4921b27bf526d9f6050ab90f9267a1f9e5c66", 711396},
}

var errShortAsset = errors.New("asset size or SHA-256 mismatch")

func verify(r io.Reader, w io.Writer, a Asset) error {
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(w, hash), io.LimitReader(r, a.Size+1))
	if err != nil {
		return err
	}
	if n != a.Size || hex.EncodeToString(hash.Sum(nil)) != a.Digest {
		return assetMismatch(n, a.Size)
	}
	return nil
}

func assetMismatch(size, expected int64) error {
	if size < expected {
		return errShortAsset
	}
	return errors.New("asset size or SHA-256 mismatch")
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

const maxRetryWait = 120 * time.Second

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
		if res.StatusCode == http.StatusRequestTimeout || res.StatusCode == http.StatusTooManyRequests || res.StatusCode >= 500 && res.StatusCode <= 599 {
			wait, ok := retryWait(res)
			if ok && wait > maxRetryWait {
				seconds := wait / time.Second
				if wait%time.Second != 0 {
					seconds++
				}
				return backoff.Permanent(fmt.Errorf("server asked to wait %d seconds; try again later", seconds))
			}
			if ok && wait > 0 {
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
	wait, ok := retryAfter(res.Header.Get("Retry-After"), res.Header.Get("Date"))
	if res.StatusCode == http.StatusTooManyRequests {
		for _, field := range res.Header.Values("RateLimit") {
			for limit := range strings.SplitSeq(field, ",") {
				parts := strings.Split(limit, ";")
				if strings.TrimSpace(parts[0]) != `"resolvers"` {
					continue
				}
				var remaining, reset string
				for _, part := range parts[1:] {
					key, value, found := strings.Cut(strings.TrimSpace(part), "=")
					if found && key == "r" {
						remaining = value
					} else if found && key == "t" {
						reset = value
					}
				}
				if remaining == "0" {
					if delay, valid := retryAfter(reset, ""); valid && (!ok || delay > wait) {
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
	if ctx.Err() == nil && (errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET) || isNetError && netErr.Timeout()) {
		return err
	}
	return backoff.Permanent(err)
}

func retryAfter(header, date string) (time.Duration, bool) {
	seconds, err := strconv.ParseUint(header, 10, 32)
	if err == nil {
		return time.Duration(seconds) * time.Second, true
	}
	until, err := http.ParseTime(header)
	if err != nil {
		return 0, false
	}
	base, err := http.ParseTime(date)
	if err != nil {
		base = time.Now()
	}
	return until.Sub(base), true
}

// ModelDir is the revision-specific cache directory shared with the server.
func ModelDir(dir string) string { return filepath.Join(dir, "nomic-embed-text-v1.5", revision) }

// ModelAssets returns the pinned downloads with their absolute URLs.
func ModelAssets() []Asset {
	assets := append([]Asset(nil), modelAssets...)
	for i := range assets {
		assets[i].URL = "https://huggingface.co/nomic-ai/nomic-embed-text-v1.5/resolve/" + revision + "/" + assets[i].URL
	}
	return assets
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
