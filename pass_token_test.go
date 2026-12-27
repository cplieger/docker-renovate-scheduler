package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cplieger/forgeapi/v3"
	"github.com/cplieger/go/scheduler/v3/trigger"
	"github.com/cplieger/go/slogx/capture"
)

// tokenFake is a token-mode daemon whose runs record their launches and run
// script, a discovery run writing list first, and whose workers record the
// UIDs they are given. A request to a platform fails the test: token mode
// reads none.
type tokenFake struct {
	d        *daemon
	mu       sync.Mutex
	launches []launch
	uids     []uint32
}

func newTokenFake(t *testing.T, list, script string) *tokenFake {
	t.Helper()
	f := &tokenFake{}
	f.d, _ = newBareDaemon(t, func(l *launch) []string {
		f.mu.Lock()
		f.launches = append(f.launches, *l)
		f.mu.Unlock()
		run := script
		if l.report == discoveredFile {
			run = fmt.Sprintf(`printf '%%s' '%s' > "$TMPDIR/%s"; %s`, list, discoveredFile, script)
		}
		return []string{"/bin/sh", "-c", run}
	})
	f.d.sourceOpts = []forgeapi.Option{forgeapi.WithWireTransport(handlerTransport(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("token mode sent %s %s, want no platform request", r.Method, r.URL)
		w.WriteHeader(http.StatusTeapot)
	}))}
	asWorker := newWorker
	newWorker = func(uid uint32) worker {
		f.mu.Lock()
		f.uids = append(f.uids, uid)
		f.mu.Unlock()
		return asWorker(uid)
	}
	t.Cleanup(func() { newWorker = asWorker })
	return f
}

// run executes j and returns its result.
func (f *tokenFake) run(t *testing.T, j *trigger.Job[runPayload]) trigger.Result {
	t.Helper()
	f.d.execute(t.Context(), t.Context().Done(), j)
	return <-j.Result()
}

// repositories is each launch's RENOVATE_REPOSITORIES, "" for none.
func (f *tokenFake) repositories() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	got := make([]string, 0, len(f.launches))
	for _, l := range f.launches {
		got = append(got, lookupEnv(l.env, "RENOVATE_REPOSITORIES"))
	}
	return got
}

// TestTokenPass_RunsEachRepositoryAsItsOwnUID: a full pass in token mode runs
// discovery on the operator's settings, then each discovered repository once,
// whatever its case, as a UID of its own keyed by its name, with its entry
// whole and the operator's token; the pass's record counts the repositories
// and a complete pass writes the completed stamp. No platform is read.
func TestTokenPass_RunsEachRepositoryAsItsOwnUID(t *testing.T) {
	useRoots(t)
	rec := capture.Default(t)
	t.Setenv(envRenovateToken, "operator-token")
	object := `{"repository":"group/other","labels":["x"]}`
	f := newTokenFake(t, `["Group/Repo",`+object+`,"group/repo"]`, "exit 0")

	if out := f.run(t, newJob("interval", nil, nil)); !out.OK {
		t.Fatalf("pass ok = false (reason %q), want both repositories run", out.Reason)
	}
	if got, want := f.repositories(), []string{"", `["Group/Repo"]`, "[" + object + "]"}; !slices.Equal(got, want) {
		t.Fatalf("runs' RENOVATE_REPOSITORIES = %q, want discovery, then each repository's entry whole once", got)
	}
	if want := []string{renovateCmd, "--redis-url=", "--delete-config-file=false", "--delete-additional-config-file=false", "--write-discovered-repos=" + f.d.discovery.path("run") + "/" + discoveredFile}; !slices.Equal(f.launches[0].args, want) {
		t.Errorf("discovery run arguments = %q, want %q: the operator's settings choose what it lists", f.launches[0].args, want)
	}
	for i, l := range f.launches {
		if got := lookupEnv(l.env, envRenovateToken); got != "operator-token" {
			t.Errorf("run %d token = %q, want the operator's", i, got)
		}
		if i == 0 {
			continue
		}
		if slices.Contains(l.args, "--autodiscover=false") || lookupEnv(l.env, envAutodiscoverFilter) != autodiscoverFilterFor(l.repos[0]) {
			t.Errorf("run %d: arguments %q, filter %s; want the operator's autodiscover narrowed to %s", i, l.args, lookupEnv(l.env, envAutodiscoverFilter), l.repos[0])
		}
	}
	if !slices.Equal(f.uids, []uint32{200001, 200002}) {
		t.Errorf("repository UIDs = %v, want a UID of its own for each repository, 200001 and 200002", f.uids)
	}
	if got := f.d.uids.rows; len(got) != 2 || got[0] != (uidRow{Name: "Group/Repo", UID: 200001}) || got[1] != (uidRow{Name: "group/other", UID: 200002}) {
		t.Errorf("UID table rows = %+v, want each repository by name with no ID", got)
	}
	if n := rec.CountLevel(slog.LevelInfo, repositoryFinished); n != 2 {
		t.Errorf("%q records = %d, want one per repository", repositoryFinished, n)
	}
	finished := requireSingle(t, rec, slog.LevelInfo, runFinishedMsg)
	for key, want := range map[string]int64{"repositories": 2, "complete": 2} {
		if got := requireRecordAttr(t, finished, key).Int64(); got != want {
			t.Errorf("run finished %s = %d, want %d", key, got, want)
		}
	}
	if _, known := f.d.completed.Last(); !known {
		t.Error("no completed stamp, want one for a complete full pass")
	}
}

// TestTokenPass_AScopedRunRunsEachNameOnce: a trigger's names run without
// discovery, each once whatever its case, and a name keeps its UID from one
// pass to the next.
func TestTokenPass_AScopedRunRunsEachNameOnce(t *testing.T) {
	useRoots(t)
	f := newTokenFake(t, "", "exit 0")
	if out := f.run(t, newJob("external", []string{"a/b", "A/B", "c/d"}, nil)); !out.OK {
		t.Fatalf("run ok = false (reason %q), want both names run", out.Reason)
	}
	if out := f.run(t, newJob("external", []string{"A/b"}, nil)); !out.OK {
		t.Fatalf("second run ok = false (reason %q)", out.Reason)
	}
	if got, want := f.repositories(), []string{`["a/b"]`, `["c/d"]`, `["A/b"]`}; !slices.Equal(got, want) {
		t.Errorf("runs' RENOVATE_REPOSITORIES = %q, want %q and no discovery", got, want)
	}
	if !slices.Equal(f.uids, []uint32{200001, 200002, 200001}) {
		t.Errorf("repository UIDs = %v, want a/b's 200001 again in the second run", f.uids)
	}
}

// TestTokenPass_DiscoveryDecidesThePass: in token mode too an empty list
// passes with no repository run and no completed stamp, and a failed
// discovery run fails the pass.
func TestTokenPass_DiscoveryDecidesThePass(t *testing.T) {
	for _, tc := range []struct {
		name, script, result string
		ok                   bool
	}{
		{"an empty list", "exit 0", resultDiscoveryEmpty, true},
		{"a failed run", "exit 1", resultDiscoveryFailed, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useRoots(t)
			rec := capture.Default(t)
			f := newTokenFake(t, `[]`, tc.script)
			if out := f.run(t, newJob("interval", nil, nil)); out.OK != tc.ok {
				t.Errorf("pass ok = %v (reason %q), want %v", out.OK, out.Reason, tc.ok)
			}
			if got := f.repositories(); len(got) != 1 || got[0] != "" {
				t.Errorf("runs' RENOVATE_REPOSITORIES = %q, want the discovery run alone", got)
			}
			if got := requireRecordAttr(t, requireSingle(t, rec, slog.LevelInfo, runFinishedMsg), "result").String(); got != tc.result {
				t.Errorf("run finished result = %q, want %s", got, tc.result)
			}
			if _, known := f.d.completed.Last(); known {
				t.Error("the completed stamp was written, want none: no repository ran")
			}
		})
	}
}

// TestTokenPass_KeepsTheStateOfARepositoryDiscoveryNoLongerLists: token mode
// cannot ask a platform whether a repository is gone, so a full pass keeps
// the state of one its list lacks, and its UID.
func TestTokenPass_KeepsTheStateOfARepositoryDiscoveryNoLongerLists(t *testing.T) {
	useRoots(t)
	rec := capture.Default(t)
	f := newTokenFake(t, `["`+testRepo+`"]`, "exit 0")
	var unlisted uint32
	if err := f.d.gate.do(t.Context(), func(ctx context.Context) error {
		if _, err := f.d.uids.uidFor(ctx, 0, testRepo); err != nil {
			return err
		}
		var err error
		unlisted, err = f.d.uids.uidFor(ctx, 0, "owner/unlisted")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join(repoStateRoot, strconv.FormatUint(uint64(unlisted), 10))
	if err := os.Mkdir(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	if out := f.run(t, newJob("interval", nil, nil)); !out.OK {
		t.Fatalf("pass ok = false (reason %q)", out.Reason)
	}
	if got := f.repositories(); !slices.Equal(got, []string{"", `["` + testRepo + `"]`}) {
		t.Errorf("runs' RENOVATE_REPOSITORIES = %q, want discovery and the listed repository", got)
	}
	if _, err := os.Lstat(folder); err != nil {
		t.Errorf("owner/unlisted's folder after a pass that does not list it: %v, want it kept", err)
	}
	if _, found := findRecord(rec, "repository state removed"); found {
		t.Error("token mode removed a repository's state")
	}
	if uid, ok := f.d.uids.lookup(0, "owner/unlisted"); !ok || uid != unlisted {
		t.Errorf("owner/unlisted's UID = %d, %v; want %d kept", uid, ok, unlisted)
	}
}

// TestPass_BeginsWithWhatTheLastOneHadNoTimeFor: a full pass the deadline
// ends leaves the repositories it cut or never reached to the start of the
// next full pass, so none waits for ever; a scoped pass in between changes
// nothing, and a contained repository still runs last.
func TestPass_BeginsWithWhatTheLastOneHadNoTimeFor(t *testing.T) {
	useRoots(t)
	synctest.Test(t, func(t *testing.T) {
		d, _ := newBareDaemon(t, nil)
		d.timeout = 35 * time.Minute
		var order []string
		took := 10 * time.Minute
		d.runOnce = func(ctx context.Context, timeout time.Duration, _ string, l *launch, _ runCommand) runResult {
			if l.report == discoveredFile {
				return runResult{outcome: runComplete, report: []byte(`["o/a","o/b","o/c","o/d","o/e"]`)}
			}
			order = append(order, l.repos[0])
			time.Sleep(min(took, timeout))
			if timeout < took {
				return runResult{outcome: runTimedOut, exitCode: noExitCode}
			}
			return runResult{outcome: runComplete}
		}
		pass := func(repos ...string) string {
			order = nil
			j := newJob("interval", repos, nil)
			d.execute(t.Context(), t.Context().Done(), j)
			<-j.Result()
			return strings.Join(order, " ")
		}
		if got := pass(); got != "o/a o/b o/c o/d" {
			t.Fatalf("the first pass ran %s, want o/a o/b o/c and o/d, which its deadline cut", got)
		}
		if got := pass("o/b"); got != "o/b" {
			t.Fatalf("the scoped pass ran %s, want o/b", got)
		}
		if got := pass(); got != "o/e o/d o/a o/b" {
			t.Errorf("the second pass ran %s, want o/e, then o/d, which was cut, then o/a o/b", got)
		}
		took = time.Minute
		if got := pass(); got != "o/c o/b o/a o/d o/e" {
			t.Errorf("the third pass ran %s, want o/c, then o/b, which was cut", got)
		}
		if got := pass(); got != "o/a o/b o/c o/d o/e" {
			t.Errorf("after a pass that ended in time the next ran %s, want the usual order", got)
		}
	})
}

// TestPass_NamesEachSettingItReplacesOncePerPass: a pass warns once for each
// setting drs replaces on its runs that the runs' environment sets, the
// config-file deletes, and a full pass, whose discovery obeys the
// autodiscoverFilter, says so once without a warning.
func TestPass_NamesEachSettingItReplacesOncePerPass(t *testing.T) {
	for _, tc := range []struct {
		name    string
		repos   []string
		filters int
	}{
		{"a full pass", nil, 1},
		{"a scoped pass", []string{"a/b", "c/d"}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useRoots(t)
			t.Setenv("RENOVATE_DELETE_CONFIG_FILE", "true")
			t.Setenv("RENOVATE_DELETE_ADDITIONAL_CONFIG_FILE", "true")
			t.Setenv(envAutodiscoverFilter, `["org/*"]`)
			rec := capture.Default(t)
			f := newTokenFake(t, `["a/b","c/d"]`, "exit 0")
			if out := f.run(t, newJob("interval", tc.repos, nil)); !out.OK {
				t.Fatalf("pass ok = false (reason %q)", out.Reason)
			}
			var got []string
			for _, r := range rec.Records() {
				if r.Level == slog.LevelWarn && r.Message == "drs replaces this setting on the pass's runs" {
					got = append(got, requireRecordAttr(t, r, "setting").String())
				}
			}
			if want := []string{"RENOVATE_DELETE_CONFIG_FILE", "RENOVATE_DELETE_ADDITIONAL_CONFIG_FILE"}; !slices.Equal(got, want) {
				t.Errorf("replaced-setting warnings = %q, want %q, once each", got, want)
			}
			if n := rec.CountLevel(slog.LevelInfo, "discovery uses this filter; each repository's run gets one that names it alone"); n != tc.filters {
				t.Errorf("lines on the discovery filter = %d, want %d", n, tc.filters)
			}
		})
	}
}

// TestCheckRenovateEnv: drs refuses Renovate's local platform in its own
// environment and warns, by name, when that environment sets
// writeDiscoveredRepos; it starts otherwise.
func TestCheckRenovateEnv(t *testing.T) {
	t.Setenv(envRenovatePlatform, "local")
	if err := checkRenovateEnv(); err == nil || err.Error() != errLocalPlatformText {
		t.Errorf("checkRenovateEnv() with the local platform = %v, want the refusal", err)
	}
	t.Setenv(envRenovatePlatform, "gitlab")
	t.Setenv(envWriteDiscovered, "/data/repos.json")
	rec := capture.Default(t)
	if err := checkRenovateEnv(); err != nil {
		t.Errorf("checkRenovateEnv() = %v, want nil", err)
	}
	if got := requireRecordAttr(t, requireSingle(t, rec, slog.LevelWarn, "drs sets this setting itself: its discovery run writes the list, then every listed repository runs"), "setting").String(); got != envWriteDiscovered {
		t.Errorf("the warning names %q, want %s", got, envWriteDiscovered)
	}
}
