//go:build windows

package safefileio

import (
	"errors"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

type tokenOwner struct {
	Owner *windows.SID
}

func currentWindowsUserSID() (*windows.SID, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, err
	}
	if user.User.Sid == nil {
		return nil, errors.New("current token user is missing")
	}
	sid, err := user.User.Sid.Copy()
	runtime.KeepAlive(user)
	return sid, err
}

func currentWindowsOwnerSID() (*windows.SID, error) {
	token := windows.GetCurrentProcessToken()
	n := uint32(64)
	for {
		buf := make([]byte, n)
		err := windows.GetTokenInformation(token, windows.TokenOwner, &buf[0], uint32(len(buf)), &n)
		if err == nil {
			owner := (*tokenOwner)(unsafe.Pointer(&buf[0]))
			if owner.Owner == nil {
				return nil, errors.New("current token owner is missing")
			}
			sid, err := owner.Owner.Copy()
			runtime.KeepAlive(buf)
			return sid, err
		}
		if !errors.Is(err, windows.ERROR_INSUFFICIENT_BUFFER) {
			return nil, err
		}
		if n <= uint32(len(buf)) {
			return nil, err
		}
	}
}

// isEnabledWindowsAdministrators reports whether sid is built-in Administrators
// and the caller has that group enabled. Elevated processes create files owned
// by the group unless their default owner is the user, as in a Git for Windows
// hook. A non-elevated administrator holds the group as deny-only.
func isEnabledWindowsAdministrators(sid *windows.SID) (bool, error) {
	if !sid.IsWellKnown(windows.WinBuiltinAdministratorsSid) {
		return false, nil
	}
	// Token.IsMember would check the thread's token, which differs from the
	// process token under impersonation.
	groups, err := windows.GetCurrentProcessToken().GetTokenGroups()
	if err != nil {
		return false, err
	}
	for _, group := range groups.AllGroups() {
		if group.Sid.Equals(sid) {
			return group.Attributes&windows.SE_GROUP_ENABLED != 0, nil
		}
	}
	return false, nil
}

func windowsOwnerMatches(owner *windows.SID, allowed ...*windows.SID) bool {
	if owner == nil {
		return false
	}
	for _, sid := range allowed {
		if sid != nil && owner.Equals(sid) {
			return true
		}
	}
	return false
}
