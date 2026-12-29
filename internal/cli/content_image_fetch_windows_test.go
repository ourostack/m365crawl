//go:build windows

package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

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
			dir := t.TempDir()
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
			failure := decode(t, stderr)["error"].(map[string]any)
			if !strings.Contains(failure["message"].(string), `lets in BUILTIN\Users`) ||
				!strings.Contains(failure["fix"].(string), "m365crawl-images") {
				t.Fatalf("refusal doesn't say who has access and where to save instead: %s", stderr)
			}
			if calls := imageNativeCalls(t, transcript); len(calls) != 0 {
				t.Fatalf("refused folder still reached WorkIQ: %v", calls)
			}
		})
	}
}
