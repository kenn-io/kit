package safefileio

import (
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"sync"
)

// hiddenHomeParents accepts the folders and links that lead to the effective
// user's home directory when the user namespace hides their owner. A sandboxed
// systemd user unit sees every root-owned folder that way. Whoever owns such a
// folder already controls the account, because they can replace its home.
func hiddenHomeParents() func(path string, owner uint32) bool {
	return hiddenParentsOf(func() (string, error) {
		// Ask the account database: $HOME comes from the caller.
		account, err := user.LookupId(strconv.Itoa(os.Geteuid()))
		if err != nil {
			return "", err
		}
		return account.HomeDir, nil
	})
}

func hiddenParentsOf(lookupHome func() (string, error)) func(path string, owner uint32) bool {
	// Most processes can see root and never get here.
	parents := sync.OnceValue(func() map[string]uint32 {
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
		// Walk to home as a secret read does, so links on the way get the same
		// checks and spelling. The walk stops before it checks home itself.
		found := map[string]uint32{}
		if _, err := trustedSecretPath(filepath.Clean(home), func(path string, owner uint32) bool {
			if users.mayBeRoot(owner) {
				found[path] = owner
			}
			return users.mayBeRoot(owner)
		}); err != nil {
			return nil
		}
		return found
	})
	return func(path string, owner uint32) bool {
		hidden, ok := parents()[path]
		return ok && hidden == owner
	}
}
