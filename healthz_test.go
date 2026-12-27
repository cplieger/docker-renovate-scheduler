package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cplieger/go/health/v2"
	"github.com/cplieger/go/measure/v3"
	"github.com/cplieger/go/ownersock"
	"github.com/cplieger/go/slogx/capture"
)

// healthzBody is the JSON body every cplieger /healthz answers with.
type healthzBody struct {
	Status  string   `json:"status"`
	Reasons []string `json:"reasons"`
}

func getHealthz(t *testing.T, client *http.Client, url string) (int, http.Header, healthzBody) {
	t.Helper()
	resp, err := client.Get(url)
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	var body healthzBody
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("GET /healthz body %q is not JSON: %v", raw, err)
	}
	return resp.StatusCode, resp.Header, body
}

// serveHealthz answers one GET /healthz from h and decodes its body.
func serveHealthz(t *testing.T, h http.Handler) (int, healthzBody) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	var body healthzBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("GET /healthz body %q is not JSON: %v", rec.Body.String(), err)
	}
	return rec.Code, body
}

// TestServeMetricsServesHealthz pins the route on METRICS_LISTEN_ADDR: GET and
// HEAD answer 200 {"status":"ok"} after a good run, 503 with one reason after
// a failed one, and any other method gets 405.
func TestServeMetricsServesHealthz(t *testing.T) {
	st := health.NewStatus()
	lease := runLease(time.Hour, true, 30*time.Minute, false)
	addr := freeAddr(t)
	ctx, cancel := context.WithCancel(t.Context())
	stop, err := serveOps(ctx, addr, nil, measure.NewRegistry(metricsPrefix), newHealthz(st, lease), newReadyz(new(atomic.Bool)))
	if err != nil {
		cancel()
		t.Fatalf("serveOps(%q) error = %v", addr, err)
	}
	t.Cleanup(func() {
		cancel()
		stop()
	})
	client := &http.Client{Timeout: 5 * time.Second}
	url := "http://" + addr + "/healthz"

	for _, tc := range []struct {
		name       string
		wantStatus string
		wantCode   int
		healthy    bool
	}{
		{name: "fresh", healthy: true, wantCode: http.StatusOK, wantStatus: "ok"},
		{name: "failed", wantCode: http.StatusServiceUnavailable, wantStatus: "unhealthy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st.Set(tc.healthy)
			code, header, body := getHealthz(t, client, url)
			if code != tc.wantCode || body.Status != tc.wantStatus {
				t.Errorf("GET /healthz %s = %d %q, want %d %q", tc.name, code, body.Status, tc.wantCode, tc.wantStatus)
			}
			for key, want := range map[string]string{
				"Content-Type":           "application/json",
				"Cache-Control":          "no-store",
				"X-Content-Type-Options": "nosniff",
			} {
				if got := header.Get(key); got != want {
					t.Errorf("GET /healthz %s = %q, want %q", key, got, want)
				}
			}
			if tc.healthy && body.Reasons != nil {
				t.Errorf("GET /healthz after a good run lists reasons %q, want none", body.Reasons)
			}
			if !tc.healthy && (len(body.Reasons) != 1 || body.Reasons[0] != reasonRunFailed) {
				t.Errorf("GET /healthz after a failed run lists reasons %q, want only %q", body.Reasons, reasonRunFailed)
			}
		})
	}

	t.Run("HEAD", func(t *testing.T) {
		st.Set(true)
		resp, err := client.Head(url)
		if err != nil {
			t.Fatalf("HEAD /healthz: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("HEAD /healthz = %d, want 200", resp.StatusCode)
		}
	})
	t.Run("POST", func(t *testing.T) {
		resp, err := client.Post(url, "application/json", nil)
		if err != nil {
			t.Fatalf("POST /healthz: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("POST /healthz = %d, want 405", resp.StatusCode)
		}
	})
}

// TestServeMetricsLogsStraysButNotScrapes pins the listener's access log: a
// scrape and a probe log at Debug, any other path one INFO "http" line. Not
// parallel: it swaps slog.Default.
func TestServeMetricsLogsStraysButNotScrapes(t *testing.T) {
	rec := capture.Default(t)
	st := health.NewStatus()
	addr := freeAddr(t)
	stop, err := serveOps(t.Context(), addr, nil, measure.NewRegistry(metricsPrefix), newHealthz(st, time.Hour), newReadyz(new(atomic.Bool)))
	if err != nil {
		t.Fatalf("serveOps(%q) error = %v", addr, err)
	}
	client := &http.Client{Timeout: 5 * time.Second}
	for _, path := range []string{"/metrics", "/healthz", "/stray"} {
		resp, err := client.Get("http://" + addr + path)
		if err != nil {
			stop()
			t.Fatalf("GET %s: %v", path, err)
		}
		_ = resp.Body.Close()
	}
	// The shutdown waits for every handler, so each access line is written.
	stop()

	lines := map[slog.Level][]string{}
	for _, r := range rec.Records() {
		if r.Message != "http" {
			continue
		}
		r.Attrs(func(a slog.Attr) bool {
			if a.Key == "path" {
				lines[r.Level] = append(lines[r.Level], a.Value.String())
			}
			return true
		})
	}
	// A handler logs after it replies, so the next request's line can come first.
	slices.Sort(lines[slog.LevelDebug])
	if got, want := lines[slog.LevelDebug], []string{"/healthz", "/metrics"}; !slices.Equal(got, want) {
		t.Errorf("Debug access lines = %q, want %q", got, want)
	}
	if got, want := lines[slog.LevelInfo], []string{"/stray"}; !slices.Equal(got, want) {
		t.Errorf("INFO access lines = %q, want %q", got, want)
	}
}

// TestHealthzNamesEachFault pins one reason per fault: a failed run reports
// reasonRunFailed alone, and a good run older than the lease reports
// reasonStuck alone.
func TestHealthzNamesEachFault(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := health.NewStatus()
		// A 1h interval and a 30m run timeout: a lease of two intervals plus one timeout.
		h := newHealthz(st, 2*time.Hour+30*time.Minute)

		st.Set(false)
		if code, body := serveHealthz(t, h); code != http.StatusServiceUnavailable || len(body.Reasons) != 1 || body.Reasons[0] != reasonRunFailed {
			t.Errorf("GET /healthz after a failed run = %d %q, want 503 with only %q", code, body.Reasons, reasonRunFailed)
		}
		st.Set(true)
		time.Sleep(2*time.Hour + 30*time.Minute + time.Second)
		if code, body := serveHealthz(t, h); code != http.StatusServiceUnavailable || len(body.Reasons) != 1 || body.Reasons[0] != reasonStuck {
			t.Errorf("GET /healthz past the lease = %d %q, want 503 with only %q", code, body.Reasons, reasonStuck)
		}
	})
}

// TestTheLeaseInAppModeCoversTheTokenRequest pins the lease to one run of the
// work loop: in GitHub App mode a run may spend tokenMintBudget on its token
// before RUN_TIMEOUT starts, so a good run that long ago is still healthy
// there, while in token mode, whose runs ask for no token, it is stuck. The
// health subcommand arms the same lease in both modes, whether or not the key
// file is still there. Serial: it sets the environment.
func TestTheLeaseInAppModeCoversTheTokenRequest(t *testing.T) {
	const interval, runTimeout = time.Minute, 30 * time.Minute
	// A run that starts as the second interval ends, spends the whole token
	// budget and then most of RUN_TIMEOUT.
	const age = 2*interval + 2*time.Minute + runTimeout - 30*time.Second
	for _, tc := range []struct {
		name     string
		app      bool
		keyGone  bool
		wantCode int
	}{
		{name: "GitHub App mode", app: true, wantCode: http.StatusOK},
		{name: "GitHub App mode after the key file is gone", app: true, keyGone: true, wantCode: http.StatusOK},
		{name: "token mode", wantCode: http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("RUN_INTERVAL", interval.String())
			t.Setenv("RUN_TIMEOUT", runTimeout.String())
			clearAppEnv(t)
			if tc.app {
				key := writeKeyFile(t, false)
				if tc.keyGone {
					if err := os.Remove(key); err != nil {
						t.Fatal(err)
					}
				}
				t.Setenv(envAppID, strconv.Itoa(testAppID))
				t.Setenv(envAppKeyFile, key)
			}
			lease := runLease(interval, true, runTimeout, tc.app)
			if got := probeLease(); got != lease {
				t.Errorf("the health subcommand arms %v, /healthz %v: the two readers disagree", got, lease)
			}
			synctest.Test(t, func(t *testing.T) {
				st := health.NewStatus()
				h := newHealthz(st, lease)
				st.Set(true)
				time.Sleep(age)
				if code, _ := serveHealthz(t, h); code != tc.wantCode {
					t.Errorf("/healthz %s after a good run = %d, want %d", age, code, tc.wantCode)
				}
			})
		})
	}
}

// TestHealthzAgreesWithTheHealthSubcommand pins one deadline for two readers:
// for each schedule the lease the health subcommand arms is the one /healthz
// applies, and /healthz turns 503 just past it after a good run (never, with
// RUN_INTERVAL=off). Serial: it sets the environment both readers parse.
func TestHealthzAgreesWithTheHealthSubcommand(t *testing.T) {
	clearAppEnv(t)
	for _, env := range []struct {
		interval, timeout string
		lease             time.Duration
	}{
		{interval: "1h", timeout: "30m", lease: 2*time.Hour + 30*time.Minute},
		{interval: "", timeout: "", lease: 2*6*time.Hour + time.Hour},
		{interval: "1h", timeout: "0", lease: 2*time.Hour + time.Hour},
		{interval: "off", timeout: ""},
	} {
		t.Run("RUN_INTERVAL="+env.interval+" RUN_TIMEOUT="+env.timeout, func(t *testing.T) {
			t.Setenv("RUN_INTERVAL", env.interval)
			t.Setenv("RUN_TIMEOUT", env.timeout)
			if got := probeLease(); got != env.lease {
				t.Fatalf("the health subcommand arms %v, want %v", got, env.lease)
			}
			interval, scheduleEnabled := loadInterval()
			lease := runLease(interval, scheduleEnabled, loadRunTimeout(), false)
			synctest.Test(t, func(t *testing.T) {
				st := health.NewStatus()
				h := newHealthz(st, lease)
				st.Set(true)
				// With no lease, any age is healthy; 100 hours stands for "long ago".
				within, past, pastCode := env.lease-time.Second, 2*time.Second, http.StatusServiceUnavailable
				if env.lease == 0 {
					within, past, pastCode = time.Hour, 100*time.Hour, http.StatusOK
				}
				time.Sleep(within)
				if code, _ := serveHealthz(t, h); code != http.StatusOK {
					t.Errorf("/healthz %v after a good run = %d, want 200", within, code)
				}
				time.Sleep(past)
				if code, _ := serveHealthz(t, h); code != pastCode {
					t.Errorf("/healthz past the lease = %d, want %d", code, pastCode)
				}
			})
		})
	}
}

// TestDaemonServesHealthzOnTheMetricsAddress: the daemon wires /healthz to its
// own verdict, so a booted external-mode daemon answers 200, and 503 naming
// the failed run once a triggered run fails. Not parallel: it uses the
// package-global health marker path.
func TestDaemonServesHealthzOnTheMetricsAddress(t *testing.T) {
	addr := freeAddr(t)
	daemonEnv(t, addr)
	sock := testSocketPath(t)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- runDaemon(ctx, sock, recordingRunner("false", nil)) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("runDaemon() = %v, want nil", err)
		}
	})
	getMetrics(t, addr)
	client := &http.Client{Timeout: 5 * time.Second}
	url := "http://" + addr + "/healthz"

	// External mode boots healthy once the trigger server starts, after the
	// metrics listener binds.
	waitFor(t, 5*time.Second, func() bool {
		code, _, body := getHealthz(t, client, url)
		return code == http.StatusOK && body.Status == "ok"
	}, "GET /healthz on a booted external-mode daemon never answered 200 \"ok\"")
	if code := runClient(sock, nil); code != 1 {
		t.Fatalf("runClient() = %d, want 1 (the run fails)", code)
	}
	if code, _, body := getHealthz(t, client, url); code != http.StatusServiceUnavailable || len(body.Reasons) != 1 || body.Reasons[0] != reasonRunFailed {
		t.Errorf("GET /healthz after a failed run = %d %q, want 503 with only %q", code, body.Reasons, reasonRunFailed)
	}
}

// ALLOWED_HOSTS reaches the listener: an unset list serves an IP address and
// localhost, a set one refuses an unlisted name with
// host_not_allowed, and an entry no Host can match is dropped with one Warn
// line naming the setting and its zero-based position, never its text, while
// the other entries still apply.
func TestServeOpsAppliesAllowedHosts(t *testing.T) {
	t.Setenv("ALLOWED_HOSTS", " renovate , 192.0.2.10 ")
	if got := allowedHosts(); !slices.Equal(got, []string{"renovate", "192.0.2.10"}) {
		t.Fatalf("allowedHosts() = %q, want [renovate 192.0.2.10]", got)
	}
	read := logLines(t)
	reg := measure.NewRegistry(metricsPrefix)
	healthz := newHealthz(health.NewStatus(), time.Hour)
	readyz := newReadyz(new(atomic.Bool))
	serve := func(hosts []string) string {
		t.Helper()
		addr := freeAddr(t)
		ctx, cancel := context.WithCancel(t.Context())
		stop, err := serveOps(ctx, addr, hosts, reg, healthz, readyz)
		if err != nil {
			cancel()
			t.Fatalf("serveOps(%q) = %v", hosts, err)
		}
		t.Cleanup(func() { cancel(); stop() })
		return addr
	}
	get := func(addr, host string) (int, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+addr+"/metrics", http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = host
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body)
	}
	unset := serve([]string{""})
	if code, _ := get(unset, "localhost"); code != http.StatusOK {
		t.Errorf("an unset ALLOWED_HOSTS answered %d for localhost, want 200", code)
	}
	if code, _ := get(unset, "192.0.2.10:9470"); code != http.StatusOK {
		t.Errorf("an unset ALLOWED_HOSTS answered %d for an IP address, want 200", code)
	}
	if code, body := get(unset, "anything.example"); code != http.StatusForbidden || !strings.Contains(body, "host_not_allowed") {
		t.Errorf("an unset ALLOWED_HOSTS answered %d %q for a foreign Host, want 403 host_not_allowed", code, body)
	}
	listed := serve([]string{"renovate"})
	if code, _ := get(listed, "renovate:9470"); code != http.StatusOK {
		t.Errorf("a listed Host answered %d, want 200", code)
	}
	if code, body := get(listed, "attacker.example"); code != http.StatusForbidden || !strings.Contains(body, "host_not_allowed") || !strings.Contains(body, "ALLOWED_HOSTS") {
		t.Errorf("an unlisted Host answered %d %q, want 403 host_not_allowed naming ALLOWED_HOSTS", code, body)
	}
	mixed := serve([]string{"https://" + patCanary, "", "renovate", patCanary + "/path"})
	if code, _ := get(mixed, "renovate"); code != http.StatusOK {
		t.Errorf("a listed Host beside dropped entries answered %d, want 200", code)
	}
	var dropped []string
	for _, l := range read() {
		if strings.Contains(l, "dropped the ops host entries") {
			dropped = append(dropped, l)
		}
	}
	if len(dropped) != 1 {
		t.Fatalf("dropped-entry lines = %q, want one", dropped)
	}
	f := parseLogfmt(t, dropped[0])
	if f["level"] != "WARN" || f["setting"] != "ALLOWED_HOSTS" || f["positions"] != "[1 4]" {
		t.Errorf("dropped-entry line = %s, want WARN with setting=ALLOWED_HOSTS positions=[1 4]", dropped[0])
	}
	if carriesPart(dropped[0], patCanary) {
		t.Errorf("dropped-entry line = %s, carries part of an entry", dropped[0])
	}
}

// getReadyz answers one request to url with method, and its status, headers
// and body.
func getReadyz(t *testing.T, client *http.Client, method, url string) (int, http.Header, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, url, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s /readyz: %v", method, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, resp.Header, string(body)
}

// TestServeOpsServesReadyz pins /readyz on METRICS_LISTEN_ADDR: 503 with
// reasonStopping while the daemon is not ready, 200 {"status":"ok"} once it
// is, to GET and HEAD alike, never cached, and 503 again once ready clears.
func TestServeOpsServesReadyz(t *testing.T) {
	var ready atomic.Bool
	addr := freeAddr(t)
	ctx, cancel := context.WithCancel(t.Context())
	stop, err := serveOps(ctx, addr, nil, measure.NewRegistry(metricsPrefix), newHealthz(health.NewStatus(), time.Hour), newReadyz(&ready))
	if err != nil {
		cancel()
		t.Fatalf("serveOps(%q) error = %v", addr, err)
	}
	t.Cleanup(func() {
		cancel()
		stop()
	})
	client := &http.Client{Timeout: 5 * time.Second}
	url := "http://" + addr + "/readyz"

	code, _, raw := getReadyz(t, client, http.MethodGet, url)
	var body healthzBody
	if err := json.Unmarshal([]byte(raw), &body); err != nil || code != http.StatusServiceUnavailable ||
		body.Status != "unhealthy" || !slices.Equal(body.Reasons, []string{reasonStopping}) {
		t.Errorf("GET /readyz before ready = %d %q, want 503 listing only %q", code, raw, reasonStopping)
	}
	ready.Store(true)
	code, header, raw := getReadyz(t, client, http.MethodGet, url)
	body = healthzBody{}
	if err := json.Unmarshal([]byte(raw), &body); err != nil || code != http.StatusOK || body.Status != "ok" || body.Reasons != nil {
		t.Errorf(`GET /readyz once ready = %d %q, want 200 {"status":"ok"}`, code, raw)
	}
	if got := header.Get("Cache-Control"); got != "no-store" {
		t.Errorf("GET /readyz Cache-Control = %q, want no-store", got)
	}
	if code, _, _ := getReadyz(t, client, http.MethodHead, url); code != http.StatusOK {
		t.Errorf("HEAD /readyz once ready = %d, want 200", code)
	}
	if code, _, _ := getReadyz(t, client, http.MethodPost, url); code != http.StatusMethodNotAllowed {
		t.Errorf("POST /readyz = %d, want 405", code)
	}
	ready.Store(false)
	if code, _, _ := getReadyz(t, client, http.MethodGet, url); code != http.StatusServiceUnavailable {
		t.Errorf("GET /readyz once ready clears = %d, want 503", code)
	}
}

// TestDaemonServesReadyzOnceBooted: runDaemon wires /readyz to its own
// readiness, so a booted daemon answers 200. Not parallel: it uses the
// package-global health marker path.
func TestDaemonServesReadyzOnceBooted(t *testing.T) {
	addr := freeAddr(t)
	daemonEnv(t, addr)
	startDaemon(t)
	getMetrics(t, addr)
	client := &http.Client{Timeout: 5 * time.Second}
	if code, _, _ := getReadyz(t, client, http.MethodGet, "http://"+addr+"/readyz"); code != http.StatusOK {
		t.Errorf("GET /readyz on a booted daemon = %d, want 200", code)
	}
}

// TestDaemonRunClearsReadyzAtShutdownStart: /readyz turns 503 as soon as
// shutdown starts, while a run still drains and the listener, which runDaemon
// serves on its own context past the drain, still answers.
func TestDaemonRunClearsReadyzAtShutdownStart(t *testing.T) {
	t.Setenv("RENOVATE_BASE_DIR", t.TempDir())
	sock := testSocketPath(t)
	ln, err := ownersock.Listen(ownersock.Config{Path: sock})
	if err != nil {
		t.Fatalf("ownersock.Listen(%q) = %v", sock, err)
	}
	d, _ := newBareDaemon(t, recordingRunner("true", nil))
	runOnce, awaitEntered, release := gatedRunOnce(t)
	d.runOnce = runOnce
	d.ready.Store(true)
	addr := freeAddr(t)
	stop, err := serveOps(t.Context(), addr, nil, measure.NewRegistry(metricsPrefix), newHealthz(d.status, time.Hour), newReadyz(&d.ready))
	if err != nil {
		t.Fatalf("serveOps(%q) error = %v", addr, err)
	}
	t.Cleanup(stop)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- d.run(ctx, ln, sock, time.Hour, false, time.Time{}) }()
	t.Cleanup(func() {
		cancel()
		release()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("daemon.run did not stop during test cleanup")
		}
	})
	go func() { _ = runClient(sock, nil) }()
	awaitEntered()
	client := &http.Client{Timeout: 5 * time.Second}
	url := "http://" + addr + "/readyz"
	if code, _, _ := getReadyz(t, client, http.MethodGet, url); code != http.StatusOK {
		t.Fatalf("GET /readyz while a run executes = %d, want 200", code)
	}
	cancel()
	waitFor(t, 5*time.Second, func() bool {
		code, _, _ := getReadyz(t, client, http.MethodGet, url)
		return code == http.StatusServiceUnavailable
	}, "GET /readyz never answered 503 once shutdown started")
}
