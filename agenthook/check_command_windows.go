package agenthook

import (
	"errors"
	"strings"

	"golang.org/x/sys/windows"
)

func rawHookWords(command, commandWindows string) ([]string, error) {
	if commandWindows == "" {
		return posixHookWords(command)
	}
	return powerShellHookWords(commandWindows)
}

// agy passes hook commands to cmd.exe on Windows.
// https://antigravity.google/releases?tab=cli&version=1.5.8
func agyHookWords(command string) ([]string, error) {
	for i, part := range strings.Split(command, `"`) {
		if strings.ContainsAny(part, "%!\r\n") || (i%2 == 0 && strings.ContainsAny(part, "&|<>^()")) {
			return nil, errors.New("hook command requires shell interpretation")
		}
	}
	return windows.DecomposeCommandLine(strings.TrimSpace(command))
}
