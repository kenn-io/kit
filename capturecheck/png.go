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

// maxKeywordLength is the longest text chunk keyword the PNG specification
// allows.
const maxKeywordLength = 79

// VerifyPNG checks that data is a well-formed PNG whose metadata records no
// time.
//
// Structure: data starts with the PNG signature, every chunk's length fits the
// specification and the data, every chunk's CRC matches, IHDR is the first
// chunk, and IEND is the last, with nothing after it.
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
		switch kind {
		case "IEND":
			if end := offset + 12 + int(length); end != len(data) {
				return fmt.Errorf("invalid PNG: %d bytes after the IEND chunk", len(data)-end)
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
// slash-separated path relative to dir, with its problems. An error reading dir
// or a file stops the walk.
func VerifyPNGDir(dir string) error {
	var failed []error
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == dir {
			return requireDir(dir, entry)
		}
		if entry.IsDir() || !strings.EqualFold(filepath.Ext(path), ".png") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if err := VerifyPNG(data); err != nil {
			rel, relErr := filepath.Rel(dir, path)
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
		return fmt.Errorf("capturecheck: %d PNG files under %s failed verification:\n%w", len(failed), dir, errors.Join(failed...))
	}
	return nil
}
