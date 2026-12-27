package main

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"github.com/cplieger/go/slogx/capture"
)

// TestAppPass_AFullPassRemovesTheStateOfARepositoryGoneFromTheInstallation:
// after a good discovery, an empty one included, and the installation's
// whole list, the state of a repository the UID table holds is removed once
// the list lacks it and GitHub confirms it gone by its ID; its UID stays
// retired. One the list misses but GitHub still serves keeps its state, so
// does a token-mode row, which no ID keys, and a scoped pass removes nothing.
func TestAppPass_AFullPassRemovesTheStateOfARepositoryGoneFromTheInstallation(t *testing.T) {
	const goneID, missedID = 9999, 8888
	for _, tc := range []struct {
		name, list    string
		repos         []string
		removed, isOK bool
		result        string
	}{
		{"a full pass", `["` + testRepo + `"]`, nil, true, true, resultComplete},
		{"an empty discovery", `[]`, nil, true, true, resultDiscoveryEmpty},
		{"a scoped pass", "", []string{testRepo}, false, true, resultComplete},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useRoots(t)
			rec := capture.Default(t)
			f := newStopFake(t, func(l *launch) runResult {
				if l.report == discoveredFile {
					return runResult{outcome: runComplete, report: []byte(tc.list)}
				}
				return runResult{outcome: runComplete}
			}, nil)
			f.revoked.unlisted = map[int64]bool{missedID: true}
			uidFor := func(id int64, name string) uint32 {
				var uid uint32
				if err := f.d.gate.do(t.Context(), func(ctx context.Context) error {
					var err error
					uid, err = f.d.uids.uidFor(ctx, id, name)
					return err
				}); err != nil {
					t.Fatal(err)
				}
				return uid
			}
			folder := func(uid uint32) string { return filepath.Join(repoStateRoot, strconv.FormatUint(uint64(uid), 10)) }
			uidFor(testRepoID, testRepo)
			gone, missed := uidFor(goneID, "owner/gone"), uidFor(missedID, "owner/missed")
			uidFor(6666, "owner/long-gone") // no folder left: GitHub is not asked
			tokenRow := uidFor(0, "owner/token-mode")
			for _, uid := range []uint32{gone, missed, tokenRow} {
				if err := os.Mkdir(folder(uid), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			j := newJob("external", tc.repos, nil)
			f.d.execute(t.Context(), t.Context().Done(), j)
			if out := <-j.Result(); out.OK != tc.isOK {
				t.Errorf("pass = %+v, want ok %t", out, tc.isOK)
			}
			if got := requireRecordAttr(t, requireSingle(t, rec, slog.LevelInfo, runFinishedMsg), "result").String(); got != tc.result {
				t.Errorf("run finished result = %q, want %s", got, tc.result)
			}
			_, err := os.Lstat(folder(gone))
			if removed := errors.Is(err, fs.ErrNotExist); removed != tc.removed {
				t.Errorf("the gone repository's folder removed: %t (%v), want %t", removed, err, tc.removed)
			}
			if _, err := os.Lstat(folder(missed)); err != nil {
				t.Errorf("the folder of a repository the list missed and GitHub still serves: %v, want it kept", err)
			}
			if _, err := os.Lstat(folder(tokenRow)); err != nil {
				t.Errorf("the folder of a token-mode row: %v, want it kept", err)
			}
			if r, found := findRecord(rec, "repository state removed"); found != tc.removed || found && requireRecordAttr(t, r, "repository").String() != "owner/gone" {
				t.Errorf("removal record found: %t, want %t, naming owner/gone", found, tc.removed)
			}
			if want := map[bool]int32{true: 2, false: 0}[tc.removed]; f.reads.Load() != want {
				t.Errorf("repository reads by ID = %d, want %d: one for each unlisted repository with a folder", f.reads.Load(), want)
			}
			if got := uidFor(goneID, "owner/gone"); got != gone {
				t.Errorf("the gone repository's UID = %d after the pass, want %d kept", got, gone)
			}
			if got := uidFor(7777, "owner/new"); got <= missed+1 {
				t.Errorf("a new repository's UID = %d, want one past %d: a removed repository's UID stays retired", got, missed+1)
			}
		})
	}
}

// TestPass_AContainedRepositoryRunsLastUntilItRunsComplete: in both modes,
// a contained run's repository is recorded by its UID before drs halts;
// later passes run the recorded repositories after the others, oldest
// containment first, so one that keeps halting drs moves behind a repaired
// one, and take one off once it runs complete; a failed run keeps it.
func TestPass_AContainedRepositoryRunsLastUntilItRunsComplete(t *testing.T) {
	for _, app := range []bool{true, false} {
		t.Run(map[bool]string{true: "App mode", false: "token mode"}[app], func(t *testing.T) { testContainedRunsLast(t, app) })
	}
}

func testContainedRunsLast(t *testing.T, app bool) {
	const other, third = "owner/other", "owner/third"
	ids := map[string]int64{testRepo: testRepoID, other: 4202, third: 4203}
	// pass runs a full pass of the three on a daemon of its own (a contained
	// run halts one) over shared, the one state folder, whose UID table each
	// daemon loads from disk as a restart does, each run ending as outcomes
	// says (complete when it says nothing), and returns the run order. The
	// UIDs go out in the order the repositories first run: testRepo 200001,
	// other 200002, third 200003.
	shared := useRoots(t)
	pass := func(t *testing.T, outcomes map[string]runOutcome) (order []string) {
		t.Helper()
		f := newStopFake(t, func(l *launch) runResult {
			if l.report == discoveredFile {
				return runResult{outcome: runComplete, report: []byte(`["` + testRepo + `","` + other + `","` + third + `"]`)}
			}
			order = append(order, l.repos...)
			if o, ok := outcomes[l.repos[0]]; ok {
				return runResult{outcome: o, exitCode: 1, err: errNotProvenGone}
			}
			return runResult{outcome: runComplete}
		}, nil)
		f.revoked.repos = ids
		stateRoot = shared
		uids, err := loadUIDTable(t.Context(), uidTablePath(), uidRange{200000, 200999}, keepState)
		if err != nil {
			t.Fatal(err)
		}
		f.d.uids = uids
		if !app {
			f.d.app = nil
		}
		j := newJob("interval", nil, nil)
		f.d.execute(t.Context(), t.Context().Done(), j)
		<-j.Result()
		return order
	}
	recorded := func(t *testing.T) []uint32 {
		t.Helper()
		got, err := readContained(t.Context(), containedPath())
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	rec := capture.Default(t)
	steps := []struct {
		outcomes map[string]runOutcome
		order    []string
		record   []uint32
	}{
		{map[string]runOutcome{testRepo: runContained}, []string{testRepo}, []uint32{200001}},
		{map[string]runOutcome{other: runContained}, []string{other}, []uint32{200001, 200002}},
		{map[string]runOutcome{testRepo: runContained}, []string{third, testRepo}, []uint32{200002, 200001}},
		{map[string]runOutcome{testRepo: runFailed}, []string{third, other, testRepo}, []uint32{200001}},
		{nil, []string{other, third, testRepo}, []uint32{}},
	}
	for i, s := range steps {
		if order := pass(t, s.outcomes); !slices.Equal(order, s.order) || !slices.Equal(recorded(t), s.record) {
			t.Fatalf("pass %d: order %q, record %v; want %q and %v", i+1, order, recorded(t), s.order, s.record)
		}
	}
	if n := countRecords(rec, slog.LevelInfo, "repositories whose last run was contained run last"); n != 4 {
		t.Errorf("run-last records = %d, want one for each pass after the first containment", n)
	}
	if _, found := findRecord(rec, "contained record not read; the repositories run in their usual order"); found {
		t.Error("a missing or readable record was reported unreadable")
	}
}

// TestContainedRecord: a record drs cannot read as one is refused and then
// replaced at the next containment, with a warning; a record it cannot read
// at all (here, one it may not open) is kept.
func TestContainedRecord(t *testing.T) {
	for _, bad := range []string{"{", "null", "{}", `{"uids":null}`, `{"uids":[0]}`, `{"uids":[-1]}`, `{"uids":"a"}`, `{"ids":[200001]}`} {
		useRoots(t)
		if err := os.WriteFile(containedPath(), []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		if got, err := readContained(t.Context(), containedPath()); !errors.Is(err, errContainedUnreadable) {
			t.Errorf("readContained(%s) = %v, %v; want errContainedUnreadable", bad, got, err)
		}
		rec := capture.Default(t)
		if err := markContained(t.Context(), containedPath(), 200001, true); err != nil {
			t.Fatalf("markContained over %s: %v", bad, err)
		}
		if got, err := readContained(t.Context(), containedPath()); err != nil || !slices.Equal(got, []uint32{200001}) {
			t.Errorf("record after a containment over %s = %v, %v; want [200001]", bad, got, err)
		}
		requireSingle(t, rec, slog.LevelWarn, "replacing the contained record drs cannot read")
	}
	if os.Geteuid() == 0 {
		t.Skip("root opens a file of mode 0000")
	}
	useRoots(t)
	if err := markContained(t.Context(), containedPath(), 200001, true); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(containedPath(), 0); err != nil {
		t.Fatal(err)
	}
	if err := markContained(t.Context(), containedPath(), 200002, true); err == nil {
		t.Error("markContained over a record it cannot open = nil, want the read's error")
	}
	if err := os.Chmod(containedPath(), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := readContained(t.Context(), containedPath()); err != nil || !slices.Equal(got, []uint32{200001}) {
		t.Errorf("record = %v, %v; want [200001] kept", got, err)
	}
}

// countRecords is how many records at level carry message.
func countRecords(rec *capture.Recorder, level slog.Level, message string) int {
	n := 0
	for _, r := range rec.Records() {
		if r.Level == level && r.Message == message {
			n++
		}
	}
	return n
}
