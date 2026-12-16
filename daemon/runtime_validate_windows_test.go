//go:build windows

package daemon_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"unsafe"

	"github.com/gofrs/flock"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"

	"go.kenn.io/kit/daemon"
	"go.kenn.io/kit/fslink"
	"go.kenn.io/kit/safefileio"
)

func TestRuntimeStoreDefaultAvoidsRepair(t *testing.T) {
	for _, operation := range []string{"list", "write", "publish", "cleanup", "read", "writable", "lock-path", "listen-lock-path", "start", "try-start", "owner"} {
		t.Run(operation, func(t *testing.T) {
			store := daemon.RuntimeStore{Dir: filepath.Join(t.TempDir(), "runtime")}
			path, err := store.Write(daemon.RuntimeRecord{PID: os.Getpid(), Address: "127.0.0.1:123"})
			require.NoError(t, err)
			child := filepath.Join(store.Dir, "nested", "deeper", "file")
			require.NoError(t, os.MkdirAll(filepath.Dir(child), 0o700))
			require.NoError(t, os.WriteFile(child, nil, 0o600))
			before := changeTime(t, child)
			switch operation {
			case "list":
				records, err := store.List()
				require.NoError(t, err)
				require.Len(t, records, 1)
			case "write":
				_, err := store.Write(daemon.RuntimeRecord{PID: os.Getpid(), Address: "127.0.0.1:456"})
				require.NoError(t, err)
			case "publish":
				cleanup, err := store.Publish(daemon.RuntimeRecord{PID: os.Getpid(), Address: "127.0.0.1:456"}, "synthetic-token")
				require.NoError(t, err)
				require.NoError(t, cleanup())
			case "cleanup":
				count, err := store.CleanupDead()
				require.NoError(t, err)
				require.Zero(t, count)
			case "read":
				record, err := store.Read(path)
				require.NoError(t, err)
				require.Equal(t, os.Getpid(), record.PID)
			case "writable":
				require.NoError(t, store.CheckWritable())
			case "lock-path":
				_, err := store.LockPath()
				require.NoError(t, err)
			case "listen-lock-path":
				_, err := store.ListenLockPath()
				require.NoError(t, err)
			case "start":
				release, err := store.AcquireStartLock(t.Context())
				require.NoError(t, err)
				release()
			case "try-start":
				release, acquired, err := store.TryAcquireStartLock(t.Context())
				require.NoError(t, err)
				require.True(t, acquired)
				release()
			case "owner":
				release, err := store.AcquireOwnerLock(t.Context())
				require.NoError(t, err)
				release()
			}
			require.Equal(t, before, changeTime(t, child))
		})
	}
}

func TestRuntimeStoreBusyRecordAvoidsRepair(t *testing.T) {
	for _, operation := range []string{"list", "write", "cleanup", "read", "lock-path", "repair-later-record"} {
		t.Run(operation, func(t *testing.T) {
			store := daemon.RuntimeStore{Dir: filepath.Join(t.TempDir(), "runtime")}
			_, err := store.Write(daemon.RuntimeRecord{PID: 100, Address: "127.0.0.1:100"})
			require.NoError(t, err)
			busyPath, err := store.Write(daemon.RuntimeRecord{PID: 200, Address: "127.0.0.1:200"})
			require.NoError(t, err)
			if operation == "lock-path" {
				busyPath, err = store.LockPath()
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(busyPath, nil, 0o600))
			}
			child := filepath.Join(store.Dir, "nested", "deeper", "file")
			require.NoError(t, os.MkdirAll(filepath.Dir(child), 0o700))
			require.NoError(t, os.WriteFile(child, nil, 0o600))
			var broadPath, broadBefore string
			if operation == "repair-later-record" {
				broadPath, err = store.Write(daemon.RuntimeRecord{PID: 300, Address: "127.0.0.1:300"})
				require.NoError(t, err)
				setBroadACL(t, broadPath)
				broadBefore = fileDACL(t, broadPath)
			}
			path16, err := windows.UTF16PtrFromString(busyPath)
			require.NoError(t, err)
			handle, err := windows.CreateFile(path16, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, windows.CloseHandle(handle)) })
			before := changeTime(t, child)
			switch operation {
			case "list":
				records, err := store.List()
				require.NoError(t, err)
				require.Len(t, records, 1)
				require.Equal(t, 100, records[0].PID)
			case "write":
				path, err := store.Write(daemon.RuntimeRecord{PID: 300, Address: "127.0.0.1:300"})
				require.NoError(t, err)
				require.FileExists(t, path)
			case "cleanup":
				_, err := store.CleanupDead()
				require.NoError(t, err)
				require.FileExists(t, busyPath)
			case "read":
				_, err := store.Read(busyPath)
				require.ErrorIs(t, err, windows.ERROR_SHARING_VIOLATION)
			case "lock-path":
				_, err := store.LockPath()
				require.ErrorIs(t, err, windows.ERROR_SHARING_VIOLATION)
			case "repair-later-record":
				_, err := store.List()
				require.NoError(t, err)
				require.NotEqual(t, broadBefore, fileDACL(t, broadPath))
			}
			if operation == "repair-later-record" {
				require.NotEqual(t, before, changeTime(t, child))
			} else {
				require.Equal(t, before, changeTime(t, child))
			}
		})
	}
}

func changeTime(t *testing.T, path string) int64 {
	t.Helper()
	file, err := os.Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, file.Close()) })
	var info struct {
		CreationTime, LastAccessTime, LastWriteTime, ChangeTime int64
		FileAttributes                                          uint32
	}
	require.NoError(t, windows.GetFileInformationByHandleEx(windows.Handle(file.Fd()), windows.FileBasicInfo, (*byte)(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))))
	return info.ChangeTime
}

func TestRuntimeStoreListenWithoutRepair(t *testing.T) {
	socket := unixSocketPath(t)
	store := daemon.RuntimeStore{Dir: filepath.Dir(socket)}
	require.NoError(t, safefileio.EnsurePrivateDir(store.Dir))
	child := filepath.Join(store.Dir, "nested", "deeper", "file")
	require.NoError(t, os.MkdirAll(filepath.Dir(child), 0o700))
	require.NoError(t, os.WriteFile(child, nil, 0o600))
	before := changeTime(t, child)
	listener, err := daemon.Listen(t.Context(), daemon.Endpoint{Network: daemon.NetworkUnix, Address: socket}, daemon.WithRuntimeStore(store))
	require.NoError(t, err)
	require.NoError(t, listener.Close())
	require.Equal(t, before, changeTime(t, child))
}

func TestRuntimeStoreRepairsRelevantFile(t *testing.T) {
	for _, operation := range []string{"read", "start", "owner", "listen"} {
		t.Run(operation, func(t *testing.T) {
			store := daemon.RuntimeStore{Dir: filepath.Join(t.TempDir(), "runtime")}
			path, err := store.Write(daemon.RuntimeRecord{PID: os.Getpid(), Address: "127.0.0.1:123"})
			require.NoError(t, err)
			switch operation {
			case "start":
				path, err = store.LockPath()
			case "owner":
				path = filepath.Join(store.Dir, "daemon.lock.owner")
			case "listen":
				path, err = store.ListenLockPath()
			}
			require.NoError(t, err)
			if operation != "read" {
				require.NoError(t, os.WriteFile(path, nil, 0o600))
			}
			setBroadACL(t, path)
			before := fileDACL(t, path)
			switch operation {
			case "read":
				record, err := store.Read(path)
				require.NoError(t, err)
				require.Equal(t, os.Getpid(), record.PID)
			case "start":
				release, err := store.AcquireStartLock(t.Context())
				require.NoError(t, err)
				release()
			case "owner":
				release, err := store.AcquireOwnerLock(t.Context())
				require.NoError(t, err)
				release()
			case "listen":
				_, err := store.ListenLockPath()
				require.NoError(t, err)
			}
			require.NotEqual(t, before, fileDACL(t, path))
		})
	}
}

func TestRuntimeStoreDefaultSkipsInvalidRecords(t *testing.T) {
	for _, name := range []string{"junction", "invalid-json", "pid-mismatch", "missing-address"} {
		t.Run(name, func(t *testing.T) {
			base := t.TempDir()
			store := daemon.RuntimeStore{Dir: filepath.Join(base, "runtime")}
			_, err := store.Write(daemon.RuntimeRecord{PID: 123, Address: "127.0.0.1:123"})
			require.NoError(t, err)
			path := filepath.Join(store.Dir, "daemon.999.json")
			switch name {
			case "junction":
				path = filepath.Join(store.Dir, fmt.Sprintf("daemon.%d.json", os.Getpid()))
				target := filepath.Join(base, "target")
				require.NoError(t, os.Mkdir(target, 0o700))
				require.NoError(t, fslink.CreateJunction(target, path))
			case "invalid-json":
				require.NoError(t, os.WriteFile(path, []byte("{"), 0o600))
			case "pid-mismatch":
				require.NoError(t, os.WriteFile(path, []byte(`{"pid":998,"address":"127.0.0.1:999"}`), 0o600))
			case "missing-address":
				require.NoError(t, os.WriteFile(path, []byte(`{"pid":999}`), 0o600))
			}
			child := filepath.Join(store.Dir, "clone")
			require.NoError(t, os.WriteFile(child, nil, 0o600))
			setBroadACL(t, child)
			before := fileDACL(t, child)

			records, err := store.List()
			require.NoError(t, err)
			require.Len(t, records, 1)
			require.Equal(t, 123, records[0].PID)
			require.Equal(t, before, fileDACL(t, child))
		})
	}
}

func TestRuntimeStoreValidateFilesFallsBackToRepair(t *testing.T) {
	for _, name := range []string{"record-dacl", "lock-dacl", "directory-dacl", "read-failure"} {
		t.Run(name, func(t *testing.T) {
			store := daemon.RuntimeStore{Dir: filepath.Join(t.TempDir(), "runtime"), ValidateFiles: true}
			path, err := store.Write(daemon.RuntimeRecord{PID: 123, Address: "127.0.0.1:123"})
			require.NoError(t, err)
			switch name {
			case "record-dacl":
				setBroadACL(t, path)
			case "lock-dacl":
				lock, err := store.LockPath()
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(lock, nil, 0o600))
				setBroadACL(t, lock)
			case "directory-dacl":
				// Keep inherited record permissions trusted so only the directory check triggers repair.
				require.NoError(t, safefileio.EnsurePrivateDir(filepath.Dir(store.Dir)))
				sd, err := windows.GetNamedSecurityInfo(store.Dir, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
				require.NoError(t, err)
				acl, _, err := sd.DACL()
				require.NoError(t, err)
				require.NoError(t, windows.SetNamedSecurityInfo(store.Dir, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.UNPROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil))
			case "read-failure":
				path, err := store.Write(daemon.RuntimeRecord{PID: os.Getpid(), Address: "127.0.0.1:456"})
				require.NoError(t, err)
				locked, err := os.OpenFile(path, os.O_RDWR, 0)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, locked.Close()) })
				var overlapped windows.Overlapped
				// A byte-range lock deterministically makes the validated record fail during reading.
				require.NoError(t, windows.LockFileEx(windows.Handle(locked.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &overlapped))
				t.Cleanup(func() { require.NoError(t, windows.UnlockFileEx(windows.Handle(locked.Fd()), 0, 1, 0, &overlapped)) })
			}
			child := filepath.Join(store.Dir, "clone")
			require.NoError(t, os.WriteFile(child, nil, 0o600))
			setBroadACL(t, child)
			before := fileDACL(t, child)

			if name == "lock-dacl" {
				_, err = store.LockPath()
				require.NoError(t, err)
			} else {
				records, err := store.List()
				require.NoError(t, err)
				require.Len(t, records, 1)
				require.Equal(t, 123, records[0].PID)
			}
			if name == "read-failure" {
				require.Equal(t, before, fileDACL(t, child))
			} else {
				require.NotEqual(t, before, fileDACL(t, child))
			}
		})
	}
}

func TestRuntimeStoreRecordPreparation(t *testing.T) {
	for _, operation := range []string{"write", "cleanup"} {
		for _, mode := range []string{"validated", "default", "directory-dacl", "record-dacl", "read-failure", "read-only-directory"} {
			t.Run(operation+"/"+mode, func(t *testing.T) {
				store := daemon.RuntimeStore{Dir: filepath.Join(t.TempDir(), "runtime")}
				dead := deadPID(t)
				deadPath, err := store.Write(daemon.RuntimeRecord{PID: dead, Address: "127.0.0.1:123"})
				require.NoError(t, err)
				livePath, err := store.Write(daemon.RuntimeRecord{PID: os.Getpid(), Address: "127.0.0.1:456"})
				require.NoError(t, err)
				store.ValidateFiles = mode != "default"
				switch mode {
				case "record-dacl":
					setBroadACL(t, deadPath)
				case "read-failure":
					locked, err := os.OpenFile(livePath, os.O_RDWR, 0)
					require.NoError(t, err)
					t.Cleanup(func() { require.NoError(t, locked.Close()) })
					var overlapped windows.Overlapped
					require.NoError(t, windows.LockFileEx(windows.Handle(locked.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &overlapped))
					t.Cleanup(func() { require.NoError(t, windows.UnlockFileEx(windows.Handle(locked.Fd()), 0, 1, 0, &overlapped)) })
				case "directory-dacl":
					require.NoError(t, safefileio.EnsurePrivateDir(filepath.Dir(store.Dir)))
					sd, err := windows.GetNamedSecurityInfo(store.Dir, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
					require.NoError(t, err)
					acl, _, err := sd.DACL()
					require.NoError(t, err)
					require.NoError(t, windows.SetNamedSecurityInfo(store.Dir, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.UNPROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil))
				}
				child := filepath.Join(store.Dir, "clone")
				require.NoError(t, os.WriteFile(child, nil, 0o600))
				setBroadACL(t, child)
				before := fileDACL(t, child)
				if mode == "read-only-directory" {
					t.Cleanup(func() { require.NoError(t, safefileio.EnsurePrivateDir(store.Dir)) })
					user, err := windows.GetCurrentProcessToken().GetTokenUser()
					require.NoError(t, err)
					sd, err := windows.SecurityDescriptorFromString("D:P(A;OICI;GRGX;;;" + user.User.Sid.String() + ")")
					require.NoError(t, err)
					acl, _, err := sd.DACL()
					require.NoError(t, err)
					require.NoError(t, windows.SetNamedSecurityInfo(store.Dir, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, user.User.Sid, nil, acl, nil))
					require.NoError(t, safefileio.ValidatePrivateDir(store.Dir))
				}

				if operation == "write" {
					path, err := store.Write(daemon.RuntimeRecord{PID: 123, Address: "127.0.0.1:789"})
					require.NoError(t, err)
					require.FileExists(t, path)
				} else {
					removed, err := store.CleanupDead()
					require.NoError(t, err)
					require.Equal(t, 1, removed)
					require.NoFileExists(t, deadPath)
					require.FileExists(t, livePath)
				}
				if mode == "validated" || mode == "default" || mode == "read-failure" {
					require.Equal(t, before, fileDACL(t, child))
				} else {
					require.NotEqual(t, before, fileDACL(t, child))
				}
			})
		}
	}
}

func TestRuntimeStoreStartLockPreparation(t *testing.T) {
	for _, tc := range []struct{ operation, mode string }{
		{"acquire", "default"},
		{"acquire", "validated"},
		{"try", "default"},
		{"try", "validated"},
		{"owner", "default"},
		{"listen-explicit", "default"},
		{"listen-derived", "default"},
	} {
		t.Run(tc.operation+"/"+tc.mode, func(t *testing.T) {
			store := daemon.RuntimeStore{Dir: filepath.Join(t.TempDir(), "runtime"), ValidateFiles: tc.mode == "validated"}
			var socket string
			if tc.operation == "listen-explicit" || tc.operation == "listen-derived" {
				socket = unixSocketPath(t)
				store.Dir = filepath.Dir(socket)
			}
			require.NoError(t, safefileio.EnsurePrivateDir(store.Dir))
			var path string
			if tc.operation == "acquire" || tc.operation == "try" {
				var err error
				path, err = store.LockPath()
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(path, nil, 0o600))
			}
			child := filepath.Join(store.Dir, "clone")
			require.NoError(t, os.WriteFile(child, nil, 0o600))
			setBroadACL(t, child)
			before := fileDACL(t, child)

			switch tc.operation {
			case "acquire":
				release, err := store.AcquireStartLock(t.Context())
				require.NoError(t, err)
				t.Cleanup(release)
			case "try":
				release, acquired, err := store.TryAcquireStartLock(t.Context())
				require.NoError(t, err)
				require.True(t, acquired)
				t.Cleanup(release)
			case "owner":
				release, err := store.AcquireOwnerLock(t.Context())
				require.NoError(t, err)
				t.Cleanup(release)
			default:
				var options []daemon.ListenOption
				if tc.operation == "listen-explicit" {
					options = append(options, daemon.WithListenLockPath(filepath.Join(store.Dir, "explicit.lock")))
				}
				listener, err := daemon.Listen(t.Context(), daemon.Endpoint{Network: daemon.NetworkUnix, Address: socket}, options...)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, listener.Close()) })
			}
			if tc.operation != "listen-explicit" && tc.operation != "listen-derived" {
				require.Equal(t, before, fileDACL(t, child))
			} else {
				require.NotEqual(t, before, fileDACL(t, child))
			}
			if path != "" {
				legacy := flock.New(path)
				t.Cleanup(func() { require.NoError(t, legacy.Close()) })
				acquired, err := legacy.TryLock()
				require.NoError(t, err)
				require.False(t, acquired)
			}
		})
	}
}

func setBroadACL(t *testing.T, path string) {
	t.Helper()
	body, err := os.ReadFile(path)
	require.NoError(t, err)
	source := filepath.Join(filepath.Dir(path), "broad-source")
	require.NoError(t, os.Mkdir(source, 0o700))
	tokenUser, err := windows.GetCurrentProcessToken().GetTokenUser()
	require.NoError(t, err)
	sd, err := windows.SecurityDescriptorFromString("D:P(A;OICI;FA;;;" + tokenUser.User.Sid.String() + ")(A;OICI;GR;;;WD)")
	require.NoError(t, err)
	acl, _, err := sd.DACL()
	require.NoError(t, err)
	require.NoError(t, windows.SetNamedSecurityInfo(source, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil))
	moved := filepath.Join(source, "file")
	require.NoError(t, os.WriteFile(moved, body, 0o600))
	require.NoError(t, os.Remove(path))
	require.NoError(t, os.Rename(moved, path))
	require.NoError(t, os.Remove(source))
}

func fileDACL(t *testing.T, path string) string {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	require.NoError(t, err)
	return sd.String()
}
