package pack

import (
	"bytes"
	"crypto/rand"
	"fmt"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEncodeFrameRemainsLegacyBoundedDecoderCompatible(t *testing.T) {
	for _, size := range []int{284, 763, zstd.MinWindowSize, zstd.MinWindowSize + 1, 4097, 65535} {
		t.Run(fmt.Sprintf("size_%d", size), func(t *testing.T) {
			require := require.New(t)
			raw := bytes.Repeat([]byte("x"), size)
			stored, compressed := encodeFrame(raw, DefaultZstdLevel)
			if size < zstd.MinWindowSize {
				require.False(compressed, "legacy bounded readers cannot allocate a zstd window below MinWindowSize")
				require.Equal(raw, stored)
				return
			}
			require.True(compressed)
			decoder, err := zstd.NewReader(nil,
				zstd.WithDecoderConcurrency(1),
				zstd.WithDecoderMaxMemory(uint64(size)),
				zstd.WithDecoderMaxWindow(max(uint64(size), uint64(zstd.MinWindowSize))),
				zstd.WithDecodeAllCapLimit(true))
			require.NoError(err)
			got, err := decoder.DecodeAll(stored, make([]byte, 0, size))
			decoder.Close()
			require.NoError(err)
			require.Equal(raw, got)
		})
	}
}

func TestEncodeFrameCompressible(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	raw := bytes.Repeat([]byte("compressible substrate text "), 4096)
	stored, compressed := encodeFrame(raw, DefaultZstdLevel)
	require.True(compressed, "repetitive text must compress")
	require.Less(len(stored), len(raw))

	got, err := decodeFrame(stored, true, uint64(len(raw)))
	require.NoError(err)
	assert.Equal(raw, got)
}

func TestEncodeFrameIncompressible(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	raw := make([]byte, 64*1024)
	_, err := rand.Read(raw)
	require.NoError(err)

	stored, compressed := encodeFrame(raw, DefaultZstdLevel)
	require.False(compressed, "random bytes must be stored raw")
	assert.Equal(raw, stored)

	got, err := decodeFrame(stored, false, uint64(len(raw)))
	require.NoError(err)
	assert.Equal(raw, got)
}

func TestEncodeFrameEmpty(t *testing.T) {
	stored, compressed := encodeFrame(nil, DefaultZstdLevel)
	require.False(t, compressed)
	got, err := decodeFrame(stored, false, 0)
	require.NoError(t, err)
	assert.Empty(t, got)
}

func TestMinCompressionSavings(t *testing.T) {
	tests := []struct {
		name         string
		rawLen       int
		wantMinSaved int
	}{
		{"zero raw length floors to one", 0, 1},
		{"one byte floors to one", 1, 1},
		{"below one percent point", 33, 1},
		{"just above one percent point", 34, 2},
		{"just under three percent boundary", 99, 3},
		{"exactly three percent boundary", 100, 3},
		{"just over three percent boundary", 101, 4},
		{"large power of ten", 1000, 30},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.wantMinSaved, minCompressionSavings(tt.rawLen))
		})
	}
}

func TestMinCompressionSavingsRejectsJustUnderThreePercent(t *testing.T) {
	// rawLen=99: a stored length of 97 (a 2-byte saving) is 2.02%, just under
	// the 3% bar. The contract is "keep raw unless zstd saves at least 3%",
	// so encodeFrame's guard (len(c) > len(raw)-minSavings keeps raw) must
	// reject this saving rather than accept it via floor-division rounding.
	const rawLen = 99
	minSaved := minCompressionSavings(rawLen)
	justUnderStoredLen := rawLen - 2
	assert.Greater(t, justUnderStoredLen, rawLen-minSaved,
		"a 2-byte saving on 99 raw bytes must be stored raw, not compressed")
}

func TestDecodeFrameErrors(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	_, err := decodeFrame([]byte("definitely not zstd"), true, 19)
	require.ErrorIs(err, ErrCorrupt, "corrupt zstd input")

	raw := bytes.Repeat([]byte("abc"), 1000)
	stored, compressed := encodeFrame(raw, DefaultZstdLevel)
	assert.True(compressed)
	_, err = decodeFrame(stored, true, uint64(len(raw))+1)
	require.ErrorIs(err, ErrCorrupt, "raw length mismatch must be corrupt")

	_, err = decodeFrame([]byte("xy"), false, 3)
	require.ErrorIs(err, ErrCorrupt, "uncompressed length mismatch must be corrupt")

	// A zstd frame without FrameContentSize whose output exceeds rawLen must
	// be rejected by the cap limit without decompressing past rawLen.
	enc, err := zstd.NewWriter(nil)
	require.NoError(err)
	defer enc.Close()
	var buf bytes.Buffer
	enc.Reset(&buf)
	_, err = enc.Write(bytes.Repeat([]byte("z"), 64<<10))
	require.NoError(err)
	require.NoError(enc.Flush())
	require.NoError(enc.Close())
	var hdr zstd.Header
	require.NoError(hdr.Decode(buf.Bytes()))
	require.False(hdr.HasFCS, "streaming flush must omit FrameContentSize so the cap limit is exercised")
	_, err = decodeFrame(buf.Bytes(), true, 128)
	require.ErrorIs(err, ErrCorrupt)
	require.ErrorIs(err, zstd.ErrDecoderSizeExceeded)
}

func TestDecodeFrameStreamingFallback(t *testing.T) {
	require := require.New(t)
	old := maxFramePrealloc
	maxFramePrealloc = 1024
	t.Cleanup(func() { maxFramePrealloc = old })

	// Exact-length frame crossing maxFramePrealloc decodes cleanly.
	raw := bytes.Repeat([]byte("abcd"), 1024) // 4096 bytes
	stored, compressed := encodeFrame(raw, DefaultZstdLevel)
	require.True(compressed)
	got, err := decodeFrame(stored, true, uint64(len(raw)))
	require.NoError(err)
	require.Equal(raw, got)

	streamEncode := func(payload []byte) []byte {
		enc, err := zstd.NewWriter(nil)
		require.NoError(err)
		defer enc.Close()
		var buf bytes.Buffer
		enc.Reset(&buf)
		_, err = enc.Write(payload)
		require.NoError(err)
		require.NoError(enc.Flush())
		require.NoError(enc.Close())
		var hdr zstd.Header
		require.NoError(hdr.Decode(buf.Bytes()))
		require.False(hdr.HasFCS)
		return buf.Bytes()
	}

	// Excess output without FrameContentSize stops at rawLen+1 bytes.
	oversized := streamEncode(bytes.Repeat([]byte("z"), 64<<10))
	_, err = decodeFrame(oversized, true, 2048)
	require.ErrorIs(err, ErrCorrupt)
	require.ErrorContains(err, "frame decoded to 2049 bytes, expected 2048")

	// Truncated output without FrameContentSize fails length validation.
	short := streamEncode(bytes.Repeat([]byte("y"), 1500))
	_, err = decodeFrame(short, true, 2048)
	require.ErrorIs(err, ErrCorrupt)
	require.ErrorContains(err, "frame decoded to 1500 bytes, expected 2048")
}
