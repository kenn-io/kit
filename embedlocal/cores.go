package embedlocal

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"go.kenn.io/kit/atomicfile"
)

const coresFile = "cpu-cores"

// Cores returns how many cores kennembed may use, from the cpu-cores file in
// dir. A missing file gives 1. An unreadable or invalid file gives 1 and an
// error. kennembed reads it once at startup.
func Cores(dir string) (int, error) {
	data, err := os.ReadFile(filepath.Join(dir, coresFile))
	if errors.Is(err, os.ErrNotExist) {
		return 1, nil
	}
	if err != nil {
		return 1, fmt.Errorf("read %s: %w", coresFile, err)
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || n < 1 {
		return 1, fmt.Errorf("%s must hold a positive whole number", coresFile)
	}
	return n, nil
}

// RecordCores saves how many cores kennembed may use. A running kennembed
// applies it after a restart.
func RecordCores(n int) error {
	if n < 1 {
		return errors.New("cores must be at least 1")
	}
	dir, err := DefaultDir()
	if err != nil {
		return fmt.Errorf("resolve embeddings directory: %w", err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("prepare embeddings directory: %w", err)
	}
	if err := atomicfile.WriteFile(filepath.Join(dir, coresFile), []byte(strconv.Itoa(n)+"\n")); err != nil {
		return fmt.Errorf("record cores: %w", err)
	}
	return nil
}
