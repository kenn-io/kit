package secretref

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"

	"go.kenn.io/kit/atomicfile"
	"go.kenn.io/kit/safefileio"
)

// WriteFile atomically replaces path with a private secret file. The parent
// must exist and satisfy the same policy used when reading the file.
// An error matching atomicfile.ErrPublished means the value is already visible.
func WriteFile(path, value string) error {
	configured, full, err := writePath(path)
	if err != nil {
		return err
	}
	if err := checkWriteValue(configured, value); err != nil {
		return err
	}
	resolved, release, err := safefileio.ResolveSecretPath(full)
	if err != nil {
		return writeError(configured, err)
	}
	defer release()
	return writeError(configured, atomicfile.WriteFile(resolved, []byte(value+"\n"), atomicfile.WithPrivate()))
}

var writeNew = atomicfile.WriteNew

// EnsureFile returns the existing secret or publishes a generated one when
// path is absent. Concurrent callers may each call generate, so it should only
// return a new value. The parent must exist and satisfy the read policy.
// An error matching atomicfile.ErrPublished means a value is already visible.
func EnsureFile(path string, generate func() (string, error)) (Secret, error) {
	configured, full, err := writePath(path)
	if err != nil {
		return Secret{}, err
	}
	if _, err := os.Lstat(full); !errors.Is(err, fs.ErrNotExist) {
		if err != nil {
			return Secret{}, writeError(configured, err)
		}
		return resolveFile(configured)
	}
	value, resolve, err := generateSecret(configured, full, generate)
	if err != nil {
		return Secret{}, err
	}
	resolved, release, err := resolve()
	if err != nil {
		return Secret{}, writeError(configured, err)
	}
	defer release()
	err = writeNew(resolved, []byte(value+"\n"), atomicfile.WithPrivate())
	secret := Secret{Value: value, Source: "file:" + configured}
	if errors.Is(err, atomicfile.ErrPublished) {
		return secret, writeError(configured, err)
	}
	if errors.Is(err, atomicfile.ErrStagingLeft) {
		return Secret{}, writeError(configured, err)
	}
	if errors.Is(err, fs.ErrExist) {
		return readFilePath(configured, resolved)
	}
	if err != nil {
		return Secret{}, writeError(configured, err)
	}
	return secret, nil
}

// generateSecret calls generate between two resolutions of full. The returned
// resolver fails if full no longer leads where it did before generate ran.
func generateSecret(configured, full string, generate func() (string, error)) (
	string, func() (string, func(), error), error,
) {
	// A failure leaves target empty; the returned resolver reports it.
	target, release, err := safefileio.ResolveSecretPath(full)
	if err == nil {
		release()
	}
	value, err := generate()
	if err != nil {
		return "", nil, &SourceError{Source: "file:" + configured, Reason: "secret generation failed"}
	}
	return value, func() (string, func(), error) {
		resolved, release, err := safefileio.ResolveSecretPath(full)
		if err == nil && resolved != target {
			release()
			return "", nil, errors.New("secret path changed during generation")
		}
		return resolved, release, err
	}, checkWriteValue(configured, value)
}

func writePath(path string) (string, string, error) {
	configured := strings.TrimSpace(path)
	if configured == "" {
		return "", "", &SourceError{Source: "file:", Reason: "file selector is empty"}
	}
	full, err := expandFilePath(configured)
	return configured, full, err
}

func checkWriteValue(configured, value string) error {
	if _, err := checkedSecret(value, "file:"+configured, "file is empty"); err != nil {
		return err
	}
	if strings.HasSuffix(value, "\r") || strings.HasSuffix(value, "\n") {
		return &SourceError{Source: "file:" + configured, Reason: "secret ends with a newline"}
	}
	if len(value) > (64<<10)-1 {
		return &SourceError{Source: "file:" + configured, Reason: "file exceeds 64 KiB"}
	}
	return nil
}

func writeError(configured string, err error) error {
	if err == nil {
		return nil
	}
	reason := "file or parent directory is untrusted or could not be written"
	switch {
	case errors.Is(err, safefileio.ErrWritableParent):
		reason = "parent directory is writable by group or others"
	case errors.Is(err, fs.ErrNotExist):
		reason = "parent directory is missing"
	case errors.Is(err, fs.ErrPermission):
		reason = "file or parent directory is not writable"
	case errors.Is(err, fs.ErrExist):
		reason = "file already exists"
	}
	var published error
	if errors.Is(err, atomicfile.ErrNotDurable) {
		published = atomicfile.ErrNotDurable
	} else if errors.Is(err, atomicfile.ErrPublished) {
		published = atomicfile.ErrPublished
	}
	if published != nil {
		reason = "file was written but a later step failed"
	} else if errors.Is(err, atomicfile.ErrStagingLeft) {
		reason = "temporary secret file could not be removed"
	}
	source := &SourceError{Source: "file:" + configured, Reason: reason}
	if errors.Is(err, atomicfile.ErrStagingLeft) {
		return errors.Join(published, atomicfile.ErrStagingLeft, source)
	}
	if published != nil {
		return fmt.Errorf("%w: %w", published, source)
	}
	return source
}
