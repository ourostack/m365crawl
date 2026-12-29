package cli

import (
	"errors"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"

	"github.com/ourostack/m365crawl/internal/hxstore"
	"github.com/ourostack/m365crawl/internal/indexeddb"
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
					b, err := os.ReadFile(path) //nolint:gosec // G304: a synthetic fixture in a test temp dir
					if err != nil {
						t.Fatal(err)
					}

					b[0] = 'Z'
					if err := os.WriteFile(path, b, 0o600); err != nil { //nolint:gosec // G703: the synthetic fixture path is constructed above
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

func TestDoctorAndSyncAgreeOnUnreadableTeams(t *testing.T) {
	skipIfRoot(t)
	if goruntime.GOOS == "windows" {
		t.Skip("chmod does not deny reads on Windows")
	}
	e := newEnv(t)
	e.root = teamsRoot(t, "https_teams.microsoft.com_0")
	outlook := outlookProfiles(t, "Main")
	if err := os.Chmod(e.root, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(e.root, 0o700) }) //nolint:gosec // G302: restores a synthetic test directory
	if code, _, stderr := e.run("--outlook-root", outlook, "sync"); code == 0 {
		t.Fatalf("sync should stop on Teams data it cannot read: %s", stderr)
	}
	if code, cs, stderr := doctorChecksFor(t, e, "--outlook-root", outlook); code != 3 || cs["full_disk_access"]["ok"] != false {
		t.Fatalf("doctor should report what stops sync: exit %d: %v %s", code, cs, stderr)
	}
}

func TestDoctorDefaultOutlookWithoutTeams(t *testing.T) {
	_ = newEnv(t)
	root := outlookProfiles(t, "Main")
	old, platform := outlookDefaultRoot, mailPlatform
	t.Cleanup(func() { outlookDefaultRoot, mailPlatform = old, platform })
	mailPlatform = "darwin" // Windows' default root is the new Outlook's, which holds no HxStore
	outlookDefaultRoot = func() (string, error) { return root, nil }
	rt := &runtime{outlookOn: true}
	if !rt.readableOutlookSource() {
		t.Fatal("a readable default Outlook profile must count as a source")
	}
}

func TestDoctorNativeOutlookCachePermissionDenied(t *testing.T) {
	skipIfRoot(t)
	e := newEnv(t)
	e.root = filepath.Join(t.TempDir(), "missing-teams")
	root := createdOWARoot(t)
	copyTree(t, filepath.Join("..", "..", "testdata", "outlook-owa-calendar-local-fixture", "calendar"), filepath.Join(root, "Default"))
	path := filepath.Join(root, "Default", "IndexedDB", "https_outlook.office.com_0.indexeddb.leveldb", "CURRENT")
	if err := os.Chmod(path, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
	code, _, stderr := e.run("--outlook-root", root, "doctor")
	if code != 3 {
		t.Fatalf("unreadable native cache: exit %d: %s", code, stderr)
	}
}

func TestDoctorNativeOutlookWithoutTeams(t *testing.T) {
	for _, state := range []string{"empty", "readable", "unreadable"} {
		t.Run(state, func(t *testing.T) {
			e := newEnv(t)
			e.root = filepath.Join(t.TempDir(), "missing-teams")
			root := createdOWARoot(t)
			if state != "empty" {
				copyTree(t, filepath.Join("..", "..", "testdata", "outlook-owa-calendar-local-fixture", "calendar"), filepath.Join(root, "Default"))
			}
			if state == "unreadable" {
				path := filepath.Join(root, "Default", "IndexedDB", "https_outlook.office.com_0.indexeddb.leveldb", "CURRENT")
				if err := os.WriteFile(path, []byte("MANIFEST-999999\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			rt := &runtime{outlookOn: true, outlookRoot: root}
			readable := state == "readable"
			if got := rt.readableOutlookSource(); got != readable {
				t.Fatalf("native source readable = %v, want %v", got, readable)
			}
			if state != "empty" {
				code, _, stderr := e.run("--outlook-root", root, "doctor")
				want := 3
				if readable {
					want = 0
				}
				if code != want {
					t.Fatalf("native Outlook-only doctor: exit %d: %s", code, stderr)
				}
			}
		})
	}
}

// Only a cache with mail or a calendar that sync reads counts, not any readable database. The
// missing-store cache lacks a mail store and has an events store; doctor doesn't load its records.
func TestDoctorNativeOutlookNeedsALayoutSyncReads(t *testing.T) {
	for variant, want := range map[string]bool{"unknown": false, "missing-store": true, "mail": true} {
		t.Run(variant, func(t *testing.T) {
			root := createdOWARoot(t)
			copyTree(t, filepath.Join("..", "..", "testdata", "outlook-owa-fixture", variant), filepath.Join(root, "Default"))
			rt := &runtime{outlookOn: true, outlookRoot: root}
			if got := rt.readableOutlookSource(); got != want {
				t.Fatalf("readable = %v, want %v", got, want)
			}
		})
	}
}

func TestDoctorRetriesACacheOutlookIsRewriting(t *testing.T) {
	root := createdOWARoot(t)
	copyTree(t, filepath.Join("..", "..", "testdata", "outlook-owa-calendar-local-fixture", "calendar"), filepath.Join(root, "Default"))
	old := outlookCensus
	t.Cleanup(func() { outlookCensus = old })
	for _, c := range []struct {
		failures int
		want     bool
	}{{outlookCensusAttempts - 1, true}, {outlookCensusAttempts, false}} {
		left := c.failures
		outlookCensus = func(dir string) (map[int64]int64, []indexeddb.Database, error) {
			if left > 0 {
				left--
				return nil, nil, errors.New("synthetic file replaced during the read")
			}
			return old(dir)
		}
		rt := &runtime{outlookOn: true, outlookRoot: root}
		if got := rt.readableOutlookSource(); got != c.want {
			t.Fatalf("%d failures: readable = %v, want %v", c.failures, got, c.want)
		}
	}
}

func TestDoctorForOneAccountNeedsTeamsAsSyncDoes(t *testing.T) {
	e := newEnv(t)
	e.root = filepath.Join(t.TempDir(), "missing-teams")
	root := outlookProfiles(t, "Main")
	if code, _, _ := e.run("--outlook-root", root, "--account", teamsAccount, "sync"); code == 0 {
		t.Fatal("sync --account passed without Teams")
	}
	if code, cs, stderr := doctorChecksFor(t, e, "--outlook-root", root, "--account", teamsAccount); code != 3 || cs["teams_installed"]["ok"] != false {
		t.Fatalf("doctor --account: exit %d: %v %s", code, cs, stderr)
	}
}
