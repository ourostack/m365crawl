// Package syncer turns a snapshot of the Teams desktop cache into archive updates: for every
// Teams origin it fingerprints the files, skips an unchanged one, otherwise copies, decodes and
// maps the records and applies them to the SQLite archive.
package syncer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/ourostack/m365crawl/internal/errs"
	"github.com/ourostack/m365crawl/internal/store"
	"github.com/ourostack/m365crawl/internal/teamsdesktop"
)

// Options configure one sync.
type Options struct {
	Root    string                // EBWebView directory; empty means teamsdesktop.DefaultRoot()
	DBPath  string                // archive file
	Account *teamsdesktop.Account // only this account's databases; nil means every account
	// Progress receives one human-readable line per source; nil discards them.
	Progress io.Writer
	// FullRead reads every record of every source in full, instead of skipping the records whose
	// bytes are unchanged since the last committed sync (also: M365CRAWL_FULL_READ=1). It does
	// not stop at the fingerprint shortcut either: a source whose files have not changed since
	// the last sync is read in full too, so the check works exactly when the cache is stable.
	// The archive comes out the same either way; this is the check, not a repair. The read
	// memory is refreshed by it.
	FullRead bool
	// Explicit says the operator asked for this sync (`sync`, `watch`), not a read's implicit sync.
	// Only an explicit sync runs the archive's one-time VACUUM (store.VacuumOnce).
	Explicit bool
	// OutlookEnabled reads the new Outlook store as a second source, after the Teams sources. It
	// is off unless the caller turns it on. OutlookRoot is the Outlook profiles directory; empty
	// means outlookdesktop.DefaultRoot(). OutlookMinReadInterval is the least time between two
	// copies of one store: zero means OutlookMinReadInterval, a negative value none (tests).
	// A Teams account filter leaves Outlook out: the filter names a Teams account.
	OutlookEnabled bool
	// OutlookImplicit says the caller did not ask for Outlook by name: it is on because it is the
	// default. Then nothing Outlook does can fail the sync. A machine with no Outlook, no profile
	// or no profile directory says nothing; a profile that cannot be read (no Full Disk Access, a
	// store this build does not read) is a source with status unavailable and its error, and the
	// run's status and exit are the Teams sources' alone.
	OutlookImplicit        bool
	OutlookRoot            string
	OutlookMinReadInterval time.Duration
	// OutlookLink is the operator's explicit link of an Outlook profile to a Teams account: a
	// Teams account as <tenantId>/<userId>, or OutlookLinkNone to end the link. Empty leaves the
	// links as they are. OutlookLinkProfile names the profile it applies to; it may be empty when
	// there is one profile (or, for OutlookLinkNone, to end every link). The link is applied at
	// the end of a run, after the Teams sources, so a first sync can create the Teams account it
	// names. It needs OutlookEnabled and no Account filter.
	OutlookLink        string
	OutlookLinkProfile string
	// SourceIdentity are the source keys of the machine and roots this sync reads (the CLI derives
	// them). They are recorded in the archive before any source is read, so a later read can tell
	// an archive this machine feeds from a copied or foreign one (#295). Nil records nothing.
	SourceIdentity []string
}

// Run syncs every Teams origin under o.Root into the archive at o.DBPath while holding the
// archive's run lock. Each source commits on its own, and a source that fails does not stop the
// others. The report and the changes of the sources that committed come back even when the run
// returns an error: with at least one committed source and one failed source the report's status
// is "partial" and the error has code partial_sync; when no source committed the status is
// "failed" and the error is the first failure's. Whatever happens, the run is recorded in
// sync_runs, and only a run in which every source succeeded counts as a fresh sync (for every
// account, or for the filtered account). Only runs without an account filter record a fingerprint,
// and a source is skipped ("unchanged") only when an unfiltered run's stored fingerprint for it
// equals the current one (and FullRead is not set), so a filtered run can never hide another
// account's data from a later run. changes lists the messages and activity items the store inserted or updated.
func Run(ctx context.Context, o Options) (rep Report, changes []Change, err error) {
	started := time.Now().UTC()
	release, err := store.AcquireWriter(ctx, o.DBPath, store.WriterOrdinarySync)
	if err != nil {
		return Report{}, nil, err
	}
	defer release()
	teamsdesktop.SweepStaleSnapshots(os.TempDir(), staleSnapshotAfter)

	st, err := store.Open(ctx, o.DBPath)
	if err != nil {
		return Report{}, nil, asCoded(err)
	}
	defer func() { _ = st.Close() }()

	o.FullRead = o.FullRead || os.Getenv(FullReadEnv) == "1"
	r := &runner{o: o, st: st, sig: memoSignature(store.DerivationVersion)}
	// The attempt is recorded even when ctx is cancelled.
	record := func(status string) error {
		return st.RecordRun(context.WithoutCancel(ctx), store.Run{StartedAt: started, FinishedAt: time.Now().UTC(), Status: status, Accounts: r.scope()})
	}
	// An archive written by an older build gets its derived fields recomputed first, so that this
	// sync's content hashes compare against current ones and the upgrade is not read as edits.
	var migrated *store.Migration
	err = contained(func() (e error) {
		if migrated, e = rederiveArchive(ctx, st); e == nil {
			e = st.RecordSourceIdentity(ctx, o.SourceIdentity, started)
		}
		return
	})
	var coded *errs.Coded
	if errors.As(err, &coded) && coded.Code == errs.CodeArchiveNewer {
		return Report{}, nil, err // before any write: not even a failed-run record
	}
	if err != nil {
		_ = record(StatusFailed)
		return Report{}, nil, migrationError(err)
	}
	// Server projection upgrades are distinct from native mail text versions:
	// neither may reinterpret the other source or invent a new sighting.
	if _, err := st.EnsureWorkIQMailProjection(ctx); err != nil {
		_ = record(StatusFailed)
		return Report{}, nil, migrationError(err)
	}
	// Application evidence is backfilled from the raw JSON the archive already holds: on its own
	// marker, whether or not the rederivation above had work, and before any cache is read, so an
	// absent, unchanged or failing capture never delays it. A settled archive does nothing.
	var apps store.ApplicationBackfillReport
	err = contained(func() (e error) { apps, e = backfillApplications(st, ctx); return })
	if err != nil {
		_ = record(StatusFailed)
		return Report{}, nil, migrationError(err)
	}
	// An archive whose calendar tables were derived by another mapper, or under other scrub rules
	// (or never: it is from before the calendar), gets them rebuilt from the records it already
	// holds. This needs nothing from the Teams cache.
	err = contained(func() (e error) { r.calendar, e = ensureCalendar(ctx, st, started); return })
	if err != nil {
		_ = record(StatusFailed)
		return Report{}, nil, errs.DBError(err)
	}
	// An archive whose transcript parts were derived by an older mapper (or never: it is from before
	// the transcript tables) gets them rebuilt from the notices it already holds.
	err = contained(func() (e error) { r.transcripts, e = ensureTranscripts(st, ctx); return })
	if err != nil {
		_ = record(StatusFailed)
		return Report{}, nil, errs.DBError(err)
	}
	// Scout sessions archived under older scrub or parser rules are scrubbed again from the archive
	// alone, as the Teams credential purge runs at every sync; no Scout folder is read. A failure
	// (a full disk, say) is reported and does not stop Teams and Outlook: what committed stays, and
	// the next sync resumes.
	var scoutRescrub store.ScoutRescrub
	scoutErr := contained(func() (e error) { scoutRescrub, e = scoutArchiveRescrub(ctx, st); return })
	rep, changes, err = r.run(ctx, started)
	rep.ScoutRescrubbed, rep.ScoutRescrubUnparseable = scoutRescrub.Rewritten, scoutRescrub.Unparseable
	if scoutErr != nil && ctx.Err() == nil {
		rep.ScoutRescrubError = &SourceError{Code: "scout_rescrub_failed",
			Message: "archived Scout sessions could not all be scrubbed again under the current rules (" + scoutErr.Error() + "); Teams and Outlook were still synced",
			Fix:     "Free disk space if the disk is full, then run m365crawl sync or m365crawl scout sync again; the re-scrub resumes where it stopped."}
	}
	// An archive an older version wrote is rewritten once, so nothing it left in free space
	// survives; a read's implicit sync never does this.
	// A cancelled run does not start it and says it is still due.
	if o.Explicit {
		var vacErr error
		if ctx.Err() != nil {
			rep.VacuumPending, vacErr = vacuumState(st, context.WithoutCancel(ctx))
			if rep.VacuumPending != nil {
				rep.VacuumPending.Reason = store.VacuumCancelled
			}
		} else {
			rep.VacuumPending, rep.Vacuumed, vacErr = vacuumOnce(st, ctx)
		}
		if vacErr != nil && err == nil {
			err = errs.DBError(vacErr)
		}
	}
	// Credential values a purge overwrote must not stay in the write-ahead log: a truncating
	// checkpoint clears it, in this run or, when readers block it, in a later one. A purge that
	// committed is cleared after even when the run was cancelled, as the run is recorded then, and
	// a clear that failed may have left the log as it was, so it is reported pending.
	purgedLog, logErr := clearPurgedLog(st, context.WithoutCancel(ctx))
	rep.PurgedLogPending = purgedLog.Pending || logErr != nil
	if rep.Vacuumed && rep.PurgedLogPending {
		rep.VacuumPending = &store.VacuumPending{Reason: store.VacuumLogPending}
	}
	if logErr != nil && err == nil {
		err = errs.DBError(logErr)
	}
	if healthErr := r.recordSourceHealth(context.WithoutCancel(ctx), &rep, err); healthErr != nil {
		rep.FailedSourceHealth = nil // The persistence boundary did not establish checked health.
		return rep, changes, errs.DBError(errors.Join(err, healthErr, record(StatusFailed)))
	}
	if rep.Status == "" { // failed before any source ran
		_ = record(StatusFailed)
		return rep, changes, err
	}
	rep.Migrated = migrated
	if apps.Processed > 0 {
		rep.ApplicationBackfill = &apps
	}
	if rerr := record(rep.Status); rerr != nil && err == nil {
		// The sources committed, but the run could not be recorded: it is not a fresh sync.
		return rep, changes, errs.DBError(rerr)
	}
	return rep, changes, err
}

type runner struct {
	o   Options
	st  *store.Store
	sig []byte // teamsdesktop.MemoSignature: what record digests are taken under
	// calendar is what the calendar rebuild at the start of the run did, nil when none was due.
	calendar *store.CalendarResult
	// transcripts is what this run's derivations of the transcript parts counted, per account: the
	// rebuild at the start of the run, when one was due, and each source's own. A later derivation
	// of an account replaces an earlier one, so no part is counted twice.
	transcripts map[string]store.TranscriptCounts
}

// outlookOn says whether the Outlook source takes part in this run.
func (r *runner) outlookOn() bool { return r.o.OutlookEnabled && r.o.Account == nil }

// TeamsAbsent reports the errors of a machine with no Teams data to read, which a sync of a readable
// Outlook continues past. doctor uses it too, so the two agree.
func TeamsAbsent(err error) bool {
	var coded *errs.Coded
	return errors.As(err, &coded) && (coded.Code == errs.CodeTeamsNotInstalled || coded.Code == errs.CodeNoTeamsOrigin)
}

// scope is the accounts a run-level sync_runs row covers: every account, or the filtered one.
func (r *runner) scope() []string {
	if a := r.o.Account; a != nil {
		return []string{a.TenantID + "/" + a.UserID}
	}
	return []string{"*"}
}

func (r *runner) progress(format string, args ...any) {
	if r.o.Progress != nil {
		_, _ = r.o.Progress.Write([]byte(sprintf(format, args...) + "\n"))
	}
}

// run syncs every source. It returns an empty-status report only when it fails before any source
// is tried (discovery); afterwards the report is always filled in.
func (r *runner) run(ctx context.Context, started time.Time) (Report, []Change, error) {
	root := r.o.Root
	if root == "" {
		root = teamsdesktop.DefaultRoot()
	}
	var sources []teamsdesktop.Source
	var other []string
	err := contained(func() (e error) { sources, other, e = discoverSources(root); return })
	if err != nil && r.outlookOn() && TeamsAbsent(err) && (!r.o.OutlookImplicit || r.outlookPresent()) {
		err = nil // Outlook is on and Teams is not installed: Outlook runs alone
	}
	if err != nil {
		return Report{}, nil, err
	}
	rep := Report{Omissions: map[string]int{}, OtherOrigins: other, StartedAt: started}
	if rep.OtherOrigins == nil {
		rep.OtherOrigins = []string{}
	}
	if c := r.calendar; c != nil {
		rep.Calendar.Add(c.Counts)
		for k, v := range c.Omissions {
			if k == store.OmitCalendarUnmapped || k == store.OmitCalendarRefused {
				continue // every source recounts what is still missing, this rebuild's share included
			}
			rep.Omissions[k] += v
		}
	}
	var (
		changes   []Change
		failures  []sourceFailure
		committed int
		decoded   bool
		stopped   error // cancellation: the sources after it are not tried
		retained  bool
	)
	// settle books one source's outcome, whichever kind of source it is.
	settle := func(key string, sr SourceReport, didDecode bool, err error) {
		if err != nil {
			retained = retained || errors.Is(err, ErrOWASnapshotRetained)
			// Cancelling removes the snapshot a source is still reading, so its failure can look like
			// a damaged cache: the cancellation is the real reason.
			if stopped = ctx.Err(); stopped == nil {
				coded := codedOf(err)
				failures = append(failures, sourceFailure{key, err, coded})
				rep.Sources = append(rep.Sources, SourceReport{Source: key, Status: StatusFailed, Error: &SourceError{Code: coded.Code, Message: bodyMessage(coded), Fix: coded.Fix}})
				r.progress("%s: failed (%s)", key, coded.Code)
				return
			}
			if errors.Is(err, ErrOWASnapshotRetained) {
				coded := errs.Interrupted()
				coded.Message += "; " + ErrOWASnapshotRetained.Error()
				rep.Sources = append(rep.Sources, SourceReport{Source: key, Status: StatusFailed,
					Error: &SourceError{Code: coded.Code, Message: coded.Message, Fix: coded.Fix}})
				r.progress("%s: %s", key, ErrOWASnapshotRetained.Error())
				return
			}
			// The calendar can commit before its following stage observes cancellation.
			if sr.Source == "" || sr.Source != key || sr.Counts == nil || sr.Error != nil ||
				(sr.Status != StatusOK && sr.Status != StatusOmissions) {
				return
			}
		}
		committed++
		decoded = decoded || didDecode
		rep.Sources = append(rep.Sources, sr)
		for k, v := range sr.Omissions {
			rep.Omissions[k] += v
		}
	}
	for _, src := range sources {
		if stopped = ctx.Err(); stopped != nil {
			break
		}
		sr, didDecode, err := r.safeSource(ctx, src, &rep, &changes)
		if settle(src.Key(), sr, didDecode, err); stopped != nil {
			break
		}
	}
	if stopped == nil && r.outlookOn() {
		for _, o := range r.outlookSources(ctx, &rep) {
			if o.optional {
				rep.Sources = append(rep.Sources, o.report)
				r.progress("%s: %s", o.key, o.report.Status)
				continue
			}
			if o.note {
				rep.Sources = append(rep.Sources, o.report)
				r.progress("%s: %s", o.key, o.report.Status)
				continue
			}
			if o.err != nil && r.o.OutlookImplicit && ctx.Err() == nil {
				rep.Sources = append(rep.Sources, unavailableSource(o.key, codedOf(o.err)))
				r.progress("%s: %s", o.key, StatusUnavailable)
				continue
			}
			settle(o.key, o.report, o.decoded, o.err)
		}
	}
	if stopped == nil {
		stopped = ctx.Err()
	}
	var linkErr error
	if stopped == nil && r.o.OutlookLink != "" && r.outlookOn() {
		linkErr = r.linkOutlook(ctx)
	}
	if stopped == nil && linkErr == nil && r.outlookOn() {
		r.autoLinkOutlook(ctx)
	}
	if len(r.transcripts) > 0 {
		rep.Transcripts = &store.TranscriptCounts{}
		for _, c := range r.transcripts {
			rep.Transcripts.Add(c)
		}
	}
	if stopped == nil {
		stopped = ctx.Err()
	}
	rep.FinishedAt = time.Now().UTC()
	switch {
	case stopped != nil && committed > 0:
		rep.Status = StatusPartial
	case stopped != nil || (len(failures) > 0 && committed == 0):
		rep.Status = StatusFailed
	case len(failures) > 0:
		rep.Status = StatusPartial
	case lost(rep.Omissions) > 0:
		rep.Status = StatusOmissions
	case !decoded:
		rep.Status = StatusUnchanged
	default:
		rep.Status = StatusOK
	}
	var resultErr error
	switch {
	case stopped != nil:
		resultErr = stopped
	case linkErr != nil:
		resultErr = linkErr // the operator's mistake comes first; the sources are committed
	case len(failures) == 0:
		resultErr = nil
	case committed == 0:
		resultErr = failures[0].err
	default:
		resultErr = errs.PartialSync(describe(failures))
	}
	if retained && !errors.Is(resultErr, ErrOWASnapshotRetained) {
		resultErr = errors.Join(resultErr, ErrOWASnapshotRetained)
	}
	return rep, changes, resultErr
}

// sourceFailure is a source that failed and why.
type sourceFailure struct {
	source string
	err    error
	coded  *errs.Coded
}

func describe(fs []sourceFailure) string {
	parts := make([]string, len(fs))
	for i, f := range fs {
		parts[i] = fmt.Sprintf("%s (%s)", f.source, f.coded.Code)
	}
	return strings.Join(parts, ", ")
}

// codedOf is err as a coded error, wrapping anything else as an internal error.
func codedOf(err error) *errs.Coded {
	var coded *errs.Coded
	if errors.As(err, &coded) {
		return coded
	}
	return errs.Internal(err)
}

// bodyMessage is a coded error's message with its cause, as the CLI prints it.
func bodyMessage(c *errs.Coded) string {
	if c.Code == errs.CodeDBError && c.Unwrap() != nil {
		return c.Message + ": " + c.Unwrap().Error()
	}
	return c.Message
}

// contained runs fn and turns a panic into an internal error, so a bug never crashes the caller.
func contained(fn func() error) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = errs.Internal(fmt.Errorf("panic while syncing: %v", p))
		}
	}()
	return fn()
}

// safeSource is source with a bug that panics while decoding contained: the source's transaction
// and snapshot are already unwound by their own defers, so the panic becomes that source's
// internal error and the other sources still run.
func (r *runner) safeSource(ctx context.Context, src teamsdesktop.Source, rep *Report, changes *[]Change) (sr SourceReport, decoded bool, err error) {
	defer func() {
		if p := recover(); p != nil {
			sr, decoded, err = SourceReport{}, false, errs.Internal(fmt.Errorf("panic while syncing: %v", p))
		}
	}()
	return r.source(ctx, src, rep, changes)
}

// runCounts is the counts_json of a sync_runs row.
type runCounts struct {
	Conversations store.Counts `json:"conversations"`
	Messages      store.Counts `json:"messages"`
	People        store.Counts `json:"people"`
	Activity      store.Counts `json:"activity"`
	Records       store.Counts `json:"records"`
	// Calendar is what the derivation of the calendar tables did in this source's transaction.
	Calendar store.CalendarCounts `json:"calendar"`
}

func (r *runner) source(ctx context.Context, src teamsdesktop.Source, rep *Report, changes *[]Change) (SourceReport, bool, error) {
	begun := time.Now().UTC()
	fp, err := teamsdesktop.FingerprintOf(src)
	if err != nil {
		return SourceReport{}, false, err
	}
	if r.o.Account == nil {
		pending, err := r.st.CalendarReplayPending(ctx, src.Key())
		if err != nil {
			return SourceReport{}, false, errs.DBError(err)
		}
		last, err := r.st.LastFingerprint(ctx, src.Key())
		if err != nil {
			return SourceReport{}, false, errs.DBError(err)
		}
		if last == fp && !r.o.FullRead && !pending { // pending positives cannot be skipped by an unchanged source
			// Nothing was read, but what the calendar could not use before it still cannot: a sync
			// that reports nothing missing while data is missing is wrong.
			losses, err := r.st.CalendarLosses(ctx, src.Key(), nil)
			if err != nil {
				return SourceReport{}, false, errs.DBError(err)
			}
			status := StatusUnchanged
			if lost(losses) > 0 {
				status = StatusOmissions
			} else {
				losses = nil
			}
			if err := r.st.RecordRun(ctx, store.Run{StartedAt: begun, FinishedAt: time.Now().UTC(), Source: src.Key(), Fingerprint: fp, Status: status, Omissions: losses}); err != nil {
				return SourceReport{}, false, errs.DBError(err)
			}
			r.progress("%s: %s", src.Key(), status)
			return SourceReport{Source: src.Key(), Status: status, Omissions: losses}, false, nil
		}
	} else {
		fp = "" // a filtered run says nothing about the other accounts
	}

	snap, cleanup, err := teamsdesktop.Snapshot(ctx, src)
	defer cleanup()
	if err != nil {
		return SourceReport{}, false, err
	}
	if d, _ := time.ParseDuration(os.Getenv(testPauseEnv)); d > 0 { // test hook for the e2e tests
		_, _ = fmt.Fprintln(os.Stderr, testPauseMarker) // lets a test signal from inside the pause
		if os.Getenv(testPauseStubbornEnv) == "1" {
			time.Sleep(d) // a stop that does not finish, so a test can send the second signal
		} else {
			select {
			case <-time.After(d):
			case <-ctx.Done():
				return SourceReport{}, false, ctx.Err()
			}
		}
	}

	afterSnapshot()

	w, omissions, redacted, err := r.apply(ctx, src.Key(), snap, begun, fp, r.o.FullRead)
	if errors.Is(err, errMemoConflict) {
		// A record rewrote a row a skipped record vouched for. The read was rolled back; read the
		// whole source in full, which needs no vouching.
		w, omissions, redacted, err = r.apply(ctx, src.Key(), snap, begun, fp, true)
	}
	if err != nil {
		return SourceReport{}, false, err
	}
	status := StatusOK
	if lost(omissions) > 0 {
		status = StatusOmissions
	}
	add(&rep.Conversations, w.counts.Conversations)
	add(&rep.Messages, w.counts.Messages)
	add(&rep.People, w.counts.People)
	add(&rep.Activity, w.counts.Activity)
	add(&rep.Records, w.counts.Records)
	rep.Calendar.Add(w.counts.Calendar)
	if r.transcripts == nil {
		r.transcripts = map[string]store.TranscriptCounts{}
	}
	for account, c := range w.transcripts {
		r.transcripts[account] = c
	}
	rep.Redacted += redacted
	*changes = append(*changes, w.changes...)
	r.progress("%s: %s (%d messages, %d conversations, %d activity items, %d records)", src.Key(), status, w.counts.Messages.Seen, w.counts.Conversations.Seen, w.counts.Activity.Seen, w.counts.Records.Seen)
	counts := SourceCounts{Conversations: w.counts.Conversations, Messages: w.counts.Messages, People: w.counts.People, Activity: w.counts.Activity, Records: w.counts.Records, Calendar: w.counts.Calendar}
	return SourceReport{Source: src.Key(), Status: status, Omissions: omissions, Redacted: redacted, Accounts: w.accounts(), Counts: &counts}, true, nil
}

// apply reads the snapshot into one transaction and commits it. With full set no record is
// skipped. Nothing is kept unless it returns nil.
func (r *runner) apply(ctx context.Context, source, snap string, begun time.Time, fp string, full bool) (*writer, map[string]int, int, error) {
	sess, err := r.st.Begin(ctx)
	if err != nil {
		return nil, nil, 0, errs.DBError(err)
	}
	defer sess.Rollback() // a no-op after Commit; on any failure nothing of this source is kept
	w := &writer{ctx: ctx, sess: sess, seenAcct: map[[2]string]bool{}, people: map[[2]string]teamsdesktop.Person{}}
	w.memo = &memo{source: source, full: full, filtered: r.o.Account != nil, changed: map[byte]map[int64]struct{}{}, hashes: map[byte]map[int64][store.DigestLen]byte{},
		loadTyped: sess.LoadTypedMemo, rowHashes: sess.RowHashesOf, putTyped: sess.PutTypedMemo, loadRecords: sess.LoadRecordMemos,
		deleteKeys: sess.DeleteTypedMemoKeys, deleteDBs: sess.DeleteTypedMemoOutside}
	beforeRead(w)
	omissions, err := teamsdesktop.ReadWith(ctx, snap, r.o.Account, teamsdesktop.ReadOptions{Sig: r.sig, Skip: w.skip}, w.add)
	if err != nil {
		return nil, nil, 0, err
	}
	if w.memo.err != nil {
		return nil, nil, 0, errs.DBError(w.memo.err)
	}
	w.memo.finishTyped()
	generic, redacted, err := w.readGeneric(ctx, snap, source, r.o.Account, r.sig, begun)
	if err != nil {
		return nil, nil, 0, err
	}
	if w.memo.err != nil {
		return nil, nil, 0, errs.DBError(w.memo.err)
	}
	cal, err := sess.DeriveCalendarObservation(ctx, source, begun, calendarZone(), w.present,
		w.censusComplete && lost(generic) == 0, r.o.Account != nil)
	if err != nil {
		return nil, nil, 0, asCoded(err)
	}
	w.counts.Calendar = cal.Counts
	if err := w.finish(); err != nil {
		return nil, nil, 0, err
	}
	// The messages are flushed now: the transcript parts of the accounts this source wrote to are
	// rebuilt from every notice the archive holds for them, in the source's own transaction.
	if w.transcripts, err = deriveTranscripts(sess, ctx, w.accounts()); err != nil {
		return nil, nil, 0, asCoded(err)
	}
	if conflictFn(w.memo) {
		return nil, nil, 0, errMemoConflict
	}
	if err := w.writeMemo(); err != nil {
		return nil, nil, 0, errs.DBError(err)
	}
	mergeOmissions(&omissions, generic)
	mergeOmissions(&omissions, cal.Omissions)
	status := StatusOK
	if lost(omissions) > 0 {
		status = StatusOmissions
		fp = ""
	}
	if cal.ReplayPending {
		fp = ""
	}
	if len(omissions) == 0 {
		omissions = nil
	}
	if err := sess.RecordRun(ctx, store.Run{StartedAt: begun, FinishedAt: time.Now().UTC(), Source: source, Fingerprint: fp, Status: status, Counts: w.counts, Omissions: omissions, SourceAccounts: w.accounts()}); err != nil {
		return nil, nil, 0, errs.DBError(err)
	}
	if err := sess.Commit(); err != nil {
		return nil, nil, 0, errs.DBError(err)
	}
	afterApply(w)
	return w, omissions, redacted, nil
}

// writer maps records as Read decodes them and hands them to the source's transaction in batches
// of at most batchSize, so memory stays bounded. People are merged per (tenant, id) and applied
// once at the end: the name of the newest sighting wins and SeenAt is the newest sighting, so the
// result does not depend on record order and a repeated sync changes nothing. Account rows are
// applied before the first record of that account.
type writer struct {
	ctx            context.Context
	sess           *store.Session
	seenAcct       map[[2]string]bool
	convs          []teamsdesktop.Conversation
	msgs           []teamsdesktop.Message
	acts           []teamsdesktop.Activity
	recs           []teamsdesktop.GenericRecord
	recBytes       int
	people         map[[2]string]teamsdesktop.Person
	present        []string // the databases the generic read found: the accounts whose cache was read
	censusComplete bool
	counts         runCounts
	changes        []Change // held until the source commits
	// transcripts is what deriving the transcript parts of this source's accounts counted.
	transcripts map[string]store.TranscriptCounts

	memo *memo
	// Who produced each pending row, parallel to convs, msgs and acts; nil when the record is not
	// remembered.
	convOwners, msgOwners, actOwners []*memoEntry
}

// ensureAccount applies the account row before the first record of that account.
func (w *writer) ensureAccount(acct teamsdesktop.Account) error {
	if k := [2]string{acct.TenantID, acct.UserID}; !w.seenAcct[k] {
		if err := w.sess.ApplyAccount(w.ctx, acct); err != nil {
			return asCoded(err)
		}
		w.seenAcct[k] = true
	}
	return nil
}

func (w *writer) add(acct teamsdesktop.Account, kind string, v any) error {
	if err := w.ensureAccount(acct); err != nil {
		return err
	}
	switch kind {
	case teamsdesktop.KindReplyChain:
		ms, ps, err := teamsdesktop.MapReplyChain(acct, v)
		if err != nil {
			return err
		}
		w.addPeople(ps)
		owner := w.register(ps)
		for _, m := range ms {
			w.msgs = append(w.msgs, m)
			w.msgOwners = append(w.msgOwners, owner)
			if len(w.msgs) >= batchSize {
				if err := w.flushMessages(); err != nil {
					return err
				}
			}
		}
	case teamsdesktop.KindConversation:
		c, ps, err := teamsdesktop.MapConversation(acct, v)
		if err != nil {
			return err
		}
		w.addPeople(ps)
		w.convOwners = append(w.convOwners, w.register(ps))
		if w.convs = append(w.convs, c); len(w.convs) >= batchSize {
			return w.flushConversations()
		}
	case teamsdesktop.KindActivity:
		a, err := teamsdesktop.MapActivity(acct, v)
		if err != nil {
			return err
		}
		w.actOwners = append(w.actOwners, w.register(nil))
		if w.acts = append(w.acts, a); len(w.acts) >= batchSize {
			return w.flushActivity()
		}
	}
	return nil
}

func (w *writer) flushConversations() error {
	if len(w.convs) == 0 {
		return nil
	}
	if err := beforeFlush("conversation", len(w.convs)); err != nil {
		return err
	}
	n, rows, err := w.sess.ApplyConversationsRows(w.ctx, w.convs)
	if err != nil {
		return asCoded(err)
	}
	add(&w.counts.Conversations, n)
	w.memo.applied(store.RowConversation, rows, w.convOwners)
	w.convs, w.convOwners = nil, nil
	return nil
}

func (w *writer) flushMessages() error {
	if len(w.msgs) == 0 {
		return nil
	}
	if err := beforeFlush("message", len(w.msgs)); err != nil {
		return err
	}
	n, ch, rows, err := w.sess.ApplyMessagesRows(w.ctx, w.msgs)
	if err != nil {
		return asCoded(err)
	}
	add(&w.counts.Messages, n)
	for _, x := range ch {
		w.changes = append(w.changes, Change{Kind: kindMessage, Change: x.Change, Key: x.Key})
	}
	w.memo.applied(store.RowMessage, rows, w.msgOwners)
	w.msgs, w.msgOwners = nil, nil
	return nil
}

func (w *writer) flushActivity() error {
	if len(w.acts) == 0 {
		return nil
	}
	if err := beforeFlush("activity", len(w.acts)); err != nil {
		return err
	}
	n, ch, rows, err := w.sess.ApplyActivityRows(w.ctx, w.acts)
	if err != nil {
		return asCoded(err)
	}
	add(&w.counts.Activity, n)
	for _, x := range ch {
		w.changes = append(w.changes, Change{Kind: kindActivity, Change: x.Change, Key: x.Key})
	}
	w.memo.applied(store.RowActivity, rows, w.actOwners)
	w.acts, w.actOwners = nil, nil
	return nil
}

// recordBatchBytes caps the decoded bytes of one batch of generic records, so a few very large
// values flush sooner than batchSize records would (a variable so a test can lower it).
var recordBatchBytes = 4 << 20

// readGeneric archives every record of the object stores that no typed mapper consumes. First it
// clears the rows whose database or store name is denied now, or whose key scrubs differently
// (credential material is cleared, not kept). Right after each database is read it flushes that
// database's records and, when the database was read completely, marks the rows that are not seen
// any more as removed, so the keys seen are dropped before the next database is read. Then it
// marks the rows of databases the origin no longer holds. Marking is skipped for an incomplete or
// unreadable database, and entirely when ReadGeneric fails (the source then fails and nothing of
// it is kept). It returns the omissions the generic read counted and how many values it redacted.
func (w *writer) readGeneric(ctx context.Context, snap, source string, account *teamsdesktop.Account, sig []byte, at time.Time) (map[string]int, int, error) {
	// The purges come first: a row they clear is then never rewritten, value and all, by the
	// removal marks below, which would leave a copy of the value in space the purge cannot see.
	if _, err := w.sess.PurgeDenied(source, deniedFn, at); err != nil {
		return nil, 0, asCoded(err)
	}
	if _, err := w.sess.PurgeUnscrubbedKeys(source, teamsdesktop.Scrub, at); err != nil {
		return nil, 0, asCoded(err)
	}
	opts := teamsdesktop.GenericOptions{Sig: sig, Known: w.known, OnDatabase: func(db string, complete bool, seen map[string]map[string]struct{}) error {
		w.memo.gen, w.memo.genDB = nil, "" // the next database loads its own
		if !complete {
			return nil
		}
		if err := w.flushRecords(source, at); err != nil {
			return err
		}
		if _, err := w.sess.MarkRecordsRemoved(source, db, seen, at); err != nil {
			return asCoded(err)
		}
		return nil
	}}
	res, err := readGenericFn(ctx, snap, account, genericBudget, opts, func(rec teamsdesktop.GenericRecord) error {
		w.recs = append(w.recs, rec)
		if w.recBytes += len(rec.KeyJSON) + len(rec.ValueJSON); len(w.recs) >= batchSize || w.recBytes >= recordBatchBytes {
			return w.flushRecords(source, at)
		}
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	if err := w.flushRecords(source, at); err != nil {
		return nil, 0, err
	}
	w.censusComplete = res.CensusComplete
	if res.CensusComplete {
		w.present = res.Present
		if _, err := w.sess.MarkDatabasesRemoved(source, res.Present, account, at); err != nil {
			return nil, 0, asCoded(err)
		}
	} else {
		w.present = nil
	}
	return res.Omissions, res.Redacted, nil
}

func (w *writer) flushRecords(source string, at time.Time) error {
	if len(w.recs) == 0 {
		return nil
	}
	if err := beforeFlush("record", len(w.recs)); err != nil {
		return err
	}
	n, err := w.sess.UpsertRecords(source, w.recs, at)
	if err != nil {
		return asCoded(err)
	}
	add(&w.counts.Records, n)
	w.recs, w.recBytes = nil, 0
	return nil
}

// mergeOmissions adds the generic read's omission counts to the typed read's. A truncated log
// tail is one fact both reads see, so it takes the larger count instead of the sum.
func mergeOmissions(into *map[string]int, from map[string]int) {
	if *into == nil {
		*into = map[string]int{}
	}
	for k, v := range from {
		if k == "truncated_log_tail" {
			(*into)[k] = max((*into)[k], v)
		} else {
			(*into)[k] += v
		}
	}
}

// finish flushes what is left (conversations first) and applies the merged people.
func (w *writer) finish() error {
	if err := w.flushConversations(); err != nil {
		return err
	}
	if err := w.flushMessages(); err != nil {
		return err
	}
	if err := w.flushActivity(); err != nil {
		return err
	}
	n, err := w.sess.ApplyPeople(w.ctx, w.peopleList())
	if err != nil {
		return asCoded(err)
	}
	add(&w.counts.People, n)
	return nil
}

// accounts lists the accounts the source had records for, as "<tenantId>/<userId>".
func (w *writer) accounts() []string {
	out := make([]string, 0, len(w.seenAcct))
	for k := range w.seenAcct {
		out = append(out, k[0]+"/"+k[1])
	}
	sort.Strings(out)
	return out
}

func (w *writer) addPeople(ps []teamsdesktop.Person) {
	for _, p := range ps {
		k := [2]string{p.TenantID, p.ID}
		old, ok := w.people[k]
		if !ok {
			w.people[k] = p
			continue
		}
		if (!p.SeenAt.Before(old.SeenAt) && p.DisplayName != "") || old.DisplayName == "" {
			old.DisplayName = p.DisplayName
		}
		if p.SeenAt.After(old.SeenAt) {
			old.SeenAt = p.SeenAt
		}
		w.people[k] = old
	}
}

func (w *writer) peopleList() []teamsdesktop.Person {
	out := make([]teamsdesktop.Person, 0, len(w.people))
	for _, p := range w.people {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].TenantID != out[j].TenantID {
			return out[i].TenantID < out[j].TenantID
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// migrationError is a failed archive rederivation or backfill: cancellation as itself, anything else
// (a contained panic included) as an archive error.
func migrationError(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return errs.DBError(err)
}

// asCoded leaves coded and cancellation errors alone and wraps everything else as an archive error.
func asCoded(err error) error {
	var coded *errs.Coded
	if errors.As(err, &coded) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return errs.DBError(err)
}

// Test seams: the most records the syncer hands the store at once, a hook called before each
// batch is applied, and a hook called once a source's snapshot is taken, before its transaction
// begins.
var (
	discoverSources = teamsdesktop.Discover
	genericBudget   = teamsdesktop.DefaultGenericBudget
	deniedFn        = teamsdesktop.Denied
	readGenericFn   = teamsdesktop.ReadGeneric
	ensureCalendar  = func(ctx context.Context, st *store.Store, at time.Time) (*store.CalendarResult, error) {
		return st.EnsureCalendar(ctx, calendarZone(), at)
	}
	ensureTranscripts = (*store.Store).EnsureTranscriptParts
	// scoutArchiveRescrub is RescrubScoutArchive; tests make it fail.
	scoutArchiveRescrub = RescrubScoutArchive
	deriveTranscripts   = (*store.Session).DeriveTranscriptParts
	calendarZone        = func() *time.Location { return time.Local }
	rederiveArchive     = func(ctx context.Context, st *store.Store) (*store.Migration, error) { return st.Rederive(ctx) }
	// backfillApplications is store.BackfillMessageApplications; tests make it fail.
	backfillApplications = (*store.Store).BackfillMessageApplications
	batchSize            = 2000
	beforeFlush          = func(kind string, n int) error { return nil }
	afterSnapshot        = func() {}
	afterApply           = func(*writer) {}
	beforeRead           = func(*writer) {}
	memoSignature        = teamsdesktop.MemoSignature
	conflictFn           = (*memo).conflict
	// clearPurgedLog is store.ClearPurgedLog; tests make it fail or stay pending.
	clearPurgedLog = (*store.Store).ClearPurgedLog
	// vacuumOnce is store.VacuumOnce; tests make it fail or stay pending.
	vacuumOnce  = (*store.Store).VacuumOnce
	vacuumState = (*store.Store).VacuumState
)
