package safefileio

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// OpenCredential opens one credential that a systemd user manager passed to
// this service. Name is the credential ID from LoadCredential= or
// SetCredential=, and $CREDENTIALS_DIRECTORY must be the directory a user
// manager makes for a unit: /run/user/<euid>/credentials/<unit>.
//
// A sandboxed user unit runs in a user namespace that does not map root, so
// root-owned directories show another owner and OpenSecretFile refuses every
// path. OpenCredential accepts a hidden owner for /, /run, and /run/user only.
// Those three must still deny group/other write, and the effective user must
// own everything below them. Each entry is opened relative to its checked
// parent without following links.
//
// Root and programs that gained privileges on exec are refused.
func OpenCredential(name string) (*os.File, error) {
	if !isPathComponent(name) {
		return nil, errors.New("credential name must be a single file name")
	}
	euid := os.Geteuid()
	if euid == 0 {
		return nil, errors.New("credentials of a systemd user service are unavailable to root")
	}
	auxv, err := unix.Auxv()
	if err != nil {
		return nil, fmt.Errorf("read process privileges: %w", err)
	}
	if err := refuseSecureExecution(auxv); err != nil {
		return nil, err
	}
	unit, ok := strings.CutPrefix(
		os.Getenv("CREDENTIALS_DIRECTORY"), "/run/user/"+strconv.Itoa(euid)+"/credentials/",
	)
	if !ok || !isPathComponent(unit) {
		return nil, errors.New("CREDENTIALS_DIRECTORY does not name a systemd user service's credentials")
	}
	data, err := os.ReadFile("/proc/self/uid_map")
	if err != nil {
		return nil, err
	}
	users, err := parseUIDMap(string(data))
	if err != nil {
		return nil, err
	}
	root, err := openSecretDirectory("/")
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	return openUserCredential(root, unit, name, uint32(euid), users.mayBeRoot)
}

func isPathComponent(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\x00")
}

// refuseSecureExecution rejects a process whose environment came from a less
// privileged caller, as secure_getenv does. Comparing real and effective IDs
// misses file capabilities and LSM transitions.
func refuseSecureExecution(auxv [][2]uintptr) error {
	for _, entry := range auxv {
		if entry[0] == unix.AT_SECURE {
			if entry[1] != 0 {
				return errors.New("credentials are unavailable to a program that gained privileges on exec")
			}
			return nil
		}
	}
	return errors.New("process privileges are unknown")
}

// openUserCredential walks from root to the credential. SystemOwner decides
// whether the owner of root, run, and run/user is trusted.
func openUserCredential(
	root *os.File, unit, name string, euid uint32, systemOwner func(uint32) bool,
) (*os.File, error) {
	userOwner := func(uid uint32) bool { return uid == euid }
	if err := validateCredentialDirectory(root, systemOwner); err != nil {
		return nil, err
	}
	current := root
	for _, step := range []struct {
		name    string
		trusted func(uint32) bool
	}{
		{"run", systemOwner},
		{"user", systemOwner},
		{strconv.FormatUint(uint64(euid), 10), userOwner},
		{"credentials", userOwner},
		{unit, userOwner},
	} {
		next, err := openEntry(current, step.name, unix.O_PATH|unix.O_DIRECTORY)
		if err != nil {
			return nil, err
		}
		defer func() { _ = next.Close() }()
		if err := validateCredentialDirectory(next, step.trusted); err != nil {
			return nil, err
		}
		current = next
	}
	file, err := openEntry(current, name, unix.O_RDONLY|unix.O_NONBLOCK)
	if err != nil {
		return nil, err
	}
	if err := validateCredential(file, euid); err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}

func openEntry(dir *os.File, name string, flags int) (*os.File, error) {
	path := strings.TrimSuffix(dir.Name(), "/") + "/" + name
	fd, err := unix.Openat(int(dir.Fd()), name, flags|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "openat", Path: path, Err: err}
	}
	return os.NewFile(uintptr(fd), path), nil
}

func validateCredentialDirectory(dir *os.File, trusted func(uint32) bool) error {
	info, err := dir.Stat()
	if err != nil {
		return err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !trusted(stat.Uid) {
		return fmt.Errorf("credential parent %s has an untrusted owner", dir.Name())
	}
	if info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%w %s", ErrWritableParent, dir.Name())
	}
	return validateSecretParentAccess(dir)
}

func validateCredential(file *os.File, euid uint32) error {
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if err := validateCredentialInfo(info, euid); err != nil {
		return err
	}
	return validateSecretAccess(file)
}

func validateCredentialInfo(info fs.FileInfo, euid uint32) error {
	// The user manager writes the file as the user. Unlike OpenSecretFile,
	// refuse a root-owned file, which can be world-readable.
	if stat, ok := info.Sys().(*syscall.Stat_t); !ok || stat.Uid != euid {
		return errors.New("credential is not owned by the effective user")
	}
	return validateSecretInfo(info, euid)
}

// uidRange is one line of /proc/self/uid_map, in this namespace's user IDs.
type uidRange struct{ first, count uint64 }

type uidRanges []uidRange

func parseUIDMap(data string) (uidRanges, error) {
	var ranges uidRanges
	for line := range strings.Lines(data) {
		var first, outside, count uint64
		if _, err := fmt.Sscan(line, &first, &outside, &count); err != nil {
			return nil, fmt.Errorf("parse uid_map: %w", err)
		}
		ranges = append(ranges, uidRange{first, count})
	}
	if len(ranges) == 0 {
		return nil, errors.New("uid_map is empty")
	}
	return ranges, nil
}

func (ranges uidRanges) contains(uid uint32) bool {
	for _, r := range ranges {
		if uint64(uid) >= r.first && uint64(uid)-r.first < r.count {
			return true
		}
	}
	return false
}

// mayBeRoot reports whether a file that shows uid as its owner belongs to root
// or can belong to root. The kernel shows the overflow user for an owner the
// namespace does not map. That owner can be root only if root is unmapped too.
func (ranges uidRanges) mayBeRoot(uid uint32) bool {
	return uid == 0 || !ranges.contains(0) && !ranges.contains(uid)
}
