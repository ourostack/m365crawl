//go:build windows

package store

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"unsafe"

	"github.com/ourostack/m365crawl/internal/errs"
	"golang.org/x/sys/windows"
)

type unsafeArchivePathError struct {
	kind string
	path string
}

func (e *unsafeArchivePathError) Error() string {
	return fmt.Sprintf("unsafe existing %s %s: its access list may allow other users access or lacks the required inherited permissions", e.kind, e.path)
}

func mapArchiveOpenError(err error) error {
	var unsafePath *unsafeArchivePathError
	if errors.As(err, &unsafePath) {
		coded := errs.DBError(err)
		coded.Fix = "Use --db in a new folder under your profile (m365crawl creates it privately), or use the default archive by removing the --db override and M365CRAWL_DB."
		return coded
	}
	return err
}

// CheckArchiveForWrite checks existing archive objects without changing them.
func CheckArchiveForWrite(path string) error {
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		if err := checkExistingArchiveFile(path + suffix); err != nil {
			return mapArchiveOpenError(err)
		}
	}
	parent := filepath.Clean(filepath.Dir(path))
	info, err := os.Stat(parent)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return &fs.PathError{Op: "mkdir", Path: parent, Err: windows.ERROR_DIRECTORY}
	}
	return mapArchiveOpenError(checkArchiveParent(parent))
}

func prepareArchiveForWrite(path string) error {
	// Inspect existing files before securing the default parent: Windows can propagate
	// a parent's ACL changes to children, masking an unsafe pre-existing inherited ACL.
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		if err := ensurePrivateArchiveFile(path+suffix, false); err != nil {
			return err
		}
	}
	if err := prepareArchiveDir(path); err != nil {
		return err
	}
	// Missing companions inherit the private directory ACL when SQLite creates them.
	return ensurePrivateArchiveFile(path, true)
}

func prepareArchiveDir(path string) error {
	parent := filepath.Clean(filepath.Dir(path))
	created, err := createPrivateDirChain(parent)
	if err != nil {
		return err
	}
	if created {
		return nil
	}
	if isDefaultArchiveDir(parent) {
		return securePath(parent, true)
	}
	return checkArchiveParent(parent)
}

func checkArchiveParent(parent string) error {
	if isDefaultArchiveDir(parent) {
		return nil
	}
	ok, err := hasArchiveACL(parent, true)
	if err != nil {
		return err
	}
	if !ok {
		return &unsafeArchivePathError{kind: "custom archive parent", path: parent}
	}
	return nil
}

func finalizeArchiveFile(path string) error {
	return securePath(path, false)
}

func secureLockHandle(f *os.File) error {
	return securePath(f.Name(), false)
}

func ensurePrivateArchiveFile(path string, create bool) error {
	if err := checkExistingArchiveFile(path); err != nil {
		return err
	}
	_, err := os.Stat(path)
	switch {
	case err == nil:
		return securePath(path, false)
	case errors.Is(err, os.ErrNotExist):
		if !create {
			return nil
		}
		f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // caller chose the archive path
		if err != nil {
			return err
		}
		if cerr := f.Close(); cerr != nil {
			return cerr
		}
		return securePath(path, false)
	default:
		return err
	}
}

func checkExistingArchiveFile(path string) error {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.IsDir() {
		return &unsafeArchivePathError{kind: "archive file", path: path}
	}
	ok, err := hasArchiveACL(path, false)
	if err != nil {
		return err
	}
	if !ok {
		return &unsafeArchivePathError{kind: "archive file", path: path}
	}
	return nil
}

func createPrivateDirChain(path string) (bool, error) {
	var missing []string
	for cur := filepath.Clean(path); ; cur = filepath.Dir(cur) {
		info, err := os.Stat(cur)
		switch {
		case err == nil:
			if !info.IsDir() {
				return false, fmt.Errorf("create archive dir: %w", &fs.PathError{Op: "mkdir", Path: cur, Err: windows.ERROR_DIRECTORY})
			}
			goto create
		case errors.Is(err, os.ErrNotExist):
			missing = append(missing, cur)
			next := filepath.Dir(cur)
			if next == cur {
				goto create
			}
		default:
			return false, fmt.Errorf("create archive dir: %w", err)
		}
	}

create:
	for i := len(missing) - 1; i >= 0; i-- {
		if err := os.Mkdir(missing[i], 0o700); err != nil { //nolint:gosec // Windows ACLs enforce the privacy guarantee here
			return len(missing) > 0, fmt.Errorf("create archive dir: %w", err)
		}
		if err := securePath(missing[i], true); err != nil {
			return len(missing) > 0, err
		}
	}
	return len(missing) > 0, nil
}

func securePath(path string, isDir bool) error {
	acl, err := privateACL(isDir)
	if err != nil {
		return err
	}
	return windows.SetNamedSecurityInfo(
		path,
		windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil,
		nil,
		acl,
		nil,
	)
}

func hasPrivateACL(path string, isDir bool) (bool, error) {
	return checkACL(path, isDir, false)
}

func hasArchiveACL(path string, isDir bool) (bool, error) {
	return checkACL(path, isDir, true)
}

func checkACL(path string, isDir, allowAdministrators bool) (bool, error) {
	// Existing custom parents are safe when their effective DACL is private, even if that privacy
	// is inherited from a private ancestor rather than protected directly on the path itself.
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return false, err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return false, nil
	}
	if dacl == nil {
		return false, nil
	}
	want, err := privateTrusteeSet()
	if err != nil {
		return false, err
	}
	var administrators string
	if allowAdministrators {
		sid, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
		if err != nil {
			return false, err
		}
		administrators = sid.String()
	}
	got := map[string]struct{}{}
	inherited := map[string]byte{}
	for i := uint16(0); i < dacl.AceCount; i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, uint32(i), &ace); err != nil {
			return false, err
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			return false, nil
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart)).String() //nolint:gosec // Windows ACCESS_ALLOWED_ACE stores the SID inline after SidStart
		if _, ok := want[sid]; !ok && sid != administrators {
			return false, nil
		}
		// Windows can split a generic inheritable grant into an effective ACE and an
		// inheritance-only ACE. Validate the effective and child grants separately.
		if _, required := want[sid]; required && ace.Header.AceFlags&windows.INHERIT_ONLY_ACE == 0 {
			got[sid] = struct{}{}
		}
		if ace.Header.AceFlags&windows.NO_PROPAGATE_INHERIT_ACE == 0 {
			inherited[sid] |= ace.Header.AceFlags
		}
	}
	if len(got) != len(want) {
		return false, nil
	}
	for sid := range want {
		if _, ok := got[sid]; !ok {
			return false, nil
		}
		const inherit = windows.OBJECT_INHERIT_ACE | windows.CONTAINER_INHERIT_ACE
		if isDir && inherited[sid]&inherit != inherit {
			return false, nil
		}
	}
	return true, nil
}

var privateSIDState struct {
	once   sync.Once
	user   *windows.SID
	system *windows.SID
	err    error
}

func privateTrusteeSet() (map[string]struct{}, error) {
	user, system, err := privateSIDs()
	if err != nil {
		return nil, err
	}
	return map[string]struct{}{user.String(): {}, system.String(): {}}, nil
}

func privateACL(isDir bool) (*windows.ACL, error) {
	user, system, err := privateSIDs()
	if err != nil {
		return nil, err
	}
	inheritance := uint32(0)
	if isDir {
		inheritance = windows.OBJECT_INHERIT_ACE | windows.CONTAINER_INHERIT_ACE
	}
	var pinner runtime.Pinner
	pinner.Pin(user)
	pinner.Pin(system)
	defer pinner.Unpin()
	return windows.ACLFromEntries([]windows.EXPLICIT_ACCESS{
		{
			AccessPermissions: windows.GENERIC_ALL,
			AccessMode:        windows.GRANT_ACCESS,
			Inheritance:       inheritance,
			Trustee: windows.TRUSTEE{
				TrusteeForm:  windows.TRUSTEE_IS_SID,
				TrusteeType:  windows.TRUSTEE_IS_USER,
				TrusteeValue: windows.TrusteeValueFromSID(user),
			},
		},
		{
			AccessPermissions: windows.GENERIC_ALL,
			AccessMode:        windows.GRANT_ACCESS,
			Inheritance:       inheritance,
			Trustee: windows.TRUSTEE{
				TrusteeForm:  windows.TRUSTEE_IS_SID,
				TrusteeType:  windows.TRUSTEE_IS_USER,
				TrusteeValue: windows.TrusteeValueFromSID(system),
			},
		},
	}, nil)
}

func privateSIDs() (*windows.SID, *windows.SID, error) {
	privateSIDState.once.Do(func() {
		user, err := windows.GetCurrentProcessToken().GetTokenUser()
		if err != nil {
			privateSIDState.err = err
			return
		}
		privateSIDState.user, privateSIDState.err = windows.StringToSid(user.User.Sid.String())
		if privateSIDState.err != nil {
			return
		}
		privateSIDState.system, privateSIDState.err = windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	})
	return privateSIDState.user, privateSIDState.system, privateSIDState.err
}

func isDefaultArchiveDir(parent string) bool {
	base := os.Getenv("LOCALAPPDATA")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return false
		}
		base = filepath.Join(home, "AppData", "Local")
	}
	return strings.EqualFold(longArchivePath(parent), longArchivePath(filepath.Join(base, "m365crawl")))
}

func longArchivePath(path string) string {
	path = absPath(path)
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return path
	}
	buf := make([]uint16, windows.MAX_LONG_PATH)
	n, err := windows.GetLongPathName(p, &buf[0], windows.MAX_LONG_PATH)
	if err != nil || n == 0 || n >= windows.MAX_LONG_PATH {
		return path
	}
	return windows.UTF16ToString(buf)
}

// PrivateDir reports whether only the current user and SYSTEM can reach a directory, and whatever it
// holds inherits that: the private-directory rule of the archive's own directory. It reads the
// directory's access list only, never its contents.
func PrivateDir(path string) (bool, error) { return hasPrivateACL(path, true) }
