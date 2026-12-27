package main

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cplieger/forgeapi/v3"
	"github.com/cplieger/go/slogx/capture"
)

// stopFake is an App-mode daemon whose runs answer through run, and whose
// GitHub counts the installation list requests, the repository token
// requests and the repository reads by ID it answers.
type stopFake struct {
	d                      *daemon
	revoked                *revokedTokens
	lists, repoMint, reads atomic.Int32
}

func newStopFake(t *testing.T, run func(l *launch) runResult, onRequest func(r *http.Request, body []byte)) *stopFake {
	t.Helper()
	f := &stopFake{}
	f.d, _ = newBareDaemon(t, nil)
	f.revoked = useFakeGitHub(t, f.d, testInstallation, func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, http.StatusCreated, tokenBody()) })
	f.d.installationID = testInstallation
	f.d.sourceOpts = append(f.d.sourceOpts, forgeapi.WithRetries(0), forgeapi.WithWireTransport(handlerTransport(func(w http.ResponseWriter, r *http.Request) {
		body := readBody(r)
		if r.URL.Path == "/installation/repositories" {
			f.lists.Add(1)
		}
		if strings.HasPrefix(r.URL.Path, "/repositories/") {
			f.reads.Add(1)
		}
		if bytes.Contains(body, []byte("repository_ids")) {
			f.repoMint.Add(1)
		}
		if onRequest != nil {
			onRequest(r, body)
		}
		fakeAnswer(f.revoked, w, r, body)
	})))
	f.d.runOnce = func(_ context.Context, _ time.Duration, _ string, l *launch, _ runCommand) runResult {
		return run(l)
	}
	return f
}

// discoveryList answers a discovery run with its list of testRepo.
func discoveryList(l *launch) (runResult, bool) {
	if l.report == discoveredFile {
		return runResult{outcome: runComplete, report: []byte(`["` + testRepo + `"]`)}, true
	}
	return runResult{}, false
}

// TestAppPass_ADiscoveryRunsOwnFailureIsItsResult: a discovery run that
// could not start or ran out of time ends the pass with that result and
// its reason, naming the limit that cut it, not as a missing list.
func TestAppPass_ADiscoveryRunsOwnFailureIsItsResult(t *testing.T) {
	for _, tc := range []struct {
		name, result, reason string
		outcome              runOutcome
		timeout              time.Duration
	}{
		{"timed out at its cap", resultTimedOut, "failed: run exceeded RUN_REPO_TIMEOUT (15m0s)", runTimedOut, time.Hour},
		{"timed out at RUN_TIMEOUT", resultTimedOut, "failed: run exceeded RUN_TIMEOUT (10m0s)", runTimedOut, 10 * time.Minute},
		{"not started", resultStartFailed, failureReason(runStartFailed, "", 0), runStartFailed, time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useRoots(t)
			rec := capture.Default(t)
			f := newStopFake(t, func(*launch) runResult { return runResult{outcome: tc.outcome, exitCode: noExitCode} }, nil)
			f.d.timeout = tc.timeout
			j := newJob("interval", nil, nil)
			f.d.execute(t.Context(), t.Context().Done(), j)
			if out := <-j.Result(); out.OK || out.Reason != tc.reason {
				t.Errorf("pass = %+v, want reason %q", out, tc.reason)
			}
			if got := requireRecordAttr(t, requireSingle(t, rec, slog.LevelInfo, runFinishedMsg), "result").String(); got != tc.result {
				t.Errorf("run finished result = %q, want %s", got, tc.result)
			}
			if n := f.lists.Load(); n != 0 {
				t.Errorf("installation list requests = %d, want none", n)
			}
		})
	}
}

// TestAppPass_TheDeadlineEndsThePassBeforeItsNextStep: RUN_TIMEOUT passing
// during a step ends the pass timed_out before the next one, never as a
// failure of that next step: after the discovery run no list is requested,
// after a repository's local setup no token is minted, and after its mint
// no run starts and the token is revoked.
func TestAppPass_TheDeadlineEndsThePassBeforeItsNextStep(t *testing.T) {
	for _, tc := range []struct {
		name, left       string
		lists, repoMints int32
		during           string
	}{
		{"the listing token's mint", "[]", 0, 0, "listing"},
		{"the discovery run", "[" + testRepo + "]", 0, 0, "discovery"},
		{"a repository's setup", "[" + testRepo + "]", 1, 0, "setup"},
		{"a repository's mint", "[" + testRepo + "]", 1, 1, "mint"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useRoots(t)
			synctest.Test(t, func(t *testing.T) {
				rec := capture.Default(t)
				const timeout = 10 * time.Minute
				past := func() { time.Sleep(timeout + time.Second) }
				var runs atomic.Int32
				f := newStopFake(t, func(l *launch) runResult {
					res, discovery := discoveryList(l)
					if !discovery {
						runs.Add(1)
						return runResult{outcome: runComplete}
					}
					if tc.during == "discovery" {
						past()
					}
					return res
				}, func(r *http.Request, body []byte) {
					listing := r.Method == http.MethodPost && !bytes.Contains(body, []byte("repository_ids"))
					if tc.during == "mint" && bytes.Contains(body, []byte("repository_ids")) || tc.during == "listing" && listing {
						past()
					}
				})
				if tc.during == "setup" {
					inner := newWorker
					newWorker = func(uid uint32) worker { past(); return inner(uid) }
					t.Cleanup(func() { newWorker = inner })
				}
				f.d.timeout = timeout
				j := newJob("interval", nil, nil)
				f.d.execute(t.Context(), t.Context().Done(), j)
				if out := <-j.Result(); out.OK || out.Reason != "failed: run exceeded RUN_TIMEOUT (10m0s)" {
					t.Errorf("pass = %+v, want timed out at RUN_TIMEOUT", out)
				}
				if got := requireRecordAttr(t, requireSingle(t, rec, slog.LevelError, "renovate pass ran out of time"), "repos_left").String(); got != tc.left {
					t.Errorf("repos_left = %s, want %s", got, tc.left)
				}
				if l, m := f.lists.Load(), f.repoMint.Load(); l != tc.lists || m != tc.repoMints || runs.Load() != 0 {
					t.Errorf("list requests %d, repository mints %d, runs %d; want %d, %d and none", l, m, runs.Load(), tc.lists, tc.repoMints)
				}
				if n := len(f.revoked.got()); n != int(1+tc.repoMints) {
					t.Errorf("revokes = %d, want the listing token's and each repository token minted", n)
				}
				if _, found := findRecord(rec, "repository state folder preflight failed"); found {
					t.Error("the deadline was logged as a preflight failure")
				}
			})
		})
	}
}

// TestAppPass_AShutdownBeforeAGitHubCallSendsNone: a shutdown that comes
// during the listing token's mint sends no installation list request, and
// one during a repository's local setup mints no token for it.
func TestAppPass_AShutdownBeforeAGitHubCallSendsNone(t *testing.T) {
	for _, tc := range []struct {
		name       string
		lists      int32
		inListMint bool
	}{
		{"during the listing mint", 0, true},
		{"during a repository's setup", 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useRoots(t)
			shutdown := make(chan struct{})
			begin := sync.OnceFunc(func() { close(shutdown) })
			f := newStopFake(t, func(l *launch) runResult {
				t.Errorf("run %q started, want none", l.repos)
				return runResult{outcome: runComplete}
			}, func(r *http.Request, body []byte) {
				if tc.inListMint && r.Method == http.MethodPost && !bytes.Contains(body, []byte("repository_ids")) {
					begin()
				}
			})
			if !tc.inListMint {
				inner := newWorker
				newWorker = func(uid uint32) worker { begin(); return inner(uid) }
				t.Cleanup(func() { newWorker = inner })
			}
			j := newJob("external", []string{testRepo}, nil)
			f.d.execute(t.Context(), shutdown, j)
			if out := <-j.Result(); out.OK || out.Reason != shutdownCancelReason {
				t.Errorf("pass = %+v, want cancelled by shutdown", out)
			}
			if l, m := f.lists.Load(), f.repoMint.Load(); l != tc.lists || m != 0 {
				t.Errorf("list requests %d, repository mints %d; want %d and none", l, m, tc.lists)
			}
		})
	}
}

// TestAppPass_TheTriggerIsJudgedAgainstItsFirstRun: a trigger's listed
// RENOVATE_REPOSITORIES reaches a full pass's discovery run, so drs names
// what it holds, and a scoped pass replaces it with its own names, so drs
// names nothing.
func TestAppPass_TheTriggerIsJudgedAgainstItsFirstRun(t *testing.T) {
	const passed = "a variable RUN_KEEP_ENV names is passed to renovate runs: each repository's code can read it"
	env := []string{`RENOVATE_REPOSITORIES=[{"repository":"` + testRepo + `","token":"` + testPAT + `"}]`}
	for _, tc := range []struct {
		name  string
		repos []string
		named bool
	}{
		{"a full pass", nil, true},
		{"a scoped pass", []string{testRepo}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useRoots(t)
			rec := capture.Default(t)
			f := newStopFake(t, func(l *launch) runResult {
				if res, discovery := discoveryList(l); discovery {
					return res
				}
				return runResult{outcome: runComplete}
			}, nil)
			f.d.keepEnv = []string{"RENOVATE_REPOSITORIES"}
			j := newJob("external", tc.repos, env)
			f.d.execute(t.Context(), t.Context().Done(), j)
			<-j.Result()
			_, named := findRecord(rec, passed)
			_, left := findRecord(rec, "renovate runs do not inherit these variables")
			if named != tc.named || left {
				t.Errorf("named as passed: %t, as left out: %t; want %t and false", named, left, tc.named)
			}
			if got := requireRecordAttr(t, requireSingle(t, rec, slog.LevelInfo, runFinishedMsg), "result").String(); got != resultComplete {
				t.Errorf("run finished result = %q, want complete", got)
			}
		})
	}
}
