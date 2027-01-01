package packstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"slices"

	"github.com/klauspost/compress/zstd"
	"go.kenn.io/kit/internal/contextio"
	"go.kenn.io/kit/pack"
)

// maxCopiedFrameBytes bounds the stored frame rewriteSources holds in memory
// to copy it into the output pack without recompressing it. One rewrite holds
// one buffer, sized to the largest frame it copied, and the Maintainer runs
// one rewrite at a time, so 16 MiB stays far below what a 4-core, 8 GiB host
// can spare while covering every merge source a quarter-target
// MergeBelowStored selects. Larger frames stream through PrepareBlob's disk
// scratch, where recompression costs little next to the I/O. Tests lower it
// to exercise that path.
var maxCopiedFrameBytes = uint64(16 << 20)

// sourceFrames reads live entries' stored frames from the source pack each
// entry names, keeping one source open at a time. Callers pass entries
// grouped by source, so each source opens once per rewrite.
type sourceFrames struct {
	layout   Layout
	limits   Limits
	packID   string
	reader   *MaintenancePackReader
	frame    []byte
	verifier *frameVerifier
}

func newSourceFrames(layout Layout, limits Limits, verifier *frameVerifier) *sourceFrames {
	return &sourceFrames{layout: layout, limits: limits, verifier: verifier}
}

// entry returns the authoritative footer entry for indexed, opening its source
// pack when it differs from the open one.
func (s *sourceFrames) entry(indexed IndexEntry) (pack.Entry, error) {
	if s.reader == nil || s.packID != indexed.PackID {
		s.Close()
		reader, err := OpenMaintenancePack(s.layout.PackPath(indexed.PackID), s.limits)
		if err != nil {
			return pack.Entry{}, err
		}
		s.reader, s.packID = reader, indexed.PackID
	}
	id, err := pack.ParseBlobID(indexed.Hash.String())
	if err != nil {
		return pack.Entry{}, err
	}
	footer, ok := s.reader.reader.entries[id]
	if !ok {
		return pack.Entry{}, fmt.Errorf("%w: pack footer has no entry for %s", ErrContentMismatch, indexed.Hash)
	}
	if !packIndexMatchesFooter(&indexed, footer) {
		return pack.Entry{}, fmt.Errorf("%w: pack index metadata mismatch for %s", ErrContentMismatch, indexed.Hash)
	}
	limit := uint64(s.limits.BlobBytes)
	if footer.RawLen > limit {
		return pack.Entry{}, newLimitError(LimitBlobRawBytes, footer.RawLen, limit)
	}
	if footer.StoredLen > limit {
		return pack.Entry{}, newLimitError(LimitBlobStoredBytes, footer.StoredLen, limit)
	}
	return footer, nil
}

// readVerified returns entry's stored frame after frameVerifier accepts it.
// The returned slice is reused by the next call.
func (s *sourceFrames) readVerified(ctx context.Context, entry pack.Entry) ([]byte, error) {
	s.frame = slices.Grow(s.frame[:0], int(entry.StoredLen))[:entry.StoredLen]
	if _, err := s.reader.reader.file.ReadAt(s.frame, int64(entry.Offset)); err != nil {
		return nil, fmt.Errorf("%w: read stored bytes for %s: %w", pack.ErrCorrupt, entry.ID, err)
	}
	if err := s.verifier.verify(ctx, bytes.NewReader(s.frame), entry); err != nil {
		return nil, err
	}
	return s.frame, nil
}

// storedFrame is one entry's stored bytes, in memory or in a pack file.
type storedFrame interface {
	io.ReadSeeker
	io.ReaderAt
}

// frameVerifier checks stored frames against their footer entries. It keeps
// one decoder and one buffer, because packs can hold many small frames and a
// decoder for each would allocate far more than the frames themselves.
type frameVerifier struct {
	windowLimit uint64
	decoder     *zstd.Decoder
	buf         []byte
}

func newFrameVerifier(limits Limits) *frameVerifier {
	return &frameVerifier{
		// The same window policy packed streams apply.
		windowLimit: uint64(max(limits.BlobBytes, int64(zstd.MinWindowSize))),
		buf:         make([]byte, 64<<10),
	}
}

// verify checks frame's CRC32C, then its decoded length and SHA-256. Both
// passes stream, so the frame's size does not affect memory use.
func (v *frameVerifier) verify(ctx context.Context, frame storedFrame, entry pack.Entry) error {
	compressed := entry.Flags&pack.BlobCompressed != 0
	digest := sha256.New()
	rawCopy := io.Writer(digest)
	if compressed {
		rawCopy = io.Discard
	}
	if err := v.verifyStored(ctx, frame, entry, rawCopy); err != nil {
		return err
	}
	rawLen := entry.StoredLen
	if compressed {
		var err error
		if rawLen, err = v.decode(ctx, digest, frame, entry); err != nil {
			return err
		}
	}
	if rawLen != entry.RawLen {
		return fmt.Errorf("%w: blob %s decoded to %d bytes, expected %d", pack.ErrCorrupt, entry.ID, rawLen, entry.RawLen)
	}
	if pack.BlobID(digest.Sum(nil)) != entry.ID {
		return fmt.Errorf("%w: blob %s", pack.ErrBlobMismatch, entry.ID)
	}
	return nil
}

// verifyStored checks only frame's CRC32C, and copies the stored bytes to dst.
func (v *frameVerifier) verifyStored(ctx context.Context, frame storedFrame, entry pack.Entry, dst io.Writer) error {
	sum := crc32.New(boundedCRC32CTable)
	n, err := io.CopyBuffer(io.MultiWriter(sum, dst), &contextio.Reader{Context: ctx, Reader: frame}, v.buf)
	if err != nil {
		return frameReadError(err, "read stored bytes for", entry)
	}
	if uint64(n) != entry.StoredLen || sum.Sum32() != entry.CRC32C {
		return fmt.Errorf("%w: crc mismatch for %s", pack.ErrCorrupt, entry.ID)
	}
	return nil
}

func (v *frameVerifier) decode(ctx context.Context, dst io.Writer, frame storedFrame, entry pack.Entry) (uint64, error) {
	if entry.RawLen == 0 {
		return 0, fmt.Errorf("%w: compressed empty blob", pack.ErrCorrupt)
	}
	if _, err := frame.Seek(0, io.SeekStart); err != nil {
		return 0, err
	}
	// The footer's raw length and the frame header must agree, and the window
	// stays within BlobBytes.
	headerBytes := v.buf[:min(entry.StoredLen, zstd.HeaderMaxSize)]
	if _, err := frame.ReadAt(headerBytes, 0); err != nil && !errors.Is(err, io.EOF) {
		return 0, frameReadError(err, "read zstd header for", entry)
	}
	var header zstd.Header
	if err := header.Decode(headerBytes); err != nil {
		return 0, fmt.Errorf("%w: decoding zstd header for blob %s: %w", pack.ErrCorrupt, entry.ID, err)
	}
	if header.HasFCS && header.FrameContentSize != entry.RawLen {
		return 0, fmt.Errorf("%w: zstd content size %d differs from raw length %d for blob %s",
			pack.ErrCorrupt, header.FrameContentSize, entry.RawLen, entry.ID)
	}
	window := header.WindowSize
	if header.SingleSegment {
		window = max(header.FrameContentSize, uint64(zstd.MinWindowSize))
	}
	if window > v.windowLimit {
		return 0, newLimitError(LimitBlobWindowBytes, window, v.windowLimit)
	}
	if v.decoder == nil {
		decoder, err := zstd.NewReader(nil,
			zstd.WithDecoderConcurrency(1),
			zstd.WithDecoderMaxMemory(v.windowLimit),
			zstd.WithDecoderMaxWindow(v.windowLimit))
		if err != nil {
			return 0, fmt.Errorf("packstore: initialize frame decoder: %w", err)
		}
		v.decoder = decoder
	}
	// Neither frame source exposes Bytes, so the decoder streams it instead of
	// decoding it whole into memory.
	if err := v.decoder.Reset(frame); err != nil {
		return 0, fmt.Errorf("%w: opening zstd stream for blob %s: %w", pack.ErrCorrupt, entry.ID, err)
	}
	// Reading one byte past RawLen proves the frame decodes to exactly RawLen.
	decoded := io.LimitReader(&contextio.Reader{Context: ctx, Reader: v.decoder}, int64(entry.RawLen)+1)
	n, err := io.CopyBuffer(dst, decoded, v.buf)
	if err != nil {
		return 0, frameReadError(err, "decoding blob", entry)
	}
	return uint64(n), nil
}

func frameReadError(err error, action string, entry pack.Entry) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return fmt.Errorf("%w: %s %s: %w", pack.ErrCorrupt, action, entry.ID, err)
}

// prepare streams entry through PrepareBlob for frames too large to copy in
// memory. The packed stream verifies CRC, length, and SHA-256 at EOF.
func (s *sourceFrames) prepare(ctx context.Context, indexed IndexEntry, entry pack.Entry, scratchDir string) (*pack.PreparedBlob, error) {
	stream, err := s.reader.OpenBlob(ctx, indexed.Hash)
	if err != nil {
		return nil, mapPackStreamLimit(err)
	}
	prepared, prepareErr := pack.PrepareBlob(ctx, stream, entry.RawLen, pack.DefaultZstdLevel, pack.AppendStreamOptions{
		ExpectedID: &entry.ID, ScratchDir: scratchDir,
	})
	streamErr := stream.Close()
	if err := errors.Join(prepareErr, streamErr); err != nil {
		if prepared != nil {
			_ = prepared.Close()
		}
		return nil, err
	}
	return prepared, nil
}

func (s *sourceFrames) Close() {
	if s.reader != nil {
		// Reads hold no state that a close failure could lose.
		_ = s.reader.Close()
		s.reader, s.packID = nil, ""
	}
}
