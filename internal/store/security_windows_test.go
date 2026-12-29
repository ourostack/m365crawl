//go:build windows

package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unsafe"

	"github.com/ourostack/m365crawl/internal/errs"
	"golang.org/x/sys/windows"
)

func TestArchiveParentAllowsAdministratorsAndRejectsOtherUsers(t *testing.T) {
	for _, broad := range []bool{false, true} {
		t.Run(fmt.Sprint(broad), func(t *testing.T) {
			parent := filepath.Join(t.TempDir(), "custom")
			must0(os.Mkdir(parent, 0o700))
			admin, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
			if err != nil {
				t.Fatal(err)
			}
			user, system := mustCurrentUserSID(t), mustSystemSID(t)
			var pinner runtime.Pinner
			pinner.Pin(user)
			pinner.Pin(system)
			pinner.Pin(admin)
			defer pinner.Unpin()
			const inherit = windows.OBJECT_INHERIT_ACE | windows.CONTAINER_INHERIT_ACE
			entries := []windows.EXPLICIT_ACCESS{
				aceForSIDWithInheritance(t, user, windows.GENERIC_ALL, windows.TRUSTEE_IS_USER, inherit),
				aceForSIDWithInheritance(t, system, windows.GENERIC_ALL, windows.TRUSTEE_IS_USER, inherit),
				aceForSIDWithInheritance(t, admin, windows.GENERIC_ALL, windows.TRUSTEE_IS_WELL_KNOWN_GROUP, inherit),
			}
			if broad {
				world := mustWorldSID(t)
				pinner.Pin(world)
				entries = append(entries, aceForSIDWithInheritance(t, world, windows.GENERIC_ALL, windows.TRUSTEE_IS_WELL_KNOWN_GROUP, inherit))
			}
			setACL(t, parent, entries...)
			db := filepath.Join(parent, "archive.db")
			err = CheckArchiveForWrite(db)
			if broad {
				var coded *errs.Coded
				if !errors.As(err, &coded) || !strings.Contains(err.Error(), "also lets in Everyone") || !strings.Contains(coded.Fix, "new folder") {
					t.Fatalf("check = %v, want actionable refusal", err)
				}
				assertOpenDBError(t, db)
				assertNoArchiveArtifacts(t, db)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			st, err := Open(context.Background(), db)
			if err != nil {
				t.Fatal(err)
			}
			_ = st.Close()
			profile := filepath.Join(parent, "browser")
			must0(os.Mkdir(profile, 0o700))
			if ok, err := PrivateDir(profile); err != nil || !ok {
				t.Fatalf("a browser profile in an accepted folder: %v, %v", ok, err)
			}
		})
	}
}

func TestDefaultArchiveDirShortPath(t *testing.T) {
	base := filepath.Join(t.TempDir(), "a long folder name")
	parent := filepath.Join(base, "m365crawl")
	must0(os.MkdirAll(parent, 0o700))
	t.Setenv("LOCALAPPDATA", base)
	p, err := windows.UTF16PtrFromString(parent)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]uint16, windows.MAX_LONG_PATH)
	n, err := windows.GetShortPathName(p, &buf[0], windows.MAX_LONG_PATH)
	if err != nil || n == 0 || n >= windows.MAX_LONG_PATH {
		t.Skip("short names unavailable on this volume")
	}
	short := windows.UTF16ToString(buf)
	if strings.EqualFold(short, parent) {
		t.Skip("volume did not create an 8.3 name")
	}
	if !isDefaultArchiveDir(short) {
		t.Fatal("short path was not recognized as the default archive directory")
	}
	setBroadACL(t, parent)
	db := filepath.Join(short, "archive.db")
	if err := CheckArchiveForWrite(db); err != nil {
		t.Fatal(err)
	}
	st, err := Open(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
}

func TestCustomArchiveParentShortPath(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "a long custom folder name")
	must0(os.Mkdir(parent, 0o700))
	setInheritableCurrentUserAndSystemOnly(t, parent)
	p, err := windows.UTF16PtrFromString(parent)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]uint16, windows.MAX_LONG_PATH)
	n, err := windows.GetShortPathName(p, &buf[0], windows.MAX_LONG_PATH)
	if err != nil || n == 0 || n >= windows.MAX_LONG_PATH {
		t.Skip("short names unavailable on this volume")
	}
	short := windows.UTF16ToString(buf)
	if strings.EqualFold(short, parent) {
		t.Skip("volume did not create an 8.3 name")
	}
	db := filepath.Join(short, "archive.db")
	if err := CheckArchiveForWrite(db); err != nil {
		t.Fatal(err)
	}
	st, err := Open(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
}

func TestOpenRejectsNonInheritingPrivateCustomParent(t *testing.T) {
	for _, flags := range []uint32{0, windows.OBJECT_INHERIT_ACE, windows.CONTAINER_INHERIT_ACE, windows.OBJECT_INHERIT_ACE | windows.CONTAINER_INHERIT_ACE | windows.NO_PROPAGATE_INHERIT_ACE} {
		t.Run(fmt.Sprint(flags), func(t *testing.T) {
			parent := filepath.Join(t.TempDir(), "custom")
			must0(os.Mkdir(parent, 0o700))
			setACL(t, parent,
				aceForSIDWithInheritance(t, mustCurrentUserSID(t), windows.GENERIC_ALL, windows.TRUSTEE_IS_USER, flags),
				aceForSIDWithInheritance(t, mustSystemSID(t), windows.GENERIC_ALL, windows.TRUSTEE_IS_USER, flags),
			)
			dbPath := filepath.Join(parent, "archive.db")
			assertOpenDBError(t, dbPath)
			assertNoArchiveArtifacts(t, dbPath)
		})
	}
}

func TestOpenRejectsUnsafeExistingSQLiteSidecarsBeforeSQLiteOpen(t *testing.T) {
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		t.Run(suffix, func(t *testing.T) {
			parent := filepath.Join(t.TempDir(), "private")
			must0(os.Mkdir(parent, 0o700))
			setInheritableCurrentUserAndSystemOnly(t, parent)
			dbPath := filepath.Join(parent, "archive.db")
			must0(os.WriteFile(dbPath, nil, 0o600))
			sidecar := dbPath + suffix
			content := []byte("synthetic existing sidecar")
			must0(os.WriteFile(sidecar, content, 0o600))
			setBroadACL(t, sidecar)
			if err := CheckArchiveForWrite(dbPath); err == nil {
				t.Fatal("doctor check accepted an unsafe sidecar")
			}
			assertOpenDBError(t, dbPath)
			got, err := os.ReadFile(sidecar) //nolint:gosec // sidecar is created by this test under t.TempDir
			if err != nil || !bytes.Equal(got, content) {
				t.Fatalf("sidecar changed before rejection: %q, %v", got, err)
			}
			info, err := os.Stat(dbPath)
			if err != nil || info.Size() != 0 {
				t.Fatalf("archive changed before rejection: %v, %v", info, err)
			}
			assertWorldTrustee(t, sidecar)
		})
	}
}

func TestPrepareArchivePreservesPrivateExistingSQLiteSidecars(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "private")
	must0(os.Mkdir(parent, 0o700))
	setInheritableCurrentUserAndSystemOnly(t, parent)
	dbPath := filepath.Join(parent, "archive.db")
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		must0(os.WriteFile(dbPath+suffix, []byte("synthetic private companion"), 0o600))
	}
	must0(prepareArchiveForWrite(dbPath))
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		got, err := os.ReadFile(dbPath + suffix) //nolint:gosec // sidecar is created by this test under t.TempDir
		if err != nil || string(got) != "synthetic private companion" {
			t.Fatalf("private sidecar changed: %q, %v", got, err)
		}
		assertCurrentUserAndSystemOnly(t, dbPath+suffix)
	}
}

func TestOpenRejectsSQLiteSidecarDirectoriesBeforeSQLiteOpen(t *testing.T) {
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		t.Run(suffix, func(t *testing.T) {
			dbPath := filepath.Join(t.TempDir(), "new-parent", "archive.db")
			must0(os.MkdirAll(dbPath+suffix, 0o700))
			setInheritableCurrentUserAndSystemOnly(t, filepath.Dir(dbPath))
			assertOpenDBError(t, dbPath)
			if _, err := os.Stat(dbPath); !os.IsNotExist(err) {
				t.Fatalf("database created before companion validation: %v", err)
			}
		})
	}
}

func TestOpenRejectsUnsafeMacStyleCustomParentOnWindows(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
	parent := filepath.Join(home, ".m365crawl")
	must0(os.Mkdir(parent, 0o700))
	setBroadACL(t, parent)
	dbPath := filepath.Join(parent, "archive.db")
	assertOpenDBError(t, dbPath)
	assertNoArchiveArtifacts(t, dbPath)
	assertWorldTrustee(t, parent)
}

func TestOpenSecuresExistingWindowsDefaultParent(t *testing.T) {
	for _, fallback := range []bool{false, true} {
		t.Run(fmt.Sprint(fallback), func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("USERPROFILE", home)
			base := filepath.Join(home, "AppData", "Local")
			if fallback {
				t.Setenv("LOCALAPPDATA", "")
			} else {
				t.Setenv("LOCALAPPDATA", base)
			}
			parent := filepath.Join(base, "m365crawl")
			must0(os.MkdirAll(parent, 0o700))
			setBroadACL(t, parent)
			st, err := Open(context.Background(), filepath.Join(parent, "archive.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = st.Close() }()
			assertCurrentUserAndSystemOnly(t, parent)
		})
	}
}

func TestOpenRejectsUnsafeInheritedFilesInWindowsDefaultParent(t *testing.T) {
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		t.Run(suffix, func(t *testing.T) {
			base := t.TempDir()
			t.Setenv("LOCALAPPDATA", base)
			parent := filepath.Join(base, "m365crawl")
			must0(os.Mkdir(parent, 0o700))
			setACL(t, parent,
				aceForSIDWithInheritance(t, mustCurrentUserSID(t), windows.GENERIC_ALL, windows.TRUSTEE_IS_USER, windows.OBJECT_INHERIT_ACE|windows.CONTAINER_INHERIT_ACE),
				aceForSIDWithInheritance(t, mustWorldSID(t), windows.GENERIC_ALL, windows.TRUSTEE_IS_WELL_KNOWN_GROUP, windows.OBJECT_INHERIT_ACE|windows.CONTAINER_INHERIT_ACE),
			)
			dbPath := filepath.Join(parent, "archive.db")
			must0(os.WriteFile(dbPath+suffix, nil, 0o600))
			if release, err := AcquireLock(dbPath); err == nil {
				release()
				t.Fatal("lock accepted an unsafe inherited archive or sidecar")
			}
			assertOpenDBError(t, dbPath)
			assertWorldTrustee(t, dbPath+suffix)
		})
	}
}

func TestSideLocksRefuseUnsafeArchiveInDefaultParent(t *testing.T) {
	for _, suffix := range []string{"", "-wal"} {
		for _, lock := range []string{"archive.db.sync-pending", "archive.db.short-writer", "archive.db.workiq-run-00ff"} {
			t.Run(lock+suffix, func(t *testing.T) {
				base := t.TempDir()
				t.Setenv("LOCALAPPDATA", base)
				parent := filepath.Join(base, "m365crawl")
				must0(os.Mkdir(parent, 0o700))
				setBroadInheritableACL(t, parent)
				db := filepath.Join(parent, "archive.db")
				must0(os.WriteFile(db, nil, 0o600))
				if suffix != "" {
					must0(securePath(db, false))
					must0(os.WriteFile(db+suffix, nil, 0o600))
				}
				release, err := AcquireLock(filepath.Join(parent, lock))
				if err == nil {
					release()
					t.Fatal("lock accepted an archive other users can open")
				}
				var coded *errs.Coded
				if !errors.As(err, &coded) || coded.Code != errs.CodeDBError || strings.Contains(coded.Fix, "default archive") {
					t.Fatalf("err = %v, want db_error that doesn't recommend the refused folder", err)
				}
				assertWorldTrustee(t, db+suffix)
				assertOpenDBError(t, db)
			})
		}
	}
}

// The browser's lock is judged by the archive the command uses, whatever it is called and whichever
// of its files exist, and by no other file in the folder.
func TestBrowserLockChecksTheArchiveInUse(t *testing.T) {
	for _, c := range []struct {
		archive, unsafe string
		refused         bool
	}{
		{"archive.sqlite", "archive.sqlite", true},
		{"archive.db", "archive.db-wal", true},
		{"archive.db", "backup.db", false},
		{"archive.db", "", false},
	} {
		t.Run(c.archive+" with unsafe "+c.unsafe, func(t *testing.T) {
			base := t.TempDir()
			t.Setenv("LOCALAPPDATA", base)
			parent := filepath.Join(base, "m365crawl")
			must0(os.Mkdir(parent, 0o700))
			setBroadInheritableACL(t, parent)
			if c.unsafe != "" {
				must0(os.WriteFile(filepath.Join(parent, c.unsafe), nil, 0o600))
			}
			release, err := AcquireLockFor(filepath.Join(parent, "browser"), filepath.Join(parent, c.archive))
			if !c.refused {
				if err != nil {
					t.Fatal(err)
				}
				release()
				assertCurrentUserAndSystemOnly(t, parent)
				return
			}
			if err == nil {
				release()
				t.Fatal("lock accepted an archive other users can open")
			}
			assertWorldTrustee(t, filepath.Join(parent, c.unsafe))
			assertOpenDBError(t, filepath.Join(parent, c.archive))
		})
	}
}

func TestArchiveCheckWaitsForFileBeingDeleted(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "private")
	must0(os.Mkdir(parent, 0o700))
	setInheritableCurrentUserAndSystemOnly(t, parent)
	db := filepath.Join(parent, "archive.db")
	wal := db + "-wal"
	oldReason, oldWait := archiveFileACLReason, settleWait
	t.Cleanup(func() { archiveFileACLReason, settleWait = oldReason, oldWait })
	settleWait = 0
	for name, prepare := range map[string]func() error{
		"check":   func() error { return CheckArchiveForWrite(db) },
		"prepare": func() error { return prepareArchiveForWrite(db) },
	} {
		t.Run(name, func(t *testing.T) {
			must0(os.WriteFile(wal, nil, 0o600))
			calls := 0
			archiveFileACLReason = func(path string, isDir bool) (string, error) {
				if path != wal {
					return oldReason(path, isDir)
				}
				if calls++; calls == 2 {
					must0(os.Remove(wal))
				}
				return "", windows.ERROR_ACCESS_DENIED
			}
			if err := prepare(); err != nil || calls != 2 {
				t.Fatalf("a companion deleted during the check: %v after %d reads", err, calls)
			}
			must0(os.WriteFile(wal, nil, 0o600))
			archiveFileACLReason = func(string, bool) (string, error) { return "", windows.ERROR_ACCESS_DENIED }
			if err := prepare(); !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
				t.Fatalf("a companion that stays unreadable: %v", err)
			}
		})
	}
}

func TestRefusalSuggestsFolderThatDoesNotExist(t *testing.T) {
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
	for _, want := range []string{"m365crawl-archive", "m365crawl-archive-2", "m365crawl-archive-3"} {
		parent := filepath.Join(home, want)
		if got := newArchiveExample(); got != ", such as "+filepath.Join(parent, "m365crawl.db") {
			t.Fatalf("suggestion = %q, want %s", got, want)
		}
		must0(os.Mkdir(parent, 0o700))
		setBroadACL(t, parent)
	}
}

func TestRefusalWithoutProfileSuggestsNoFolder(t *testing.T) {
	t.Setenv("USERPROFILE", "")
	if got := newArchiveExample(); got != "" {
		t.Fatalf("suggestion without a profile = %q", got)
	}
}

func setBroadInheritableACL(t *testing.T, path string) {
	t.Helper()
	setACL(t, path,
		aceForSIDWithInheritance(t, mustCurrentUserSID(t), windows.GENERIC_ALL, windows.TRUSTEE_IS_USER, windows.OBJECT_INHERIT_ACE|windows.CONTAINER_INHERIT_ACE),
		aceForSIDWithInheritance(t, mustWorldSID(t), windows.GENERIC_ALL, windows.TRUSTEE_IS_WELL_KNOWN_GROUP, windows.OBJECT_INHERIT_ACE|windows.CONTAINER_INHERIT_ACE),
	)
}

func assertOpenDBError(t *testing.T, dbPath string) {
	t.Helper()
	st, err := Open(context.Background(), dbPath)
	if st != nil {
		_ = st.Close()
	}
	var coded *errs.Coded
	if !errors.As(err, &coded) || coded.Code != errs.CodeDBError {
		t.Fatalf("err = %v, want coded db_error before SQLite open", err)
	}
}

func assertWorldTrustee(t *testing.T, path string) {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := aceSIDStrings(t, dacl)[mustWorldSID(t).String()]; !ok {
		t.Fatal("unsafe pre-existing ACL was silently rewritten")
	}
}

func TestArchiveSidecarsSecureAgainstLooseParent(t *testing.T) {
	ctx := context.Background()
	loose := filepath.Join(t.TempDir(), "loose")
	if err := os.MkdirAll(loose, 0o700); err != nil {
		t.Fatal(err)
	}
	setBroadACL(t, loose)

	dbPath := filepath.Join(loose, "private", "archive.db")
	st, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	release, err := AcquireLock(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	must0(st.ApplyAccount(ctx, acctA))

	for _, path := range []string{filepath.Dir(dbPath), dbPath, dbPath + ".lock", dbPath + "-wal", dbPath + "-shm"} {
		assertCurrentUserAndSystemOnly(t, path)
	}
}

func TestOpenRejectsUnsafeExistingCustomParentBeforeSQLiteOpen(t *testing.T) {
	ctx := context.Background()
	parent := filepath.Join(t.TempDir(), "custom-parent")
	if err := os.MkdirAll(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	setBroadACL(t, parent)

	dbPath := filepath.Join(parent, "archive.db")
	_, err := Open(ctx, dbPath)
	var coded *errs.Coded
	if !errors.As(err, &coded) || coded.Code != errs.CodeDBError {
		t.Fatalf("err = %v", err)
	}
	assertNoArchiveArtifacts(t, dbPath)
}

func TestOpenRejectsUnsafeExistingArchiveFileBeforeSQLiteOpen(t *testing.T) {
	ctx := context.Background()
	parent := filepath.Join(t.TempDir(), "private-parent")
	if err := os.MkdirAll(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	setInheritableCurrentUserAndSystemOnly(t, parent)

	dbPath := filepath.Join(parent, "archive.db")
	if err := os.WriteFile(dbPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	setBroadACL(t, dbPath)

	_, err := Open(ctx, dbPath)
	var coded *errs.Coded
	if !errors.As(err, &coded) || coded.Code != errs.CodeDBError {
		t.Fatalf("err = %v", err)
	}
	assertNoArchiveArtifacts(t, dbPath)
}

func TestOpenAllowsInheritedPrivateCustomParentAndArchiveFile(t *testing.T) {
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "private-root")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	setInheritableCurrentUserAndSystemOnly(t, root)

	parent := filepath.Join(root, "custom-parent")
	if err := os.MkdirAll(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(parent, "archive.db")
	if err := os.WriteFile(dbPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	assertInheritedCurrentUserAndSystemOnly(t, parent)
	assertInheritedCurrentUserAndSystemOnly(t, dbPath)

	st, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
}

func assertNoArchiveArtifacts(t *testing.T, dbPath string) {
	t.Helper()
	if info, err := os.Stat(dbPath); err == nil {
		if info.Size() != 0 {
			t.Fatalf("%s size = %d, want 0", dbPath, info.Size())
		}
	} else if !os.IsNotExist(err) {
		t.Fatalf("stat %s: %v", dbPath, err)
	}
	for _, suffix := range []string{".lock", "-wal", "-shm", "-journal"} {
		if _, err := os.Stat(dbPath + suffix); !os.IsNotExist(err) {
			t.Fatalf("%s exists err=%v", dbPath+suffix, err)
		}
	}
}

func assertCurrentUserAndSystemOnly(t *testing.T, path string) {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatalf("security info for %s: %v", path, err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		t.Fatalf("dacl for %s: %v", path, err)
	}
	if dacl == nil {
		t.Fatalf("nil dacl for %s", path)
	}

	got := aceSIDStrings(t, dacl)
	want := map[string]struct{}{mustCurrentUserSID(t).String(): {}, mustSystemSID(t).String(): {}}
	if len(got) != len(want) {
		t.Fatalf("%s trustees = %v, want %v", path, got, keys(want))
	}
	for sid := range want {
		if _, ok := got[sid]; !ok {
			t.Fatalf("%s trustees = %v, want %v", path, got, keys(want))
		}
	}
}

func setCurrentUserAndSystemOnly(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.IsDir() {
		setInheritableCurrentUserAndSystemOnly(t, path)
		return
	}
	setACL(t, path,
		aceForSID(t, mustCurrentUserSID(t), windows.GENERIC_ALL, windows.TRUSTEE_IS_USER),
		aceForSID(t, mustSystemSID(t), windows.GENERIC_ALL, windows.TRUSTEE_IS_USER),
	)
}

func setInheritableCurrentUserAndSystemOnly(t *testing.T, path string) {
	t.Helper()
	setACL(t, path,
		aceForSIDWithInheritance(t, mustCurrentUserSID(t), windows.GENERIC_ALL, windows.TRUSTEE_IS_USER, windows.OBJECT_INHERIT_ACE|windows.CONTAINER_INHERIT_ACE),
		aceForSIDWithInheritance(t, mustSystemSID(t), windows.GENERIC_ALL, windows.TRUSTEE_IS_USER, windows.OBJECT_INHERIT_ACE|windows.CONTAINER_INHERIT_ACE),
	)
}

func setBroadACL(t *testing.T, path string) {
	t.Helper()
	setACL(t, path,
		aceForSID(t, mustCurrentUserSID(t), windows.GENERIC_ALL, windows.TRUSTEE_IS_USER),
		aceForSID(t, mustWorldSID(t), windows.GENERIC_ALL, windows.TRUSTEE_IS_WELL_KNOWN_GROUP),
	)
}

func setACL(t *testing.T, path string, entries ...windows.EXPLICIT_ACCESS) {
	t.Helper()
	acl, err := windows.ACLFromEntries(entries, nil)
	if err != nil {
		t.Fatalf("acl for %s: %v", path, err)
	}
	if err := windows.SetNamedSecurityInfo(
		path,
		windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil,
		nil,
		acl,
		nil,
	); err != nil {
		t.Fatalf("set acl for %s: %v", path, err)
	}
}

func aceForSID(t *testing.T, sid *windows.SID, perms windows.ACCESS_MASK, trusteeType windows.TRUSTEE_TYPE) windows.EXPLICIT_ACCESS {
	t.Helper()
	return aceForSIDWithInheritance(t, sid, perms, trusteeType, 0)
}

func aceForSIDWithInheritance(t *testing.T, sid *windows.SID, perms windows.ACCESS_MASK, trusteeType windows.TRUSTEE_TYPE, inheritance uint32) windows.EXPLICIT_ACCESS {
	t.Helper()
	return windows.EXPLICIT_ACCESS{
		AccessPermissions: perms,
		AccessMode:        windows.GRANT_ACCESS,
		Inheritance:       inheritance,
		Trustee: windows.TRUSTEE{
			TrusteeForm:  windows.TRUSTEE_IS_SID,
			TrusteeType:  trusteeType,
			TrusteeValue: windows.TrusteeValueFromSID(sid),
		},
	}
}

func assertInheritedCurrentUserAndSystemOnly(t *testing.T, path string) {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatalf("security info for %s: %v", path, err)
	}
	control, _, err := sd.Control()
	if err != nil {
		t.Fatalf("control for %s: %v", path, err)
	}
	if control&windows.SE_DACL_PROTECTED != 0 {
		t.Fatalf("%s has protected dacl, want inherited/private test fixture", path)
	}
	assertCurrentUserAndSystemOnly(t, path)
}

func aceSIDStrings(t *testing.T, acl *windows.ACL) map[string]struct{} {
	t.Helper()
	out := map[string]struct{}{}
	for i := uint16(0); i < acl.AceCount; i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(acl, uint32(i), &ace); err != nil {
			t.Fatalf("get ace %d: %v", i, err)
		}
		out[(*windows.SID)(unsafe.Pointer(&ace.SidStart)).String()] = struct{}{} //nolint:gosec // Windows ACCESS_ALLOWED_ACE stores the SID inline after SidStart
	}
	return out
}

func keys(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func mustCurrentUserSID(t *testing.T) *windows.SID {
	t.Helper()
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatalf("token user: %v", err)
	}
	return user.User.Sid
}

func mustSystemSID(t *testing.T) *windows.SID {
	t.Helper()
	sid, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if err != nil {
		t.Fatalf("system sid: %v", err)
	}
	return sid
}

func mustWorldSID(t *testing.T) *windows.SID {
	t.Helper()
	sid, err := windows.CreateWellKnownSid(windows.WinWorldSid)
	if err != nil {
		t.Fatalf("world sid: %v", err)
	}
	return sid
}

func TestPrivateDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "private", "profile")
	if _, err := PrivateDir(dir); err == nil {
		t.Fatal("a missing directory is an error")
	}
	if _, err := createPrivateDirChain(dir); err != nil {
		t.Fatal(err)
	}
	if ok, err := PrivateDir(dir); err != nil || !ok {
		t.Fatalf("a private directory: %v, %v", ok, err)
	}
	// Another trustee on the list makes it not private.
	open := filepath.Join(t.TempDir(), "open")
	must0(os.Mkdir(open, 0o700))
	setACL(t, open,
		aceForSIDWithInheritance(t, mustCurrentUserSID(t), windows.GENERIC_ALL, windows.TRUSTEE_IS_USER, windows.OBJECT_INHERIT_ACE|windows.CONTAINER_INHERIT_ACE),
		aceForSIDWithInheritance(t, mustSystemSID(t), windows.GENERIC_ALL, windows.TRUSTEE_IS_USER, windows.OBJECT_INHERIT_ACE|windows.CONTAINER_INHERIT_ACE),
		aceForSIDWithInheritance(t, mustWorldSID(t), windows.GENERIC_READ, windows.TRUSTEE_IS_WELL_KNOWN_GROUP, windows.OBJECT_INHERIT_ACE|windows.CONTAINER_INHERIT_ACE),
	)
	if ok, err := PrivateDir(open); err != nil || ok {
		t.Fatalf("a directory everyone can read: %v, %v", ok, err)
	}
}
