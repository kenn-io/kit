package renamebusy

import (
	"errors"

	"golang.org/x/sys/windows"
)

// fileBusy detects handles that block a Windows rename because they omit
// FILE_SHARE_DELETE.
func fileBusy(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION)
}

// dirBusy also detects open files inside a directory being renamed, which
// Windows reports as ERROR_ACCESS_DENIED whatever their share mode.
func dirBusy(err error) bool {
	return fileBusy(err) || errors.Is(err, windows.ERROR_ACCESS_DENIED)
}
