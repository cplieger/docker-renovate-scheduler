package main

import (
	"context"
	"errors"
	"log/slog"
	"syscall"
	"testing"
	"time"

	"github.com/cplieger/go/scheduler/v3"
	"github.com/cplieger/go/slogx/capture"
)

// TestRunRenovateOnce_DeadlineCrossedWhileStoppingLeftoversKeepsTheExit pins
// that Renovate's own exit decides a run that ended inside its deadline, even
// when stopping what is left of its group runs past the deadline: an unreaped
// member holds the stop open. Serial: swaps slog.Default.
func TestRunRenovateOnce_DeadlineCrossedWhileStoppingLeftoversKeepsTheExit(t *testing.T) {
	tests := []struct {
		name    string
		code    int
		outcome runOutcome
		msg     string
		level   slog.Level
	}{
		{name: "clean exit", code: 0, outcome: runComplete, msg: "renovate run complete", level: slog.LevelInfo},
		{name: "non-zero exit", code: 23, outcome: runFailed, msg: "renovate run failed", level: slog.LevelError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := capture.Default(t)
			const timeout = 2 * time.Second
			leader, leaderPid, release := heldLeaderRunner(t, tt.code)
			deadlineCh := make(chan time.Time, 1)
			runner := func(ctx context.Context, name string, args ...string) *scheduler.Command {
				deadline, _ := ctx.Deadline()
				deadlineCh <- deadline
				return leader(ctx, name, args...)
			}

			resultCh := make(chan runOutcome, 1)
			go func() {
				resultCh <- runRenovateOnce(t.Context(), timeout, "test", runPayload{}, runner).outcome
			}()
			deadline := <-deadlineCh
			if deadline.IsZero() {
				t.Fatal("the runner's context has no deadline, want the run timeout's")
			}
			pid := leaderPid()
			reap := joinZombie(t, pid)
			release()

			// The leader's pid vanishes when runRenovateOnce's Wait reaps it,
			// which is the instant the stop of its leftovers starts.
			waitFor(t, 5*time.Second, func() bool {
				return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
			}, "the run leader was never reaped")
			if late := time.Since(deadline); late >= 0 {
				t.Fatalf("invalid fixture: the leader was reaped %v after the run deadline, so this run really did time out", late)
			}

			// Hold the stop open past the deadline, then reap the zombie so the
			// group is gone and the run reports its own exit.
			time.Sleep(time.Until(deadline) + 200*time.Millisecond)
			reap()

			if got := <-resultCh; got != tt.outcome {
				t.Errorf("runRenovateOnce().outcome = %v, want %v: an exit inside the deadline keeps its result however long the stop runs", got, tt.outcome)
			}
			if n := rec.CountLevel(tt.level, tt.msg); n != 1 {
				t.Errorf("%s records matching %q = %d, want 1; captured: %v", tt.level, tt.msg, n, rec.Messages())
			}
			if n := rec.CountLevel(slog.LevelError, "renovate run timed out"); n != 0 {
				t.Errorf("ERROR records matching %q = %d, want 0: the deadline passing during the stop must not relabel the exit; captured: %v", "renovate run timed out", n, rec.Messages())
			}
		})
	}
}
