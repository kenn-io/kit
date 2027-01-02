//go:build !unix

package configfile

import (
	"errors"
	"io/fs"
	"os"

	"go.kenn.io/kit/fslink"
)

var errLinkRefused = errors.New("refusing to follow link for in-place write")

// IsReplaceBusyError always reports false on non-Unix platforms.
func IsReplaceBusyError(error) bool {
	return false
}

func openNoFollow(path string) (*os.File, error) {
	kind, err := fslink.Classify(path)
	if err != nil {
		return nil, err
	}
	if kind != fslink.NotLink {
		return nil, &fs.PathError{Op: "open", Path: path, Err: errLinkRefused}
	}
	return os.OpenFile(path, os.O_RDWR, 0)
}
