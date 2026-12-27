package main

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cplieger/go/filesafe"
	"github.com/cplieger/go/measure/v3"
	"github.com/cplieger/go/ownersock"
	"github.com/cplieger/go/scheduler/v3/trigger"
	"github.com/cplieger/go/slogx/capture"
)

func newTestDaemon(t *testing.T, runner runCommand) (*daemon, context.CancelFunc, <-chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	d, _ := newBareDaemon(t, runner)
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.runJobs(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		d.queue.Close()
		<-done
	})
	return d, cancel, done
}

// submitWait submits a job and returns its outcome.
func submitWait(t *testing.T, d *daemon, j *trigger.Job[runPayload]) trigger.Result {
	t.Helper()
	if err := d.queue.Submit(j); err != nil {
		t.Fatalf("submit() = %v, want nil", err)
	}
	select {
	case out := <-j.Result():
		return out
	case <-time.After(5 * time.Second):
		t.Fatal("job result not delivered within 5s")
		return trigger.Result{}
	}
}

func TestExecutor_RunsJobsInOrderWithTheirScopes(t *testing.T) {
	useRoots(t)
	var argsLog [][]string
	d, _, _ := newTestDaemon(t, recordingRunner("true", &argsLog))

	a := newJob("external", []string{"owner/a"}, nil)
	b := newJob("external", nil, nil)
	if out := submitWait(t, d, a); !out.OK {
		t.Errorf("job a outcome ok=false, want true")
	}
	if out := submitWait(t, d, b); !out.OK {
		t.Errorf("job b outcome ok=false, want true")
	}
	if len(argsLog) != 3 {
		t.Fatalf("runner invoked %d times, want 3: a's repository, b's discovery and its one repository", len(argsLog))
	}
	if want := []string{"renovate", "--redis-url=", "--delete-config-file=false", "--delete-additional-config-file=false", "--autodiscover=false", "--write-discovered-repos=", `RENOVATE_REPOSITORIES=["owner/a"]`}; !slices.Equal(argsLog[0], want) {
		t.Errorf("run 1 args = %v, want %v (the job's own scope)", argsLog[0], want)
	}
	if want := []string{"renovate", "--redis-url=", "--delete-config-file=false", "--delete-additional-config-file=false", "--write-discovered-repos=" + testOwnWorker().path("run") + "/" + discoveredFile}; !slices.Equal(argsLog[1], want) {
		t.Errorf("run 2 args = %v, want %v (an unscoped job discovers first)", argsLog[1], want)
	}
	if want := []string{"renovate", "--redis-url=", "--delete-config-file=false", "--delete-additional-config-file=false", "--write-discovered-repos=", `RENOVATE_REPOSITORIES=["` + testRepo + `"]`}; !slices.Equal(argsLog[2], want) {
		t.Errorf("run 3 args = %v, want %v (the discovered repository, with the operator's autodiscover)", argsLog[2], want)
	}
}

// TestExecutor_MarkerFollowsRunOutcome pins the health contract: the marker
// flips healthy on a clean run and unhealthy on a failed one — the executor
// is the marker's single writer.
func TestExecutor_MarkerFollowsRunOutcome(t *testing.T) {
	useRoots(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d, markerPath := newBareDaemon(t, recordingRunner("true", nil))
	done := make(chan struct{})
	go func() { defer close(done); d.runJobs(ctx) }()
	t.Cleanup(func() { cancel(); d.queue.Close(); <-done })

	if out := submitWait(t, d, newJob("external", nil, nil)); !out.OK {
		t.Fatal("clean run reported ok=false")
	}
	if _, err := os.Stat(markerPath); err != nil {
		t.Errorf("marker absent after a clean run: %v (want healthy)", err)
	}

	d.command = recordingRunner("false", nil)
	if out := submitWait(t, d, newJob("external", nil, nil)); out.OK {
		t.Fatal("failed run reported ok=true")
	}
	if _, err := os.Stat(markerPath); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("marker present after a failed run; stat err = %v, want not-exist (unhealthy)", err)
	}
}

// TestExecutor_RepositoryErrorsFailOnlyAfterTheGrace pins failureGrace: a
// repository error finishes ok with a caveat and leaves health alone until such
// errors have lasted 2h, and a good run ends the series. Full passes and scoped
// runs keep their own series. Serial: swaps slog.Default.
func TestExecutor_RepositoryErrorsFailOnlyAfterTheGrace(t *testing.T) {
	useRoots(t)
	rec := capture.Default(t)
	d, markerPath := newBareDaemon(t, recordingRunner("true", nil))
	outcome := runComplete
	d.runOnce = discovering(func(context.Context, time.Duration, string, *launch, runCommand) runResult {
		return runResult{outcome: outcome}
	})
	run := func(repos ...string) trigger.Result {
		t.Helper()
		j := newJob("external", repos, nil)
		d.execute(t.Context(), t.Context().Done(), j)
		return <-j.Result()
	}

	run()
	// Age the marker, so the tolerated run below must refresh it for the lease.
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(markerPath, old, old); err != nil {
		t.Fatal(err)
	}
	outcome = runRepositoryError
	if out := run(); !out.OK || out.Reason != toleratedReason {
		t.Fatalf("first repository error = ok %v reason %q, want ok with %q", out.OK, out.Reason, toleratedReason)
	}
	if !d.status.Healthy() {
		t.Error("health unhealthy after a tolerated repository error, want it untouched")
	}
	if fi, err := os.Stat(markerPath); err != nil || !fi.ModTime().After(old) {
		t.Errorf("marker not refreshed by a tolerated run (stat err %v), so the built-in lease would lapse in an outage", err)
	}
	if out := run(); !out.OK {
		t.Errorf("second repository error within the grace = ok false (reason %q), want tolerated", out.Reason)
	}

	d.failingSince = d.failingSince.Add(-failureGrace)
	if out := run(); out.OK || out.Reason != escalatedReason {
		t.Fatalf("repository error past the grace = ok %v reason %q, want a failure with %q", out.OK, out.Reason, escalatedReason)
	}
	if d.status.Healthy() {
		t.Error("health healthy after repository errors lasting the grace, want unhealthy")
	}
	if n := rec.CountLevel(slog.LevelError, ""); n != 1 {
		t.Errorf("ERROR records = %d, want 1 for one failed run; captured: %v", n, rec.Messages())
	}

	outcome = runComplete
	run("owner/scoped")
	if d.failingSince.IsZero() {
		t.Error("a good scoped run ended the full pass's series, want it kept")
	}
	outcome = runRepositoryError
	if out := run(); out.OK {
		t.Error("full-pass repository error past the grace after a good scoped run = ok, want failed")
	}
	if out := run("owner/scoped"); !out.OK {
		t.Error("first scoped repository error = failed, want tolerated on the scoped clock")
	}
	d.scopedFailingSince = d.scopedFailingSince.Add(-failureGrace)
	if out := run("owner/scoped"); out.OK {
		t.Error("scoped repository error past the grace = ok, want failed")
	}

	outcome = runComplete
	run()
	if !d.failingSince.IsZero() || !d.status.Healthy() {
		t.Errorf("after a good full pass: failingSince = %v, healthy = %v; want zero and healthy", d.failingSince, d.status.Healthy())
	}
	outcome = runRepositoryError
	if out := run(); !out.OK {
		t.Error("first repository error after a good run = failed, want tolerated")
	}

	outcome = runFailed
	run()
	outcome = runRepositoryError
	if out := run(); !out.OK {
		t.Error("repository error within the grace after a hard failure = failed, want tolerated")
	}
	if d.status.Healthy() {
		t.Error("a tolerated repository error re-greened health after a hard failure, want it left unhealthy")
	}

	// A tolerated scheduled run still records its real result, so a restart
	// during an outage runs again at boot.
	j := newJob("interval", nil, nil)
	d.execute(t.Context(), t.Context().Done(), j)
	if out := <-j.Result(); !out.OK {
		t.Fatalf("scheduled repository error within the grace = failed (reason %q), want tolerated", out.Reason)
	}
	if stamp, known := d.stamp.Last(); !known || stamp.OK {
		t.Errorf("stamp after a tolerated scheduled run = (%+v, known %v), want a recorded failure", stamp, known)
	}
}

// failureLines drives one run through the executor and returns the lines it
// wrote, parsed.
func failureLines(t *testing.T, d *daemon, read func() []string, from *int) []map[string]string {
	t.Helper()
	j := newJob("external", nil, nil)
	d.execute(t.Context(), t.Context().Done(), j)
	<-j.Result()
	lines := read()
	var out []map[string]string
	for _, l := range lines[*from:] {
		if l != "" {
			out = append(out, parseLogfmt(t, l))
		}
	}
	*from = len(lines)
	return out
}

// withLevel returns the lines at level, only those named msg when msg is set.
func withLevel(lines []map[string]string, level, msg string) []map[string]string {
	var out []map[string]string
	for _, l := range lines {
		if l["level"] == level && (msg == "" || l["msg"] == msg) {
			out = append(out, l)
		}
	}
	return out
}

func failingFor(t *testing.T, line map[string]string) time.Duration {
	t.Helper()
	d, err := time.ParseDuration(line["failing_for"])
	if err != nil {
		t.Fatalf("failing_for = %q, not a duration (line %v)", line["failing_for"], line)
	}
	return d
}

// TestExecutor_FirstFailureIsToleratedHoweverLongItsRunLasted pins the first
// failure of a series as tolerated even when the run itself lasted
// failureGrace: the grace counts from the series' first run, which has no
// earlier failure to escalate. Serial: swaps slog.Default.
func TestExecutor_FirstFailureIsToleratedHoweverLongItsRunLasted(t *testing.T) {
	cases := []struct {
		setup func(t *testing.T, d *daemon)
		name  string
		msg   string
	}{
		{name: "repository error", msg: "renovate run ended in a repository error", setup: shellRunner("exit 7")},
		{
			name: "token outage", msg: "renovate run skipped: github app token unavailable",
			setup: tokenServer(http.StatusServiceUnavailable, `{"message":"unavailable"}`),
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			useRoots(t)
			read := logLines(t)
			d, _ := newBareDaemon(t, recordingRunner("true", nil))
			d.status.Set(true)
			c.setup(t, d)
			lasted := failureGrace + 30*time.Minute
			d.now = func() time.Time { return time.Now().Add(-lasted) }

			j := newJob("external", nil, nil)
			d.execute(t.Context(), t.Context().Done(), j)
			out := <-j.Result()
			var lines []map[string]string
			for _, l := range read() {
				if l != "" {
					lines = append(lines, parseLogfmt(t, l))
				}
			}

			if !out.OK || out.Reason != toleratedReason {
				t.Errorf("outcome = ok %v reason %q, want ok with %q", out.OK, out.Reason, toleratedReason)
			}
			if !d.status.Healthy() {
				t.Error("health unhealthy after the first failure, want it kept")
			}
			if warns := withLevel(lines, "WARN", c.msg); len(warns) != 1 {
				t.Errorf("wrote WARN lines %v, want one %q", warns, c.msg)
			} else if got := failingFor(t, warns[0]); got < lasted {
				t.Errorf("failing_for = %s, want at least %s", got, lasted)
			}
			if errs := withLevel(lines, "ERROR", ""); len(errs) != 0 {
				t.Errorf("wrote ERROR lines %v, want none", errs)
			}
			records := withLevel(lines, "INFO", runFinishedMsg)
			if len(records) != 1 || records[0]["ok"] != "1" || records[0]["tolerated"] != "1" {
				t.Errorf("run finished records = %v, want one with ok=1 tolerated=1", records)
			}
		})
	}
}

// TestExecutor_OneLinePerFailedRunAndOneOnRecovery pins the log shape of an
// outage: each failed run writes one line, WARN inside failureGrace and ERROR
// past it, carrying how long runs have failed, and the first good run after
// it writes one INFO line saying so. Serial: swaps slog.Default.
func TestExecutor_OneLinePerFailedRunAndOneOnRecovery(t *testing.T) {
	const repoErr = "renovate run ended in a repository error"
	const tokenErr = "renovate run skipped: github app token unavailable"
	const recovered = "renovate runs recovered"
	cases := []struct {
		setup func(t *testing.T, d *daemon)
		heal  func(t *testing.T, d *daemon)
		name  string
		msg   string
	}{
		{name: "repository error", msg: repoErr, setup: shellRunner("exit 7"), heal: shellRunner("exit 0")},
		{
			name: "token outage", msg: tokenErr,
			setup: tokenServer(http.StatusServiceUnavailable, `{"message":"unavailable"}`),
			heal: func(t *testing.T, d *daemon) {
				shellRunner("exit 0")(t, d)
				tokenServer(http.StatusCreated, tokenBody())(t, d)
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			useRoots(t)
			read := logLines(t)
			d, _ := newBareDaemon(t, recordingRunner("true", nil))
			c.setup(t, d)
			from := 0

			lines := failureLines(t, d, read, &from)
			if warns := withLevel(lines, "WARN", c.msg); len(warns) != 1 {
				t.Fatalf("failed run inside the grace wrote WARN lines %v, want one %q", warns, c.msg)
			} else if failingFor(t, warns[0]) >= failureGrace {
				t.Errorf("failing_for = %s on the first failure, want under the grace", warns[0]["failing_for"])
			}
			if errs := withLevel(lines, "ERROR", ""); len(errs) != 0 {
				t.Errorf("failed run inside the grace wrote ERROR lines %v, want none", errs)
			}

			d.failingSince = d.failingSince.Add(-failureGrace)
			lines = failureLines(t, d, read, &from)
			errs := withLevel(lines, "ERROR", "")
			if len(errs) != 1 || errs[0]["msg"] != c.msg {
				t.Fatalf("failed run past the grace wrote ERROR lines %v, want exactly one %q", errs, c.msg)
			}
			if failingFor(t, errs[0]) < failureGrace {
				t.Errorf("failing_for = %s past the grace, want at least %s", errs[0]["failing_for"], failureGrace)
			}
			if warns := withLevel(lines, "WARN", c.msg); len(warns) != 0 {
				t.Errorf("failed run past the grace also wrote WARN lines %v, want none", warns)
			}

			c.heal(t, d)
			lines = failureLines(t, d, read, &from)
			var got []map[string]string
			for _, l := range lines {
				if l["msg"] == recovered {
					got = append(got, l)
				}
			}
			if len(got) != 1 || got[0]["level"] != "INFO" {
				t.Fatalf("first good run wrote %v, want one INFO %q", got, recovered)
			}
			if failingFor(t, got[0]) < failureGrace {
				t.Errorf("recovered failing_for = %s, want at least %s", got[0]["failing_for"], failureGrace)
			}

			for _, l := range failureLines(t, d, read, &from) {
				if l["msg"] == recovered {
					t.Errorf("a second good run wrote %v, want no %q", l, recovered)
				}
			}
		})
	}
}

func TestExecutor_CarriesRunFailureReason(t *testing.T) {
	tests := []struct {
		name       string
		outcome    runOutcome
		wantReason string
	}{
		{name: "nonzero_exit", outcome: runFailed, wantReason: ""},
		{name: "start_failure", outcome: runStartFailed, wantReason: "failed: renovate could not be started (see the container log stream)"},
		{name: "timeout", outcome: runTimedOut, wantReason: "failed: run exceeded RUN_REPO_TIMEOUT (15m0s)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			useRoots(t)
			d, _ := newBareDaemon(t, recordingRunner("true", nil))
			d.timeout = time.Hour
			d.runOnce = discovering(func(context.Context, time.Duration, string, *launch, runCommand) runResult {
				return runResult{outcome: tt.outcome}
			})

			j := newJob("external", nil, nil)
			d.execute(t.Context(), t.Context().Done(), j)
			out := <-j.Result()

			if out.OK {
				t.Errorf("execute() outcome ok = true for %v, want false", tt.outcome)
			}
			if out.Reason != tt.wantReason {
				t.Errorf("execute() outcome reason = %q for %v, want %q", out.Reason, tt.outcome, tt.wantReason)
			}
		})
	}
}

// TestExecutor_AppModeTimeoutNamesTheLimitThatFired holds a timed-out App-mode
// repository run's reason to the limit its timeout came from: a repository's
// 15-minute cap, or a RUN_TIMEOUT that ends sooner. Either way the run
// finished record's result is timed_out. Serial: swaps slog.Default.
func TestExecutor_AppModeTimeoutNamesTheLimitThatFired(t *testing.T) {
	tests := []struct {
		name       string
		runTimeout time.Duration
		wantReason string
	}{
		{name: "RUN_REPO_TIMEOUT", runTimeout: 2 * time.Hour, wantReason: "failed: run exceeded RUN_REPO_TIMEOUT (15m0s)"},
		{name: "RUN_TIMEOUT", runTimeout: 10 * time.Minute, wantReason: "failed: run exceeded RUN_TIMEOUT (10m0s)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			useRoots(t)
			synctest.Test(t, func(t *testing.T) {
				read := logLines(t)
				d := appModeDaemon(t, recordingRunner("true", nil), func(w http.ResponseWriter, _ *http.Request) {
					writeJSON(w, http.StatusCreated, tokenBody())
				})
				d.timeout = tt.runTimeout
				d.runOnce = discovering(func(context.Context, time.Duration, string, *launch, runCommand) runResult {
					return runResult{outcome: runTimedOut, exitCode: noExitCode}
				})

				j := newJob("interval", nil, nil)
				d.execute(t.Context(), t.Context().Done(), j)
				out := <-j.Result()

				if out.OK {
					t.Error("execute() outcome ok = true for a timed-out run, want false")
				}
				if out.Reason != tt.wantReason {
					t.Errorf("execute() outcome reason = %q, want %q", out.Reason, tt.wantReason)
				}
				records := recordsNamed(t, read(), runFinishedMsg)
				if len(records) != 1 || records[0]["result"] != resultTimedOut || records[0]["ok"] != "0" {
					t.Errorf("run finished records = %v, want one with result=%s ok=0", records, resultTimedOut)
				}
			})
		})
	}
}

func TestRunPayload_EnvironmentValuesNeverReachDaemonLogs(t *testing.T) {
	const secret = "test-only-daemon-token-4b87d1"
	rec := capture.Default(t)
	useRoots(t)
	t.Setenv("RUN_INTERVAL", "off")

	runner, awaitEntered, release := gatedRunner(t)
	sock := testSocketPath(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = runDaemon(ctx, sock, runner)
	}()
	t.Cleanup(func() {
		cancel()
		release()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("runDaemon did not stop during test cleanup")
		}
	})

	waitFor(t, 5*time.Second, func() bool {
		_, err := os.Stat(sock)
		return err == nil
	}, "daemon did not bind the trigger socket")
	payload := runPayload{Env: []string{
		"RENOVATE_TOKEN=" + secret,
		"PATH=" + os.Getenv("PATH"),
	}}

	_ = rawRequest(t, sock, payload)
	awaitEntered()
	for i := range queueCapacity {
		dec := rawRequest(t, sock, payload)
		if event := nextEvent(t, dec); event.Kind != trigger.EventQueued {
			t.Fatalf("queued request %d first event = %q, want queued", i, event.Kind)
		}
	}
	overflow := nextEvent(t, rawRequest(t, sock, payload))
	if overflow.Kind != trigger.EventDone || overflow.OK {
		t.Fatalf("overflow event = %+v, want an immediate failed done", overflow)
	}

	cancel()
	release()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("runDaemon did not stop after cancellation")
	}

	halted, _ := newBareDaemon(t, recordingRunner("true", nil))
	halted.halted = true
	if err := halted.queue.Submit(newJob("external", nil, payload.Env)); err != nil {
		t.Fatalf("submit to the halted daemon: %v", err)
	}
	halted.queue.Close()
	halted.runJobs(t.Context())
	notDir := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(notDir, []byte("x"), 0o600); err != nil {
		t.Fatalf("write preflight fixture: %v", err)
	}
	d, _ := newBareDaemon(t, recordingRunner("true", nil))
	stateRoot = notDir
	job := newJob("external", nil, []string{"RENOVATE_TOKEN=" + secret})
	d.execute(t.Context(), t.Context().Done(), job)
	<-job.Result()

	if key, value, found := leakedRecord(rec, secret); found {
		t.Errorf("daemon leaked a forwarded environment value in %s = %q", key, value)
	}
}

// TestExecutor_StateDirFailureFailsRunAndHealth pins the per-run state-dir
// re-verification: a volume that degrades after boot fails the run with an
// actionable reason and never invokes Renovate, and the marker, which is not
// on that volume, goes, so the health subcommand reports unhealthy.
func TestExecutor_StateDirFailureFailsRunAndHealth(t *testing.T) {
	file := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatalf("setup: %v", err)
	}

	var argsLog [][]string
	d, _, _ := newTestDaemon(t, recordingRunner("true", &argsLog))
	d.status.Set(true)
	if got := healthSubcommand(t); got != 0 {
		t.Fatalf("health subcommand before the fault exited %d, want 0", got)
	}
	stateRoot = file

	out := submitWait(t, d, newJob("external", nil, nil))
	if out.OK {
		t.Error("outcome ok=true with an unwritable state dir, want false")
	}
	if out.Reason == "" {
		t.Error("outcome carries no reason; the client would report a bare failure")
	}
	if len(argsLog) != 0 {
		t.Error("Renovate was invoked despite the state-dir check failing")
	}
	if got := healthSubcommand(t); got != 1 {
		t.Errorf("health subcommand after the state-dir fault exited %d, want 1", got)
	}
}

// TestExecutor_HungStateVolumeFinishesTheJob pins the bound on a state volume
// that stops answering: with an earlier call that never returns, the job still
// finishes at fsCallBudget, failed, unhealthy and with no stamp written.
func TestExecutor_HungStateVolumeFinishesTheJob(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, markerPath := newBareDaemon(t, recordingRunner("true", nil))
		d.status.Set(true)
		d.gate.slot <- struct{}{}
		defer func() { <-d.gate.slot }()

		j := newJob(triggerInterval, nil, nil)
		start := time.Now()
		d.execute(context.Background(), t.Context().Done(), j)
		out := <-j.Result()

		if out.OK {
			t.Error("outcome ok=true behind a hung state volume, want false")
		}
		if got := time.Since(start); got != fsCallBudget {
			t.Errorf("job finished after %v, want %v", got, fsCallBudget)
		}
		if _, err := os.Stat(markerPath); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("health marker after the hung preflight: stat err = %v, want not-exist", err)
		}
		if _, err := os.Stat(d.stampPath); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("stamp after the hung preflight: stat err = %v, want not-exist", err)
		}
	})
}

// TestRunDaemon_RefusesARootNotPrivate pins both roots' start checks: a wrong
// object in either is filesafe's refusal, a runtime root others can reach is
// drs's own, and a refused runtime directory gets no socket directory, since
// the check comes before the bind.
func TestRunDaemon_RefusesARootNotPrivate(t *testing.T) {
	spoils := []struct {
		name        string
		spoil       func(t *testing.T, root *string)
		want        error
		runtimeOnly bool
	}{
		{"not a directory", func(t *testing.T, root *string) {
			file := filepath.Join(t.TempDir(), "not-a-dir")
			if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			*root = file
		}, filesafe.ErrNotDirectory, false},
		{"open to the group", func(t *testing.T, root *string) {
			if err := os.Chmod(*root, 0o770); err != nil {
				t.Fatal(err)
			}
		}, errReachable, true},
		{"a symlink", func(t *testing.T, root *string) {
			link := filepath.Join(shortTempDir(t, len("/l/trigger/trigger.sock")), "l")
			if err := os.Symlink(*root, link); err != nil {
				t.Fatal(err)
			}
			*root = link
		}, filesafe.ErrSymlinkTarget, false},
	}
	for _, r := range []struct {
		name, hint string
		root       *string
	}{{"state", "mount a writable volume", &stateRoot}, {"runtime", "mount a tmpfs", &runtimeRoot}} {
		for _, s := range spoils {
			if s.runtimeOnly && r.name != "runtime" {
				continue
			}
			t.Run(r.name+" directory "+s.name, func(t *testing.T) {
				useRoots(t)
				clearAppEnv(t)
				t.Setenv("RUN_INTERVAL", "off")
				t.Setenv("METRICS_LISTEN_ADDR", "")
				rec := capture.Default(t)
				s.spoil(t, r.root)
				sockDir := filepath.Dir(socketPath())
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()

				err := runDaemon(ctx, socketPath(), recordingRunner("true", nil))

				if !errors.Is(err, s.want) {
					t.Errorf("runDaemon() = %v, want %v", err, s.want)
				}
				if hint, _ := rec.AttrValueExact(capture.Message(r.name+" directory preflight failed"), "hint"); !strings.Contains(hint, r.hint) {
					t.Errorf("%s directory refusal hint = %q, want it to mention %q", r.name, hint, r.hint)
				}
				if _, err := os.Lstat(sockDir); r.name == "runtime" && err == nil {
					t.Errorf("socket directory %q created in a refused runtime directory", sockDir)
				}
			})
		}
	}
}

// TestRunDaemon_RunsOnAStateRootOthersCanReach pins the state root's rule
// (the operator's grant is warned about, never refused or changed): the
// daemon starts healthy, logs one WARN naming what no longer holds, and
// leaves the mode as it found it.
func TestRunDaemon_RunsOnAStateRootOthersCanReach(t *testing.T) {
	useRoots(t)
	clearAppEnv(t)
	t.Setenv("RUN_INTERVAL", "off")
	t.Setenv("METRICS_LISTEN_ADDR", "")
	rec := capture.Default(t)
	if err := os.Chmod(stateRoot, 0o770); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- runDaemon(ctx, socketPath(), recordingRunner("true", nil)) }()
	waitFor(t, 5*time.Second, func() bool {
		_, err := os.Stat(healthMarkerPath())
		return err == nil
	}, "the daemon did not start healthy on a state root others can reach")
	cancel()
	if err := <-done; err != nil {
		t.Errorf("runDaemon() = %v, want nil", err)
	}

	if n := rec.CountExact("state directory reachable by others"); n != 1 {
		t.Errorf("state root reach warnings = %d, want 1; captured: %v", n, rec.Messages())
	}
	if hint, _ := rec.AttrValueExact("state directory reachable by others", "hint"); !strings.Contains(hint, "per-repository isolation does not hold") {
		t.Errorf("state root reach hint = %q, want it to say per-repository isolation does not hold", hint)
	}
	for _, m := range rec.Messages() {
		if strings.HasPrefix(m, "filesafe:") {
			t.Errorf("filesafe logged %q beside drs's own warning", m)
		}
	}
	fi, err := os.Stat(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o770 {
		t.Errorf("state root mode after the start = %v, want 0770 left as found", fi.Mode().Perm())
	}
}

// TestRunDaemon_HungStateVolumeStopsAtTheDeadline pins the bound on the
// start: a state volume that never answers stops the daemon at fsCallBudget
// with the deadline's hint, instead of hanging before it is ready.
func TestRunDaemon_HungStateVolumeStopsAtTheDeadline(t *testing.T) {
	useRoots(t)
	clearAppEnv(t)
	t.Setenv("RUN_INTERVAL", "off")
	t.Setenv("METRICS_LISTEN_ADDR", "")
	rec := capture.Default(t)
	orig := ensurePrivateDir
	t.Cleanup(func() { ensurePrivateDir = orig })
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)
		hung := stateRoot
		ensurePrivateDir = func(dir string, opts ...filesafe.PrivateDirOption) (filesafe.PrivateDirResult, error) {
			if dir == hung {
				<-release
			}
			return orig(dir, opts...)
		}

		start := time.Now()
		err := runDaemon(t.Context(), socketPath(), recordingRunner("true", nil))

		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("runDaemon() over a hung state volume = %v, want context.DeadlineExceeded", err)
		}
		if got := time.Since(start); got != fsCallBudget {
			t.Errorf("runDaemon() returned after %v, want %v", got, fsCallBudget)
		}
	})
	if hint, _ := rec.AttrValueExact("state directory preflight failed", "hint"); !strings.Contains(hint, "responding") {
		t.Errorf("hung start hint = %q, want it to point at whether the volume is responding", hint)
	}
}

// holdStateLock takes the state directory's lease as a second daemon would
// find it held, until t ends.
func holdStateLock(t *testing.T) {
	t.Helper()
	lease, err := filesafe.TryLease(filepath.Join(stateRoot, stateLockName))
	if err != nil {
		t.Fatalf("take the state lock: %v", err)
	}
	t.Cleanup(func() { _ = lease.Close() })
}

// TestRunDaemon_RefusesAStateDirAnotherDaemonHolds pins the state lock: a
// second daemon on one volume stops before it loads the UID table, naming
// the other daemon. The table it would load is unreadable, so a lock taken
// after the load shows as the table's refusal.
func TestRunDaemon_RefusesAStateDirAnotherDaemonHolds(t *testing.T) {
	useRoots(t)
	clearAppEnv(t)
	t.Setenv("RUN_INTERVAL", "off")
	t.Setenv("METRICS_LISTEN_ADDR", "")
	rec := capture.Default(t)
	holdStateLock(t)
	if err := os.WriteFile(uidTablePath(), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	err := runDaemon(ctx, socketPath(), recordingRunner("true", nil))

	if !errors.Is(err, filesafe.ErrLeaseHeld) {
		t.Errorf("runDaemon() beside a daemon holding the state lock = %v, want filesafe.ErrLeaseHeld", err)
	}
	if hint, _ := rec.AttrValueExact("state directory lock refused", "hint"); !strings.Contains(hint, "another drs") {
		t.Errorf("lock refusal hint = %q, want it to name another drs", hint)
	}
	if rec.CountExact("UID table refused") != 0 {
		t.Error("the UID table was read past a held lock")
	}
}

// TestRunDaemon_HoldsTheStateLockForItsLife pins that the lease outlives the
// start: while the daemon runs a second taker finds it held, and once the
// daemon stops it is free.
func TestRunDaemon_HoldsTheStateLockForItsLife(t *testing.T) {
	useRoots(t)
	clearAppEnv(t)
	t.Setenv("RUN_INTERVAL", "off")
	t.Setenv("METRICS_LISTEN_ADDR", "")
	cancel, done, runErr := startDaemonForTest(t, recordingRunner("true", nil))
	waitFor(t, 5*time.Second, func() bool {
		_, err := os.Stat(healthMarkerPath())
		return err == nil
	}, "daemon did not report healthy")
	path := filepath.Join(stateRoot, stateLockName)

	if lease, err := filesafe.TryLease(path); !errors.Is(err, filesafe.ErrLeaseHeld) {
		if lease != nil {
			_ = lease.Close()
		}
		t.Fatalf("TryLease beside a running daemon = %v, want filesafe.ErrLeaseHeld", err)
	}
	cancel()
	awaitDaemonStopped(t, done)
	if err := *runErr; err != nil {
		t.Errorf("runDaemon() = %v, want nil", err)
	}
	lease, err := filesafe.TryLease(path)
	if err != nil {
		t.Fatalf("TryLease after the daemon stopped = %v, want the lease", err)
	}
	_ = lease.Close()
}

// TestLockHint: each lock refusal names its own fix.
func TestLockHint(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{errors.Join(errors.New("take the lease"), filesafe.ErrLeaseHeld), "another drs"},
		{errors.Join(errors.New("take the lease"), filesafe.ErrRaced), "replaced"},
		{errors.New("take the lease: permission denied"), "a regular file it owns"},
	} {
		if got := lockHint(tc.err); !strings.Contains(got, tc.want) {
			t.Errorf("lockHint(%v) = %q, want it to say %q", tc.err, got, tc.want)
		}
	}
}

// TestRunDaemon_PreparesTheRepositoryStateRoot: the start makes the
// repositories' state root drs's own 0711 folder, and a file in its place
// stops the start with its own record.
func TestRunDaemon_PreparesTheRepositoryStateRoot(t *testing.T) {
	for _, spoiled := range []bool{false, true} {
		t.Run(map[bool]string{false: "made", true: "a file in its place"}[spoiled], func(t *testing.T) {
			useRoots(t)
			clearAppEnv(t)
			t.Setenv("RUN_INTERVAL", "off")
			t.Setenv("METRICS_LISTEN_ADDR", "")
			rec := capture.Default(t)
			if spoiled {
				if err := os.WriteFile(repoStateRoot, []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			cancel, done, runErr := startDaemonForTest(t, recordingRunner("true", nil))
			if spoiled {
				awaitDaemonStopped(t, done)
				if *runErr == nil {
					t.Error("runDaemon() = nil with a file at the state root, want a refusal")
				}
				if hint, _ := rec.AttrValueExact("repository state directory preflight failed", "hint"); !strings.Contains(hint, "0711") {
					t.Errorf("refusal hint = %q, want it to name the folder drs keeps", hint)
				}
				return
			}
			waitFor(t, 5*time.Second, func() bool {
				_, err := os.Stat(healthMarkerPath())
				return err == nil
			}, "daemon did not report healthy")
			cancel()
			awaitDaemonStopped(t, done)
			if *runErr != nil {
				t.Errorf("runDaemon() = %v, want nil", *runErr)
			}
			if fi, err := os.Lstat(repoStateRoot); err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o711 {
				t.Errorf("repository state root after the start = %v, %v, want a 0711 folder", fi, err)
			}
		})
	}
}

// TestRunDaemon_HungStampReadStopsAtTheDeadline pins both start reads of a
// stamp behind the gate: a stamp that never answers (a FIFO no one writes,
// whose open blocks) stops the daemon at fsCallBudget, before it is ready. It
// runs in real time, since synctest never counts a goroutine in a system call
// as idle.
func TestRunDaemon_HungStampReadStopsAtTheDeadline(t *testing.T) {
	for _, name := range []string{stampName, completedStampName} {
		t.Run(name, func(t *testing.T) {
			useRoots(t)
			clearAppEnv(t)
			t.Setenv("RUN_INTERVAL", "off")
			t.Setenv("METRICS_LISTEN_ADDR", "")
			rec := capture.Default(t)
			fifo := filepath.Join(stateRoot, name)
			if err := syscall.Mkfifo(fifo, 0o600); err != nil {
				t.Fatalf("mkfifo: %v", err)
			}
			var err error
			finished := make(chan struct{})
			go func() {
				defer close(finished)
				err = runDaemon(t.Context(), socketPath(), recordingRunner("true", nil))
			}()
			// Cleanups run last first: the writer frees the blocked read, then
			// the test waits for runDaemon, whose context is done by then.
			t.Cleanup(func() { <-finished })
			t.Cleanup(func() {
				if w, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
					_ = w.Close()
				}
			})

			start := time.Now()
			select {
			case <-finished:
			case <-time.After(fsCallBudget + 10*time.Second):
				t.Fatalf("runDaemon() still running %v after a stamp read hung, want it stopped at the gate's deadline", time.Since(start))
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("runDaemon() over a hung %s = %v, want context.DeadlineExceeded", name, err)
			}
			if got := time.Since(start); got < fsCallBudget {
				t.Errorf("runDaemon() returned after %v, before the gate's %v", got, fsCallBudget)
			}
			if hint, _ := rec.AttrValueExact("state directory preflight failed", "hint"); !strings.Contains(hint, "responding") {
				t.Errorf("hung stamp hint = %q, want it to point at whether the volume is responding", hint)
			}
		})
	}
}

// TestExecutor_ShutdownCancelsQueuedButFinishesInFlight pins the drain
// contract: SIGTERM never abandons the in-flight run (it completes with its
// real outcome) and never starts queued work (it is cancelled with an
// explicit reason). Entry into the runOnce seam is past execute's shutdown
// preflight check, so cancellation after awaitEntered observes an in-flight
// run.
func TestExecutor_ShutdownCancelsQueuedButFinishesInFlight(t *testing.T) {
	useRoots(t)

	runOnce, awaitEntered, release := gatedRunOnce(t)
	d, cancel, _ := newTestDaemon(t, recordingRunner("true", nil))
	d.runOnce = runOnce
	// Registered after newTestDaemon's cleanup so it runs first (LIFO): a
	// mid-test Fatal must release the gated run, or the fixture's <-done
	// wait blocks forever on the executor parked inside the runOnce seam.
	t.Cleanup(release)

	inflight := newJob("external", nil, nil)
	if err := d.queue.Submit(inflight); err != nil {
		t.Fatalf("submit(inflight) = %v", err)
	}
	awaitEntered() // the run has committed: execution is inside runOnce

	queued := newJob("external", []string{"owner/q"}, nil)
	if err := d.queue.Submit(queued); err != nil {
		t.Fatalf("submit(queued) = %v", err)
	}

	cancel()              // SIGTERM lands mid-run
	d.status.BeginDrain() // runDaemon's immediate unhealthy transition
	d.queue.Close()       // daemon stops admission
	release()             // the in-flight run finishes its pass

	select {
	case out := <-inflight.Result():
		if !out.OK {
			t.Errorf("in-flight run outcome ok=false, want true (it must drain, not be abandoned)")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight result not delivered")
	}
	if d.status.Healthy() {
		t.Error("health marker became healthy after shutdown began (the draining run's completion must not overwrite the shutdown state)")
	}
	select {
	case out := <-queued.Result():
		if out.OK {
			t.Error("queued job outcome ok=true after shutdown, want cancelled")
		}
		if out.Reason == "" {
			t.Error("cancelled job carries no reason")
		}
		if out.Duration != 0 {
			t.Errorf("queued job duration = %v, want 0 because the job never ran", out.Duration)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("queued job's cancellation result not delivered")
	}
}

// TestExecutor_ShutdownDuringPreflightNeverStartsRenovate pins the
// child-launch boundary guard: a shutdown that lands after dequeue but
// before the child starts (the state-dir preflight window) cancels the job
// with the explicit shutdown reason and never starts a fresh Renovate pass.
func TestExecutor_ShutdownDuringPreflightNeverStartsRenovate(t *testing.T) {
	useRoots(t)

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // shutdown is already signalled when execute reaches the launch boundary

	var argsLog [][]string
	d, _ := newBareDaemon(t, recordingRunner("true", &argsLog))

	j := newJob("external", nil, nil)
	d.execute(context.WithoutCancel(ctx), ctx.Done(), j)

	if len(argsLog) != 0 {
		t.Error("Renovate was invoked despite shutdown being signalled before launch")
	}
	select {
	case out := <-j.Result():
		if out.OK {
			t.Error("outcome ok=true, want a cancelled result")
		}
		if out.Reason != shutdownCancelReason {
			t.Errorf("outcome reason = %q, want %q", out.Reason, shutdownCancelReason)
		}
		if out.Duration <= 0 {
			t.Errorf("outcome duration = %v, want elapsed time for a job that reached execution", out.Duration)
		}
	default:
		t.Fatal("no result delivered for the job cancelled at the launch boundary")
	}
}

// TestExecutor_PreflightTimeoutDoesNotClaimStateDirUnwritable pins what an
// operator reads when the preflight reaches the same deadline error as an
// elapsed probe budget. The hint must not prescribe a writability remedy.
// Serial: swaps slog.Default.
func TestExecutor_PreflightTimeoutDoesNotClaimStateDirUnwritable(t *testing.T) {
	rec := capture.Default(t)
	runCtx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	d, _ := newBareDaemon(t, recordingRunner("true", nil))
	j := newJob("external", nil, nil)

	d.execute(runCtx, t.Context().Done(), j)
	out := <-j.Result()

	if out.OK {
		t.Error("preflight timeout outcome ok=true, want false")
	}
	if !strings.Contains(out.Reason, "preflight") {
		t.Errorf("preflight timeout outcome reason = %q, want it to identify a preflight failure", out.Reason)
	}
	if strings.Contains(out.Reason, "not writable") {
		t.Errorf("preflight timeout outcome reason = %q, must not claim a writability verdict", out.Reason)
	}
	hint, ok := rec.AttrValueExact("state directory preflight failed", "hint")
	if !ok {
		t.Fatal("no \"state directory preflight failed\" record carried a hint attribute")
	}
	if strings.Contains(hint, "mount a writable volume") {
		t.Errorf("preflight timeout hint = %q, must not prescribe mounting a volume: no writability verdict was reached", hint)
	}
	if !strings.Contains(hint, "responding") {
		t.Errorf("preflight timeout hint = %q, want it to point at whether the mount is responding", hint)
	}
}

// TestTick_SkipsWhenQueueRejects pins the ticker's degradation: a rejected
// submission (queue full) is logged and skipped — the tick must not panic or
// block; the next interval provides freshness.
func TestTick_SkipsWhenQueueRejects(t *testing.T) {
	d := &daemon{queue: trigger.NewQueue[runPayload](0), metrics: testMetrics()} // zero capacity: every submit is rejected
	done := make(chan struct{})
	go func() { defer close(done); d.tick("interval") }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("tick() blocked on a rejected submission; it must skip")
	}
}

// TestStartTicker_FiresStartupThenInterval drives the REAL startTicker and
// pins built-in mode's cadence labels through the daemon's own log lines: the
// first run logs trigger=startup, the next trigger=interval. Not parallel:
// it swaps the global slog default to capture records.
func TestStartTicker_FiresStartupThenInterval(t *testing.T) {
	useRoots(t)
	rec := capture.Default(t)

	d, cancel, execDone := newTestDaemon(t, recordingRunner("true", nil))

	ctx, stop := context.WithCancel(t.Context())
	tickerDone := startTicker(ctx, d, time.Second, true, time.Time{}, true)

	waitFor(t, 5*time.Second, func() bool {
		return len(startTriggers(rec)) >= 2
	}, "ticker did not fire startup + interval within 5s")
	stop()
	<-tickerDone
	cancel()
	d.queue.Close()
	<-execDone

	triggers := startTriggers(rec)
	if triggers[0] != "startup" {
		t.Errorf("first run trigger = %q, want startup", triggers[0])
	}
	if triggers[1] != "interval" {
		t.Errorf("second run trigger = %q, want interval", triggers[1])
	}
}

// TestStartTicker_StartupDueAgreesWithRunLoopAtTheBoundary pins startupDue to
// RunLoop's own first wait: a last run a whole interval old fires at once as
// startup, one a millisecond younger waits that millisecond as interval.
func TestStartTicker_StartupDueAgreesWithRunLoopAtTheBoundary(t *testing.T) {
	const interval = time.Hour
	tests := []struct {
		name        string
		age         time.Duration
		wantWait    time.Duration
		wantTrigger string
	}{
		{name: "just_before_boundary", age: interval - time.Millisecond, wantWait: time.Millisecond, wantTrigger: "interval"},
		{name: "at_boundary", age: interval, wantWait: 0, wantTrigger: "startup"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				d, _ := newBareDaemon(t, nil)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				start := time.Now()
				last := start.Add(-tt.age)

				done := startTicker(ctx, d, interval, true, last, startupDue(last, interval))

				j := <-d.queue.Jobs()
				if waited := time.Since(start); waited != tt.wantWait {
					t.Errorf("startTicker(last=now-%v) fired the first run after %v, want %v", tt.age, waited, tt.wantWait)
				}
				if j.Trigger != tt.wantTrigger {
					t.Errorf("startTicker(last=now-%v) first trigger = %q, want %q", tt.age, j.Trigger, tt.wantTrigger)
				}
				j.Finish(trigger.Result{OK: true})
				cancel()
				<-done
			})
		})
	}
}

// TestStartTicker_DisabledInExternalMode pins that external mode runs no
// ticker: the returned channel is already closed and nothing is submitted.
func TestStartTicker_DisabledInExternalMode(t *testing.T) {
	t.Parallel()
	d := &daemon{queue: trigger.NewQueue[runPayload](4)}
	done := startTicker(t.Context(), d, time.Second, false, time.Time{}, false)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("startTicker(enabled=false) did not return a closed channel")
	}
	if n := len(d.queue.Jobs()); n != 0 {
		t.Errorf("%d jobs submitted in external mode, want 0", n)
	}
}

// TestRunDaemon_ExternalModeBootsHealthyServesAndShutsDownCleanly is the
// composition-root integration test: external mode boots healthy (idle),
// serves a triggered run over the real socket, and on shutdown removes the
// socket and the marker. Not parallel: it uses the package-global
// healthMarkerPath() (the real path the health subcommand probes).
func TestRunDaemon_ExternalModeBootsHealthyServesAndShutsDownCleanly(t *testing.T) {
	useRoots(t)
	t.Setenv("RUN_INTERVAL", "off")

	sock := testSocketPath(t)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	var runErr error
	go func() {
		defer close(done)
		runErr = runDaemon(ctx, sock, recordingRunner("true", nil))
	}()

	// External mode boots healthy: poll until the marker appears.
	waitFor(t, 2*time.Second, func() bool {
		_, err := os.Stat(healthMarkerPath())
		return err == nil
	}, "daemon did not set the health marker healthy on external-mode boot")
	// The socket must be live and serving.
	waitFor(t, 2*time.Second, func() bool {
		_, err := os.Stat(sock)
		return err == nil
	}, "daemon did not bind the trigger socket")

	if code := runClient(sock, []string{"owner/repo"}); code != 0 {
		t.Errorf("runClient() = %d, want 0 (clean triggered run)", code)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("runDaemon did not return after shutdown")
	}
	if runErr != nil {
		t.Errorf("runDaemon() = %v, want nil", runErr)
	}
	if _, err := os.Stat(healthMarkerPath()); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("marker not cleaned up on shutdown; stat err = %v, want not-exist", err)
	}
	if _, err := os.Stat(sock); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("socket file not removed on shutdown; stat err = %v, want not-exist", err)
	}
}

// waitFor polls cond until true or the deadline, failing the test with msg.
func waitFor(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal(msg)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// startTriggers returns the trigger= attr of each pass's first run, its
// discovery run: each "renovate run starting" record naming no repository.
func startTriggers(rec *capture.Recorder) []string {
	var out []string
	for _, r := range rec.Records() {
		if r.Message != "renovate run starting" {
			continue
		}
		trig, discovery := "", false
		r.Attrs(func(a slog.Attr) bool {
			switch a.Key {
			case "trigger":
				trig = a.Value.String()
			case "repos":
				repos, _ := a.Value.Any().([]string)
				discovery = len(repos) == 0
			}
			return true
		})
		if discovery {
			out = append(out, trig)
		}
	}
	return out
}

// TestRunDaemon_BootFailureUpdatesMarkerOnlyAfterAcquiringSocket pins the
// owner-state boundary: a boot that acquires the socket clears stale health
// before a later failure, while a refused second daemon leaves the live
// daemon's marker untouched. Not parallel: it uses healthMarkerPath().
func TestRunDaemon_BootFailureUpdatesMarkerOnlyAfterAcquiringSocket(t *testing.T) {
	t.Run("ops listener fails after the socket bind", func(t *testing.T) {
		useRoots(t)
		// A previous life left a healthy marker.
		if err := os.WriteFile(healthMarkerPath(), nil, 0o600); err != nil {
			t.Fatalf("setup previous life's marker: %v", err)
		}
		t.Setenv("METRICS_LISTEN_ADDR", "not-a-port")
		sock := testSocketPath(t)
		if err := runDaemon(t.Context(), sock, recordingRunner("true", nil)); err == nil {
			t.Fatal("runDaemon() = nil, want error")
		}
		if _, err := os.Stat(healthMarkerPath()); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("healthy marker survived a failed boot; stat err = %v, want not-exist (a crash-looping boot must never probe healthy)", err)
		}
	})
	t.Run("live_socket_owner", func(t *testing.T) {
		useRoots(t)
		if err := os.WriteFile(healthMarkerPath(), nil, 0o600); err != nil {
			t.Fatalf("setup previous life's marker: %v", err)
		}
		sock := testSocketPath(t)
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatalf("listen on trigger socket: %v", err)
		}
		t.Cleanup(func() { _ = ln.Close() })

		if err := runDaemon(t.Context(), sock, recordingRunner("true", nil)); err == nil {
			t.Fatal("runDaemon() = nil, want error")
		}
		if _, err := os.Stat(healthMarkerPath()); err != nil {
			t.Errorf("live daemon's healthy marker was changed by a refused boot; stat err = %v, want present", err)
		}
	})
}

// TestRunDaemon_BuiltinModeStartsUnhealthyThenFlipsHealthy: with no last-run
// record in the state dir the startup run is due, so built-in mode boots
// unhealthy until that run proves the setup, then flips healthy. The runner
// holds the startup run open so the boot state is observable without a race.
// Not parallel: it uses the package-global stateRoot.
func TestRunDaemon_BuiltinModeStartsUnhealthyThenFlipsHealthy(t *testing.T) {
	useRoots(t)
	t.Setenv("RUN_INTERVAL", "6h") // one startup run; no further tick within the test

	entered := make(chan struct{})
	proceed := make(chan struct{})
	var once sync.Once
	// The discovery run passes; the repository's run is held, so the marker
	// is judged while the pass is still running.
	runner := func(l *launch) []string {
		if l.report != discoveredFile {
			once.Do(func() { close(entered) })
			<-proceed
		}
		return []string{"/bin/sh", "-c", discovered(l, "exit 0")}
	}

	sock := testSocketPath(t)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	var runErr error
	go func() {
		defer close(done)
		runErr = runDaemon(ctx, sock, runner)
	}()

	select {
	case <-entered: // the startup run is executing; the marker must still be unhealthy
	case <-done: // boot failed before the startup run; fail fast with the cause
		t.Fatalf("runDaemon returned before the startup run began: %v", runErr)
	case <-time.After(5 * time.Second):
		t.Fatal("startup run did not begin")
	}
	if _, err := os.Stat(healthMarkerPath()); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("marker present before the first run completed; stat err = %v, want not-exist (built-in mode boots unhealthy)", err)
	}
	close(proceed) // let the startup run finish

	waitFor(t, 5*time.Second, func() bool {
		_, err := os.Stat(healthMarkerPath())
		return err == nil
	}, "marker not set healthy after the startup run completed")

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("runDaemon did not return after shutdown")
	}
	if runErr != nil {
		t.Errorf("runDaemon() = %v, want nil", runErr)
	}
}

// TestExecutor_HaltsAdmissionAfterSurvivingGroup: once a run reports that
// its processes are not proven gone, the executor never starts a queued run
// (a survivor may still write the state), fails that run and every
// queued waiter with the containment reason, leaves health unhealthy and
// delivers the run's error as the fatal one. The report is injected at the
// runOnce seam so the queued waiter is in place before the halt.
func TestExecutor_HaltsAdmissionAfterSurvivingGroup(t *testing.T) {
	useRoots(t)

	ctx, cancel := context.WithCancel(context.Background())
	invocations := 0
	d, _ := newBareDaemon(t, recordingRunner("true", nil))
	d.status.Set(true) // a healthy pre-containment state the halt must clear
	d.runOnce = func(context.Context, time.Duration, string, *launch, runCommand) runResult {
		invocations++
		return runResult{err: errNotProvenGone, outcome: runContained}
	}

	first := newJob("external", nil, nil)
	second := newJob("external", []string{"owner/q"}, nil)
	if err := d.queue.Submit(first); err != nil {
		t.Fatalf("submit(first) = %v", err)
	}
	if err := d.queue.Submit(second); err != nil {
		t.Fatalf("submit(second) = %v", err)
	}

	done := make(chan struct{})
	go func() { defer close(done); d.runJobs(ctx) }()
	t.Cleanup(func() { cancel(); d.queue.Close(); <-done })

	for _, tc := range []struct {
		name string
		j    *trigger.Job[runPayload]
	}{{"surviving run", first}, {"queued waiter", second}} {
		select {
		case out := <-tc.j.Result():
			if out.OK {
				t.Errorf("%s outcome ok=true, want false", tc.name)
			}
			if out.Reason != containmentLostReason {
				t.Errorf("%s outcome reason = %q, want %q", tc.name, out.Reason, containmentLostReason)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s result not delivered", tc.name)
		}
	}
	if invocations != 1 {
		t.Errorf("runOnce invoked %d times, want 1: no run may start after a contained one", invocations)
	}
	if d.status.Healthy() {
		t.Error("health marker healthy after containment loss, want unhealthy")
	}
	select {
	case err := <-d.fatal:
		if !errors.Is(err, errNotProvenGone) {
			t.Errorf("fatal error = %v, want it to match errNotProvenGone", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("fatal containment error not delivered to runDaemon's channel")
	}
}

// TestRunDaemon_LateContainmentLossAfterShutdownReturnsError: when shutdown
// wins daemon.run's select while a run drains, and that run then kills its
// worker and leaves a process drs cannot end, daemon.run still returns an
// error matching errNotProvenGone, so the container restart ends every
// process. In external mode the marker boots healthy, so BeginDrain flipping
// it unhealthy is a deterministic post-select signal. Not parallel: it uses
// the package-global healthMarkerPath().
func TestRunDaemon_LateContainmentLossAfterShutdownReturnsError(t *testing.T) {
	unprovable(t)
	runner, entered, release := workerKiller(t)
	d, sock := newContainmentDaemon(t, runner)
	cancel, runErr := startContainmentDaemon(t, d, sock, release)

	// External mode boots healthy; wait for the marker so the trigger below
	// cannot race run's startup. No socket poll: the test bound the listener
	// itself before starting run, and a connection completed into the listen
	// backlog is served whenever Serve begins.
	waitFor(t, 5*time.Second, func() bool {
		_, err := os.Stat(healthMarkerPath())
		return err == nil
	}, "daemon did not set the health marker healthy on external-mode boot")

	clientDone := make(chan int, 1)
	go func() { clientDone <- runClient(sock, []string{testRepo}) }()
	entered() // the triggered run is executing

	cancel() // ordinary shutdown wins the select while the run drains
	// BeginDrain flips the marker unhealthy (file removed) and runs only
	// after the select resolved, so marker absence proves ctx.Done won (the
	// fatal channel was still empty) and the loss below exercises the
	// post-drain fold-in, not the select's own fatal branch.
	waitFor(t, 5*time.Second, func() bool {
		_, err := os.Stat(healthMarkerPath())
		return errors.Is(err, fs.ErrNotExist)
	}, "daemon.run did not begin shutdown after cancellation")
	release() // the draining run now kills its worker

	if err := runErr(); !errors.Is(err, errNotProvenGone) {
		t.Errorf("daemon.run() = %v, want it to match errNotProvenGone (a late containment loss must still exit non-zero)", err)
	}
	select {
	case code := <-clientDone:
		if code != 1 {
			t.Errorf("runClient() = %d, want 1 (the contained run's waiter gets the containment failure)", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("triggered run's client did not exit")
	}
}

// TestRunDaemon_ContainmentLossWhileRunningShutsDownWithError: a run that
// kills its own worker and leaves a process drs cannot end, with no SIGTERM
// anywhere, shuts the daemon down
// through daemon.run's fatal branch with an error matching errNotProvenGone,
// so main exits non-zero and the container restart ends every process. Not
// parallel: it uses the package-global stateRoot.
func TestRunDaemon_ContainmentLossWhileRunningShutsDownWithError(t *testing.T) {
	unprovable(t)
	runner, entered, release := workerKiller(t)
	d, sock := newContainmentDaemon(t, runner)
	_, runErr := startContainmentDaemon(t, d, sock, release)

	// No socket poll: the test bound the listener itself before starting run,
	// so the client's connection lands in the listen backlog and is served
	// whenever Serve begins.
	clientDone := make(chan int, 1)
	go func() { clientDone <- runClient(sock, []string{testRepo}) }()
	entered()
	release()

	if err := runErr(); !errors.Is(err, errNotProvenGone) {
		t.Errorf("daemon.run() = %v, want it to match errNotProvenGone (a mid-operation containment loss must exit non-zero without an external stop)", err)
	}
	select {
	case code := <-clientDone:
		if code != 1 {
			t.Errorf("runClient() = %d, want 1 (the contained run's trigger must report failure)", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("triggered run's client did not exit")
	}
}

// newContainmentDaemon is newBareDaemon's external-mode daemon whose runs
// use runner, with a socket path for its own listener.
func newContainmentDaemon(t *testing.T, runner runCommand) (*daemon, string) {
	t.Helper()
	d, _ := newBareDaemon(t, runner)
	return d, testSocketPath(t)
}

// startContainmentDaemon runs d.run on a listener at sock and returns its
// stop and a func that waits for its error. A mid-test Fatal must not leak the
// daemon: cleanup stops it, releases the held run and waits, before later
// cleanups remove the shared marker and restore the global logger.
func startContainmentDaemon(t *testing.T, d *daemon, sock string, release func()) (cancel context.CancelFunc, runErr func() error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	ln, err := ownersock.Listen(ownersock.Config{Path: sock})
	if err != nil {
		t.Fatalf("ownersock.Listen(%q) = %v", sock, err)
	}
	done := make(chan error, 1)
	go func() { done <- d.run(ctx, ln, sock, time.Hour, false, time.Time{}) }()
	// A killed worker's report ends at its death, well inside workerGrace.
	const stopBound = 30 * time.Second
	var result error
	var once sync.Once
	runErr = func() error {
		once.Do(func() {
			select {
			case result = <-done:
			case <-time.After(stopBound):
				t.Error("daemon.run did not return after the containment loss")
			}
		})
		return result
	}
	t.Cleanup(func() {
		cancel()
		release()
		runErr()
	})
	return cancel, runErr
}

// TestStartTicker_ReportsTheNextRun pins next_run_timestamp_seconds, which the
// Next run tile reads: a due startup run serves now while it runs, then each
// arm of the interval loop serves the time its run starts, and a run that is
// not due serves the loop's first arm. age 0 means no run on record.
func TestStartTicker_ReportsTheNextRun(t *testing.T) {
	const interval = time.Hour
	for _, tt := range []struct {
		name               string
		age                time.Duration
		armed, afterOneRun time.Duration
	}{
		{name: "startup due", age: 0, armed: interval, afterOneRun: 2 * interval},
		{name: "startup not due", age: 30 * time.Minute, armed: 30 * time.Minute, afterOneRun: 30*time.Minute + interval},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				d, _ := newBareDaemon(t, nil)
				reg := measure.NewRegistry(metricsPrefix)
				d.metrics = newRunMetrics(reg, "built-in", "token", runBoot{})
				next := func() float64 { return series(t, reg)[seriesKey("next_run_timestamp_seconds")] }
				ctx, cancel := context.WithCancel(t.Context())
				t0 := time.Now()
				var last time.Time
				if tt.age > 0 {
					last = t0.Add(-tt.age)
				}
				due := startupDue(last, interval)

				done := startTicker(ctx, d, interval, true, last, due)
				if due {
					j := <-d.queue.Jobs()
					if got, want := next(), float64(t0.Unix()); got != want {
						t.Errorf("next_run_timestamp_seconds while the startup run runs = %v, want now %v", got, want)
					}
					j.Finish(trigger.Result{OK: true})
				}
				synctest.Wait()
				if got, want := next(), float64(t0.Add(tt.armed).Unix()); got != want {
					t.Errorf("next_run_timestamp_seconds once the loop arms = %v, want t0+%v", got, tt.armed)
				}

				go func() {
					for j := range d.queue.Jobs() {
						j.Finish(trigger.Result{OK: true})
					}
				}()
				synctest.Sleep(tt.armed + time.Minute)
				if got, want := next(), float64(t0.Add(tt.afterOneRun).Unix()); got != want {
					t.Errorf("next_run_timestamp_seconds after the first interval run = %v, want t0+%v", got, tt.afterOneRun)
				}
				cancel()
				<-done
				d.queue.Close()
			})
		})
	}
}
