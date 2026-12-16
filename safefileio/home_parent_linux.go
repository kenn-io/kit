package safefileio

import (
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
)

// hiddenHomeParent reports whether path is a folder above the effective user's
// home directory whose owner the user namespace hides. A sandboxed systemd user
// unit sees every root-owned folder that way. Whoever owns such a folder
// already controls the account, because they can replace its home directory.
func hiddenHomeParent(path string, owner uint32) bool {
	data, err := os.ReadFile("/proc/self/uid_map")
	if err != nil {
		return false
	}
	users, err := parseUIDMap(string(data))
	if err != nil || !users.mayBeRoot(owner) {
		return false
	}
	// Ask the account database: $HOME comes from the caller.
	account, err := user.LookupId(strconv.Itoa(os.Geteuid()))
	if err != nil {
		return false
	}
	if isParentOf(path, account.HomeDir) {
		return true
	}
	// Some systems link /home to another folder, such as /var/home.
	resolved, err := filepath.EvalSymlinks(account.HomeDir)
	return err == nil && isParentOf(path, resolved)
}

// isParentOf compares spelling only, so a path with dot components never matches.
func isParentOf(path, home string) bool {
	home = filepath.Clean(home)
	if !filepath.IsAbs(home) || home == path {
		return false
	}
	return path == "/" || strings.HasPrefix(home, path+"/")
}
