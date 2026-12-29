//go:build windows

package fileprivacy

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unsafe"

	"github.com/ourostack/m365crawl/internal/errs"
	"golang.org/x/sys/windows"
)

func privateWindowsFixture(t *testing.T, inheritance, extra string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "private")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	sd, err := windows.SecurityDescriptorFromString("O:" + user.User.Sid.String() + "D:P(A;" + inheritance +
		";FA;;;" + user.User.Sid.String() + ")(A;" + inheritance + ";FA;;;SY)" + extra)
	if err != nil {
		t.Fatal(err)
	}
	acl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	err = windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		user.User.Sid, nil, acl, nil)
	runtime.KeepAlive(sd)
	runtime.KeepAlive(user)
	if err != nil {
		t.Fatal("native controlled fixture setup failed", err)
	}
	return dir
}

func TestPrivateImageWindowsHandlePolicy(t *testing.T) {
	for _, fixture := range []struct {
		name, inheritance, extra string
		want                     bool
	}{
		{"private-object-inheritance", "OICI", "", true},
		{"effective-only", "", "", false},
		{"container-only", "CI", "", false},
		{"public-reader", "OICI", "(A;OICI;FR;;;WD)", false},
		{"administrators", "OICI", "(A;OICI;FA;;;BA)", true},
		{"no-propagate", "OINP", "", false},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			dir := privateWindowsFixture(t, fixture.inheritance, fixture.extra)
			root, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			parent, err := root.Open(".")
			if err != nil {
				t.Fatal("actual bound Windows directory handle unavailable", err)
			}
			defer func() {
				if err := errors.Join(parent.Close(), root.Close()); err != nil {
					t.Error(err)
				}
			}()
			if got := Parent(parent) == nil; got != fixture.want {
				t.Fatalf("effective/inheritable handle policy=%v want=%v", got, fixture.want)
			}
			if fixture.want {
				temp, err := root.OpenFile("private-temp", os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
				if err != nil {
					t.Fatal(err)
				}
				if err := Temporary(temp); err != nil {
					t.Error("exact inherited private child handle refused", err)
				}
				if err := temp.Close(); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestOrdinaryProfileFolderKeepsImagePrivate(t *testing.T) {
	outer := privateWindowsFixture(t, "OICI", "(A;OICI;FA;;;BA)")
	dir := filepath.Join(outer, "ordinary")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	parent, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = parent.Close() }()
	if err := Parent(parent); err != nil {
		t.Fatal("a folder that inherits private access was refused", err)
	}
	file, err := os.Create(filepath.Join(dir, "image"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	if err := Temporary(file); err != nil {
		t.Fatal("a file that inherits private access was refused", err)
	}
}

func TestImageRefusalSaysWhyAndSuggestsFolder(t *testing.T) {
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	if err := os.Mkdir(filepath.Join(home, "m365crawl-images"), 0o700); err != nil {
		t.Fatal(err)
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	me := user.User.Sid.String()
	users, err := windows.CreateWellKnownSid(windows.WinBuiltinUsersSid)
	if err != nil {
		t.Fatal(err)
	}
	own := "(A;OICI;FA;;;" + me + ")(A;OICI;FA;;;SY)"
	parent, err := os.Open(privateWindowsFixture(t, "OICI", ""))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = parent.Close() }()
	old := privateGetSecurity
	t.Cleanup(func() { privateGetSecurity = old })
	for name, tc := range map[string]struct{ sddl, why string }{
		"owned by Administrators": {"O:BAD:" + own + "(A;OICI;FA;;;BA)", ""},
		"Administrators can read": {"O:" + me + "D:" + own + "(A;OICI;FR;;;BA)", ""},
		"owned by others":         {"O:BUD:" + own, "it belongs to " + TrusteeName(users)},
		"others can write":        {"O:" + me + "D:" + own + "(A;OICI;0x1301bf;;;BU)", "also lets in " + TrusteeName(users)},
		"others inherit only":     {"O:" + me + "D:" + own + "(A;OICIIO;FA;;;BU)", "also lets in " + TrusteeName(users)},
		"deny rule":               {"O:" + me + "D:(D;OICI;FW;;;BU)" + own, uncheckableACL},
		"no SYSTEM":               {"O:" + me + "D:(A;OICI;FA;;;" + me + ")(A;OICI;FA;;;BA)", incompleteACL},
		"also read only for me":   {"O:" + me + "D:" + own + "(A;OICI;FR;;;" + me + ")", ""},
		"read only for me":        {"O:" + me + "D:(A;OICI;FR;;;" + me + ")(A;OICI;FA;;;SY)", incompleteACL},
		"not inherited":           {"O:" + me + "D:(A;;FA;;;" + me + ")(A;;FA;;;SY)", uninheritedACL},
	} {
		t.Run(name, func(t *testing.T) {
			sd, err := windows.SecurityDescriptorFromString(tc.sddl)
			if err != nil {
				t.Fatal(err)
			}
			privateGetSecurity = func(windows.Handle, windows.SE_OBJECT_TYPE, windows.SECURITY_INFORMATION) (*windows.SECURITY_DESCRIPTOR, error) {
				return sd, nil
			}
			err = Parent(parent)
			if tc.why == "" {
				if err != nil {
					t.Fatal("private folder refused", err)
				}
				return
			}
			var coded *errs.Coded
			if !errors.As(err, &coded) || coded.Code != "image_output_unprotected" || !strings.Contains(coded.Message, tc.why) ||
				!strings.Contains(coded.Fix, filepath.Join(home, "m365crawl-images-2")) {
				t.Fatalf("refusal doesn't say why and where to save instead: %+v", coded)
			}
		})
	}
	runtime.KeepAlive(user)
}

func TestTrusteeName(t *testing.T) {
	for sid, want := range map[string]string{
		"S-1-5-21-1-2-3-4": "S-1-5-21-1-2-3-4",
		"S-1-1-0":          "Everyone",
		"S-1-5-32-545":     `BUILTIN\Users`,
	} {
		parsed, err := windows.StringToSid(sid)
		if err != nil {
			t.Fatal(err)
		}
		if got := TrusteeName(parsed); got != want {
			t.Errorf("TrusteeName(%s) = %q, want %q", sid, got, want)
		}
	}
}

func TestNewHomeFolderWithoutUsableProfile(t *testing.T) {
	for _, home := range []string{"", `C:\not|a|folder`} {
		t.Setenv("USERPROFILE", home)
		if got := NewHomeFolder("images"); got != "" {
			t.Errorf("profile %q: suggested %q", home, got)
		}
	}
}

func TestPrivateImageWindowsOwnerAndQueryRefusal(t *testing.T) {
	dir := privateWindowsFixture(t, "OICI", "")
	parent, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := parent.Close(); err != nil {
			t.Error(err)
		}
	}()
	if err := Parent(parent); err != nil {
		t.Fatal("valid native handle failed before injected boundary", err)
	}
	oldUser, oldSecurity := privateTokenUser, privateGetSecurity
	t.Cleanup(func() { privateTokenUser, privateGetSecurity = oldUser, oldSecurity })
	system, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if err != nil {
		t.Fatal(err)
	}
	privateTokenUser = func() (*windows.Tokenuser, error) {
		return &windows.Tokenuser{User: windows.SIDAndAttributes{Sid: system}}, nil
	}
	if err := Parent(parent); err == nil {
		t.Fatal("handle owner mismatch admitted")
	}
	privateTokenUser = oldUser
	privateGetSecurity = func(windows.Handle, windows.SE_OBJECT_TYPE, windows.SECURITY_INFORMATION) (*windows.SECURITY_DESCRIPTOR, error) {
		return nil, errors.New("synthetic exact-handle security query failure")
	}
	if err := Parent(parent); err == nil {
		t.Fatal("unknown handle protection admitted")
	}
	runtime.KeepAlive(system)
}

func TestPrivateImageWindowsACLAllocationAndLegacyPolicy(t *testing.T) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	system, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		runtime.KeepAlive(user)
		runtime.KeepAlive(system)
	}()
	for _, inheritance := range []string{"", "OICI", "OINP"} {
		sd, err := windows.SecurityDescriptorFromString("D:P(A;" + inheritance + ";FA;;;" +
			user.User.Sid.String() + ")(A;" + inheritance + ";FA;;;SY)")
		if err != nil {
			t.Fatal(err)
		}
		acl, _, err := sd.DACL()
		if err != nil {
			t.Fatal(err)
		}
		base := unsafe.Pointer(sd)
		size := uint64(sd.Length())
		address := uintptr(unsafe.Pointer(acl))
		got := ValidateACLInAllocation(base, size, address, user.User.Sid, system, true, true)
		if got != (inheritance == "OICI") {
			t.Fatal("allocation-bounded parser did not enforce object inheritance")
		}
		if inheritance == "" && !ValidateACLInAllocation(base, size, address, user.User.Sid, system, true, false) {
			t.Fatal("legacy effective-only snapshot policy changed")
		}
		if ValidateACLInAllocation(base, size, uintptr(base)+uintptr(size), user.User.Sid, system, true, true) {
			t.Fatal("out-of-allocation ACL pointer admitted")
		}
		runtime.KeepAlive(sd)
	}
}
