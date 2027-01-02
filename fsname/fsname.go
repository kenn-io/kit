package fsname

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/spf13/pathologize"
)

const (
	maxNameBytes = 255
	// maxShortExt bounds the cleaned extension (including the leading dot)
	// preserved when Clean truncates an overlong name to maxNameBytes.
	maxShortExt = 16
)

// ErrNotPortable reports a name that is not safe to use on every modern
// operating system and file system.
var ErrNotPortable = errors.New("fsname: name is not portable")

// Check reports an error wrapping ErrNotPortable unless name is a single path
// element that Clean would leave unchanged. It rejects empty names, "." and
// "..", separators, characters invalid on any modern OS, invalid UTF-8,
// reserved device names with or without an extension, leading or trailing
// spaces, trailing dots, and names longer than 255 bytes.
func Check(name string) error {
	switch {
	case name == "":
		return fmt.Errorf("%w: name is empty", ErrNotPortable)
	case name == "." || name == "..":
		return fmt.Errorf("%w: %q is not a name", ErrNotPortable, name)
	case strings.ContainsAny(name, `/\`):
		return fmt.Errorf("%w: %q contains a path separator", ErrNotPortable, name)
	}
	if cleaned := Clean(name); cleaned != name {
		return fmt.Errorf("%w: %q (portable form %q)", ErrNotPortable, name, cleaned)
	}
	return nil
}

// Clean returns a portable version of a single name. It never returns an
// empty name. When truncating a name longer than 255 bytes, Clean preserves a
// short trailing extension (up to 16 bytes including the leading dot, such as
// ".pdf") while shortening the stem on a UTF-8 rune boundary. See
// pathologize.Clean for the remaining rewriting rules.
func Clean(name string) string {
	cleaned := pathologize.Clean(name)
	if cleaned == name {
		return cleaned
	}
	stem, ext, ok := splitShortExtension(name)
	if !ok {
		return cleaned
	}
	maxStem := maxNameBytes - len(ext)
	fullStem := pathologize.Clean(stem)
	if len(fullStem) <= maxStem && strings.HasSuffix(cleaned, ext) {
		return cleaned
	}
	shortStem := (pathologize.Cleaner{MaxLength: maxStem}).Clean(stem)
	return pathologize.Clean(shortStem + ext)
}

// splitShortExtension splits name into stem and a cleaned short extension
// (such as ".pdf") when name has a non-empty stem before its last dot and the
// cleaned extension is 2..maxShortExt bytes without whitespace.
func splitShortExtension(name string) (stem, ext string, ok bool) {
	trimmed := strings.TrimRightFunc(name, func(r rune) bool {
		return r == '.' || unicode.IsSpace(r)
	})
	dot := strings.LastIndexByte(trimmed, '.')
	if dot <= 0 {
		return "", "", false
	}
	rawExt := trimmed[dot:]
	cleanExt := pathologize.Clean("x" + rawExt)
	if !strings.HasPrefix(cleanExt, "x.") {
		return "", "", false
	}
	ext = cleanExt[1:]
	if len(ext) < 2 || len(ext) > maxShortExt || strings.ContainsFunc(ext, unicode.IsSpace) {
		return "", "", false
	}
	return trimmed[:dot], ext, true
}

// Join cleans every element of parts, which may themselves contain "/" or
// "\" separators, drops empty, "." and ".." elements, and joins the result
// with the host separator. The result is always a non-empty local path in the
// sense of filepath.IsLocal, suitable for fslink.OpenInRoot.
func Join(parts ...string) string {
	var elems []string
	for _, part := range parts {
		for _, elem := range strings.FieldsFunc(part, isSeparator) {
			if elem == "." || elem == ".." {
				continue
			}
			elems = append(elems, Clean(elem))
		}
	}
	if len(elems) == 0 {
		return Clean("")
	}
	return filepath.Join(elems...)
}

func isSeparator(r rune) bool { return r == '/' || r == '\\' }
