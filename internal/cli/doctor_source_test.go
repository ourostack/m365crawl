package cli

import (
	"errors"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"

	"github.com/ourostack/m365crawl/internal/hxstore"
	"github.com/ourostack/m365crawl/internal/outlookdesktop"
)

func TestDoctorOutlookWithoutTeams(t *testing.T) {
	for _, archived := range []bool{false, true} {
		t.Run(map[bool]string{false: "before sync", true: "after sync"}[archived], func(t *testing.T) {
			e := newEnv(t)
			e.root = filepath.Join(t.TempDir(), "missing-teams")
			root := outlookProfiles(t, "Main")
			if archived {
				if code, _, stderr := e.run("--outlook-root", root, "sync"); code != 0 {
					t.Fatalf("Outlook-only sync: exit %d: %s", code, stderr)
				}
			}
			code, out, stderr := e.run("--outlook-root", root, "doctor", "--json")
			m := decode(t, out)
			if code != 0 || m["ok"] != true {
				t.Fatalf("Outlook-only doctor: exit %d: %s %s", code, out, stderr)
			}
			cs := checks(t, m)
			for _, name := range []string{"teams_installed", "full_disk_access", "teams_origin"} {
				c := cs[name]
				if name == "full_disk_access" && goruntime.GOOS == "windows" {
					if c["ok"] != true {
						t.Fatalf("Windows full_disk_access: %v", c)
					}
					continue
				}
				if c["ok"] != true || c["warn"] != true || !strings.Contains(c["detail"].(string), "Outlook is readable") || c["fix"] != "" {
					t.Fatalf("%s should explain optional Teams absence: %v", name, c)
				}

			}
			if _, err := os.Stat(e.db); !archived && !os.IsNotExist(err) {
				t.Fatalf("doctor created an archive: %v", err)
			}
			code, out, stderr = e.run("--outlook-root", root, "doctor", "--format", "text", "--no-color")
			if code != 0 || !strings.Contains(out, "Teams desktop data not found") || strings.Contains(out, "Install the new Microsoft Teams") {
				t.Fatalf("text doctor: exit %d: %s %s", code, out, stderr)
			}
		})
	}
}

func TestDoctorWithoutReadableSourcesStillFails(t *testing.T) {
	for _, source := range []string{"off", "missing", "empty", "unsupported", "unreadable", "discovery error"} {
		t.Run(source, func(t *testing.T) {
			e := newEnv(t)
			e.root = filepath.Join(t.TempDir(), "missing-teams")
			root := "none"
			switch source {
			case "missing":
				root = filepath.Join(t.TempDir(), "missing-outlook")
			case "empty":
				root = t.TempDir()
			case "unsupported", "unreadable":
				root = outlookProfiles(t, "Main")
				path := filepath.Join(root, "Main", "HxStore.hxd")
				if source == "unsupported" {
					b, err := os.ReadFile(path)
					if err != nil {
						t.Fatal(err)
					}

					b[0] = 'Z'
					if err := os.WriteFile(path, b, 0o600); err != nil {
						t.Fatal(err)
					}
				} else {
					old := outlookOpenStore
					t.Cleanup(func() { outlookOpenStore = old })
					outlookOpenStore = func(string) (*hxstore.Store, error) { return nil, os.ErrPermission }
				}
			case "discovery error":
				root = t.TempDir()
				old := outlookDiscover
				t.Cleanup(func() { outlookDiscover = old })
				outlookDiscover = func(string) ([]outlookdesktop.Profile, []string, []outlookdesktop.SkippedProfile, error) {
					return nil, nil, nil, errors.New("synthetic discovery failure")
				}
			}
			code, out, stderr := e.run("--outlook-root", root, "doctor", "--json")
			m := decode(t, out)
			if code != 3 || m["ok"] != false || errorOf(t, stderr)["code"] != "doctor_failed" {
				t.Fatalf("doctor without readable sources: exit %d: %s %s", code, out, stderr)
			}
			if checks(t, m)["teams_installed"]["ok"] != false {
				t.Fatalf("missing Teams must still fail without Outlook: %v", m)
			}
		})
	}
}

func TestDoctorOutlookKeepsArchiveAndTeamsWarnings(t *testing.T) {
	e := newEnv(t)
	e.root = teamsRoot(t, "https_example.com_0")
	root := outlookProfiles(t, "Main", "Second")
	if err := os.WriteFile(filepath.Join(root, "Main", "HxStore.hxd"), []byte("synthetic invalid header"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, cs, stderr := doctorChecksFor(t, e, "--outlook-root", root)
	if code != 0 || cs["teams_origin"]["warn"] != true || cs["teams_origin"]["fix"] == "" || cs["outlook_store"]["warn"] != true {
		t.Fatalf("one readable profile should pass with warnings: exit %d: %v %s", code, cs, stderr)
	}
	e.garbageArchive()
	code, cs, stderr = doctorChecksFor(t, e, "--outlook-root", root)
	if code != 3 || cs["schema_version"]["ok"] != false || cs["teams_origin"]["ok"] != true {
		t.Fatalf("archive failures must remain failures: exit %d: %v %s", code, cs, stderr)
	}
}

func TestDoctorDefaultOutlookWithoutTeams(t *testing.T) {
	_ = newEnv(t)
	root := outlookProfiles(t, "Main")
	old := outlookDefaultRoot
	t.Cleanup(func() { outlookDefaultRoot = old })
	outlookDefaultRoot = func() (string, error) { return root, nil }
	rt := &runtime{outlookOn: true}
	if !rt.readableOutlookSource() {
		t.Fatal("a readable default Outlook profile must count as a source")
	}
}

func TestDoctorNativeOutlookWithoutTeams(t *testing.T) {
	for _, present := range []bool{false, true} {
		t.Run(map[bool]string{false: "empty", true: "readable"}[present], func(t *testing.T) {
			e := newEnv(t)
			e.root = filepath.Join(t.TempDir(), "missing-teams")
			root := createdOWARoot(t)
			if present {
				copyTree(t, filepath.Join("..", "..", "testdata", "outlook-owa-calendar-local-fixture", "calendar"), filepath.Join(root, "Default"))
			}
			rt := &runtime{outlookOn: true, outlookRoot: root}
			if got := rt.readableOutlookSource(); got != present {
				t.Fatalf("native source readable = %v, want %v", got, present)
			}
			if present {
				code, _, stderr := e.run("--outlook-root", root, "doctor")
				if code != 0 {
					t.Fatalf("native Outlook-only doctor: exit %d: %s", code, stderr)
				}
			}
		})
	}
}
