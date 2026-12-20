package daemon

import (
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	"os"

	"go.kenn.io/kit/fsname"
	"go.kenn.io/kit/safefileio"
)

const publicationIDKey = "publication_id"

type publishOptions struct {
	tokenPrefix string
}

// PublishOption configures RuntimeStore.Publish.
type PublishOption func(*publishOptions)

// WithTokenPrefix sets the literal filename prefix before the random suffix
// of a private token file. It defaults to the store prefix followed by "-token-".
func WithTokenPrefix(prefix string) PublishOption {
	return func(opts *publishOptions) {
		opts.tokenPrefix = prefix
	}
}

// Publish writes a runtime record and, when token is nonempty, a private token
// file referenced by its token_path metadata. The returned function removes
// this publication on shutdown. Callers must serialize Publish, cleanup, and
// record updates for the same PID. The publication_id and token_path metadata
// keys are reserved; record updates must preserve them.
// A failure after the record is published does not restore an earlier record.
func (s RuntimeStore) Publish(rec RuntimeRecord, token string, options ...PublishOption) (func() error, error) {
	if _, err := s.recordPath(rec); err != nil {
		return nil, err
	}
	opts := publishOptions{tokenPrefix: s.prefix() + "-token-"}
	for _, option := range options {
		option(&opts)
	}
	if err := fsname.Check(opts.tokenPrefix); err != nil {
		return nil, fmt.Errorf("publication token prefix: %w", err)
	}
	if err := s.prepareFile(""); err != nil {
		return nil, err
	}
	rec.Metadata = maps.Clone(rec.Metadata)
	if rec.Metadata == nil {
		rec.Metadata = make(map[string]string)
	}
	rec.Metadata[publicationIDKey] = rand.Text()
	delete(rec.Metadata, "token_path")
	var tokenPath string
	if token != "" {
		file, err := safefileio.CreatePrivateTemp(s.Dir, opts.tokenPrefix)
		if err != nil {
			return nil, fmt.Errorf("create publication token: %w", err)
		}
		tokenPath = file.Name()
		_, writeErr := file.WriteString(token)
		if err := errors.Join(writeErr, file.Close()); err != nil {
			return nil, errors.Join(fmt.Errorf("write publication token: %w", err), removePublicationFile(tokenPath))
		}
		rec.Metadata["token_path"] = tokenPath
	}
	path, err := s.Write(rec)
	cleanup := s.publicationCleanup(path, tokenPath, rec.Metadata[publicationIDKey])
	if err != nil {
		return nil, errors.Join(err, cleanup())
	}
	return cleanup, nil
}

func (s RuntimeStore) publicationCleanup(path, tokenPath, publicationID string) func() error {
	done := false
	cleanup := func() error {
		if path != "" {
			// Avoid Read's directory preparation when the record is already gone.
			if _, statErr := os.Lstat(path); errors.Is(statErr, os.ErrNotExist) {
				return removePublicationFile(tokenPath)
			} else if statErr != nil {
				return fmt.Errorf("stat publication record: %w", statErr)
			}
			current, readErr := s.Read(path)
			if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
				return fmt.Errorf("read publication record: %w", readErr)
			}
			if readErr == nil {
				if current.Metadata[publicationIDKey] == publicationID {
					if err := removePublicationFile(path); err != nil {
						return err
					}
				} else if tokenPath != "" && current.Metadata["token_path"] == tokenPath {
					return nil
				}
			}
		}
		return removePublicationFile(tokenPath)
	}
	return func() error {
		if done {
			return nil
		}
		if err := cleanup(); err != nil {
			return err
		}
		done = true
		return nil
	}
}

var removePublicationPath = os.Remove

func removePublicationFile(path string) error {
	if path == "" {
		return nil
	}
	if err := removePublicationPath(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove publication file %s: %w", path, err)
	}
	return nil
}
