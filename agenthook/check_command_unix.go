//go:build !windows

package agenthook

func rawHookWords(command, _ string) ([]string, error) {
	return posixHookWords(command)
}

func agyHookWords(command string) ([]string, error) {
	return posixHookWords(command)
}

// nativeHookWords splits a direct entry's command field, which the harness
// runs through the platform's own shell.
func nativeHookWords(command string) ([]string, error) {
	return posixHookWords(command)
}

func nativeLiteralText(command string) (string, error) {
	return posixLiteralText(command)
}
