package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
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

// passFake is an App-mode daemon on a fake installation listing repos, whose
// runs record their launches and exit 0, a discovery run writing list
// (reported's testRepo alone when list is empty), and whose token requests
// record their bodies and, when minted is set, call it with their number
// before answering.
type passFake struct {
	d        *daemon
	revoked  *revokedTokens
	minted   func(n int)
	mu       sync.Mutex
	bodies   [][]byte
	launches []launch
}

func newPassFake(t *testing.T, list string, repos map[string]int64, script string) *passFake {
	t.Helper()
	f := &passFake{}
	f.d, _ = newBareDaemon(t, func(l *launch) []string {
		f.mu.Lock()
		f.launches = append(f.launches, *l)
		f.mu.Unlock()
		run := reported(l, script)
		if list != "" && strings.Contains(strings.Join(l.args, " "), "--write-discovered-repos=/") {
			run = fmt.Sprintf(`printf '%%s' '%s' > "$TMPDIR/discovered.json"; %s`, list, script)
		}
		return []string{"/bin/sh", "-c", run}
	})
	f.revoked = useFakeGitHub(t, f.d, testInstallation, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.bodies = append(f.bodies, body)
		n := len(f.bodies)
		f.mu.Unlock()
		if f.minted != nil {
			f.minted(n)
		}
		writeJSON(w, http.StatusCreated, `{"token":"`+passToken(n)+`","expires_at":"`+testTokenExpiry+`","permissions":{"contents":"write"}}`)
	})
	if repos != nil {
		f.revoked.repos = repos
	}
	f.d.installationID = testInstallation
	return f
}

// passToken is the token a passFake answers its nth token request with.
func passToken(n int) string { return fmt.Sprintf("ghs_pass-token-%d", n) }

// run executes j and returns its result.
func (f *passFake) run(t *testing.T, j *trigger.Job[runPayload]) trigger.Result {
	t.Helper()
	f.d.execute(t.Context(), t.Context().Done(), j)
	return <-j.Result()
}

// repositories is each launch's RENOVATE_REPOSITORIES, "" for none.
func (f *passFake) repositories() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	got := make([]string, 0, len(f.launches))
	for _, l := range f.launches {
		got = append(got, lookupEnv(l.env, "RENOVATE_REPOSITORIES"))
	}
	return got
}

// wantListingGrant fails t unless body, a token request's, asks to read
// metadata alone over the whole installation.
func wantListingGrant(t *testing.T, body []byte) {
	t.Helper()
	var got struct {
		Permissions   map[string]string `json:"permissions"`
		Repositories  []string          `json:"repositories"`
		RepositoryIDs []int64           `json:"repository_ids"`
	}
	if err := json.Unmarshal(body, &got); err != nil || !maps.Equal(got.Permissions, map[string]string{"metadata": "read"}) || got.Repositories != nil || got.RepositoryIDs != nil {
		t.Errorf("listing token request %s (%v), want metadata read over the whole installation", body, err)
	}
}

// TestAppPass_RunsEachRepositoryOnATokenForItAlone: a full pass in App mode
// mints a listing token, runs discovery on it, then runs each discovered
// repository, by its ID in the installation's list whatever its case, on a
// token naming that ID alone and with its entry whole; every token is
// revoked and the pass's record counts the repositories.
func TestAppPass_RunsEachRepositoryOnATokenForItAlone(t *testing.T) {
	useRoots(t)
	rec := capture.Default(t)
	object := `{"repository":"owner/other","labels":["x"]}`
	f := newPassFake(t, `["owner/repo",`+object+`]`, map[string]int64{"owner/repo": 4201, "Owner/Other": 4202}, "exit 0")
	var uids []uint32
	asWorker := newWorker
	newWorker = func(uid uint32) worker { uids = append(uids, uid); return asWorker(uid) }
	t.Cleanup(func() { newWorker = asWorker })

	if out := f.run(t, newJob("interval", nil, nil)); !out.OK {
		t.Fatalf("pass ok = false (reason %q), want both repositories run", out.Reason)
	}
	if got, want := f.repositories(), []string{"", `["owner/repo"]`, "[" + object + "]"}; !slices.Equal(got, want) {
		t.Fatalf("runs' RENOVATE_REPOSITORIES = %q, want discovery, then each repository's entry whole", got)
	}
	if len(f.bodies) != 3 {
		t.Fatalf("token requests = %d, want the listing's and one per repository", len(f.bodies))
	}
	wantListingGrant(t, f.bodies[0])
	wantGrant(t, f.bodies[1], []int64{4201})
	wantGrant(t, f.bodies[2], []int64{4202})
	var tokens []string
	for _, l := range f.launches {
		tokens = append(tokens, lookupEnv(l.env, "RENOVATE_TOKEN"))
	}
	if want := []string{passToken(1), passToken(2), passToken(3)}; !slices.Equal(tokens, want) {
		t.Errorf("runs' tokens = %q, want the listing token for discovery, then each repository's own", tokens)
	}
	if got, want := f.revoked.got(), []string{"Bearer " + passToken(1), "Bearer " + passToken(2), "Bearer " + passToken(3)}; !slices.Equal(got, want) {
		t.Errorf("revokes = %q, want each token's once its use ended, in order %q", got, want)
	}
	if !slices.Equal(uids, []uint32{200001, 200002}) {
		t.Errorf("repository UIDs = %v, want a UID of its own for each repository, 200001 and 200002", uids)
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
}

// TestAppPass_ARunsLeftoversAreGoneBeforeTheNextMint: each run leaves a
// sleeper detached from its output that would outlive the test, and every
// earlier run's sleeper is gone when the next repository's token is
// requested, so no process of one repository's run is alive while another
// repository's token exists.
func TestAppPass_ARunsLeftoversAreGoneBeforeTheNextMint(t *testing.T) {
	useRoots(t)
	dir := passableTempDir(t)
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	f := newPassFake(t, `["owner/repo","owner/other"]`, map[string]int64{"owner/repo": 4201, "owner/other": 4202},
		fmt.Sprintf(`sleep 3600 </dev/null >/dev/null 2>&1 & echo $! > '%s/pid.'$$; exit 0`, dir))
	var seen []int
	f.minted = func(n int) {
		if n == 1 {
			return
		}
		files, _ := filepath.Glob(filepath.Join(dir, "pid.*"))
		f.mu.Lock()
		seen = append(seen, len(files))
		f.mu.Unlock()
		for _, file := range files {
			raw, err := os.ReadFile(file)
			pid, convErr := strconv.Atoi(strings.TrimSpace(string(raw)))
			if err != nil || convErr != nil {
				t.Errorf("token request %d: pid file %s = %q: %v %v", n, file, raw, err, convErr)
				continue
			}
			if alive(pid) {
				t.Errorf("token request %d: an earlier run's sleeper %d (%s) is still alive", n, pid, filepath.Base(file))
			}
		}
	}
	if out := f.run(t, newJob("interval", nil, nil)); !out.OK {
		t.Fatalf("pass ok = false (reason %q), want both repositories run", out.Reason)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !slices.Equal(seen, []int{1, 2}) {
		t.Errorf("sleepers recorded at the repositories' token requests = %v, want 1 then 2 (discovery's, then the first repository's too)", seen)
	}
}

// repositoryFinished is drs's own record of one repository's run.
const repositoryFinished = "repository finished"

// TestAppPass_AScopedRunListsAndRunsEachNameOnce: a trigger's names run
// without discovery, each once whatever its case, and a name the
// installation does not list fails alone.
func TestAppPass_AScopedRunListsAndRunsEachNameOnce(t *testing.T) {
	useRoots(t)
	rec := capture.Default(t)
	f := newPassFake(t, "", nil, "exit 0")

	out := f.run(t, newJob("external", []string{"owner/repo", "OWNER/REPO", "owner/gone"}, nil))
	if out.OK {
		t.Errorf("run ok = true, want a failure for the repository outside the installation")
	}
	if got := f.repositories(); !slices.Equal(got, []string{`["owner/repo"]`}) {
		t.Errorf("runs' RENOVATE_REPOSITORIES = %q, want owner/repo once and no discovery", got)
	}
	if len(f.bodies) != 2 {
		t.Errorf("token requests = %d, want the listing's and owner/repo's", len(f.bodies))
	}
	gone := requireSingle(t, rec, slog.LevelError, "repository not in the github app installation")
	if got := requireRecordAttr(t, gone, "repository").String(); got != "owner/gone" {
		t.Errorf("the refusal names %q, want owner/gone", got)
	}
	if got := requireRecordAttr(t, requireSingle(t, rec, slog.LevelInfo, runFinishedMsg), "result").String(); got != "token_failed" {
		t.Errorf("run finished result = %q, want token_failed", got)
	}
}

// TestAppPass_DiscoveryDecidesThePass: a discovery run whose list is missing
// or unreadable fails the pass and runs no repository; an empty list passes
// with a warning; neither counts as a complete pass, so the last complete
// pass's stamp keeps its time.
func TestAppPass_DiscoveryDecidesThePass(t *testing.T) {
	for _, tc := range []struct {
		name, script, result string
		ok                   bool
	}{
		{"no list", "rm -f \"$TMPDIR/discovered.json\"", "discovery_failed", false},
		{"not JSON", `printf x > "$TMPDIR/discovered.json"`, "discovery_failed", false},
		{"an object", `printf '{"a":1}' > "$TMPDIR/discovered.json"`, "discovery_failed", false},
		{"a number entry", `printf '[1]' > "$TMPDIR/discovered.json"`, "discovery_failed", false},
		{"an entry naming nothing", `printf '[{"labels":[]}]' > "$TMPDIR/discovered.json"`, "discovery_failed", false},
		{"an empty name", `printf '[""]' > "$TMPDIR/discovered.json"`, "discovery_failed", false},
		{"a failed run", "exit 1", "discovery_failed", false},
		{"an empty list", `printf '[]' > "$TMPDIR/discovered.json"`, "discovery_empty", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useRoots(t)
			rec := capture.Default(t)
			f := newPassFake(t, "", nil, tc.script)
			seed := time.Now().Add(-time.Hour).UTC()
			seedStamp(t, completedStampPath(), seed, "ok")
			if out := f.run(t, newJob("interval", nil, nil)); out.OK != tc.ok {
				t.Errorf("pass ok = %v (reason %q), want %v", out.OK, out.Reason, tc.ok)
			}
			if got := f.repositories(); len(got) != 1 || got[0] != "" {
				t.Errorf("runs' RENOVATE_REPOSITORIES = %q, want the discovery run alone", got)
			}
			if got := requireRecordAttr(t, requireSingle(t, rec, slog.LevelInfo, runFinishedMsg), "result").String(); got != tc.result {
				t.Errorf("run finished result = %q, want %s", got, tc.result)
			}
			if _, warned := findRecord(rec, "discovery listed no repository"); warned != (tc.result == resultDiscoveryEmpty) {
				t.Errorf("the empty-discovery warning logged: %t, want it for an empty list alone", warned)
			}
			if last, known := f.d.completed.Last(); !known || !last.OK || !last.Time.Equal(seed) {
				t.Errorf("the completed stamp reads %+v (known %t), want the seeded ok at %v: no repository ran", last, known, seed)
			}
		})
	}
}

// TestAppPass_AnEntryTooLongForOneRunFailsAlone: an entry Linux could not
// hand a run in one environment string fails that repository, named, and
// the others run.
func TestAppPass_AnEntryTooLongForOneRunFailsAlone(t *testing.T) {
	useRoots(t)
	rec := capture.Default(t)
	f := newPassFake(t, "", map[string]int64{"owner/repo": 4201, "owner/big": 4202}, "exit 0")
	inner := f.d.command
	f.d.command = func(l *launch) []string {
		if strings.Contains(strings.Join(l.args, " "), "--write-discovered-repos=/") {
			inner(l)
			// Written by the run, since an argument this long would itself pass the limit.
			return []string{"/bin/sh", "-c", `{ printf '["owner/repo",{"repository":"owner/big","description":"'; head -c 131072 /dev/zero | tr '\0' x; printf '"}]'; } > "$TMPDIR/discovered.json"`}
		}
		return inner(l)
	}
	if out := f.run(t, newJob("interval", nil, nil)); out.OK {
		t.Error("pass ok = true, want the long entry's repository failed")
	}
	if got := f.repositories(); !slices.Equal(got, []string{"", `["owner/repo"]`}) {
		t.Errorf("runs' RENOVATE_REPOSITORIES = %q, want discovery and owner/repo", got[:min(len(got), 2)])
	}
	if got := requireRecordAttr(t, requireSingle(t, rec, slog.LevelError, "repository entry too long for one run"), "repository").String(); got != "owner/big" {
		t.Errorf("the refusal names %q, want owner/big", got)
	}
}

// TestAppPass_ShutdownBetweenRepositoriesCancelsTheRest: once shutdown
// begins, the repository in flight finishes and no other starts.
func TestAppPass_ShutdownBetweenRepositoriesCancelsTheRest(t *testing.T) {
	useRoots(t)
	f := newPassFake(t, `["owner/repo","owner/other"]`, map[string]int64{"owner/repo": 4201, "owner/other": 4202}, "exit 0")
	shutdown := make(chan struct{})
	begin := sync.OnceFunc(func() { close(shutdown) })
	inner := f.d.command
	f.d.command = func(l *launch) []string {
		if lookupEnv(l.env, "RENOVATE_REPOSITORIES") != "" {
			begin()
		}
		return inner(l)
	}
	j := newJob("interval", nil, nil)
	f.d.execute(t.Context(), shutdown, j)
	if out := <-j.Result(); out.OK || out.Reason != shutdownCancelReason {
		t.Errorf("pass = %+v, want cancelled by shutdown", out)
	}
	if got := f.repositories(); !slices.Equal(got, []string{"", `["owner/repo"]`}) {
		t.Errorf("runs' RENOVATE_REPOSITORIES = %q, want discovery and the first repository alone", got)
	}
}

// TestAppPass_RunTimeoutBoundsTheWholePass: RUN_TIMEOUT bounds the pass, so
// a repository still running at it is stopped and the rest never start,
// named in the pass's error.
func TestAppPass_RunTimeoutBoundsTheWholePass(t *testing.T) {
	useRoots(t)
	rec := capture.Default(t)
	f := newPassFake(t, `["owner/repo","owner/other"]`, map[string]int64{"owner/repo": 4201, "owner/other": 4202}, "exit 0")
	f.d.timeout = 3 * time.Second
	inner := f.d.command
	f.d.command = func(l *launch) []string {
		run := inner(l)
		if lookupEnv(l.env, "RENOVATE_REPOSITORIES") == `["owner/repo"]` {
			return []string{"/bin/sh", "-c", "sleep 30"}
		}
		return run
	}
	out := f.run(t, newJob("interval", nil, nil))
	if out.OK || out.Reason != "failed: run exceeded RUN_TIMEOUT (3s)" {
		t.Errorf("pass = %+v, want a failure naming RUN_TIMEOUT", out)
	}
	if got := f.repositories(); !slices.Equal(got, []string{"", `["owner/repo"]`}) {
		t.Errorf("runs' RENOVATE_REPOSITORIES = %q, want discovery and the first repository alone", got)
	}
	left := requireSingle(t, rec, slog.LevelError, "renovate pass ran out of time")
	if got := requireRecordAttr(t, left, "repos_left").String(); !strings.Contains(got, "owner/other") {
		t.Errorf("repos_left = %s, want owner/other", got)
	}
}

// TestAppPass_OneSourceAcrossARateLimitWait: a token's source is kept across
// GitHub's wait, so the installation is looked up once per token, not again
// after the wait.
func TestAppPass_OneSourceAcrossARateLimitWait(t *testing.T) {
	useRoots(t)
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		lookups, mints := 0, 0
		d, _ := newBareDaemon(t, nil)
		useFakeGitHub(t, d, 0, func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			if r.Method == http.MethodGet && r.URL.Path == "/app/installations" {
				lookups++
				writeJSON(w, http.StatusOK, `[{"id":91,"account":{"login":"octo"}}]`)
				return
			}
			if mints++; mints == 1 {
				w.Header().Set("Retry-After", "30")
				writeJSON(w, http.StatusTooManyRequests, `{"message":"You have exceeded a secondary rate limit"}`)
				return
			}
			writeJSON(w, http.StatusCreated, tokenBody())
		}, forgeapi.WithRetries(0))
		d.runOnce = discovering(func(context.Context, time.Duration, string, *launch, runCommand) runResult {
			return runResult{outcome: runComplete}
		})
		j := newJob("interval", nil, nil)
		d.execute(t.Context(), t.Context().Done(), j)
		if out := <-j.Result(); !out.OK {
			t.Fatalf("pass ok = false (reason %q), want it run after the wait", out.Reason)
		}
		if lookups != 2 {
			t.Errorf("installation lookups = %d, want one per token's source: the listing's and the repository's", lookups)
		}
	})
}

// TestAppPass_ShutdownBeforeDiscovery: a shutdown that began before the
// discovery run cancels the pass with no run.
func TestAppPass_ShutdownBeforeDiscovery(t *testing.T) {
	useRoots(t)
	f := newPassFake(t, "", nil, "exit 0")
	shutdown := make(chan struct{})
	close(shutdown)
	j := newJob("interval", nil, nil)
	f.d.execute(t.Context(), shutdown, j)
	if out := <-j.Result(); out.OK || out.Reason != shutdownCancelReason {
		t.Errorf("pass = %+v, want cancelled by shutdown", out)
	}
	if got := f.repositories(); len(got) != 0 {
		t.Errorf("runs = %q, want none", got)
	}
}
