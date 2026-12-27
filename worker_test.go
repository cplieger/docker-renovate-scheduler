package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// frame is one frame of the worker's report as frameWriter writes it.
func frame(kind byte, payload string) []byte {
	h := make([]byte, frameHeader, frameHeader+len(payload))
	h[0] = kind
	binary.BigEndian.PutUint32(h[1:], uint32(len(payload)))
	return append(h, payload...)
}

// TestReadFrames: output goes to out as written, the exit and done are
// read, and a report the worker could not have written is an error.
func TestReadFrames(t *testing.T) {
	done := frame(frameDone, "")
	for _, tc := range []struct {
		name    string
		report  [][]byte
		exit    *exitError
		out     string
		done    bool
		invalid bool
	}{
		{"a whole run", [][]byte{frame(frameOutput, "a\n"), frame(frameOutput, "b"), frame(frameExited, "exit 7"), done}, &exitError{code: 7}, "a\nb", true, false},
		{"a signal", [][]byte{frame(frameExited, "signal 9"), done}, &exitError{code: noExitCode, signal: syscall.SIGKILL}, "", true, false},
		{"no start", [][]byte{done}, nil, "", true, false},
		{"no done", [][]byte{frame(frameExited, "exit 0")}, &exitError{}, "", false, false},
		{"a frame after done", [][]byte{done, frame(frameOutput, "x")}, nil, "", true, true},
		{"two exits", [][]byte{frame(frameExited, "exit 0"), frame(frameExited, "exit 1")}, &exitError{}, "", false, true},
		{"an unknown kind", [][]byte{frame('z', "")}, nil, "", false, true},
		{"an unreadable exit", [][]byte{frame(frameExited, "exit -1")}, nil, "", false, true},
		{"a frame past its size", [][]byte{binary.BigEndian.AppendUint32([]byte{frameOutput}, framePart+1)}, nil, "", false, true},
		{"a cut frame", [][]byte{frame(frameOutput, "abc")[:6]}, nil, "", false, true},
		{"a done with a payload", [][]byte{frame(frameDone, "x")}, nil, "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			got := readFrames(t.Context(), bytes.NewReader(slices.Concat(tc.report...)), &out, make(chan struct{}, 1))
			if (got.err != nil) != tc.invalid {
				t.Fatalf("readFrames() err = %v, want an error: %v", got.err, tc.invalid)
			}
			if tc.invalid {
				return
			}
			if got.done != tc.done || out.String() != tc.out || (got.exit == nil) != (tc.exit == nil) || got.exit != nil && *got.exit != *tc.exit {
				t.Errorf("readFrames() = %+v (exit %v), output %q; want done %v, exit %v, output %q", got, got.exit, out.String(), tc.done, tc.exit, tc.out)
			}
		})
	}
}

// TestReadFrames_GathersTheReportFile: report frames after Renovate's exit
// make one file, in order, of up to reportMax bytes; one before the exit or
// after done, or one that takes the file past reportMax, is an error.
func TestReadFrames_GathersTheReportFile(t *testing.T) {
	exited, done := frame(frameExited, "exit 0"), frame(frameDone, "")
	whole := readFrames(t.Context(), bytes.NewReader(slices.Concat(exited, frame(frameReport, "ab"), frame(frameReport, "cd"), done)), &bytes.Buffer{}, make(chan struct{}, 1))
	if whole.err != nil || string(whole.report) != "abcd" || !whole.done {
		t.Errorf("readFrames() = %+v, want the report %q and done", whole, "abcd")
	}
	part := frame(frameReport, strings.Repeat("x", framePart))
	full := readFrames(t.Context(), bytes.NewReader(slices.Concat(exited, bytes.Repeat(part, reportMax/framePart), done)), &bytes.Buffer{}, make(chan struct{}, 1))
	if full.err != nil || len(full.report) != reportMax || !full.done {
		t.Errorf("readFrames() of a %d-byte report: err %v, %d bytes, done %v; want it whole", reportMax, full.err, len(full.report), full.done)
	}
	for name, report := range map[string][]byte{
		"a report before the exit": slices.Concat(frame(frameReport, "ab"), exited, done),
		"a report after done":      slices.Concat(exited, done, frame(frameReport, "ab")),
		"a report past its size":   slices.Concat(exited, bytes.Repeat(part, reportMax/framePart), frame(frameReport, "x"), done),
	} {
		if got := readFrames(t.Context(), bytes.NewReader(report), &bytes.Buffer{}, make(chan struct{}, 1)); got.err == nil {
			t.Errorf("%s: readFrames() err = nil, want an error", name)
		}
	}
}

// TestReadReport: the worker reads back a regular file of at most reportMax
// bytes; a missing one is fs.ErrNotExist; a folder, a FIFO (without
// blocking) or a larger file is refused.
func TestReadReport(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "report.json"), []byte(`{"a":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "folder"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	big, err := os.Create(filepath.Join(dir, "big"))
	if err != nil {
		t.Fatal(err)
	}
	if err = big.Truncate(reportMax + 1); err != nil {
		t.Fatal(err)
	}
	_ = big.Close()
	r, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	if data, err := readReport(r, "report.json"); err != nil || string(data) != `{"a":1}` {
		t.Errorf("readReport(report.json) = %q, %v; want its content", data, err)
	}
	if _, err := readReport(r, "missing"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("readReport(missing) err = %v, want fs.ErrNotExist", err)
	}
	for _, name := range []string{"folder", "fifo", "big"} {
		got := make(chan error, 1)
		go func() { _, err := readReport(r, name); got <- err }()
		select {
		case err := <-got:
			if err == nil {
				t.Errorf("readReport(%s) err = nil, want a refusal", name)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("readReport(%s) did not return", name)
		}
	}
}

// TestReadFrames_TimedOutIsDecidedAtTheExit: a run is timed out only when
// its deadline had passed when Renovate's exit was reported, however long
// the teardown after it took.
func TestReadFrames_TimedOutIsDecidedAtTheExit(t *testing.T) {
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	for name, ctx := range map[string]context.Context{"inside its deadline": t.Context(), "past its deadline": ended} {
		got := readFrames(ctx, bytes.NewReader(slices.Concat(frame(frameExited, "exit 23"), frame(frameDone, ""))), &bytes.Buffer{}, make(chan struct{}, 1))
		if want := ctx.Err() != nil; got.timedOut != want || got.exit == nil || got.exit.code != 23 {
			t.Errorf("%s: readFrames() = %+v, want exit 23 and timedOut %v", name, got, want)
		}
	}
}

// TestExitText: what the worker reports reads back as the same exit.
func TestExitText(t *testing.T) {
	for _, script := range []string{"exit 0", "exit 7", "exit 134", "kill -9 $$", "kill -15 $$"} {
		cmd := exec.Command("/bin/sh", "-c", script)
		_ = cmd.Run()
		ws, _ := cmd.ProcessState.Sys().(syscall.WaitStatus)
		got, err := parseExit(exitText(ws))
		switch {
		case err != nil:
			t.Errorf("%s: parseExit(%q) = %v", script, exitText(ws), err)
		case ws.Signaled() && (got.signal != ws.Signal() || got.code != noExitCode):
			t.Errorf("%s: read back as %+v, want signal %v", script, got, ws.Signal())
		case !ws.Signaled() && (got.code != ws.ExitStatus() || got.signal != 0):
			t.Errorf("%s: read back as %+v, want exit %d", script, got, ws.ExitStatus())
		}
	}
	for _, bad := range []string{"", "exit", "exit x", "exit -1", "signal 0", "stopped 1"} {
		if _, err := parseExit(bad); err == nil {
			t.Errorf("parseExit(%q) = nil error, want a refusal", bad)
		}
	}
}

// TestLiveOf: a process counts when its real, effective or saved UID is the
// worker's and it is not a zombie.
func TestLiveOf(t *testing.T) {
	status := func(state, uids string) string {
		return "Name:\tsleep\nState:\t" + state + "\nPid:\t9\nUid:\t" + uids + "\nGid:\t5\t5\t5\t5\n"
	}
	for _, tc := range []struct {
		status string
		want   bool
	}{
		{status("S (sleeping)", "200001\t200001\t200001\t200001"), true},
		{status("R (running)", "0\t0\t200001\t0"), true},
		{status("D (disk sleep)", "0\t200001\t0\t0"), true},
		{status("Z (zombie)", "200001\t200001\t200001\t200001"), false},
		{status("X (dead)", "200001\t200001\t200001\t200001"), false},
		{status("Z (zombie)", "200001\t200001\t200001\t200001") + "Threads:\t1\n", false},
		{status("Z (zombie)", "200001\t200001\t200001\t200001") + "Threads:\t3\n", true},
		{status("S (sleeping)", "0\t0\t0\t200001"), false},
		{status("S (sleeping)", "2000010\t2000010\t2000010\t2000010"), false},
	} {
		if got := liveOf(tc.status, "200001"); got != tc.want {
			t.Errorf("liveOf(%q) = %v, want %v", tc.status, got, tc.want)
		}
	}
}

// TestFindLingering: the test itself is a live process of its UID, a UID
// no process uses has none, and as root a sleeper under a UID of its own is
// found until it ends.
func TestFindLingering(t *testing.T) {
	if pid, err := findLingering(uint32(os.Geteuid())); err != nil || pid == 0 {
		t.Errorf("findLingering(the test's UID) = %d, %v; want a live process", pid, err)
	}
	if pid, err := findLingering(2147483000); err != nil || pid != 0 {
		t.Errorf("findLingering(an unused UID) = %d, %v; want none", pid, err)
	}
	if os.Geteuid() != 0 {
		return
	}
	const uid = 200778
	sleeper := exec.Command("sleep", "30")
	sleeper.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uid, Gid: uid, Groups: []uint32{}}}
	if err := sleeper.Start(); err != nil {
		t.Fatal(err)
	}
	if pid, err := findLingering(uid); err != nil || pid != sleeper.Process.Pid {
		t.Errorf("findLingering(%d) = %d, %v; want the sleeper %d", uid, pid, err, sleeper.Process.Pid)
	}
	_ = sleeper.Process.Kill()
	_ = sleeper.Wait()
	if pid, err := findLingering(uid); err != nil || pid != 0 {
		t.Errorf("findLingering(%d) after the sleeper ended = %d, %v; want none", uid, pid, err)
	}
}

// TestPrepareRunFolder: each level is made or kept private, its content
// kept, and run/ emptied; a link or file an earlier run put in a level's place
// is replaced, and what the link names is left alone.
func TestPrepareRunFolder(t *testing.T) {
	uid := os.Geteuid()
	top := filepath.Join(t.TempDir(), "w")
	for _, d := range []string{"", "home", "cache", "run/a/b"} {
		if err := os.MkdirAll(filepath.Join(top, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"home/kept", "run/leftover", "run/a/b/deep"} {
		mustWrite(t, filepath.Join(top, f))
	}
	if err := os.Chmod(filepath.Join(top, "run/a"), 0o500); err != nil {
		t.Fatal(err)
	}
	if err := prepareRunFolder(top, uid); err != nil {
		t.Fatalf("prepareRunFolder() = %v", err)
	}
	for _, d := range []string{"", "home", "base", "cache", "run"} {
		if fi, err := os.Lstat(filepath.Join(top, d)); err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
			t.Errorf("%q = %v, %v; want a 0700 folder", d, fi, err)
		}
	}
	if _, err := os.Stat(filepath.Join(top, "home/kept")); err != nil {
		t.Errorf("home's file: %v, want it kept", err)
	}
	if entries, err := os.ReadDir(filepath.Join(top, "run")); err != nil || len(entries) != 0 {
		t.Errorf("run/ holds %v (%v), want it empty", entries, err)
	}

	for name, plant := range map[string]func(string) error{
		"a link to a folder inside": func(p string) error { return os.Symlink("home", p) },
		"a file":                    func(p string) error { return os.WriteFile(p, nil, 0o600) },
	} {
		if err := os.RemoveAll(filepath.Join(top, "cache")); err != nil {
			t.Fatal(err)
		}
		if err := plant(filepath.Join(top, "cache")); err != nil {
			t.Fatal(err)
		}
		if err := prepareRunFolder(top, uid); err != nil {
			t.Errorf("prepareRunFolder() with %s for cache = %v, want it replaced", name, err)
		}
		if fi, err := os.Lstat(filepath.Join(top, "cache")); err != nil || !fi.IsDir() {
			t.Errorf("cache after %s = %v, %v; want a folder", name, fi, err)
		}
		if _, err := os.Stat(filepath.Join(top, "home/kept")); err != nil {
			t.Errorf("home's file after %s for cache: %v, want it kept", name, err)
		}
	}
	if err := prepareRunFolder(filepath.Join(t.TempDir(), "missing"), uid); err == nil {
		t.Error("prepareRunFolder() of a missing folder = nil, want a refusal")
	}
}

// TestRunWorker_RefusesAnArgumentOrUID0 holds the worker to no argument and
// a repository UID, refused before it changes anything of its process: a
// worker started with an argument exits workerRefused and reports nothing,
// and as root the in-process call refuses UID 0.
func TestRunWorker_RefusesAnArgumentOrUID0(t *testing.T) {
	workerRoot(t)
	w := testOwnWorker()
	cmd, stop, err := asWorker(t.Context(), w.uid, w.gid, "worker", "extra")
	if err != nil {
		t.Fatal(err)
	}
	report, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = report.Close() }()
	cmd.ExtraFiles = []*os.File{pw}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	_ = pw.Close()
	// A run it could do, so only the argument refuses it.
	go func() { _, _ = stop.Write([]byte(`{"argv":["/bin/true"],"dir":"/"}`)) }()
	go func() { _, _ = io.Copy(io.Discard, report) }()
	if err := cmd.Wait(); cmd.ProcessState.ExitCode() != workerRefused {
		t.Errorf("a worker with an argument ended %v (%v), want exit code %d", cmd.ProcessState, err, workerRefused)
	}
	if os.Geteuid() == 0 {
		if got := runWorker(nil); got != workerRefused {
			t.Errorf("runWorker() as UID 0 = %d, want %d", got, workerRefused)
		}
	}
}

// TestRunRenovateOnce_EndsEveryProcessOfTheUID: with the real kill(-1), a
// process of the worker's UID outside the run's own tree is gone too when the
// run returns, and no process of the UID is left, whether the worker ends the
// run or the run killed its worker and drs ends it (endLost). Root only: it
// starts processes under a UID of its own, which no other test or process
// uses.
func TestRunRenovateOnce_EndsEveryProcessOfTheUID(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to run processes under a UID of its own")
	}
	const uid = 200777
	if pid, err := findLingering(uid); err != nil || pid != 0 {
		t.Fatalf("UID %d already runs process %d (%v): pick a UID no process uses", uid, pid, err)
	}
	old, oldLingering := workerEnv, lingeringProcess
	t.Cleanup(func() { workerEnv, lingeringProcess = old, oldLingering })
	workerRoot(t)
	workerEnv = append(slices.Clip(workerEnv), "DRS_TEST_REAL_KILL=1")
	lingeringProcess = findLingering
	if err := ensureRepoState(t.Context(), uid, uid, true); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, script string
		want         runOutcome
	}{
		{"by its worker", `(sleep 30 &) ; setsid sleep 30 & exit 0`, runComplete},
		{"after it killed its worker", `(sleep 30 &) ; setsid sleep 30 & kill -9 "$PPID"; sleep 30`, runFailed},
		{"while it stops all it can reach", `kill -9 "$PPID"; while :; do kill -STOP -1; sleep 0.01; done`, runFailed},
		{"while it forks away", `kill -9 "$PPID"; f() { kill -9 -1 2>/dev/null; f & exit; }; f`, runFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outsider := exec.Command("sleep", "30")
			outsider.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uid, Gid: uid, Groups: []uint32{}}}
			if err := outsider.Start(); err != nil {
				t.Fatal(err)
			}
			waited := make(chan struct{})
			go func() { _ = outsider.Wait(); close(waited) }()
			t.Cleanup(func() { _ = outsider.Process.Kill(); <-waited })

			l := &launch{cred: syscall.Credential{Uid: uid, Gid: uid, Groups: []uint32{}}}
			if got := runRenovateOnce(t.Context(), time.Minute, "test", l, shell(tc.script)); got.outcome != tc.want {
				t.Fatalf("runRenovateOnce() = %+v, want outcome %v: kill(-1) left nothing", got, tc.want)
			}
			select {
			case <-waited:
			case <-time.After(5 * time.Second):
				t.Error("a process of the worker's UID outside its run outlived the run")
			}
			// A process that forks and ends without pause is seen only by some looks.
			for range 50 {
				if pid, err := findLingering(uid); err != nil || pid != 0 {
					t.Fatalf("process %d of UID %d is alive after the run (%v)", pid, uid, err)
				}
				time.Sleep(10 * time.Millisecond)
			}
		})
	}
}

// TestSweep_ReachesNothingOfRootsGroup: a lost run that put a link to a folder
// of root's group in the place of its scratch loses the link's target nothing.
func TestSweep_ReachesNothingOfRootsGroup(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to make a folder of root's group")
	}
	const uid = 200779
	old := workerEnv
	t.Cleanup(func() { workerEnv = old })
	root := workerRoot(t)
	workerEnv = append(slices.Clip(workerEnv), "DRS_TEST_REAL_KILL=1")
	if err := ensureRepoState(t.Context(), uid, uid, true); err != nil {
		t.Fatal(err)
	}
	theirs := filepath.Join(root, "roots")
	if err := errors.Join(os.Mkdir(theirs, 0o770), os.Chmod(theirs, 0o770)); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(theirs, "kept"))
	scratch := filepath.Join(root, strconv.Itoa(uid), "run")
	if err := os.RemoveAll(scratch); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.Symlink(theirs, scratch), os.Lchown(scratch, uid, uid)); err != nil {
		t.Fatal(err)
	}
	if err := sweep(uid); err != nil {
		t.Errorf("sweep() = %v, want nil", err)
	}
	if _, err := os.Stat(filepath.Join(theirs, "kept")); err != nil {
		t.Errorf("a file of root's group behind the link: %v, want it kept", err)
	}
}

// TestSweepUID_TakesOneRepositoryUID: the subcommand refuses root and anything
// that is no number.
func TestSweepUID_TakesOneRepositoryUID(t *testing.T) {
	for _, args := range [][]string{nil, {"0"}, {"200001", "200002"}, {"-1"}, {"4294967295"}, {"root"}} {
		if got := sweepUID(args); got != workerRefused {
			t.Errorf("sweepUID(%q) = %d, want %d", args, got, workerRefused)
		}
	}
}

// TestRunRenovateOnce_LeavesItsScratchEmpty: what a run wrote to TMPDIR takes
// no room once it is over, and a link it put in the folder's place does not
// keep the repository's next run from starting.
func TestRunRenovateOnce_LeavesItsScratchEmpty(t *testing.T) {
	l := testLaunch(t, launch{})
	top := filepath.Join(repoStateRoot, strconv.Itoa(os.Getuid()))
	if l.cred.Uid != uint32(os.Getuid()) {
		top = filepath.Join(repoStateRoot, strconv.FormatUint(uint64(l.cred.Uid), 10))
	}
	scratch := filepath.Join(top, "run")
	for _, script := range []string{
		"mkdir -p " + scratch + "/a/b && echo x > " + scratch + "/a/b/f",
		"rm -rf " + scratch + " && ln -s /nonexistent " + scratch,
		"echo x > " + scratch + "/again",
	} {
		if got := runRenovateOnce(t.Context(), time.Minute, "test", l, shell(script)); got.outcome != runComplete {
			t.Fatalf("a run of %q = %+v, want runComplete", script, got)
		}
		if entries, err := os.ReadDir(scratch); err == nil && len(entries) != 0 {
			t.Errorf("after %q the scratch folder holds %v, want nothing", script, entries)
		}
	}
}
