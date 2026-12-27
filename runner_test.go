package main

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cplieger/go/slogx/capture"
)

// recordingRunner returns a runCommand that records each run's runLine and
// whose run of a repository exits as bin does, "true" or "false"; a
// discovery run writes its list (discovered). Callers that read the log
// across goroutines rely on the daemon's own ordering (one executor,
// sequential runs).
func recordingRunner(bin string, argsLog *[][]string) runCommand {
	code := map[string]string{"true": "0", "false": "1"}[bin]
	return func(l *launch) []string {
		if argsLog != nil {
			*argsLog = append(*argsLog, runLine(l))
		}
		return []string{"/bin/sh", "-c", discovered(l, "exit "+code)}
	}
}

// testLaunch is l as a run of testOwnWorker, whose folder drs has made under
// a state root its worker can pass through (waitWorkersGone).
func testLaunch(t *testing.T, l launch) *launch {
	t.Helper()
	workerRoot(t)
	w := testOwnWorker()
	waitWorkersGone(t)
	if err := ensureRepoState(t.Context(), w.uid, w.gid, true); err != nil {
		t.Fatal(err)
	}
	l.cred = syscall.Credential{Uid: w.uid, Gid: w.gid, Groups: []uint32{}}
	return &l
}

// TestRenovateCommand: a run starts the image entrypoint with the launch's
// arguments.
func TestRenovateCommand(t *testing.T) {
	l := launch{args: []string{renovateCmd, "--redis-url=", "a/b"}}
	if got, want := renovateCommand(&l), []string{renovateEntrypoint, renovateCmd, "--redis-url=", "a/b"}; !slices.Equal(got, want) {
		t.Errorf("renovateCommand() = %q, want %q", got, want)
	}
}

// TestRunRenovateOnce_RunsTheLaunchAsBuilt: the run starts the command with
// exactly the launch's environment, nothing of the daemon's, in drs's
// working folder, as the launch's worker.
func TestRunRenovateOnce_RunsTheLaunchAsBuilt(t *testing.T) {
	t.Setenv("RENOVATE_DAEMON_ONLY", "daemon")
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	w := testOwnWorker()
	script := `[ "$RENOVATE_TEST_MARKER" = "launched" ] && [ -z "${RENOVATE_DAEMON_ONLY+x}" ] && [ "$PWD" = "$1" ] && [ "$(id -u):$(id -g)" = "$2" ]`
	l := testLaunch(t, launch{env: []string{"RENOVATE_TEST_MARKER=launched", "PATH=" + os.Getenv("PATH")}})
	if res := runRenovateOnce(t.Context(), time.Minute, "test", l, shell(script, dir, strconv.Itoa(int(w.uid))+":"+strconv.Itoa(int(w.gid)))); res.outcome != runComplete {
		t.Errorf("runRenovateOnce().outcome = %v, want runComplete: the run did not see exactly the launch's environment, folder and IDs", res.outcome)
	}
}

// TestRunRenovateOnce_RecordsWorkerOutput pins that Renovate's output reaches
// the log only as data: a line imitating a run finished record, or the
// worker's own done frame, is the line value of a renovate output record,
// with the run's token redacted, and the record's own msg stays drs's.
// Serial: swaps slog.Default.
func TestRunRenovateOnce_RecordsWorkerOutput(t *testing.T) {
	read := logLines(t)
	const forged = `msg="run finished" scope=full result=complete ok=1 token=`
	l := workerStart(testOwnWorker(), logCanary, nil, nil, nil, nil)
	l = *testLaunch(t, l)
	script := `printf '%s%s\n' "$1" "$RENOVATE_TOKEN"; printf 'd\000\000\000\000done 0\n'; printf 'to stderr' >&2`
	if got := runRenovateOnce(t.Context(), time.Minute, "test", &l, shell(script, forged)).outcome; got != runComplete {
		t.Fatalf("runRenovateOnce().outcome = %v, want runComplete", got)
	}
	var lines []string
	for _, line := range read() {
		if rec := parseLogfmt(t, line); rec["msg"] == outputMsg {
			lines = append(lines, rec["line"])
		}
	}
	if want := []string{forged + redacted, "d\x00\x00\x00\x00done 0", "to stderr"}; !slices.Equal(lines, want) {
		t.Errorf("renovate output lines = %q, want %q", lines, want)
	}
	for _, line := range read() {
		if strings.Contains(line, logCanary) {
			t.Errorf("the run's token reached the log: %s", line)
		}
	}
}

// TestRunRenovateOnce_EndsEveryProcessOfTheRun: a double-forked process, one
// in a session of its own and one that holds Renovate's output open are all
// gone when the run returns, and none holds its end back; on a timeout so is
// one that ignores SIGTERM.
func TestRunRenovateOnce_EndsEveryProcessOfTheRun(t *testing.T) {
	dir := passableTempDir(t)
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, script string
		timeout      time.Duration
		outcome      runOutcome
		pids         []string
	}{
		{"leftovers of a clean exit", `(sleep 3600 & echo $! > "$1/a") & setsid sh -c 'echo $$ > "$0/b"; exec sleep 3600' "$1" & sleep 3600 & echo $! > "$1/c"; until [ -s "$1/a" ] && [ -s "$1/b" ]; do sleep 0.05; done; exit 0`, time.Minute, runComplete, []string{"a", "b", "c"}},
		{"a payload that ignores SIGTERM", `trap "" TERM; echo $$ > "$1/a"; sleep 30 & wait; sleep 30`, time.Second, runTimedOut, []string{"a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, f := range []string{"a", "b", "c"} {
				_ = os.Remove(filepath.Join(dir, f))
			}
			start := time.Now()
			if got := runRenovateOnce(t.Context(), tc.timeout, "test", testLaunch(t, launch{}), shell(tc.script, dir)).outcome; got != tc.outcome {
				t.Fatalf("runRenovateOnce().outcome = %v, want %v", got, tc.outcome)
			}
			if took := time.Since(start); took > tc.timeout+stopGrace+10*time.Second {
				t.Errorf("the run took %v: a leftover held its end back", took)
			}
			// Each process a case records writes its PID file, the output
			// pipe's holder (c) included, so a missing file is a failure.
			for _, f := range tc.pids {
				raw, err := os.ReadFile(filepath.Join(dir, f))
				if err != nil {
					t.Fatalf("pid file %s: %v", f, err)
				}
				pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
				if err != nil {
					t.Fatalf("pid file %s = %q: %v", f, raw, err)
				}
				if alive(pid) {
					t.Errorf("process %d (%s) outlived the run", pid, f)
				}
			}
		})
	}
}

// TestRunRenovateOnce_RenovateCannotReadItsWorker: the worker is
// non-dumpable, so Renovate, under the same UID, can read neither its
// environment nor its fds; its own are the control.
func TestRunRenovateOnce_RenovateCannotReadItsWorker(t *testing.T) {
	script := `cat /proc/$$/environ > /dev/null && ls /proc/$$/fd > /dev/null || exit 2
if cat /proc/$PPID/environ > /dev/null 2>&1 || ls /proc/$PPID/fd > /dev/null 2>&1; then exit 1; fi`
	if got := runRenovateOnce(t.Context(), time.Minute, "test", testLaunch(t, launch{}), shell(script)); got.outcome != runComplete {
		t.Errorf("runRenovateOnce() = %+v, want runComplete: exit 1 means Renovate read its worker, 2 that its own control failed", got)
	}
}

// TestRunRenovateOnce_OrphansComeBackToTheWorker: the worker is its run's
// subreaper, so a process whose parent ends is reparented to the worker,
// Renovate's parent, and the worker's reap until ECHILD covers it.
func TestRunRenovateOnce_OrphansComeBackToTheWorker(t *testing.T) {
	dir := passableTempDir(t)
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	script := `( sleep 30 & echo $! > "$1/a" )
i=0; while [ $i -lt 50 ]; do
	[ "$(awk '/^PPid:/ {print $2}' /proc/$(cat "$1/a")/status)" = "$PPID" ] && exit 0
	sleep 0.1; i=$((i+1))
done; exit 1`
	if got := runRenovateOnce(t.Context(), time.Minute, "test", testLaunch(t, launch{}), shell(script, dir)); got.outcome != runComplete {
		t.Errorf("runRenovateOnce() = %+v, want runComplete: the orphan's parent was not the worker", got)
	}
}

// TestRunRenovateOnce_StopsWithSIGTERMFirst: a run past its deadline gets
// SIGTERM before SIGKILL, so git can remove its lock files.
func TestRunRenovateOnce_StopsWithSIGTERMFirst(t *testing.T) {
	dir := passableTempDir(t)
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	script := `trap 'echo term > "$1/t"; exit 0' TERM; while :; do sleep 0.1; done`
	if got := runRenovateOnce(t.Context(), 500*time.Millisecond, "test", testLaunch(t, launch{}), shell(script, dir)).outcome; got != runTimedOut {
		t.Fatalf("runRenovateOnce().outcome = %v, want runTimedOut", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "t")); err != nil {
		t.Errorf("the run's trap did not see SIGTERM: %v", err)
	}
}

// alive reports whether pid is a process that is not a zombie.
func alive(pid int) bool {
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	f := strings.Fields(string(stat[strings.LastIndexByte(string(stat), ')')+1:]))
	return len(f) > 0 && f[0] != "Z" && f[0] != "X"
}

// TestRunRenovateOnce_ContainsWhatItCannotProveGone: a run after whose end a
// process of its UID is still alive, whether its worker reported done or was
// killed, is contained with errNotProvenGone, and writes no "renovate run
// complete" record, which the image smoke test reads as success. Serial:
// swaps slog.Default, workerGrace and lingeringProcess.
func TestRunRenovateOnce_ContainsWhatItCannotProveGone(t *testing.T) {
	for _, tc := range []struct{ name, script string }{
		{"after done", `exit 0`},
		{"after its worker is killed", `kill -9 "$PPID"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			unprovable(t)
			rec := capture.Default(t)
			got := runRenovateOnce(t.Context(), time.Minute, "test", testLaunch(t, launch{}), shell(tc.script))
			if got.outcome != runContained || !errors.Is(got.err, errNotProvenGone) {
				t.Errorf("runRenovateOnce() = %+v, want runContained with errNotProvenGone", got)
			}
			if n := rec.CountLevel(slog.LevelInfo, "renovate run complete"); n != 0 {
				t.Errorf("INFO records matching %q = %d, want 0", "renovate run complete", n)
			}
		})
	}
}

// TestRunRenovateOnce_FailsAloneWhenItsWorkerIsLost: a run that kills its
// worker, or whose worker has not reported done workerGrace after Renovate's
// exit, is a failed run and no more once drs has ended what was left, so one
// repository cannot stop drs. Serial: shortens workerGrace and swaps
// workerEnv.
func TestRunRenovateOnce_FailsAloneWhenItsWorkerIsLost(t *testing.T) {
	for _, tc := range []struct{ name, script, stall, want string }{
		{"killed", `kill -9 "$PPID"`, "", "the worker ended without done"},
		{"stalled", `exit 0`, "3s", "did not end within"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oldGrace, oldEnv := workerGrace, workerEnv
			t.Cleanup(func() { workerGrace, workerEnv = oldGrace, oldEnv })
			l := testLaunch(t, launch{})
			if tc.stall != "" {
				workerGrace = 300 * time.Millisecond
				workerEnv = append(slices.Clip(workerEnv), "DRS_TEST_STALL="+tc.stall)
				// Under the test's own signals nothing ends the stalled worker, as the
				// real sweep would (TestRunRenovateOnce_EndsEveryProcessOfTheUID).
				old := lingeringProcess
				t.Cleanup(func() { lingeringProcess = old })
				lingeringProcess = func(uint32) (int, error) { return 0, nil }
			}
			start := time.Now()
			got := runRenovateOnce(t.Context(), time.Minute, "test", l, shell(tc.script))
			if got.outcome != runFailed || got.exitCode != noExitCode || got.err == nil || !strings.Contains(got.err.Error(), tc.want) {
				t.Errorf("runRenovateOnce() = %+v, want a failed run whose error says %q", got, tc.want)
			}
			if took := time.Since(start); took > 2500*time.Millisecond {
				t.Errorf("the run took %v: drs waited past workerGrace for the worker", took)
			}
		})
	}
}

// TestRunRenovateOnce_ClassifiesTimeoutAndFailureDistinctly pins a timed-out
// run apart from a genuine non-zero exit: its outcome, the exit code the run
// finished record carries, and its ERROR message. The docs' message table
// lists both messages and the image smoke test reads "renovate run failed".
func TestRunRenovateOnce_ClassifiesTimeoutAndFailureDistinctly(t *testing.T) {
	tests := []struct {
		name     string
		script   string
		wantMsg  string
		timeout  time.Duration
		outcome  runOutcome
		exitCode int
	}{
		{
			name: "timeout logs renovate run timed out", script: "exec sleep 5", timeout: 100 * time.Millisecond,
			wantMsg: "renovate run timed out", outcome: runTimedOut, exitCode: noExitCode,
		},
		{
			name: "non-zero exit logs renovate run failed", script: "exit 1", timeout: time.Minute,
			wantMsg: "renovate run failed", outcome: runFailed, exitCode: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := capture.Default(t)
			got := runRenovateOnce(t.Context(), tt.timeout, "test", testLaunch(t, launch{}), shell(tt.script))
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
	if got := runRenovateOnce(t.Context(), timeout, "test", testLaunch(t, launch{}), shell("exec sleep 5")).outcome; got != runTimedOut {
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
	l := testLaunch(t, launch{repos: []string{"owner/repo"}, env: []string{"RENOVATE_TOKEN=" + secret}})
	if got := runRenovateOnce(t.Context(), time.Minute, "external", l, shell("exit 0")).outcome; got != runComplete {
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
		command       runCommand
		terminalMsg   string
		terminalLevel slog.Level
	}{
		{
			name: "clean run", trigger: "startup", repos: []string{"owner/repo"}, timeout: time.Minute,
			command: shell("exit 0"), terminalMsg: "renovate run complete", terminalLevel: slog.LevelInfo,
		},
		{
			name: "timed-out run", trigger: "interval", repos: []string{"owner/slow"}, timeout: 100 * time.Millisecond,
			command: shell("exec sleep 5"), terminalMsg: "renovate run timed out", terminalLevel: slog.LevelError,
		},
		{
			name: "non-zero exit", trigger: "external", repos: []string{"owner/broken"}, timeout: time.Minute,
			command: shell("exit 1"), terminalMsg: "renovate run failed", terminalLevel: slog.LevelError,
		},
		{
			name: "start failure", trigger: "external", repos: []string{"owner/unstartable"}, timeout: time.Minute,
			command:     func(*launch) []string { return []string{"/nonexistent/renovate-entrypoint.sh"} },
			terminalMsg: "renovate run failed", terminalLevel: slog.LevelError,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := capture.Default(t)

			_ = runRenovateOnce(t.Context(), tt.timeout, tt.trigger, testLaunch(t, launch{repos: tt.repos}), tt.command).outcome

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
// failure mode: when Renovate cannot even be started (a missing entrypoint,
// a base-image relocation that slipped past the Dockerfile's build-time
// assert) or its worker cannot, runRenovateOnce reports runStartFailed and
// logs the failure at ERROR, so the executor flips the health marker
// unhealthy instead of reporting a clean run. Serial: swaps slog.Default.
func TestRunRenovateOnce_StartFailureIsARunFailureNotAPanic(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "no-such-entrypoint")
	for name, l := range map[string]func(t *testing.T) *launch{
		"no entrypoint": func(t *testing.T) *launch { return testLaunch(t, launch{}) },
		"no folder for the worker": func(t *testing.T) *launch {
			workerRoot(t)
			w := testOwnWorker()
			return &launch{cred: syscall.Credential{Uid: w.uid, Gid: w.gid, Groups: []uint32{}}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			rec := capture.Default(t)
			l := l(t)
			got := runRenovateOnce(t.Context(), time.Minute, "test", l, func(*launch) []string { return []string{missing} }).outcome
			if got != runStartFailed {
				t.Fatalf("runRenovateOnce().outcome = %v for an unstartable run, want runStartFailed", got)
			}
			if got := rec.CountLevel(slog.LevelError, "renovate run failed"); got != 1 {
				t.Errorf("ERROR records matching the run-failure line = %d, want 1; captured: %v", got, rec.Messages())
			}
		})
	}
}

// TestRunRenovateOnce_SendsTheDiscoveredListWhole: the discovery run's
// list, which the worker sends back over several frames, reaches drs whole
// with the run's exit 0. Serial: swaps slog.Default.
func TestRunRenovateOnce_SendsTheDiscoveredListWhole(t *testing.T) {
	list := `["a/b","` + strings.Repeat("x", framePart) + `"]`
	own := testLaunch(t, launch{})
	l := discoveryStart(testOwnWorker(), "", nil, nil, nil)
	l.cred = own.cred
	script := `printf '%s' "$1" > "$TMPDIR/` + discoveredFile + `"`
	res := runRenovateOnce(t.Context(), time.Minute, "test", &l, func(*launch) []string { return []string{"/bin/sh", "-c", script, "sh", list} })
	if res.outcome != runComplete || string(res.report) != list {
		t.Errorf("runRenovateOnce() = %v with a %d-byte list, want runComplete with the %d-byte list written", res.outcome, len(res.report), len(list))
	}
}

// TestRunRenovateOnce_ARepositoryRunIsCompleteOnExitZero: a run of a
// repository that exits 0 is complete, and drs reads no file of it, whatever
// report Renovate wrote, as in its lookup and extract dry runs, whose report
// gives the repository no status. Serial: swaps slog.Default.
func TestRunRenovateOnce_ARepositoryRunIsCompleteOnExitZero(t *testing.T) {
	for name, report := range map[string]string{
		"a lookup run's report": `{"repositories":{"a/b":{"problems":[],"branches":[],"packageFiles":{"gomod":[]}}}}`,
		"no report":             "",
	} {
		t.Run(name, func(t *testing.T) {
			rec := capture.Default(t)
			own := testLaunch(t, launch{})
			l := workerStart(testOwnWorker(), "", nil, nil, nil, &namedRepos([]string{"a/b"})[0])
			l.cred = own.cred
			script := `[ -z "$1" ] || printf '%s' "$1" > "$TMPDIR/report.json"`
			res := runRenovateOnce(t.Context(), time.Minute, "test", &l, func(*launch) []string { return []string{"/bin/sh", "-c", script, "sh", report} })
			if res.outcome != runComplete || res.report != nil {
				t.Errorf("runRenovateOnce() = %v with %q sent, want runComplete with nothing sent", res.outcome, res.report)
			}
			for _, r := range rec.Records() {
				if r.Level >= slog.LevelError {
					t.Errorf("record %q at %s, want nothing at ERROR", r.Message, r.Level)
				}
			}
		})
	}
}

// TestRunRenovateOnce_SendsNoListWhenRenovateDidNotRun: a list left in run/
// by an earlier run is never sent when the worker could not prepare the
// folder and start Renovate; drs reads a start failure, not a file before
// any exit.
func TestRunRenovateOnce_SendsNoListWhenRenovateDidNotRun(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to give one of the run's folders to another user")
	}
	own := testLaunch(t, launch{})
	w := testOwnWorker()
	l := discoveryStart(w, "", nil, nil, nil)
	l.cred = own.cred
	if err := os.WriteFile(filepath.Join(w.path("run"), discoveredFile), []byte(`["a/b"]`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(w.path("cache"), 200778, 200778); err != nil {
		t.Fatal(err)
	}
	if got := runRenovateOnce(t.Context(), time.Minute, "test", &l, func(*launch) []string { return []string{"/bin/sh", "-c", "exit 0"} }); got.outcome != runStartFailed {
		t.Errorf("runRenovateOnce().outcome = %v (err %v), want runStartFailed", got.outcome, got.err)
	}
}

// TestAbortDiagnosis pins which exit codes earn a named cause. A V8 heap
// exhaustion reaches the daemon as 128+SIGABRT through Renovate's shell
// entrypoint, and the bare status points away from the cause because node
// sizes its heap from the container limit and dies well below it, leaving the
// cgroup's OOM counters at zero; a run that never exited has no code.
func TestAbortDiagnosis(t *testing.T) {
	for code, want := range map[int]bool{134: true, 1: false, 133: false, 0: false, noExitCode: false} {
		diag, got := abortDiagnosis(code)
		if got != want {
			t.Errorf("abortDiagnosis(%d) ok = %v, want %v", code, got, want)
		}
		if got && (diag.cause == "" || diag.fix == "") {
			t.Errorf("abortDiagnosis(%d) = %+v, want both a cause and a fix", code, diag)
		}
	}
}

// TestRunRenovateOnce_AbortedRunNamesTheHeapCause pins the operator-facing
// half: the message string stays exactly "renovate run failed", which the image
// smoke test reads, and the diagnosis rides as attributes. Serial: swaps slog.Default.
func TestRunRenovateOnce_AbortedRunNamesTheHeapCause(t *testing.T) {
	rec := capture.Default(t)
	if got := runRenovateOnce(t.Context(), time.Minute, "external", testLaunch(t, launch{}), shell("exit 134")).outcome; got != runFailed {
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
// keeps Renovate's plain failure (1), its config parse error (2), an abort
// and a run with no exit code out of that population.
func TestRepositoryErrorDiagnosis(t *testing.T) {
	for code := noExitCode; code < 10; code++ {
		diag, got := repositoryErrorDiagnosis(code)
		if want := code >= 3 && code <= 8; got != want {
			t.Errorf("repositoryErrorDiagnosis(%d) ok = %v, want %v", code, got, want)
		}
		if got && (diag.cause == "" || !strings.Contains(diag.fix, "Repository finished")) {
			t.Errorf("repositoryErrorDiagnosis(%d) = %+v, want a cause and a fix naming 'Repository finished'", code, diag)
		}
	}
}

// TestRunRenovateOnce_RefusedCloneIsARepositoryError pins how a refused clone,
// which exitCodeForErrors turns into exit 7, reaches the executor: as a
// repository error carrying Renovate's exit, with no failure line written,
// because only the executor knows whether the run is still tolerated.
// Serial: swaps slog.Default.
func TestRunRenovateOnce_RefusedCloneIsARepositoryError(t *testing.T) {
	rec := capture.Default(t)
	got := runRenovateOnce(t.Context(), time.Minute, "external", testLaunch(t, launch{}), shell("exit 7"))
	if got.outcome != runRepositoryError || got.exitCode != 7 || got.err == nil || got.err.Error() != "exit status 7" {
		t.Fatalf("runRenovateOnce() = %+v, want runRepositoryError with exit code 7 and its exit status", got)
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
	if got := runRenovateOnce(t.Context(), time.Minute, "external", testLaunch(t, launch{}), shell("exit 1")).outcome; got != runFailed {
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
