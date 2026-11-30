package agentsetup

import (
	"io"
	"os"

	"golang.org/x/sys/windows"
)

// NewCancelReader puts the Windows console in raw mode. Restore line editing
// and echo for the question; its Close restores the original console mode.
func setConsentInputMode(in io.Reader) error {
	f, ok := in.(*os.File)
	if !ok || f.Fd() != os.Stdin.Fd() {
		return nil
	}
	handle := windows.Handle(f.Fd())
	var mode uint32
	if err := windows.GetConsoleMode(handle, &mode); err != nil {
		return nil // A redirected input uses the reader's fallback.
	}
	return windows.SetConsoleMode(handle, mode&^windows.ENABLE_VIRTUAL_TERMINAL_INPUT|windows.ENABLE_LINE_INPUT|windows.ENABLE_ECHO_INPUT|windows.ENABLE_PROCESSED_INPUT)
}
