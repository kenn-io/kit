package daemon

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"

	"go.kenn.io/kit/safefileio"
)

const publicationIDKey = "publication_id"

// Publish writes a runtime record and, when token is nonempty, a private token
// file referenced by its token_path metadata. The returned function removes
// this publication on shutdown. Callers must serialize Publish, cleanup, and
// record updates for the same PID; updates must preserve publication_id.
func (s RuntimeStore) Publish(rec RuntimeRecord, token string) (func() error, error) {
	if err := s.prepareDir(); err != nil {
		return nil, err
	}
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return nil, fmt.Errorf("generate publication ID: %w", err)
	}
	rec.Metadata = maps.Clone(rec.Metadata)
	if rec.Metadata == nil {
		rec.Metadata = make(map[string]string)
	}
	rec.Metadata[publicationIDKey] = hex.EncodeToString(id)
	delete(rec.Metadata, "token_path")
	var tokenPath string
	if token != "" {
		file, err := safefileio.CreatePrivateTemp(s.Dir, "mcp-token-*")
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
	cleanup := func() error {
		var recordErr error
		if path != "" {
			current, readErr := s.Read(path)
			if readErr == nil && current.Metadata[publicationIDKey] == rec.Metadata[publicationIDKey] {
				recordErr = removePublicationFile(path)
			} else if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
				recordErr = fmt.Errorf("read publication record: %w", readErr)
			}
		}
		return errors.Join(recordErr, removePublicationFile(tokenPath))
	}
	if err != nil {
		return nil, errors.Join(err, cleanup())
	}
	return cleanup, nil
}

func removePublicationFile(path string) error {
	if path == "" {
		return nil
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove publication file %s: %w", path, err)
	}
	return nil
}
