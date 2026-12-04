package embedlocal

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"go.kenn.io/kit/atomicfile"
	"go.kenn.io/kit/embedconfig"
)

const serverChoiceFile = "search-by-meaning-server.json"

// Server describes an embedding server and the apps allowed to use it.
type Server struct {
	URL        string   `json:"url"`
	Model      string   `json:"model"`
	Dimensions int      `json:"dimensions"`
	Apps       []string `json:"apps"`
}

// validated returns s with its canonical URL, or an error for invalid fields.
// Plaintext HTTP is allowed only to loopback, since several apps send text to
// the recorded server without each opting in to trust a private network.
// A port outside 1-65535 is refused, since no app could connect to it.
func (s Server) validated() (Server, error) {
	endpoint, err := serverEndpoint(s.URL)
	if err != nil {
		return Server{}, fmt.Errorf("invalid server URL: %w", err)
	}
	if !trimmedNonBlank(s.Model) || s.Dimensions <= 0 {
		return Server{}, errors.New("server requires a trimmed model and positive dimensions")
	}
	seen := make(map[string]bool, len(s.Apps))
	for _, app := range s.Apps {
		if !trimmedNonBlank(app) || seen[app] {
			return Server{}, errors.New("server apps must be trimmed, non-blank, and unique")
		}
		seen[app] = true
	}
	s.URL = endpoint
	return s, nil
}

// serverEndpoint canonicalizes raw and refuses a port outside 1-65535.
func serverEndpoint(raw string) (string, error) {
	endpoint, err := embedconfig.CanonicalEndpoint(raw, false)
	if err != nil {
		return "", err
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return "", err
	}
	if port := u.Port(); port != "" {
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			return "", errors.New("port must be between 1 and 65535")
		}
	}
	return endpoint, nil
}

func trimmedNonBlank(s string) bool {
	return s != "" && strings.TrimSpace(s) == s
}

// RecordServer records a server and the apps the user has allowed to use it.
// Each call replaces the saved server and its whole app list, so an app left
// out loses access; an empty list leaves every app without a server.
// Errors wrapping atomicfile.ErrPublished or atomicfile.ErrNotDurable have
// the same publication meaning as for RecordChoice.
func RecordServer(s Server) error {
	s, err := s.validated()
	if err != nil {
		return fmt.Errorf("validate embedding server: %w", err)
	}
	data, err := json.Marshal(s)
	if err != nil {
		return fmt.Errorf("encode embedding server: %w", err)
	}
	dir, err := DefaultDir()
	if err != nil {
		return fmt.Errorf("resolve embeddings directory: %w", err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("prepare embeddings directory: %w", err)
	}
	if err := atomicfile.WriteFile(filepath.Join(dir, serverChoiceFile), data); err != nil {
		return fmt.Errorf("record embedding server: %w", err)
	}
	return nil
}

// ServerFor returns the recorded server if app is allowed to use it.
func ServerFor(app string) (Server, bool, error) {
	dir, err := DefaultDir()
	if err != nil {
		return Server{}, false, fmt.Errorf("resolve embeddings directory: %w", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, serverChoiceFile))
	if errors.Is(err, os.ErrNotExist) {
		return Server{}, false, nil
	}
	if err != nil {
		return Server{}, false, fmt.Errorf("read embedding server: %w", err)
	}
	// A newer writer's extra fields may narrow who can use the server.
	var s Server
	if err := json.Unmarshal(data, &s, json.RejectUnknownMembers(true)); err != nil {
		return Server{}, false, fmt.Errorf("decode embedding server: %w", err)
	}
	s, err = s.validated()
	if err != nil {
		return Server{}, false, fmt.Errorf("validate embedding server: %w", err)
	}
	if !slices.Contains(s.Apps, app) {
		return Server{}, false, nil
	}
	return s, true, nil
}

// RecordChoice records an explicit turn-on of the built-in server. An error
// wrapping atomicfile.ErrPublished means the marker is visible; one wrapping
// atomicfile.ErrNotDurable means a crash may lose it.
func RecordChoice() error {
	dir, err := DefaultDir()
	if err != nil {
		return fmt.Errorf("resolve embeddings directory: %w", err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("prepare embeddings directory: %w", err)
	}
	if err := atomicfile.WriteFile(filepath.Join(dir, "search-by-meaning"), []byte("yes\n")); err != nil {
		return fmt.Errorf("record search by meaning choice: %w", err)
	}
	return nil
}

// ChoiceRecorded reports whether a user recorded a shared turn-on choice.
func ChoiceRecorded() (bool, error) {
	dir, err := DefaultDir()
	if err != nil {
		return false, fmt.Errorf("resolve embeddings directory: %w", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "search-by-meaning"))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read search by meaning choice: %w", err)
	}
	return string(data) == "yes\n", nil
}
