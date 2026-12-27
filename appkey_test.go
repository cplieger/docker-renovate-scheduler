package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cplieger/go/health/v2"
	"github.com/cplieger/go/slogx/capture"
)

// TestCheckKeyReach_AsARunSeesTheKey: drs starts only when a run's UID cannot
// open the App key, whatever keeps it out, and with ALLOW_READABLE_APP_KEY it
// starts with a warning. Only root can become that UID, so CI runs this in the
// image (tests/image-test.sh); TestCanUse_AnswersForItsOwnUID runs anywhere.
func TestCheckKeyReach_AsARunSeesTheKey(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to start a child as another UID")
	}
	for _, tc := range []struct {
		name    string
		allow   string
		mode    os.FileMode
		folder  os.FileMode
		refused bool
		warned  bool
	}{
		{name: "root alone", mode: 0o400, folder: 0o755},
		{name: "a group too", mode: 0o440, folder: 0o755},
		{name: "everybody", mode: 0o444, folder: 0o755, refused: true},
		{name: "everybody, in a folder no run can enter", mode: 0o444, folder: 0o700},
		{name: "everybody, allowed", mode: 0o444, folder: 0o755, allow: "true", warned: true},
		{name: "everybody, not allowed", mode: 0o444, folder: 0o755, allow: "false", refused: true},
		{name: "everybody, a typo in the setting", mode: 0o444, folder: 0o755, allow: "ture", refused: true},
		{name: "root alone, allowed", mode: 0o400, folder: 0o755, allow: "true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(workerRoot(t), "keys")
			key := filepath.Join(dir, "app.pem")
			if err := os.Mkdir(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(key, []byte("made-up"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(os.Chmod(key, tc.mode), os.Chmod(dir, tc.folder)); err != nil {
				t.Fatal(err)
			}
			t.Setenv(envAllowReadableKey, tc.allow)
			rec := capture.Default(t)
			doors := openDoors{}
			err := checkKeyReach(t.Context(), &appConfig{keyFile: key}, worker{200001, 200001}, doors)
			if got := len(doors[health.DataReachWide().Name]) == 1; got != tc.warned {
				t.Errorf("open doors = %v, want the key: %t", doors, tc.warned)
			}
			if got := errors.Is(err, errKeyReadable); got != tc.refused || (err != nil) != tc.refused {
				t.Errorf("checkKeyReach() = %v, want a refusal: %t", err, tc.refused)
			}
			const refusal, warning = "github app key refused", "every run can read the github app key"
			if n := rec.CountLevel(slog.LevelError, refusal); (n == 1) != tc.refused {
				t.Errorf("%q lines = %d, want one: %t", refusal, n, tc.refused)
			}
			if n := rec.CountLevel(slog.LevelWarn, warning); (n == 1) != tc.warned {
				t.Errorf("%q lines = %d, want one: %t", warning, n, tc.warned)
			}
			if !tc.refused && !tc.warned && len(rec.Messages()) != 0 {
				t.Errorf("a key no run can read logged %v, want nothing", rec.Messages())
			}
			if tc.refused {
				path, _ := rec.AttrValueExact(refusal, "path")
				hint, _ := rec.AttrValueExact(refusal, "hint")
				if path != key || !strings.Contains(hint, "chmod 0400") || !strings.Contains(hint, envAllowReadableKey) {
					t.Errorf("the refusal names %q with the hint %q, want the file, the fix and the setting", path, hint)
				}
			}
		})
	}
}

// TestAppPass_ARunThatCanReadTheKeyDoesNotStart: a key only one repository's
// number may read passes the start's try, and that repository alone does not
// run, before a token is asked for.
func TestAppPass_ARunThatCanReadTheKeyDoesNotStart(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to give the key to another group")
	}
	useRoots(t)
	key := filepath.Join(workerRoot(t), "app.pem")
	mustWrite(t, key)
	old := newWorker
	t.Cleanup(func() { newWorker = old })
	newWorker = func(uid uint32) worker { return worker{uid, uid} }
	f := newStopFake(t, func(l *launch) runResult {
		if got, ok := discoveryList(l); ok {
			return got
		}
		return runResult{outcome: runComplete}
	}, nil)
	f.d.discovery = worker{200000, 200000}
	f.d.app.keyFile, f.d.app.keyShared = key, false
	for _, tc := range []struct {
		name  string
		group int
		want  string
	}{
		{"its group", 200001, resultStartFailed},
		{"another's group", 200002, resultComplete},
	} {
		if err := errors.Join(os.Chown(key, 0, tc.group), os.Chmod(key, 0o440)); err != nil {
			t.Fatal(err)
		}
		if err := checkKeyReach(t.Context(), f.d.app, f.d.discovery, openDoors{}); err != nil {
			t.Fatalf("checkKeyReach() of a key of group %d = %v, want nil", tc.group, err)
		}
		rec := capture.Default(t)
		j := newJob("interval", nil, nil)
		f.d.execute(t.Context(), t.Context().Done(), j)
		<-j.Result()
		if got := requireRecordAttr(t, requireSingle(t, rec, slog.LevelInfo, repositoryFinishedMsg), keyResult).String(); got != tc.want {
			t.Errorf("a repository whose key belongs to %s finished %s, want %s", tc.name, got, tc.want)
		}
	}
}

// TestCheckKeyReach_RefusesWhatItCannotTell: a child that gives no answer
// stops the start, whatever the setting says; token mode asks none.
func TestCheckKeyReach_RefusesWhatItCannotTell(t *testing.T) {
	app := &appConfig{keyFile: "/nonexistent/app.pem"}
	if err := checkKeyReach(t.Context(), nil, worker{200001, 200001}, openDoors{}); err != nil {
		t.Errorf("checkKeyReach() in token mode = %v, want nil", err)
	}
	t.Setenv(envAllowReadableKey, "true")
	workerRoot(t)
	workerEnv = append(slices.Clip(workerEnv), "DRS_TEST_HANG=1")
	uid, gid := testWorker(t)
	if int(uid) == os.Geteuid() {
		uid++ // a UID this user may not become
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := checkKeyReach(ctx, app, worker{uid, gid}, openDoors{}); err == nil {
		t.Error("checkKeyReach() with a child that never answers = nil, want an error")
	}
}

// TestCanUse_AnswersForItsOwnUID: the subcommand's exit code is what its own
// UID can open, and root, whose answer says nothing about a run, is refused.
func TestCanUse_AnswersForItsOwnUID(t *testing.T) {
	root := workerRoot(t)
	uid, gid := testWorker(t)
	open, closed := filepath.Join(root, "open"), filepath.Join(root, "closed")
	for path, mode := range map[string]os.FileMode{open: 0o444, closed: 0} {
		mustWrite(t, path)
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
	}
	code := func(uid, gid uint32, args ...string) int {
		t.Helper()
		cmd, _, err := asWorker(t.Context(), uid, gid, append([]string{"can"}, args...)...)
		if err != nil {
			t.Fatal(err)
		}
		err = cmd.Run()
		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			return exit.ExitCode()
		}
		if err != nil {
			t.Fatal(err)
		}
		return 0
	}
	if got := code(uid, gid, "read", open); got != 0 {
		t.Errorf("can read of an open file exits %d, want 0", got)
	}
	if got := code(uid, gid, "read", closed); got != workerCannot {
		t.Errorf("can read of a closed file exits %d, want %d", got, workerCannot)
	}
	if got := code(uid, gid, "read", filepath.Join(root, "missing")); got != 1 {
		t.Errorf("can read of a missing file exits %d, want 1: it says nothing about its rights", got)
	}
	if got := code(uid, gid); got != workerRefused {
		t.Errorf("can read of nothing exits %d, want %d", got, workerRefused)
	}
	writable, shut := filepath.Join(root, "writable"), filepath.Join(root, "shut")
	for path, mode := range map[string]os.FileMode{writable: 0o777, shut: 0o555} {
		if err := errors.Join(os.Mkdir(path, 0o700), os.Chmod(path, mode)); err != nil {
			t.Fatal(err)
		}
	}
	if got := code(uid, gid, "write", writable); got != 0 {
		t.Errorf("can write into an open folder exits %d, want 0", got)
	}
	if got := code(uid, gid, "write", shut); got != workerCannot {
		t.Errorf("can write into a closed folder exits %d, want %d", got, workerCannot)
	}
	if got := code(uid, gid, "delete", writable); got != workerRefused {
		t.Errorf("can delete exits %d, want %d", got, workerRefused)
	}
	if os.Geteuid() == 0 {
		if got := code(0, 0, "read", open); got != workerRefused {
			t.Errorf("can read as root exits %d, want %d", got, workerRefused)
		}
	}
}
