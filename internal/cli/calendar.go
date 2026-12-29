package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ourostack/m365crawl/internal/calendar"
	"github.com/ourostack/m365crawl/internal/errs"
	"github.com/ourostack/m365crawl/internal/store"
	"github.com/ourostack/m365crawl/internal/syncer"
	"github.com/ourostack/m365crawl/internal/transcripts"
)

// rangeFix is the usage fix for an unsigned duration given as a calendar bound.
const rangeFix = "calendar offsets are signed: +7d is a week ahead, -7d a week back."

var signedOffset = regexp.MustCompile(`^([+-])(\d+(?:\.\d+)?)([dwhm])$`)

// parseRange reads a --from or --to value: today, yesterday, tomorrow, YYYY-MM-DD (midnight in
// loc), RFC3339, or a signed offset from now (+3d, -1d, +2w, +90m, +2h). An unsigned duration such
// as 7d is a usage error, because --since reads it as "back" and accepting it here would mislead.
func parseRange(flag, s string, now time.Time, loc *time.Location) (time.Time, error) {
	local := now.In(loc)
	midnight := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, loc)
	switch s {
	case "today":
		return midnight, nil
	case "yesterday":
		return midnight.AddDate(0, 0, -1), nil
	case "tomorrow":
		return midnight.AddDate(0, 0, 1), nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.In(loc), nil
	}
	if t, err := time.ParseInLocation("2006-01-02", s, loc); err == nil {
		return t, nil
	}
	if m := signedOffset.FindStringSubmatch(s); m != nil {
		n, err := strconv.ParseFloat(m[2], 64)
		if err == nil {
			unit := map[string]time.Duration{"m": time.Minute, "h": time.Hour, "d": 24 * time.Hour, "w": 7 * 24 * time.Hour}[m[3]]
			d := time.Duration(n * float64(unit))
			if m[1] == "-" {
				d = -d
			}
			return now.Add(d).In(loc), nil
		}
	}
	c := errs.Usage(fmt.Sprintf("%s: cannot read %q as a calendar time", flag, s))
	c.Fix = "Use today, yesterday, tomorrow, YYYY-MM-DD, RFC3339, or a signed offset such as +3d, -1d, +2w or +90m."
	if relativeDur.MatchString(s) {
		c.Message = fmt.Sprintf("%s: %q is an unsigned duration", flag, s)
		c.Fix = rangeFix
	}
	return time.Time{}, c
}

// calendarRoom is one place an event is held.
type calendarRoom struct {
	Name         string   `json:"name"`
	Kind         string   `json:"kind"`
	LocationType string   `json:"location_type,omitempty"`
	Address      string   `json:"address,omitempty"`
	Latitude     *float64 `json:"latitude,omitempty"`
	Longitude    *float64 `json:"longitude,omitempty"`
	Stale        bool     `json:"stale,omitempty"`
}

// filledField says a schedule field was taken from another source's row than the one the event is
// based on, and when that source held it.
type filledField struct {
	Field string    `json:"field"`
	From  string    `json:"from"`
	AsOf  time.Time `json:"as_of,omitzero"`
}

// overriddenField says both copies of an event stated a field with different values, and which
// source the merged value came from ("union" for a merged list).
type overriddenField struct {
	Field string    `json:"field"`
	From  string    `json:"from"`
	AsOf  time.Time `json:"as_of,omitzero"`
}

// calendarItem is one event of the agenda. A known flag is printed true or false; an unknown flag
// has no key and its name is in unknown_fields. An empty string that is not named in unknown_fields
// means known and empty. id is event_id under the name every other item uses, so an agent can pass
// items[].id to calendar event.
type calendarItem struct {
	ID                 string            `json:"id"`
	EventID            string            `json:"event_id"`
	EventKey           string            `json:"event_key"`
	AccountID          string            `json:"account_id"`
	TenantID           string            `json:"tenant_id,omitempty"`
	UserID             string            `json:"user_id,omitempty"`
	Sources            []string          `json:"sources"`
	ICalUID            string            `json:"ical_uid,omitempty"`
	SeriesKey          string            `json:"series_key,omitempty"`
	EventType          string            `json:"event_type,omitempty"`
	Subject            string            `json:"subject,omitempty"`
	Start              time.Time         `json:"start"`
	End                time.Time         `json:"end"`
	StartLocal         string            `json:"start_local,omitempty"`
	EndLocal           string            `json:"end_local,omitempty"`
	AllDay             *bool             `json:"all_day,omitempty"`
	StartDate          string            `json:"start_date,omitempty"`
	EndDate            string            `json:"end_date,omitempty"`
	TimeZone           string            `json:"time_zone,omitempty"`
	TimeZoneIANA       string            `json:"time_zone_iana,omitempty"`
	Status             string            `json:"status"`
	Cancelled          *bool             `json:"cancelled,omitempty"`
	Response           string            `json:"response,omitempty"`
	ShowAs             string            `json:"show_as,omitempty"`
	IsOrganizer        *bool             `json:"is_organizer,omitempty"`
	IsPrivate          *bool             `json:"is_private,omitempty"`
	OrganizerName      string            `json:"organizer_name,omitempty"`
	OrganizerAddress   string            `json:"organizer_address,omitempty"`
	IsOnlineMeeting    *bool             `json:"is_online_meeting,omitempty"`
	JoinURL            string            `json:"join_url,omitempty"`
	ShortJoinURL       string            `json:"short_join_url,omitempty"`
	DialInConferenceID string            `json:"dial_in_conference_id,omitempty"`
	DialInTollNumber   string            `json:"dial_in_toll_number,omitempty"`
	MeetingChatID      string            `json:"meeting_chat_id,omitempty"`
	Location           string            `json:"location,omitempty"`
	Rooms              []calendarRoom    `json:"rooms,omitempty"`
	RoomsAsOf          time.Time         `json:"rooms_as_of,omitzero"`
	AttendeeCount      *int              `json:"attendee_count,omitempty"`
	HasAttachments     *bool             `json:"has_attachments,omitempty"`
	BodyPreview        string            `json:"body_preview,omitempty"`
	HasRecap           bool              `json:"has_recap,omitempty"`
	ActionItemCount    int               `json:"action_item_count,omitempty"`
	RecordingCount     int               `json:"recording_count,omitempty"`
	DetailLevel        string            `json:"detail_level"`
	DetailAsOf         time.Time         `json:"detail_as_of,omitzero"`
	LastModified       time.Time         `json:"last_modified,omitzero"`
	Removed            bool              `json:"removed,omitempty"`
	RemovedBy          []string          `json:"removed_by,omitempty"`
	UnknownFields      []string          `json:"unknown_fields,omitempty"`
	FilledFields       []filledField     `json:"filled_fields,omitempty"`
	OverriddenFields   []overriddenField `json:"overridden_fields,omitempty"`
}

func triPtr(t calendar.Tri) *bool {
	if !t.Known() {
		return nil
	}
	b := t.Is(true)
	return &b
}

// calendarStatus is cancelled, declined or confirmed.
func calendarStatus(e calendar.Event) string {
	switch {
	case e.Cancelled.Is(true):
		return "cancelled"
	case e.Response == "declined":
		return "declined"
	}
	return "confirmed"
}

func strs[T ~string](in []T) []string {
	var out []string
	for _, s := range in {
		out = append(out, string(s))
	}
	return out
}

func localTime(t time.Time, iana string) string {
	if t.IsZero() || iana == "" {
		return ""
	}
	loc, err := time.LoadLocation(iana)
	if err != nil {
		return ""
	}
	return t.In(loc).Format(time.RFC3339)
}

// itemOf renders one agenda row.
func itemOf(r store.CalendarRow) calendarItem {
	e := r.Event
	it := calendarItem{
		ID: r.EventID, EventID: r.EventID, EventKey: r.Key, AccountID: r.Principal, Sources: strs(r.Sources),
		ICalUID: e.ICalUID, SeriesKey: e.SeriesKey, EventType: e.EventType, Subject: e.Subject,
		Start: e.Start.UTC(), End: e.End.UTC(), StartLocal: localTime(e.Start, e.TimeZoneIANA), EndLocal: localTime(e.End, e.TimeZoneIANA),
		AllDay: triPtr(e.AllDay), StartDate: e.StartDate, EndDate: e.EndDate, TimeZone: e.TimeZone, TimeZoneIANA: e.TimeZoneIANA,
		Status: calendarStatus(e), Cancelled: triPtr(e.Cancelled), Response: e.Response, ShowAs: e.ShowAs,
		IsOrganizer: triPtr(e.IsOrganizer), IsPrivate: triPtr(e.IsPrivate), OrganizerName: e.Organizer, OrganizerAddress: e.OrganizerAddress,
		IsOnlineMeeting: triPtr(e.IsOnlineMeeting), JoinURL: e.OnlineMeetingURL, ShortJoinURL: e.ShortJoinURL,
		DialInConferenceID: e.DialInConferenceID, DialInTollNumber: e.DialInTollNumber, MeetingChatID: e.TeamsThreadID,
		Location: e.Location, HasAttachments: triPtr(e.HasAttachments), BodyPreview: e.BodyPreview,
		HasRecap: r.HasRecap, ActionItemCount: r.ActionItems, RecordingCount: r.Recordings,
		DetailLevel: r.DetailLevel, Removed: r.Removed, RemovedBy: strs(r.RemovedBy), UnknownFields: calendar.UnknownFields(e),
	}
	if e.DetailAsOf != nil {
		it.DetailAsOf = e.DetailAsOf.UTC()
	}
	if e.LastModified != nil {
		it.LastModified = e.LastModified.UTC()
	}
	// The tenant and user are the principal's: a Teams account's, which an Outlook-only event has
	// once its profile is linked. An unlinked Outlook account has no tenant or user to name.
	if !strings.HasPrefix(r.Principal, outlookAccountPrefix) {
		it.TenantID, it.UserID, _ = strings.Cut(r.Principal, "/")
	}
	// A room list nobody stated is not printed: calendar.Rooms still builds text rooms from the
	// location, which location already carries, and rooms must never sit next to "rooms" in
	// unknown_fields.
	for _, rm := range r.Rooms {
		if contains(it.UnknownFields, string(calendar.FieldRooms)) {
			break
		}
		it.Rooms = append(it.Rooms, calendarRoom{Name: rm.Name, Kind: rm.Kind, LocationType: rm.LocationType, Address: rm.Address, Latitude: rm.Latitude, Longitude: rm.Longitude, Stale: rm.Stale})
		if rm.Kind != calendar.RoomText && !it.DetailAsOf.IsZero() {
			it.RoomsAsOf = it.DetailAsOf
		}
	}
	if r.DetailLevel != calendar.DetailBasic && e.AttendeesJSON != "" {
		var list []json.RawMessage
		if json.Unmarshal([]byte(e.AttendeesJSON), &list) == nil {
			n := len(list)
			it.AttendeeCount = &n
		}
	}
	for _, f := range r.Filled {
		it.FilledFields = append(it.FilledFields, filledField{Field: string(f.Field), From: string(f.Source), AsOf: asOf(f.AsOf)})
	}
	for _, o := range r.Overridden {
		it.OverriddenFields = append(it.OverriddenFields, overriddenField{Field: string(o.Field), From: o.From, AsOf: asOf(o.AsOf)})
	}
	return it
}

func asOf(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return t.UTC()
}

// rangeInfo is the range an agenda covers, in the zone its bounds were read in.
type rangeInfo struct {
	From string `json:"from"`
	To   string `json:"to"`
	Zone string `json:"zone"`
}

// calendarGroup is the calendar command: with no subcommand it is the agenda.
type calendarGroup struct {
	Attendees calendarAttendeesGroup `cmd:"" help:"Native source-selected attendee evidence: explicit capture plus strictly offline sources/list/show. Separate from the displayed calendar roster."`
	Agenda    calendarCmd            `cmd:"" default:"withargs" hidden:"" help:"The agenda for a range."`
	Sources   calendarSourcesCmd     `cmd:"" help:"Per account and source: the days the archive holds, when each was last verified, event and recap counts, and for Outlook the read status, the read interval and the layouts this version does not know."`
	Actions   calendarActionsCmd     `cmd:"" help:"Action items of the meeting recaps held by the events of a range, with owners; --mine keeps yours."`
	Event     calendarEventCmd       `cmd:"" help:"One event with everything the archive holds about it, to prepare for the meeting: attendees, body, recaps, action items, the recordings that belong to this occurrence, the meeting chat with its newest messages, and the related Outlook mail (the invite, and mail with the same subject around the meeting)."`
}

type calendarCmd struct {
	From             string `help:"Start of the range: today, yesterday, tomorrow, YYYY-MM-DD (midnight in this machine's zone), RFC3339, or a signed offset from now (+3d, -1d, +2w, +90m). Default: today." placeholder:"WHEN"`
	To               string `help:"End of the range, exclusive; same forms as --from. A date alone is the start of that day, so --to D leaves day D out (unlike --until D elsewhere). Default: the start of the next day. Not with --days." placeholder:"WHEN"`
	Days             int    `help:"Range length in days from --from (instead of --to)."`
	Query            string `help:"Only events whose subject, organizer or location contains this text, ignoring case."`
	IncludeCancelled bool   `name:"include-cancelled" help:"Also list cancelled events."`
	IncludeDeclined  bool   `name:"include-declined" help:"Also list events you declined."`
	IncludeMasters   bool   `name:"include-masters" help:"Also list recurring masters, which stand for the whole series."`
	IncludeRemoved   bool   `name:"include-removed" help:"Also list events a source saw go (removed is true on them)."`
	Limit            int    `default:"50" help:"Maximum items to return; truncated says whether more exist."`
}

// eventOnlyKeys are the keys only calendar event has; asking calendar for one says where it is.
var eventOnlyKeys = []string{"organizer", "attendees", "attendees_as_of", "response_counts", "body_text", "body_html", "body_type",
	"attachments", "categories", "reminder_minutes", "series", "recaps", "chat", "recordings", "series_recordings", "series_recordings_total", "related_mail", "transcripts"}

func checkCalendarFields(rt *runtime) error {
	for _, f := range rt.fields {
		if contains(eventOnlyKeys, f) {
			c := errs.Usage(fmt.Sprintf("--fields key %q is in `calendar event` only: the agenda carries no attendee list, body, recap or recording text", f))
			c.Fix = "Run `m365crawl calendar event <event_id> --fields " + f + "`, taking the event_id from the agenda."
			return c
		}
	}
	return checkCommandFields(rt, "calendar", "")
}

func (c *calendarCmd) Run(rt *runtime) error {
	if err := rt.checkLink(); err != nil {
		return err
	}
	if err := checkCalendarFields(rt); err != nil {
		return err
	}
	if err := checkLimit(c.Limit); err != nil {
		return err
	}
	from, to, err := c.bounds(rt)
	if err != nil {
		return err
	}
	rt.healthUntil = to
	return rt.read("calendar", func(st *store.Store) (result, error) {
		gap := true
		out := newList(nil, false)
		out.CoverageGap, out.Range = &gap, rangeOf(from, to)
		if st == nil {
			out.RangeCoverage, _ = rt.calendarRangeCoverage(nil, from, to) // without an archive it cannot fail
			return out, nil
		}
		agenda, err := st.CalendarAgenda(rt.ctx, store.CalendarFilter{
			Account: rt.account, From: from, To: to, Query: c.Query, Limit: c.Limit,
			IncludeCancelled: c.IncludeCancelled, IncludeDeclined: c.IncludeDeclined, IncludeMasters: c.IncludeMasters, IncludeRemoved: c.IncludeRemoved,
		})
		if err != nil {
			return nil, err
		}
		if out.RangeCoverage, err = rt.calendarRangeCoverage(st, from, to); err != nil {
			return nil, err
		}
		if agenda.NoTables {
			out.Note = noCalendarTables
			out.setNeedsSync(noCalendarTables)
			return out, nil
		}
		items := make([]calendarItem, len(agenda.Rows))
		hasOutlook := false
		for i, r := range agenda.Rows {
			items[i] = itemOf(r)
			hasOutlook = hasOutlook || slices.Contains(items[i].Sources, string(calendar.SourceOutlook))
		}
		list := newList(shape(rt, items), agenda.Truncated).withTotal(agenda.Total)
		list.CoverageGap, list.Range, list.UnlinkedAccounts, list.RangeCoverage = &agenda.Gap, out.Range, agenda.Unlinked, out.RangeCoverage
		for _, u := range agenda.UnlinkedRecaps {
			list.UnlinkedRecaps = append(list.UnlinkedRecaps, unlinkedRecapOf(u.Principal, u.CalendarRecap))
		}
		list.UnlinkedFix = rt.linkFixes(agenda.Unlinked, agenda.Accounts)
		list.setCoverage(agenda.UncoveredDays, agenda.Accounts, agenda.AsOf)
		list.calendarSourceGaps = agenda.SourceGaps
		list.calendarNoDataDays, list.calendarCoverageKnown = agenda.NoDataDays, true
		rt.noteOutlookOff(st, list, hasOutlook)
		noteTeamsCacheAge(list, from)
		if agenda.UnlinkedRecapsTotal > len(agenda.UnlinkedRecaps) {
			list.UnlinkedRecapsTotal = agenda.UnlinkedRecapsTotal
		}
		if len(items) == 0 {
			if list.Note, err = rt.calendarEmptyNote(st, from, to, agenda.Gap, c.Query != "", "event"); err != nil {
				return nil, err
			}
			list.textNote = calendarEmptyText(list.Note, "event", c.Query != "", agenda.NoDataDays)
		}
		return list, nil
	})
}

// noteTeamsCacheAge adds a notice when the whole range is newer than an account's last Teams
// calendar refresh (the range starts after the cache last synced with the calendar service). The
// agenda reads that cache, so an event created or changed since (a new invitation) cannot be listed
// until Teams refreshes its calendar. The range bound keeps the notice off today's agenda when the
// cache refreshed today, where it would be printed on nearly every read.
func noteTeamsCacheAge(list *listResult, from time.Time) {
	var ages, short []string
	for _, a := range list.Accounts {
		if a.TeamsCacheFreshAt == nil || !from.After(*a.TeamsCacheFreshAt) {
			continue
		}
		at := a.TeamsCacheFreshAt.Format(time.RFC3339)
		if len(list.Accounts) == 1 {
			ages, short = append(ages, at), append(short, at)
			continue
		}
		ages = append(ages, a.AccountID+" at "+at)
		short = append(short, shortAccount(a.AccountID)+" at "+at)
	}
	if len(ages) == 0 {
		return
	}
	notice := func(ages []string) string {
		return "the Teams calendar cache last refreshed from the calendar service " + strings.Join(ages, ", ") +
			", before this range starts (teams_cache_fresh_at): an event created or changed since then, such as a new invitation, is listed only after Teams refreshes it (open the Calendar in Teams, then run `m365crawl sync`)."
	}
	list.addNotice(notice(ages))
	list.textNotices = map[string]string{notice(ages): notice(short)}
}

// noCalendarTables is the hint and note of an archive that predates the calendar.
const noCalendarTables = "the archive has no calendar tables yet: run m365crawl sync"

// outlookAccountPrefix starts the account id of an Outlook profile.
const outlookAccountPrefix = "outlook/"

// linkFixes is, for each unlinked Outlook account, the command that links it. The Teams account is
// named when the agenda knows exactly one; with several it is a placeholder, and whoami lists them.
func (rt *runtime) linkFixes(unlinked []string, known []calendar.AccountCoverage) []string {
	if len(unlinked) == 0 {
		return nil
	}
	teams := "<tenantId>/<userId>"
	var only []string
	for _, a := range known {
		if !strings.HasPrefix(a.AccountID, outlookAccountPrefix) {
			only = append(only, a.AccountID)
		}
	}
	if len(only) == 1 {
		teams = only[0]
	}
	out := make([]string, len(unlinked))
	for i, u := range unlinked {
		if !rt.outlookOn {
			out[i] = "no executable recovery command: enable the intended Outlook source with --outlook-root DIR before linking the selected archive"
			continue
		}
		out[i] = rt.recoveryCommand(true, "", "sync", "--outlook-profile", strings.TrimPrefix(u, outlookAccountPrefix), "--outlook-account", teams)
	}
	return out
}

// shellWord quotes s for a POSIX shell when it holds anything but plain characters.
func shellWord(s string) string {
	if s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._-") == "" {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// setCoverage fills the per-day and per-account coverage keys of a calendar list.
func (l *listResult) setCoverage(uncovered []string, accounts []calendar.AccountCoverage, asOf time.Time) {
	l.UncoveredDays = uncovered
	if len(l.UncoveredDays) > maxUncoveredDays {
		l.UncoveredDays, l.UncoveredDaysTotal = l.UncoveredDays[:maxUncoveredDays], len(uncovered)
	}
	for _, a := range accounts {
		ac := accountCoverage{AccountID: a.AccountID, SyncedAt: a.SyncedAt.UTC()}
		switch n := len(a.Uncovered); {
		case n == 0:
		case n == len(uncovered):
			ac.UncoveredAll = len(accounts) > 1 // the same days as the top-level list: not listed twice
		case n > maxUncoveredDays:
			ac.UncoveredDays, ac.UncoveredDaysTotal = a.Uncovered[:maxUncoveredDays], n
		default:
			ac.UncoveredDays = a.Uncovered
		}
		if !a.AsOf.IsZero() {
			t := a.AsOf.UTC()
			ac.CoverageAsOf = &t
		}
		if !a.TeamsCacheFreshAt.IsZero() {
			t := a.TeamsCacheFreshAt.UTC()
			ac.TeamsCacheFreshAt = &t
		}
		l.Accounts = append(l.Accounts, ac)
	}
	if !asOf.IsZero() {
		t := asOf.UTC()
		l.CoverageAsOf = &t
	}
}

// maxUncoveredDays caps uncovered_days; uncovered_days_total gives the full count when it is cut.
const maxUncoveredDays = 31

// accountCoverage is one account's freshness over the range of an agenda.
type accountCoverage struct {
	AccountID    string     `json:"account_id"`
	SyncedAt     time.Time  `json:"synced_at,omitzero"`
	CoverageAsOf *time.Time `json:"coverage_as_of,omitempty"`
	// UncoveredAll says this account lacks every day of the top-level uncovered_days. Otherwise
	// UncoveredDays lists the days this account lacks when that is fewer than the top-level list
	// (capped, with the full count in UncoveredDaysTotal). Both are absent when the account covers
	// the whole range, and when it is the only account, whose days are the top-level list.
	UncoveredAll       bool     `json:"uncovered_all,omitempty"`
	UncoveredDays      []string `json:"uncovered_days,omitempty"`
	UncoveredDaysTotal int      `json:"uncovered_days_total,omitempty"`
	// TeamsCacheFreshAt is when the account's Teams calendar cache last synced with the calendar
	// service (calendar sources' cache_fresh_at of its Teams row). An event created or changed after
	// it is not in the cache until Teams refreshes its calendar.
	TeamsCacheFreshAt *time.Time `json:"teams_cache_fresh_at,omitempty"`
}

func rangeOf(from, to time.Time) *rangeInfo {
	zone := from.Location().String()
	if zone == "Local" {
		zone = from.Format("MST")
	}
	return &rangeInfo{From: from.Format(time.RFC3339), To: to.Format(time.RFC3339), Zone: zone}
}

// bounds resolves --from, --to and --days.
func (c *calendarCmd) bounds(rt *runtime) (from, to time.Time, err error) {
	loc := displayZone
	now := rt.now()
	fromText := c.From
	if fromText == "" {
		fromText = "today"
	}
	if from, err = parseRange("--from", fromText, now, loc); err != nil {
		return from, to, err
	}
	switch {
	case c.To != "" && c.Days != 0:
		return from, to, errs.Usage("--to and --days both set the end of the range; use one")
	case c.Days < 0:
		return from, to, errs.Usage("--days must be at least 1")
	case c.Days > 0:
		to = from.AddDate(0, 0, c.Days)
	case c.To != "":
		if to, err = parseRange("--to", c.To, now, loc); err != nil {
			return from, to, err
		}
	default:
		to = time.Date(from.Year(), from.Month(), from.Day()+1, 0, 0, 0, 0, loc)
	}
	if !to.After(from) {
		return from, to, errs.Usage("--to must be after --from; --to is exclusive")
	}
	return from, to, nil
}

// calendarAttendee is one invited person.
type calendarAttendee struct {
	Name     string `json:"name,omitempty"`
	Address  string `json:"address,omitempty"`
	Type     string `json:"type,omitempty"`
	Role     string `json:"role,omitempty"`
	Response string `json:"response,omitempty"`
}

type calendarPerson struct {
	Name    string `json:"name,omitempty"`
	Address string `json:"address,omitempty"`
}

type responseCounts struct {
	Accepted  int `json:"accepted"`
	Tentative int `json:"tentative"`
	Declined  int `json:"declined"`
	None      int `json:"none"`
}

type calendarAttachment struct {
	Name        string `json:"name,omitempty"`
	Size        int64  `json:"size,omitempty"`
	ContentType string `json:"content_type,omitempty"`
}

type calendarSeries struct {
	Key                  string          `json:"key"`
	Rule                 json.RawMessage `json:"rule,omitempty"`
	MasterEventID        string          `json:"master_event_id,omitempty"`
	OccurrenceCountKnown int             `json:"occurrence_count_known"`
}

type recapItemOut struct {
	Title       string          `json:"title,omitempty"`
	Text        string          `json:"text,omitempty"`
	Owner       string          `json:"owner,omitempty"`
	Speaker     string          `json:"speaker,omitempty"`
	MentionedBy string          `json:"mentioned_by,omitempty"`
	At          time.Time       `json:"at,omitzero"`
	Origin      string          `json:"origin"`
	Highlights  json.RawMessage `json:"highlights,omitempty"`
}

type recapRecording struct {
	URL             string    `json:"url,omitempty"`
	Start           time.Time `json:"start,omitzero"`
	End             time.Time `json:"end,omitzero"`
	DurationSeconds int       `json:"duration_seconds,omitempty"`
	IsMissed        bool      `json:"is_missed,omitempty"`
}

type calendarRecap struct {
	CallID               string          `json:"call_id"`
	RecapID              string          `json:"recap_id,omitempty"`
	LinkMethod           string          `json:"link_method,omitempty"`
	Headline             string          `json:"headline,omitempty"`
	ShortSummary         string          `json:"short_summary,omitempty"`
	Outline              string          `json:"outline,omitempty"`
	SummarySections      json.RawMessage `json:"summary_sections,omitempty"`
	ActionItems          []recapItemOut  `json:"action_items,omitempty"`
	Mentions             []recapItemOut  `json:"mentions,omitempty"`
	Speakers             json.RawMessage `json:"speakers,omitempty"`
	Topics               json.RawMessage `json:"topics,omitempty"`
	Recording            *recapRecording `json:"recording,omitempty"`
	MeetingStart         time.Time       `json:"meeting_start,omitzero"`
	MeetingEnd           time.Time       `json:"meeting_end,omitzero"`
	ExpiresAt            time.Time       `json:"expires_at,omitzero"`
	AttendanceStatus     string          `json:"attendance_status,omitempty"`
	AttendeesCount       int             `json:"attendees_count,omitempty"`
	HasConfRoomConnected bool            `json:"has_conf_room_connected,omitempty"`
	HasCatchup           bool            `json:"has_catchup,omitempty"`
	HasRecap             bool            `json:"has_recap,omitempty"`
	// SeriesLevel is true when the recap is linked to the series id several occurrences share and
	// no occurrence's start matches its meeting start, so every occurrence lists it: meeting_start
	// is the only hint to which one it belongs to.
	SeriesLevel bool `json:"series_level,omitempty"`
}

// calendarChat is the event's Teams meeting chat. RecentMessages is its newest live messages,
// newest first (at most 20), in the shape the messages command prints.
type calendarChat struct {
	ConversationID string        `json:"conversation_id"`
	DisplayName    string        `json:"display_name,omitempty"`
	MessageCount   int           `json:"message_count"`
	RecentMessages []messageItem `json:"recent_messages"`
}

// relatedMail is an Outlook message related to the event, with how it matched: "invite" (its
// invite id is the event's iCalUId) or "subject" (the same subject, without reply and forward
// prefixes, dated (sent for Sent Items, received otherwise) from 14 days before to 7 days after the start, and sent or received by an
// attendee or the organizer other than the mailbox owner when the event names any).
type relatedMail struct {
	Provenance     string     `json:"provenance"`
	DeletedAt      *time.Time `json:"deleted_at"`
	ID             string     `json:"id"`
	Match          string     `json:"match"`
	ConversationID *string    `json:"conversation_id"`
	Account        string     `json:"account"`
	Folder         string     `json:"folder,omitempty"`
	FolderKind     string     `json:"folder_kind,omitempty"`
	Subject        string     `json:"subject"`
	FromName       string     `json:"from_name,omitempty"`
	FromAddress    string     `json:"from_address,omitempty"`
	ReceivedAt     time.Time  `json:"received_at,omitzero"`
	DatedAt        time.Time  `json:"dated_at,omitzero"`
	IsRead         *bool      `json:"is_read,omitempty"`
	HasAttachments bool       `json:"has_attachments"`
	Preview        string     `json:"preview,omitempty"`
	ICalUID        string     `json:"ical_uid,omitempty"`
}

func relatedMailOf(in []store.MailRelated) []relatedMail {
	out := make([]relatedMail, len(in))
	for i, m := range in {
		out[i] = relatedMail{ID: m.ID(), Match: m.Match, ConversationID: nz(m.ConversationID), Account: m.Account, Folder: m.Folder, FolderKind: m.FolderKind, Subject: m.Subject,
			Provenance: m.Provenance, DeletedAt: tp(m.DeletedAt),
			FromName: m.SenderName, FromAddress: m.SenderAddress, ReceivedAt: m.ReceivedAt.UTC(), DatedAt: m.DatedAt.UTC(), IsRead: m.IsRead, HasAttachments: m.HasAttachments,
			Preview: m.Preview, ICalUID: m.ICalUID}
	}
	return out
}

type calendarRecording struct {
	MessageID string    `json:"message_id"`
	SentAt    time.Time `json:"sent_at"`
	Kind      string    `json:"kind"`
	Text      string    `json:"text,omitempty"`
	Link      string    `json:"link,omitempty"`
	MatchedBy string    `json:"matched_by,omitempty"`
}

// unlinkedRecap is a recap with no event: the recap's own keys and the account it belongs to.
type unlinkedRecap struct {
	AccountID string `json:"account_id"`
	// PlacedAt is the time the recap was filed under in this range, and PlacedBy says where it came
	// from: "meeting_start" (the recap's own start), or "recording_start" when the recap carries no
	// meeting start and the recording's start stands in for it. meeting_start is absent in that case.
	PlacedAt time.Time `json:"placed_at"`
	PlacedBy string    `json:"placed_by"`
	calendarRecap
}

// unlinkedRecapOf renders a recap that no event holds, with the time it was placed by.
func unlinkedRecapOf(account string, r store.CalendarRecap) unlinkedRecap {
	u := unlinkedRecap{AccountID: account, calendarRecap: recapOf(r), PlacedAt: r.MeetingStart.UTC(), PlacedBy: "meeting_start"}
	if r.MeetingStart.IsZero() {
		u.PlacedAt, u.PlacedBy = r.RecordingStart.UTC(), "recording_start"
	}
	return u
}

// calendarExtras are the keys calendar event adds to the agenda item's.
type calendarExtras struct {
	Organizer             *calendarPerson      `json:"organizer,omitempty"`
	Attendees             []calendarAttendee   `json:"attendees,omitempty"`
	AttendeesAsOf         time.Time            `json:"attendees_as_of,omitzero"`
	ResponseCounts        *responseCounts      `json:"response_counts,omitempty"`
	BodyText              string               `json:"body_text,omitempty"`
	BodyHTML              string               `json:"body_html,omitempty"`
	BodyType              string               `json:"body_type,omitempty"`
	Attachments           []calendarAttachment `json:"attachments,omitempty"`
	Categories            []string             `json:"categories,omitempty"`
	ReminderMinutes       *int                 `json:"reminder_minutes,omitempty"`
	Series                *calendarSeries      `json:"series,omitempty"`
	Recaps                []calendarRecap      `json:"recaps,omitempty"`
	Chat                  *calendarChat        `json:"chat"`
	Recordings            []calendarRecording  `json:"recordings,omitempty"`
	SeriesRecordings      []calendarRecording  `json:"series_recordings,omitempty"`
	SeriesRecordingsTotal int                  `json:"series_recordings_total,omitempty"`
	RelatedMail           []relatedMail        `json:"related_mail"`
	Transcripts           []eventTranscript    `json:"transcripts,omitempty"`
	TextTruncated         bool                 `json:"text_truncated,omitempty"`
}

// eventTranscript is one recorded call of the occurrence, as the archive holds its transcript:
// source is always archive (nothing is fetched to answer), state is the call's state as
// `transcripts` prints it, parts_total leaves out the placeholder of a call that has only a
// transcript notice (as status does), and last_fetched_at is when the newest of its parts' text
// was fetched.
type eventTranscript struct {
	CallID         string     `json:"call_id"`
	Source         string     `json:"source"`
	State          string     `json:"state"`
	PartsTotal     int        `json:"parts_total"`
	PartsFetchable int        `json:"parts_fetchable"`
	PartsFetched   int        `json:"parts_fetched"`
	LastFetchedAt  *time.Time `json:"last_fetched_at"`
}

// eventTranscripts lists the recorded calls of one occurrence, newest first, as transcripts names
// them for the same event id: none when the archive has no transcript tables or the event names no
// recorded call. unfetched and fetchable count the parts over every call.
func (rt *runtime) eventTranscripts(st *store.Store, eventID string) (out []eventTranscript, unfetched, fetchable int, err error) {
	ok, err := transcriptTablesOf(st, rt.ctx)
	if err != nil || !ok {
		return nil, 0, 0, err
	}
	ids, _, err := st.ResolveMeeting(rt.ctx, rt.account, eventID)
	var coded *errs.Coded
	if errors.As(err, &coded) && coded.Code == errs.CodeUnknownMeeting {
		return nil, 0, 0, nil
	}
	if err != nil {
		return nil, 0, 0, err
	}
	calls, _, err := transcriptCallsOf(st, rt.ctx, store.TranscriptFilter{Account: rt.account, Calls: ids})
	if err != nil {
		return nil, 0, 0, err
	}
	for _, c := range calls {
		n, fetched := c.Fetchable()
		t := eventTranscript{CallID: c.CallID, Source: sourceArchive, State: c.State, PartsFetchable: n, PartsFetched: fetched}
		for _, p := range c.Parts {
			if p.RefQuality != transcripts.RefUnresolved { // the placeholder of a call with no file reference is no part
				t.PartsTotal++
			}
			if p.HasText() && (t.LastFetchedAt == nil || p.Fetch.FetchedAt.After(*t.LastFetchedAt)) {
				t.LastFetchedAt = p.Fetch.FetchedAt
			}
		}
		out = append(out, t)
		unfetched, fetchable = unfetched+n-fetched, fetchable+n
	}
	return out, unfetched, fetchable, nil
}

// calendarEvent is one event with everything the archive holds about it.
type calendarEvent struct {
	calendarItem
	calendarExtras
}

// eventKeys lists every key calendar event can print, for --fields validation.
func eventKeys() []string {
	return append(jsonKeys(reflect.TypeFor[calendarItem]()), jsonKeys(reflect.TypeFor[calendarExtras]())...)
}

type calendarEventCmd struct {
	Event string `arg:"" help:"An id (the same as event_id), an event_key, or an unambiguous prefix of either (also the id a link made obsolete)."`
}

func (c *calendarEventCmd) Run(rt *runtime) error {
	if err := rt.checkLink(); err != nil {
		return err
	}
	if err := checkCommandFields(rt, "calendar event", ""); err != nil {
		return err
	}
	return rt.read("calendar event", func(st *store.Store) (result, error) {
		if st == nil {
			return &eventResult{}, nil // no archive yet: read adds needs_sync and the hint
		}
		d, err := st.CalendarEvent(rt.ctx, rt.account, c.Event)
		if errors.Is(err, store.ErrNoCalendarTables) {
			r := &eventResult{}
			r.setNeedsSync(noCalendarTables)
			return r, nil
		}
		if err != nil {
			return nil, err
		}
		ev := eventOf(d, rt.archiveRef())
		rt.healthAccount = d.Principal
		related, err := st.EventMail(rt.ctx, d.Event, store.EventMailLimit)
		if err != nil {
			return nil, err
		}
		ev.RelatedMail = relatedMailOf(related)
		unfetched, fetchable := 0, 0
		if ev.Transcripts, unfetched, fetchable, err = rt.eventTranscripts(st, ev.EventID); err != nil {
			return nil, err
		}
		if rt.g.MaxText > 0 {
			ev.truncate(rt.g.MaxText)
		}
		res, _ := rt.eventResult(ev) // never fails
		nativeCoverage := rt.attendeeCoverage(d.NativeAttendeeEvidence)
		res.(*eventResult).nativeCoverage = nativeCoverage
		if d.Chat != nil {
			res.(*eventResult).appCoverage = applicationCoverageOf(envelopesOf(d.Chat.Recent))
			res.(*eventResult).mediaCoverage = mediaCoverageForReturnedMessages(len(d.Chat.Recent))
		}
		if ev.MeetingChatID == "" {
			res.(*eventResult).addNotice("this event has no Teams meeting chat, so chat is null")
		}
		if unfetched > 0 {
			res.(*eventResult).addNotice(fmt.Sprintf("%d of %d transcript parts are not fetched; run %s", unfetched, fetchable,
				rt.transcriptFetchRecoveryCommand(ev.AccountID, ev.EventID)))
		}
		rt.noteOutlookOff(st, res, slices.Contains(ev.Sources, string(calendar.SourceOutlook)))
		return res, nil
	})
}

// eventOf renders one event.
func eventOf(d store.CalendarDetail, db string) *calendarEvent {
	e := d.Event
	ev := &calendarEvent{calendarItem: itemOf(d.CalendarRow)}
	x := &ev.calendarExtras
	if e.Organizer != "" || e.OrganizerAddress != "" {
		x.Organizer = &calendarPerson{Name: e.Organizer, Address: e.OrganizerAddress}
	}
	if ev.DetailLevel != calendar.DetailBasic {
		x.AttendeesAsOf = ev.DetailAsOf
	}
	var counts responseCounts
	for _, a := range d.Attendees {
		x.Attendees = append(x.Attendees, calendarAttendee(a))
		switch a.Response {
		case "accepted":
			counts.Accepted++
		case "tentative":
			counts.Tentative++
		case "declined":
			counts.Declined++
		default:
			counts.None++
		}
	}
	if len(d.Attendees) > 0 {
		x.ResponseCounts = &counts
	}
	x.BodyText, x.BodyHTML, x.BodyType = e.BodyText, e.BodyHTML, e.BodyType
	if e.AttachmentsJSON != "" {
		_ = json.Unmarshal([]byte(e.AttachmentsJSON), &x.Attachments)
	}
	if e.CategoriesJSON != "" {
		_ = json.Unmarshal([]byte(e.CategoriesJSON), &x.Categories)
	}
	x.ReminderMinutes = e.ReminderMinutes
	if s := d.Series; s.Key != "" {
		x.Series = &calendarSeries{Key: s.Key, Rule: s.Rule, MasterEventID: s.MasterID, OccurrenceCountKnown: s.Occurrences}
	}
	for _, r := range d.Recaps {
		x.Recaps = append(x.Recaps, recapOf(r))
	}
	if d.Chat != nil {
		x.Chat = &calendarChat{ConversationID: d.Chat.ConversationID, DisplayName: d.Chat.DisplayName, MessageCount: d.Chat.MessageCount,
			RecentMessages: messageItems(d.Chat.Recent, 0, nil, db)}
	}
	x.RelatedMail = []relatedMail{}
	x.Recordings = recordingsOf(d.Recordings)
	x.SeriesRecordings, x.SeriesRecordingsTotal = recordingsOf(d.SeriesRecordings), d.SeriesRecordingsTotal
	return ev
}

func recordingsOf(in []store.CalendarRecording) []calendarRecording {
	var out []calendarRecording
	for _, r := range in {
		out = append(out, calendarRecording{MessageID: r.MessageID, SentAt: r.SentAt.UTC(), Kind: r.Kind, Text: r.Text, Link: r.Link, MatchedBy: r.MatchedBy})
	}
	return out
}

func itemsOut(in []store.CalendarRecapItem) []recapItemOut {
	var out []recapItemOut
	for _, i := range in {
		out = append(out, recapItemOut{Title: i.Title, Text: i.Text, Owner: i.Owner, Speaker: i.Speaker, MentionedBy: i.MentionedBy, At: i.At.UTC(), Origin: i.Origin, Highlights: i.Highlights})
	}
	return out
}

func recapOf(r store.CalendarRecap) calendarRecap {
	out := calendarRecap{CallID: r.CallID, RecapID: r.RecapID, LinkMethod: r.LinkMethod, Headline: r.Headline, ShortSummary: r.ShortSummary, Outline: r.Outline,
		SummarySections: r.SummarySections, ActionItems: itemsOut(r.ActionItems), Mentions: itemsOut(r.Mentions), Speakers: r.Speakers, Topics: r.Topics,
		MeetingStart: r.MeetingStart.UTC(), MeetingEnd: r.MeetingEnd.UTC(), ExpiresAt: r.ExpiresAt.UTC(), AttendanceStatus: r.AttendanceStatus,
		AttendeesCount: r.AttendeesCount, HasConfRoomConnected: r.HasConfRoomConnected, HasCatchup: r.HasCatchUp, HasRecap: r.HasRecap, SeriesLevel: r.SeriesLevel}
	if r.RecordingURL != "" || !r.RecordingStart.IsZero() {
		out.Recording = &recapRecording{URL: r.RecordingURL, Start: r.RecordingStart.UTC(), End: r.RecordingEnd.UTC(), DurationSeconds: r.DurationSeconds, IsMissed: r.IsMissed}
	}
	return out
}

// truncate cuts the long text of an event to max characters and sets text_truncated.
func (ev *calendarEvent) truncate(max int) {
	cut := func(s *string) {
		if t, did := truncateRunes(*s, max); did {
			*s, ev.TextTruncated = t, true
		}
	}
	cut(&ev.BodyText)
	cut(&ev.BodyHTML)
	cut(&ev.BodyPreview)
	if ev.Chat != nil {
		for i := range ev.Chat.RecentMessages {
			m := &ev.Chat.RecentMessages[i]
			if t, did := truncateRunes(m.Text, max); did {
				m.Text, m.TextTruncated, ev.TextTruncated = t, true, true
			}
			// Built unclipped (max-text 0), the evidence is clipped here like the text.
			if m.App != nil && m.App.truncate(max) {
				ev.TextTruncated = true
			}
		}
	}
	for i := range ev.RelatedMail {
		cut(&ev.RelatedMail[i].Preview)
	}
	for i := range ev.Recaps {
		cut(&ev.Recaps[i].ShortSummary)
		cut(&ev.Recaps[i].Outline)
		cut(&ev.Recaps[i].Headline)
		for j := range ev.Recaps[i].ActionItems {
			cut(&ev.Recaps[i].ActionItems[j].Text)
		}
		for j := range ev.Recaps[i].Mentions {
			cut(&ev.Recaps[i].Mentions[j].Text)
		}
	}
}

// eventResult is calendar event's document: the event, or only the keys --fields kept, then the
// archive's age and any sync error like every read.
type eventResult struct {
	nativeCoverage *AttendeeEvidenceCoverage
	event          *calendarEvent
	keys           []string
	appCoverage    *applicationCoverage // of the chat's recent messages; nil without a meeting chat
	mediaCoverage  *mediaCoverage
	meta
}

func (rt *runtime) eventResult(ev *calendarEvent) (result, error) {
	return &eventResult{event: ev, keys: rt.fields}, nil
}

// MarshalJSON prints the event's keys (all, or those --fields asked for, in that order), then the
// meta keys.
func (r *eventResult) MarshalJSON() ([]byte, error) {
	var body any = r.event
	if r.event == nil {
		body = struct{}{}
	} else if len(r.keys) > 0 {
		p, err := project(r.event, append(append([]string(nil), r.keys...), "text_truncated"))
		if err != nil {
			return nil, err
		}
		body = p
	}
	// Both documents are this package's own structs, which always encode.
	nativeCoverage := r.nativeCoverage
	if nativeCoverage == nil {
		nativeCoverage = emptyAttendeeCoverage()
	}
	withCoverage, _ := joinJSON(body, struct {
		Coverage       *applicationCoverage      `json:"application_evidence_coverage,omitempty"`
		MediaCoverage  *mediaCoverage            `json:"media_coverage,omitempty"`
		NativeCoverage *AttendeeEvidenceCoverage `json:"native_attendee_evidence"`
	}{r.appCoverage, r.mediaCoverage, nativeCoverage})
	return joinJSON(json.RawMessage(withCoverage), r.meta)
}

// joinJSON merges the keys of two JSON objects, the first's first.
func joinJSON(a, b any) ([]byte, error) {
	enc := func(v any) ([]byte, error) {
		var buf strings.Builder
		e := json.NewEncoder(&buf)
		e.SetEscapeHTML(false)
		if err := e.Encode(v); err != nil {
			return nil, err
		}
		return []byte(strings.TrimSpace(buf.String())), nil
	}
	x, err := enc(a)
	if err != nil {
		return nil, err
	}
	y, err := enc(b)
	if err != nil {
		return nil, err
	}
	if string(y) == "{}" {
		return x, nil
	}
	if string(x) == "{}" {
		return y, nil
	}
	return []byte(string(x[:len(x)-1]) + "," + string(y[1:])), nil
}

// sourceError is why a source is not being read, as a sync reports it.
type sourceError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Fix     string `json:"fix,omitempty"`
}

// outlookLayout is one (class, tag) pair of the Outlook store this version does not know.
type outlookLayout struct {
	Class string `json:"class"`
	Tag   string `json:"tag"`
	Count int    `json:"count"`
}

// calendarSourceItem is one account of one source. The keys from status on are an Outlook row's
// only. A Teams account's counts are not changed by an Outlook account linked to it: each row
// counts its own account.
type calendarSourceItem struct {
	Source            string          `json:"source"`
	AccountID         string          `json:"account_id"`
	Principal         string          `json:"principal"`
	Link              string          `json:"link"`
	TenantID          string          `json:"tenant_id,omitempty"`
	UserID            string          `json:"user_id,omitempty"`
	WindowStart       time.Time       `json:"window_start,omitzero"`
	WindowEnd         time.Time       `json:"window_end,omitzero"`
	CoveredDays       int             `json:"covered_days"`
	LastVerifiedAt    time.Time       `json:"last_verified_at,omitzero"`
	SyncedAt          time.Time       `json:"synced_at,omitzero"`
	CacheFreshAt      time.Time       `json:"cache_fresh_at,omitzero"`
	EventsLive        int             `json:"events_live"`
	EventsRemoved     int             `json:"events_removed"`
	EventsWithDetail  int             `json:"events_with_detail"`
	EventsAttendees   int             `json:"events_with_attendees"`
	EventsWithBody    int             `json:"events_with_body"`
	EventsOnline      int             `json:"events_online"`
	RecapsTotal       int             `json:"recaps_total"`
	RecapsWithContent int             `json:"recaps_with_content"`
	RecapsLinked      int             `json:"recaps_linked"`
	RecapActionItems  int             `json:"recap_action_items"`
	UnknownTimeZones  []string        `json:"unknown_time_zones"`
	Status            string          `json:"status,omitempty"`
	LastReadAt        time.Time       `json:"last_read_at,omitzero"`
	LastAttemptAt     time.Time       `json:"last_attempt_at,omitzero"`
	LastCheckedAt     time.Time       `json:"last_checked_at,omitzero"`
	CensusAsOf        time.Time       `json:"census_as_of,omitzero"`
	NextReadAfter     time.Time       `json:"next_read_after,omitzero"`
	ReadIntervalSecs  int             `json:"read_interval_seconds,omitempty"`
	UnknownLayouts    []outlookLayout `json:"unknown_layouts,omitempty"`
	BlocksInvalid     *float64        `json:"blocks_invalid_ratio,omitempty"`
	UnmappedValues    map[string]int  `json:"unmapped_values,omitempty"`
	Deletions         string          `json:"deletions,omitempty"`
	Error             *sourceError    `json:"error,omitempty"`
}

func sourceItemOf(r store.CalendarSource) calendarSourceItem {
	it := calendarSourceItem{
		Source: r.Source, AccountID: r.AccountID, Principal: r.Principal, Link: r.Link,
		WindowStart: r.WindowStart, WindowEnd: r.WindowEnd, CoveredDays: r.CoveredDays, LastVerifiedAt: r.LastVerifiedAt,
		SyncedAt: r.SyncedAt, CacheFreshAt: r.CacheFreshAt, EventsLive: r.EventsLive, EventsRemoved: r.EventsRemoved,
		EventsWithDetail: r.WithDetail, EventsAttendees: r.WithAttendees, EventsWithBody: r.WithBody, EventsOnline: r.Online,
		RecapsTotal: r.RecapsTotal, RecapsWithContent: r.RecapsContent, RecapsLinked: r.RecapsLinked, RecapActionItems: r.RecapActions,
		UnknownTimeZones: append([]string{}, r.UnknownZones...),
	}
	if r.Source == string(calendar.SourceTeams) {
		it.TenantID, it.UserID, _ = strings.Cut(r.AccountID, "/")
	}
	if o := r.Outlook; o != nil {
		it.Status, it.LastReadAt, it.LastAttemptAt, it.NextReadAfter = o.Status, o.LastReadAt, o.LastAttemptAt, o.NextReadAfter
		it.LastCheckedAt, it.CensusAsOf = o.LastCheckedAt, o.CensusAsOf
		it.ReadIntervalSecs, it.UnmappedValues, it.Deletions = o.IntervalSecond, o.UnmappedValues, o.Deletions
		it.BlocksInvalid = o.BlocksRatio
		for _, l := range o.UnknownLayouts {
			it.UnknownLayouts = append(it.UnknownLayouts, outlookLayout{Class: fmt.Sprintf("0x%x", l.Class), Tag: fmt.Sprintf("0x%x", l.Tag), Count: l.Count})
		}
		if f := o.Failure; f != nil {
			it.Error = &sourceError{Code: f.Code, Message: f.Message, Fix: f.Fix}
		}
	}
	return it
}

type calendarSourcesCmd struct{}

func (calendarSourcesCmd) Run(rt *runtime) error {
	if err := checkCommandFields(rt, "calendar sources", ""); err != nil {
		return err
	}
	return rt.read("calendar sources", func(st *store.Store) (result, error) {
		out := newList(nil, false)
		if st == nil {
			return out, nil
		}
		res, err := st.CalendarSources(rt.ctx, store.CalendarSourcesFilter{Account: rt.account, Now: rt.now(), ReadInterval: syncer.OutlookMinReadInterval})
		if err != nil {
			return nil, err
		}
		if res.NoTables {
			out.Note = noCalendarTables
			out.setNeedsSync(noCalendarTables)
			return out, nil
		}
		items := make([]calendarSourceItem, len(res.Rows))
		for i, r := range res.Rows {
			items[i] = sourceItemOf(r)
		}
		list := newList(shape(rt, items), false)
		if len(items) == 0 {
			if list.Note, err = rt.unknownAccountNote(st); err != nil {
				return nil, err
			}
			list.Note = firstOf(list.Note, "the archive holds no calendar yet: run m365crawl sync, and m365crawl doctor if it stays empty")
		}
		return list, nil
	})
}

// actionItem is one recap action item with the event it was held on.
type actionItem struct {
	EventID    string    `json:"event_id"`
	EventKey   string    `json:"event_key"`
	Subject    string    `json:"subject,omitempty"`
	EventStart time.Time `json:"event_start"`
	CallID     string    `json:"call_id"`
	Title      string    `json:"title,omitempty"`
	Text       string    `json:"text,omitempty"`
	Owner      string    `json:"owner,omitempty"`
	Speaker    string    `json:"speaker,omitempty"`
	At         time.Time `json:"at,omitzero"`
	Origin     string    `json:"origin"`
	// Mine is true when the owner is the account's own user and false when not. It is absent, and
	// named in unknown_fields, when the owner is a first name another person of the meeting shares.
	// MineBasis says how sure: full_name (the owner is the display name), first_name (a one-word
	// owner equal to the user's first name that nobody else in the meeting has) or ambiguous.
	Mine          *bool    `json:"mine,omitempty"`
	MineBasis     string   `json:"mine_basis,omitempty"`
	UnknownFields []string `json:"unknown_fields,omitempty"`
	// ExpiresAt is when Teams stops serving the recap; the item stays in the archive.
	ExpiresAt time.Time `json:"expires_at,omitzero"`
	// SeriesLevel: the recap is linked to the series, not to this occurrence, and is listed once
	// under the first occurrence of the range that holds it; see calendar event.
	SeriesLevel bool `json:"series_level,omitempty"`
}

type calendarActionsCmd struct {
	From  string `help:"Start of the range, applied to the event's start: today, yesterday, tomorrow, YYYY-MM-DD, RFC3339, or a signed offset (+3d, -1d). Default: today." placeholder:"WHEN"`
	To    string `help:"End of the range, exclusive; same forms as --from. A date alone is the start of that day, so --to D leaves day D out (unlike --until D elsewhere). Default: the start of the next day. Not with --days." placeholder:"WHEN"`
	Days  int    `help:"Range length in days from --from (instead of --to)."`
	Owner string `help:"Only items whose owner's name contains this text, ignoring case."`
	Mine  bool   `help:"Only items owned by you: the owner equals your own display name (as whoami shows), ignoring case, or is your first name alone when nobody else in the meeting has it. Items whose first name another person shares are left out and counted in mine_ambiguous_omitted."`
	Limit int    `default:"50" help:"Maximum items to return; truncated says whether more exist."`
}

func (c *calendarActionsCmd) Run(rt *runtime) error {
	if err := checkCommandFields(rt, "calendar actions", ""); err != nil {
		return err
	}
	if err := checkLimit(c.Limit); err != nil {
		return err
	}
	from, to, err := (&calendarCmd{From: c.From, To: c.To, Days: c.Days}).bounds(rt)
	if err != nil {
		return err
	}
	return rt.read("calendar actions", func(st *store.Store) (result, error) {
		gap := true
		out := newList(nil, false)
		out.CoverageGap, out.Range = &gap, rangeOf(from, to)
		if st == nil {
			return out, nil
		}
		res, err := st.CalendarActions(rt.ctx, store.CalendarActionFilter{Account: rt.account, From: from, To: to, Owner: c.Owner, Mine: c.Mine, Limit: c.Limit})
		if err != nil {
			return nil, err
		}
		if res.NoTables {
			out.Note = noCalendarTables
			out.setNeedsSync(noCalendarTables)
			return out, nil
		}
		items := make([]actionItem, len(res.Items))
		for i, a := range res.Items {
			items[i] = actionItem{EventID: a.EventID, EventKey: a.EventKey, Subject: a.Subject, EventStart: a.EventStart.UTC(), CallID: a.CallID, Title: a.Title, Text: a.Text,
				Owner: a.Owner, Speaker: a.Speaker, At: a.At.UTC(), Origin: a.Origin, Mine: a.Mine, MineBasis: a.MineBasis, ExpiresAt: a.ExpiresAt.UTC(), SeriesLevel: a.SeriesLevel}
			if a.Mine == nil {
				items[i].UnknownFields = []string{"mine"}
			}
		}
		list := newList(shape(rt, items), res.Truncated).withTotal(res.Total)
		list.CoverageGap, list.Range, list.UnlinkedAccounts = &res.Gap, out.Range, res.Unlinked
		list.setCoverage(res.UncoveredDays, res.Accounts, res.AsOf)
		list.calendarSourceGaps = res.SourceGaps
		list.calendarNoDataDays, list.calendarCoverageKnown = res.NoDataDays, true
		list.MineAmbiguousOmitted, list.MineUnknownAccounts = res.MineAmbiguous, res.MineUnknownAccounts
		hasOutlook := slices.ContainsFunc(res.Items, func(a store.CalendarAction) bool { return a.Outlook })
		rt.noteOutlookOff(st, list, hasOutlook)
		if len(items) == 0 {
			if list.Note, err = rt.calendarEmptyNote(st, from, to, res.Gap, c.Owner != "" || c.Mine, "action item"); err != nil {
				return nil, err
			}
			list.textNote = calendarEmptyText(list.Note, "action item", c.Owner != "" || c.Mine, res.NoDataDays)
		}
		return list, nil
	})
}
