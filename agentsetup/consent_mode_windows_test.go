package agentsetup

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"testing"
	"time"
	"unsafe"

	xwindows "github.com/charmbracelet/x/windows"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/internal/codexapp"
	"golang.org/x/sys/windows"
)

func TestConsentWindowsConsole(t *testing.T) {
	var existing uint32
	if windows.GetConsoleMode(windows.Handle(os.Stdin.Fd()), &existing) == nil {
		t.Skip("test requires its own console")
	}
	kernel := windows.NewLazySystemDLL("kernel32.dll")
	alloc, free := kernel.NewProc("AllocConsole"), kernel.NewProc("FreeConsole")
	ok, _, err := alloc.Call()
	if ok == 0 && errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		t.Skip("test requires its own console")
	}
	require.NotZero(t, ok, "%v", err)
	t.Cleanup(func() { _, _, _ = free.Call() })
	name, err := windows.UTF16PtrFromString("CONIN$")
	require.NoError(t, err)
	handle, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, 0, 0)
	require.NoError(t, err)
	input := os.NewFile(uintptr(handle), "CONIN$")
	require.NotNil(t, input)
	t.Cleanup(func() { _ = input.Close() })
	oldStdin := os.Stdin
	oldHandle, err := windows.GetStdHandle(windows.STD_INPUT_HANDLE)
	require.NoError(t, err)
	require.NoError(t, windows.SetStdHandle(windows.STD_INPUT_HANDLE, handle))
	os.Stdin = input
	t.Cleanup(func() { os.Stdin = oldStdin; _ = windows.SetStdHandle(windows.STD_INPUT_HANDLE, oldHandle) })
	writeInput := kernel.NewProc("WriteConsoleInputW")
	writeAnswer := func() {
		records := make([]xwindows.InputRecord, 2)
		for i, ch := range []uint16{'y', '\r'} {
			records[i].EventType = 1 // KEY_EVENT
			binary.LittleEndian.PutUint32(records[i].Event[0:4], 1)
			binary.LittleEndian.PutUint16(records[i].Event[4:6], 1)
			key := uint16('Y')
			if ch == '\r' {
				key = 0x0d
			}
			binary.LittleEndian.PutUint16(records[i].Event[6:8], key)
			binary.LittleEndian.PutUint16(records[i].Event[10:12], ch)
		}
		var written uint32
		ok, _, err := writeInput.Call(uintptr(handle), uintptr(unsafe.Pointer(&records[0])), uintptr(len(records)), uintptr(unsafe.Pointer(&written)))
		require.NotZero(t, ok, "%v", err)
		require.Equal(t, uint32(len(records)), written)
	}
	for _, cancelPrompt := range []bool{false, true} {
		t.Run(map[bool]string{false: "enter", true: "cancel"}[cancelPrompt], func(t *testing.T) {
			var original uint32
			require.NoError(t, windows.GetConsoleMode(handle, &original))
			original &^= windows.ENABLE_LINE_INPUT | windows.ENABLE_ECHO_INPUT
			require.NoError(t, windows.SetConsoleMode(handle, original))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan bool, 1)
			go func() {
				done <- confirmHooks(ctx, input, io.Discard, "example setup", []codexapp.Hook{{EventName: "Stop", Command: "example"}})
			}()
			require.Eventually(t, func() bool {
				var mode uint32
				return windows.GetConsoleMode(handle, &mode) == nil && mode&(windows.ENABLE_LINE_INPUT|windows.ENABLE_ECHO_INPUT) == windows.ENABLE_LINE_INPUT|windows.ENABLE_ECHO_INPUT
			}, 5*time.Second, 10*time.Millisecond)
			if cancelPrompt {
				cancel()
			} else {
				writeAnswer()
			}
			select {
			case accepted := <-done:
				assert.Equal(t, !cancelPrompt, accepted)
			case <-time.After(5 * time.Second):
				writeAnswer() // Release the read before reporting the failure.
				select {
				case <-done:
				case <-time.After(5 * time.Second):
				}
				require.FailNow(t, "console prompt did not finish")
			}
			var after uint32
			require.NoError(t, windows.GetConsoleMode(handle, &after))
			assert.Equal(t, original, after)
		})
	}
}
