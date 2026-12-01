package backup

import (
	"os"
	"time"

	"golang.org/x/sys/windows"
)

func touchLockFile(f *os.File) error {
	now := windows.NsecToFiletime(time.Now().UnixNano())
	return windows.SetFileTime(windows.Handle(f.Fd()), nil, &now, &now)
}
