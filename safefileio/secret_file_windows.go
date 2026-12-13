package safefileio

import (
	"errors"
	"go.kenn.io/kit/internal/winpath"
	"golang.org/x/sys/windows"
	"os"
	"path/filepath"
	"strings"
)

// OpenSecretFile opens a private current-user regular file. Windows retains
// the current-user protected DACL rule and refuses final-entry reparse points.
func OpenSecretFile(path string) (*os.File, error) {
	file, err := OpenCurrentUserFile(path)
	if err != nil {
		return nil, err
	}
	err = ValidatePrivateCurrentUserFile(file)
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}

// ResolveSecretPath holds the resolved directory in place until release.
func ResolveSecretPath(path string) (string, func(), error) {
	dir, base := filepath.Split(path)
	if dir == "" {
		dir = "."
	}
	real, err := winpath.RealDir(dir)
	if err != nil {
		return "", nil, err
	}
	guard, err := createPrivateTemp(real, ".secret-guard-*", func(path string) (*os.File, error) {
		return createPrivateFile(
			path,
			windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
			windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_DELETE_ON_CLOSE,
		)
	})
	if err != nil {
		return "", nil, err
	}
	release := func() {
		_ = guard.Close()
	}
	final, err := winpath.FinalPath(windows.Handle(guard.Fd()))
	if err != nil {
		release()
		return "", nil, err
	}
	if !strings.EqualFold(filepath.Clean(filepath.Dir(final)), filepath.Clean(real)) {
		release()
		return "", nil, errors.New("secret directory changed during opening")
	}
	return filepath.Join(real, base), release, nil
}
