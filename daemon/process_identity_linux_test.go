//go:build linux

package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReadLinuxProcessIdentityUsesInspectableTargetNamespace(t *testing.T) {
	proc := linuxProcFixture(t, fixtureBootID, "4026531836", "4026532448")

	identity, ok := readLinuxProcessIdentity(proc, 42)
	require.True(t, ok)
	assert.Equal(t, ProcessIdentity("linux-v1:"+fixtureBootID+":4026532448:202"), identity)
}

func TestReadLinuxProcessIdentityRejectsMalformedTargetNamespace(t *testing.T) {
	proc := linuxProcFixture(t, fixtureBootID, "4026531836", "4026532448")
	link := filepath.Join(proc, "42/ns/pid")
	require.NoError(t, os.Remove(link))
	require.NoError(t, os.Symlink("pid:not-an-inode", link))

	_, ok := readLinuxProcessIdentity(proc, 42)
	assert.False(t, ok)
}

func TestLinuxProcessIdentityCompatibilityRejectsMalformedValues(t *testing.T) {
	tests := []ProcessIdentity{
		"linux-v1:",
		"linux-v1:not-a-boot-id:4026532448:202",
		"linux-v1:B08745A1-625B-4F8B-8AB9-0123456789AB:4026532448:202",
		"linux-v1:b08745a1-625b-4f8b-8ab9-0123456789ab:missing:202",
		"linux-v1:b08745a1-625b-4f8b-8ab9-0123456789ab:+4026532448:202",
		"linux-v1:b08745a1-625b-4f8b-8ab9-0123456789ab:04026532448:202",
		"linux-v1:b08745a1-625b-4f8b-8ab9-0123456789ab:4026532448:+202",
		"linux-v1:b08745a1-625b-4f8b-8ab9-0123456789ab:4026532448:0202",
		"linux-v1:b08745a1-625b-4f8b-8ab9-0123456789ab:4026532448:0",
		"linux-v1:b08745a1-625b-4f8b-8ab9-0123456789ab:4026532448:202:extra",
	}
	for _, identity := range tests {
		assert.Equal(t, ProcessScopeUnknown, processIdentityScope(os.Getpid(), identity), string(identity))
		assert.Equal(t, ProcessIdentityUnknown, CompareProcessIdentity(os.Getpid(), identity), string(identity))
	}
}

func TestParseLinuxProcessStatRejectsMalformedStat(t *testing.T) {
	_, _, err := parseLinuxProcessStat([]byte("42 malformed"))
	require.Error(t, err)
}

func TestLinuxProcessHasExited(t *testing.T) {
	t.Run("missing stat for live process", func(t *testing.T) {
		assert.False(t, linuxProcessHasExited(t.TempDir(), os.Getpid()))
	})

	tests := []struct {
		name    string
		state   string
		threads string
		want    bool
	}{
		{"zombie", "Z", "1", true},
		{"dead", "X", "1", true},
		{"leader replaced during exec", "X", "0", false},
		{"zombie leader with worker", "Z", "2", false},
		{"running", "R", "1", false},
	}
	identity := ProcessIdentity("linux-v1:" + fixtureBootID + ":4026532448:202")
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stat := strings.Replace(linuxStatFixture(42, "worker ) with spaces", "202"), ") S ", ") "+tt.state+" ", 1)
			stat = strings.Replace(stat, "16 1 18", "16 "+tt.threads+" 18", 1)
			if tt.state == "Z" {
				proc := linuxProcFixture(t, fixtureBootID, "4026531836", "4026532448")
				require.NoError(t, os.WriteFile(filepath.Join(proc, "42/stat"), []byte(stat), 0o644))
				wantScope := ProcessScopeForeign
				if tt.want {
					wantScope = ProcessScopeGone
				}
				assert.Equal(t, wantScope, linuxProcessIdentityScope(proc, 7, identity))
			}
			// The signal check needs a real, live PID.
			pid := os.Getpid()
			proc := t.TempDir()
			dir := filepath.Join(proc, strconv.Itoa(pid))
			require.NoError(t, os.MkdirAll(dir, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "stat"), []byte(stat), 0o644))
			assert.Equal(t, tt.want, linuxProcessHasExited(proc, pid))
		})
	}
}

const (
	fixtureBootID      = "b08745a1-625b-4f8b-8ab9-0123456789ab"
	fixtureOtherBootID = "11111111-2222-3333-4444-555555555555"
)

// linuxProcFixture builds a proc root whose self namespace is ownNamespace,
// with host pid 1 and pid 42, which runs in pidNamespace as pid 7 there. An
// empty bootID or ownNamespace leaves that file unreadable.
func linuxProcFixture(t *testing.T, bootID, ownNamespace, pidNamespace string) string {
	t.Helper()
	proc := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(proc, "sys/kernel/random"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(proc, "self/ns"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(proc, "42/ns"), 0o755))
	if bootID != "" {
		require.NoError(t, os.WriteFile(
			filepath.Join(proc, "sys/kernel/random/boot_id"),
			[]byte(bootID+"\n"),
			0o644,
		))
	}
	if ownNamespace != "" {
		require.NoError(t, os.Symlink("pid:["+ownNamespace+"]", filepath.Join(proc, "self/ns/pid")))
	}
	writeLinuxProcess(t, proc, 1, "1", "1")
	writeLinuxProcess(t, proc, 42, "42\t7", "202")
	require.NoError(t, os.Symlink("pid:["+pidNamespace+"]", filepath.Join(proc, "42/ns/pid")))
	return proc
}

// writeLinuxProcess writes the status and stat files of hostPID under proc.
func writeLinuxProcess(t *testing.T, proc string, hostPID int, nspid, startTicks string) {
	t.Helper()
	dir := filepath.Join(proc, strconv.Itoa(hostPID))
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "status"),
		[]byte("Name:\tkwt\nNSpid:\t"+nspid+"\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "stat"),
		[]byte(linuxStatFixture(hostPID, "kwt daemon (worker)", startTicks)),
		0o644,
	))
}

func TestLinuxProcessIdentityScope(t *testing.T) {
	const (
		initNamespace  = "4026531836"
		childNamespace = "4026532448"
	)
	identity := func(bootID, namespace, ticks string) ProcessIdentity {
		return ProcessIdentity("linux-v1:" + bootID + ":" + namespace + ":" + ticks)
	}
	server := identity(fixtureBootID, childNamespace, "202")
	tests := []struct {
		name         string
		bootID       string // caller's boot ID; empty leaves it unreadable
		ownNamespace string // caller's PID namespace inode; empty leaves it unreadable
		pid          int    // record PID in the identity's namespace
		identity     ProcessIdentity
		tamper       func(t *testing.T, proc string)
		want         ProcessScope
	}{
		{"own namespace", fixtureBootID, childNamespace, 7, server, nil, ProcessScopeLocal},
		{"other namespace", fixtureBootID, childNamespace, 7, identity(fixtureBootID, initNamespace, "202"), nil, ProcessScopeForeign},
		{"other boot, own namespace", fixtureBootID, childNamespace, 7, identity(fixtureOtherBootID, childNamespace, "202"), nil, ProcessScopeGone},
		{"other boot, other namespace", fixtureBootID, childNamespace, 7, identity(fixtureOtherBootID, initNamespace, "202"), nil, ProcessScopeGone},
		{"unreadable own namespace", fixtureBootID, "", 7, server, nil, ProcessScopeUnknown},
		{"unreadable own boot ID", "", childNamespace, 7, server, nil, ProcessScopeUnknown},
		{"process present", fixtureBootID, initNamespace, 7, server, nil, ProcessScopeForeign},
		{"PID reused", fixtureBootID, initNamespace, 7, identity(fixtureBootID, childNamespace, "199"), nil, ProcessScopeGone},
		{"process absent", fixtureBootID, initNamespace, 8, server, nil, ProcessScopeGone},
		{"host process with the same PID and start", fixtureBootID, initNamespace, 43, server, func(t *testing.T, proc string) {
			t.Helper()
			writeLinuxProcess(t, proc, 43, "43", "202")
		}, ProcessScopeGone},
		{"unreadable status", fixtureBootID, initNamespace, 8, server, func(t *testing.T, proc string) {
			t.Helper()
			if os.Geteuid() == 0 {
				t.Skip("root can read any file")
			}
			writeLinuxProcess(t, proc, 43, "43\t9", "300")
			status := filepath.Join(proc, "43/status")
			require.NoError(t, os.Chmod(status, 0))
		}, ProcessScopeForeign},
		{"malformed stat with terminal state", fixtureBootID, initNamespace, 7, server, func(t *testing.T, proc string) {
			t.Helper()
			require.NoError(t, os.WriteFile(filepath.Join(proc, "42/stat"), []byte("42 (worker) Z"), 0o644))
		}, ProcessScopeForeign},
		{"status without NSpid", fixtureBootID, initNamespace, 8, server, func(t *testing.T, proc string) {
			t.Helper()
			require.NoError(t, os.WriteFile(filepath.Join(proc, "1/status"), []byte("Name:\tinit\n"), 0o644))
		}, ProcessScopeForeign},
		{"process exited mid-walk", fixtureBootID, initNamespace, 8, server, func(t *testing.T, proc string) {
			t.Helper()
			// A process directory without status, as when it exits during the walk.
			require.NoError(t, os.MkdirAll(filepath.Join(proc, "43"), 0o755))
		}, ProcessScopeGone},
		{"other users' processes hidden", fixtureBootID, initNamespace, 8, server, func(t *testing.T, proc string) {
			t.Helper()
			// hidepid=invisible hides pid 1 from everyone but root.
			require.NoError(t, os.RemoveAll(filepath.Join(proc, "1")))
		}, ProcessScopeForeign},
		{"caller not in the initial namespace", fixtureBootID, "4026532450", 8, server, nil, ProcessScopeForeign},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			proc := linuxProcFixture(t, tt.bootID, tt.ownNamespace, childNamespace)
			if tt.tamper != nil {
				tt.tamper(t, proc)
			}
			assert.Equal(t, tt.want, linuxProcessIdentityScope(proc, tt.pid, tt.identity))
		})
	}
}

func TestCompareProcessIdentityMatchesBeforeJudgingNamespace(t *testing.T) {
	// The caller sees pid 42 in a child namespace but isn't in the initial
	// namespace, so it can't judge that namespace.
	proc := linuxProcFixture(t, fixtureBootID, "4026532450", "4026532448")
	read := func(pid int) (ProcessIdentity, bool) { return readLinuxProcessIdentity(proc, pid) }
	scope := func(pid int, identity ProcessIdentity) ProcessScope {
		return linuxProcessIdentityScope(proc, pid, identity)
	}
	live, ok := read(42)
	require.True(t, ok)
	require.Equal(t, ProcessScopeForeign, scope(42, live))

	unreadable := func(pid int, recorded ProcessIdentity, resolved ProcessScope) ProcessIdentityStatus {
		return compareLinuxUnreadableProcessIdentity(proc, pid, recorded, resolved)
	}
	assert.Equal(t, ProcessIdentityMatch, compareProcessIdentity(42, live, read, scope, unreadable))

	mismatched := ProcessIdentity("linux-v1:" + fixtureBootID + ":4026532448:203")
	assert.Equal(t, ProcessIdentityUnknown, compareProcessIdentity(42, mismatched, read, scope, unreadable))

	earlierBoot := ProcessIdentity("linux-v1:" + fixtureOtherBootID + ":4026532448:202")
	assert.Equal(t, ProcessIdentityMismatch, compareProcessIdentity(42, earlierBoot, read, scope, unreadable))
}

func TestCompareLinuxUnreadableProcessIdentity(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permission checks")
	}
	const (
		// Use a non-initial namespace so foreignNS classifies as
		// ProcessScopeForeign instead of being proven gone by the
		// initial-namespace nested-process walk.
		ownNS     = "4026532450"
		foreignNS = "4026532448"
	)
	identity := func(bootID, ns, ticks string) ProcessIdentity {
		return ProcessIdentity("linux-v1:" + bootID + ":" + ns + ":" + ticks)
	}
	denyNS := func(t *testing.T, proc string) {
		t.Helper()
		nsDir := filepath.Join(proc, "42/ns")
		require.NoError(t, os.Chmod(nsDir, 0))
		t.Cleanup(func() { _ = os.Chmod(nsDir, 0o755) })
	}

	tests := []struct {
		name      string
		recorded  ProcessIdentity
		tamper    func(t *testing.T, proc string)
		wantScope ProcessScope
		want      ProcessIdentityStatus
	}{
		{
			name:      "local same boot differing start ticks reports mismatch",
			recorded:  identity(fixtureBootID, ownNS, "199"),
			tamper:    denyNS,
			wantScope: ProcessScopeLocal,
			want:      ProcessIdentityMismatch,
		},
		{
			name:      "local same boot equal start ticks stays unknown",
			recorded:  identity(fixtureBootID, ownNS, "202"),
			tamper:    denyNS,
			wantScope: ProcessScopeLocal,
			want:      ProcessIdentityUnknown,
		},
		{
			name:      "foreign namespace differing start ticks stays unknown",
			recorded:  identity(fixtureBootID, foreignNS, "199"),
			tamper:    denyNS,
			wantScope: ProcessScopeForeign,
			want:      ProcessIdentityUnknown,
		},
		{
			name:      "malformed recorded identity stays unknown",
			recorded:  "linux-v1:not-a-boot-id:" + ownNS + ":199",
			tamper:    denyNS,
			wantScope: ProcessScopeUnknown,
			want:      ProcessIdentityUnknown,
		},
		{
			name:     "missing ns link stays unknown",
			recorded: identity(fixtureBootID, ownNS, "199"),
			tamper: func(t *testing.T, proc string) {
				t.Helper()
				require.NoError(t, os.Remove(filepath.Join(proc, "42/ns/pid")))
			},
			wantScope: ProcessScopeLocal,
			want:      ProcessIdentityUnknown,
		},
		{
			name:     "malformed ns link stays unknown",
			recorded: identity(fixtureBootID, ownNS, "199"),
			tamper: func(t *testing.T, proc string) {
				t.Helper()
				link := filepath.Join(proc, "42/ns/pid")
				require.NoError(t, os.Remove(link))
				require.NoError(t, os.Symlink("pid:invalid", link))
			},
			wantScope: ProcessScopeLocal,
			want:      ProcessIdentityUnknown,
		},
		{
			name:     "unreadable stat stays unknown",
			recorded: identity(fixtureBootID, ownNS, "199"),
			tamper: func(t *testing.T, proc string) {
				t.Helper()
				denyNS(t, proc)
				stat := filepath.Join(proc, "42/stat")
				require.NoError(t, os.Chmod(stat, 0))
				t.Cleanup(func() { _ = os.Chmod(stat, 0o644) })
			},
			wantScope: ProcessScopeLocal,
			want:      ProcessIdentityUnknown,
		},
		{
			name:     "malformed stat stays unknown",
			recorded: identity(fixtureBootID, ownNS, "199"),
			tamper: func(t *testing.T, proc string) {
				t.Helper()
				denyNS(t, proc)
				require.NoError(t, os.WriteFile(filepath.Join(proc, "42/stat"), []byte("42 malformed"), 0o644))
			},
			wantScope: ProcessScopeLocal,
			want:      ProcessIdentityUnknown,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			proc := linuxProcFixture(t, fixtureBootID, ownNS, ownNS)
			tt.tamper(t, proc)
			read := func(pid int) (ProcessIdentity, bool) { return readLinuxProcessIdentity(proc, pid) }
			scope := func(pid int, id ProcessIdentity) ProcessScope { return linuxProcessIdentityScope(proc, pid, id) }
			unreadable := func(pid int, id ProcessIdentity, s ProcessScope) ProcessIdentityStatus {
				return compareLinuxUnreadableProcessIdentity(proc, pid, id, s)
			}
			require.Equal(t, tt.wantScope, scope(42, tt.recorded))
			assert.Equal(t, tt.want, compareProcessIdentity(42, tt.recorded, read, scope, unreadable))
		})
	}
}

func TestCompareProcessIdentityLiveCrossUIDStatFallback(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read /proc/1/ns/pid directly")
	}
	if _, err := readLinuxPIDNamespace("/proc", 1); err == nil {
		t.Skip("/proc/1/ns/pid is readable in this environment")
	}
	_, pid1Ticks, err := readLinuxProcessStat("/proc", 1)
	if err != nil {
		t.Skipf("/proc/1/stat unavailable: %v", err)
	}
	selfID, ok := ReadProcessIdentity(os.Getpid())
	require.True(t, ok)
	bootID, ownNS, _, ok := parseLinuxProcessIdentity(selfID)
	require.True(t, ok)

	differentTicks := "999999999"
	if pid1Ticks == differentTicks {
		differentTicks = "999999998"
	}
	recorded := ProcessIdentity(fmt.Sprintf("%s%s:%s:%s", linuxProcessIdentityPrefix, bootID, ownNS, differentTicks))
	assert.Equal(t, ProcessIdentityMismatch, CompareProcessIdentity(1, recorded))
	assert.False(t, RuntimeRecordBlocksStart(RuntimeRecord{PID: 1, ProcessIdentityV2: recorded}))

	sameTicks := ProcessIdentity(fmt.Sprintf("%s%s:%s:%s", linuxProcessIdentityPrefix, bootID, ownNS, pid1Ticks))
	assert.Equal(t, ProcessIdentityUnknown, CompareProcessIdentity(1, sameTicks))
}

func linuxStatFixture(pid int, command, startTicks string) string {
	return fmt.Sprintf(
		"%d (%s) S 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 1 18 %s 20",
		pid,
		command,
		startTicks,
	)
}
