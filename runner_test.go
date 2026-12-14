package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cplieger/go/scheduler/v3"
	"github.com/cplieger/go/slogx/capture"
)

func TestRenovateInvocation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		repos    []string
		wantArgs []string
	}{
		{"no repos runs configured set", nil, []string{"renovate"}},
		{"single repo passed through", []string{"owner/repo"}, []string{"renovate", "owner/repo"}},
		{"multiple repos passed through", []string{"a/b", "c/d"}, []string{"renovate", "a/b", "c/d"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			gotName, gotArgs := renovateInvocation(tt.repos)
			if gotName != renovateEntrypoint {
				t.Errorf("name = %q, want %q (must route through the image entrypoint)", gotName, renovateEntrypoint)
			}
			if !slices.Equal(gotArgs, tt.wantArgs) {
				t.Errorf("args = %v, want %v", gotArgs, tt.wantArgs)
			}
		})
	}
}

// recordingRunner returns a scheduler.CommandRunner that records each
// invocation's argument slice (index 0 is the renovate command, the rest are
// repo slugs) and runs the fixed binary bin instead of the real entrypoint
// (absent in the test environment). /usr/bin/true and /usr/bin/false give
// deterministic exit codes. Safe for concurrent use is NOT claimed: callers
// that need cross-goroutine reads synchronize via the daemon's own ordering
// (one executor, sequential runs).
func recordingRunner(bin string, argsLog *[][]string) scheduler.CommandRunner {
	return func(ctx context.Context, _ string, args ...string) *scheduler.Command {
		if argsLog != nil {
			*argsLog = append(*argsLog, slices.Clone(args))
		}
		return newTestCommand(ctx, bin)
	}
}

// TestRunRenovateOnce_EnvHandling pins the environment contract: a non-nil
// job env REPLACES the child environment wholesale (the forwarded client
// environ, overrides included), and a nil env inherits the daemon's. The
// child is a shell that fails unless the marker variable is present/absent
// as expected, so the assertion is on the child's real environment.
func TestRunRenovateOnce_EnvHandling(t *testing.T) {
	tests := []struct {
		name string
		env  []string
		// script exits 0 iff the environment matches the expectation.
		script string
	}{
		{
			name:   "forwarded env replaces the child environment",
			env:    []string{"RENOVATE_TEST_MARKER=forwarded", "PATH=" + os.Getenv("PATH")},
			script: `[ "$RENOVATE_TEST_MARKER" = "forwarded" ]`,
		},
		{
			name:   "forwarded env does not merge omitted daemon variables",
			env:    []string{"RENOVATE_TEST_MARKER=forwarded", "PATH=" + os.Getenv("PATH")},
			script: `[ -z "${RENOVATE_DAEMON_ONLY+x}" ]`,
		},
		{
			name:   "nil env inherits the daemon environment",
			env:    nil,
			script: `[ "$RENOVATE_TEST_MARKER" = "inherited" ]`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("RENOVATE_TEST_MARKER", "inherited")
			t.Setenv("RENOVATE_DAEMON_ONLY", "daemon")
			runner := shellAssertRunner(tt.script)
			if got := runRenovateOnce(t.Context(), time.Minute, "test", runPayload{Env: tt.env}, runner).outcome; got != runComplete {
				t.Errorf("runRenovateOnce().outcome = %v, want runComplete: the child did not see the expected environment (env=%v)", got, tt.env)
			}
		})
	}
}

func TestDefaultCommandRunner(t *testing.T) {
	t.Parallel()
	cmd := defaultCommandRunner(t.Context(), "echo", "hi")
	if cmd.Stdout != os.Stdout {
		t.Error("Stdout not wired to os.Stdout (Renovate output must stream to the container log)")
	}
	if cmd.Stderr != os.Stderr {
		t.Error("Stderr not wired to os.Stderr")
	}
}

// TestRunRenovateOnce_EnvCarriesChildOverrides pins the scheduler's fixed
// child-environment overrides at the child: whatever env a run starts from
// (nil/ticker or a forwarded client environ, even one carrying a conflicting
// value), the child sees exactly DUMB_INIT_SETSID=0.
func TestRunRenovateOnce_EnvCarriesChildOverrides(t *testing.T) {
	const script = `[ "$DUMB_INIT_SETSID" = "0" ]`
	tests := []struct {
		name string
		env  []string
	}{
		{"ticker run (nil env inherits daemon environ)", nil},
		{"forwarded env without the variable", []string{"RENOVATE_X=y", "PATH=" + os.Getenv("PATH")}},
		{"forwarded env re-enabling setsid is overridden", []string{"DUMB_INIT_SETSID=1", "PATH=" + os.Getenv("PATH")}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// The daemon environ must be overridden too.
			t.Setenv("DUMB_INIT_SETSID", "1")
			runner := shellAssertRunner(script)
			if got := runRenovateOnce(t.Context(), time.Minute, "test", runPayload{Env: tt.env}, runner).outcome; got != runComplete {
				t.Errorf("runRenovateOnce().outcome = %v, want runComplete: child did not see the override (env=%v)", got, tt.env)
			}
		})
	}
}

// DUMB_INIT_SETSID=0 keeps descendants in the runner's process group. The
// payload ignores SIGTERM, so only the KILL escalation ends it, and the run
// must still report its timeout.
func TestRunRenovateOnce_TimeoutKillsSessionEscapedDescendants(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Skip("setsid unavailable; cannot model dumb-init's session split")
	}
	pidPath := t.TempDir() + "/payload.pid"
	// $1 is pidPath. The payload records its own PID, then blocks well past
	// the run timeout. In-group branch: the payload replaces the entrypoint
	// (stays in the scheduler's group). Default branch: setsid -w detaches
	// it into a new session, exactly like unfixed dumb-init.
	const fakeDumbInit = `if [ "$DUMB_INIT_SETSID" = "0" ]; then
	exec sh -c 'trap "" TERM; echo $$ > "$0"; exec sleep 30' "$1"
fi
exec setsid -w sh -c 'echo $$ > "$0"; exec sleep 30' "$1"`
	runner := func(ctx context.Context, _ string, _ ...string) *scheduler.Command {
		cmd := defaultCommandRunner(ctx, "sh", "-c", fakeDumbInit, "sh", pidPath)
		cmd.Stdout, cmd.Stderr = nil, nil // the payload must not hold the test's stdout pipe
		return cmd
	}

	if got := runRenovateOnce(t.Context(), 500*time.Millisecond, "test", runPayload{}, runner).outcome; got != runTimedOut {
		t.Fatalf("runRenovateOnce().outcome = %v for a run that exceeded the timeout, want runTimedOut", got)
	}

	raw, err := os.ReadFile(pidPath)
	if err != nil {
		t.Fatalf("payload never recorded its PID (entrypoint model did not start): %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatalf("bad PID file content %q: %v", raw, err)
	}
	waitFor(t, 5*time.Second, func() bool {
		return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
	}, "a descendant of the run survived the timeout: the process-group containment is broken")
}

// TestRunRenovateOnce_ClassifiesTimeoutAndFailureDistinctly pins a timed-out
// run apart from a genuine non-zero exit: its outcome, the exit code the run
// finished record carries, and its ERROR message. The docs' message table
// lists both messages and the image smoke test reads "renovate run failed".
func TestRunRenovateOnce_ClassifiesTimeoutAndFailureDistinctly(t *testing.T) {
	tests := []struct {
		name     string
		command  []string
		wantMsg  string
		timeout  time.Duration
		outcome  runOutcome
		exitCode int
	}{
		{
			name:     "timeout logs renovate run timed out",
			command:  []string{"sleep", "5"},
			timeout:  100 * time.Millisecond,
			wantMsg:  "renovate run timed out",
			outcome:  runTimedOut,
			exitCode: -1,
		},
		{
			name:     "non-zero exit logs renovate run failed",
			command:  []string{"false"},
			timeout:  time.Minute,
			wantMsg:  "renovate run failed",
			outcome:  runFailed,
			exitCode: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := capture.Default(t)
			runner := func(ctx context.Context, _ string, _ ...string) *scheduler.Command {
				return newTestCommand(ctx, tt.command[0], tt.command[1:]...)
			}
			got := runRenovateOnce(t.Context(), tt.timeout, "test", runPayload{}, runner)
			if got.outcome != tt.outcome || got.exitCode != tt.exitCode {
				t.Errorf("runRenovateOnce() = (outcome %v, exit code %d), want (%v, %d)", got.outcome, got.exitCode, tt.outcome, tt.exitCode)
			}
			if n := rec.CountLevel(slog.LevelError, tt.wantMsg); n != 1 {
				t.Errorf("ERROR records matching %q = %d, want 1; captured: %v", tt.wantMsg, n, rec.Messages())
			}
		})
	}
}

// TestRunRenovateOnce_TimedOutRunRecordsItsTimeout pins the timed-out line's
// attributes the docs' message table lists: the limit that fired and an
// elapsed time no shorter than it. Serial: swaps slog.Default.
func TestRunRenovateOnce_TimedOutRunRecordsItsTimeout(t *testing.T) {
	const timeout = 100 * time.Millisecond
	rec := capture.Default(t)
	runner := func(ctx context.Context, _ string, _ ...string) *scheduler.Command {
		return newTestCommand(ctx, "sleep", "5")
	}

	if got := runRenovateOnce(t.Context(), timeout, "test", runPayload{}, runner).outcome; got != runTimedOut {
		t.Fatalf("runRenovateOnce().outcome = %v, want runTimedOut", got)
	}
	msg := capture.Message("renovate run timed out")
	if v, ok := rec.Attr(msg, "timeout"); !ok || v.Kind() != slog.KindDuration || v.Duration() != timeout {
		t.Errorf("timed-out record timeout = (%v, %v), want the %v duration", v, ok, timeout)
	}
	if v, ok := rec.Attr(msg, "duration_ms"); !ok || v.Kind() != slog.KindInt64 || v.Int64() < timeout.Milliseconds() {
		t.Errorf("timed-out record duration_ms = (%v, %v), want an int64 of at least %d", v, ok, timeout.Milliseconds())
	}
}

// TestRunRenovateOnce_EnvironmentValuesNeverReachLifecycleLogs pins the
// credential boundary on the run's own lifecycle records: the forwarded
// environment can carry RENOVATE_TOKEN, so no value from it may appear in a
// message or an attribute. Serial: swaps slog.Default.
func TestRunRenovateOnce_EnvironmentValuesNeverReachLifecycleLogs(t *testing.T) {
	const secret = "test-only-renovate-token-7f3c9d"
	rec := capture.Default(t)
	runner := func(ctx context.Context, _ string, _ ...string) *scheduler.Command {
		return newTestCommand(ctx, "true")
	}

	got := runRenovateOnce(t.Context(), time.Minute, "external",
		runPayload{Repos: []string{"owner/repo"}, Env: []string{"RENOVATE_TOKEN=" + secret}}, runner).outcome

	if got != runComplete {
		t.Fatalf("runRenovateOnce().outcome = %v, want runComplete", got)
	}
	if key, value, found := leakedRecord(rec, secret); found {
		t.Errorf("runRenovateOnce().outcome leaked a forwarded environment value in %s = %q", key, value)
	}
}

// TestRunRenovateOnce_LifecycleRecordsCarryCorrelationAttributes pins that
// every pass emits one "renovate run starting" record (trigger, repo scope,
// timeout) and one terminal record (trigger, elapsed), so a terminal line ties
// back to its start. The image smoke test reads the clean-run message.
// Serial: swaps slog.Default.
func TestRunRenovateOnce_LifecycleRecordsCarryCorrelationAttributes(t *testing.T) {
	tests := []struct {
		name          string
		trigger       string
		repos         []string
		timeout       time.Duration
		runner        scheduler.CommandRunner
		terminalMsg   string
		terminalLevel slog.Level
	}{
		{
			name:    "clean run",
			trigger: "startup",
			repos:   []string{"owner/repo"},
			timeout: time.Minute,
			runner: func(ctx context.Context, _ string, _ ...string) *scheduler.Command {
				return newTestCommand(ctx, "true")
			},
			terminalMsg:   "renovate run complete",
			terminalLevel: slog.LevelInfo,
		},
		{
			name:    "timed-out run",
			trigger: "interval",
			repos:   []string{"owner/slow"},
			timeout: 100 * time.Millisecond,
			runner: func(ctx context.Context, _ string, _ ...string) *scheduler.Command {
				return newTestCommand(ctx, "sleep", "5")
			},
			terminalMsg:   "renovate run timed out",
			terminalLevel: slog.LevelError,
		},
		{
			name:    "non-zero exit",
			trigger: "external",
			repos:   []string{"owner/broken"},
			timeout: time.Minute,
			runner: func(ctx context.Context, _ string, _ ...string) *scheduler.Command {
				return newTestCommand(ctx, "false")
			},
			terminalMsg:   "renovate run failed",
			terminalLevel: slog.LevelError,
		},
		{
			name:    "start failure",
			trigger: "external",
			repos:   []string{"owner/unstartable"},
			timeout: time.Minute,
			runner: func(ctx context.Context, _ string, _ ...string) *scheduler.Command {
				return newTestCommand(ctx, "/nonexistent/renovate-entrypoint.sh")
			},
			terminalMsg:   "renovate run failed",
			terminalLevel: slog.LevelError,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := capture.Default(t)

			_ = runRenovateOnce(t.Context(), tt.timeout, tt.trigger,
				runPayload{Repos: tt.repos}, tt.runner).outcome

			if got := rec.CountExact("renovate run starting"); got != 1 {
				t.Fatalf("records matching %q = %d, want 1; captured: %v", "renovate run starting", got, rec.Messages())
			}
			if got := rec.CountExact(tt.terminalMsg); got != 1 {
				t.Fatalf("records matching %q = %d, want 1; captured: %v", tt.terminalMsg, got, rec.Messages())
			}
			if got, ok := rec.AttrValueExact("renovate run starting", "trigger"); !ok || got != tt.trigger {
				t.Errorf("start record trigger = (%q, %v), want (%q, true)", got, ok, tt.trigger)
			}
			if got, ok := rec.Attr("renovate run starting", "repos"); !ok || !slices.Equal(reposAttr(t, got), tt.repos) {
				t.Errorf("start record repos = (%v, %v), want %v", got, ok, tt.repos)
			}
			timeoutAttr, ok := rec.Attr("renovate run starting", "timeout")
			if !ok || timeoutAttr.Kind() != slog.KindDuration || timeoutAttr.Duration() != tt.timeout {
				t.Errorf("start record timeout = (%v, %v), want the %v duration", timeoutAttr, ok, tt.timeout)
			}
			if got := rec.CountLevel(tt.terminalLevel, tt.terminalMsg); got != 1 {
				t.Errorf("%s records matching %q = %d, want 1; captured: %v", tt.terminalLevel, tt.terminalMsg, got, rec.Messages())
			}
			if got, ok := rec.AttrValueExact(capture.Message(tt.terminalMsg), "trigger"); !ok || got != tt.trigger {
				t.Errorf("terminal record trigger = (%q, %v), want (%q, true)", got, ok, tt.trigger)
			}
			durationAttr, ok := rec.Attr(capture.Message(tt.terminalMsg), "duration_ms")
			if !ok || durationAttr.Kind() != slog.KindInt64 {
				t.Errorf("terminal record duration_ms = (%v, %v), want an int64 attribute", durationAttr, ok)
			}
		})
	}
}

// reposAttr reads a repo-scope attribute back as a string slice.
func reposAttr(t *testing.T, value slog.Value) []string {
	t.Helper()
	repos, ok := value.Any().([]string)
	if !ok {
		t.Fatalf("repos attribute is %T, want []string", value.Any())
	}
	return repos
}

// TestRunRenovateOnce_StartFailureIsARunFailureNotAPanic pins the launch
// failure mode: when the child cannot even be started (a missing entrypoint
// binary -- e.g. a base-image relocation that slipped past the Dockerfile's
// build-time assert), runRenovateOnce reports runStartFailed
// and logs the failure at ERROR, so the executor flips the health marker
// unhealthy instead of reporting a clean run. Serial: swaps slog.Default.
func TestRunRenovateOnce_StartFailureIsARunFailureNotAPanic(t *testing.T) {
	rec := capture.Default(t)

	missing := t.TempDir() + "/no-such-entrypoint"
	runner := func(ctx context.Context, _ string, _ ...string) *scheduler.Command {
		return newTestCommand(ctx, missing)
	}

	got := runRenovateOnce(t.Context(), time.Minute, "test", runPayload{}, runner).outcome

	if got != runStartFailed {
		t.Fatalf("runRenovateOnce().outcome = %v for an unstartable child, want runStartFailed", got)
	}
	if got := rec.CountLevel(slog.LevelError, "renovate run failed"); got != 1 {
		t.Errorf("ERROR records matching the run-failure line = %d, want 1; captured: %v", got, rec.Messages())
	}
}

// TestWithChildOverrides pins the override's POSITION at the slice level:
// every forwarded entry survives in order and the override is appended
// last, which is what makes os/exec's duplicate-key dedup (last value wins)
// deliver exactly one entry per key to the child. A regression that appended
// the override anywhere but last, or dropped a forwarded entry, goes red here.
func TestWithChildOverrides(t *testing.T) {
	t.Parallel()
	const (
		setsidOverride = "DUMB_INIT_SETSID=0"
		exitCodes      = "RENOVATE_EXIT_CODE_FOR_ERRORS=true"
	)
	tests := []struct {
		name string
		env  []string
		want []string
	}{
		{
			name: "appends the default and the override to a forwarded env without either",
			env:  []string{"PATH=/usr/bin", "RENOVATE_X=y"},
			want: []string{"PATH=/usr/bin", "RENOVATE_X=y", exitCodes, setsidOverride},
		},
		{
			name: "a pre-existing setsid entry is outranked by the appended override",
			env:  []string{"DUMB_INIT_SETSID=1", "PATH=/usr/bin"},
			want: []string{"DUMB_INIT_SETSID=1", "PATH=/usr/bin", exitCodes, setsidOverride},
		},
		{
			name: "empty non-nil env still gets the default and the override",
			env:  []string{},
			want: []string{exitCodes, setsidOverride},
		},
		{
			name: "an explicit false keeps Renovate's exit-0 behaviour",
			env:  []string{"RENOVATE_EXIT_CODE_FOR_ERRORS=false"},
			want: []string{"RENOVATE_EXIT_CODE_FOR_ERRORS=false", setsidOverride},
		},
		{
			name: "an explicit empty value counts as set",
			env:  []string{"RENOVATE_EXIT_CODE_FOR_ERRORS="},
			want: []string{"RENOVATE_EXIT_CODE_FOR_ERRORS=", setsidOverride},
		},
		{
			name: "a longer name sharing the prefix does not count as set",
			env:  []string{"RENOVATE_EXIT_CODE_FOR_ERRORS_X=false"},
			want: []string{"RENOVATE_EXIT_CODE_FOR_ERRORS_X=false", exitCodes, setsidOverride},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := withChildOverrides(tt.env); !slices.Equal(got, tt.want) {
				t.Errorf("withChildOverrides(%v) = %v, want %v (os/exec keeps the LAST value for a duplicate key, so the override must be appended last)", tt.env, got, tt.want)
			}
		})
	}
}

// TestWithChildOverrides_LeavesTheCallersSliceAlone pins the copy: env is the
// job payload's own slice, so appending the override must not write into the
// caller's backing array. The fixture gives the input spare capacity and
// watches the spare cells, which are the only place a bare append could land.
func TestWithChildOverrides_LeavesTheCallersSliceAlone(t *testing.T) {
	t.Parallel()
	env := append(make([]string, 0, 4), "PATH=/usr/bin", "RENOVATE_X=y")
	backing := env[:cap(env)]
	before := slices.Clone(backing)

	got := withChildOverrides(env)

	if !slices.Equal(backing, before) {
		t.Errorf("withChildOverrides() wrote into the caller's backing array: %q, want %q", backing, before)
	}
	if len(got) != len(env)+2 {
		t.Errorf("withChildOverrides() = %v, want the %d forwarded entries plus the default and the override", got, len(env))
	}
}

// TestRunRenovateOnce_ChildGetsExitCodesForErrors pins the default at the child:
// a ticker run and a forwarded env both reach Renovate with exitCodeForErrors on,
// and a value the operator set, here in the daemon's own environ, is kept.
func TestRunRenovateOnce_ChildGetsExitCodesForErrors(t *testing.T) {
	tests := []struct {
		name   string
		daemon string
		env    []string
		want   string
	}{
		{"ticker run", "", nil, "true"},
		{"forwarded env without the variable", "", []string{"PATH=" + os.Getenv("PATH")}, "true"},
		{"operator's false in the daemon environ", "false", nil, "false"},
		{"operator's false in a forwarded env", "", []string{"RENOVATE_EXIT_CODE_FOR_ERRORS=false", "PATH=" + os.Getenv("PATH")}, "false"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Setenv first so the original value comes back after the test.
			t.Setenv("RENOVATE_EXIT_CODE_FOR_ERRORS", tt.daemon)
			if tt.daemon == "" {
				if err := os.Unsetenv("RENOVATE_EXIT_CODE_FOR_ERRORS"); err != nil {
					t.Fatal(err)
				}
			}
			runner := shellAssertRunner(`[ "$RENOVATE_EXIT_CODE_FOR_ERRORS" = "` + tt.want + `" ]`)
			if got := runRenovateOnce(t.Context(), time.Minute, "test", runPayload{Env: tt.env}, runner).outcome; got != runComplete {
				t.Errorf("runRenovateOnce().outcome = %v, want runComplete: child did not see RENOVATE_EXIT_CODE_FOR_ERRORS=%s (env=%v)", got, tt.want, tt.env)
			}
		})
	}
}

// TestRunRenovateOnce_SurvivingGroupReportsContainment pins the run whose
// process group outlives its stop, whatever Renovate's exit: the run reports
// runContained with Wait's error, so daemon.execute halts admission and stops
// the daemon, and a clean exit writes no "renovate run complete" record, which
// the image smoke test reads as success. A timed-out run never releases its
// leader, so the deadline ends it. Serial: swaps slog.Default.
func TestRunRenovateOnce_SurvivingGroupReportsContainment(t *testing.T) {
	tests := []struct {
		name     string
		code     int
		timeout  time.Duration
		wantExit int
		complete int
		failed   int
		timedOut int
	}{
		{name: "clean exit", code: 0, timeout: time.Minute, wantExit: 0},
		{name: "non-zero exit", code: 1, timeout: time.Minute, wantExit: 1, failed: 1},
		{name: "timed out", code: 0, timeout: 2 * time.Second, wantExit: -1, timedOut: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := capture.Default(t)
			runner, leaderPid, release := heldLeaderRunner(t, tt.code)

			resultCh := make(chan runResult, 1)
			go func() {
				resultCh <- runRenovateOnce(t.Context(), tt.timeout, "test", runPayload{}, runner)
			}()
			joinZombie(t, leaderPid())
			if tt.timedOut == 0 {
				release()
			}

			got := <-resultCh
			if got.outcome != runContained {
				t.Errorf("runRenovateOnce().outcome = %v, want runContained: a run whose group outlives its stop must raise the containment signal", got.outcome)
			}
			if !errors.Is(got.err, scheduler.ErrGroupSurvived) {
				t.Errorf("runRenovateOnce().err = %v, want it to match scheduler.ErrGroupSurvived, which the daemon stops with", got.err)
			}
			if got.exitCode != tt.wantExit {
				t.Errorf("runRenovateOnce().exitCode = %d, want %d", got.exitCode, tt.wantExit)
			}
			if n := rec.CountLevel(slog.LevelInfo, "renovate run complete"); n != tt.complete {
				t.Errorf("INFO records matching %q = %d, want %d; captured: %v", "renovate run complete", n, tt.complete, rec.Messages())
			}
			if n := rec.CountLevel(slog.LevelError, "renovate run failed"); n != tt.failed {
				t.Errorf("ERROR records matching %q = %d, want %d; captured: %v", "renovate run failed", n, tt.failed, rec.Messages())
			}
			if n := rec.CountLevel(slog.LevelError, "renovate run timed out"); n != tt.timedOut {
				t.Errorf("ERROR records matching %q = %d, want %d; captured: %v", "renovate run timed out", n, tt.timedOut, rec.Messages())
			}
		})
	}
}

// TestAbortDiagnosis pins which exit statuses earn a named cause. A V8 heap
// exhaustion reaches the daemon as 128+SIGABRT through Renovate's shell
// entrypoint, and the bare status points away from the cause because node
// sizes its heap from the container limit and dies well below it, leaving the
// cgroup's OOM counters at zero.
func TestAbortDiagnosis(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		command []string
		want    bool
	}{
		{name: "shell reports an aborted child", command: []string{"sh", "-c", "exit 134"}, want: true},
		{name: "ordinary non-zero exit", command: []string{"false"}, want: false},
		{name: "exit code adjacent to abort", command: []string{"sh", "-c", "exit 133"}, want: false},
		{name: "clean exit", command: []string{"true"}, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			runErr := newTestCommand(t.Context(), tt.command[0], tt.command[1:]...).Run()
			diag, got := abortDiagnosis(runErr)
			if got != tt.want {
				t.Fatalf("abortDiagnosis(%v) ok = %v, want %v (run error %v)", tt.command, got, tt.want, runErr)
			}
			if !tt.want {
				return
			}
			if diag.cause == "" || diag.fix == "" {
				t.Errorf("abortDiagnosis(%v) = %+v, want both a cause and a fix", tt.command, diag)
			}
		})
	}
}

// TestAbortDiagnosis_IgnoresANonExitError keeps a start failure out of the
// population: it carries no wait status, so claiming a heap exhaustion would
// send the operator after the wrong thing.
func TestAbortDiagnosis_IgnoresANonExitError(t *testing.T) {
	t.Parallel()

	if _, ok := abortDiagnosis(errors.New("fork/exec: no such file or directory")); ok {
		t.Error("abortDiagnosis(non-ExitError) ok = true, want false")
	}
}

// TestRunRenovateOnce_AbortedRunNamesTheHeapCause pins the operator-facing
// half: the message string stays exactly "renovate run failed", which the image
// smoke test reads, and the diagnosis rides as attributes. Serial: swaps slog.Default.
func TestRunRenovateOnce_AbortedRunNamesTheHeapCause(t *testing.T) {
	rec := capture.Default(t)
	runner := func(ctx context.Context, _ string, _ ...string) *scheduler.Command {
		return newTestCommand(ctx, "sh", "-c", "exit 134")
	}

	got := runRenovateOnce(t.Context(), time.Minute, "external", runPayload{}, runner).outcome

	if got != runFailed {
		t.Fatalf("runRenovateOnce().outcome = %v, want runFailed", got)
	}
	if got := rec.CountLevel(slog.LevelError, "renovate run failed"); got != 1 {
		t.Fatalf("ERROR records matching %q = %d, want 1; captured: %v",
			"renovate run failed", got, rec.Messages())
	}
	if !rec.AttrContains("renovate run failed", "likely_cause", "heap") {
		value, ok := rec.Attr("renovate run failed", "likely_cause")
		t.Errorf("failure record likely_cause = (%v, %v), want a value naming the heap", value, ok)
	}
	if !rec.AttrContains("renovate run failed", "fix", "mem_limit") {
		value, ok := rec.Attr("renovate run failed", "fix")
		t.Errorf("failure record fix = (%v, %v), want a value naming mem_limit", value, ok)
	}
}

// TestRepositoryErrorDiagnosis covers exitCodeForErrors' codes 3 to 8 and
// keeps Renovate's plain failure (1), its config parse error (2) and an abort
// out of that population.
func TestRepositoryErrorDiagnosis(t *testing.T) {
	t.Parallel()

	for code := range 10 {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			t.Parallel()
			runErr := newTestCommand(t.Context(), "sh", "-c", "exit "+strconv.Itoa(code)).Run()
			diag, got := repositoryErrorDiagnosis(runErr)
			if want := code >= 3 && code <= 8; got != want {
				t.Fatalf("repositoryErrorDiagnosis(exit %d) ok = %v, want %v", code, got, want)
			}
			if got && (diag.cause == "" || !strings.Contains(diag.fix, "Repository finished")) {
				t.Errorf("repositoryErrorDiagnosis(exit %d) = %+v, want a cause and a fix naming 'Repository finished'", code, diag)
			}
		})
	}
	if _, ok := repositoryErrorDiagnosis(errors.New("fork/exec: no such file or directory")); ok {
		t.Error("repositoryErrorDiagnosis(non-ExitError) ok = true, want false")
	}
}

// TestRunRenovateOnce_RefusedCloneIsARepositoryError pins how a refused clone,
// which exitCodeForErrors turns into exit 7, reaches the executor: as a
// repository error carrying Renovate's error, with no failure line written,
// because only the executor knows whether the run is still tolerated.
// Serial: swaps slog.Default.
func TestRunRenovateOnce_RefusedCloneIsARepositoryError(t *testing.T) {
	rec := capture.Default(t)
	runner := func(ctx context.Context, _ string, _ ...string) *scheduler.Command {
		return newTestCommand(ctx, "sh", "-c", "exit 7")
	}

	got := runRenovateOnce(t.Context(), time.Minute, "external", runPayload{}, runner)

	if got.outcome != runRepositoryError || got.exitCode != 7 {
		t.Fatalf("runRenovateOnce() = %+v, want runRepositoryError with exit code 7", got)
	}
	if diag, ok := repositoryErrorDiagnosis(got.err); !ok || !strings.Contains(diag.cause, "external host error") {
		t.Errorf("result error %v diagnoses as (%+v, %v), want the external host error", got.err, diag, ok)
	}
	if n := rec.CountLevel(slog.LevelWarn, ""); n != 0 {
		t.Errorf("WARN records = %d, want 0; captured: %v", n, rec.Messages())
	}
	if n := rec.CountLevel(slog.LevelError, ""); n != 0 {
		t.Errorf("ERROR records = %d, want 0 for a repository error; captured: %v", n, rec.Messages())
	}
}

// TestRunRenovateOnce_OrdinaryFailureCarriesNoDiagnosis stops the attributes
// becoming decoration on every failure, which would make them worthless as a
// signal.
func TestRunRenovateOnce_OrdinaryFailureCarriesNoDiagnosis(t *testing.T) {
	rec := capture.Default(t)
	runner := func(ctx context.Context, _ string, _ ...string) *scheduler.Command {
		return newTestCommand(ctx, "false")
	}

	got := runRenovateOnce(t.Context(), time.Minute, "external", runPayload{}, runner).outcome

	if got != runFailed {
		t.Fatalf("runRenovateOnce().outcome = %v, want runFailed", got)
	}
	if got := rec.CountLevel(slog.LevelError, "renovate run failed"); got != 1 {
		t.Fatalf("ERROR records matching %q = %d, want 1; captured: %v",
			"renovate run failed", got, rec.Messages())
	}
	if value, ok := rec.Attr("renovate run failed", "likely_cause"); ok {
		t.Errorf("failure record carries likely_cause = %v, want the attribute absent", value)
	}
	if value, ok := rec.Attr("renovate run failed", "fix"); ok {
		t.Errorf("failure record carries fix = %v, want the attribute absent", value)
	}
}
