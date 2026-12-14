package systempath

import (
	"errors"
	"fmt"
	"strings"

	"golang.org/x/sys/windows"
)

// Read returns the PATH in the current user's Windows environment.
var Read = read

func read() (string, error) {
	var token windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY|windows.TOKEN_DUPLICATE, &token); err != nil {
		return "", fmt.Errorf("open process token: %w", err)
	}
	defer token.Close()
	env, err := token.Environ(false)
	if err != nil {
		return "", fmt.Errorf("read user environment: %w", err)
	}
	for _, entry := range env {
		key, value, ok := strings.Cut(entry, "=")
		if ok && strings.EqualFold(key, "PATH") {
			return value, nil
		}
	}
	return "", errors.New("PATH missing from user environment")
}
