// Package pathenv finds tools installed after a Windows process started.
package pathenv

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"go.kenn.io/kit/internal/systempath"
)

var (
	mu          sync.Mutex
	lastRefresh time.Time
)

// RefreshPath adds entries from the current Windows user PATH to the process PATH.
// On other platforms it does nothing. A read failure leaves PATH unchanged.
func RefreshPath() error {
	mu.Lock()
	defer mu.Unlock()
	lastRefresh = time.Now()
	return refreshPath()
}

func refreshPath() error {
	current := os.Getenv("PATH")
	system, err := systempath.Read()
	if err != nil {
		return err
	}
	original := current
	entries := filepath.SplitList(current)
	for _, entry := range filepath.SplitList(system) {
		if entry == "" {
			continue
		}
		found := false
		for _, existing := range entries {
			if strings.EqualFold(filepath.Clean(existing), filepath.Clean(entry)) {
				found = true
				break
			}
		}
		if !found {
			if current != "" {
				current += string(os.PathListSeparator)
			}
			if strings.ContainsRune(entry, os.PathListSeparator) {
				current += `"` + entry + `"`
			} else {
				current += entry
			}
			entries = append(entries, entry)
		}
	}
	if current == original {
		return nil
	}
	return os.Setenv("PATH", current)
}

// LookPath searches PATH, refreshing it after a missing tool on Windows.
func LookPath(file string) (string, error) {
	if runtime.GOOS != "windows" {
		return exec.LookPath(file)
	}
	return lookPath(file)
}

func lookPath(file string) (string, error) {
	path, err := exec.LookPath(file)
	if !errors.Is(err, exec.ErrNotFound) {
		return path, err
	}
	mu.Lock()
	defer mu.Unlock()
	var refreshErr error
	if time.Since(lastRefresh) >= 2*time.Second {
		lastRefresh = time.Now()
		refreshErr = refreshPath()
	}
	path, err = exec.LookPath(file)
	if errors.Is(err, exec.ErrNotFound) && refreshErr != nil {
		return path, fmt.Errorf("%w (refresh PATH: %w)", err, refreshErr)
	}
	return path, err
}
