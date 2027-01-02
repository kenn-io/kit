//go:build unix

package configfile

import (
	"errors"
	"os"
	"syscall"

	"go.kenn.io/kit/atomicfile"
)

// IsReplaceBusyError reports whether err is an unpublished rename EBUSY error
// without staging-cleanup failure, as produced when rename(2) targets a
// single-file mount point on Unix.
func IsReplaceBusyError(err error) bool {
	if errors.Is(err, atomicfile.ErrPublished) || errors.Is(err, atomicfile.ErrStagingLeft) {
		return false
	}
	linkErr, ok := errors.AsType[*os.LinkError](err)
	return ok && linkErr.Op == "rename" && errors.Is(linkErr.Err, syscall.EBUSY)
}

func openNoFollow(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDWR|syscall.O_NOFOLLOW, 0)
}
