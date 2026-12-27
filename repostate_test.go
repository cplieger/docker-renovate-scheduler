package main

import (
	"bufio"
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// testWorker is the UID and GID a test hands repository state to: another user
// as root, else the test's own IDs, which a non-root chown may give.
func testWorker(t *testing.T) (uid, gid uint32) {
	t.Helper()
	if os.Geteuid() == 0 {
		return 200001, 200001
	}
	return uint32(os.Geteuid()), uint32(os.Getegid())
}

// entry is a file's mode and owner, read with Lstat.
type entry struct {
	mode     fs.FileMode
	uid, gid uint32
}

func entryOf(t *testing.T, path string) entry {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	st := fi.Sys().(*syscall.Stat_t)
	return entry{fi.Mode(), st.Uid, st.Gid}
}

// workerRoot is repoStateRoot at a temporary folder a worker can pass
// through to its own, as it can through the real one.
func workerRoot(t *testing.T) string {
	t.Helper()
	root := useRepoStateRoot(t, t.TempDir())
	for _, dir := range []string{filepath.Dir(root), root} {
		if err := os.Chmod(dir, 0o711); err != nil {
			t.Fatal(err)
		}
	}
	if os.Geteuid() == 0 {
		wantPassable(t, root)
	}
	return root
}

// wantPassable fails t unless others may pass through dir and every folder
// above it, as a worker of another UID must to reach its own folder.
func wantPassable(t *testing.T, dir string) {
	t.Helper()
	for ; ; dir = filepath.Dir(dir) {
		if e := entryOf(t, dir); e.mode&0o001 == 0 {
			t.Fatalf("%s is %v: as root, run these tests with TMPDIR under folders other users can pass through", dir, e.mode)
		}
		if dir == filepath.Dir(dir) {
			return
		}
	}
}

// mustOutside makes outside a folder holding the file f.
func mustOutside(t *testing.T, outside string) {
	t.Helper()
	if err := os.Mkdir(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(outside, "f"))
}

// outsideOf is the folder outside and its file f, as mustOutside made them.
func outsideOf(t *testing.T, outside string) [2]entry {
	t.Helper()
	return [2]entry{entryOf(t, outside), entryOf(t, filepath.Join(outside, "f"))}
}

func mustWrite(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// wantWholeState fails t unless top and the four folders in it are folders
// uid and gid own at 0700 and hold nothing else.
func wantWholeState(t *testing.T, top string, uid, gid uint32) {
	t.Helper()
	want := entry{fs.ModeDir | 0o700, uid, gid}
	if got := namesIn(t, top); !slices.Equal(got, []string{"base", "cache", "home", "run"}) {
		t.Errorf("the top holds %q, want base, cache, home and run", got)
	}
	for _, name := range []string{".", "home", "base", "cache", "run"} {
		if got := entryOf(t, filepath.Join(top, name)); got != want {
			t.Errorf("%s = %+v, want %+v", name, got, want)
		}
		if left := namesIn(t, filepath.Join(top, name)); name != "." && len(left) > 0 {
			t.Errorf("%s still holds %q", name, left)
		}
	}
}

// namesIn is every name in dir, sorted; a read error fails t.
func namesIn(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// plantLeftovers fills top as a worker's runs could: a file, a folder made
// unreadable and one made read-only, each holding a file, and links to the
// folder outside and to its file f, all handed to uid and gid.
func plantLeftovers(t *testing.T, top, outside string, uid, gid uint32) {
	t.Helper()
	for _, dir := range []string{"home/locked", "cache/readonly"} {
		if err := os.MkdirAll(filepath.Join(top, dir), 0o700); err != nil {
			t.Fatal(err)
		}
		mustWrite(t, filepath.Join(top, dir, "f"))
	}
	mustWrite(t, filepath.Join(top, "base", "clone"))
	for link, target := range map[string]string{"out": filepath.Join(outside, "f"), "outdir": outside} {
		if err := os.Symlink(target, filepath.Join(top, "home", link)); err != nil {
			t.Fatal(err)
		}
	}
	if err := filepath.WalkDir(top, func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		return os.Lchown(path, int(uid), int(gid))
	}); err != nil {
		t.Fatal(err)
	}
	for dir, mode := range map[string]fs.FileMode{"home/locked": 0, "cache/readonly": 0o500} {
		if err := os.Chmod(filepath.Join(top, dir), mode); err != nil {
			t.Fatal(err)
		}
	}
}

// TestEnsureRepoState_MakesAMissingFolderWhole: the UID's folder and the four
// its runs use, each a folder the worker owns at 0700.
func TestEnsureRepoState_MakesAMissingFolderWhole(t *testing.T) {
	root := useRepoStateRoot(t, t.TempDir())
	uid, gid := testWorker(t)
	if err := ensureRepoState(t.Context(), uid, gid, false); err != nil {
		t.Fatalf("ensureRepoState() = %v", err)
	}
	wantWholeState(t, filepath.Join(root, strconv.FormatUint(uint64(uid), 10)), uid, gid)
}

// TestEnsureRepoState_EmptiesAsTheWorker: a fresh call over what a lost
// table's UID left has the worker empty it, folders it locked included, and
// removes a link without touching its target.
func TestEnsureRepoState_EmptiesAsTheWorker(t *testing.T) {
	root, volume := workerRoot(t), t.TempDir()
	uid, gid := testWorker(t)
	if err := ensureRepoState(t.Context(), uid, gid, false); err != nil {
		t.Fatal(err)
	}
	top := filepath.Join(root, strconv.FormatUint(uint64(uid), 10))
	outside := filepath.Join(volume, "outside")
	mustOutside(t, outside)
	before := outsideOf(t, outside)
	plantLeftovers(t, top, outside, uid, gid)

	if err := ensureRepoState(t.Context(), uid, gid, true); err != nil {
		t.Fatalf("ensureRepoState(fresh) = %v", err)
	}

	wantWholeState(t, top, uid, gid)
	if after := outsideOf(t, outside); after != before {
		t.Errorf("the links' targets changed from %+v to %+v", before, after)
	}
}

// TestEnsureRepoState_EmptiesWhatARunLocked: a fresh call empties a folder
// whose top its runs made unreadable (0000) or unsearchable (0600), holding
// a name that is not UTF-8, a tree deeper than PATH_MAX and a folder of more
// folders than one batch.
func TestEnsureRepoState_EmptiesWhatARunLocked(t *testing.T) {
	for _, mode := range []fs.FileMode{0, 0o600} {
		t.Run(mode.String(), func(t *testing.T) {
			root := workerRoot(t)
			uid, gid := testWorker(t)
			if err := ensureRepoState(t.Context(), uid, gid, false); err != nil {
				t.Fatal(err)
			}
			top := filepath.Join(root, strconv.FormatUint(uint64(uid), 10))
			plantHostileTree(t, top, uid, gid)
			if err := os.Chmod(top, mode); err != nil {
				t.Fatal(err)
			}

			if err := ensureRepoState(t.Context(), uid, gid, true); err != nil {
				t.Fatalf("ensureRepoState(fresh) = %v", err)
			}
			wantWholeState(t, top, uid, gid)
		})
	}
}

// plantHostileTree adds to top, as uid and gid's: a folder named with a byte
// that is not UTF-8, a chain of 2,100 folders (a path of more than 4,200
// bytes), a folder of 600 folders, a full folder and a file named as an
// unprefixed cleaner would move folders up, and its run folder locked (0000).
func plantHostileTree(t *testing.T, top string, uid, gid uint32) {
	t.Helper()
	r, err := os.OpenRoot(filepath.Join(top, "cache"))
	if err != nil {
		t.Fatal(err)
	}
	mkdir := func(r *os.Root, name string) {
		t.Helper()
		if err := r.Mkdir(name, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := r.Lchown(name, int(uid), int(gid)); err != nil {
			t.Fatal(err)
		}
	}
	taken, err := os.OpenRoot(top)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = taken.Close() }()
	mkdir(taken, ".drs-clean-1")
	for _, name := range []string{".drs-clean-1/f", ".drs-clean-2"} {
		if err := taken.WriteFile(name, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := taken.Lchown(name, int(uid), int(gid)); err != nil {
			t.Fatal(err)
		}
	}
	mkdir(r, "\xff")
	if err := os.Chmod(filepath.Join(top, "run"), 0); err != nil {
		t.Fatal(err)
	}
	mkdir(r, "wide")
	for i := range 600 {
		mkdir(r, "wide/"+strconv.Itoa(i))
	}
	for range 2100 {
		mkdir(r, "d")
		next, err := r.OpenRoot("d")
		if err != nil {
			t.Fatal(err)
		}
		_ = r.Close()
		r = next
	}
	_ = r.Close()
}

// TestEnsureRepoState_KeepsAWorkersFolder: a call that is not fresh leaves a
// folder the worker owns as it is.
func TestEnsureRepoState_KeepsAWorkersFolder(t *testing.T) {
	root := useRepoStateRoot(t, t.TempDir())
	uid, gid := testWorker(t)
	if err := ensureRepoState(t.Context(), uid, gid, false); err != nil {
		t.Fatal(err)
	}
	kept := filepath.Join(root, strconv.FormatUint(uint64(uid), 10), "cache", "kept")
	mustWrite(t, kept)

	if err := ensureRepoState(t.Context(), uid, gid, false); err != nil {
		t.Fatalf("ensureRepoState(not fresh) = %v", err)
	}
	if _, err := os.Lstat(kept); err != nil {
		t.Errorf("the worker's cache file is gone after a call that is not fresh: %v", err)
	}
}

// TestEnsureRepoState_RemakesWhatDrsBegan: a folder drs still owns is one it
// began before a crash, so even a call that is not fresh makes it again,
// whole and the worker's. As root only: elsewhere drs and the worker are one
// user.
func TestEnsureRepoState_RemakesWhatDrsBegan(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("telling drs's folder from the worker's needs another user")
	}
	root := useRepoStateRoot(t, t.TempDir())
	uid, gid := testWorker(t)
	top := filepath.Join(root, strconv.FormatUint(uint64(uid), 10))
	if err := os.MkdirAll(filepath.Join(top, "run"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Lchown(filepath.Join(top, "run"), int(uid), int(gid)); err != nil {
		t.Fatal(err)
	}
	if err := ensureRepoState(t.Context(), uid, gid, false); err != nil {
		t.Fatalf("ensureRepoState() = %v", err)
	}
	wantWholeState(t, top, uid, gid)
}

// TestEnsureRepoState_RefusesWhatIsNoFolderOfTheWorkers: in the UID's place,
// a link, a file or another user's folder is refused, fresh or not, and a
// link's target is left as it was.
func TestEnsureRepoState_RefusesWhatIsNoFolderOfTheWorkers(t *testing.T) {
	for name, tc := range map[string]struct {
		asRoot bool
		spoil  func(t *testing.T, root, top string)
	}{
		"a link": {false, func(t *testing.T, root, top string) {
			if err := os.Mkdir(filepath.Join(root, "other"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("other", top); err != nil {
				t.Fatal(err)
			}
		}},
		"a file": {false, func(t *testing.T, _, top string) { mustWrite(t, top) }},
		"another user's folder": {true, func(t *testing.T, _, top string) {
			if err := os.Mkdir(top, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Lchown(top, 200002, 200002); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		for _, fresh := range []bool{false, true} {
			t.Run(name+map[bool]string{false: "", true: ", fresh"}[fresh], func(t *testing.T) {
				if tc.asRoot && os.Geteuid() != 0 {
					t.Skip("making a folder another user owns needs root")
				}
				root := useRepoStateRoot(t, t.TempDir())
				uid, gid := testWorker(t)
				top := filepath.Join(root, strconv.FormatUint(uint64(uid), 10))
				tc.spoil(t, root, top)
				other := filepath.Join(root, "other")
				var before entry
				if _, err := os.Lstat(other); err == nil {
					before = entryOf(t, other)
				}

				if err := ensureRepoState(t.Context(), uid, gid, fresh); err == nil {
					t.Fatal("ensureRepoState() = nil, want a refusal")
				}
				if before != (entry{}) {
					if after := entryOf(t, other); after != before {
						t.Errorf("the link's target changed from %+v to %+v", before, after)
					}
				}
			})
		}
	}
}

// TestRemoveRepoState: a retired UID's folder goes, emptied by the worker; a
// missing one is no error, and a link in its place is refused.
func TestRemoveRepoState(t *testing.T) {
	root, volume := workerRoot(t), t.TempDir()
	uid, gid := testWorker(t)
	if err := ensureRepoState(t.Context(), uid, gid, false); err != nil {
		t.Fatal(err)
	}
	top := filepath.Join(root, strconv.FormatUint(uint64(uid), 10))
	outside := filepath.Join(volume, "outside")
	mustOutside(t, outside)
	plantLeftovers(t, top, outside, uid, gid)

	if removed, err := removeRepoState(t.Context(), uid, gid); err != nil || !removed {
		t.Fatalf("removeRepoState() = %t, %v; want true, nil", removed, err)
	}
	if _, err := os.Lstat(top); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the UID's folder after its removal: %v, want it gone", err)
	}
	if removed, err := removeRepoState(t.Context(), uid, gid); err != nil || removed {
		t.Errorf("removeRepoState(a missing folder) = %t, %v; want false, nil", removed, err)
	}
	if err := os.Symlink(volume, top); err != nil {
		t.Fatal(err)
	}
	if removed, err := removeRepoState(t.Context(), uid, gid); err == nil || removed {
		t.Errorf("removeRepoState(a link) = %t, %v; want a refusal", removed, err)
	}
}

// TestAsWorker_StartsWithNothingOfDrs: a worker child runs drs's own binary
// from / with workerEnv as its whole environment, never drs's, and as
// another user with no supplementary group; under drs's own IDs it keeps
// drs's credential.
func TestAsWorker_StartsWithNothingOfDrs(t *testing.T) {
	t.Setenv("DRS_TEST_SENTINEL", "drs's own")
	done, cancel := context.WithCancel(t.Context())
	cancel()
	old := workerEnv
	t.Cleanup(func() { workerEnv = old })
	workerEnv = prodWorkerEnv
	shipped, _, err := asWorker(done, 200001, 200002, "clean")
	if err != nil {
		t.Fatal(err)
	}
	if env := shipped.Environ(); len(env) != 0 {
		t.Errorf("a worker started with the shipped workerEnv gets %q, want no variable at all", env)
	}
	discard(t, shipped)
	workerEnv = old
	cmd, _, err := asWorker(done, 200001, 200002, "clean")
	if err != nil {
		t.Fatal(err)
	}
	defer discard(t, cmd)
	if cmd.Path != "/proc/self/exe" || cmd.Dir != "/" || cmd.Env == nil || !slices.Equal(cmd.Env, workerEnv) {
		t.Errorf("asWorker() = %s in %q with env %q, want /proc/self/exe in / with %q", cmd.Path, cmd.Dir, cmd.Env, workerEnv)
	}
	if cmd.SysProcAttr == nil || cmd.SysProcAttr.Credential == nil {
		t.Fatal("asWorker(another user) sets no credential")
	}
	if c := cmd.SysProcAttr.Credential; c.Uid != 200001 || c.Gid != 200002 || len(c.Groups) != 0 || c.NoSetGroups {
		t.Errorf("credential = %+v, want UID 200001, GID 200002 and an empty group list set", c)
	}
	own, _, err := asWorker(done, uint32(os.Geteuid()), uint32(os.Getegid()))
	if err != nil {
		t.Fatal(err)
	}
	if own.SysProcAttr != nil {
		t.Errorf("asWorker(drs's own IDs) sets %+v, want drs's credential kept", own.SysProcAttr)
	}
	discard(t, own)
}

// discard starts cmd under a context already cancelled, which closes the
// stop line's two ends without running anything.
func discard(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	if err := cmd.Start(); err == nil {
		t.Fatalf("%s started, want it never run", cmd.Path)
	}
}

// TestAsWorker_StopsAtItsStopLine: a clean that holds once it watches its stop
// line ends when its context does, through that line alone, exiting with
// workerStopped, as drs, which holds no CAP_KILL, needs for a child of
// another UID; a kill would end it by signal. The context ends only once the
// clean says it holds, so a line read only at its start would not end it. A
// watchdog kill (the test holds that right over its own child) ends a broken
// line within 30 s.
func TestAsWorker_StopsAtItsStopLine(t *testing.T) {
	workerRoot(t)
	workerEnv = append(slices.Clip(workerEnv), "DRS_TEST_HANG=1")
	uid, gid := testWorker(t)
	ctx, cancel := context.WithCancel(t.Context())
	cmd, _, err := asWorker(ctx, uid, gid, "clean")
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	watchdog := time.AfterFunc(30*time.Second, func() { _ = cmd.Process.Kill() })
	defer watchdog.Stop()
	if line, err := bufio.NewReader(out).ReadString('\n'); line != watchingLine+"\n" {
		t.Fatalf("the clean's first line = %q, %v, want %q", line, err, watchingLine)
	}
	cancel()
	var exit *exec.ExitError
	if err := cmd.Wait(); !errors.As(err, &exit) || exit.ExitCode() != workerStopped {
		t.Errorf("Wait() = %v, want exit code %d from the stop line", err, workerStopped)
	}
}

// TestMoveUp_SkipsTakenNames: a folder moves up to the first name of its
// mover that no entry holds, past a full folder and a file.
func TestMoveUp_SkipsTakenNames(t *testing.T) {
	dir := t.TempDir()
	for _, d := range []string{".x-1", "a/b"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite(t, filepath.Join(dir, ".x-1", "f"))
	mustWrite(t, filepath.Join(dir, ".x-2"))
	r, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	if err := moveUp(r, "a/b", &mover{prefix: ".x-"}); err != nil {
		t.Fatalf("moveUp() = %v", err)
	}
	if got := namesIn(t, dir); !slices.Equal(got, []string{".x-1", ".x-2", ".x-3", "a"}) {
		t.Errorf("after moveUp the folder holds %q, want .x-1, .x-2, .x-3 and a", got)
	}
}

// fullVolume makes every move up fail with errno for the rest of t, as a full
// volume or a spent quota does.
func fullVolume(t *testing.T, errno syscall.Errno) {
	t.Helper()
	old := moveName
	t.Cleanup(func() { moveName = old })
	moveName = func(*os.Root, string, string) error { return errno }
}

// TestEmptyRoot_FreesSpaceWhenNoFolderMoves: where no folder can move up, as
// on a full volume or quota, emptyRoot still empties the tree by removing in
// place first and going down to what can go.
func TestEmptyRoot_FreesSpaceWhenNoFolderMoves(t *testing.T) {
	for _, errno := range []syscall.Errno{syscall.ENOSPC, syscall.EDQUOT} {
		t.Run(errno.Error(), func(t *testing.T) {
			dir := t.TempDir()
			for _, d := range []string{"a/b/c/d", "a/e", "f/g/h"} {
				if err := os.MkdirAll(filepath.Join(dir, d), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			for _, f := range []string{"a/b/c/d/x", "a/top", "f/g/h/y", "z"} {
				mustWrite(t, filepath.Join(dir, f))
			}
			r, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = r.Close() }()
			fullVolume(t, errno)
			if err := emptyRoot(r); err != nil {
				t.Fatalf("emptyRoot() = %v", err)
			}
			if left := namesIn(t, dir); len(left) > 0 {
				t.Errorf("the folder still holds %q", left)
			}
		})
	}
}

// TestEmptyRoot_MovesUpUnderANewPrefixEachCall: each call moves folders up
// under a prefix of its own, .drs-clean- and 16 random base32 characters, and
// a moved folder arrives whole under its new name.
func TestEmptyRoot_MovesUpUnderANewPrefixEachCall(t *testing.T) {
	old := moveName
	t.Cleanup(func() { moveName = old })
	var prefixes []string
	moveName = func(r *os.Root, from, to string) error {
		if err := old(r, from, to); err != nil {
			return err
		}
		if _, err := r.Lstat(to + "/f"); err != nil {
			t.Errorf("%s moved up to %s without its file: %v", from, to, err)
		}
		prefixes = append(prefixes, to[:strings.LastIndexByte(to, '-')+1])
		return nil
	}
	for range 2 {
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, "a", "b"), 0o700); err != nil {
			t.Fatal(err)
		}
		mustWrite(t, filepath.Join(dir, "a", "b", "f"))
		r, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		if err := emptyRoot(r); err != nil {
			t.Fatalf("emptyRoot() = %v", err)
		}
		_ = r.Close()
	}
	valid := regexp.MustCompile(`^\.drs-clean-[A-Z2-7]{16}-$`)
	if len(prefixes) != 2 || prefixes[0] == prefixes[1] || !valid.MatchString(prefixes[0]) || !valid.MatchString(prefixes[1]) {
		t.Errorf("two calls moved up under %q, want one move each under two different random prefixes", prefixes)
	}
}

// TestEnsureRepoState_NamesNoFileOfTheWorkers: a clean that fails names its
// step and errno, never a name from the worker's folder, in its own lines and
// in drs's error. Full root plants a folder the worker cannot open up, named
// like a credential.
func TestEnsureRepoState_NamesNoFileOfTheWorkers(t *testing.T) {
	if os.Geteuid() != 0 || effectiveCaps(t)&(1<<1) == 0 {
		t.Skip("needs root with CAP_DAC_OVERRIDE to plant a folder inside the worker's")
	}
	root := workerRoot(t)
	uid, gid := testWorker(t)
	if err := ensureRepoState(t.Context(), uid, gid, false); err != nil {
		t.Fatal(err)
	}
	const marker = "ghs_planted-name-marker"
	locked := filepath.Join(root, strconv.FormatUint(uint64(uid), 10), "cache", marker)
	if err := os.Mkdir(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(locked, "f"))

	cmd, _, err := asWorker(t.Context(), uid, gid, "clean")
	if err != nil {
		t.Fatal(err)
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	var exit *exec.ExitError
	if err := cmd.Run(); !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Errorf("clean over a folder it cannot open up = %v, want exit code 1", err)
	}
	if got := stderr.String(); !strings.Contains(got, "open up a folder: operation not permitted") || strings.Contains(got, marker) {
		t.Errorf("the clean's lines = %q, want the step and errno and no name from the folder", got)
	}
	if err := ensureRepoState(t.Context(), uid, gid, true); err == nil || strings.Contains(err.Error(), marker) {
		t.Errorf("ensureRepoState(fresh) = %v, want an error naming no file of the worker's", err)
	}
}

// TestCleanOwnState_RefusesAnArgument: clean takes no folder but run, so it
// empties only the caller's own; as root it refuses to run at all. Both run in a
// child, since clean watches its own stdin once it runs, and a refusal comes
// before that watch: under DRS_TEST_HANG a clean that watched would print
// watchingLine and hold until the watchdog.
func TestCleanOwnState_RefusesAnArgument(t *testing.T) {
	useRepoStateRoot(t, t.TempDir())
	workerEnv = append(slices.Clip(workerEnv), "DRS_TEST_HANG=1")
	uid, gid := testWorker(t)
	refused := func(name string, uid, gid uint32, args ...string) {
		t.Helper()
		cmd, _, err := asWorker(t.Context(), uid, gid, args...)
		if err != nil {
			t.Fatal(err)
		}
		var out strings.Builder
		cmd.Stdout = &out
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		watchdog := time.AfterFunc(30*time.Second, func() { _ = cmd.Process.Kill() })
		defer watchdog.Stop()
		var exit *exec.ExitError
		if err := cmd.Wait(); !errors.As(err, &exit) || exit.ExitCode() != workerRefused {
			t.Errorf("%s = %v, want exit code %d", name, err, workerRefused)
		}
		if strings.Contains(out.String(), watchingLine) {
			t.Errorf("%s watched its stop line before its refusal: %q", name, out.String())
		}
	}
	refused("clean /data/drs as the worker", uid, gid, "clean", "/data/drs")
	refused("clean run and more as the worker", uid, gid, "clean", "run", "..")
	if os.Geteuid() == 0 {
		refused("clean as root", 0, 0, "clean")
	}
}

// TestPrepareRepoStateRoot: drs makes its repository state root at 0711, sets
// an existing one back to 0711, and refuses a link, which os.Root would
// follow to a target in the same parent, or a file in its place.
func TestPrepareRepoStateRoot(t *testing.T) {
	root := filepath.Join(t.TempDir(), "state")
	if err := prepareRepoStateRoot(root); err != nil {
		t.Fatalf("prepareRepoStateRoot() = %v", err)
	}
	if got, want := entryOf(t, root), (entry{fs.ModeDir | 0o711, uint32(os.Geteuid()), uint32(os.Getegid())}); got != want {
		t.Errorf("root = %+v, want %+v", got, want)
	}
	if err := os.Chmod(root, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := prepareRepoStateRoot(root); err != nil {
		t.Fatalf("prepareRepoStateRoot(an existing root) = %v", err)
	}
	if got := entryOf(t, root).mode.Perm(); got != 0o711 {
		t.Errorf("an existing root = %v after the start, want 0711", got)
	}

	parent := t.TempDir()
	target, link := filepath.Join(parent, "target"), filepath.Join(parent, "state")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("target", link); err != nil {
		t.Fatal(err)
	}
	before := entryOf(t, target)
	if err := prepareRepoStateRoot(link); err == nil {
		t.Error("prepareRepoStateRoot(a link) = nil, want a refusal")
	}
	if after := entryOf(t, target); after != before {
		t.Errorf("the link's target changed from %+v to %+v", before, after)
	}
	file := filepath.Join(t.TempDir(), "state")
	mustWrite(t, file)
	if err := prepareRepoStateRoot(file); err == nil {
		t.Error("prepareRepoStateRoot(a file) = nil, want a refusal")
	}
}

// deployedCaps are the capabilities drs runs with: CHOWN, SETGID and SETUID.
const deployedCaps = 1<<0 | 1<<6 | 1<<7

// effectiveCaps is this process's effective capability set.
func effectiveCaps(t *testing.T) uint64 {
	t.Helper()
	f, err := os.Open("/proc/self/status")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	for s := bufio.NewScanner(f); s.Scan(); {
		if hex, ok := strings.CutPrefix(s.Text(), "CapEff:"); ok {
			caps, err := strconv.ParseUint(strings.TrimSpace(hex), 16, 64)
			if err != nil {
				t.Fatal(err)
			}
			return caps
		}
	}
	t.Fatal("/proc/self/status holds no CapEff line")
	return 0
}

// asUser runs script in sh as uid and gid, and fails t when it fails.
func asUser(t *testing.T, uid, gid uint32, script string) {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-ec", script)
	cmd.Dir, cmd.Env = "/", []string{"PATH=/usr/bin:/bin"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uid, Gid: gid, Groups: []uint32{}}}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("as UID %d: %q: %v: %s", uid, script, err, out)
	}
}

// TestRepoState_UnderTheDeployedCapabilities allocates, keeps, empties and
// retires a worker's folder as drs runs: UID 0 with only CHOWN, SETGID and
// SETUID, so neither CAP_DAC_OVERRIDE nor CAP_FOWNER lets drs into a folder
// the worker owns. Full root passes where drs would fail, so it runs only
// under exactly that set, as setpriv sets it or as tests/image-test.sh runs
// it in the image under the deployed flags.
func TestRepoState_UnderTheDeployedCapabilities(t *testing.T) {
	if os.Geteuid() != 0 || effectiveCaps(t) != deployedCaps {
		t.Skip("needs UID 0 with exactly CHOWN, SETGID and SETUID")
	}
	base, err := os.MkdirTemp("", "drs-caps-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	if err := os.Chmod(base, 0o711); err != nil {
		t.Fatal(err)
	}
	wantPassable(t, base)
	root := useRepoStateRoot(t, filepath.Join(base, "state"))
	if err := prepareRepoStateRoot(root); err != nil {
		t.Fatal(err)
	}
	const uid, gid = 200001, 200001
	top := filepath.Join(root, strconv.FormatUint(uint64(uid), 10))
	whole := `cd ` + top + `; l=$(ls -A | tr '\n' ' '); [ "$l" = "base cache home run " ]
		for d in . home base cache run; do s=$(stat -c '%u:%g %a' "$d"); [ "$s" = "200001:200001 700" ]; done
		for d in home base cache run; do l=$(find "$d" -mindepth 1 -print -quit); [ -z "$l" ]; done`

	if err := ensureRepoState(t.Context(), uid, gid, true); err != nil {
		t.Fatalf("allocate: %v", err)
	}
	asUser(t, uid, gid, whole)
	asUser(t, uid, gid, `cd `+top+`; echo x > cache/kept; mkdir home/locked; echo x > home/locked/f; chmod 0 home/locked`)

	if err := ensureRepoState(t.Context(), uid, gid, false); err != nil {
		t.Fatalf("keep: %v", err)
	}
	asUser(t, uid, gid, `[ -f `+top+`/cache/kept ]`)

	asUser(t, uid, gid, `cd `+top+`/cache; mkdir "$(printf '\377')"; i=0; while [ $i -lt 300 ]; do mkdir d; cd d; i=$((i+1)); done; chmod 0 `+top)
	if err := ensureRepoState(t.Context(), uid, gid, true); err != nil {
		t.Fatalf("empty: %v", err)
	}
	asUser(t, uid, gid, whole)

	if err := os.Lchown(top, 0, 0); err != nil {
		t.Fatal(err)
	}
	if err := ensureRepoState(t.Context(), uid, gid, false); err != nil {
		t.Fatalf("remake what drs began: %v", err)
	}
	asUser(t, uid, gid, whole)

	if _, err := removeRepoState(t.Context(), uid, gid); err != nil {
		t.Fatalf("retire: %v", err)
	}
	if _, err := os.Lstat(top); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the retired UID's folder: %v, want it gone", err)
	}
}
