package main

import (
	"bufio"
	"cmp"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type runOutcome int

const (
	runComplete runOutcome = iota
	// Renovate's own output carries the cause of a non-zero exit.
	runFailed
	runStartFailed
	runTimedOut
	// A process of the run's UID may still be alive.
	runContained
	// A repository ended in an error state (Renovate's exit 3 to 8) and Renovate
	// went on with the others; the executor decides whether the run fails.
	runRepositoryError
)

// workerGrace is how long drs waits, after Renovate's exit or the run's
// deadline, for the worker's done and its exit: past stopGrace and the reap.
// A variable so a test can shorten it.
var workerGrace = 30 * time.Second

// errNotProvenGone is a run that leaves drs unable to prove that no process
// of its UID is alive: the daemon halts on it.
var errNotProvenGone = errors.New("the run's processes are not proven gone")

// runResult is one Renovate run: its outcome, Renovate's exit code (-1 when
// the process did not start or a signal ended it), for a repository error
// the error and duration the executor's failure line carries, and for a
// complete run the file it named for drs (launch.report), the discovery
// run's list. A contained run's err matches errNotProvenGone.
type runResult struct {
	err      error
	report   []byte
	outcome  runOutcome
	exitCode int
	duration time.Duration
}

// runCommand is the command a run starts Renovate with, as l says; a
// variable of the daemon so a test can run its own.
type runCommand func(l *launch) []string

// renovateCommand starts Renovate through the image entrypoint.
func renovateCommand(l *launch) []string {
	return slices.Concat([]string{renovateEntrypoint}, l.args)
}

// runRenovateOnce runs command(l) through the worker subcommand as l's
// worker (superviseWorker) for at most timeout.
func runRenovateOnce(ctx context.Context, timeout time.Duration, trig string, l *launch, command runCommand) runResult {
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	start := time.Now()
	slog.Info("renovate run starting", "trigger", trig, "repos", l.repos, "timeout", timeout)

	out := newWorkerOutput(runCtx, l.needles...)
	end := superviseWorker(runCtx, l, command(l), out)
	out.flush()
	durationMs := time.Since(start).Milliseconds()
	switch {
	case end.err != nil:
		return runResult{err: end.err, outcome: runContained, exitCode: noExitCode}
	case end.lost != nil:
		logRunFailure(trig, durationMs, end.lost, noExitCode)
		return runResult{err: end.lost, outcome: runFailed, exitCode: noExitCode}
	case end.exit == nil:
		logRunFailure(trig, durationMs, end.startErr, noExitCode)
		return runResult{outcome: runStartFailed, exitCode: noExitCode}
	case end.timedOut:
		slog.Error("renovate run timed out",
			"trigger", trig, "duration_ms", durationMs, "timeout", timeout)
		return runResult{err: end.exit, outcome: runTimedOut, exitCode: end.exit.code}
	case end.exit.code == 0:
		slog.Info("renovate run complete", "trigger", trig, "duration_ms", durationMs)
		return runResult{outcome: runComplete, report: end.report, duration: time.Since(start)}
	}
	outcome := runFailed
	if logRunFailure(trig, durationMs, end.exit, end.exit.code) {
		outcome = runRepositoryError
	}
	return runResult{err: end.exit, outcome: outcome, exitCode: end.exit.code, duration: time.Since(start)}
}

// exitError is how Renovate's process ended, as its worker saw it: its
// exit code, or -1 and the signal that ended it.
type exitError struct {
	code   int
	signal syscall.Signal
}

func (e *exitError) Error() string {
	if e.signal != 0 {
		return "signal: " + e.signal.String()
	}
	return "exit status " + strconv.Itoa(e.code)
}

// parseExit reads exitText back.
func parseExit(text string) (*exitError, error) {
	kind, number, _ := strings.Cut(text, " ")
	n, err := strconv.Atoi(number)
	switch {
	case err != nil || n < 0:
	case kind == "exit":
		return &exitError{code: n}, nil
	case kind == "signal" && n > 0:
		return &exitError{code: noExitCode, signal: syscall.Signal(n)}, nil
	}
	return nil, fmt.Errorf("the worker reported an exit drs cannot read: %q", text)
}

// workerEnd is how a run's worker ended: Renovate's exit and the report
// file it sent, or startErr when Renovate never started; whether the
// deadline came first; and err when drs cannot prove that no process of the
// worker's UID is alive.
type workerEnd struct {
	exit     *exitError
	startErr error
	lost     error // the worker ended without done, and what the run left is gone
	err      error
	report   []byte
	timedOut bool
}

// superviseWorker starts the worker subcommand as l's worker, hands it argv,
// l's environment and drs's working folder, and records Renovate's output in
// out until the worker reports done. ctx's end stops the run (asWorker's
// stop line). The worker must report done and exit 0 within workerGrace of
// Renovate's exit or of ctx's end. A worker that does not, which the run can
// cause by killing it, is lost, and drs ends what is left itself (endLost). No
// process of the UID may then be left (lingeringProcess); else the end's err
// says why.
func superviseWorker(ctx context.Context, l *launch, argv []string, out io.Writer) workerEnd {
	dir, err := os.Getwd()
	if err != nil {
		return workerEnd{startErr: err}
	}
	spec, err := json.Marshal(workerSpec{Argv: argv, Env: l.env, Dir: dir, Report: l.report})
	if err != nil {
		return workerEnd{startErr: err}
	}
	cmd, stop, err := asWorker(ctx, l.cred.Uid, l.cred.Gid, "worker")
	if err != nil {
		return workerEnd{startErr: err}
	}
	report, pw, err := os.Pipe()
	if err != nil {
		return workerEnd{startErr: err}
	}
	defer func() { _ = report.Close() }()
	cmd.ExtraFiles, cmd.Stderr = []*os.File{pw}, os.Stderr
	err = cmd.Start()
	_ = pw.Close()
	if err != nil {
		return workerEnd{startErr: err}
	}
	go func() { _, _ = stop.Write(spec) }()

	got, err := awaitWorker(ctx, cmd, report, out)
	switch {
	case err != nil:
	case got.err != nil:
		err = got.err
	case !got.done || !cmd.ProcessState.Success():
		err = fmt.Errorf("the worker ended without done (%s)", cmd.ProcessState)
	}
	if err != nil {
		if endErr := endLost(l.cred.Uid); endErr != nil {
			return workerEnd{err: fmt.Errorf("%w: %w, after %w", errNotProvenGone, endErr, err)}
		}
		return workerEnd{lost: fmt.Errorf("the run's worker was lost, and drs ended what was left: %w", err)}
	}
	if pid, err := lingeringProcess(l.cred.Uid); err != nil || pid != 0 {
		return workerEnd{err: fmt.Errorf("%w: process %d of UID %d is alive (%v)", errNotProvenGone, pid, l.cred.Uid, err)}
	}
	if got.exit == nil {
		return workerEnd{startErr: errors.New("the worker did not start renovate; its own line says why")}
	}
	return workerEnd{exit: got.exit, report: got.report, timedOut: got.timedOut}
}

// sweepTry bounds one sweep: its kill and scratchTime.
const sweepTry = scratchTime + 5*time.Second

// endLost ends every process of uid (sweepUID), again for workerGrace at
// most, since what a sweep ends can have started others meanwhile. It returns
// nil once a sweep went through and /proc shows none.
func endLost(uid uint32) error {
	deadline := time.Now().Add(workerGrace)
	for {
		err := sweep(uid)
		pid, findErr := lingeringProcess(uid)
		switch {
		case err == nil && findErr == nil && pid == 0:
			return nil
		case time.Now().After(deadline):
			return fmt.Errorf("process %d of UID %d is alive (%w)", pid, uid, cmp.Or(err, findErr, context.DeadlineExceeded))
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// sweep runs sweepUID for uid and waits sweepTry for it at most. drs holds no
// CAP_KILL, so it could not end one that hangs. It starts with the run's own
// group, so a link the run left leads its emptying to nothing root's group
// opens.
func sweep(uid uint32) error {
	cmd := exec.Command("/proc/self/exe", "sweep", strconv.FormatUint(uint64(uid), 10)) //nolint:gosec,noctx // drs itself with a number of its own; sweepTry bounds the wait
	cmd.Dir, cmd.Env, cmd.Stderr = "/", workerEnv, os.Stderr
	if os.Geteuid() == 0 {
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 0, Gid: uid, Groups: []uint32{}}}
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return err
	case <-time.After(sweepTry):
		return context.DeadlineExceeded
	}
}

// awaitWorker reads the worker's report into out until it ends and the
// worker exits, and fails once workerGrace has passed since Renovate's exit
// or ctx's end without both.
func awaitWorker(ctx context.Context, cmd *exec.Cmd, report *os.File, out io.Writer) (workerFrames, error) {
	exited := make(chan struct{}, 1)
	frames := make(chan workerFrames, 1)
	go func() { frames <- readFrames(ctx, report, out, exited) }()
	waited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(waited)
	}()
	deadline := ctx.Done()
	var grace <-chan time.Time
	var got workerFrames
	for !got.read || waited != nil {
		select {
		case <-exited:
			grace = graceFrom(grace)
		case <-deadline:
			deadline, grace = nil, graceFrom(grace)
		case got = <-frames:
		case <-waited:
			waited = nil
		case <-grace:
			// The reader writes to out until it stops; out is flushed next.
			_ = report.Close()
			if !got.read {
				<-frames
			}
			return workerFrames{}, fmt.Errorf("the worker did not end within %s of the run", workerGrace)
		}
	}
	return got, nil
}

// graceFrom is grace, or a new workerGrace timer when there is none yet.
func graceFrom(grace <-chan time.Time) <-chan time.Time {
	if grace == nil {
		return time.After(workerGrace)
	}
	return grace
}

// workerFrames is what a worker reported: Renovate's exit, whether ctx had
// ended before it, the report file and done; err for a frame that breaks the
// worker's framing.
type workerFrames struct {
	exit     *exitError
	err      error
	report   []byte
	read     bool
	done     bool
	timedOut bool
}

// readFrames reads the worker's report until it ends, writing Renovate's
// output to out and signalling exited on the exit frame. A frame after
// done, a second exit, a report file before the exit or past reportMax, an
// unknown kind or a frame over framePart is an error: only the worker
// writes the pipe.
func readFrames(ctx context.Context, r io.Reader, out io.Writer, exited chan<- struct{}) workerFrames {
	got := workerFrames{read: true}
	br := bufio.NewReaderSize(r, framePart+frameHeader)
	payload := make([]byte, framePart)
	for {
		kind, p, err := readFrame(br, payload)
		switch {
		case errors.Is(err, io.EOF):
			return got
		case err != nil:
			got.err = err
		case got.done:
			got.err = errors.New("the worker's report runs past done")
		default:
			got.err = got.take(ctx, kind, p, out, exited)
		}
		if got.err != nil {
			return got
		}
	}
}

// readFrame reads one frame into payload; io.EOF at a frame's start is the
// report's end.
func readFrame(r io.Reader, payload []byte) (kind byte, p []byte, err error) {
	var h [frameHeader]byte
	if _, err = io.ReadFull(r, h[:]); err != nil {
		if errors.Is(err, io.EOF) {
			return 0, nil, err
		}
		return 0, nil, fmt.Errorf("read the worker's report: %w", err)
	}
	n := binary.BigEndian.Uint32(h[1:])
	if n > framePart {
		return 0, nil, errors.New("the worker's report holds a frame over its size")
	}
	if _, err = io.ReadFull(r, payload[:n]); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return 0, nil, fmt.Errorf("read the worker's report: %w", err)
	}
	return h[0], payload[:n], nil
}

// take applies one frame of kind to got.
func (got *workerFrames) take(ctx context.Context, kind byte, p []byte, out io.Writer, exited chan<- struct{}) error {
	switch kind {
	case frameOutput:
		_, _ = out.Write(p)
	case frameExited:
		if got.exit != nil {
			return errors.New("the worker reported two exits")
		}
		exit, err := parseExit(string(p))
		if err != nil {
			return err
		}
		got.exit, got.timedOut = exit, ctx.Err() != nil
		exited <- struct{}{}
	case frameReport:
		if got.exit == nil || len(got.report)+len(p) > reportMax {
			return errors.New("the worker sent a report file before renovate's exit or past its size")
		}
		got.report = append(got.report, p...)
	case frameDone:
		got.done = len(p) == 0
	default:
		return fmt.Errorf("the worker's report holds a frame of kind %q", kind)
	}
	return nil
}

// lingeringProcess is a process of uid that is not a zombie, 0 when /proc
// shows none: the check, after the worker reported done, that its teardown
// left none. A variable so a test whose worker shares the test's own UID can
// stand in for it.
var lingeringProcess = findLingering

func findLingering(uid uint32) (int, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0, err
	}
	want := strconv.FormatUint(uint64(uid), 10)
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		status, err := os.ReadFile("/proc/" + e.Name() + "/status")
		switch {
		case errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH):
			// It ended since the listing.
		case err != nil:
			return pid, err
		case liveOf(string(status), want):
			return pid, nil
		}
	}
	return 0, nil
}

// liveOf reports whether status, a /proc/<pid>/status, is a process whose
// real, effective or saved UID is uid and that is no zombie. One whose first
// thread has ended reads as a zombie while others run, so the threads count.
func liveOf(status, uid string) bool {
	owned, dead, threads := false, false, "1"
	for line := range strings.Lines(status) {
		key, value, _ := strings.Cut(line, ":")
		fields := strings.Fields(value)
		switch {
		case key == "State" && len(fields) > 0:
			dead = fields[0] == "Z" || fields[0] == "X"
		case key == "Uid" && len(fields) >= 3:
			owned = slices.Contains(fields[:3], uid)
		case key == "Threads" && len(fields) > 0:
			threads = fields[0]
		}
	}
	return owned && (!dead || threads != "0" && threads != "1")
}

// abortExitCode is how node's SIGABRT reaches the daemon: the entrypoint chain
// execs into dumb-init, which reports a signal-killed child as 128+signal.
const abortExitCode = 128 + int(syscall.SIGABRT)

// runDiagnosis carries a named cause for a run failure and its remedy.
type runDiagnosis struct {
	cause string
	fix   string
}

// logRunFailure records a failed run, naming a likely cause when the exit
// status identifies one so the operator reads a remedy instead of a number,
// and reports whether it was a repository error, which it leaves unlogged:
// only the executor knows whether that run is still tolerated, so it writes
// the line (logRepositoryError). The message strings are fixed because the
// image smoke test and the docs' message table read them.
func logRunFailure(trig string, durationMs int64, runErr error, exitCode int) (repositoryError bool) {
	if _, ok := repositoryErrorDiagnosis(exitCode); ok {
		return true
	}
	if diag, ok := abortDiagnosis(exitCode); ok {
		slog.Error("renovate run failed",
			"trigger", trig, "duration_ms", durationMs, "error", runErr,
			"likely_cause", diag.cause, "fix", diag.fix)
		return false
	}
	slog.Error("renovate run failed",
		"trigger", trig, "duration_ms", durationMs, "error", runErr)
	return false
}

// abortDiagnosis names the likely cause of a SIGABRT-shaped run failure. Node
// aborts on a V8 fatal error, and for Renovate that is dominated by heap
// exhaustion. It needs saying because the bare status points away from the
// cause: node sizes its heap from the container memory limit and dies at
// roughly half of it, so the kernel OOM killer never fires and the cgroup's
// own counters stay at zero.
func abortDiagnosis(exitCode int) (runDiagnosis, bool) {
	if exitCode != abortExitCode {
		return runDiagnosis{}, false
	}
	return runDiagnosis{
		cause: "renovate aborted; for node this is usually a JavaScript heap exhaustion",
		fix: "node sizes its heap from the container memory limit, so raise mem_limit; " +
			"on a resident deployment also set RENOVATE_X_SQLITE_PACKAGE_CACHE=true, and with a GitHub App " +
			"list it in RUN_KEEP_ENV, because the file package cache's end-of-run collection grows with the cache. " +
			"See docs/configuration.md, 'Memory and the package cache'",
	}, true
}

// repositoryErrorCauses are the exit codes Renovate's exitCodeForErrors gives a
// run whose repository ended in an error state (workerStart turns it on).
var repositoryErrorCauses = map[int]string{
	3: "a repository ended in a Renovate system error, such as a full disk",
	4: "a repository ended in a platform error, such as a rate limit or credentials the platform rejected",
	5: "a repository ended in a configuration error",
	6: "a repository ended in a temporary error",
	7: "a repository ended in an external host error, a lockfile error or missing credentials, " +
		"such as a platform outage or a clone or push the platform refused",
	8: "a repository ended in an unknown error",
}

func repositoryErrorDiagnosis(exitCode int) (runDiagnosis, bool) {
	cause, ok := repositoryErrorCauses[exitCode]
	if !ok {
		return runDiagnosis{}, false
	}
	return runDiagnosis{
		cause: cause,
		fix: "Renovate's 'Repository finished' line names the repository and its result; " +
			"drs goes on with the other repositories, so their updates still land. " +
			"A run fails only once such errors have lasted 2h; see docs/monitoring.md, 'Repository errors'",
	}, true
}
