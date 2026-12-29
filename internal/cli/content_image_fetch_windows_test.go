//go:build windows

package cli

import (
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ourostack/m365crawl/internal/fileprivacy"
	"golang.org/x/sys/windows"
)

// profileFolder makes a folder that inherits the access a Windows profile gives: the user, SYSTEM and Administrators.
func profileFolder(t *testing.T) string {
	t.Helper()
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	profile := t.TempDir()
	const full = ":(OI)(CI)F"
	if out, err := exec.Command("icacls", profile, "/inheritance:r", "/grant:r", "*"+me.Uid+full,
		"*S-1-5-18"+full, "*S-1-5-32-544"+full).CombinedOutput(); err != nil { // #nosec G204 -- Fixed command on an owned synthetic folder.
		t.Fatal(err, string(out))
	}
	dir := filepath.Join(profile, "images")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestImageFetchIntoOrdinaryAndSharedWindowsFolders(t *testing.T) {
	for _, tc := range []struct {
		name  string
		grant string
	}{
		{"ordinary", ""},
		{"shared", "*S-1-5-32-545:(OI)(CI)M"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, transcript := imageNativeEnv(t, "good")
			dir := profileFolder(t)
			if tc.grant != "" {
				if out, err := exec.Command("icacls", dir, "/grant", tc.grant).CombinedOutput(); err != nil { // #nosec G204 -- Fixed command on an owned synthetic folder.
					t.Fatal(err, string(out))
				}
			}
			output := filepath.Join(dir, "selected.png")
			code, out, stderr := e.run(imageFetchArgs(e, output)...)
			_, statErr := os.Stat(output)
			if tc.grant == "" {
				if code != 0 || statErr != nil {
					t.Fatalf("ordinary folder refused: %d %s %s", code, out, stderr)
				}
				return
			}
			if code != 3 || errorCode(t, stderr) != "image_output_unsafe" || !os.IsNotExist(statErr) {
				t.Fatalf("shared folder admitted: %d %s %s", code, out, stderr)
			}
			users, err := windows.CreateWellKnownSid(windows.WinBuiltinUsersSid)
			if err != nil {
				t.Fatal(err)
			}
			failure := decode(t, stderr)["error"].(map[string]any)
			if !strings.Contains(failure["message"].(string), "lets in "+fileprivacy.TrusteeName(users)) ||
				!strings.Contains(failure["fix"].(string), "m365crawl-images") {
				t.Fatalf("refusal doesn't say who has access and where to save instead: %s", stderr)
			}
			if calls := imageNativeCalls(t, transcript); len(calls) != 0 {
				t.Fatalf("refused folder still reached WorkIQ: %v", calls)
			}
		})
	}
}
