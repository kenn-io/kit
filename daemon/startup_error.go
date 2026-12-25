package daemon

import (
	"fmt"
	"io"
	"os"
	"strings"
)

// StartupError returns the error a daemon logged during one start attempt.
// offset is the log's size just before the child starts, and only what follows
// it is read. The result starts at the last line that begins with "Error:" or
// is a text log record with level=ERROR msg=fatal. It ends before the next line
// that starts with "hint:", or at the end of the log. It is empty when no error
// line is found.
//
// StartupError can't tell which process wrote a line, so the caller must keep
// other writers off the log during the attempt. The result is unredacted log
// text, so the caller decides where it may be shown.
func StartupError(logPath string, offset int64) (string, error) {
	file, err := os.Open(logPath)
	if err != nil {
		return "", fmt.Errorf("open startup log: %w", err)
	}
	defer func() { _ = file.Close() }()
	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		return "", fmt.Errorf("seek startup log %s: %w", logPath, err)
	}
	data, err := io.ReadAll(file)
	if err != nil {
		return "", fmt.Errorf("read startup log: %w", err)
	}

	var block []string
	collecting := false
	for line := range strings.Lines(string(data)) {
		line = strings.TrimRight(line, "\r\n")
		trimmed := strings.TrimLeft(line, " ")
		// The first " level=" is the record's own; later ones are attribute text.
		_, record, _ := strings.Cut(line, " level=")
		switch {
		case strings.HasPrefix(line, "Error:"), strings.HasPrefix(record, "ERROR msg=fatal "):
			block, collecting = block[:0], true
		case strings.HasPrefix(trimmed, "hint:"):
			collecting = false
		}
		if collecting {
			block = append(block, line)
		}
	}
	return strings.TrimSpace(strings.Join(block, "\n")), nil
}
