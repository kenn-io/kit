package agenthook

import (
	"strings"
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
	return windowsHookWords(strings.TrimSpace(command))
}

// nativeHookWords splits a direct entry's command field, which Windows runs
// as a command line.
func nativeHookWords(command string) ([]string, error) {
	return windowsHookWords(command)
}

func nativeLiteralText(command string) (string, error) {
	words, err := windowsHookWords(command)
	return strings.Join(words, " "), err
}
