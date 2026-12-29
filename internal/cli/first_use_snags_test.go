package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ourostack/m365crawl/internal/outlookmail"
)

func TestSearchFooterOnlyShowsApplicableCoverage(t *testing.T) {
	e := appEnv(t)
	for _, args := range [][]string{{"search", "zzzznomatch"}, {"search", "zzzznomatch", "--source", "chats"}} {
		code, out, stderr := e.run(append([]string{"--no-sync", "--format", "text"}, args...)...)
		if code != 0 {
			t.Fatalf("search: %d %s", code, stderr)
		}
		for _, unwanted := range []string{"app evidence: unknown", "media bytes not included for 0", "reference inspection not requested", "notes and documents coverage: unknown", "source  kind  status"} {
			if strings.Contains(out, unwanted) {
				t.Errorf("unhelpful footer %q: %s", unwanted, out)
			}
		}
	}
	m := jsonRun(t, e, "search", "zzzznomatch")
	if coverageOf(t, m)["state"] != "unknown" || m["media_coverage"].(map[string]any)["returned_messages"] != float64(0) || m["source_coverage"] == nil {
		t.Fatalf("JSON coverage changed: %v", m)
	}
	_, out, _ := e.run("--no-sync", "--format", "text", "search", "evidence", "--source", "chats")
	if !strings.Contains(out, "posted by an app (names an app): 1 of 2") || strings.Contains(out, "media bytes not included") || strings.Contains(out, "reference inspection not requested") {
		t.Errorf("a result that names an app keeps only that line: %s", out)
	}
	e.exec(`delete from message_app_current`)
	_, out, _ = e.run("--no-sync", "--format", "text", "search", "evidence", "--source", "chats")
	if !strings.Contains(out, "so whether they name an app is unknown") {
		t.Errorf("unknown app evidence hidden: %s", out)
	}
	seedNotesCLI(t, e)
	_, out, _ = e.run("--no-sync", "--format", "text", "search", "zzzznomatch")
	if !strings.Contains(out, "notes and documents coverage: registered") {
		t.Fatalf("registered optional source hidden: %s", out)
	}
}

func TestSearchFooterKeepsOptionalSourceDiagnostics(t *testing.T) {
	for _, coverage := range []*noteCoverage{
		{Scope: "registered_optional_sources", State: "unknown", Notices: []string{"synthetic notice"}},
		{Scope: "registered_optional_sources", State: "unknown", RefreshError: &syncError{Code: "db_error", Message: "synthetic failure"}},
	} {
		var out bytes.Buffer
		rt := newRuntime(context.Background(), &Globals{}, &out, &bytes.Buffer{})
		rt.cmd = "search"
		result := newList(nil, false)
		result.SourceCoverage = coverage
		if err := rt.renderText("search", result); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), "synthetic") || strings.Contains(out.String(), "source  kind  status") {
			t.Fatalf("diagnostic hidden: %s", out.String())
		}
	}
}

func TestSearchFooterWithOnlyMailResult(t *testing.T) {
	e := searchEnv(t)
	searchSeed(t, e, []outlookmail.Message{searchMsg(991, searchFInbox, "syntheticmailonly", searchDay(14, 22, 15))})
	code, out, stderr := e.run("--no-sync", "--format", "text", "search", "syntheticmailonly")
	if code != 0 || !strings.Contains(out, "syntheticmailonly") || strings.Contains(out, "app evidence: unknown") || strings.Contains(out, "media bytes not included for 0") {
		t.Fatalf("mail-only search: %d %s %s", code, out, stderr)
	}
}

func TestNotesMissingDirectoryReportsSourceNotArchive(t *testing.T) {
	e := newEnv(t)
	root := filepath.Join(t.TempDir(), "nonexistent")
	for _, format := range []string{"json", "text"} {
		code, out, stderr := e.run("--format", format, "notes", "sync", "--root", root)
		got := out + stderr
		if code != 1 || !strings.Contains(got, "OneNote index directory") || !strings.Contains(got, "notes sync --root") || strings.Contains(got, "free space") {
			t.Fatalf("%s: %d %s", format, code, got)
		}
	}
	if err := os.WriteFile(e.db, []byte("not an archive"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, _, stderr := e.run("notes", "sync", "--root", root)
	if code != 1 || !strings.Contains(stderr, "archive database error") || !strings.Contains(stderr, "free space") {
		t.Fatalf("actual archive failure concealed: %d %s", code, stderr)
	}
}
