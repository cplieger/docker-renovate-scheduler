package main

import (
	"context"
	"errors"
	"io"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cplieger/go/envx/v3"
	"github.com/cplieger/go/filesafe"
	"github.com/cplieger/go/slogx/capture"
)

func TestLoadInterval(t *testing.T) {
	tests := []struct {
		name         string
		env          string
		wantInterval time.Duration
		wantEnabled  bool
	}{
		{"duration", "30m", 30 * time.Minute, true},
		{"hour duration", "1h", time.Hour, true},
		{"sub-second raised to 1s", "500ms", time.Second, true},
		{"off", "off", defaultInterval, false},
		{"off uppercase", "OFF", defaultInterval, false},
		{"disabled", "disabled", defaultInterval, false},
		{"disabled mixed case", "Disabled", defaultInterval, false},
		{"zero", "0", defaultInterval, false},
		{"zero seconds", "0s", defaultInterval, false},
		{"unset defaults to enabled", "", defaultInterval, true},
		{"unparseable falls back enabled", "not-a-duration", defaultInterval, true},
		{"negative duration falls back enabled, not disabled", "-5m", defaultInterval, true},
		{"whitespace trimmed", "  off  ", defaultInterval, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("RUN_INTERVAL", tt.env)
			interval, enabled := loadInterval()
			if enabled != tt.wantEnabled {
				t.Errorf("loadInterval() enabled = %v, want %v", enabled, tt.wantEnabled)
			}
			if interval != tt.wantInterval {
				t.Errorf("loadInterval() interval = %v, want %v", interval, tt.wantInterval)
			}
		})
	}
}

// logCanary is a value no setting accepts, so each setting takes its rejection
// path, and one a log line could not contain by chance.
const logCanary = "drs-canary-5f1e9b7c"

// assertCanaryRedacted fails when any line holds logCanary, or when no WARN
// line names setting, so the assertion cannot pass by the warning vanishing.
func assertCanaryRedacted(t *testing.T, lines []string, setting string) {
	t.Helper()
	named := false
	for _, line := range lines {
		if strings.Contains(line, logCanary) {
			t.Errorf("log line carries the %s value: %s", setting, line)
		}
		if strings.Contains(line, "level=WARN") && strings.Contains(line, setting) {
			named = true
		}
	}
	if !named {
		t.Errorf("no WARN line names %s; lines: %q", setting, lines)
	}
}

func TestLoadInterval_MalformedValueNeverReachesTheLog(t *testing.T) {
	read := logLines(t)
	t.Setenv("RUN_INTERVAL", logCanary)
	interval, enabled := loadInterval()
	if interval != defaultInterval || !enabled {
		t.Errorf("loadInterval() = (%v, %v), want (%v, true)", interval, enabled, defaultInterval)
	}
	lines := read()
	assertCanaryRedacted(t, lines, "RUN_INTERVAL")
	if !strings.Contains(strings.Join(lines, "\n"), `msg="cannot parse interval, using default" name=RUN_INTERVAL`) {
		t.Errorf("missing the fallback warning; lines: %q", lines)
	}
}

func TestLoadRunTimeout(t *testing.T) {
	t.Run("default when unset", func(t *testing.T) {
		t.Setenv("RUN_TIMEOUT", "")
		if got := loadTimeout(envx.K(envRunTimeout), defaultRunTimeout); got != defaultRunTimeout {
			t.Errorf("loadTimeout() = %v, want %v", got, defaultRunTimeout)
		}
	})
	t.Run("parsed value", func(t *testing.T) {
		t.Setenv("RUN_TIMEOUT", "30m")
		if got := loadTimeout(envx.K(envRunTimeout), defaultRunTimeout); got != 30*time.Minute {
			t.Errorf("loadTimeout() = %v, want 30m", got)
		}
	})
	t.Run("default on garbage", func(t *testing.T) {
		t.Setenv("RUN_TIMEOUT", "not-a-duration")
		if got := loadTimeout(envx.K(envRunTimeout), defaultRunTimeout); got != defaultRunTimeout {
			t.Errorf("loadTimeout() = %v, want %v", got, defaultRunTimeout)
		}
	})
	t.Run("default on non-positive", func(t *testing.T) {
		t.Setenv("RUN_TIMEOUT", "-5m")
		if got := loadTimeout(envx.K(envRunTimeout), defaultRunTimeout); got != defaultRunTimeout {
			t.Errorf("loadTimeout() = %v, want %v", got, defaultRunTimeout)
		}
	})
}

// TestLoadRepoTimeout: RUN_REPO_TIMEOUT is taken as it is with a token of the
// operator's own, and in App mode never past what a run's token allows.
func TestLoadRepoTimeout(t *testing.T) {
	for _, tc := range []struct {
		value     string
		app       bool
		want      time.Duration
		cutsShort bool
	}{
		{value: "", app: true, want: 15 * time.Minute},
		{value: "40m", app: true, want: 40 * time.Minute},
		{value: "3h", app: true, want: 50 * time.Minute, cutsShort: true},
		{value: "3h", want: 3 * time.Hour},
		{value: "-1m", want: 15 * time.Minute},
	} {
		t.Run(tc.value+" app "+strconv.FormatBool(tc.app), func(t *testing.T) {
			t.Setenv("RUN_REPO_TIMEOUT", tc.value)
			rec := capture.Default(t)
			if got := loadRepoTimeout(tc.app); got != tc.want {
				t.Errorf("loadRepoTimeout(%t) with %q = %v, want %v", tc.app, tc.value, got, tc.want)
			}
			const cut = "RUN_REPO_TIMEOUT is longer than a run's token lasts, using the longest"
			if n := rec.CountLevel(slog.LevelWarn, cut); (n == 1) != tc.cutsShort {
				t.Errorf("%q lines = %d, want one: %t", cut, n, tc.cutsShort)
			}
		})
	}
}

func TestLoadRunTimeout_MalformedValueNeverReachesTheLog(t *testing.T) {
	read := logLines(t)
	t.Setenv("RUN_TIMEOUT", logCanary)
	if got := loadTimeout(envx.K(envRunTimeout), defaultRunTimeout); got != defaultRunTimeout {
		t.Errorf("loadTimeout() = %v, want %v", got, defaultRunTimeout)
	}
	assertCanaryRedacted(t, read(), "RUN_TIMEOUT")
}

// TestStatePaths pins the layout: the stamps and the repositories' state on
// the state volume, the marker and the socket in the runtime directory, where
// no fault of that volume reaches them.
func TestStatePaths(t *testing.T) {
	if prodStateRoot != "/data/drs" || prodRuntimeRoot != "/run/drs" || prodRepoStateRoot != "/data/state" {
		t.Errorf("roots = %q, %q and %q, want /data/drs, /run/drs and /data/state", prodStateRoot, prodRuntimeRoot, prodRepoStateRoot)
	}
	state := useRoots(t)
	for name, tc := range map[string]struct{ got, want string }{
		"stamp":     {stampPath(), filepath.Join(state, "last-run")},
		"completed": {completedStampPath(), filepath.Join(state, "last-complete")},
		"marker":    {healthMarkerPath(), filepath.Join(runtimeRoot, "healthy")},
		"socket":    {socketPath(), filepath.Join(runtimeRoot, "trigger", "trigger.sock")},
	} {
		if tc.got != tc.want {
			t.Errorf("%s path = %q, want %q", name, tc.got, tc.want)
		}
	}
}

// A stamp a trigger's RENOVATE_BASE_DIR names is never read: the base directory
// is the run's to write.
func TestStampPath_IgnoresRenovateBaseDir(t *testing.T) {
	root := useRoots(t)
	t.Setenv("RENOVATE_BASE_DIR", t.TempDir())
	if got, want := stampPath(), filepath.Join(root, stampName); got != want {
		t.Errorf("stampPath() = %q, want %q", got, want)
	}
}

func TestVerifyStateDir(t *testing.T) {
	t.Run("verifies a writable dir", func(t *testing.T) {
		useRoots(t)
		if err := newFSGate().verify(t.Context()); err != nil {
			t.Fatalf("verify() = %v, want nil", err)
		}
	})
	t.Run("fails when the path is a regular file", func(t *testing.T) {
		useRoots(t)
		file := filepath.Join(t.TempDir(), "not-a-dir")
		if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
			t.Fatalf("setup: %v", err)
		}
		stateRoot = file
		if err := newFSGate().verify(t.Context()); err == nil {
			t.Error("verify() = nil, want error when the state dir is a file")
		}
	})
	t.Run("leaves a missing dir missing", func(t *testing.T) {
		useRoots(t)
		stateRoot = filepath.Join(t.TempDir(), "missing")
		if err := newFSGate().verify(t.Context()); err == nil {
			t.Error("verify() = nil, want error when the state dir is missing")
		}
		if _, err := os.Lstat(stateRoot); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("verify() left %q behind (lstat: %v); only the start creates the state dir", stateRoot, err)
		}
	})
}

func TestFSGatePrepare_CreatesAMissingDirPrivate(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "new")
	if reach, err := newFSGate().prepare(t.Context(), dir); err != nil || reach != nil {
		t.Fatalf("prepare() = reach %v, err %v, want nil, nil", reach, err)
	}
	if reach, err := filesafe.CheckDataDir(dir); err != nil || reach != nil {
		t.Errorf("prepare() made %q, which others can reach or CheckDataDir refuses: reach %v, err %v", dir, reach, err)
	}
}

// TestFSGatePrepare_RefusesADirItCannotWrite pins the start's write probe: a
// private directory drs cannot write, such as one on a read-only root, is
// refused, so the health marker never starts in degraded mode.
func TestFSGatePrepare_RefusesADirItCannotWrite(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory write permissions")
	}
	dir := filepath.Join(t.TempDir(), "ro")
	if err := os.Mkdir(dir, 0o500); err != nil {
		t.Fatalf("setup: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	_, err := newFSGate().prepare(t.Context(), dir)
	if err == nil || !strings.Contains(err.Error(), "not writable") {
		t.Errorf("prepare(a 0500 dir) = %v, want a not writable refusal", err)
	}
}

// TestFSGate_ACallThatNeverReturnsFailsAtTheDeadline pins the bound on a
// filesystem that stops answering: the hung call fails at fsCallBudget, and
// so does the next one, which waits for the slot the hung call still holds.
func TestFSGate_ACallThatNeverReturnsFailsAtTheDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := newFSGate()
		release := make(chan struct{})
		defer close(release)

		start := time.Now()
		err := gate.do(t.Context(), func(context.Context) error { <-release; return nil })
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("do(a call that never returns) = %v, want context.DeadlineExceeded", err)
		}
		if got := time.Since(start); got != fsCallBudget {
			t.Errorf("do(a call that never returns) returned after %v, want %v", got, fsCallBudget)
		}
		err = gate.do(t.Context(), func(context.Context) error { return nil })
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "earlier filesystem call") {
			t.Errorf("do() behind the hung call = %v, want a deadline waiting for the earlier call", err)
		}
	})
}

// TestFSGate_ACallPastItsDeadlineNeverStarts pins the check after the slot is
// taken: with the slot free and the context done, do takes the slot, starts
// no call and says so, never blaming an earlier call that does not exist.
func TestFSGate_ACallPastItsDeadlineNeverStarts(t *testing.T) {
	gate := newFSGate()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var ran atomic.Bool
	for range 64 {
		err := gate.do(ctx, func(context.Context) error { ran.Store(true); return nil })
		if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "not started") {
			t.Fatalf("do(a done context, the slot free) = %v, want context.Canceled and the call not started, never an earlier call blamed", err)
		}
	}
	if ran.Load() {
		t.Error("do ran a call whose context was already done")
	}
	if err := gate.do(t.Context(), func(context.Context) error { return nil }); err != nil {
		t.Errorf("do() after the refused calls = %v, want nil: a refusal must give the slot back", err)
	}
}

func TestFSGate_TimesOutWhileSlotHeld(t *testing.T) {
	useRoots(t)
	gate := newFSGate()
	gate.slot <- struct{}{}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	err := gate.verify(ctx)

	<-gate.slot
	if err == nil {
		t.Fatal("verify() = nil with the slot held and context done, want an error")
	}
	if !strings.Contains(err.Error(), "waiting for an earlier filesystem call") {
		t.Errorf("verify() error = %v, want it to mention the earlier call", err)
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("verify() error = %v, want it to wrap context.Canceled", err)
	}
	if err := gate.verify(t.Context()); err != nil {
		t.Errorf("verify() = %v after the slot was released, want nil", err)
	}
}

func TestFSGate_DerivedDeadlineBoundsSlotWait(t *testing.T) {
	useRoots(t)
	synctest.Test(t, func(t *testing.T) {
		gate := newFSGate()
		gate.slot <- struct{}{}

		err := gate.verify(t.Context())

		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("verify() with a live parent and held slot = %v, want context.DeadlineExceeded", err)
		}
	})
}

func TestLogStateDirError_HintFollowsTheVerdict(t *testing.T) {
	useRoots(t)
	occupied := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(occupied, []byte("x"), 0o600); err != nil {
		t.Fatalf("setup: %v", err)
	}
	tests := []struct {
		name     string
		err      func(*testing.T) error
		wantHint string
		notHint  string
	}{
		{
			name: "the budget expired before any verdict",
			err: func(t *testing.T) error {
				ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
				defer cancel()
				return newFSGate().verify(ctx)
			},
			wantHint: "mounted and responding",
			notHint:  "mount a writable volume",
		},
		{
			name: "the directory refused the write",
			err: func(t *testing.T) error {
				return probeDirWrite(t.Context(), filepath.Join(occupied, "child"))
			},
			wantHint: "mount a writable volume",
			notHint:  "mounted and responding",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := capture.Default(t)
			err := tt.err(t)
			if err == nil {
				t.Fatal("setup: the arm under test returned nil")
			}

			logStateDirError(err)

			hint, ok := rec.AttrValueExact("state directory preflight failed", "hint")
			if !ok {
				t.Fatalf("logStateDirError(%v) logged no hint attribute on the preflight record", err)
			}
			if !strings.Contains(hint, tt.wantHint) {
				t.Errorf("logStateDirError(%v) hint = %q, want it to mention %q", err, hint, tt.wantHint)
			}
			if strings.Contains(hint, tt.notHint) {
				t.Errorf("logStateDirError(%v) hint = %q, must not mention %q", err, hint, tt.notHint)
			}
		})
	}
}

func TestProbeDirWrite(t *testing.T) {
	t.Run("reports not writable when the probe cannot be created", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses directory write permissions")
		}
		dir := t.TempDir()
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatalf("setup: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

		err := probeDirWrite(t.Context(), dir)
		if err == nil {
			t.Fatal("probeDirWrite() = nil, want error when the write probe cannot be created")
		}
		if !strings.Contains(err.Error(), "not writable") {
			t.Errorf("probeDirWrite() error = %v, want it to mention %q", err, "not writable")
		}
	})
	// The library returns an error, rather than a stage outcome, only when it
	// created nothing, so calling that "not writable" would blame a good volume.
	t.Run("a cancelled context reports the probe was not attempted, not a verdict", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		dir := t.TempDir()

		err := probeDirWrite(ctx, dir)
		if err == nil {
			t.Fatal("probeDirWrite() = nil with a cancelled context, want an error")
		}
		if !strings.Contains(err.Error(), "not attempted") {
			t.Errorf("probeDirWrite() error = %v, want it to mention %q", err, "not attempted")
		}
		if strings.Contains(err.Error(), "not writable") {
			t.Errorf("probeDirWrite() error = %v, must not report a writability verdict", err)
		}
		if !errors.Is(err, context.Canceled) {
			t.Errorf("probeDirWrite() error = %v, want it to wrap context.Canceled", err)
		}
	})
	t.Run("reports a leaked probe file as a cleanup failure", func(t *testing.T) {
		cause := errors.New("delete child denied")
		res := filesafe.ProbeResult{
			Name:   ".probe",
			Phase:  filesafe.ProbePhaseRemove,
			Leaked: true,
			Err:    cause,
		}

		err := probeResultError("/data", res)

		if err == nil {
			t.Fatal("probeResultError(remove-stage leak) = nil, want a cleanup error")
		}
		if !strings.Contains(err.Error(), "/data") {
			t.Errorf("probeResultError(remove-stage leak) = %v, want the directory %q", err, "/data")
		}
		if !strings.Contains(err.Error(), ".probe") {
			t.Errorf("probeResultError(remove-stage leak) = %v, want probe name %q", err, ".probe")
		}
		if !strings.Contains(err.Error(), "remove probe file") {
			t.Errorf("probeResultError(remove-stage leak) = %v, want remove stage", err)
		}
		if !errors.Is(err, cause) {
			t.Errorf("probeResultError(remove-stage leak) = %v, want it to wrap the cleanup failure", err)
		}
	})
}

// TestLoadRunTimeout_ZeroIsNonPositiveAndUsesDefault pins the non-positive
// boundary of loadTimeout. A zero RUN_TIMEOUT parses cleanly (err ==
// nil) but is non-positive, so it must fall back to the default rather than
// arm a zero timeout that would cancel every run immediately; the boundary
// must treat zero like a negative, never let it through unchanged.
func TestLoadRunTimeout_ZeroIsNonPositiveAndUsesDefault(t *testing.T) {
	t.Run("bare zero", func(t *testing.T) {
		t.Setenv("RUN_TIMEOUT", "0")

		got := loadTimeout(envx.K(envRunTimeout), defaultRunTimeout)

		if got != defaultRunTimeout {
			t.Errorf("loadTimeout() with RUN_TIMEOUT=0 = %v, want %v (zero is non-positive and must use the default)", got, defaultRunTimeout)
		}
	})
	t.Run("zero seconds", func(t *testing.T) {
		t.Setenv("RUN_TIMEOUT", "0s")

		got := loadTimeout(envx.K(envRunTimeout), defaultRunTimeout)

		if got != defaultRunTimeout {
			t.Errorf("loadTimeout() with RUN_TIMEOUT=0s = %v, want %v (zero is non-positive and must use the default)", got, defaultRunTimeout)
		}
	})
}

func TestSetupLogger_MapsLogLevelEnvToHandlerLevel(t *testing.T) {
	tests := []struct {
		name     string
		env      string
		enabled  slog.Level
		disabled slog.Level
	}{
		{"debug enables debug", "debug", slog.LevelDebug, slog.LevelDebug - 1},
		{"info enables info disables debug", "info", slog.LevelInfo, slog.LevelDebug},
		{"warn enables warn disables info", "warn", slog.LevelWarn, slog.LevelInfo},
		{"error enables error disables warn", "error", slog.LevelError, slog.LevelWarn},
		{"unknown falls back to info", "bogus", slog.LevelInfo, slog.LevelDebug},
		{"empty falls back to info", "", slog.LevelInfo, slog.LevelDebug},
		{"surrounding whitespace trimmed", "  warn  ", slog.LevelWarn, slog.LevelInfo},
	}
	capture.SwapDefault(t, slog.Default())

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("LOG_LEVEL", tt.env)
			setupLogger()
			ctx := t.Context()
			if !slog.Default().Enabled(ctx, tt.enabled) {
				t.Errorf("setupLogger() with LOG_LEVEL=%q: level %v not enabled", tt.env, tt.enabled)
			}
			if slog.Default().Enabled(ctx, tt.disabled) {
				t.Errorf("setupLogger() with LOG_LEVEL=%q: level %v enabled, want disabled", tt.env, tt.disabled)
			}
		})
	}
}

// captureSetupLoggerOutput installs the real handler over a pipe and returns
// what setupLogger wrote there for the given LOG_LEVEL. Not convertible to
// capture.Default: this drives setupLogger itself, so the handler under test
// is the one it installs.
func captureSetupLoggerOutput(t *testing.T, level string) string {
	t.Helper()
	prevLogger, prevWriter, prevFlags := slog.Default(), log.Writer(), log.Flags()
	prevStderr := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe() = %v", err)
	}
	t.Cleanup(func() {
		os.Stderr = prevStderr
		_ = r.Close()
		_ = w.Close()
	})

	t.Setenv("LOG_LEVEL", level)
	// The subtest's SwapDefault cleanup retires setupLogger's logger before w closes.
	t.Run("setupLogger", func(t *testing.T) {
		capture.SwapDefault(t, slog.Default())
		os.Stderr = w
		setupLogger()
		os.Stderr = prevStderr
	})
	if slog.Default() != prevLogger || log.Writer() != prevWriter || log.Flags() != prevFlags {
		t.Fatal("setupLogger's logger outlived its subtest; log and slog still write into the captured pipe")
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close captured stderr = %v", err)
	}
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read captured stderr = %v", err)
	}
	return string(out)
}

func TestSetupLogger_WarnsOnlyForNonEmptyUnrecognizedLevel(t *testing.T) {
	t.Run("unrecognized value names the fallback", func(t *testing.T) {
		logs := captureSetupLoggerOutput(t, "  "+logCanary+"  ")
		if !strings.Contains(logs, `level=WARN msg="unrecognized LOG_LEVEL, using default"`) || !strings.Contains(logs, "default=info") {
			t.Errorf("setupLogger() log = %q, want the malformed-level warning with default=info", logs)
		}
		if strings.Contains(logs, logCanary) {
			t.Errorf("setupLogger() log = %q carries the LOG_LEVEL value", logs)
		}
	})

	t.Run("empty value is a silent recognized default", func(t *testing.T) {
		logs := captureSetupLoggerOutput(t, "")
		if strings.Contains(logs, "unrecognized LOG_LEVEL") {
			t.Errorf("setupLogger() with empty LOG_LEVEL logged %q, want no malformed-level warning", logs)
		}
	})
}
