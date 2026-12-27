package main

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"
)

// The worker subcommand's frames on its report pipe, fd 3: a kind byte, a
// big-endian uint32 length, then the payload.
const (
	frameOutput = 'o' // a chunk of Renovate's output
	frameExited = 'x' // how Renovate's process ended (exitText)
	frameDone   = 'd' // the end: no process of the worker's UID is left
	frameReport = 'r' // a part of the file the run wrote for drs (workerSpec.Report)
	framePart   = 64 << 10
	frameHeader = 5
	reportFD    = 3
	// reportMax bounds that file, in bytes.
	reportMax = 32 << 20
	// workerSpecMax bounds the run drs hands a worker, about Linux's whole
	// argument and environment space.
	workerSpecMax = 8 << 20
	// stopGrace is how long a stopped run's processes have between SIGTERM
	// and SIGKILL: git removes its lock files on SIGTERM.
	stopGrace = 5 * time.Second
	// The prctl option, which Go's syscall names on arm64 only.
	prSetChildSubreaper = 0x24
)

// workerSpec is the run drs hands the worker subcommand on its stop line:
// Renovate's command, by absolute path, its environment and working folder,
// and the name of the file in run/ the worker sends back once Renovate ran.
type workerSpec struct {
	Dir    string   `json:"dir"`
	Report string   `json:"report,omitempty"`
	Argv   []string `json:"argv"`
	Env    []string `json:"env"`
}

// signalWorkerProcesses signals every process of the worker's UID but the
// worker itself. A variable so a test whose worker shares the test's UID can
// signal its own run's tree alone.
var signalWorkerProcesses = func(sig syscall.Signal) error { return syscall.Kill(-1, sig) }

// runWorker is the worker subcommand: the helper every Renovate run starts
// through, as its repository's UID (asWorker). Before it reads the run it
// makes itself non-dumpable, so no other process of the UID reads its
// memory, fds or environment, and its run's subreaper, so every orphan of
// Renovate's tree comes back to it. It ends the run with SIGKILL to every
// process of the UID and reaps until none is left (ECHILD), then sends the
// run's report file, which no process can change any more, and reports
// done. It refuses UID 0 and any argument, and then reports nothing.
func runWorker(args []string) int {
	uid := os.Getuid()
	if len(args) != 0 || uid == 0 || os.Geteuid() == 0 {
		slog.Error("worker takes no argument and runs only as a repository UID")
		return workerRefused
	}
	if err := prctl(syscall.PR_SET_DUMPABLE, 0); err != nil {
		slog.Error("worker cannot make itself non-dumpable", "error", err)
		return workerRefused
	}
	if err := prctl(prSetChildSubreaper, 1); err != nil {
		slog.Error("worker cannot become its run's subreaper", "error", err)
		return workerRefused
	}
	// Checked first: an fd 3 that is not drs's pipe would let the run's own
	// pipe take its number.
	var st syscall.Stat_t
	if err := syscall.Fstat(reportFD, &st); err != nil || st.Mode&syscall.S_IFMT != syscall.S_IFIFO {
		slog.Error("worker has no report pipe on fd 3")
		return workerRefused
	}
	syscall.CloseOnExec(reportFD)
	frames := &frameWriter{f: os.NewFile(reportFD, "report")}
	var spec workerSpec
	if err := json.NewDecoder(io.LimitReader(os.Stdin, workerSpecMax)).Decode(&spec); err != nil {
		slog.Error("worker cannot read its run", "error", err)
		return workerRefused
	}
	stopped := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		close(stopped)
	}()
	top := filepath.Join(repoStateRoot, strconv.Itoa(uid))
	ran := superviseRun(&spec, top, uid, stopped, frames)
	_ = signalWorkerProcesses(syscall.SIGKILL)
	if _, err := reapUntil(0); err != nil {
		slog.Error("worker cannot reap its run", "error", err)
		return 1
	}
	if ran && spec.Report != "" {
		sendReport(filepath.Join(top, "run"), spec.Report, frames)
	}
	frames.send(frameDone, nil)
	if frames.err != nil {
		return 1
	}
	emptyScratch(top)
	return 0
}

// scratchTime bounds the emptying of a run's scratch, well inside workerGrace.
const scratchTime = 10 * time.Second

// emptyScratch empties run/ in top once the run is over, so what the run left
// there takes no room until the repository's next one. What it cannot remove
// in scratchTime that one's worker removes (prepareRunFolder).
func emptyScratch(top string) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		if r, err := os.OpenRoot(filepath.Join(top, "run")); err == nil {
			_ = emptyRoot(r)
			_ = r.Close()
		}
	}()
	select {
	case <-done:
	case <-time.After(scratchTime):
	}
}

// sweeperUID is a user number no process has: past every number loadUIDRange
// takes (maxUIDBits), and no account's.
const sweeperUID = 1 << maxUIDBits

// becomeSweeper makes this process, root's, one that may signal uid's
// processes while none of them may signal it: a signal's sender is judged by
// its real and effective UID, its target by the real and saved one. A
// variable so a test without root can sweep as itself.
var becomeSweeper = func(uid int) error { return syscall.Setresuid(sweeperUID, uid, sweeperUID) }

// sweepUID is the sweep subcommand, which drs runs as root when the worker of
// args' one UID ended without done: SIGKILL to every process of that UID, and
// then its scratch emptied, as that UID. It refuses UID 0.
func sweepUID(args []string) int {
	var uid uint64
	err := errors.New("want one repository UID")
	if len(args) == 1 {
		uid, err = strconv.ParseUint(args[0], 10, maxUIDBits)
	}
	if err != nil || uid == 0 {
		slog.Error("sweep takes one repository UID", "error", err)
		return workerRefused
	}
	if err = becomeSweeper(int(uid)); err == nil {
		err = signalWorkerProcesses(syscall.SIGKILL)
	}
	// ESRCH says there was none.
	if err != nil && !errors.Is(err, syscall.ESRCH) {
		slog.Error("sweep cannot end a repository UID's processes", "uid", uid, "error", err)
		return 1
	}
	emptyScratch(filepath.Join(repoStateRoot, args[0]))
	return 0
}

// superviseRun prepares top, uid's folder, and runs spec's Renovate in it,
// its output forwarded, until it exits, ending the run when stopped closes.
// It reports whether it got Renovate's wait status and wrote the exit frame,
// a broken pipe included, once Renovate's output has ended, or false at once
// when Renovate cannot start, whose cause it logs.
func superviseRun(spec *workerSpec, top string, uid int, stopped <-chan struct{}, frames *frameWriter) bool {
	if err := prepareRunFolder(top, uid); err != nil {
		slog.Error("worker cannot prepare the run's folder", "error", err)
		return false
	}
	if len(spec.Argv) == 0 || !filepath.IsAbs(spec.Argv[0]) {
		slog.Error("worker refuses a command that is not an absolute path")
		return false
	}
	out, pw, err := os.Pipe()
	if err != nil {
		slog.Error("worker cannot open renovate's output", "error", err)
		return false
	}
	cmd := &exec.Cmd{Path: spec.Argv[0], Args: spec.Argv, Env: spec.Env, Dir: spec.Dir, Stdout: pw, Stderr: pw}
	err = cmd.Start()
	_ = pw.Close()
	if err != nil {
		_ = out.Close()
		slog.Error("worker cannot start renovate", "error", err)
		return false
	}
	forwarded := make(chan struct{})
	go func() {
		defer close(forwarded)
		forward(out, frames)
	}()
	exited := make(chan struct{})
	go stopOnRequest(stopped, exited)
	ws, err := reapUntil(cmd.Process.Pid)
	close(exited)
	if err == nil {
		frames.send(frameExited, []byte(exitText(ws)))
	}
	// Every process holding the output's write end is of the UID, so once
	// they are gone the forward ends.
	_ = signalWorkerProcesses(syscall.SIGKILL)
	<-forwarded
	return err == nil
}

// sendReport sends name in dir, a regular file of at most reportMax bytes,
// as report frames. A missing or empty file sends nothing; so does one it
// refuses, whose cause it logs.
func sendReport(dir, name string, frames *frameWriter) {
	r, err := os.OpenRoot(dir)
	if err != nil {
		slog.Error("worker cannot open the run's folder for its report", "error", err)
		return
	}
	defer func() { _ = r.Close() }()
	data, err := readReport(r, name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return
	case err != nil:
		slog.Error("worker refuses the run's report", "file", name, "error", err)
		return
	}
	for len(data) > 0 {
		n := min(len(data), framePart)
		frames.send(frameReport, data[:n])
		data = data[n:]
	}
}

// readReport is name in r when it is a regular file of at most reportMax
// bytes. O_NONBLOCK keeps a FIFO there from holding the worker.
func readReport(r *os.Root, name string) ([]byte, error) {
	f, err := r.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, errors.New("it is not a regular file")
	}
	data, err := io.ReadAll(io.LimitReader(f, reportMax+1))
	if err == nil && len(data) > reportMax {
		err = fmt.Errorf("it holds over %d bytes", reportMax)
	}
	return data, err
}

// stopOnRequest sends every process of the UID SIGTERM once stopped closes,
// and SIGKILL stopGrace later unless exited, Renovate's own end, closes
// first.
func stopOnRequest(stopped, exited <-chan struct{}) {
	select {
	case <-stopped:
	case <-exited:
		return
	}
	_ = signalWorkerProcesses(syscall.SIGTERM)
	t := time.NewTimer(stopGrace)
	defer t.Stop()
	select {
	case <-t.C:
		_ = signalWorkerProcesses(syscall.SIGKILL)
	case <-exited:
	}
}

// reapUntil reaps every child this process has, its run's orphans included,
// until pid's exit, which it returns; for pid 0, until none is left.
func reapUntil(pid int) (syscall.WaitStatus, error) {
	for {
		var ws syscall.WaitStatus
		got, err := syscall.Wait4(-1, &ws, syscall.WALL, nil)
		switch {
		case errors.Is(err, syscall.EINTR):
		case pid == 0 && errors.Is(err, syscall.ECHILD):
			return ws, nil
		case err != nil:
			return ws, err
		case got == pid:
			return ws, nil
		}
	}
}

// exitText is how a process ended, as runRenovateOnce reads it back
// (parseExit): "exit <code>" or "signal <number>".
func exitText(ws syscall.WaitStatus) string {
	if ws.Signaled() {
		return "signal " + strconv.Itoa(int(ws.Signal()))
	}
	return "exit " + strconv.Itoa(ws.ExitStatus())
}

// forward sends what r yields as output frames until r ends, then closes r.
func forward(r *os.File, frames *frameWriter) {
	defer func() { _ = r.Close() }()
	buf := make([]byte, framePart)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			frames.send(frameOutput, buf[:n])
		}
		if err != nil {
			return
		}
	}
}

// frameWriter writes frames, one at a time, and keeps the first error.
type frameWriter struct {
	err error
	f   *os.File
	mu  sync.Mutex
}

func (w *frameWriter) send(kind byte, payload []byte) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err != nil {
		return
	}
	var h [frameHeader]byte
	h[0] = kind
	binary.BigEndian.PutUint32(h[1:], uint32(len(payload))) //nolint:gosec // a frame holds at most framePart bytes
	if _, w.err = w.f.Write(h[:]); w.err == nil {
		_, w.err = w.f.Write(payload)
	}
}

// prepareRunFolder makes top, uid's folder, private and each folder its runs
// use a folder of uid's at 0700, making a missing one, and empties run/, the
// scratch every run starts afresh. A link, a file or a folder of another
// user's is refused. No other process of uid runs meanwhile.
func prepareRunFolder(top string, uid int) error {
	fi, err := os.Lstat(top)
	if err != nil {
		return failed("look at the folder", err)
	}
	if owner, ownerErr := folderOwner(fi); ownerErr != nil || int(owner) != uid {
		return cleanError{step: "check the folder is this UID's own"}
	}
	if err = os.Chmod(top, 0o700); err != nil {
		return failed("make the folder private", err)
	}
	r, err := os.OpenRoot(top)
	if err != nil {
		return failed("open the folder", err)
	}
	defer func() { _ = r.Close() }()
	for _, d := range repoStateDirs {
		if levelErr := ownLevel(r, d, uid); levelErr != nil {
			return levelErr
		}
	}
	run, err := r.OpenRoot("run")
	if err != nil {
		return failed("open run", err)
	}
	defer func() { _ = run.Close() }()
	return emptyRoot(run)
}

// ownLevel makes name in r a folder of uid's at 0700: a missing one is made,
// a link or file an earlier run put there is replaced, and an existing folder
// must be uid's.
func ownLevel(r *os.Root, name string, uid int) error {
	fi, err := r.Lstat(name)
	if err == nil && !fi.IsDir() {
		if err = r.Remove(name); err == nil {
			err = fs.ErrNotExist
		}
	}
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return failed("make "+name, r.Mkdir(name, 0o700))
	case err != nil:
		return failed("look at "+name, err)
	}
	if owner, ownerErr := folderOwner(fi); ownerErr != nil || int(owner) != uid {
		return cleanError{step: fmt.Sprintf("check %s is a folder of this UID's", name)}
	}
	return failed("make "+name+" private", r.Chmod(name, 0o700))
}

// prctl calls prctl(2) with one argument.
func prctl(option, arg uintptr) error {
	if _, _, errno := syscall.RawSyscall(syscall.SYS_PRCTL, option, arg, 0); errno != 0 {
		return errno
	}
	return nil
}
