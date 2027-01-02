package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/kit/atomicfile"
	"go.kenn.io/kit/fsname"
	"go.kenn.io/kit/internal/renamebusy"
	"go.kenn.io/kit/safefileio"
)

// RuntimeRecord is the on-disk daemon.<pid>.json shape used for discovery.
type RuntimeRecord struct {
	PID               int               `json:"pid"`
	ProcessIdentity   ProcessIdentity   `json:"process_identity,omitempty"`
	ProcessIdentityV2 ProcessIdentity   `json:"process_identity_v2,omitempty"`
	Network           string            `json:"network,omitempty"`
	Address           string            `json:"address"`
	Service           string            `json:"service,omitempty"`
	Version           string            `json:"version,omitempty"`
	StartedAt         time.Time         `json:"started_at,omitempty"`
	Metadata          map[string]string `json:"metadata,omitempty"`

	// SourcePath is set by List and ignored on disk.
	SourcePath string `json:"-"`
}

// NewRuntimeRecord returns a record for the current process.
func NewRuntimeRecord(service, version string, ep Endpoint) RuntimeRecord {
	pid := os.Getpid()
	legacyIdentity, identityV2 := runtimeProcessIdentities(pid)
	return RuntimeRecord{
		PID:               pid,
		ProcessIdentity:   legacyIdentity,
		ProcessIdentityV2: identityV2,
		Network:           ep.Network,
		Address:           ep.Address,
		Service:           service,
		Version:           version,
		StartedAt:         time.Now().UTC(),
	}
}

// Endpoint returns the daemon endpoint described by r.
func (r RuntimeRecord) Endpoint() Endpoint {
	network := r.Network
	address := r.Address
	if path, ok := strings.CutPrefix(address, "unix://"); ok {
		network = NetworkUnix
		address = path
	}
	if network == "" {
		network = NetworkTCP
	}
	return Endpoint{Network: network, Address: address}
}

// RuntimeStore owns daemon runtime files in a directory.
type RuntimeStore struct {
	Dir    string
	Prefix string
	// ValidateFiles opts into validation before deep repair where it is not enabled
	// by default. Windows always validates. On Windows, List skips validated records
	// whose contents cannot be read. Failed or unsupported permission checks use deep repair.
	// On Windows, other descendants are repaired only when a directory or relevant file check fails.
	ValidateFiles bool
}

func (s RuntimeStore) validateFiles() bool { return s.ValidateFiles || runtime.GOOS == "windows" }

const (
	runtimeWriteCheckPattern = ".%s.write-check-*"
	// maxRuntimePrefixBytes leaves room in the portable 255-byte component
	// limit for .<prefix>.<19-digit PID>.json.tmp-<10-digit random value>.
	maxRuntimePrefixBytes = 214
)

func (s RuntimeStore) prefix() string {
	if s.Prefix == "" {
		return "daemon"
	}
	return s.Prefix
}

func (s RuntimeStore) validatePrefix() (string, error) {
	prefix := s.prefix()
	// The prefix becomes part of every runtime file name, so it must be a
	// name that works on every OS: "a:b" would name an NTFS stream and
	// "NUL" a device on Windows.
	if err := fsname.Check(prefix); err != nil {
		return "", fmt.Errorf("runtime prefix %q must be a portable basename: %w", prefix, err)
	}
	if len(prefix) > maxRuntimePrefixBytes {
		return "", fmt.Errorf(
			"runtime prefix %q exceeds %d bytes: %w",
			prefix, maxRuntimePrefixBytes, fsname.ErrNotPortable,
		)
	}
	return prefix, nil
}

func (s RuntimeStore) validateDir() error {
	if s.Dir == "" {
		return errors.New("runtime dir is empty")
	}
	if !filepath.IsAbs(s.Dir) {
		return fmt.Errorf("runtime dir %q must be absolute", s.Dir)
	}
	return nil
}

func (s RuntimeStore) prepareDir() error {
	if err := s.validateDir(); err != nil {
		return err
	}
	if err := ensurePrivateRuntimeDir(s.Dir); err != nil {
		return fmt.Errorf("prepare runtime dir: %w", err)
	}
	return nil
}

func (s RuntimeStore) prepareDirForRecords(prefix string) error {
	if s.validateFiles() && s.validateDir() == nil && validatePrivateRuntimeDirForWrite(s.Dir) == nil {
		if _, err := s.scanValidated(prefix, false, true); err == nil {
			return nil
		}
	}
	return s.prepareDir()
}

func (s RuntimeStore) prepareFile(path string) error {
	if s.validateFiles() && s.validateDir() == nil && validatePrivateRuntimeDirForWrite(s.Dir) == nil {
		if path == "" {
			return nil
		}
		if err := validateLockFile(path); err == nil || renamebusy.Busy(err) {
			return err
		}
	}
	return s.prepareDir()
}

// CheckWritable verifies that the calling process can create and remove a file
// in the runtime directory. It is an advisory preflight: it does not guarantee
// future access or that a child process has the same permissions.
func (s RuntimeStore) CheckWritable() error {
	prefix, err := s.validatePrefix()
	if err != nil {
		return err
	}
	if err := s.prepareFile(""); err != nil {
		return err
	}
	probe, err := os.CreateTemp(s.Dir, fmt.Sprintf(runtimeWriteCheckPattern, prefix))
	if err != nil {
		return fmt.Errorf("create runtime write check: %w", err)
	}
	probePath := probe.Name()
	if err := probe.Close(); err != nil {
		_ = os.Remove(probePath)
		return fmt.Errorf("close runtime write check: %w", err)
	}
	if err := os.Remove(probePath); err != nil {
		return fmt.Errorf("remove runtime write check: %w", err)
	}
	return nil
}

// Path returns the runtime file path for pid.
func (s RuntimeStore) Path(pid int) (string, error) {
	prefix, err := s.validatePrefix()
	if err != nil {
		return "", err
	}
	if pid <= 0 {
		return "", errors.New("pid must be > 0")
	}
	return filepath.Join(s.Dir, fmt.Sprintf("%s.%d.json", prefix, pid)), nil
}

// LockPath returns the path used to serialize daemon auto-starts for the store.
func (s RuntimeStore) LockPath() (string, error) {
	path, err := s.startLockPath()
	if err != nil {
		return "", err
	}
	if err := s.prepareFile(path); err != nil {
		return "", err
	}
	return path, nil
}

func validateLockFile(path string) error {
	file, err := openRuntimeFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return errors.Join(safefileio.ValidateTrustedFile(file), file.Close())
}

func (s RuntimeStore) startLockPath() (string, error) {
	prefix, err := s.validatePrefix()
	if err != nil {
		return "", err
	}
	if err := s.validateDir(); err != nil {
		return "", err
	}
	return filepath.Join(s.Dir, prefix+".lock"), nil
}

// ListenLockPath returns the path used to serialize daemon server listen setup
// for the store.
func (s RuntimeStore) ListenLockPath() (string, error) {
	prefix, err := s.validatePrefix()
	if err != nil {
		return "", err
	}
	path := filepath.Join(s.Dir, prefix+".listen.lock")
	if err := s.prepareFile(path); err != nil {
		return "", err
	}
	return path, nil
}

// Write saves rec atomically and returns the final path.
func (s RuntimeStore) Write(rec RuntimeRecord) (string, error) {
	final, err := s.recordPath(rec)
	if err != nil {
		return "", err
	}
	if rec.StartedAt.IsZero() {
		rec.StartedAt = time.Now().UTC()
	}
	if err := s.prepareDirForRecords(s.prefix()); err != nil {
		return "", err
	}
	body, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal runtime record: %w", err)
	}
	// A runtime record is useful only while its process is alive.
	if err := writeAtomicFile(final, body, runtimeRecordPermissions(), atomicfile.WithoutSync()); err != nil {
		return "", fmt.Errorf("write runtime file: %w", err)
	}
	return final, nil
}

func (s RuntimeStore) recordPath(rec RuntimeRecord) (string, error) {
	if rec.Address == "" {
		return "", errors.New("runtime address is empty")
	}
	return s.Path(rec.PID)
}

var writeAtomicFile = atomicfile.WriteFile

// Read parses one runtime file.
func (s RuntimeStore) Read(path string) (RuntimeRecord, error) {
	if err := s.prepareFile(path); err != nil {
		return RuntimeRecord{}, err
	}
	return s.readPrepared(path)
}

func (s RuntimeStore) readPrepared(path string) (RuntimeRecord, error) {
	file, err := openRuntimeFile(path)
	if err != nil {
		return RuntimeRecord{}, err
	}
	defer func() { _ = file.Close() }()
	body, err := readRuntimeFile(file)
	if err != nil {
		return RuntimeRecord{}, err
	}
	return parseRuntimeFile(path, body)
}

func readRuntimeFile(file *os.File) ([]byte, error) {
	body, err := io.ReadAll(file)
	if err != nil {
		return nil, fmt.Errorf("read runtime file %s: %w", file.Name(), err)
	}
	return body, nil
}

func parseRuntimeFile(path string, body []byte) (RuntimeRecord, error) {
	var rec RuntimeRecord
	if err := json.Unmarshal(body, &rec); err != nil {
		return RuntimeRecord{}, fmt.Errorf("parse runtime file %s: %w", path, err)
	}
	rec.SourcePath = path
	return rec, nil
}

// List returns valid runtime records in deterministic order. Malformed files
// and temp files are ignored.
func (s RuntimeStore) List() ([]RuntimeRecord, error) {
	prefix, err := s.validatePrefix()
	if err != nil {
		return nil, err
	}
	validateDir, failOnRead := validatePrivateRuntimeDir, true
	if runtime.GOOS == "windows" {
		validateDir, failOnRead = validatePrivateRuntimeDirForWrite, false
	}
	records, err := s.records(prefix, validateDir, failOnRead)
	return slices.DeleteFunc(records, func(rec RuntimeRecord) bool { return rec.Address == "" }), err
}

// records returns the records whose filename PID matches their own, reading
// each validated file once when validateDir accepts the directory as it is.
// failOnRead sends a record that can't be read to repair instead of skipping it.
// A missing runtime directory returns no records without creating it.
func (s RuntimeStore) records(prefix string, validateDir func(string) error, failOnRead bool) ([]RuntimeRecord, error) {
	if err := s.validateDir(); err != nil {
		return nil, err
	}
	if _, err := os.Lstat(filepath.Clean(s.Dir)); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if s.validateFiles() && validateDir(s.Dir) == nil {
		if records, err := s.scanValidated(prefix, true, failOnRead); err == nil {
			return records, nil
		}
	}
	if err := s.prepareDir(); err != nil {
		return nil, err
	}
	return s.listPrepared(prefix)
}

func openValidated(path string) (*os.File, error) {
	file, err := openRuntimeFile(path)
	if err != nil {
		return nil, err
	}
	if err := safefileio.ValidateTrustedFile(file); err != nil {
		return nil, errors.Join(err, file.Close())
	}
	return file, nil
}

func (s RuntimeStore) scanValidated(prefix string, read, failOnRead bool) ([]RuntimeRecord, error) {
	entries, err := os.ReadDir(s.Dir)
	if err != nil {
		return nil, fmt.Errorf("read runtime dir: %w", err)
	}
	var records []RuntimeRecord
	for _, entry := range entries {
		pid, ok := pidFromName(prefix, entry.Name())
		if !entry.Type().IsRegular() || !ok {
			continue
		}
		file, err := openValidated(filepath.Join(s.Dir, entry.Name()))
		if errors.Is(err, os.ErrNotExist) || renamebusy.Busy(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !read {
			_ = file.Close()
			continue
		}
		body, err := readRuntimeFile(file)
		_ = file.Close()
		if err != nil && failOnRead {
			return nil, err
		}
		if err != nil {
			continue
		}
		rec, err := parseRuntimeFile(file.Name(), body)
		if err == nil && rec.PID == pid {
			records = append(records, rec)
		}
	}
	if read {
		sortRuntimeRecords(records)
	}
	return records, nil
}

func (s RuntimeStore) listPrepared(prefix string) ([]RuntimeRecord, error) {
	entries, err := os.ReadDir(s.Dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read runtime dir: %w", err)
	}
	var records []RuntimeRecord
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		filenamePID, ok := pidFromName(prefix, name)
		if !ok {
			continue
		}
		path := filepath.Join(s.Dir, name)
		rec, err := s.readPrepared(path)
		if err != nil || rec.PID != filenamePID {
			continue
		}
		records = append(records, rec)
	}
	sortRuntimeRecords(records)
	return records, nil
}

func sortRuntimeRecords(records []RuntimeRecord) {
	sort.Slice(records, func(i, j int) bool {
		if records[i].StartedAt.Equal(records[j].StartedAt) {
			return records[i].PID < records[j].PID
		}
		return records[i].StartedAt.Before(records[j].StartedAt)
	})
}

// CleanupDead removes runtime files whose filename PID matches the record PID
// and whose process is no longer alive (see RuntimeProcessAlive), along with
// any private token file created by Publish in the runtime directory and
// referenced solely by a removed record. Records this caller can't judge (see
// AGENTS.md), malformed files, and PID-mismatched files are left in place for
// human inspection. An addressless record is also kept while its filename PID
// is live.
func (s RuntimeStore) CleanupDead() (int, error) {
	prefix, err := s.validatePrefix()
	if err != nil {
		return 0, err
	}
	records, err := s.records(prefix, validatePrivateRuntimeDirForWrite, false)
	if err != nil {
		return 0, err
	}
	cleanDir := filepath.Clean(s.Dir)
	dirInfo, dirErr := os.Stat(cleanDir)
	dead := make([]bool, len(records))
	keptTokens := make(map[string]struct{})
	for i, rec := range records {
		if (rec.Address != "" || !ProcessAlive(rec.PID)) && !RuntimeProcessAlive(rec) {
			dead[i] = true
			continue
		}
		if base, ok := tokenBaseInDir(dirInfo, dirErr, rec.Metadata["token_path"]); ok {
			keptTokens[base] = struct{}{}
		}
	}
	removed := 0
	for i, rec := range records {
		if !dead[i] {
			continue
		}
		if rec.Metadata[publicationIDKey] != "" {
			if err := s.removeDeadToken(prefix, cleanDir, dirInfo, dirErr, rec.Metadata["token_path"], keptTokens); err != nil {
				continue
			}
		}
		if removePublicationPath(rec.SourcePath) == nil {
			removed++
		}
	}
	return removed, nil
}

func tokenBaseInDir(dirInfo os.FileInfo, dirErr error, tokenPath string) (string, bool) {
	if tokenPath == "" || dirErr != nil {
		return "", false
	}
	cleanToken := filepath.Clean(tokenPath)
	tokenDirInfo, err := os.Stat(filepath.Dir(cleanToken))
	if err != nil || !os.SameFile(dirInfo, tokenDirInfo) {
		return "", false
	}
	base := filepath.Base(cleanToken)
	if base == "" || base == "." || base == ".." {
		return "", false
	}
	return base, true
}

func (s RuntimeStore) removeDeadToken(
	prefix, cleanDir string,
	dirInfo os.FileInfo,
	dirErr error,
	tokenPath string,
	keptTokens map[string]struct{},
) error {
	base, ok := tokenBaseInDir(dirInfo, dirErr, tokenPath)
	if !ok {
		return nil
	}
	if _, isRecord := pidFromName(prefix, base); isRecord {
		return nil
	}
	if base == prefix+".lock" || base == prefix+".listen.lock" {
		return nil
	}
	if _, kept := keptTokens[base]; kept {
		return nil
	}
	target := filepath.Join(cleanDir, base)
	info, err := os.Lstat(target)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	if err := removePublicationPath(target); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

type recordFile struct {
	pid  int
	path string
}

func (s RuntimeStore) recordFiles() ([]recordFile, error) {
	entries, err := os.ReadDir(s.Dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read runtime dir: %w", err)
	}
	var files []recordFile
	for _, entry := range entries {
		pid, ok := pidFromName(s.prefix(), entry.Name())
		if ok && !entry.IsDir() {
			files = append(files, recordFile{pid: pid, path: filepath.Join(s.Dir, entry.Name())})
		}
	}
	return files, nil
}

func pidFromName(prefix, name string) (int, bool) {
	filePrefix := prefix + "."
	if !strings.HasPrefix(name, filePrefix) || !strings.HasSuffix(name, ".json") {
		return 0, false
	}
	mid := strings.TrimSuffix(strings.TrimPrefix(name, filePrefix), ".json")
	pid, err := strconv.ParseInt(mid, 10, 32)
	if err != nil || pid <= 0 {
		return 0, false
	}
	return int(pid), true
}
