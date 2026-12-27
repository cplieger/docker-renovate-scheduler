package main

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cplieger/forgeapi/v3"
	"github.com/cplieger/go/slogx/capture"
)

// TestAppPass_ADeadlineDuringAWaitCountsFromItsEnd: when RUN_TIMEOUT ends a
// rate-limit wait, the pass is a tolerated outage whose failures count from
// the wait's end, not from before it. RUN_TIMEOUT is shorter than forgeapi's
// one-hour cap on GitHub's stated wait, so the deadline, not the wait, ends it.
func TestAppPass_ADeadlineDuringAWaitCountsFromItsEnd(t *testing.T) {
	useRoots(t)
	synctest.Test(t, func(t *testing.T) {
		d, _ := newBareDaemon(t, nil)
		useFakeGitHub(t, d, testInstallation, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Retry-After", "7200")
			writeJSON(w, http.StatusTooManyRequests, `{"message":"You have exceeded a secondary rate limit"}`)
		}, forgeapi.WithRetries(0))
		d.installationID = testInstallation
		d.timeout = 30 * time.Minute
		start := time.Now()
		j := newJob("interval", nil, nil)
		d.execute(t.Context(), t.Context().Done(), j)
		if out := <-j.Result(); !out.OK || out.Reason != toleratedReason {
			t.Errorf("pass = %+v, want a tolerated outage", out)
		}
		if waited := d.failingSince.Sub(start); waited < d.timeout-time.Second {
			t.Errorf("failures count from %s after the start, want the wait's end, %s in", waited, d.timeout)
		}
	})
}

// TestAppPass_ShutdownDuringARepositorysMintStartsNoRun: a shutdown that
// comes while a repository's token is minted starts no run for it, and its
// token is still revoked.
func TestAppPass_ShutdownDuringARepositorysMintStartsNoRun(t *testing.T) {
	useRoots(t)
	f := newPassFake(t, "", nil, "exit 0")
	shutdown := make(chan struct{})
	begin := sync.OnceFunc(func() { close(shutdown) })
	f.d.sourceOpts = append(f.d.sourceOpts, forgeapi.WithWireTransport(handlerTransport(func(w http.ResponseWriter, r *http.Request) {
		body := readBody(r)
		if bytes.Contains(body, []byte("repository_ids")) {
			begin()
		}
		fakeAnswer(f.revoked, w, r, body)
	})))
	j := newJob("interval", nil, nil)
	f.d.execute(t.Context(), shutdown, j)
	if out := <-j.Result(); out.OK || out.Reason != shutdownCancelReason {
		t.Errorf("pass = %+v, want cancelled by shutdown", out)
	}
	if got := f.repositories(); !slices.Equal(got, []string{""}) {
		t.Errorf("runs' RENOVATE_REPOSITORIES = %q, want the discovery run alone", got)
	}
	if n := len(f.revoked.got()); n != 2 {
		t.Errorf("revokes = %d, want the listing token's and the unused repository token's", n)
	}
}

// TestAppPass_ARepositorysTokenFailureIsRecorded: a repository whose token
// GitHub refuses gets its own record, and the pass's counts hold it.
func TestAppPass_ARepositorysTokenFailureIsRecorded(t *testing.T) {
	useRoots(t)
	rec := capture.Default(t)
	f := newPassFake(t, "", nil, "exit 0")
	f.d.sourceOpts = append(f.d.sourceOpts, forgeapi.WithRetries(0), forgeapi.WithWireTransport(handlerTransport(func(w http.ResponseWriter, r *http.Request) {
		body := readBody(r)
		if bytes.Contains(body, []byte("repository_ids")) {
			writeJSON(w, http.StatusUnprocessableEntity, `{"message":"There is at least one repository that does not exist or is not accessible to the parent installation."}`)
			return
		}
		fakeAnswer(f.revoked, w, r, body)
	})))
	if out := f.run(t, newJob("interval", nil, nil)); out.OK || out.Reason != mintFailedReason {
		t.Errorf("pass = %+v, want the token failure", out)
	}
	repo := requireSingle(t, rec, slog.LevelInfo, repositoryFinished)
	if got, want := requireRecordAttr(t, repo, "repository").String()+" "+requireRecordAttr(t, repo, keyResult).String(), testRepo+" token_failed"; got != want {
		t.Errorf("repository record = %q, want %q", got, want)
	}
	if got := requireRecordAttr(t, requireSingle(t, rec, slog.LevelInfo, runFinishedMsg), "repositories").Int64(); got != 1 {
		t.Errorf("run finished repositories = %d, want 1", got)
	}
}

// TestAppPass_OneRefusedTokenDoesNotEndThePass: a repository GitHub refuses a
// token for, such as one the App left since the list, fails alone, and two in
// a row end the pass, since then the App itself is refused.
func TestAppPass_OneRefusedTokenDoesNotEndThePass(t *testing.T) {
	const missing, other = `"repository_ids":[42]`, `"repository_ids":[43]`
	for _, tc := range []struct {
		name    string
		refused []string
		want    string
	}{
		{"one", []string{missing}, "o/a=token_failed o/b=complete o/c=complete"},
		{"two in a row", []string{missing, other}, "o/a=token_failed o/b=token_failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useRoots(t)
			rec := capture.Default(t)
			f := newStopFake(t, func(l *launch) runResult {
				if l.report == discoveredFile {
					return runResult{outcome: runComplete, report: []byte(`["o/a","o/b","o/c"]`)}
				}
				return runResult{outcome: runComplete}
			}, nil)
			f.revoked.repos = map[string]int64{"o/a": 42, "o/b": 43, "o/c": 44}
			f.d.sourceOpts = append(f.d.sourceOpts, forgeapi.WithRetries(0), forgeapi.WithWireTransport(handlerTransport(func(w http.ResponseWriter, r *http.Request) {
				body := readBody(r)
				if slices.ContainsFunc(tc.refused, func(ids string) bool { return bytes.Contains(body, []byte(ids)) }) {
					writeJSON(w, http.StatusUnprocessableEntity, `{"message":"There is at least one repository that does not exist or is not accessible to the parent installation."}`)
					return
				}
				fakeAnswer(f.revoked, w, r, body)
			})))
			j := newJob("interval", nil, nil)
			f.d.execute(t.Context(), t.Context().Done(), j)
			<-j.Result()
			var got []string
			for _, r := range rec.Records() {
				if r.Message == repositoryFinishedMsg {
					got = append(got, requireRecordAttr(t, r, "repository").String()+"="+requireRecordAttr(t, r, keyResult).String())
				}
			}
			if s := strings.Join(got, " "); s != tc.want {
				t.Errorf("repositories = %s, want %s", s, tc.want)
			}
		})
	}
}

// TestAppPass_AContainedRunKeepsTheCounts: a pass that halts on a contained
// repository run still records that repository and its counts.
func TestAppPass_AContainedRunKeepsTheCounts(t *testing.T) {
	useRoots(t)
	rec := capture.Default(t)
	f := newPassFake(t, "", nil, "exit 0")
	f.d.runOnce = discovering(func(context.Context, time.Duration, string, *launch, runCommand) runResult {
		return runResult{err: errNotProvenGone, outcome: runContained, exitCode: noExitCode}
	})
	if out := f.run(t, newJob("interval", nil, nil)); out.OK || out.Reason != containmentLostReason {
		t.Errorf("pass = %+v, want containment", out)
	}
	finished := requireSingle(t, rec, slog.LevelInfo, runFinishedMsg)
	if got := requireRecordAttr(t, finished, "repositories").Int64(); got != 1 {
		t.Errorf("run finished repositories = %d, want the contained one", got)
	}
	if got := requireRecordAttr(t, requireSingle(t, rec, slog.LevelInfo, repositoryFinished), keyResult).String(); got != resultContained {
		t.Errorf("repository record result = %q, want %s", got, resultContained)
	}
}

// TestAppPass_ADuplicateNameNeverOutlivesThePass: a name that repeats a
// repository already run is dropped before the runs, so a shutdown after the
// last real run cannot cancel a complete pass.
func TestAppPass_ADuplicateNameNeverOutlivesThePass(t *testing.T) {
	useRoots(t)
	f := newPassFake(t, "", nil, "exit 0")
	shutdown := make(chan struct{})
	begin := sync.OnceFunc(func() { close(shutdown) })
	inner := f.d.command
	f.d.command = func(l *launch) []string {
		begin()
		return inner(l)
	}
	j := newJob("external", []string{testRepo, strings.ToUpper(testRepo)}, nil)
	f.d.execute(t.Context(), shutdown, j)
	if out := <-j.Result(); !out.OK {
		t.Errorf("pass = %+v, want complete: the second name is the same repository", out)
	}
}

// TestAppPass_AnEmptyDiscoveryEndsAnOutage: an empty discovery after an
// outage is a good verdict with no reason, so the outage's clock stops.
func TestAppPass_AnEmptyDiscoveryEndsAnOutage(t *testing.T) {
	useRoots(t)
	f := newPassFake(t, "[]", nil, "exit 0")
	var down atomic.Bool
	down.Store(true)
	f.d.sourceOpts = append(f.d.sourceOpts, forgeapi.WithRetries(0), forgeapi.WithWireTransport(handlerTransport(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			writeJSON(w, http.StatusServiceUnavailable, `{"message":"unavailable"}`)
			return
		}
		fakeAnswer(f.revoked, w, r, readBody(r))
	})))
	if out := f.run(t, newJob("interval", nil, nil)); !out.OK || out.Reason != toleratedReason {
		t.Fatalf("pass during the outage = %+v, want tolerated", out)
	}
	down.Store(false)
	if out := f.run(t, newJob("interval", nil, nil)); !out.OK || out.Reason != "" {
		t.Errorf("empty pass = %+v, want ok with no reason", out)
	}
	if !f.d.failingSince.IsZero() {
		t.Errorf("failingSince = %v, want zero after a good verdict", f.d.failingSince)
	}
}

// TestAppPass_TheWorstResultWins: a pass ends with its worst result whatever
// order its repositories gave them in.
func TestAppPass_TheWorstResultWins(t *testing.T) {
	results := []string{resultComplete, resultRepositoryError, resultTokenUnavailable, resultFailed, resultStartFailed}
	for range 3 {
		p := &pass{}
		for _, r := range results {
			p.end(r, 0, r)
		}
		if p.result != resultStartFailed || p.reason != resultStartFailed {
			t.Errorf("results %q end as %q (%q), want %s", results, p.result, p.reason, resultStartFailed)
		}
		results = append(results[1:], results[0])
		slices.Reverse(results)
	}
}
