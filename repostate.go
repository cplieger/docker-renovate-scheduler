package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
)

// scratchDir is a run's TMPDIR, emptied when the run is over.
const scratchDir = "run"

// repoStateDirs are the folders a repository's runs use inside its own: HOME,
// RENOVATE_BASE_DIR, RENOVATE_CACHE_DIR and the scratch each run starts
// afresh.
var repoStateDirs = [...]string{"home", "base", "cache", scratchDir}

// workerEnv is the whole environment of a process drs starts as a worker, so
// nothing drs holds reaches it. A variable so a test can mark its own child.
var workerEnv = []string{}

// Exit codes of a worker subcommand: a refused call, and one drs stopped.
const (
	workerRefused = 2
	workerStopped = 3
)

// prepareRepoStateRoot makes root drs's own folder at 0711, so a worker can
// pass through it to its own folder and list none.
func prepareRepoStateRoot(root string) error {
	parent, err := os.OpenRoot(filepath.Dir(root))
	if err != nil {
		return err
	}
	defer func() { _ = parent.Close() }()
	name := filepath.Base(root)
	if err = parent.Mkdir(name, 0o711); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	fi, err := parent.Lstat(name)
	if err != nil {
		return err
	}
	owner, err := folderOwner(fi)
	if err != nil {
		return err
	}
	if int(owner) != os.Geteuid() {
		return fmt.Errorf("%s is owned by another user", name)
	}
	return parent.Chmod(name, 0o711)
}

// ensureRepoState gives uid its folder under repoStateRoot, holding the
// folders its runs use. drs holds neither CAP_DAC_OVERRIDE nor CAP_FOWNER, so
// it cannot count on looking inside a folder uid owns, nor change one: an
// existing folder of uid's is kept as it is, unless fresh, which empties and
// remakes it (removeIn); one drs began is remade; a missing one is made
// (makeRepoState); a link, a file or another user's folder is refused. No
// process of uid may run meanwhile.
func ensureRepoState(ctx context.Context, uid, gid uint32, fresh bool) error {
	r, err := os.OpenRoot(repoStateRoot)
	if err == nil {
		defer func() { _ = r.Close() }()
		top := strconv.FormatUint(uint64(uid), 10)
		var fi fs.FileInfo
		switch fi, err = r.Lstat(top); {
		case errors.Is(err, fs.ErrNotExist):
			err = makeRepoState(r, top, uid, gid)
		case err != nil:
		default:
			if owner, ownerErr := folderOwner(fi); ownerErr == nil && owner == uid && !fresh {
				return nil
			}
			if err = removeIn(ctx, r, fi, uid, gid); err == nil {
				err = makeRepoState(r, top, uid, gid)
			}
		}
	}
	if err != nil {
		return fmt.Errorf("prepare the state of UID %d: %w", uid, err)
	}
	return nil
}

// makeRepoState makes top and the folders its runs use, setting each mode
// while drs owns the folder and handing the top over last, so uid never owns
// a folder drs still works in.
func makeRepoState(r *os.Root, top string, uid, gid uint32) error {
	names := append(make([]string, 0, 1+len(repoStateDirs)), top)
	for _, d := range repoStateDirs {
		names = append(names, filepath.Join(top, d))
	}
	for _, name := range names {
		if err := r.Mkdir(name, 0o700); err != nil {
			return err
		}
		if err := r.Chmod(name, 0o700); err != nil {
			return err
		}
	}
	for _, name := range slices.Backward(names) {
		if err := r.Lchown(name, int(uid), int(gid)); err != nil {
			return err
		}
	}
	return nil
}

// hasRepoState reports whether uid has a folder, or anything, at its name
// under repoStateRoot; an error is doubt.
func hasRepoState(uid uint32) (bool, error) {
	_, err := os.Lstat(filepath.Join(repoStateRoot, strconv.FormatUint(uint64(uid), 10)))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// removeRepoState removes uid's folder under repoStateRoot and reports
// whether there was one; a missing one is no error.
func removeRepoState(ctx context.Context, uid, gid uint32) (removed bool, err error) {
	r, err := os.OpenRoot(repoStateRoot)
	if err == nil {
		defer func() { _ = r.Close() }()
		var fi fs.FileInfo
		if fi, err = r.Lstat(strconv.FormatUint(uint64(uid), 10)); errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		if err == nil {
			err = removeIn(ctx, r, fi, uid, gid)
		}
	}
	if err != nil {
		return false, fmt.Errorf("remove the state of UID %d: %w", uid, err)
	}
	return true, nil
}

// removeIn removes the folder fi in r, read with Lstat. A process of uid's
// empties a folder uid owns, which drs cannot count on looking inside (the
// clean subcommand, whose own lines report a failure), and drs then removes
// the empty folder from its own root. drs removes a folder it owns itself:
// one it began making before a crash, which uid never reached.
func removeIn(ctx context.Context, r *os.Root, fi fs.FileInfo, uid, gid uint32) error {
	owner, err := folderOwner(fi)
	switch {
	case err != nil:
		return err
	case owner == uid:
		cmd, _, err := asWorker(ctx, uid, gid, "clean")
		if err != nil {
			return err
		}
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("empty it as UID %d: %w", uid, err)
		}
		return r.Remove(fi.Name())
	case int(owner) == os.Geteuid():
		return r.RemoveAll(fi.Name())
	default:
		return fmt.Errorf("%s is owned by another user", fi.Name())
	}
}

// asWorker runs drs's own binary with args as uid and gid, with no
// supplementary group, from /, with workerEnv for its environment. drs holds
// no CAP_KILL, so it cannot signal a process of another UID: the child's
// stdin is its stop line instead, which drs closes when ctx ends (and which
// ends with drs), and the child ends at its end (watchStopLine, runWorker).
// stop writes to that line. Under drs's own IDs it keeps drs's credential.
func asWorker(ctx context.Context, uid, gid uint32, args ...string) (cmd *exec.Cmd, stop io.WriteCloser, err error) {
	cmd = exec.CommandContext(ctx, "/proc/self/exe", args...)
	cmd.Dir, cmd.Env = "/", workerEnv
	if int(uid) != os.Geteuid() || int(gid) != os.Getegid() {
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uid, Gid: gid, Groups: []uint32{}}}
	}
	if stop, err = cmd.StdinPipe(); err != nil {
		return nil, nil, err
	}
	cmd.Cancel = stop.Close
	return cmd, stop, nil
}

// watchStopLine makes this worker process exit with workerStopped once drs
// closes its stop line (asWorker), then runs stopLineWatched.
func watchStopLine() {
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		os.Exit(workerStopped)
	}()
	stopLineWatched()
}

// stopLineWatched runs once a worker watches its stop line. A variable so a
// test can hold a real worker there.
var stopLineWatched = func() {}

// cleanOwnState is the clean subcommand, which drs runs as a worker UID to
// empty that UID's own folder under repoStateRoot, or with the argument run
// the scratch folder in it alone. It takes no other argument and refuses
// UID 0, so it empties no other folder; only then does it watch its stop
// line. It logs a failed step with its errno alone: the names in the
// folder are the worker's.
func cleanOwnState(args []string) int {
	uid := os.Geteuid()
	if uid == 0 || len(args) != 0 && !slices.Equal(args, []string{scratchDir}) {
		slog.Error("clean takes no argument but run, and runs only as a repository UID")
		return workerRefused
	}
	watchStopLine()
	dir := filepath.Join(repoStateRoot, strconv.Itoa(uid), filepath.Join(args...))
	if err := emptyOwnState(dir, uid); err != nil {
		slog.Error("cannot empty this repository UID's state folder", "error", err)
		return 1
	}
	return 0
}

// cleanError is a failed step of the clean subcommand, with its errno and no
// name from the folder.
type cleanError struct {
	step  string
	errno syscall.Errno
}

func (e cleanError) Error() string {
	if e.errno == 0 {
		return e.step
	}
	return e.step + ": " + e.errno.Error()
}

// Unwrap is the errno, so errors.Is can tell a full volume.
func (e cleanError) Unwrap() error {
	if e.errno == 0 {
		return nil
	}
	return e.errno
}

// failed is step's cleanError for err, nil for nil.
func failed(step string, err error) error {
	if err == nil {
		return nil
	}
	e := cleanError{step: step}
	_ = errors.As(err, &e.errno)
	return e
}

// emptyOwnState removes everything in dir, the folder of uid, the caller.
func emptyOwnState(dir string, uid int) error {
	fi, err := os.Lstat(dir) //nolint:gosec // this UID's own folder, or scratchDir in it
	if err != nil {
		return failed("look at the folder", err)
	}
	if owner, ownerErr := folderOwner(fi); ownerErr != nil || int(owner) != uid {
		return cleanError{step: "check the folder is this UID's own"}
	}
	// Only drs adds or renames names in repoStateRoot, so dir is still the
	// folder just checked. A top its runs locked must be opened up by path:
	// os.OpenRoot needs to read it.
	if err = os.Chmod(dir, 0o700); err != nil { //nolint:gosec // as above
		return failed("open up the folder", err)
	}
	r, err := os.OpenRoot(dir)
	if err != nil {
		return failed("open the folder", err)
	}
	defer func() { _ = r.Close() }()
	return emptyRoot(r)
}

// cleanBatch is how many names one read of a folder returns.
const cleanBatch = 256

// moveName renames a folder as moveUp moves it; a variable so a test can
// stand in a full volume.
var moveName = (*os.Root).Rename

// emptyRoot removes everything in r, a pass at a time until a pass meets no
// entry. Each pass empties the folders it meets (emptyFolder) into r, so it
// holds one batch of r's names and one of a folder's however deep or wide a
// tree its runs made; names are read raw (fs.FS refuses some a run can
// make); while no process of the UID runs, no link is followed; a try cut
// short keeps what it removed. Folders move up under a random prefix per
// call, so no name a run planted stands in a later try's way.
func emptyRoot(r *os.Root) error {
	moved := movePrefix()
	for {
		met, err := emptyPass(r, moved)
		if err != nil || !met {
			return err
		}
	}
}

// emptyPass reads r once from start to end, removing each file and link and
// emptying each folder, and reports whether it met any entry.
func emptyPass(r *os.Root, moved *mover) (bool, error) {
	top, err := r.Open(".")
	if err != nil {
		return false, failed("open a folder", err)
	}
	defer func() { _ = top.Close() }()
	met := false
	for {
		entries, err := nextBatch(top)
		if err != nil || len(entries) == 0 {
			return met, err
		}
		met = true
		for _, e := range entries {
			if e.IsDir() {
				err = emptyFolder(r, e.Name(), moved)
			} else {
				err = failed("remove an entry", r.Remove(e.Name()))
			}
			if err != nil {
				return met, err
			}
		}
	}
}

// emptyFolder opens up the folder name in r and reads it once from start to
// end, a batch at a time: it removes the batch's files, links and empty
// folders in place first, then moves its other folders up into r (moveUp),
// and removes name once empty. On a full volume a move can fail where a
// removal would free space: then the folder waits for the next pass, after
// freeSpace has removed something below it if its batch removed nothing.
func emptyFolder(r *os.Root, name string, moved *mover) error {
	if err := r.Chmod(name, 0o700); err != nil {
		return failed("open up a folder", err)
	}
	f, err := r.Open(name)
	if err != nil {
		return failed("open a folder", err)
	}
	defer func() { _ = f.Close() }()
	for {
		entries, err := nextBatch(f)
		if err != nil {
			return err
		}
		if len(entries) == 0 {
			// A stream may skip an entry while others go; the next pass reads
			// the folder again.
			if rmErr := r.Remove(name); rmErr != nil && !errors.Is(rmErr, syscall.ENOTEMPTY) && !errors.Is(rmErr, syscall.EEXIST) {
				return failed("remove a folder", rmErr)
			}
			return nil
		}
		full, removed, err := removeInPlace(r, name, entries)
		if err != nil {
			return err
		}
		if stopped, err := moveAllUp(r, full, removed, moved); stopped {
			return err
		}
	}
}

// moveAllUp moves each folder of full up into r (moveUp), and stops at the
// first that fails: on a full volume with freeSpace's error, or none when
// removed says its batch already freed some.
func moveAllUp(r *os.Root, full []string, removed bool, moved *mover) (stopped bool, err error) {
	for _, from := range full {
		switch err := moveUp(r, from, moved); {
		case err == nil:
		case !noSpace(err):
			return true, err
		case removed:
			return true, nil
		default:
			return true, freeSpace(r, from)
		}
	}
	return false, nil
}

// removeInPlace removes each of entries, read from the folder name in r, that
// it can in place: files, links and empty folders. It returns the folders it
// could not and whether it removed any.
func removeInPlace(r *os.Root, name string, entries []fs.DirEntry) (full []string, removed bool, err error) {
	for _, e := range entries {
		from := name + "/" + e.Name()
		switch err := r.Remove(from); {
		case err == nil:
			removed = true
		case e.IsDir():
			full = append(full, from)
		default:
			return nil, false, failed("remove an entry", err)
		}
	}
	return full, removed, nil
}

// freeSpace removes, in place, what the first batch of name holds that can
// be, and when that is nothing goes down into the batch's first folder, one
// level at a time, holding one batch of names, until a batch removes
// something or a folder is empty and goes.
func freeSpace(r *os.Root, name string) error {
	for {
		if err := r.Chmod(name, 0o700); err != nil {
			return failed("open up a folder", err)
		}
		entries, err := readBatch(r, name)
		if err != nil {
			return err
		}
		if len(entries) == 0 {
			return failed("remove a folder", r.Remove(name))
		}
		full, removed, err := removeInPlace(r, name, entries)
		if err != nil || removed {
			return err
		}
		name = full[0]
	}
}

// noSpace tells a move that failed for want of space on the volume or in the
// UID's quota.
func noSpace(err error) bool {
	return errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT)
}

// mover names the folders one emptyRoot call moves up: its prefix, then a
// count.
type mover struct {
	prefix string
	n      int
}

// movePrefix is a mover whose prefix, .drs-clean-<16 random base32
// characters>-, a run cannot guess.
func movePrefix() *mover {
	return &mover{prefix: ".drs-clean-" + rand.Text()[:16] + "-"}
}

// moveUp moves the folder from into r under the next name of moved it can
// take: a name holding a file or a folder that is not empty is skipped, and
// an empty folder there is replaced, as rename does. Moving a folder to
// another parent rewrites its "..", which takes write permission on the
// folder itself, so it is opened up first.
func moveUp(r *os.Root, from string, moved *mover) error {
	if err := r.Chmod(from, 0o700); err != nil {
		return failed("open up a folder", err)
	}
	for {
		moved.n++
		err := moveName(r, from, moved.prefix+strconv.Itoa(moved.n))
		if err == nil || !errors.Is(err, syscall.EEXIST) && !errors.Is(err, syscall.ENOTEMPTY) && !errors.Is(err, syscall.ENOTDIR) {
			return failed("move a folder up", err)
		}
	}
}

// nextBatch reads up to cleanBatch more entries of f; none at its end.
func nextBatch(f *os.File) ([]fs.DirEntry, error) {
	entries, err := f.ReadDir(cleanBatch)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, failed("read a folder", err)
	}
	return entries, nil
}

// readBatch reads up to cleanBatch entries of the folder name in r.
func readBatch(r *os.Root, name string) ([]fs.DirEntry, error) {
	f, err := r.Open(name)
	if err != nil {
		return nil, failed("open a folder", err)
	}
	defer func() { _ = f.Close() }()
	return nextBatch(f)
}

// folderOwner is the UID that owns fi, read with Lstat, and refuses a link or
// a file: drs's writes there could land somewhere else.
func folderOwner(fi fs.FileInfo) (uint32, error) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !fi.IsDir() || !ok {
		return 0, fmt.Errorf("%s is not a folder", fi.Name())
	}
	return st.Uid, nil
}
