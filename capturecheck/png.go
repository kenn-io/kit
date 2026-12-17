// Package capturecheck checks that captured output, such as screenshots and
// terminal recordings, comes out byte-for-byte the same on every run.
//
// VerifyPNG and its file and directory variants reject PNG files that are
// malformed or that record when they were written. DeterministicEnv, TUIEnv,
// and ApplyEnv build a stable environment for the program being captured.
// AssertDirsIdentical compares the output trees of two capture runs.
package capturecheck

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

var pngSignature = []byte("\x89PNG\r\n\x1a\n")

// maxChunkLength is the largest chunk length the PNG specification allows.
const maxChunkLength = 1<<31 - 1

// ihdrLength is the size of the IHDR chunk's data.
const ihdrLength = 13

// maxKeywordLength is the longest text chunk keyword the PNG specification
// allows.
const maxKeywordLength = 79

// VerifyPNG checks that data is a well-formed PNG whose metadata records no
// time.
//
// Structure: data starts with the PNG signature, every chunk's length fits the
// specification and the data, every chunk's CRC matches, IHDR is the first
// chunk and holds 13 bytes, the IDAT chunks are consecutive and at least one
// holds image data, and an empty IEND is the last chunk, with nothing after it.
// VerifyPNG does not decompress or decode the image data.
//
// Metadata: VerifyPNG rejects
//   - every tIME chunk, which records when the image was last modified;
//   - tEXt, zTXt, and iTXt chunks whose keyword is "Creation Time" (the PNG
//     specification's keyword for when the original image was created) or
//     starts with "date:" (ImageMagick writes date:create, date:modify, and
//     date:timestamp). Keywords are compared without regard to ASCII case.
//
// VerifyPNG does not look inside text values, eXIf chunks, or XMP packets.
// AssertDirsIdentical catches any time they carry when two runs differ.
//
// A structural problem stops the walk and is the only one reported. Otherwise
// the error lists every offending metadata chunk.
func VerifyPNG(data []byte) error {
	if !bytes.HasPrefix(data, pngSignature) {
		return errors.New("invalid PNG: missing PNG signature")
	}
	var found []string
	// The IDAT chunks must form one run: sawIDAT marks its start, idatEnded
	// the first other chunk after it.
	sawIDAT, idatEnded, idatHasData := false, false, false
	offset := len(pngSignature)
	for index := 0; ; index++ {
		if len(data)-offset < 12 {
			if offset == len(data) {
				return errors.New("invalid PNG: missing IEND chunk")
			}
			return fmt.Errorf("invalid PNG: truncated chunk header at offset %d", offset)
		}
		length := binary.BigEndian.Uint32(data[offset:])
		kind := string(data[offset+4 : offset+8])
		if length > maxChunkLength {
			return fmt.Errorf("invalid PNG: %q chunk at offset %d has length %d, above the PNG limit", kind, offset, length)
		}
		if uint64(len(data)-offset-12) < uint64(length) {
			return fmt.Errorf("invalid PNG: %q chunk at offset %d has length %d, past the end of the data", kind, offset, length)
		}
		body := data[offset+8 : offset+8+int(length)]
		stored := binary.BigEndian.Uint32(data[offset+8+int(length):])
		if computed := crc32.ChecksumIEEE(data[offset+4 : offset+8+int(length)]); stored != computed {
			return fmt.Errorf("invalid PNG: %q chunk at offset %d has CRC %08x, want %08x", kind, offset, stored, computed)
		}
		if (index == 0) != (kind == "IHDR") {
			if index == 0 {
				return fmt.Errorf("invalid PNG: first chunk is %q, want IHDR", kind)
			}
			return fmt.Errorf("invalid PNG: second IHDR chunk at offset %d", offset)
		}
		if sawIDAT && kind != "IDAT" {
			idatEnded = true
		}
		switch kind {
		case "IHDR":
			if length != ihdrLength {
				return fmt.Errorf("invalid PNG: IHDR chunk has length %d, want %d", length, ihdrLength)
			}
		case "IDAT":
			if idatEnded {
				return fmt.Errorf("invalid PNG: IDAT chunk at offset %d is separated from the earlier IDAT chunks", offset)
			}
			sawIDAT = true
			idatHasData = idatHasData || length > 0
		case "IEND":
			if length != 0 {
				return fmt.Errorf("invalid PNG: IEND chunk at offset %d has length %d, want 0", offset, length)
			}
			if !idatHasData {
				return errors.New("invalid PNG: no IDAT chunk before IEND holds image data")
			}
			if extra := len(data) - offset - 12; extra != 0 {
				return fmt.Errorf("invalid PNG: %s after the IEND chunk", plural(extra, "byte"))
			}
			if found != nil {
				return fmt.Errorf("PNG records the time: %s", strings.Join(found, "; "))
			}
			return nil
		case "tIME":
			found = append(found, fmt.Sprintf("tIME chunk at offset %d", offset))
		case "tEXt", "zTXt", "iTXt":
			keyword, _, ok := bytes.Cut(body, []byte{0})
			if !ok || len(keyword) == 0 || len(keyword) > maxKeywordLength {
				return fmt.Errorf("invalid PNG: %s chunk at offset %d has no keyword of 1 to %d bytes", kind, offset, maxKeywordLength)
			}
			if recordsTime(string(keyword)) {
				found = append(found, fmt.Sprintf("%s chunk %q at offset %d", kind, keyword, offset))
			}
		}
		offset += 12 + int(length)
	}
}

func recordsTime(keyword string) bool {
	const datePrefix = "date:"
	return strings.EqualFold(keyword, "Creation Time") ||
		len(keyword) >= len(datePrefix) && strings.EqualFold(keyword[:len(datePrefix)], datePrefix)
}

// VerifyPNGFile reads the file at path and checks it with VerifyPNG.
func VerifyPNGFile(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("capturecheck: %w", err)
	}
	if err := VerifyPNG(data); err != nil {
		return fmt.Errorf("capturecheck: %s: %w", path, err)
	}
	return nil
}

// VerifyPNGDir checks every file under the directory dir whose name ends in
// .png, in any case, with VerifyPNG. The error names each failing file by its
// slash-separated path relative to dir, with its problems. A symbolic link to a
// directory is walked as that directory. A dir that is not a directory, or an
// error reading dir or a file, stops the walk.
func VerifyPNGDir(dir string) error {
	root, err := resolveDir(dir)
	if err != nil {
		return fmt.Errorf("capturecheck: verify PNG files under %s: %w", dir, err)
	}
	var failed []error
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || !strings.EqualFold(filepath.Ext(path), ".png") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if err := VerifyPNG(data); err != nil {
			rel, relErr := filepath.Rel(root, path)
			if relErr != nil {
				return relErr
			}
			failed = append(failed, fmt.Errorf("%s: %w", filepath.ToSlash(rel), err))
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("capturecheck: verify PNG files under %s: %w", dir, err)
	}
	if failed != nil {
		return fmt.Errorf("capturecheck: %s under %s failed verification:\n%w", plural(len(failed), "PNG file"), dir, errors.Join(failed...))
	}
	return nil
}

// plural formats a count of nouns, adding "s" unless n is 1.
func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}
