package embedlocal

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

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

// RecordServer records a server and the apps the user has allowed to use it.
// Each call replaces the saved server and its whole app list, so an app left
// out loses access; an empty list leaves every app without a server.
// Updates based on an earlier list are not atomic and can overwrite another
// change. Re-read the list immediately before saving and confirm it with the user.
// App identifiers are exact and case-sensitive, and none may be empty.
// Plaintext HTTP is accepted only for a loopback address; use HTTPS for any
// other server.
// Errors wrapping atomicfile.ErrPublished or atomicfile.ErrNotDurable have
// the same publication meaning as for RecordChoice.
func RecordServer(s Server) error {
	endpoint, err := embedconfig.CanonicalEndpoint(s.URL, false)
	if err != nil {
		return fmt.Errorf("validate embedding server: %w", err)
	}
	s.URL = endpoint
	model, err := embedconfig.Model{
		Name:          s.Model,
		Dimensions:    s.Dimensions,
		Metric:        embedconfig.MetricCosine,
		Normalization: embedconfig.NormalizationNone,
	}.Prepared()
	if err != nil {
		return fmt.Errorf("validate embedding server: %w", err)
	}
	s.Model = model.Name
	if slices.Contains(s.Apps, "") {
		return errors.New("validate embedding server: app identifier is required")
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

// ServerFor returns the recorded server and whether app is allowed to use it.
// An app off the list gets an empty server and ok false. A record with unknown
// fields returns an error.
// Reading a list and writing it back with RecordServer is not atomic and can
// overwrite concurrent changes. Re-read just before saving and show the final
// list to the user for confirmation.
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
	var s Server
	if err := json.Unmarshal(data, &s, json.RejectUnknownMembers(true)); err != nil {
		return Server{}, false, fmt.Errorf("decode embedding server: %w", err)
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
