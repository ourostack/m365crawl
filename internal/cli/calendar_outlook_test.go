package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ourostack/m365crawl/internal/calendar"
)

const teamsAccount = tenantA + "/" + userA

// outlookProfiles is a profiles directory holding the named fixture profiles: Main is the fixture
// store, Second the second profile's.
// outlookRoots remembers the profiles directory of each test that built one.
var outlookRoots = map[string]string{}

func outlookRootOf(t *testing.T, _ func(args ...string) (int, string, string)) string {
	return outlookRoots[t.Name()]
}

func outlookProfiles(t *testing.T, names ...string) string {
	t.Helper()
	root := createdOWARoot(t)
	for _, name := range names {
		src := "../../testdata/outlook-fixture/HxStore.hxd"
		if name != "Main" {
			src = "../../testdata/outlook-fixture/profile-two/HxStore.hxd"
		}
		b, err := os.ReadFile(src) //nolint:gosec // a committed fixture
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(root, name), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, name, "HxStore.hxd"), b, 0o600); err != nil { //nolint:gosec // a test temp dir
			t.Fatal(err)
		}
	}
	return root
}

// syncedWithOutlook is an archive that holds the Teams fixture and the named Outlook profiles.
// The returned run adds --outlook-root to every call.
func syncedWithOutlook(t *testing.T, names ...string) (*env, func(args ...string) (int, string, string)) {
	t.Helper()
	e := textEnv(t)
	root := outlookProfiles(t, names...)
	run := func(args ...string) (int, string, string) {
		return e.run(append([]string{"--outlook-root", root}, args...)...)
	}
	outlookRoots[t.Name()] = root
	if code, _, stderr := run("sync"); code != 0 {
		t.Fatalf("sync exit %d: %s", code, stderr)
	}
	return e, run
}

func agendaVia(t *testing.T, run func(args ...string) (int, string, string), args ...string) map[string]any {
	t.Helper()
	code, out, errOut := run(append([]string{"--no-sync", "calendar", "--limit", "200"}, args...)...)
	if code != 0 {
		t.Fatalf("calendar %v: exit %d: %s", args, code, errOut)
	}
	return decode(t, out)
}

func eventVia(t *testing.T, run func(args ...string) (int, string, string), ref string) map[string]any {
	t.Helper()
	code, out, errOut := run("--no-sync", "calendar", "event", ref)
	if code != 0 {
		t.Fatalf("calendar event %s: exit %d: %s", ref, code, errOut)
	}
	return decode(t, out)
}

func sourcesOf(it map[string]any) string { return strings.Join(asStrings(it["sources"]), ",") }

// itemBySubjectFrom is the item of the subject whose sources are exactly sources.
func itemBySubjectFrom(t *testing.T, m map[string]any, subject, sources string) map[string]any {
	t.Helper()
	for _, it := range items(t, m) {
		if it["subject"] == subject && sourcesOf(it) == sources {
			return it
		}
	}
	t.Fatalf("no %q from %s in %v", subject, sources, m)
	return nil
}

func subjectsBySources(t *testing.T, m map[string]any, sources, from string) []string {
	t.Helper()
	var out []string
	for _, it := range items(t, m) {
		if sourcesOf(it) == sources && it["start"].(string) >= from {
			out = append(out, it["subject"].(string))
		}
	}
	return out
}

func usageBody(t *testing.T, stderr string) map[string]any {
	t.Helper()
	e, _ := decode(t, stderr)["error"].(map[string]any)
	if e == nil {
		t.Fatalf("no error body: %s", stderr)
	}
	return e
}

func TestCalendarCoverageTextDistinguishesStaleTeamsFromOutlook(t *testing.T) {
	oldClock, oldZone := runtimeClock, displayZone
	displayZone = time.UTC
	runtimeClock = func() time.Time { return time.Date(2031, 3, 5, 12, 0, 0, 0, time.UTC) }
	t.Cleanup(func() { runtimeClock, displayZone = oldClock, oldZone })

	e, run := syncedWithOutlook(t, "Main")
	for d := 5; d < 19; d++ {
		e.exec(fmt.Sprintf(`insert or ignore into calendar_covered_days values('outlook','outlook/Main','2031-03-%02d','2031-03-05T12:00:00.000Z','2031-03-05T12:00:00.000Z')`, d))
	}
	today := agendaVia(t, run)
	if today["count"].(float64) == 0 {
		t.Fatalf("today's synthetic Outlook meetings are missing: %v", today)
	}
	if today["coverage_gap"] != true || !slices.Equal(asStrings(today["uncovered_days"]), []string{"2031-03-05"}) {
		t.Fatalf("the published machine gap still reports missing principal coverage: %v", today)
	}
	code, out, errOut := run("--format", "text", "--no-sync", "calendar")
	if code != 0 {
		t.Fatalf("today's text agenda: %d %s %s", code, out, errOut)
	}
	if strings.Contains(out, "no cached data covers") ||
		!strings.Contains(out, "the Teams calendar (0000…0001/0000…00a1) doesn't cover 2031-03-05; Outlook (Main) does") {
		t.Fatalf("today must distinguish stale Teams from Outlook coverage:\n%s", out)
	}
	if strings.Contains(out, tenantA) || strings.Contains(out, userA) {
		t.Fatalf("text coverage must use the short account format from calendar sources:\n%s", out)
	}

	twoWeeks := agendaVia(t, run, "--days", "14")
	uncovered := asStrings(twoWeeks["uncovered_days"])
	if twoWeeks["coverage_gap"] != true || len(uncovered) != 14 {
		t.Fatalf("the published machine gap still reports all 14 stale Teams days: %v", twoWeeks)
	}
	code, out, errOut = run("--format", "text", "--no-sync", "calendar", "--days", "14")
	if code != 0 || !strings.Contains(out, "the Teams calendar (0000…0001/0000…00a1) doesn't cover 14 days of this range, from 2031-03-05; Outlook (Main) does") ||
		strings.Contains(out, "no cached data covers") {
		t.Fatalf("the 14-day text agenda must name source gaps without counting Outlook-covered days as global gaps: %d %s %s", code, out, errOut)
	}
	e.exec(`insert into calendar_account_links(source,account_id,principal_id,method,linked_at) values('outlook','outlook/Main','` + teamsAccount + `','config','2031-03-05T12:00:00.000Z')`)
	code, out, errOut = run("--format", "text", "--no-sync", "calendar", "--days", "14", "--account", teamsAccount)
	if code != 0 || strings.Contains(out, "no cached data covers") ||
		!strings.Contains(out, "the Teams calendar (0000…0001/0000…00a1) doesn't cover 14 days") {
		t.Fatalf("linked sources retain individual gaps without a global no-data claim: %d %s %s", code, out, errOut)
	}
	linked := agendaVia(t, run, "--days", "14", "--account", teamsAccount)
	if linked["coverage_gap"] != false || linked["uncovered_days"] != nil {
		t.Fatalf("linked machine coverage remains unchanged: %v", linked)
	}
}

func TestCalendarCoverageTextWithNoSelectedSources(t *testing.T) {
	e := calEnv(t)
	e.exec(`delete from calendar_sources; delete from calendar_covered_days`)
	code, out, errOut := e.run("--format", "text", "--no-sync", "calendar", "--from", "2040-01-01", "--days", "2")
	if code != 0 || !strings.Contains(out, "no cached data covers 2 day(s) of this range: 2040-01-01, 2040-01-02") ||
		strings.Contains(out, "doesn't cover") {
		t.Fatalf("no source covers either day: %d %s %s", code, out, errOut)
	}
}

// An Outlook-only event says what it does not know and how complete the archive is for its days,
// and a Teams account filter leaves it out: the filter names a Teams account.
func TestCalendarOutlookOnlyEvents(t *testing.T) {
	_, run := syncedWithOutlook(t, "Main")
	m := agendaVia(t, run, "--from", "2023-11-20", "--to", "2023-11-26")
	for _, it := range items(t, m) {
		if sourcesOf(it) != "outlook" {
			continue
		}
		unknown := asStrings(it["unknown_fields"])
		if it["account_id"] != "outlook/Main" || len(unknown) == 0 || it["detail_level"] == nil {
			t.Fatalf("an Outlook-only item must name its account and what it does not know: %v", it)
		}
		if got := it["detail_level"] == "basic"; got != slices.Contains(unknown, "attendees") && got != slices.Contains(unknown, "body") {
			t.Fatalf("detail_level %v with unknown %v", it["detail_level"], unknown)
		}
	}
	if got := asStrings(m["unlinked_accounts"]); len(got) != 1 || got[0] != "outlook/Main" {
		t.Fatalf("unlinked_accounts %v", got)
	}
	// The envelope names the exact command to link the profile. Two Teams accounts are in the
	// archive, so the Teams account is a placeholder.
	if got := asStrings(m["unlinked_fix"]); len(got) != 1 {
		t.Fatalf("unlinked_fix %v", got)
	} else if words := attendeeCommandWords(t, got[0]); recoveryValue(words, "--outlook-profile") != "Main" ||
		recoveryValue(words, "--outlook-account") != "<tenantId>/<userId>" || recoveryValue(words, "--format") != "json" {
		t.Fatalf("unlinked fix changed its profile, placeholder or format: %q", words)
	}

	// The Teams account filter omits them, and with them the unlinked notice.
	teams := agendaVia(t, run, "--from", "2023-11-20", "--to", "2023-11-26", "--account", teamsAccount)
	for _, it := range items(t, teams) {
		if strings.Contains(sourcesOf(it), "outlook") {
			t.Fatalf("--account listed an unlinked Outlook event: %v", it)
		}
	}
	if teams["unlinked_accounts"] != nil || teams["unlinked_fix"] != nil {
		t.Fatalf("%v %v", teams["unlinked_accounts"], teams["unlinked_fix"])
	}

	// A range no source covers is a gap, and the text says which days and why.
	far := agendaVia(t, run, "--from", "2040-01-01", "--days", "3")
	if far["coverage_gap"] != true || len(asStrings(far["uncovered_days"])) != 3 || far["count"].(float64) != 0 {
		t.Fatalf("an uncovered range: %v", far)
	}
	code, out, errOut := run("--format", "text", "--no-sync", "calendar", "--from", "2040-01-01", "--days", "3")
	if code != 0 || !strings.Contains(out, "no cached data covers 3 day(s) of this range: 2040-01-01, 2040-01-02, 2040-01-03") {
		t.Fatalf("text: %d %s %s", code, out, errOut)
	}
}

// An agent reads id from an agenda item, as it does from every other command's items, and passes it
// to calendar event.
func TestCalendarItemIDResolves(t *testing.T) {
	_, run := syncedWithOutlook(t, "Main")
	its := agendaVia(t, run, "--from", "2031-03-05", "--days", "1")["items"].([]any)
	if len(its) == 0 {
		t.Fatal("no agenda items")
	}
	first := its[0].(map[string]any)
	id, ok := first["id"].(string)
	if !ok || id == "" || id != first["event_id"] {
		t.Fatalf("id %v, event_id %v", first["id"], first["event_id"])
	}
	ev := eventVia(t, run, id)
	if ev["id"] != id || ev["event_id"] != id || ev["subject"] != first["subject"] {
		t.Fatalf("calendar event %s: %v", id, ev)
	}
}

func TestCalendarOutlookGoldens(t *testing.T) {
	e, run := syncedWithOutlook(t, "Main")
	root := outlookRootOf(t, run)
	if root == "" {
		t.Fatal("the golden must normalize only its actual owned Outlook fixture root")
	}
	scrub := func(out string) string {
		return e.scrub(strings.ReplaceAll(out, root, "<outlook-root>"))
	}
	m := agendaVia(t, run, "--from", "2031-03-05", "--days", "1")
	item := itemBySubject(t, m, "Fixture all-day event")
	if item["detail_level"] != "basic" || sourcesOf(item) != "outlook" {
		t.Fatalf("%v", item)
	}
	b, err := json.MarshalIndent(item, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	checkGolden(t, "calendar_outlook_item.json", string(b)+"\n")

	for _, color := range []bool{false, true} {
		t.Setenv("CLICOLOR_FORCE", "")
		suffix := "plain"
		if color {
			suffix = "color"
			t.Setenv("CLICOLOR_FORCE", "1")
		}
		for name, args := range map[string][]string{
			"calendar_outlook":       {"calendar", "--from", "2023-11-21", "--days", "2", "--account", "outlook/Main"},
			"calendar_outlook_event": {"calendar", "event", item["event_id"].(string)},
		} {
			code, out, errOut := run(append([]string{"--format", "text", "--no-sync"}, args...)...)
			if code != 0 {
				t.Fatalf("%s: exit %d: %s", name, code, errOut)
			}
			checkGolden(t, name+"."+suffix, scrub(out))
		}
		code, out, errOut := run("--format", "text", "--no-sync", "calendar", "--from", "2023-11-21", "--days", "2")
		if code != 0 {
			t.Fatalf("exit %d: %s", code, errOut)
		}
		checkGolden(t, "calendar_outlook_unlinked."+suffix, scrub(out))
	}
}

func TestOutlookOnlyNote(t *testing.T) {
	for _, c := range []struct {
		sources, unknown []string
		want             string
	}{
		{[]string{"teams"}, []string{"attendees"}, ""},
		{[]string{"teams", "outlook"}, nil, ""},
		{[]string{"outlook"}, []string{"recurrence"}, "outlook is the only source of this event"},
		{[]string{"outlook"}, []string{"attendees", "short_join_url", "join_url", "body"}, "outlook is the only source of this event; not known: attendees, join link, body"},
		{[]string{"outlook"}, []string{"join_url"}, "outlook is the only source of this event; not known: join link"},
	} {
		if got := outlookOnlyNote(c.sources, c.unknown); got != c.want {
			t.Errorf("%v %v: %q", c.sources, c.unknown, got)
		}
	}
}

func TestLinkFixes(t *testing.T) {
	rt := &runtime{dbPath: "/synthetic/archive.db", outlookOn: true, outlookRoot: "/synthetic/Outlook"}
	if rt.linkFixes(nil, nil) != nil {
		t.Fatal("no unlinked account, no fix")
	}
	// With one Teams account in scope the hint names it; with two it keeps the placeholder.
	one := []calendar.AccountCoverage{{AccountID: teamsAccount}, {AccountID: "outlook/Main"}}
	if got := rt.linkFixes([]string{"outlook/Main"}, one); recoveryValue(attendeeCommandWords(t, got[0]), "--outlook-account") != teamsAccount {
		t.Fatal(got)
	}
	two := append(slices.Clone(one), calendar.AccountCoverage{AccountID: tenantA + "/other"})
	if got := rt.linkFixes([]string{"outlook/My Mail"}, two); len(got) != 1 {
		t.Fatal(got)
	} else if words := attendeeCommandWords(t, got[0]); recoveryValue(words, "--outlook-profile") != "My Mail" ||
		recoveryValue(words, "--outlook-account") != "<tenantId>/<userId>" {
		t.Fatal(words)
	}
	if got := shellWord("Main"); got != "Main" {
		t.Fatal(got)
	}
	for in, want := range map[string]string{"": "''", "My Profile": "'My Profile'", "it's": `'it'\''s'`} {
		if got := shellWord(in); got != want {
			t.Errorf("%q: %q", in, got)
		}
	}
}

// A link merges the twins of the two fixtures, names the Teams account's tenant and user on the
// events only Outlook holds, keeps their old ids resolving, and can be undone.
func TestOutlookLinkMergesAgenda(t *testing.T) {
	_, run := syncedWithOutlook(t, "Main")
	const window = "2023-11-20"
	before := agendaVia(t, run, "--from", window, "--to", "2023-11-26")
	standups := 0
	for _, it := range items(t, before) {
		if it["subject"] == "Fixture standup" && it["start"] == "2023-11-22T18:00:00Z" {
			standups++
		}
	}
	if standups != 3 { // two Teams accounts and the unlinked Outlook profile
		t.Fatalf("%d standups before the link", standups)
	}
	old := agendaVia(t, run, "--from", "2031-03-05", "--days", "1")
	oldID := itemBySubject(t, old, "Fixture all-day event")["event_id"].(string)
	if oldID == "" {
		t.Fatal("no id")
	}
	oldTwinID := itemBySubjectFrom(t, before, "Fixture planning review", "outlook")["event_id"].(string)

	// A range only Outlook covers: the person's gap is the days neither source covers.
	const far = "2031-03-05"
	uncovered := func(account string) []string {
		return asStrings(agendaVia(t, run, "--from", far, "--days", "7", "--account", account)["uncovered_days"])
	}
	teamsWindow := asStrings(agendaVia(t, run, "--from", window, "--to", "2023-11-26", "--account", teamsAccount)["uncovered_days"])
	teamsOnly, outlookOnly := uncovered(teamsAccount), uncovered("outlook/Main")
	if len(teamsOnly) != 7 || len(outlookOnly) == 0 || len(outlookOnly) >= 7 {
		t.Fatalf("teams %v, outlook %v", teamsOnly, outlookOnly)
	}

	code, _, errOut := run("sync", "--outlook-account", teamsAccount)
	if code != 0 {
		t.Fatalf("link: exit %d: %s", code, errOut)
	}
	if got := uncovered(teamsAccount); !slices.Equal(got, outlookOnly) {
		t.Fatalf("after the link the gap is %v, want Outlook's %v", got, outlookOnly)
	}
	m := agendaVia(t, run, "--from", window, "--to", "2023-11-26", "--account", teamsAccount)
	if m["unlinked_accounts"] != nil || m["unlinked_fix"] != nil {
		t.Fatalf("a linked profile is not unlinked: %v", m["unlinked_accounts"])
	}
	// Linked twins are one item with both sources, and the fields only one source had are said.
	merged := 0
	for _, it := range items(t, m) {
		if sourcesOf(it) != "teams,outlook" {
			continue
		}
		merged++
		if it["account_id"] != teamsAccount || it["filled_fields"] == nil {
			t.Fatalf("a merged twin: %v", it)
		}
	}
	if merged != 4 {
		t.Fatalf("%d merged twins, want the fixtures' 4 in the window", merged)
	}
	// A linked twin keeps every attendee either copy holds: Teams lists six, the shorter Outlook list
	// holds three of them, and the Outlook copy is the newer one, so its answer for Sam stands.
	review := itemBySubjectFrom(t, m, "Fixture planning review", "teams,outlook")
	if review["attendee_count"] != float64(6) {
		t.Fatalf("the agenda must show the union of both lists: %v", review["attendee_count"])
	}
	ev := eventVia(t, run, review["event_id"].(string))
	responses := map[string]string{}
	for _, a := range ev["attendees"].([]any) {
		a := a.(map[string]any)
		responses[a["address"].(string)] = a["response"].(string)
	}
	if len(responses) != 6 || responses["sam@example.invalid"] != "accepted" || responses["casey@example.invalid"] != "declined" ||
		responses["jordan@example.invalid"] != "tentative" || responses["room-alpha@example.invalid"] != "accepted" {
		t.Fatalf("the merged attendees: %v", responses)
	}
	pacific := itemBySubjectFrom(t, m, "Fixture pacific sync", "teams,outlook")
	if pacific["attendee_count"] != float64(4) {
		t.Fatalf("a Teams copy without a list leaves the Outlook list whole: %v", pacific["attendee_count"])
	}
	standups = 0
	for _, it := range items(t, m) {
		if it["subject"] == "Fixture standup" && it["start"] == "2023-11-22T18:00:00Z" {
			standups++
		}
	}
	if standups != 1 {
		t.Fatalf("%d standups after the link", standups)
	}
	if got := asStrings(m["uncovered_days"]); m["coverage_gap"] != true || len(got) != 1 || !slices.Equal(got, teamsWindow) {
		t.Fatalf("coverage: %v %v, want the Teams account's own %v", m["coverage_gap"], got, teamsWindow)
	}
	if got := subjectsBySources(t, m, "outlook", window); len(got) != 0 {
		t.Fatalf("an Outlook-only event in a window of twins: %v", got)
	}

	// An event only Outlook holds now belongs to the Teams account, and its old id still opens it.
	after := agendaVia(t, run, "--from", "2031-03-05", "--days", "1", "--account", teamsAccount)
	moved := itemBySubject(t, after, "Fixture all-day event")
	if sourcesOf(moved) != "outlook" || moved["account_id"] != teamsAccount || moved["event_id"] == oldID {
		t.Fatalf("%v", moved)
	}
	for _, id := range []string{oldID, oldTwinID} {
		ev := eventVia(t, run, id)
		if ev["account_id"] != teamsAccount || ev["tenant_id"] != tenantA || ev["user_id"] != userA {
			t.Fatalf("%s: %v", id, ev)
		}
	}
	if eventVia(t, run, oldID)["event_id"] != moved["event_id"] {
		t.Fatal("the old id opens another event")
	}

	// The link stays without the flag, and is undone with none; undoing it twice is not an error.
	if code, _, errOut = run("sync"); code != 0 {
		t.Fatal(errOut)
	}
	if again := agendaVia(t, run, "--from", window, "--to", "2023-11-26"); again["unlinked_accounts"] != nil {
		t.Fatalf("the link was lost: %v", again["unlinked_accounts"])
	}
	for range 2 {
		if code, _, errOut = run("sync", "--outlook-account", "none"); code != 0 {
			t.Fatalf("unlink: exit %d: %s", code, errOut)
		}
	}
	undone := agendaVia(t, run, "--from", window, "--to", "2023-11-26")
	if got := asStrings(undone["unlinked_accounts"]); len(got) != 1 {
		t.Fatalf("after none: %v", got)
	}
	for _, it := range items(t, undone) {
		if len(asStrings(it["sources"])) > 1 {
			t.Fatalf("an unlinked twin stayed merged: %v", it)
		}
	}
}

// A link that cannot work is a usage error before anything is merged, and says how to fix it.
func TestOutlookLinkUsageErrors(t *testing.T) {
	_, run := syncedWithOutlook(t, "Main", "Second")
	for _, c := range []struct {
		name string
		args []string
		fix  string
	}{
		{"unknown Teams account", []string{"sync", "--outlook-profile", "Main", "--outlook-account", "00000000-0000-4000-8000-0000000000ff/00000000-0000-4000-8000-0000000000ff"}, "Name a Teams account"},
		{"not an account", []string{"sync", "--outlook-profile", "Main", "--outlook-account", "teams-me"}, "whoami"},
		{"which profile", []string{"sync", "--outlook-account", teamsAccount}, "one of: Main, Second"},
		{"unknown profile", []string{"sync", "--outlook-profile", "Nope", "--outlook-account", teamsAccount}, "one of: Main, Second"},
		{"profile alone", []string{"sync", "--outlook-profile", "Main"}, ""},
		{"with a Teams filter", []string{"--account", teamsAccount, "sync", "--outlook-profile", "Main", "--outlook-account", teamsAccount}, "Drop --account"},
		{"on a read", []string{"--no-sync", "calendar", "--outlook-profile", "Main", "--outlook-account", "teams-me"}, "whoami"},
	} {
		t.Run(c.name, func(t *testing.T) {
			code, stdout, stderr := run(c.args...)
			if code != 2 {
				t.Fatalf("exit %d, want 2: %s %s", code, stdout, stderr)
			}
			body := usageBody(t, stderr)
			if body["code"] != "usage" || !strings.Contains(body["fix"].(string), c.fix) {
				t.Fatalf("%v", body)
			}
		})
	}
	// A refused link still reports the sync that ran before it.
	code, stdout, _ := run("sync", "--outlook-account", teamsAccount)
	if code != 2 || decode(t, stdout)["status"] == nil {
		t.Fatalf("the report of a sync whose link was refused: %d %s", code, stdout)
	}
	// Nothing was linked by any of them.
	if m := agendaVia(t, run, "--from", "2023-11-20", "--days", "3"); len(asStrings(m["unlinked_accounts"])) != 2 {
		t.Fatalf("%v", m["unlinked_accounts"])
	}
}

func TestOutlookLinkNeedsOutlookOn(t *testing.T) {
	e := textEnv(t)
	for _, args := range [][]string{
		{"sync", "--outlook-account", teamsAccount},
		{"sync", "--outlook-account", teamsAccount, "--outlook-root", "none"},
	} {
		code, _, stderr := e.run(args...)
		if code != 2 || !strings.Contains(usageBody(t, stderr)["fix"].(string), "--outlook-root DIR") {
			t.Fatalf("%v: %d %s", args, code, stderr)
		}
	}
	// M365CRAWL_OUTLOOK=1 is ignored beside a Teams root, so the link is refused there too.
	t.Setenv("M365CRAWL_OUTLOOK", "1")
	if code, _, _ := e.run("sync", "--outlook-account", teamsAccount); code != 2 {
		t.Fatalf("exit %d", code)
	}
}

// Two profiles under one root: only the one that is linked merges. The other stays its own
// principal, is named as unlinked, and cannot be given the same Teams account.
func TestTwoProfilesLinkOnlyOne(t *testing.T) {
	_, run := syncedWithOutlook(t, "Main", "Second")
	if code, _, errOut := run("sync", "--outlook-profile", "Main", "--outlook-account", teamsAccount); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	m := agendaVia(t, run, "--from", "2023-11-20", "--to", "2032-01-01")
	if got := asStrings(m["unlinked_accounts"]); len(got) != 1 || got[0] != "outlook/Second" {
		t.Fatalf("unlinked_accounts %v", got)
	}
	if got := asStrings(m["unlinked_fix"]); len(got) != 1 {
		t.Fatalf("unlinked_fix %v", got)
	} else if words := attendeeCommandWords(t, got[0]); recoveryValue(words, "--outlook-profile") != "Second" ||
		recoveryValue(words, "--outlook-account") == "" {
		t.Fatalf("unlinked fix lost profile/principal: %q", words)
	}
	var second []string
	for _, it := range items(t, m) {
		if it["account_id"] == "outlook/Second" {
			second = append(second, sourcesOf(it))
		}
	}
	if len(second) != 2 || second[0] != "outlook" {
		t.Fatalf("the second profile's events: %v", second)
	}
	mine := agendaVia(t, run, "--from", "2023-11-20", "--to", "2032-01-01", "--account", teamsAccount)
	for _, it := range items(t, mine) {
		if it["account_id"] == "outlook/Second" || it["subject"] == "Fixture second profile event" {
			t.Fatalf("the unlinked profile reached the account: %v", it)
		}
	}
	code, _, stderr := run("sync", "--outlook-profile", "Second", "--outlook-account", teamsAccount)
	if code != 2 || !strings.Contains(usageBody(t, stderr)["message"].(string), "already has the outlook account outlook/Main") {
		t.Fatalf("%d %s", code, stderr)
	}
	// "none" with no profile named ends every link.
	if code, _, stderr = run("sync", "--outlook-account", "none"); code != 0 {
		t.Fatal(stderr)
	}
	if got := agendaVia(t, run, "--from", "2023-11-20", "--days", "1")["unlinked_accounts"]; len(asStrings(got)) != 2 {
		t.Fatalf("%v", got)
	}
}

// Linking from a read command applies on its implicit sync even when the archive is fresh, and a
// link already in place does not ask for another sync.
func TestOutlookLinkOnARead(t *testing.T) {
	e, run := syncedWithOutlook(t, "Main")
	link := []string{"--outlook-account", teamsAccount}
	code, out, errOut := run(append(link, "--max-age", "1h", "calendar", "--from", "2023-11-20", "--days", "1", "--account", teamsAccount)...)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if synced, _ := decode(t, out)["synced"].(map[string]any); synced == nil {
		t.Fatalf("a read with a link pending did not sync: %s", out)
	}
	_, out, _ = run(append(link, "--max-age", "1h", "calendar", "--from", "2023-11-20", "--days", "1", "--account", teamsAccount)...)
	if synced, _ := decode(t, out)["synced"].(map[string]any); synced != nil {
		t.Fatalf("a link in place synced again: %s", out)
	}
	// A refused link on a read is a usage error, not a warning on a result.
	code, _, errOut = run("--max-age", "1h", "--outlook-account", "00000000-0000-4000-8000-0000000000ff/00000000-0000-4000-8000-0000000000ff", "--outlook-profile", "Main", "calendar")
	if code != 2 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	// With the profile named, none is judged for that profile.
	if code, _, errOut = run("--max-age", "1h", "--outlook-account", "none", "--outlook-profile", "Main", "calendar", "--days", "1"); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if code, _, errOut = run("--max-age", "1h", "--outlook-account", "none", "calendar", "--days", "1"); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	_ = e
}

// The first command on a machine may carry the link: the sync it runs creates the Teams account.
func TestOutlookLinkOnTheFirstRun(t *testing.T) {
	e := textEnv(t)
	root := outlookProfiles(t, "Main")
	code, out, errOut := e.run("--outlook-root", root, "--outlook-account", teamsAccount, "calendar", "--from", "2023-11-20", "--days", "1", "--account", teamsAccount)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	m := decode(t, out)
	if m["unlinked_accounts"] != nil || len(items(t, m)) == 0 {
		t.Fatalf("%v", m)
	}
}

// The Teams twin that Teams marked gone is hidden after the link, unless the Outlook copy was
// edited after the removal.
func TestOutlookLinkTeamsRemovedTwinHidden(t *testing.T) {
	e, run := syncedWithOutlook(t, "Main")
	if code, _, errOut := run("sync", "--outlook-account", teamsAccount); code != 0 {
		t.Fatal(errOut)
	}
	window := []string{"--from", "2023-11-20", "--to", "2023-11-26", "--account", teamsAccount}
	const standup = "Fixture standup"
	has := func(m map[string]any, start string) map[string]any {
		for _, it := range items(t, m) {
			if it["subject"] == standup && it["start"] == start {
				return it
			}
		}
		return nil
	}
	const start = "2023-11-22T18:00:00Z"
	if has(agendaVia(t, run, window...), start) == nil {
		t.Fatal("the twin is not listed before the removal")
	}
	remove := func(at string) {
		e.exec(`update calendar_source_events set removed_at='` + at + `' where source='teams' and account_id='` + teamsAccount + `' and ical_uid like '%07e70b16%' and start_at like '2023-11-22T18:00:00%'`)
	}
	// Outlook's copy was last edited on 2023-11-14 10:00: a removal before that does not hide it.
	remove("2023-11-14T09:30:00.000Z")
	if has(agendaVia(t, run, window...), start) == nil {
		t.Fatal("a removal older than Outlook's copy hid the event")
	}
	remove("2040-01-01T00:00:00.000Z")
	if it := has(agendaVia(t, run, window...), start); it != nil {
		t.Fatalf("a removed Teams twin still shows: %v", it)
	}
	it := has(agendaVia(t, run, append(window, "--include-removed")...), start)
	if it == nil || it["removed"] != true || strings.Join(asStrings(it["removed_by"]), ",") != "teams" {
		t.Fatalf("--include-removed: %v", it)
	}
}

// An id printed while the profile was linked still opens its event after the link ends.
func TestOutlookIDsSurviveAnUnlink(t *testing.T) {
	_, run := syncedWithOutlook(t, "Main")
	if code, _, errOut := run("sync", "--outlook-account", teamsAccount); code != 0 {
		t.Fatal(errOut)
	}
	linked := agendaVia(t, run, "--from", "2031-03-05", "--days", "1", "--account", teamsAccount)
	linkedID := itemBySubject(t, linked, "Fixture all-day event")["event_id"].(string)
	if code, _, errOut := run("sync", "--outlook-account", "none"); code != 0 {
		t.Fatal(errOut)
	}
	ev := eventVia(t, run, linkedID)
	if ev["account_id"] != "outlook/Main" || ev["subject"] != "Fixture all-day event" || ev["event_id"] == linkedID {
		t.Fatalf("%v", ev)
	}
	// A twin's id from the linked time is still the Teams event's own id.
	twin := itemBySubject(t, agendaVia(t, run, "--from", "2023-11-20", "--days", "1", "--account", teamsAccount), "Fixture planning review")
	if got := eventVia(t, run, twin["event_id"].(string)); got["account_id"] != teamsAccount {
		t.Fatalf("%v", got)
	}
}

// A link whose profile directory is gone is ended by name, and the reads after that do not sync
// again for it.
func TestOutlookUnlinkOfAVanishedProfile(t *testing.T) {
	_, run := syncedWithOutlook(t, "Main", "Second")
	if code, _, errOut := run("sync", "--outlook-profile", "Main", "--outlook-account", teamsAccount); code != 0 {
		t.Fatal(errOut)
	}
	// run() fixes the root, so the profile is removed through the same directory.
	root := outlookRootOf(t, run)
	if err := os.RemoveAll(filepath.Join(root, "Main")); err != nil { //nolint:gosec // a test temp dir
		t.Fatal(err)
	}
	args := []string{"--outlook-account", "none", "--outlook-profile", "Main"}
	if code, _, errOut := run(append([]string{"--max-age", "1h"}, append(args, "calendar", "--days", "1")...)...); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	_, out, _ := run(append([]string{"--max-age", "1h"}, append(args, "calendar", "--days", "1")...)...)
	if decode(t, out)["synced"] != nil {
		t.Fatalf("a read synced again for a link that is gone: %s", out)
	}
	// Main's events stay in the archive, so it is listed again as an unlinked account.
	m := agendaVia(t, run, "--from", "2023-11-20", "--days", "1")
	if got := asStrings(m["unlinked_accounts"]); len(got) != 2 {
		t.Fatalf("%v", got)
	}
	m = agendaVia(t, run, "--from", "2023-11-20", "--days", "1", "--account", teamsAccount)
	if m["unlinked_accounts"] != nil {
		t.Fatalf("%v", m["unlinked_accounts"])
	}
}

// --max-age 0 turns the implicit sync off, so a link that still has to be applied cannot be, and
// the error says how to apply it.
func TestOutlookLinkWithMaxAgeZero(t *testing.T) {
	_, run := syncedWithOutlook(t, "Main")
	code, _, stderr := run("--max-age", "0", "--outlook-profile", "Main", "--outlook-account", teamsAccount, "calendar", "--days", "1")
	body := usageBody(t, stderr)
	if code != 2 || !strings.Contains(body["fix"].(string), "sync --outlook-profile Main --outlook-account "+teamsAccount) {
		t.Fatalf("%d %v", code, body)
	}
	if code, _, errOut := run("sync", "--outlook-account", teamsAccount); code != 0 {
		t.Fatal(errOut)
	}
	if code, _, errOut := run("--no-sync", "--outlook-account", teamsAccount, "calendar", "--days", "1"); code != 0 {
		t.Fatalf("a link already in place: exit %d: %s", code, errOut)
	}
	// With no archive at all there is nothing pending to refuse.
	fresh := textEnv(t)
	if code, _, errOut := fresh.run("--no-sync", "--outlook-root", "none", "calendar", "--days", "1"); code != 0 {
		t.Fatal(errOut)
	}
}

// An ambient M365CRAWL_OUTLOOK_ACCOUNT never breaks a command that neither syncs nor reads the
// calendar, and with the Outlook source off it is a warning where a flag would be an error.
func TestOutlookAccountEnvironment(t *testing.T) {
	e := textEnv(t)
	e.sync()
	t.Setenv("M365CRAWL_OUTLOOK_ACCOUNT", "not-an-account")
	for _, cmd := range [][]string{{"whoami"}, {"status"}, {"--version"}} {
		if code, _, errOut := e.run(append([]string{"--no-sync"}, cmd...)...); code != 0 {
			t.Fatalf("%v: exit %d: %s", cmd, code, errOut)
		}
	}
	code, out, errOut := e.run("--no-sync", "calendar", "--days", "1")
	if code != 0 || !strings.Contains(errOut, "needs the Outlook source") || decode(t, out)["items"] == nil {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if code, _, _ = e.run("--no-sync", "calendar", "event", "ev_x", "--outlook-account", "a-flag"); code != 2 {
		t.Fatalf("calendar event: exit %d", code)
	}
	// The same value as a flag is a mistake, and with Outlook on a bad value is one either way.
	if code, _, _ = e.run("--no-sync", "--outlook-account", "a-flag", "calendar"); code != 2 {
		t.Fatalf("exit %d", code)
	}
	if code, _, _ = e.run("--no-sync", "--outlook-root", outlookProfiles(t, "Main"), "calendar"); code != 2 {
		t.Fatalf("exit %d", code)
	}
}

// A linked twin keeps what only Teams knows about its meeting: the join link, the chat id (and with
// it the recordings), the online flag and every room, and says which fields the Outlook copy replaced.
// The Outlook fixture's twins deliberately disagree on three things: the rich meeting names one room
// and carries no online flag, and the standups carry an Outlook join link of their own.
func TestOutlookLinkKeepsTheTeamsMeeting(t *testing.T) {
	_, run := syncedWithOutlook(t, "Main")
	window := []string{"--from", "2023-11-20", "--to", "2023-11-26", "--account", teamsAccount}
	teamsOnly := agendaVia(t, run, window...)
	if code, _, errOut := run("sync", "--outlook-account", teamsAccount); code != 0 {
		t.Fatalf("link: exit %d: %s", code, errOut)
	}
	linked := agendaVia(t, run, window...)
	roomNames := func(it map[string]any) []string {
		var out []string
		for _, r := range it["rooms"].([]any) {
			out = append(out, r.(map[string]any)["name"].(string))
		}
		slices.Sort(out)
		return out
	}
	compared := 0
	for _, it := range items(t, linked) {
		if sourcesOf(it) != "teams,outlook" {
			continue
		}
		compared++
		var before map[string]any
		for _, b := range items(t, teamsOnly) {
			if b["subject"] == it["subject"] && b["start"] == it["start"] && sourcesOf(b) == "teams" {
				before = b
			}
		}
		if before == nil {
			t.Fatalf("no Teams-only copy of %v", it["subject"])
		}
		if before["join_url"] != nil { // Teams states the meeting: the Outlook copy may not change it
			for _, k := range []string{"join_url", "short_join_url", "meeting_chat_id", "is_online_meeting", "recording_count"} {
				if before[k] != it[k] {
					t.Errorf("%v %s: Teams-only %v, linked %v", it["subject"], k, before[k], it[k])
				}
			}
			if before["meeting_chat_id"] == nil {
				t.Errorf("%v: the Teams fixture has no chat id to keep", it["subject"])
			}
		}
		if before["rooms"] != nil {
			if want, got := roomNames(before), roomNames(it); !slices.Equal(want, got) {
				t.Errorf("%v rooms: Teams-only %v, linked %v", it["subject"], want, got)
			}
		}
	}
	if compared != 4 {
		t.Fatalf("%d twins compared, want 4", compared)
	}
	review := itemBySubjectFrom(t, linked, "Fixture planning review", "teams,outlook")
	if got := roomNames(review); !slices.Equal(got, []string{"Fixture Room Alpha", "Fixture Room Beta"}) {
		t.Fatalf("rooms: %v", got)
	}
	standups := 0
	for _, it := range items(t, linked) {
		if it["subject"] == "Fixture standup" && sourcesOf(it) == "teams,outlook" {
			standups++
			if strings.Contains(it["join_url"].(string), "/fixture/join/0005") {
				t.Errorf("the Outlook join link replaced Teams': %v", it["join_url"])
			}
		}
	}
	if standups == 0 {
		t.Fatal("no linked standups")
	}
	recordings := 0
	for _, it := range items(t, linked) {
		if n, ok := it["recording_count"].(float64); ok {
			recordings += int(n)
		}
	}
	if recordings == 0 {
		t.Fatal("the fixture holds recordings for the standups; none attached")
	}
	// The replaced fields are said, with the source whose value stands.
	over := map[string]string{}
	for _, o := range review["overridden_fields"].([]any) {
		o := o.(map[string]any)
		over[o["field"].(string)] = o["from"].(string)
	}
	if _, ok := over["organizer"]; ok || over["location"] != "outlook" || over["is_online_meeting"] != "teams" {
		t.Fatalf("overridden_fields: %v", over)
	}
	if _, ok := over["time_zone"]; ok {
		t.Fatalf("Teams' PacificSt and Outlook's Pacific Standard Time are one zone, not an override: %v", over)
	}
	if _, ok := over["join_url"]; ok {
		t.Fatalf("the rich meeting's Outlook copy has no join link, so none was replaced: %v", over)
	}
	ev := eventVia(t, run, review["event_id"].(string))
	if ev["overridden_fields"] == nil {
		t.Fatal("calendar event lacks overridden_fields")
	}
}
