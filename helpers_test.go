package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/cplieger/go/health/v2"
	"github.com/cplieger/go/measure/v3"
	"github.com/cplieger/go/scheduler/v3"
	"github.com/cplieger/go/scheduler/v3/trigger"
)

func newJob(trig string, repos, env []string) *trigger.Job[runPayload] {
	return trigger.NewJob(trig, runPayload{Repos: repos, Env: env})
}

// The executor is deliberately not started; callers control its lifetime.
func newBareDaemon(t *testing.T, runner scheduler.CommandRunner) (*daemon, string) {
	t.Helper()
	dir := t.TempDir()
	markerPath := filepath.Join(dir, "marker")
	st := health.NewStatus(health.WithMarker(markerPath))
	stampFile := filepath.Join(dir, stampName)
	d := &daemon{
		queue:     trigger.NewQueue[runPayload](queueCapacity),
		status:    st,
		verifier:  newBaseDirVerifier(),
		stamp:     scheduler.NewStamp(stampFile),
		completed: scheduler.NewStamp(filepath.Join(dir, completedStampName)),
		metrics:   testMetrics(),
		newCmd:    runner,
		runOnce:   runRenovateOnce,
		now:       time.Now,
		stampPath: stampFile,
		timeout:   time.Minute,
		fatal:     make(chan error, 1),
	}
	return d, markerPath
}

// testMetrics returns run metrics on a registry of their own.
func testMetrics() *runMetrics {
	return newRunMetrics(measure.NewRegistry(metricsPrefix), "external", "token", runBoot{})
}

// maxSunPath is the longest usable unix-socket path: Linux sun_path is
// 108 bytes including the trailing NUL.
const maxSunPath = 107

// testSocketPath returns a unix-socket path short enough for sun_path:
// t.TempDir() embeds the full test name, which overflows the limit under a
// long TMPDIR and fails bind with EINVAL. The helper honors a configured
// TMPDIR when the short random directory it yields still fits sun_path
// (keeping test scratch inside a workspace-scoped root), and falls back to
// /tmp — where the production socket lives — only when TMPDIR is too deep.
func testSocketPath(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "drs-sock-")
	if err != nil {
		t.Fatalf("mktemp for socket dir: %v", err)
	}
	path := filepath.Join(dir, "s.sock")
	if len(path) > maxSunPath {
		// TMPDIR is too deep for sun_path; fall back to /tmp.
		_ = os.RemoveAll(dir)
		if dir, err = os.MkdirTemp("/tmp", "drs-sock-"); err != nil {
			t.Fatalf("mktemp for socket dir: %v", err)
		}
		path = filepath.Join(dir, "s.sock")
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return path
}

// newTestCommand builds a fake run's Command as production does, with no
// output wiring.
var newTestCommand = scheduler.NewCommandRunner(scheduler.DefaultGrace)

// heldLeaderRunner returns a CommandRunner whose child publishes its pid, which
// is its process group id, then waits for release and exits with code.
// leaderPid waits for the pid; release lets the child exit.
func heldLeaderRunner(t *testing.T, code int) (runner scheduler.CommandRunner, leaderPid func() int, release func()) {
	t.Helper()
	dir := t.TempDir()
	pidPath, releasePath := filepath.Join(dir, "leader.pid"), filepath.Join(dir, "release")
	runner = func(ctx context.Context, _ string, _ ...string) *scheduler.Command {
		return newTestCommand(ctx, "sh", "-c",
			`echo $$ > "$1.tmp"; mv "$1.tmp" "$1"; until [ -e "$2" ]; do sleep 0.05; done; exit "$3"`,
			"sh", pidPath, releasePath, strconv.Itoa(code))
	}
	leaderPid = func() int {
		t.Helper()
		var raw []byte
		waitFor(t, 5*time.Second, func() bool {
			var err error
			raw, err = os.ReadFile(pidPath)
			return err == nil
		}, "the run leader never published its pid")
		pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
		if err != nil {
			t.Fatalf("bad leader PID file content %q: %v", raw, err)
		}
		return pid
	}
	release = func() {
		t.Helper()
		if err := os.WriteFile(releasePath, nil, 0o600); err != nil {
			t.Fatalf("release the run leader: %v", err)
		}
	}
	return runner, leaderPid, release
}

// joinZombie adds a SIGKILLed, unreaped child of the test binary to pgid's
// process group. A zombie stays a group member whatever signal the group gets,
// so the group outlives its stop until reap; cleanup reaps it too. The test
// owns the reap, so no assertion depends on an init reaping orphans.
func joinZombie(t *testing.T, pgid int) (reap func()) {
	t.Helper()
	holder := exec.Command("sleep", "300")
	holder.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: pgid}
	if err := holder.Start(); err != nil {
		t.Fatalf("start group holder: %v", err)
	}
	var once sync.Once
	reap = func() { once.Do(func() { _ = holder.Wait() }) }
	t.Cleanup(func() {
		_ = holder.Process.Kill()
		reap()
	})
	// A holder outside the group would leave it empty at the leader's exit,
	// and every containment assertion would then pass for the wrong reason.
	if got, err := syscall.Getpgid(holder.Process.Pid); err != nil || got != pgid {
		t.Fatalf("group holder pgid = (%d, %v), want (%d, nil)", got, err, pgid)
	}
	if err := holder.Process.Kill(); err != nil {
		t.Fatalf("kill group holder: %v", err)
	}
	return reap
}

// shellAssertRunner returns a CommandRunner whose child is a shell running
// script — exit 0 iff the assertion holds — used to verify the child's real
// environment.
func shellAssertRunner(script string) scheduler.CommandRunner {
	return func(ctx context.Context, _ string, _ ...string) *scheduler.Command {
		return newTestCommand(ctx, "sh", "-c", script)
	}
}

// gatedRunner returns a CommandRunner whose child signals readiness by
// creating a marker file and then blocks until released (exiting 0, so a
// drained run reports its real clean outcome). awaitEntered fails the test
// if the child never starts; release lets it finish its pass.
func gatedRunner(t *testing.T) (runner scheduler.CommandRunner, awaitEntered, release func()) {
	t.Helper()
	dir := t.TempDir()
	enteredPath := filepath.Join(dir, "entered")
	proceedPath := filepath.Join(dir, "proceed")
	runner = func(ctx context.Context, _ string, _ ...string) *scheduler.Command {
		return newTestCommand(ctx, "sh", "-c",
			`: > "$1"; until [ -e "$2" ]; do sleep 0.05; done`, "sh", enteredPath, proceedPath)
	}
	awaitEntered = func() {
		waitFor(t, 5*time.Second, func() bool {
			_, err := os.Stat(enteredPath)
			return err == nil
		}, "in-flight child never started")
	}
	release = func() {
		if err := os.WriteFile(proceedPath, nil, 0o600); err != nil {
			t.Fatalf("release the in-flight child: %v", err)
		}
	}
	return runner, awaitEntered, release
}

// gatedRunOnce returns a runOnce seam that signals entry after execute's
// shutdown preflight check, a boundary gatedRunner's readiness file cannot
// observe, then blocks until released and reports a clean outcome.
func gatedRunOnce(t *testing.T) (runOnce func(context.Context, time.Duration, string, runPayload, scheduler.CommandRunner) runResult, awaitEntered, release func()) {
	t.Helper()
	entered := make(chan struct{})
	proceed := make(chan struct{})
	runOnce = func(context.Context, time.Duration, string, runPayload, scheduler.CommandRunner) runResult {
		close(entered)
		<-proceed
		return runResult{outcome: runComplete}
	}
	awaitEntered = func() {
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("in-flight run never committed")
		}
	}
	var releaseOnce sync.Once
	return runOnce, awaitEntered, func() { releaseOnce.Do(func() { close(proceed) }) }
}

// seedStamp writes a last-run record in the stamp's documented one-line
// format, so tests control the recorded time (Record always stamps now).
func seedStamp(t *testing.T, path string, ts time.Time, outcome string) {
	t.Helper()
	line := ts.UTC().Format(time.RFC3339Nano) + " " + outcome + "\n"
	if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
		t.Fatalf("seed stamp file %s: %v", path, err)
	}
}

// clearAppEnv unsets every GitHub App setting for the test, so a shell or CI
// job that carries App settings cannot switch the code under test into App
// mode.
func clearAppEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{envAppID, envAppInstallationID, envAppKeyFile, envAppKeyInline} {
		t.Setenv(key, "")
	}
}
