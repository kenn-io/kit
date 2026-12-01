//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package backup

import (
	"os"
	"time"

	"golang.org/x/sys/unix"
)

func touchLockFile(f *os.File) error {
	now := unix.NsecToTimeval(time.Now().UnixNano())
	return unix.Futimes(int(f.Fd()), []unix.Timeval{now, now})
}
