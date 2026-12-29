//go:build windows

package fileprivacy

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"unsafe"

	"github.com/ourostack/m365crawl/internal/errs"
	"golang.org/x/sys/windows"
)

var (
	privateGetFileInformation = windows.GetFileInformationByHandle
	privateWellKnownSID       = windows.CreateWellKnownSid
	privateGetSecurity        = windows.GetSecurityInfo
	privateTokenUser          = func() (*windows.Tokenuser, error) {
		return windows.GetCurrentProcessToken().GetTokenUser()
	}
)

func platformPrivate(f *os.File, directory bool) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if info.IsDir() != directory || !directory && !info.Mode().IsRegular() {
		return notPrivate(directory, "it is the wrong kind of file")
	}
	h := windows.Handle(f.Fd())
	var attributes windows.ByHandleFileInformation
	if err := privateGetFileInformation(h, &attributes); err != nil {
		return err
	}
	if attributes.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return notPrivate(directory, "it is a link to another place")
	}
	sd, err := privateGetSecurity(h, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	if sd == nil || !sd.IsValid() {
		return notPrivate(directory, unreadableSecurity)
	}
	user, err := privateTokenUser()
	if err != nil {
		return err
	}
	if user == nil || user.User.Sid == nil {
		return notPrivate(directory, unreadableSecurity)
	}
	administrators, err := privateWellKnownSID(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return err
	}
	owner, _, err := sd.Owner()
	if err != nil || owner == nil {
		return notPrivate(directory, unreadableSecurity)
	}
	// Administrators can take ownership of any file, and own what an elevated program creates.
	if !owner.Equals(user.User.Sid) && !owner.Equals(administrators) {
		return notPrivate(directory, "it belongs to "+TrusteeName(owner))
	}
	system, err := privateWellKnownSID(windows.WinLocalSystemSid)
	if err != nil {
		return err
	}
	defer func() {
		runtime.KeepAlive(sd)
		runtime.KeepAlive(user)
		runtime.KeepAlive(system)
		runtime.KeepAlive(administrators)
	}()
	control, _, err := sd.Control()
	if err != nil || control&windows.SE_SELF_RELATIVE == 0 {
		return notPrivate(directory, unreadableSecurity)
	}
	acl, _, err := sd.DACL()
	if err != nil || acl == nil {
		return notPrivate(directory, "it has no access list, so every user can open it")
	}
	data := aclInAllocation(unsafe.Pointer(sd), uint64(sd.Length()), uintptr(unsafe.Pointer(acl)))
	if reason := aclReason(data, user.User.Sid, system, administrators, directory, directory); reason != "" {
		return notPrivate(directory, reason)
	}
	return nil
}

const unreadableSecurity = "Windows did not say who owns it and who can open it"

func notPrivate(directory bool, reason string) error {
	what := "the file for the image"
	if directory {
		what = "the folder chosen for the image"
	}
	fix := "Create a new folder in your user profile"
	if example := NewHomeFolder("m365crawl-images"); example != "" {
		fix += ", such as " + example
	}
	return &errs.Coded{Code: "image_output_unprotected", Exit: errs.ExitEnvironment,
		Message: what + " is not private: " + reason,
		Fix:     fix + ", and run the command again with --output naming a file in it. The refused folder was not changed."}
}

// NewHomeFolder names a folder in the user's profile that doesn't exist yet, because an existing one may
// be refused too. It returns "" when it can't tell.
func NewHomeFolder(name string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	for n := 1; ; n++ {
		dir := filepath.Join(home, name)
		if n > 1 {
			dir += "-" + strconv.Itoa(n)
		}
		_, err := os.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) {
			return dir
		}
		if err != nil {
			return ""
		}
	}
}
