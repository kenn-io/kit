package daemon

import "go.kenn.io/kit/safefileio"

func ensurePrivateRuntimeDir(path string) error {
	return safefileio.EnsurePrivateDir(path)
}

func validatePrivateRuntimeDir(path string) error {
	return safefileio.ValidatePrivateDir(path)
}

func validatePrivateRuntimeDirForWrite(path string) error {
	return safefileio.ValidatePrivateDirForWrite(path)
}

var openRuntimeFile = safefileio.OpenCurrentUserFile
