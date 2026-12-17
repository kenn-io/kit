package capturecheck_test

import (
	"encoding/binary"
	"hash/crc32"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/capturecheck"
)

// minimalPNG is the 1x1 grayscale image image/png encodes, which carries no
// metadata.
const minimalPNG = "\x89PNG\r\n\x1a\n" +
	"\x00\x00\x00\x0dIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x00\x00\x00\x00\x3a\x7e\x9b\x55" +
	"\x00\x00\x00\x0fIDAT\x78\x9c\x00\x02\x00\xfd\xff\x02\x00\x03\x00\x00\x06\x00\x03\x21\xfc\xac\x06" +
	"\x00\x00\x00\x00IEND\xae\x42\x60\x82"

// ihdrEnd is the offset just past the IHDR chunk: an 8-byte signature, then
// 12 bytes of chunk framing around IHDR's 13 bytes of data.
const ihdrEnd = 33

// idatEnd is the offset just past minimalPNG's IDAT chunk, which holds 15 bytes.
const idatEnd = 60

// chunk frames body as a PNG chunk of the given kind with a correct CRC.
func chunk(kind string, body []byte) []byte {
	out := binary.BigEndian.AppendUint32(nil, uint32(len(body)))
	out = append(out, kind...)
	out = append(out, body...)
	return binary.BigEndian.AppendUint32(out, crc32.ChecksumIEEE(out[4:]))
}

// withChunks returns minimalPNG with chunks inserted right after IHDR.
func withChunks(chunks ...[]byte) []byte {
	out := []byte(minimalPNG[:ihdrEnd])
	for _, c := range chunks {
		out = append(out, c...)
	}
	return append(out, minimalPNG[ihdrEnd:]...)
}

func tEXt(keyword, text string) []byte { return chunk("tEXt", []byte(keyword+"\x00"+text)) }

func zTXt(keyword string) []byte {
	return chunk("zTXt", []byte(keyword+"\x00\x00x\x9c\x03\x00\x00\x00\x00\x01"))
}

func iTXt(keyword, text string) []byte {
	return chunk("iTXt", []byte(keyword+"\x00\x00\x00en\x00\x00"+text))
}

var tIME = chunk("tIME", []byte{0x07, 0xea, 12, 16, 9, 30, 0})

func TestVerifyPNGAcceptsMetadataWithoutTimes(t *testing.T) {
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{name: "encoded", data: []byte(minimalPNG)},
		{name: "descriptive text", data: withChunks(tEXt("Title", "Board"), zTXt("Description"), iTXt("Software", "kit"))},
		{name: "date in a value", data: withChunks(tEXt("Comment", "date:create 2026-12-16"))},
		{name: "date without colon", data: withChunks(tEXt("date", "x"), tEXt("Creation", "x"))},
		{name: "empty IDAT in the run", data: []byte(minimalPNG[:idatEnd] + string(chunk("IDAT", nil)) + minimalPNG[idatEnd:])},
		{name: "text after the image data", data: []byte(minimalPNG[:idatEnd] + string(tEXt("Title", "Board")) + minimalPNG[idatEnd:])},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.NoError(t, capturecheck.VerifyPNG(tc.data))
		})
	}
}

func TestVerifyPNGRejectsRecordedTimes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		chunks [][]byte
		want   string
	}{
		{name: "tIME", chunks: [][]byte{tIME}, want: "PNG records the time: tIME chunk at offset 33"},
		{name: "ImageMagick date:create", chunks: [][]byte{tEXt("date:create", "2026-12-16T09:30:00+00:00")}, want: `PNG records the time: tEXt chunk "date:create" at offset 33`},
		{name: "date: in another case", chunks: [][]byte{tEXt("DATE:Modify", "x")}, want: `PNG records the time: tEXt chunk "DATE:Modify" at offset 33`},
		{name: "compressed Creation Time", chunks: [][]byte{zTXt("Creation Time")}, want: `PNG records the time: zTXt chunk "Creation Time" at offset 33`},
		{name: "international creation time", chunks: [][]byte{iTXt("creation time", "x")}, want: `PNG records the time: iTXt chunk "creation time" at offset 33`},
		{
			name:   "every offending chunk",
			chunks: [][]byte{tIME, tEXt("Title", "Board"), iTXt("date:timestamp", "x")},
			want:   `PNG records the time: tIME chunk at offset 33; iTXt chunk "date:timestamp" at offset 75`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.EqualError(t, capturecheck.VerifyPNG(withChunks(tc.chunks...)), tc.want)
		})
	}
}

func TestVerifyPNGRejectsMalformedData(t *testing.T) {
	const signature = "\x89PNG\r\n\x1a\n"
	badCRC := []byte(minimalPNG)
	badCRC[16]++ // The first byte of the IHDR width.
	for _, tc := range []struct {
		name string
		data string
		want string
	}{
		{name: "empty", data: "", want: "invalid PNG: missing PNG signature"},
		{name: "JPEG", data: "\xff\xd8\xff\xe0\x00\x10JFIF\x00", want: "invalid PNG: missing PNG signature"},
		{name: "signature only", data: signature, want: "invalid PNG: missing IEND chunk"},
		{name: "no IEND", data: minimalPNG[:len(minimalPNG)-12], want: "invalid PNG: missing IEND chunk"},
		{name: "truncated header", data: minimalPNG[:len(minimalPNG)-3], want: "invalid PNG: truncated chunk header at offset 60"},
		{name: "truncated data", data: minimalPNG[:ihdrEnd+20], want: `invalid PNG: "IDAT" chunk at offset 33 has length 15, past the end of the data`},
		{name: "length over the PNG limit", data: signature + "\x80\x00\x00\x00IDAT\x00\x00\x00\x00", want: `invalid PNG: "IDAT" chunk at offset 8 has length 2147483648, above the PNG limit`},
		{name: "bad CRC", data: string(badCRC), want: `invalid PNG: "IHDR" chunk at offset 8 has CRC 3a7e9b55, want`},
		{name: "IHDR not first", data: signature + minimalPNG[len(minimalPNG)-12:], want: `invalid PNG: first chunk is "IEND", want IHDR`},
		{name: "second IHDR", data: string(withChunks([]byte(minimalPNG[8:ihdrEnd]))), want: "invalid PNG: second IHDR chunk at offset 33"},
		{name: "data after IEND", data: minimalPNG + "abc", want: "invalid PNG: 3 bytes after the IEND chunk"},
		{name: "one byte after IEND", data: minimalPNG + "a", want: "invalid PNG: 1 byte after the IEND chunk"},
		{name: "short IHDR", data: signature + string(chunk("IHDR", make([]byte, 12))) + minimalPNG[ihdrEnd:], want: "invalid PNG: IHDR chunk has length 12, want 13"},
		{name: "no IDAT", data: minimalPNG[:ihdrEnd] + minimalPNG[len(minimalPNG)-12:], want: "invalid PNG: no IDAT chunk before IEND holds image data"},
		{name: "only an empty IDAT", data: minimalPNG[:ihdrEnd] + string(chunk("IDAT", nil)) + minimalPNG[len(minimalPNG)-12:], want: "invalid PNG: no IDAT chunk before IEND holds image data"},
		{name: "IDAT after another chunk", data: minimalPNG[:idatEnd] + string(tEXt("Title", "x")) + string(chunk("IDAT", nil)) + minimalPNG[idatEnd:], want: "invalid PNG: IDAT chunk at offset 79 is separated from the earlier IDAT chunks"},
		{name: "IEND with data", data: minimalPNG[:len(minimalPNG)-12] + string(chunk("IEND", []byte("x"))), want: "invalid PNG: IEND chunk at offset 60 has length 1, want 0"},
		{name: "text without keyword terminator", data: string(withChunks(chunk("tEXt", []byte("Title")))), want: "invalid PNG: tEXt chunk at offset 33 has no keyword of 1 to 79 bytes"},
		{name: "empty keyword", data: string(withChunks(tEXt("", "x"))), want: "invalid PNG: tEXt chunk at offset 33 has no keyword of 1 to 79 bytes"},
		{name: "keyword over 79 bytes", data: string(withChunks(iTXt(strings.Repeat("k", 80), "x"))), want: "invalid PNG: iTXt chunk at offset 33 has no keyword of 1 to 79 bytes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.ErrorContains(t, capturecheck.VerifyPNG([]byte(tc.data)), tc.want)
		})
	}
}

func TestVerifyPNGFile(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "good.png")
	bad := filepath.Join(dir, "bad.png")
	require.NoError(t, os.WriteFile(good, []byte(minimalPNG), 0o600))
	require.NoError(t, os.WriteFile(bad, withChunks(tIME), 0o600))

	require.NoError(t, capturecheck.VerifyPNGFile(good))
	require.EqualError(t, capturecheck.VerifyPNGFile(bad), "capturecheck: "+bad+": PNG records the time: tIME chunk at offset 33")
	require.ErrorIs(t, capturecheck.VerifyPNGFile(filepath.Join(dir, "missing.png")), os.ErrNotExist)
}

func TestVerifyPNGDir(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"good.png":         minimalPNG,
		"sub/good.png":     string(withChunks(tEXt("Title", "Board"))),
		"sub/stamped.PNG":  string(withChunks(tIME, tEXt("date:modify", "x"))),
		"sub/deep/cut.png": minimalPNG[:ihdrEnd+20],
		"notes.txt":        "not a PNG",
		"image.png.txt":    "not a PNG",
	}
	for rel, data := range files {
		path := filepath.Join(dir, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, []byte(data), 0o600))
	}
	require.NoError(t, os.Mkdir(filepath.Join(dir, "folder.png"), 0o700))

	require.EqualError(t, capturecheck.VerifyPNGDir(dir), "capturecheck: 2 PNG files under "+dir+" failed verification:\n"+
		`sub/deep/cut.png: invalid PNG: "IDAT" chunk at offset 33 has length 15, past the end of the data`+"\n"+
		`sub/stamped.PNG: PNG records the time: tIME chunk at offset 33; tEXt chunk "date:modify" at offset 52`)

	clean := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(clean, "shot.png"), []byte(minimalPNG), 0o600))
	require.NoError(t, capturecheck.VerifyPNGDir(clean))

	require.ErrorIs(t, capturecheck.VerifyPNGDir(filepath.Join(dir, "missing")), os.ErrNotExist)
	require.ErrorContains(t, capturecheck.VerifyPNGDir(filepath.Join(dir, "good.png")), filepath.Join(dir, "good.png")+" is not a directory")
}

func TestVerifyPNGDirFollowsASymlinkRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symbolic links on Windows needs a privilege test runners may lack")
	}
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "shots"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "shots", "stamped.png"), withChunks(tIME), 0o600))
	link := filepath.Join(t.TempDir(), "latest")
	require.NoError(t, os.Symlink(dir, link))

	require.EqualError(t, capturecheck.VerifyPNGDir(link), "capturecheck: 1 PNG file under "+link+" failed verification:\n"+
		"shots/stamped.png: PNG records the time: tIME chunk at offset 33")
}
