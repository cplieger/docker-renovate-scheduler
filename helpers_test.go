package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/cplieger/go/filesafe"
	"github.com/cplieger/go/health/v2"
	"github.com/cplieger/go/measure/v3"
	"github.com/cplieger/go/scheduler/v3"
	"github.com/cplieger/go/scheduler/v3/trigger"
	"github.com/cplieger/go/slogx/capture"
)

// prodStateRoot, prodRuntimeRoot and prodRepoStateRoot are the roots the
// binary ships with, read before TestMain points them at temporary
// directories.
var prodStateRoot, prodRuntimeRoot, prodRepoStateRoot = stateRoot, runtimeRoot, repoStateRoot

// prodWorkerEnv is workerEnv as the binary ships it, read before TestMain marks
// the test binary's children.
var prodWorkerEnv = workerEnv

// watchingLine is what a worker under DRS_TEST_HANG prints on its stdout
// once it watches its stop line.
const watchingLine = "watching its stop line"

// TestMain points the three roots at temporary directories and the account
// files at a root-only pair, so no test writes the image's /data or /run/drs
// or depends on the host's accounts. With DRS_TEST_MAIN set it runs main over
// its own arguments, the roots from DRS_TEST_*_ROOT, so drs runs it as a
// worker: DRS_TEST_HANG holds it at its stop line, DRS_TEST_STALL delays its
// signals, and it signals only its own tree unless DRS_TEST_REAL_KILL is set.
// Runs go as testOwnWorker; the lingering check skips the test's own UID.
func TestMain(m *testing.M) {
	if os.Getenv("DRS_TEST_MAIN") != "" {
		stateRoot = os.Getenv("DRS_TEST_STATE_ROOT")
		runtimeRoot = os.Getenv("DRS_TEST_RUNTIME_ROOT")
		repoStateRoot = os.Getenv("DRS_TEST_REPO_STATE_ROOT")
		if os.Getenv("DRS_TEST_HANG") != "" {
			stopLineWatched = func() {
				fmt.Println(watchingLine)
				select {}
			}
		}
		if os.Getenv("DRS_TEST_REAL_KILL") == "" {
			signalWorkerProcesses = signalDescendants
			becomeSweeper = func(int) error { return nil }
		}
		if stall, err := time.ParseDuration(os.Getenv("DRS_TEST_STALL")); err == nil && os.Args[1] != "sweep" {
			signal := signalWorkerProcesses
			signalWorkerProcesses = func(sig syscall.Signal) error {
				time.Sleep(stall)
				return signal(sig)
			}
		}
		main()
		os.Exit(0)
	}
	workerEnv = []string{"DRS_TEST_MAIN=1"}
	lingeringProcess = func(uid uint32) (int, error) {
		if int(uid) == os.Geteuid() {
			return 0, nil
		}
		return findLingering(uid)
	}
	newWorker = func(uint32) worker { return testOwnWorker() }
	// Token mode passes every variable to a run and drs names a GitHub token
	// a run gets, so none of the runner's own may reach a test.
	for _, kv := range os.Environ() {
		if key, value, _ := strings.Cut(kv, "="); githubToken.MatchString(value) || slices.Contains(githubTokenSettings[:], key) {
			_ = os.Unsetenv(key)
		}
	}
	dir, err := os.MkdirTemp("", "drs-state-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	stateRoot = filepath.Join(dir, "drs")
	runtimeRoot = filepath.Join(dir, "run")
	repoStateRoot = filepath.Join(dir, "state")
	passwdPath, groupPath = filepath.Join(dir, "passwd"), filepath.Join(dir, "group")
	for _, path := range []string{passwdPath, groupPath} {
		if err := os.WriteFile(path, []byte("root:x:0:0:root:/root:/bin/bash\n"), 0o600); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// useRoots points stateRoot and runtimeRoot at new private directories of
// t's own, and repoStateRoot at a path beside stateRoot that drs creates, and
// returns the state root. runtimeRoot is short enough for socketPath() to fit
// sun_path. Tests that call it cannot run in parallel.
func useRoots(t *testing.T) string {
	t.Helper()
	oldState, oldRuntime := stateRoot, runtimeRoot
	t.Cleanup(func() { stateRoot, runtimeRoot = oldState, oldRuntime })
	waitWorkersGone(t)
	volume := passableTempDir(t)
	stateRoot = filepath.Join(volume, "drs")
	useRepoStateRoot(t, filepath.Join(volume, "state"))
	runtimeRoot = filepath.Join(shortTempDir(t, len("/run/trigger/trigger.sock")), "run")
	for _, dir := range []string{stateRoot, runtimeRoot} {
		if _, err := filesafe.EnsurePrivateDir(dir); err != nil {
			t.Fatalf("root %s: %v", dir, err)
		}
	}
	return stateRoot
}

// waitWorkersGone makes t's cleanup wait, as root, until no process of
// testOwnWorker's UID is left, so the next test's check for lingering
// processes sees none of this one's. Not as another user: there the worker
// is the test's own UID.
func waitWorkersGone(t *testing.T) {
	t.Helper()
	if os.Geteuid() != 0 {
		return
	}
	uid := testOwnWorker().uid
	t.Cleanup(func() {
		waitFor(t, 10*time.Second, func() bool { pid, err := findLingering(uid); return err == nil && pid == 0 },
			"a process of the test worker's UID outlived its test")
	})
}

// passableTempDir is a new t.TempDir() a worker of another UID can pass
// through, as it can through the real /data; as root, TMPDIR's folders must
// let others pass too (wantPassable).
func passableTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, d := range []string{filepath.Dir(dir), dir} {
		if err := os.Chmod(d, 0o711); err != nil {
			t.Fatal(err)
		}
	}
	if os.Geteuid() == 0 {
		wantPassable(t, dir)
	}
	return dir
}

// useRepoStateRoot points repoStateRoot at root, for drs and for the workers
// it starts, and returns root. Tests that call it cannot run in parallel.
func useRepoStateRoot(t *testing.T, root string) string {
	t.Helper()
	oldRoot, oldEnv := repoStateRoot, workerEnv
	t.Cleanup(func() { repoStateRoot, workerEnv = oldRoot, oldEnv })
	repoStateRoot = root
	workerEnv = append(slices.Clip(oldEnv), "DRS_TEST_REPO_STATE_ROOT="+root)
	return root
}

func newJob(trig string, repos, env []string) *trigger.Job[runPayload] {
	return trigger.NewJob(trig, runPayload{Repos: repos, Env: env})
}

// The executor is deliberately not started; callers control its lifetime.
// Its runs start as testOwnWorker, in a state root drs made.
func newBareDaemon(t *testing.T, runner runCommand) (*daemon, string) {
	t.Helper()
	useRoots(t)
	if err := prepareRepoStateRoot(repoStateRoot); err != nil {
		t.Fatal(err)
	}
	markerPath := healthMarkerPath()
	st := health.NewStatus(health.WithMarker(markerPath))
	stampFile := stampPath()
	uids, err := loadUIDTable(t.Context(), uidTablePath(), uidRange{200000, 200999}, keepState)
	if err != nil {
		t.Fatal(err)
	}
	d := &daemon{
		queue:       trigger.NewQueue[runPayload](queueCapacity),
		status:      st,
		gate:        newFSGate(),
		uids:        uids,
		stamp:       scheduler.NewStamp(stampFile),
		completed:   scheduler.NewStamp(completedStampPath()),
		metrics:     testMetrics(),
		command:     runner,
		runOnce:     runRenovateOnce,
		discovery:   testOwnWorker(),
		now:         time.Now,
		stampPath:   stampFile,
		timeout:     time.Minute,
		repoTimeout: defaultRepoTimeout,
		fatal:       make(chan error, 1),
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

// shortTempDir returns a new directory with room below it for tail more bytes
// of a unix-socket path within sun_path. t.TempDir() embeds the full test
// name, which can overflow the limit and fail bind with EINVAL, so it uses
// TMPDIR when that fits and /tmp when TMPDIR is too deep.
func shortTempDir(t *testing.T, tail int) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "drs-")
	if err != nil {
		t.Fatalf("mktemp: %v", err)
	}
	if len(dir)+tail > maxSunPath {
		_ = os.RemoveAll(dir)
		if dir, err = os.MkdirTemp("/tmp", "drs-"); err != nil {
			t.Fatalf("mktemp: %v", err)
		}
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// testSocketPath returns a unix-socket path short enough for sun_path.
func testSocketPath(t *testing.T) string {
	t.Helper()
	return filepath.Join(shortTempDir(t, len("/s.sock")), "s.sock")
}

// testOwnWorker is the worker a test's runs start as: the test's own UID
// and GID, or as root a UID of the default range, which the test then shares
// with no other process (signalDescendants and lingeringProcess hold that).
func testOwnWorker() worker {
	if os.Geteuid() == 0 {
		return worker{uid: 200001, gid: 200001}
	}
	return worker{uid: uint32(os.Geteuid()), gid: uint32(os.Getegid())}
}

// shell is a runCommand that runs script with /bin/sh, its positional
// parameters args, in place of Renovate's run of a repository; a discovery
// run writes its list and exits 0 (discovered).
func shell(script string, args ...string) runCommand {
	return func(l *launch) []string {
		return slices.Concat([]string{"/bin/sh", "-c", discovered(l, script), "sh"}, args)
	}
}

// discovered is script for a run of a repository, and for a discovery run
// the command that writes its list, testRepo alone, then exits 0.
func discovered(l *launch, script string) string {
	if l.report == discoveredFile {
		return reported(l, "exit 0")
	}
	return script
}

// runLine is l's command line, then its RENOVATE_REPOSITORIES setting when
// it sets one.
func runLine(l *launch) []string {
	line := slices.Clone(l.args)
	if setsKey(l.env, "RENOVATE_REPOSITORIES") {
		line = append(line, "RENOVATE_REPOSITORIES="+lookupEnv(l.env, "RENOVATE_REPOSITORIES"))
	}
	return line
}

// reported is script after the command that writes a discovery run's list,
// testRepo alone, as Renovate writes it; any other run's script is script.
func reported(l *launch, script string) string {
	if l.report == discoveredFile {
		return fmt.Sprintf(`printf '%%s' '["%s"]' > "$TMPDIR/%s"; %s`, testRepo, discoveredFile, script)
	}
	return script
}

// discovering is run answering a discovery run the way Renovate does, with
// its list of testRepo alone.
func discovering(run func(context.Context, time.Duration, string, *launch, runCommand) runResult) func(context.Context, time.Duration, string, *launch, runCommand) runResult {
	return func(ctx context.Context, timeout time.Duration, trig string, l *launch, command runCommand) runResult {
		if l.report == discoveredFile {
			return runResult{outcome: runComplete, report: []byte(`["` + testRepo + `"]`)}
		}
		return run(ctx, timeout, trig, l, command)
	}
}

// signalDescendants signals every process below this one, read from /proc
// until a read finds none left alive when sig is SIGKILL: the stand-in for
// kill(-1) in a worker that may share the test's UID.
func signalDescendants(sig syscall.Signal) error {
	for range 200 {
		pids := descendants(os.Getpid())
		for _, pid := range pids {
			_ = syscall.Kill(pid, sig)
		}
		if sig != syscall.SIGKILL || len(pids) == 0 {
			return nil
		}
		time.Sleep(5 * time.Millisecond)
	}
	return errors.New("descendants still alive after 200 kills")
}

// descendants is every live process whose parent chain, read from
// /proc/<pid>/stat, reaches root.
func descendants(root int) []int {
	parents, live := map[int]int{}, map[int]bool{}
	entries, _ := os.ReadDir("/proc")
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		stat, err := os.ReadFile("/proc/" + e.Name() + "/stat")
		if err != nil {
			continue
		}
		// The command name, in parentheses, may hold spaces: the fields
		// after it are the state, then the parent's PID.
		f := strings.Fields(string(stat[strings.LastIndexByte(string(stat), ')')+1:]))
		if len(f) < 2 {
			continue
		}
		parents[pid], _ = strconv.Atoi(f[1])
		live[pid] = f[0] != "Z" && f[0] != "X"
	}
	var out []int
	for pid := range parents {
		for p := parents[pid]; p > 1; p = parents[p] {
			if p == root {
				if live[pid] {
					out = append(out, pid)
				}
				break
			}
		}
	}
	return out
}

// shellAssertRunner runs script in place of Renovate, exit 0 iff the
// assertion holds, to verify the run's real environment.
func shellAssertRunner(script string) runCommand { return shell(script) }

// gatedRunner returns a runCommand that signals readiness by creating a
// marker file and then blocks until released (exiting 0, so a drained run
// reports its real clean outcome). awaitEntered fails the test if the run
// never starts; release lets it finish its pass. Its folder is passable, so
// a worker of another UID writes the marker.
func gatedRunner(t *testing.T) (runner runCommand, awaitEntered, release func()) {
	t.Helper()
	return gated(t, "")
}

// unprovable leaves a process of every run's UID alive for drs, however it
// looks, within a short workerGrace.
func unprovable(t *testing.T) {
	t.Helper()
	oldGrace, old := workerGrace, lingeringProcess
	t.Cleanup(func() { workerGrace, lingeringProcess = oldGrace, old })
	workerGrace = time.Second
	lingeringProcess = func(uint32) (int, error) { return 4242, nil }
}

// workerKiller is gatedRunner's run, which once released kills its worker,
// its parent, so the run ends with no done from it.
func workerKiller(t *testing.T) (runner runCommand, awaitEntered, release func()) {
	t.Helper()
	return gated(t, `; kill -9 "$PPID"`)
}

// gated is gatedRunner's run with then run after its release.
func gated(t *testing.T, then string) (runner runCommand, awaitEntered, release func()) {
	t.Helper()
	dir := passableTempDir(t)
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	enteredPath := filepath.Join(dir, "entered")
	proceedPath := filepath.Join(dir, "proceed")
	runner = shell(`: > "$1"; until [ -e "$2" ]; do sleep 0.05; done`+then, enteredPath, proceedPath)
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

// gatedRunOnce returns a runOnce seam that answers a discovery run at once
// (discovering) and at the run of a repository signals entry after the
// pass's last shutdown check before a launch (pass.runRepository), a
// boundary gatedRunner's readiness file cannot observe, then blocks until
// released and reports a clean outcome.
func gatedRunOnce(t *testing.T) (runOnce func(context.Context, time.Duration, string, *launch, runCommand) runResult, awaitEntered, release func()) {
	t.Helper()
	entered := make(chan struct{})
	proceed := make(chan struct{})
	runOnce = discovering(func(context.Context, time.Duration, string, *launch, runCommand) runResult {
		close(entered)
		<-proceed
		return runResult{outcome: runComplete}
	})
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

// requireSingle asserts exactly one record at level contains message and
// returns it.
func requireSingle(t *testing.T, rec *capture.Recorder, level slog.Level, message string) slog.Record {
	t.Helper()
	var match slog.Record
	matches := 0
	for _, record := range rec.Records() {
		if record.Level == level && strings.Contains(record.Message, message) {
			match = record
			matches++
		}
	}
	if matches != 1 {
		t.Fatalf("%s records containing %q = %d, want 1; records = %v", level, message, matches, rec.Messages())
	}
	return match
}

// requireRecordAttr asserts the record carries the attribute and returns its
// value.
func requireRecordAttr(t *testing.T, record slog.Record, key string) slog.Value {
	t.Helper()
	var value slog.Value
	found := false
	record.Attrs(func(attr slog.Attr) bool {
		if attr.Key == key {
			value = attr.Value
			found = true
			return false
		}
		return true
	})
	if !found {
		t.Fatalf("warning has no %q attribute", key)
	}
	return value
}

// leakedRecord returns the first captured message or attribute value
// containing forbidden, with the attribute key or "message" as key.
func leakedRecord(rec *capture.Recorder, forbidden string) (key, value string, found bool) {
	for _, record := range rec.Records() {
		if strings.Contains(record.Message, forbidden) {
			return "message", record.Message, true
		}
		record.Attrs(func(attr slog.Attr) bool {
			if !found && strings.Contains(attr.Value.String(), forbidden) {
				key, value, found = attr.Key, attr.Value.String(), true
			}
			return !found
		})
		if found {
			return key, value, true
		}
	}
	return "", "", false
}
