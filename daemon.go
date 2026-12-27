package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/cplieger/forgeapi/v3"
	"github.com/cplieger/forgeapi/v3/creds"
	"github.com/cplieger/go/envx/v3"
	"github.com/cplieger/go/filesafe"
	"github.com/cplieger/go/health/v2"
	"github.com/cplieger/go/ownersock"
	"github.com/cplieger/go/scheduler/v3"
	"github.com/cplieger/go/scheduler/v3/trigger"
)

const (
	containmentLostReason = "failed: a run's processes were not proven gone; scheduler halting"
	queueCapacity         = 16
	// The built-in schedule's trigger names; docs/monitoring.md publishes them.
	triggerStartup  = "startup"
	triggerInterval = "interval"
	// failureGrace is how long runs may keep failing in a way a platform outage
	// causes before one fails: past the median GitHub incident (about 80 min in
	// its 2024-2026 availability reports) and Renovate's 2-hour lockfile-error
	// hold after a release. With runs every hour, the third failing run is
	// usually the first to fail.
	failureGrace    = 2 * time.Hour
	toleratedReason = "ok: tolerated a repository error or token outage; runs fail once one lasts 2h (see the container log stream)"
	escalatedReason = "failed: runs have failed for over 2h (see the container log stream)"
)

type daemon struct {
	queue *trigger.Queue[runPayload]
	// status is the verdict /healthz serves and the health file mirrors.
	status *health.Status
	gate   *fsGate
	// uids is the repository UID table, reached only through functions gate
	// runs (uidTable).
	uids  *uidTable
	stamp *scheduler.Stamp
	// completed records every complete full run, to seed metrics after a restart.
	completed *scheduler.Stamp
	metrics   *runMetrics
	app       *appConfig // nil: Renovate uses its own RENOVATE_TOKEN
	// sourceOpts follow appSourceOptions in every request to GitHub, the
	// token sources' and the repositories list's: a test's transport.
	sourceOpts []forgeapi.Option
	command    runCommand
	runOnce    func(context.Context, time.Duration, string, *launch, runCommand) runResult
	now        func() time.Time // a run's start time
	fatal      chan error
	// Only the executor accesses the failing-since times and halted. Each is the
	// instant the first run of an unbroken series of tolerable failures counts
	// from (tolerate), zero after a good run. Full passes and scoped runs keep
	// their own, so the frequent scoped runs a webhook sends cannot reset a
	// fault only the full pass meets.
	failingSince       time.Time
	scopedFailingSince time.Time
	stampPath          string
	// keepEnv is RUN_KEEP_ENV's list (keepEnv).
	keepEnv []string
	timeout time.Duration
	lease   time.Duration // runLease: the verdict age /healthz and the probe allow, 0 in external mode
	// installationID is the installation last resolved, which only the
	// executor reads and writes.
	installationID int64
	// ready is /readyz's verdict: set once the state directory is verified and
	// the trigger socket bound, cleared for good when shutdown starts.
	ready atomic.Bool
	// unrun are the repositories the last full pass had no time for, which the
	// next one runs first; only the executor accesses it.
	unrun []string
	// repoTimeout is RUN_REPO_TIMEOUT, the most one Renovate of a pass may take.
	repoTimeout time.Duration
	// discovery is the worker of every pass's discovery run.
	discovery worker
	halted    bool
}

// githubOptions are runDaemon's sourceOpts, a seam so a test can answer its
// requests to GitHub in process.
var githubOptions []forgeapi.Option

func runDaemon(ctx context.Context, socketPath string, command runCommand) error {
	app, err := loadAppConfig(ctx)
	if err == nil && app != nil {
		// Each token builds its own source; this one only checks the settings.
		_, err = newAppSource(app, runGrant(), githubOptions...)
	}
	if err != nil {
		slog.Error("github app configuration invalid", "error", err,
			"hint", "see docs/configuration.md, 'GitHub App authentication'")
		return daemonStopped(err)
	}

	doors := openDoors{}
	rng, err := startSettings(ctx, app, doors)
	if err != nil {
		return daemonStopped(err)
	}

	gate := newFSGate()
	// Before the bind, which creates the socket's directory in runtimeRoot.
	if err = prepareRuntimeRoot(ctx, gate); err != nil {
		return daemonStopped(err)
	}

	ln, err := ownersock.Listen(ownersock.Config{Path: socketPath})
	if err != nil {
		slog.Error("cannot bind trigger socket", "path", socketPath, "error", err)
		return daemonStopped(err)
	}

	// After the socket bind, so a second daemon the socket refuses leaves the
	// live one's health file alone; NewStatus removes a stale one.
	st := health.NewStatus(health.WithMarker(healthMarkerPath()))

	if err = prepareStateRoot(ctx, gate, doors); err != nil {
		_ = ln.Close()
		return daemonStopped(err)
	}
	checkDataDir(ctx, gate, newWorker(rng.first), doors)
	stateLock, err := lockState(ctx, gate)
	if err != nil {
		logDirError("state directory lock refused", stateRoot, err, lockHint(err))
		_ = ln.Close()
		return daemonStopped(err)
	}
	defer func() { _ = stateLock.Close() }()
	states := repoStateRoot
	if err = gate.do(ctx, func(context.Context) error { return prepareRepoStateRoot(states) }); err != nil {
		logDirError("repository state directory preflight failed", states, err,
			"drs keeps each repository's state in "+states+", a folder it owns with mode 0711 on the volume beside "+stateRoot)
		_ = ln.Close()
		return daemonStopped(err)
	}
	var uids *uidTable
	tablePath := uidTablePath()
	if err = gate.do(ctx, func(ctx context.Context) error {
		var loadErr error
		uids, loadErr = loadUIDTable(ctx, tablePath, rng, func(ctx context.Context, uid uint32) error {
			w := newWorker(uid)
			return ensureRepoState(ctx, w.uid, w.gid, true)
		})
		return loadErr
	}); err != nil {
		slog.Error("UID table refused", "path", tablePath, "error", err,
			"hint", "uids.json must give each repository ID one of RUN_UID_RANGE's repository UIDs, each once; drs refuses any other table rather than guess")
		_ = ln.Close()
		return daemonStopped(err)
	}

	interval, scheduleEnabled := loadInterval()
	runTimeout, repoTimeout := loadTimeout(envx.K(envRunTimeout), defaultRunTimeout), loadRepoTimeout(app != nil)

	stamp, completed := scheduler.NewStamp(stampPath()), scheduler.NewStamp(completedStampPath())
	last, boot, err := readStamps(ctx, gate, stamp, completed)
	if err != nil {
		logStateDirError(err)
		_ = ln.Close()
		return daemonStopped(err)
	}

	logAuthMode(app)
	keep := keepEnv()
	if app != nil {
		own := os.Environ()
		left, flags := envNotes(own, runEnvironment(worker{}, true, "", keep, own, nil, nil), false)
		logRunEnv("drs's environment", slog.LevelInfo, left, flags)
		doors.tokensInRuns(flags)
	}
	var installationID int64
	if app != nil {
		installationID = app.installationID
	}

	// One lease for /healthz and the probe.
	lease := runLease(interval, scheduleEnabled, runTimeout)
	boot.start, boot.gap = time.Now(), runGap(interval, scheduleEnabled, runTimeout)
	reg, metrics := newMetricsRegistry(modeName(scheduleEnabled), authName(app), boot)
	doors.register(reg, keep)
	d := &daemon{
		queue:          trigger.NewQueue[runPayload](queueCapacity),
		status:         st,
		gate:           gate,
		uids:           uids,
		discovery:      newWorker(rng.first),
		keepEnv:        keep,
		stamp:          stamp,
		completed:      completed,
		metrics:        metrics,
		app:            app,
		sourceOpts:     githubOptions,
		command:        command,
		runOnce:        runRenovateOnce,
		now:            time.Now,
		stampPath:      stampPath(),
		timeout:        runTimeout,
		repoTimeout:    repoTimeout,
		lease:          lease,
		installationID: installationID,
		fatal:          make(chan error, 1),
	}
	d.ready.Store(true)
	stopOps, err := serveOps(ctx, metricsListenAddr(), allowedHosts(), reg, newHealthz(st, d.lease), newReadyz(&d.ready))
	if err != nil {
		slog.Error("cannot start the ops listener", "error", err)
		_ = ln.Close()
		return daemonStopped(err)
	}
	defer stopOps()

	return d.run(ctx, ln, socketPath, interval, scheduleEnabled, last)
}

// lockState takes the state directory's lease, which the daemon holds for its
// life, so two daemons on one volume never hand one UID to two repositories.
func lockState(ctx context.Context, gate *fsGate) (*filesafe.Lease, error) {
	path := filepath.Join(stateRoot, stateLockName)
	var lease *filesafe.Lease
	if err := gate.do(ctx, func(context.Context) error {
		var err error
		lease, err = filesafe.TryLease(path)
		return err
	}); err != nil {
		return nil, err
	}
	return lease, nil
}

// lockHint is the fix the lock refusal names for err.
func lockHint(err error) string {
	switch {
	case errors.Is(err, filesafe.ErrLeaseHeld):
		return "another drs holds " + stateRoot + "; give each drs container a /data volume of its own"
	case errors.Is(err, filesafe.ErrRaced):
		return "the lock file was replaced while drs locked it; only drs may write " + stateRoot + ", then restart drs to take the lock"
	default:
		return "drs keeps its lock file " + stateLockName + " in " + stateRoot + ", a regular file it owns"
	}
}

// readStamps reads each stamp once, through gate, so the daemon is never
// ready on a state volume that stopped answering: when the last good
// scheduled run ended, zero without one, and the completed record. A record
// dated after the read, from a clock that ran ahead, says nothing about when
// its run was, so it counts as none and the run is due.
func readStamps(ctx context.Context, gate *fsGate, stamp, completed *scheduler.Stamp) (last time.Time, boot runBoot, err error) {
	var rec, done scheduler.RunRecord
	var known, doneKnown bool
	var read time.Time
	if err := gate.do(ctx, func(context.Context) error {
		rec, known = stamp.Last()
		done, doneKnown = completed.Last()
		read = time.Now()
		return nil
	}); err != nil {
		return time.Time{}, runBoot{}, err
	}
	if known && rec.OK && !rec.Time.After(read) {
		last = rec.Time
	}
	return last, runBoot{last: done, known: doneKnown && !done.Time.After(read)}, nil
}

// run serves until ctx ends, its schedule counting from last.
func (d *daemon) run(ctx context.Context, ln net.Listener, socketPath string, interval time.Duration, scheduleEnabled bool, last time.Time) error {
	due := startupDue(last, interval)
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, abort := context.WithCancelCause(ctx)
	defer abort(nil)

	// Not due means a fresh successful run survived the restart, so booting healthy is honest.
	d.status.Set(!scheduleEnabled || !due)

	executorDone := make(chan struct{})
	go func() {
		defer close(executorDone)
		d.runJobs(ctx)
	}()

	srv := &trigger.Server[runPayload]{
		Queue: d.queue,
		OnAccepted: func(p runPayload) {
			slog.Info("triggered run queued", "repos", p.Repos)
		},
		OnRejected: func(p runPayload, err error) {
			d.metrics.rejectedRun(err)
			slog.Warn("trigger request rejected", "repos", p.Repos, "reason", err)
		},
	}
	served := make(chan struct{})
	go func() { defer close(served); _ = srv.Serve(ctx, ln) }()

	tickerDone := startTicker(ctx, d, interval, scheduleEnabled, last, due)

	if scheduleEnabled {
		slog.Info("container started", "mode", "built-in", "interval", interval,
			"timeout", d.timeout, "state_dir", stateRoot, "socket", socketPath,
			"startup_run", due)
		if !due {
			slog.Info("startup run skipped: the last scheduled run succeeded within the interval",
				"last_success", last, "interval", interval)
		}
	} else {
		slog.Info("container started", "mode", "external",
			"timeout", d.timeout, "state_dir", stateRoot, "socket", socketPath)
	}

	var fatalErr error
	select {
	case <-ctx.Done():
	case fatalErr = <-d.fatal:
		abort(fatalErr)
	}
	slog.Info("shutting down", "cause", context.Cause(ctx))
	d.ready.Store(false)
	d.status.BeginDrain()

	_ = ln.Close()
	d.queue.Close()
	<-executorDone
	if fatalErr == nil {
		select {
		case fatalErr = <-d.fatal:
		default:
		}
	}
	<-tickerDone
	<-served
	slog.Info("shutdown complete")
	if fatalErr != nil {
		return daemonStopped(fatalErr)
	}
	return nil
}

// daemonStopped writes the one line that says the daemon is exiting
// abnormally, at every error return of runDaemon, and returns err.
func daemonStopped(err error) error {
	slog.Error(daemonStoppedMsg, "error", err)
	return err
}

// startupDue reports whether the stamp is due at boot: no good scheduled run
// on record, or the last one a whole interval old.
func startupDue(last time.Time, interval time.Duration) bool {
	return last.IsZero() || time.Since(last) >= interval
}

// startTicker runs the built-in schedule from last, labelling its first run
// startup when due says RunLoop starts it at once.
func startTicker(ctx context.Context, d *daemon, interval time.Duration, enabled bool, last time.Time, due bool) <-chan struct{} {
	done := make(chan struct{})
	if !enabled {
		close(done)
		return done
	}
	trig := triggerInterval
	if due {
		trig = triggerStartup
	}
	go func() {
		defer close(done)
		scheduler.RunLoop(ctx, func(context.Context) {
			d.tick(trig)
			trig = triggerInterval
		}, scheduler.LoopOptions{
			Cadence: scheduler.Scheduled(interval),
			// No Jitter: the first run must come one interval after last, the
			// instant startupDue tests.
			Last:      last,
			Scheduled: d.metrics.setNextRun,
		})
	}()
	return done
}

func (d *daemon) tick(trig string) {
	j := trigger.NewJob(trig, runPayload{})
	if err := d.queue.Submit(j); err != nil {
		d.metrics.rejectedRun(err)
		slog.Warn("scheduled run skipped", "trigger", trig, "reason", err)
		return
	}
	<-j.Result()
}

func (d *daemon) runJobs(shutdownCtx context.Context) {
	// An in-flight run drains after shutdown, bounded by RUN_TIMEOUT.
	runCtx := context.WithoutCancel(shutdownCtx)
	for j := range d.queue.Jobs() {
		switch {
		case d.halted:
			slog.Warn("run cancelled: a prior run's processes were not proven gone",
				"trigger", j.Trigger, "repos", j.Payload.Repos)
			j.Finish(trigger.Result{OK: false, Reason: containmentLostReason})
		case shutdownCtx.Err() != nil:
			cancelJobForShutdown(j, "queued", 0)
		default:
			d.execute(runCtx, shutdownCtx.Done(), j)
		}
	}
}

const shutdownCancelReason = trigger.CancelledReason

func cancelJobForShutdown(j *trigger.Job[runPayload], stage string, elapsed time.Duration) {
	slog.Warn("run cancelled by shutdown", "stage", stage, "trigger", j.Trigger, "repos", j.Payload.Repos)
	j.Finish(trigger.Result{OK: false, Duration: elapsed, Reason: shutdownCancelReason})
}

// execute runs j. shutdown closes when the daemon begins to stop, which
// cancels j if Renovate has not started; runCtx, which shutdown does not
// cancel, is the context the run itself gets.
func (d *daemon) execute(runCtx context.Context, shutdown <-chan struct{}, j *trigger.Job[runPayload]) {
	j.Start()
	start := d.now()

	if err := d.gate.verify(runCtx); err != nil {
		// The stamps live in the directory that failed its probe, so none is written.
		logStateDirError(err)
		d.finish(j, start, runVerdict{result: resultPreflightFailed, reason: "state directory preflight failed", exitCode: noExitCode})
		return
	}

	d.runPass(runCtx, shutdown, j, start)
}

// contain halts run admission after res, a run whose processes were not
// proven gone, and finishes j with counts, its pass's: the daemon then stops
// with res's error.
func (d *daemon) contain(j *trigger.Job[runPayload], start time.Time, res runResult, counts []any) {
	d.halted = true
	// A contained scheduled run leaves the next boot due.
	d.recordScheduled(j.Trigger, false)
	slog.Error("halting run admission: a run's processes were not proven gone",
		"trigger", j.Trigger, "error", res.err)
	d.finish(j, start, runVerdict{result: resultContained, reason: containmentLostReason, exitCode: res.exitCode, counts: counts})
	d.fatal <- res.err
}

// Completed-run results, the `result` field of the run finished record.
const (
	keyResult              = "result"
	resultComplete         = "complete"
	resultFailed           = "failed"
	resultAborted          = "aborted"
	resultTimedOut         = "timed_out"
	resultStartFailed      = "start_failed"
	resultRepositoryError  = "repository_error"
	resultTokenUnavailable = "token_unavailable" //nolint:gosec // a result name, not a credential
	resultTokenFailed      = "token_failed"
	resultPreflightFailed  = "preflight_failed"
	resultContained        = "contained"

	runFinishedMsg   = "run finished"
	daemonStoppedMsg = "daemon stopped"
	// noExitCode is the record's exit_code when Renovate did not run.
	noExitCode = -1
)

func resultOf(res runResult) string {
	switch res.outcome {
	case runComplete:
		return resultComplete
	case runStartFailed:
		return resultStartFailed
	case runTimedOut:
		return resultTimedOut
	case runRepositoryError:
		return resultRepositoryError
	case runContained:
		return resultContained
	case runFailed:
		if res.exitCode == abortExitCode {
			return resultAborted
		}
	}
	return resultFailed
}

// runVerdict is how a completed run ended. ok is the verdict the run client
// reports, so a tolerated failure is ok; counts are its pass's repository
// counts, attributes of its record.
type runVerdict struct {
	result    string
	reason    string
	counts    []any
	exitCode  int
	ok        bool
	tolerated bool
}

// finish ends every completed run: it sets health and the metrics from the
// verdict, writes the run's one run finished record and finishes the job, so
// the record, the metrics, the health verdict and the run client's exit code
// cannot disagree. A tolerated failure leaves health as it was (keepHealth).
func (d *daemon) finish(j *trigger.Job[runPayload], start time.Time, v runVerdict) {
	if v.tolerated {
		d.keepHealth()
	} else {
		d.status.Set(v.ok)
	}
	at := time.Now()
	elapsed := at.Sub(start)
	scope := scopeOf(j)
	if v.result == resultComplete && scope == scopeFull {
		d.recordComplete()
	}
	d.metrics.observe(scope, v, elapsed, at, *d.failingSinceFor(j))
	slog.Info(runFinishedMsg, append([]any{
		"trigger", j.Trigger, keyScope, scope, keyResult, v.result,
		"ok", boolDigit(v.ok), "tolerated", boolDigit(v.tolerated),
		"exit_code", v.exitCode, "duration_ms", elapsed.Milliseconds(),
	}, v.counts...)...)
	j.Finish(trigger.Result{OK: v.ok, Duration: elapsed, Reason: v.reason})
}

func scopeOf(j *trigger.Job[runPayload]) string {
	if len(j.Payload.Repos) > 0 {
		return scopeScoped
	}
	return scopeFull
}

func modeName(scheduleEnabled bool) string {
	if scheduleEnabled {
		return "built-in"
	}
	return "external"
}

func authName(app *appConfig) string {
	if app == nil {
		return "token"
	}
	return "app"
}

// recordComplete persists a complete full run, so the last-success series
// starts from it after a restart. Failures are not recorded: they would
// erase the last success the record seeds.
func (d *daemon) recordComplete() {
	if err := d.gate.record(d.completed, true); err != nil {
		slog.Warn("cannot record the complete run; after a restart the last-success metric starts from the last record the volume kept",
			"path", completedStampPath(), "error", err)
	}
}

// boolDigit writes a verdict as 1 or 0, because a log rule unwraps it as a number.
func boolDigit(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (d *daemon) failingSinceFor(j *trigger.Job[runPayload]) *time.Time {
	if len(j.Payload.Repos) > 0 {
		return &d.scopedFailingSince
	}
	return &d.failingSince
}

// tolerate reports whether a failure an outage can cause passes as a warning
// (the first of a series, and any within failureGrace of the series' start)
// and how long runs have failed. start is the instant this job's failures
// count from: its start, or the end of its last rate-limit wait. A tolerated
// failure keeps health's state (keepHealth).
func (d *daemon) tolerate(j *trigger.Job[runPayload], start time.Time) (tolerated bool, failingFor time.Duration) {
	since := d.failingSinceFor(j)
	first := since.IsZero()
	if first {
		*since = start
	}
	failing := time.Since(*since)
	return first || failing < failureGrace, failing.Round(time.Second)
}

// failureLevel is the level of a failed run's one line: WARN while the
// failure is tolerated, ERROR once it fails the run.
func failureLevel(tolerated bool) slog.Level {
	if tolerated {
		return slog.LevelWarn
	}
	return slog.LevelError
}

func logRepositoryError(ctx context.Context, j *trigger.Job[runPayload], res runResult, failing time.Duration, tolerated bool, attrs ...any) {
	diag, _ := repositoryErrorDiagnosis(res.exitCode)
	slog.Log(ctx, failureLevel(tolerated), "renovate run ended in a repository error", append([]any{
		"trigger", j.Trigger, "duration_ms", res.duration.Milliseconds(), "error", res.err,
		"likely_cause", diag.cause, "fix", diag.fix, "failing_for", failing,
	}, attrs...)...)
}

// recovered ends the job's series of tolerable failures at a good run.
func (d *daemon) recovered(j *trigger.Job[runPayload]) {
	since := d.failingSinceFor(j)
	if since.IsZero() {
		return
	}
	slog.Info("renovate runs recovered", "trigger", j.Trigger, keyScope, scopeOf(j),
		"failing_for", time.Since(*since).Round(time.Second))
	*since = time.Time{}
}

// keepHealth refreshes a healthy verdict and never sets one, for a live
// executor that has no new verdict to set.
func (d *daemon) keepHealth() {
	if d.status.Healthy() {
		d.status.Set(true)
	}
}

const mintFailedReason = "failed: no GitHub App installation token (see the container log stream)"

// appToken is one run's installation token, minted by a source of its own
// so that revoke ends exactly it.
type appToken struct {
	expiry time.Time // installationTokenLife from its request
	src    *creds.AppSource
	token  string
}

// revoke ends t at GitHub once its run is over. A token whose revoke fails
// still ends at its expiry, past its run's end (repoTimeout).
func (t appToken) revoke(trig string) {
	if t.src == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), revokeBudget)
	defer cancel()
	if err := t.src.Revoke(ctx); err != nil {
		slog.Warn("github app installation token not revoked; it ends at its expiry",
			"trigger", trig, "expires_at", t.expiry, "error", err)
	}
}

// mintFrom mints a token from src, which looks the installation up first.
// It logs the installation when that differs from the last one, such as a
// reinstall's; only the executor calls it.
func (d *daemon) mintFrom(ctx context.Context, trig string, src *creds.AppSource) (appToken, error) {
	id, err := src.Resolve(ctx)
	if err != nil {
		return appToken{}, err
	}
	asked := time.Now()
	token, err := src.Token(ctx)
	if err != nil {
		return appToken{}, err
	}
	tok := appToken{src: src, token: token, expiry: asked.Add(installationTokenLife)}
	if id != d.installationID {
		slog.Info("github app installation resolved", "installation_id", id)
		d.installationID = id
	}
	slog.Info("github app installation token issued", "trigger", trig, "installation_id", id, "expires_at", tok.expiry)
	return tok, nil
}

// stopping reports whether shutdown has closed, without waiting.
func stopping(shutdown <-chan struct{}) bool {
	select {
	case <-shutdown:
		return true
	default:
		return false
	}
}

// failureReason is the job result's reason for outcome; for a timeout, limit
// names the bound that stopped the run and bound is its length.
func failureReason(outcome runOutcome, limit string, bound time.Duration) string {
	switch outcome {
	case runStartFailed:
		return "failed: renovate could not be started (see the container log stream)"
	case runTimedOut:
		return fmt.Sprintf("failed: run exceeded %s (%s)", limit, bound)
	case runRepositoryError:
		return escalatedReason
	default:
		return ""
	}
}

// recordScheduled persists a scheduled run's outcome for the next boot's
// startup-fire decision. Triggered runs are scoped to their own repos and
// environment, so they never answer the full-pass freshness question.
func (d *daemon) recordScheduled(trig string, ok bool) {
	if trig != triggerStartup && trig != triggerInterval {
		return
	}
	if err := d.gate.record(d.stamp, ok); err != nil {
		slog.Warn("cannot record the run outcome; the next boot judges the schedule by the last record the volume kept",
			"path", d.stampPath, "error", err)
	}
}

// Renovate settings drs reads from its own environment at start.
const (
	envRenovatePlatform  = "RENOVATE_PLATFORM"
	envWriteDiscovered   = "RENOVATE_WRITE_DISCOVERED_REPOS"
	errLocalPlatformText = "RENOVATE_PLATFORM=local is not supported: drs runs each repository a platform lists on its own, and Renovate's local platform takes no repositories list"
)

// startSettings checks drs's environment for Renovate (checkRenovateEnv),
// then reads RUN_UID_RANGE, whose first UID tries app's key (checkKeyReach);
// it logs a refusal with its hint.
func startSettings(ctx context.Context, app *appConfig, doors openDoors) (uidRange, error) {
	if err := checkRenovateEnv(); err != nil {
		return uidRange{}, err
	}
	rng, err := loadUIDRange()
	if err != nil {
		slog.Error("RUN_UID_RANGE refused", "error", err,
			"hint", "set RUN_UID_RANGE to UIDs no account of the image uses, such as the default "+defaultUIDRange)
		return rng, err
	}
	return rng, checkKeyReach(ctx, app, newWorker(rng.first), doors)
}

// checkRenovateEnv refuses Renovate's local platform in drs's environment
// and warns when that environment sets writeDiscoveredRepos, which drs sets
// itself (its discovery run). A config file's values are Renovate's to
// read, so the docs carry them.
func checkRenovateEnv() error {
	if os.Getenv(envRenovatePlatform) == "local" {
		err := errors.New(errLocalPlatformText)
		slog.Error("RENOVATE_PLATFORM refused", "error", err,
			"hint", "drs schedules a platform's repositories; run Renovate itself in a local checkout")
		return err
	}
	if _, set := os.LookupEnv(envWriteDiscovered); set {
		slog.Warn("drs sets this setting itself: its discovery run writes the list, then every listed repository runs",
			"setting", envWriteDiscovered, "fix", "remove it")
	}
	return nil
}

// logRunEnv names source's variables envNotes gives, by name alone: at
// level, those runs do not inherit (left); RENOVATE_TOKEN, which App mode
// replaces; and each listed variable classify flags, which runs get.
func logRunEnv(source string, level slog.Level, left []string, flags []envFlag) {
	if len(left) > 0 {
		slog.Log(context.Background(), level, "renovate runs do not inherit these variables",
			"source", source, "settings", left, "fix", "list a name in "+envRunKeepEnv+" to pass it to every run")
	}
	for _, f := range flags {
		if f.name == envRenovateToken {
			slog.Warn("renovate runs do not get this variable",
				"source", source, "setting", f.name, "holds", f.holds, "fix", "remove it")
			continue
		}
		slog.Warn("a variable RUN_KEEP_ENV names is passed to renovate runs: each repository's code can read it",
			"source", source, "setting", f.name, "holds", f.holds)
	}
}

// setsKey reports whether env sets key.
func setsKey(env []string, key string) bool {
	return slices.ContainsFunc(env, func(kv string) bool { return strings.HasPrefix(kv, key+"=") })
}
