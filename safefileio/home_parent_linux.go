package safefileio

import (
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"syscall"
)

// hiddenHomeParents accepts the folders and links that lead to the effective
// user's home directory when the user namespace hides their owner. A sandboxed
// systemd user unit sees every root-owned folder that way. Whoever owns such a
// folder already controls the account, because they can replace its home.
func hiddenHomeParents() hiddenOwner {
	return hiddenParentsOf(func() (string, error) {
		// Ask the account database: $HOME comes from the caller.
		account, err := user.LookupId(strconv.Itoa(os.Geteuid()))
		if err != nil {
			return "", err
		}
		return account.HomeDir, nil
	})
}

func hiddenParentsOf(lookupHome func() (string, error)) hiddenOwner {
	// Most processes can see root and never get here.
	parents := sync.OnceValue(func() []fs.FileInfo {
		data, err := os.ReadFile("/proc/self/uid_map")
		if err != nil {
			return nil
		}
		users, err := parseUIDMap(string(data))
		if err != nil {
			return nil
		}
		home, err := lookupHome()
		if err != nil {
			return nil
		}
		return homeParents(home, uint32(os.Geteuid()), users.mayBeRoot)
	})
	return func(entry fs.FileInfo, _ string) bool { return isOneOf(entry, parents()) }
}

// homeParents walks to home as a secret read does and returns each folder and
// link with a hidden owner who can redirect that walk. It returns nothing if
// the walk fails.
func homeParents(home string, uid uint32, hidden func(uint32) bool) []fs.FileInfo {
	var found []fs.FileInfo
	resolved, err := trustedSecretPath(filepath.Clean(home), uid, func(entry fs.FileInfo, step string) bool {
		stat, ok := entry.Sys().(*syscall.Stat_t)
		if !ok || !hidden(stat.Uid) {
			return false
		}
		// An owner can replace the entries of a folder, but cannot change where
		// its "." or ".." leads. The walk may pass such a folder without
		// trusting it as the parent of a secret.
		if step != "" && step != "." && step != ".." {
			found = append(found, entry)
		}
		return true
	})
	if err != nil {
		return nil
	}
	// A link can pass through home and come back. Home must belong to the user.
	self, err := os.Stat(resolved)
	if err != nil {
		return nil
	}
	return slices.DeleteFunc(found, func(entry fs.FileInfo) bool { return os.SameFile(entry, self) })
}

// isOneOf compares the files themselves, since one folder has many spellings.
func isOneOf(entry fs.FileInfo, entries []fs.FileInfo) bool {
	return slices.ContainsFunc(entries, func(other fs.FileInfo) bool { return os.SameFile(entry, other) })
}
