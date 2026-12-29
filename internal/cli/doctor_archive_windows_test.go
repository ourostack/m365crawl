//go:build windows

package cli

import (
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func TestDoctorAndSyncAgreeOnArchiveParentACL(t *testing.T) {
	for _, broad := range []bool{false, true} {
		t.Run(map[bool]string{false: "administrators", true: "everyone"}[broad], func(t *testing.T) {
			e := newEnv(t)
			parent := filepath.Join(t.TempDir(), "archive")
			if err := os.Mkdir(parent, 0o700); err != nil {
				t.Fatal(err)
			}
			user, err := windows.GetCurrentProcessToken().GetTokenUser()
			if err != nil {
				t.Fatal(err)
			}
			system, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
			if err != nil {
				t.Fatal(err)
			}
			admin, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
			if err != nil {
				t.Fatal(err)
			}
			sids := []*windows.SID{user.User.Sid, system, admin}
			if broad {
				world, err := windows.CreateWellKnownSid(windows.WinWorldSid)
				if err != nil {
					t.Fatal(err)
				}
				sids = append(sids, world)
			}
			var entries []windows.EXPLICIT_ACCESS
			var pinner goruntime.Pinner
			defer pinner.Unpin()
			for i, sid := range sids {
				pinner.Pin(sid)
				trusteeType := windows.TRUSTEE_TYPE(windows.TRUSTEE_IS_WELL_KNOWN_GROUP)
				if i < 2 {
					trusteeType = windows.TRUSTEE_IS_USER
				}
				entries = append(entries, windows.EXPLICIT_ACCESS{
					AccessPermissions: windows.GENERIC_ALL,
					AccessMode:        windows.GRANT_ACCESS,
					Inheritance:       windows.OBJECT_INHERIT_ACE | windows.CONTAINER_INHERIT_ACE,
					Trustee: windows.TRUSTEE{
						TrusteeForm: windows.TRUSTEE_IS_SID, TrusteeType: trusteeType,
						TrusteeValue: windows.TrusteeValueFromSID(sid),
					},
				})
			}
			acl, err := windows.ACLFromEntries(entries, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := windows.SetNamedSecurityInfo(parent, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil); err != nil {
				t.Fatal(err)
			}
			e.db = filepath.Join(parent, "archive.db")
			code, cs, _ := doctorChecksFor(t, e)
			check := cs["database_writable"]
			if broad {
				if code != 3 || check["ok"] != false || !strings.Contains(check["detail"].(string), "also lets in Everyone") || !strings.Contains(check["fix"].(string), "new folder") {
					t.Fatalf("doctor: exit %d, check %v", code, check)
				}
				code, _, stderr := e.run("sync", "--format", "text")
				if code == 0 || !strings.Contains(stderr, "also lets in Everyone") || !strings.Contains(stderr, "new folder") {
					t.Fatalf("sync: exit %d, stderr %s", code, stderr)
				}
				if _, err := os.Stat(e.db); !os.IsNotExist(err) {
					t.Fatalf("archive created after refusal: %v", err)
				}
				return
			}
			if code != 0 || check["ok"] != true {
				t.Fatalf("doctor: exit %d, check %v", code, check)
			}
			e.sync()
		})
	}
}
