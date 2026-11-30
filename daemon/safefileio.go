package daemon

import "go.kenn.io/kit/safefileio"

var ensurePrivateRuntimeDir = safefileio.EnsurePrivateDir

func validatePrivateRuntimeDir(path string) error {
	return safefileio.ValidatePrivateDir(path)
}

func validatePrivateRuntimeDirForWrite(path string) error {
	return safefileio.ValidatePrivateDirForWrite(path)
}

var openRuntimeFile = safefileio.OpenCurrentUserFile
