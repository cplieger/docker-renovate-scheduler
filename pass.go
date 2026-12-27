package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/cplieger/forgeapi/v3"
	"github.com/cplieger/forgeapi/v3/creds"
	"github.com/cplieger/forgeapi/v3/github/apps"
	"github.com/cplieger/go/scheduler/v3/trigger"
)

const (
	// maxEntryBytes is the longest repositories entry one run can take:
	// Linux holds each environment string, RENOVATE_REPOSITORIES=[<entry>]
	// and its NUL, to MAX_ARG_STRLEN (128 KiB) and refuses a longer one with
	// E2BIG.
	maxEntryBytes = 128<<10 - len("RENOVATE_REPOSITORIES=[]") - 1

	resultDiscoveryFailed = "discovery_failed"
	resultDiscoveryEmpty  = "discovery_empty"

	repositoryFinishedMsg = "repository finished"
	listFailedReason      = "failed: the GitHub App installation's repositories could not be listed (see the container log stream)"
	notInstalledReason    = "failed: a repository is not in the GitHub App installation (see the container log stream)"
	discoveryFailedReason = "failed: the discovery run gave no repository list (see the container log stream)"
)

// errShutdownWait is a rate-limit wait that shutdown ended.
var errShutdownWait = errors.New("shutdown during the token's rate-limit wait")

// passOrder ranks results, worst first: a pass ends with the worst of its
// repositories' results and its own.
var passOrder = []string{
	resultDiscoveryFailed, resultContained, resultStartFailed, resultTimedOut, resultTokenFailed, resultFailed,
	resultAborted, resultTokenUnavailable, resultRepositoryError, resultDiscoveryEmpty, resultComplete,
}

// pass is one job in progress: its worst result so far, with that result's
// exit code and reason, its counts, and the failures an outage can cause,
// which it logs once it knows whether the job tolerates them.
type pass struct {
	d         *daemon
	j         *trigger.Job[runPayload]
	shutdown  <-chan struct{}
	contained map[uint32]bool // the UIDs of the contained record as runRepositories read it
	start     time.Time
	failStart time.Time // where the job's outage failures count from (tolerate)
	result    string
	reason    string
	errored   []erroredRepo
	outages   []outage
	unrun     []string // the repositories the deadline cut or left out
	refused   int      // the repositories in a row whose token GitHub refused
	exitCode  int
	repos     int
	complete  int
	finished  bool // j is finished: cancelled by shutdown, or contained
}

type erroredRepo struct {
	name string
	res  runResult
}

type outage struct {
	err error
	msg string
}

// end makes result the job's when it is worse than the job's so far.
func (p *pass) end(result string, exitCode int, reason string) {
	if p.result == "" || slices.Index(passOrder, result) < slices.Index(passOrder, p.result) {
		p.result, p.exitCode, p.reason = result, exitCode, reason
	}
}

// runPass runs j inside one deadline RUN_TIMEOUT from now: the repositories
// it names, or a discovery run's list, then one run per repository in order,
// each as the repository's own UID. In App mode a listing token, which a full
// pass's discovery run also gets, then reads the installation's repositories
// list, and each run gets a token for its repository alone; in token mode
// every run gets the operator's own token.
func (d *daemon) runPass(runCtx context.Context, shutdown <-chan struct{}, j *trigger.Job[runPayload], start time.Time) {
	ctx, cancel := context.WithTimeout(runCtx, d.timeout)
	defer cancel()
	p := &pass{d: d, j: j, shutdown: shutdown, start: start, failStart: start, exitCode: noExitCode}
	p.logReplaced()
	if d.app != nil {
		p.runApp(ctx)
	} else {
		p.runToken(ctx)
	}
	if !p.finished {
		p.conclude(ctx)
	}
}

// replacedSettings are settings drs sets on every run of a pass, beating the
// operator's: Renovate's config-file deletes, off (every run reads the files).
var replacedSettings = [...]string{"RENOVATE_DELETE_CONFIG_FILE", "RENOVATE_DELETE_ADDITIONAL_CONFIG_FILE"}

// logReplaced names once per pass each setting drs replaces that the pass's
// runs would otherwise get from drs's or the trigger's environment: a warning
// for replacedSettings, and for a full pass's autodiscoverFilter, which
// discovery obeys, a line that says where it holds.
func (p *pass) logReplaced() {
	env := runEnv(os.Environ(), p.j.Payload.Env, p.d.keepEnv, p.d.app != nil)
	if len(p.j.Payload.Repos) == 0 && setsKey(env, envAutodiscoverFilter) {
		slog.Info("discovery uses this filter; each repository's run gets one that names it alone",
			"trigger", p.j.Trigger, "setting", envAutodiscoverFilter)
	}
	for _, name := range replacedSettings {
		if setsKey(env, name) {
			slog.Warn("drs replaces this setting on the pass's runs", "trigger", p.j.Trigger, "setting", name)
		}
	}
}

// runToken runs each repository on the operator's token.
func (p *pass) runToken(ctx context.Context) {
	entries, ok := p.entries(ctx, "")
	switch {
	case !ok:
	case len(entries) == 0:
		p.end(resultDiscoveryEmpty, 0, "")
	default:
		p.runRepositories(ctx, entries, nil)
	}
}

// entries are the repositories the pass runs: those j names, or the
// discovery run's list on token. ok is false when discovery ended the job.
func (p *pass) entries(ctx context.Context, token string) (entries []repoEntry, ok bool) {
	if entries = namedRepos(p.j.Payload.Repos); len(entries) > 0 {
		return entries, true
	}
	return p.discover(ctx, token)
}

func (p *pass) runApp(ctx context.Context) {
	list, failed, reason, ok := p.mint(ctx, discoveryGrant())
	if !ok {
		if !p.finished {
			p.end(failed, noExitCode, reason)
		}
		return
	}
	endList := sync.OnceFunc(func() { list.revoke(p.j.Trigger) })
	defer endList()
	// The pass's first run is its discovery run, or with named repositories
	// a run of the first: the trigger's variables are judged against its environment.
	own, trig, first := os.Environ(), p.j.Payload.Env, (*repoEntry)(nil)
	if named := namedRepos(p.j.Payload.Repos); len(named) > 0 {
		first = &named[0]
	}
	left, flags := envNotes(trig, runEnvironment(p.d.discovery, true, "", p.d.keepEnv, own, trig, first), true)
	logRunEnv("the trigger's environment", slog.LevelWarn, left, flags)

	entries, ok := p.entries(ctx, list.token)
	if !ok {
		return
	}
	if p.stop(ctx, "installation list", repoNames(entries)) {
		return
	}
	ids, err := p.installation(ctx, list.src, len(p.j.Payload.Repos) == 0)
	endList()
	switch {
	case err == nil && len(entries) == 0:
		p.end(resultDiscoveryEmpty, 0, "")
	case err == nil:
		p.runRepositories(ctx, entries, ids)
	case transientMintError(err):
		p.outages = append(p.outages, outage{msg: "github app installation repositories not listed", err: err})
		p.end(resultTokenUnavailable, noExitCode, listFailedReason)
	default:
		slog.Error("github app installation repositories not listed", "trigger", p.j.Trigger, "error", err, "hint", mintHint(err))
		p.end(resultTokenFailed, noExitCode, listFailedReason)
	}
}

// mint is a token of grant (daemon.mint), or with ok false the result and
// reason its failure gives: an outage's for one GitHub or the deadline may
// cause (transientMintError), a hard one's for a refusal. A shutdown during
// its wait finishes j instead (finished, no result).
func (p *pass) mint(ctx context.Context, grant creds.AppGrant) (tok appToken, failed, reason string, ok bool) {
	tok, err := p.d.mint(ctx, p.shutdown, p.j.Trigger, grant, &p.failStart)
	switch {
	case err == nil:
		return tok, "", "", true
	case errors.Is(err, errShutdownWait):
		cancelJobForShutdown(p.j, "token wait", time.Since(p.start))
		p.finished = true
		return appToken{}, "", "", false
	case transientMintError(err):
		p.outages = append(p.outages, outage{msg: "renovate run skipped: github app token unavailable", err: err})
		return appToken{}, resultTokenUnavailable, mintFailedReason, false
	}
	slog.Error("github app token request failed", "trigger", p.j.Trigger, "error", err, "hint", mintHint(err))
	return appToken{}, resultTokenFailed, mintFailedReason, false
}

// discover runs the discovery worker, in App mode on the listing token, and
// reads the repositories Renovate would run, none included; a run that fails
// or a list it cannot read is the job's result, and ok is false.
func (p *pass) discover(ctx context.Context, token string) (entries []repoEntry, ok bool) {
	w := p.d.discovery
	if err := p.d.gate.do(ctx, func(ctx context.Context) error { return ensureRepoState(ctx, w.uid, w.gid, false) }); err != nil {
		if p.stop(ctx, "preflight", nil) {
			return nil, false
		}
		logDirError("repository state folder preflight failed", repoStateRoot, err,
			"drs keeps each repository's state in a folder of its UID's under "+repoStateRoot)
		p.end(resultStartFailed, noExitCode, failureReason(runStartFailed, "", 0))
		return nil, false
	}
	if p.stop(ctx, "preflight", nil) {
		return nil, false
	}
	timeout, limit, bound := p.runLimit(ctx)
	l := discoveryStart(w, token, p.d.keepEnv, os.Environ(), p.j.Payload.Env)
	res := p.d.runOnce(ctx, timeout, p.j.Trigger, &l, p.d.command)
	switch res.outcome {
	case runComplete:
	case runContained:
		p.d.contain(p.j, p.start, res, p.counts())
		p.finished = true
		return nil, false
	case runStartFailed, runTimedOut:
		p.end(resultOf(res), res.exitCode, failureReason(res.outcome, limit, bound))
		return nil, false
	default:
		p.end(resultDiscoveryFailed, res.exitCode, discoveryFailedReason)
		return nil, false
	}
	entries, err := readDiscovered(res.report)
	switch {
	case err != nil:
		slog.Error("discovery gave no repository list", "trigger", p.j.Trigger, "error", err,
			"fix", "Renovate's own output says what it discovered")
		p.end(resultDiscoveryFailed, 0, discoveryFailedReason)
	case len(entries) == 0:
		slog.Warn("discovery listed no repository", "trigger", p.j.Trigger,
			"fix", "check Renovate's autodiscover settings, or list RENOVATE_REPOSITORIES in "+envRunKeepEnv)
	}
	return entries, err == nil
}

// readDiscovered is the list the discovery run wrote, Renovate's
// repositories: each entry a repository's name, or an object whose
// repository field names it beside that repository's own settings, kept as
// compact JSON.
func readDiscovered(data []byte) ([]repoEntry, error) {
	if len(data) == 0 {
		return nil, errors.New("renovate wrote no repository list")
	}
	if !json.Valid(data) {
		return nil, errors.New("the repository list is not valid JSON")
	}
	if !bytes.HasPrefix(bytes.TrimSpace(data), []byte("[")) {
		return nil, errors.New("the repository list is not a JSON array")
	}
	var raw []json.RawMessage
	_ = json.Unmarshal(data, &raw) // valid JSON that opens with [ is an array
	entries := make([]repoEntry, 0, len(raw))
	for i, e := range raw {
		var name string
		if json.Unmarshal(e, &name) != nil {
			// Renovate reads the repository key exactly; a struct field would
			// also take Repository or REPOSITORY.
			var fields map[string]json.RawMessage
			_ = json.Unmarshal(e, &fields)
			_ = json.Unmarshal(fields["repository"], &name)
		}
		if name == "" {
			return nil, fmt.Errorf("entry %d of the repository list names no repository", i)
		}
		var compact bytes.Buffer
		_ = json.Compact(&compact, e) // e is valid JSON: Unmarshal took the list
		entries = append(entries, repoEntry{name: name, entry: compact.Bytes(), discovered: true})
	}
	return entries, nil
}

// installation maps each repository the installation reaches, by its
// lower-cased full name, to its GitHub ID, read under src's token, and for
// a full pass forgets the repositories it no longer reaches (forgetUnlisted).
func (p *pass) installation(ctx context.Context, src *creds.AppSource, full bool) (map[string]int64, error) {
	conn := appConnection(p.d.app)
	conn.Credential = src
	c, err := forgeapi.Open(ctx, conn, slices.Concat(appSourceOptions(), p.d.sourceOpts)...)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	repos, err := forgeapi.ListAll(ctx, func(ctx context.Context, opts ...forgeapi.ListOption) (forgeapi.Page[forgeapi.Repository], error) {
		return apps.ListInstallationRepos(ctx, c, opts...)
	}, func(r forgeapi.Repository) int64 { return r.ForgeID })
	if err != nil {
		return nil, err
	}
	ids := make(map[string]int64, len(repos))
	for i := range repos {
		ids[strings.ToLower(repos[i].Ref.Selector)] = repos[i].ForgeID
	}
	if full {
		p.forgetUnlisted(ctx, c, ids)
	}
	return ids, nil
}

// forgetUnlisted removes, through the gate, the state of each repository of
// the UID table that ids, the installation's whole list, does not hold and
// GitHub confirms gone from the installation by its ID through c (a list can
// miss a repository that moves while it is paged); its UID stays retired, so
// no other repository gets it. Any doubt keeps the state, a failed removal is
// logged, and the next full pass tries again. A UID's GID is its number, as
// newWorker gives it.
func (p *pass) forgetUnlisted(ctx context.Context, c *forgeapi.Client, ids map[string]int64) {
	listed := make(map[int64]bool, len(ids))
	for _, id := range ids {
		listed[id] = true
	}
	var gone []uidRow
	if p.d.gate.do(ctx, func(context.Context) error { gone = p.d.uids.absent(listed); return nil }) != nil {
		return
	}
	for _, r := range gone {
		var held bool
		if stopping(p.shutdown) || p.d.gate.do(ctx, func(context.Context) error {
			var err error
			held, err = hasRepoState(r.UID)
			return err
		}) != nil {
			return
		}
		if !held {
			continue
		}
		if _, err := apps.ReadInstallationRepo(ctx, c, r.ID); !isGone(err) {
			continue
		}
		var removed bool
		err := p.d.gate.do(ctx, func(ctx context.Context) error {
			var err error
			removed, err = removeRepoState(ctx, r.UID, r.UID)
			return err
		})
		switch {
		case err != nil:
			slog.Error("repository state not removed", "trigger", p.j.Trigger, "repository", r.Name, "uid", r.UID, "error", err,
				"fix", "the next full pass tries again; only drs and the UID may write "+repoStateRoot)
		case removed:
			slog.Info("repository state removed", "trigger", p.j.Trigger, "repository", r.Name, "uid", r.UID,
				"reason", "the GitHub App installation no longer lists it")
		}
	}
}

// repoRun is one repository a pass runs: its entry, its ID in App mode, and
// its UID once the UID table holds one.
type repoRun struct {
	e   repoEntry
	id  int64
	uid uint32
}

// key is r's key in the UID table (uidRow.key): its ID in App mode, else its name.
func (r repoRun) key() uidRow { return uidRow{ID: r.id, Name: r.e.name}.key() }

// runRepositories runs each of entries once, in order, those the last full
// pass had no time for first and those of the contained record last, until the job ends: a shutdown or the deadline (stop), a token
// failure or a contained run.
func (p *pass) runRepositories(ctx context.Context, entries []repoEntry, ids map[string]int64) {
	runs := p.ordered(ctx, p.resolve(entries, ids))
	if first := p.d.unrun; len(p.j.Payload.Repos) == 0 && len(first) > 0 {
		place := func(r repoRun) int {
			if i := slices.Index(first, r.e.name); i >= 0 && !p.contained[r.uid] {
				return i
			}
			return len(first)
		}
		slices.SortStableFunc(runs, func(a, b repoRun) int { return cmp.Compare(place(a), place(b)) })
	}
	if len(p.j.Payload.Repos) == 0 {
		defer func() { p.d.unrun = p.unrun }()
	}
	names := make([]string, 0, len(runs))
	for _, r := range runs {
		names = append(names, r.e.name)
	}
	for i, r := range runs {
		if p.stop(ctx, "between repositories", names[i:]) || !p.runRepository(ctx, r, names[i:]) {
			return
		}
	}
}

// resolve is entries as runs, each repository once: in App mode by its ID
// in ids, where a name ids does not hold fails alone, before any run; in
// token mode by its name.
func (p *pass) resolve(entries []repoEntry, ids map[string]int64) []repoRun {
	var runs []repoRun
	seen := map[uidRow]bool{}
	for _, e := range entries {
		r := repoRun{e: e}
		if p.d.app != nil {
			id, listed := ids[strings.ToLower(e.name)]
			if !listed {
				slog.Error("repository not in the github app installation", "trigger", p.j.Trigger, "repository", e.name,
					"fix", "install the App on the repository, or check its name")
				p.done(e.name, resultTokenFailed, noExitCode, notInstalledReason, 0)
				continue
			}
			r.id = id
		}
		if !seen[r.key()] {
			seen[r.key()] = true
			runs = append(runs, r)
		}
	}
	return runs
}

// ordered is runs with each one's UID, those of the contained record after
// the others: unrecorded first, in their order, then the record's, oldest
// containment first. A record it cannot read leaves the order as it is.
func (p *pass) ordered(ctx context.Context, runs []repoRun) []repoRun {
	keys := make([]uidRow, 0, len(runs))
	for _, r := range runs {
		keys = append(keys, r.key())
	}
	table, path := p.d.uids, containedPath()
	var recorded, uids []uint32
	if err := p.d.gate.do(ctx, func(ctx context.Context) error {
		found := make([]uint32, 0, len(keys))
		for _, k := range keys {
			uid, _ := table.lookup(k.ID, k.Name)
			found = append(found, uid)
		}
		got, err := readContained(ctx, path)
		recorded, uids = got, found
		return err
	}); err != nil {
		slog.Warn("contained record not read; the repositories run in their usual order", "trigger", p.j.Trigger, "error", err)
		return runs
	}
	p.contained = make(map[uint32]bool, len(recorded))
	for _, uid := range recorded {
		p.contained[uid] = true
	}
	for i := range runs {
		runs[i].uid = uids[i]
	}
	if last := len(slices.DeleteFunc(slices.Clone(runs), func(r repoRun) bool { return !p.contained[r.uid] })); last > 0 {
		slices.SortStableFunc(runs, func(a, b repoRun) int {
			return cmp.Compare(slices.Index(recorded, a.uid), slices.Index(recorded, b.uid))
		})
		slog.Info("repositories whose last run was contained run last", "trigger", p.j.Trigger, "repositories", last)
	}
	return runs
}

// stop reports whether the job ends before its next step, at: a shutdown
// cancels j, and a passed deadline records timed_out (end keeps a worse
// result), naming left, the repositories it did not run.
func (p *pass) stop(ctx context.Context, at string, left []string) bool {
	if stopping(p.shutdown) {
		cancelJobForShutdown(p.j, at, time.Since(p.start))
		p.finished = true
		return true
	}
	if ctx.Err() == nil {
		return false
	}
	slog.Error("renovate pass ran out of time", "trigger", p.j.Trigger, "timeout", p.d.timeout, "repos_left", left,
		"fix", "the next full run begins with these; raise "+envRunTimeout+" when it happens again and again")
	if p.unrun == nil {
		p.unrun = left
	}
	p.end(resultTimedOut, noExitCode, failureReason(runTimedOut, envRunTimeout, p.d.timeout))
	return true
}

// isGone reports whether err is GitHub confirming a repository gone from the
// installation (apps.ReadInstallationRepo's CodeGone).
func isGone(err error) bool {
	fe, ok := errors.AsType[*forgeapi.Error](err)
	return ok && fe.Code == forgeapi.CodeGone
}

// runLimit is one run's timeout, RUN_REPO_TIMEOUT or the time left before
// the pass's deadline when that is shorter, with the limit and bound a
// timeout's reason names.
func (p *pass) runLimit(ctx context.Context) (timeout time.Duration, limit string, bound time.Duration) {
	if left := untilDeadline(ctx); left < p.d.repoTimeout {
		return left, envRunTimeout, p.d.timeout
	}
	return p.d.repoTimeout, envRunRepoTimeout, p.d.repoTimeout
}

// repoNames are the repository names of entries.
func repoNames(entries []repoEntry) []string {
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.name)
	}
	return out
}

// setupError is why a repository did not get as far as its run, with the
// line and the fix drs logs for it.
type setupError struct {
	err      error
	msg, fix string
}

// setUp gives r its UID and its folder, and in App mode sees that its worker
// cannot read the App's key.
func (p *pass) setUp(ctx context.Context, r repoRun) (uid uint32, w worker, bad *setupError) {
	if n := len(r.e.entry); n > maxEntryBytes {
		return 0, w, &setupError{
			fmt.Errorf("%d bytes, over %d", n, maxEntryBytes), "repository entry too long for one run",
			"move the repository's own settings from its entry to its own config file",
		}
	}
	if err := p.d.gate.do(ctx, func(ctx context.Context) error {
		var err error
		uid, err = p.d.uids.uidFor(ctx, r.id, r.e.name)
		return err
	}); err != nil {
		return 0, w, &setupError{err, "repository UID refused", "give " + envRunUIDRange + " one UID for each repository drs has run"}
	}
	w = newWorker(uid)
	if err := p.d.gate.do(ctx, func(ctx context.Context) error { return ensureRepoState(ctx, w.uid, w.gid, false) }); err != nil {
		return uid, w, &setupError{
			err, "repository state folder preflight failed",
			"drs keeps each repository's state in a folder of its UID's under " + repoStateRoot,
		}
	}
	if app := p.d.app; app != nil && !app.keyShared {
		readable, err := workerCan(ctx, w, "read", app.keyFile)
		if readable {
			err = errKeyReadable
		}
		if err != nil {
			return uid, w, &setupError{err, "repository not run: the github app key is not closed to it", keyFix}
		}
	}
	return uid, w, nil
}

// runRepository runs r as its own UID, in App mode on a token for it alone;
// left are the repositories from r on, which a stop names. It reports
// whether the job goes on.
func (p *pass) runRepository(ctx context.Context, r repoRun, left []string) bool {
	started, e := time.Now(), r.e
	uid, w, bad := p.setUp(ctx, r)
	if bad != nil {
		if p.stop(ctx, "repository setup", left) {
			return false
		}
		slog.Error(bad.msg, "trigger", p.j.Trigger, "repository", e.name, "error", bad.err, "fix", bad.fix)
		p.done(e.name, resultStartFailed, noExitCode, failureReason(runStartFailed, "", 0), time.Since(started))
		return true
	}
	tok, ok := p.repoToken(ctx, r, left, started)
	if !ok {
		// One refusal is that repository's, such as one the App just left; two
		// in a row are the App's own.
		return !p.finished && p.refused == 1
	}
	p.refused = 0
	if p.stop(ctx, "repository start", left) {
		tok.revoke(p.j.Trigger)
		return false
	}
	timeout, limit, bound := p.runLimit(ctx)
	l := workerStart(w, tok.token, p.d.keepEnv, os.Environ(), p.j.Payload.Env, &e)
	res := p.d.runOnce(ctx, timeout, p.j.Trigger, &l, p.d.command)
	tok.revoke(p.j.Trigger)
	if contained := res.outcome == runContained; contained || res.outcome == runComplete && p.contained[uid] {
		p.markContained(ctx, e.name, uid, contained)
	}
	if res.outcome == runContained {
		p.done(e.name, resultContained, res.exitCode, containmentLostReason, time.Since(started))
		p.d.contain(p.j, p.start, res, p.counts())
		p.finished = true
		return false
	}
	if res.outcome == runTimedOut && limit == envRunTimeout {
		// Last of those left, so one that always needs more than its share does
		// not keep the others waiting.
		p.unrun = append(slices.Clone(left[1:]), left[0])
	}
	if res.outcome == runRepositoryError {
		p.errored = append(p.errored, erroredRepo{name: e.name, res: res})
	}
	p.done(e.name, resultOf(res), res.exitCode, failureReason(res.outcome, limit, bound), time.Since(started))
	return true
}

// repoToken is the token r runs on: in App mode one minted for r alone, in
// token mode none, since the operator's own reaches the run. With ok false
// the job ends: a stop, or a failed mint, which r's record carries.
func (p *pass) repoToken(ctx context.Context, r repoRun, left []string, started time.Time) (tok appToken, ok bool) {
	if p.d.app == nil {
		return appToken{}, true
	}
	if p.stop(ctx, "repository token", left) {
		return appToken{}, false
	}
	tok, failed, reason, ok := p.mint(ctx, runGrant(r.id))
	if !ok && !p.finished {
		p.refused++
		if failed != resultTokenFailed {
			p.refused = 2
		}
		p.done(r.e.name, failed, noExitCode, reason, time.Since(started))
	}
	return tok, ok
}

// markContained moves uid, repository name's, to the end of the contained
// record, or with contained false takes it out (markContained). The write
// outlives the pass's deadline, inside the gate's own budget.
func (p *pass) markContained(ctx context.Context, name string, uid uint32, contained bool) {
	path := containedPath()
	if err := p.d.gate.do(context.WithoutCancel(ctx), func(ctx context.Context) error { return markContained(ctx, path, uid, contained) }); err != nil {
		slog.Error("contained record not updated", "trigger", p.j.Trigger, "repository", name, "contained", contained, "error", err,
			"fix", "drs keeps "+containedName+" in "+stateRoot+", a regular file it owns")
	}
}

// done writes one repository's record and counts its result.
func (p *pass) done(name, result string, exitCode int, reason string, took time.Duration) {
	slog.Info(repositoryFinishedMsg, "trigger", p.j.Trigger, "repository", name, keyResult, result,
		"exit_code", exitCode, "duration_ms", took.Milliseconds())
	p.repos++
	if result == resultComplete {
		p.complete++
	}
	p.end(result, exitCode, reason)
}

// counts are the pass's repository counts, as its record carries them.
func (p *pass) counts() []any {
	return []any{"repositories", p.repos, "complete", p.complete}
}

// conclude finishes j with the pass's result. A result an outage can cause
// is tolerated once, from that final result (tolerate); its lines log at the
// level that decides.
func (p *pass) conclude(ctx context.Context) {
	d, j := p.d, p.j
	ok := p.result == resultComplete || p.result == resultDiscoveryEmpty
	v := runVerdict{result: p.result, reason: p.reason, exitCode: p.exitCode, ok: ok, counts: p.counts()}
	tolerated, failing := false, time.Duration(0)
	if p.result == resultRepositoryError || p.result == resultTokenUnavailable {
		tolerated, failing = d.tolerate(j, p.failStart)
	}
	for _, e := range p.errored {
		logRepositoryError(ctx, j, e.res, failing, tolerated, "repository", e.name)
	}
	for _, o := range p.outages {
		slog.Log(ctx, failureLevel(tolerated), o.msg, "trigger", j.Trigger, "error", o.err, "failing_for", failing)
	}
	if tolerated {
		v.reason, v.ok, v.tolerated = toleratedReason, true, true
	}
	if ok {
		d.recovered(j)
	}
	// The stamp keeps the real result, so a restart during an outage retries at boot.
	d.recordScheduled(j.Trigger, v.ok && !tolerated)
	d.finish(j, p.start, v)
}

// mint is a token of grant from a source of its own, which it keeps across
// GitHub's rate-limit waits so the installation lookup and forgeapi's wait
// escalation carry over. A wait moves failStart to its end; a shutdown
// during one is errShutdownWait.
func (d *daemon) mint(ctx context.Context, shutdown <-chan struct{}, trig string, grant creds.AppGrant, failStart *time.Time) (appToken, error) {
	src, err := newAppSource(d.app, grant, d.sourceOpts...)
	if err != nil {
		return appToken{}, err
	}
	for {
		tok, err := d.mintFrom(ctx, trig, src)
		wait := rateLimitWait(err)
		if wait <= 0 {
			return tok, err
		}
		slog.Warn("renovate run delayed: github app token rate-limited", "trigger", trig, "error", err, "retry_after", wait)
		err = waitOut(ctx, shutdown, wait)
		*failStart = time.Now()
		if err != nil {
			return appToken{}, err
		}
	}
}

// waitOut waits wait out, or returns errShutdownWait once shutdown closes or
// ctx's error once ctx ends; of several ready at once, select takes any.
func waitOut(ctx context.Context, shutdown <-chan struct{}, wait time.Duration) error {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-shutdown:
		return errShutdownWait
	case <-ctx.Done():
		return ctx.Err()
	}
}

// untilDeadline is the time left before ctx's deadline.
func untilDeadline(ctx context.Context) time.Duration {
	deadline, _ := ctx.Deadline()
	return time.Until(deadline)
}
