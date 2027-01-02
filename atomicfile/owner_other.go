//go:build !unix

package atomicfile

import (
	"io/fs"
	"os"
)

func applyPreservedOwner(*os.File, string, fs.FileInfo, fs.FileMode, bool) error {
	return nil
}
