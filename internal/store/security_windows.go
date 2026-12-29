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
	"time"
	"unsafe"

	"github.com/ourostack/m365crawl/internal/errs"
	"golang.org/x/sys/windows"
)

type unsafeArchivePathError struct {
	kind   string
	path   string
	reason string
}

func (e *unsafeArchivePathError) Error() string {
	return fmt.Sprintf("unsafe existing %s %s: %s", e.kind, e.path, e.reason)
}

func mapArchiveOpenError(err error) error {
	var unsafePath *unsafeArchivePathError
	if errors.As(err, &unsafePath) {
		coded := errs.DBError(err)
		coded.Fix = "Point --db or M365CRAWL_DB at a new folder" + newArchiveExample() + "; m365crawl creates the folder so that other users can't open it, and starts an empty archive there. Anything in the refused folder stays as it is."
		if unsafePath.kind != "archive file" || !isDefaultArchiveDir(filepath.Dir(unsafePath.path)) {
			coded.Fix += " Or remove --db and M365CRAWL_DB to use the default archive."
		}
		return coded
	}
	return err
}

// newArchiveExample names a folder that doesn't exist yet: an existing one may be refused too.
func newArchiveExample() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	name := "m365crawl-archive"
	for n := 2; ; n++ {
		dir := filepath.Join(home, name)
		_, err := os.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) {
			return ", such as " + filepath.Join(dir, "m365crawl.db")
		}
		if err != nil {
			return ""
		}
		name = fmt.Sprintf("m365crawl-archive-%d", n)
	}
}

// CheckArchiveForWrite checks existing archive objects without changing them.
func CheckArchiveForWrite(path string) error {
	if err := checkArchiveFiles(path); err != nil {
		return mapArchiveOpenError(err)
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

func checkArchiveFiles(path string) error {
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		if err := checkExistingArchiveFile(path + suffix); err != nil {
			return err
		}
	}
	return nil
}

// lockedArchive returns the archive that a side lock such as <db>.sync-pending belongs to.
func lockedArchive(path string) string {
	dir, name := filepath.Split(path)
	for _, mark := range []string{".sync-pending", ".short-writer", ".workiq-run-"} {
		if i := strings.LastIndex(name, mark); i > 0 {
			return dir + name[:i]
		}
	}
	return path
}

// checkArchivesBeside checks the archives that share the default folder with a browser profile,
// whose path doesn't say which of them it is used for.
func checkArchivesBeside(parent string) error {
	entries, err := os.ReadDir(parent)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() && strings.EqualFold(filepath.Ext(entry.Name()), ".db") {
			if err := checkArchiveFiles(filepath.Join(parent, entry.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

func prepareArchiveForWrite(path string) error {
	// Inspect existing files before securing the default parent: Windows can propagate
	// a parent's ACL changes to children, masking an unsafe pre-existing inherited ACL.
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		if err := whileFileSettles(func() error { return ensurePrivateArchiveFile(path+suffix, false) }); err != nil {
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
		if filepath.Base(path) == "browser" {
			if err := checkArchivesBeside(parent); err != nil {
				return err
			}
		}
		return securePath(parent, true)
	}
	return checkArchiveParent(parent)
}

func checkArchiveParent(parent string) error {
	if isDefaultArchiveDir(parent) {
		return nil
	}
	reason, err := unsafeACLReason(parent, true)
	if err != nil {
		return err
	}
	if reason != "" {
		return &unsafeArchivePathError{kind: "custom archive parent", path: parent, reason: reason}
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
	if err := checkArchiveFileOnce(path); err != nil {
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

var (
	archiveFileACLReason = unsafeACLReason
	settleWait           = 10 * time.Millisecond
)

const settleTries = 20

// whileFileSettles retries a check of a file that another run's SQLite may be deleting. Windows
// denies access to such a file until the last handle closes, and then it is gone, which is fine.
func whileFileSettles(check func() error) error {
	for try := 1; ; try++ {
		err := check()
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		var unsafePath *unsafeArchivePathError
		if err == nil || errors.As(err, &unsafePath) || try == settleTries {
			return err
		}
		time.Sleep(settleWait)
	}
}

func checkExistingArchiveFile(path string) error {
	return whileFileSettles(func() error { return checkArchiveFileOnce(path) })
}

func checkArchiveFileOnce(path string) error {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.IsDir() {
		return &unsafeArchivePathError{kind: "archive file", path: path, reason: "it is a folder, not a file"}
	}
	reason, err := archiveFileACLReason(path, false)
	if err != nil {
		return err
	}
	if reason != "" {
		return &unsafeArchivePathError{kind: "archive file", path: path, reason: reason}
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

// unsafeACLReason says why a path's access list is not private, or "" when it is: only the current
// user, SYSTEM and Administrators, who can take ownership of any file anyway, may have access.
func unsafeACLReason(path string, isDir bool) (string, error) {
	// Existing custom parents are safe when their effective DACL is private, even if that privacy
	// is inherited from a private ancestor rather than protected directly on the path itself.
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return "", err
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil {
		return "it has no access list, so every user can open it", nil
	}
	want, err := privateTrusteeSet()
	if err != nil {
		return "", err
	}
	administrators, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return "", err
	}
	got := map[string]struct{}{}
	inherited := map[string]byte{}
	for i := uint16(0); i < dacl.AceCount; i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, uint32(i), &ace); err != nil {
			return "", err
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			return "its access list has a rule other than a plain allow, which m365crawl can't check", nil
		}
		trustee := (*windows.SID)(unsafe.Pointer(&ace.SidStart)) //nolint:gosec // Windows ACCESS_ALLOWED_ACE stores the SID inline after SidStart
		sid := trustee.String()
		if _, ok := want[sid]; !ok && sid != administrators.String() {
			return "its access list also lets in " + trusteeName(trustee), nil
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
	for sid := range want {
		if _, ok := got[sid]; !ok {
			return "its access list must let in both your account and SYSTEM", nil
		}
		const inherit = windows.OBJECT_INHERIT_ACE | windows.CONTAINER_INHERIT_ACE
		if isDir && inherited[sid]&inherit != inherit {
			return "files created in it would not inherit access for both your account and SYSTEM", nil
		}
	}
	return "", nil
}

func trusteeName(sid *windows.SID) string {
	account, domain, _, err := sid.LookupAccount("")
	switch {
	case err != nil:
		return sid.String()
	case domain == "":
		return account
	default:
		return domain + `\` + account
	}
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

// PrivateDir reports whether only the current user, SYSTEM and Administrators can reach a directory,
// and whatever it holds inherits that: the rule an existing custom archive folder must meet. It reads the
// directory's access list only, never its contents.
func PrivateDir(path string) (bool, error) {
	reason, err := unsafeACLReason(path, true)
	return err == nil && reason == "", err
}
