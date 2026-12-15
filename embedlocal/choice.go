package embedlocal

import (
	"context"
	"crypto/rand"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"go.kenn.io/kit/atomicfile"
	"go.kenn.io/kit/daemon"
	"go.kenn.io/kit/embedconfig"
)

const (
	serverChoiceFile       = "search-by-meaning-server.json"
	serverChoiceLockPrefix = "kit-embed-server-choice"
)

// ErrServerChanged reports that RecordServer was given a server read before
// another change was saved. Read it again with ReadServer, apply the edit to
// that copy, and show the user the result before saving.
var ErrServerChanged = errors.New("embedding server choice changed since it was read")

// Server describes an embedding server and the apps allowed to use it.
// Revision is an opaque token set by ReadServer and ServerFor, including for an app not on
// the list, and checked by RecordServer. Leave it empty for the first record.
type Server struct {
	URL        string   `json:"url"`
	Model      string   `json:"model"`
	Dimensions int      `json:"dimensions"`
	Apps       []string `json:"apps"`
	Revision   string   `json:"revision"`
}

// validate checks and normalizes the stored fields. RecordServer and
// readServer share it so a file that could not be written is not trusted on read.
func (s *Server) validate() error {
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
	return nil
}

// validateStored also requires the Revision that RecordServer always writes.
func (s *Server) validateStored() error {
	if s.Revision == "" {
		return errors.New("validate embedding server: revision is required")
	}
	return s.validate()
}

// readServer returns the recorded server, or ok false when none exists.
func readServer(dir string) (s Server, ok bool, err error) {
	data, err := os.ReadFile(filepath.Join(dir, serverChoiceFile))
	if errors.Is(err, os.ErrNotExist) {
		return Server{}, false, nil
	}
	if err != nil {
		return Server{}, false, fmt.Errorf("read embedding server: %w", err)
	}
	if err := json.Unmarshal(data, &s, json.RejectUnknownMembers(true)); err != nil {
		return Server{}, false, fmt.Errorf("decode embedding server: %w", err)
	}
	if err := s.validateStored(); err != nil {
		return Server{}, false, err
	}
	return s, true, nil
}

// RecordServer records a server and the apps the user has allowed to use it.
// Each call replaces the saved server and its whole app list, so an app left
// out loses access; an empty list leaves every app without a server.
// The save succeeds only if s.Revision matches the saved record (empty when
// none exists); otherwise it returns ErrServerChanged and saves nothing. The
// check and write hold one lock shared by every process, so a list read before
// another process's change cannot overwrite it. Start each update from a fresh
// ReadServer result and confirm the final list with the user.
// Canceling ctx stops the wait for that lock.
// App identifiers are exact and case-sensitive, and none may be empty.
// Plaintext HTTP is accepted only for a loopback address; use HTTPS for any
// other server.
// Errors wrapping atomicfile.ErrPublished or atomicfile.ErrNotDurable have
// the same publication meaning as for RecordChoice.
func RecordServer(ctx context.Context, s Server) error {
	if err := s.validate(); err != nil {
		return err
	}
	dir, err := DefaultDir()
	if err != nil {
		return fmt.Errorf("resolve embeddings directory: %w", err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("prepare embeddings directory: %w", err)
	}
	release, err := (daemon.RuntimeStore{Dir: dir, Prefix: serverChoiceLockPrefix}).AcquireStartLock(ctx)
	if err != nil {
		return fmt.Errorf("lock embedding server choice: %w", err)
	}
	defer release()
	current, _, err := readServer(dir)
	if err != nil {
		return err
	}
	if s.Revision != current.Revision {
		return ErrServerChanged
	}
	s.Revision = rand.Text()
	data, err := json.Marshal(s)
	if err != nil {
		return fmt.Errorf("encode embedding server: %w", err)
	}
	if err := atomicfile.WriteFile(filepath.Join(dir, serverChoiceFile), data); err != nil {
		return fmt.Errorf("record embedding server: %w", err)
	}
	return nil
}

// ReadServer returns the complete validated server choice and its revision,
// including all allowed apps. If no choice exists, ok is false and the server
// is zero. A malformed or invalid choice returns an error and a zero server.
// Use this to preserve the existing app list when updating the choice; use
// ServerFor to decide whether an app may use the server.
func ReadServer() (Server, bool, error) {
	dir, err := DefaultDir()
	if err != nil {
		return Server{}, false, fmt.Errorf("resolve embeddings directory: %w", err)
	}
	return readServer(dir)
}

// ServerFor returns the recorded server and whether app is allowed to use it.
// An app off the list gets ok false and only the current Revision: the URL,
// model, dimensions, and app names stay empty. Such an app may fill in a
// complete Server after the user confirms it, and RecordServer accepts that
// Revision. With no record, or on error, the result is the zero Server. A
// record with unknown fields or values RecordServer would reject returns an
// error.
// The returned Revision lets RecordServer detect a change made after this read.
func ServerFor(app string) (Server, bool, error) {
	s, ok, err := ReadServer()
	if err != nil || !ok {
		return Server{}, false, err
	}
	if !slices.Contains(s.Apps, app) {
		return Server{Revision: s.Revision}, false, nil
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
