package main

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cplieger/forgeapi/v3"
	"github.com/cplieger/forgeapi/v3/creds"
	"github.com/cplieger/go/filesafe"
	"github.com/cplieger/go/measure/v3"
	"github.com/cplieger/go/scheduler/v3/trigger"
	"github.com/cplieger/go/slogx/capture"
)

const (
	testAppID        = 4242
	testInstallation = 77
	testToken        = "ghs_test-installation-token"
	testTokenExpiry  = "2030-01-02T03:04:05Z"
	// testRepo is the repository the fake installation lists and a test
	// discovery run finds (reported).
	testRepo   = "owner/repo"
	testRepoID = 4201
)

var testAppKey = sync.OnceValue(func() *rsa.PrivateKey {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return key
})

// writeKeyFile writes testAppKey as PEM in GitHub's PKCS#1 form, or PKCS#8.
func writeKeyFile(t *testing.T, pkcs8 bool) string {
	t.Helper()
	block := &pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(testAppKey())}
	if pkcs8 {
		der, err := x509.MarshalPKCS8PrivateKey(testAppKey())
		if err != nil {
			t.Fatalf("marshal PKCS#8: %v", err)
		}
		block = &pem.Block{Type: "PRIVATE KEY", Bytes: der}
	}
	path := filepath.Join(t.TempDir(), "app.pem")
	if err := os.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatalf("write key file: %v", err)
	}
	return path
}

// verifyJWT checks that token's header names RS256 and that its signature
// verifies against the test key's public half, and returns its claims.
func verifyJWT(t *testing.T, token string) (claims map[string]any) {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("JWT has %d parts, want 3", len(parts))
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatalf("decode JWT signature: %v", err)
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(&testAppKey().PublicKey, crypto.SHA256, digest[:], sig); err != nil {
		t.Fatalf("JWT signature does not verify with the App's public key: %v", err)
	}
	var header map[string]any
	for i, out := range []*map[string]any{&header, &claims} {
		raw, err := base64.RawURLEncoding.DecodeString(parts[i])
		if err != nil {
			t.Fatalf("decode JWT part %d: %v", i, err)
		}
		if err := json.Unmarshal(raw, out); err != nil {
			t.Fatalf("parse JWT part %d: %v", i, err)
		}
	}
	if header["alg"] != "RS256" {
		t.Fatalf("JWT header alg = %v, want RS256", header["alg"])
	}
	return claims
}

// handlerTransport answers the App source's requests in process with a
// handler, so a test reads what the source sent and decides GitHub's answer.
type handlerTransport http.HandlerFunc

func (h handlerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	h(rec, r)
	resp := rec.Result()
	resp.Request = r
	return resp, nil
}

// fakeApps numbers the fake Apps: forgeapi keeps one rate-limit account per
// App ID for the whole process, so a limit one test's fake states would hold
// another test's mints under a shared ID.
var fakeApps atomic.Int64

// fakeApp is the settings of a fresh App ID's installationID.
func fakeApp(t *testing.T, installationID int64) *appConfig {
	t.Helper()
	appID := testAppID + int(fakeApps.Add(1))
	key, err := creds.NewAppKey(strconv.Itoa(appID), testAppKey())
	if err != nil {
		t.Fatalf("NewAppKey: %v", err)
	}
	return &appConfig{key: key, appID: appID, installationID: installationID}
}

// fakeGitHub returns a run's App source for app, built as production builds
// it, answered by handler; opts follow the scheduler's.
func fakeGitHub(t *testing.T, app *appConfig, handler http.HandlerFunc, opts ...forgeapi.Option) *creds.AppSource {
	t.Helper()
	src, err := newAppSource(app, runGrant(), slices.Concat([]forgeapi.Option{forgeapi.WithWireTransport(handlerTransport(handler))}, opts)...)
	if err != nil {
		t.Fatalf("newAppSource: %v", err)
	}
	return src
}

// revokedTokens counts each token revoke a fake GitHub answered, with status
// (204 unless a test sets another before the run), and holds the
// repositories its installation lists, testRepo unless a test sets others,
// and unlisted, those it holds that its list leaves out.
type revokedTokens struct {
	repos    map[string]int64
	unlisted map[int64]bool
	mu       sync.Mutex
	tokens   []string
	status   int
}

func (r *revokedTokens) got() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.tokens)
}

// installationRepos is GitHub's page of the installation's repositories.
func (r *revokedTokens) installationRepos(w http.ResponseWriter) {
	rows := make([]map[string]any, 0, len(r.repos))
	for _, name := range slices.Sorted(maps.Keys(r.repos)) {
		owner, repo, _ := strings.Cut(name, "/")
		page := githubWebBase + "/" + name
		rows = append(rows, map[string]any{
			"id": r.repos[name], "name": repo, "full_name": name, "owner": map[string]any{"login": owner, "id": 1, "type": "User"},
			"html_url": page, "clone_url": page + ".git", "default_branch": "main", "visibility": "public",
			"private": false, "archived": false, "fork": false, "permissions": map[string]any{"pull": true},
		})
	}
	body, _ := json.Marshal(map[string]any{"total_count": len(rows), "repositories": rows})
	w.Header().Set("X-GitHub-Request-Id", "fake")
	writeJSON(w, http.StatusOK, string(body))
}

// installationRepo is GitHub's answer to a read of repository id under the
// installation token: a private repository's record for one the
// installation holds, listed or not, else 404.
func (r *revokedTokens) installationRepo(w http.ResponseWriter, id string) {
	n, _ := strconv.ParseInt(id, 10, 64)
	w.Header().Set("X-GitHub-Request-Id", "fake")
	if !r.unlisted[n] && !slices.Contains(slices.Collect(maps.Values(r.repos)), n) {
		writeJSON(w, http.StatusNotFound, `{"message":"Not Found"}`)
		return
	}
	page := githubWebBase + "/owner/r" + id
	body, _ := json.Marshal(map[string]any{
		"id": n, "name": "r" + id, "full_name": "owner/r" + id, "owner": map[string]any{"login": "owner", "id": 1, "type": "User"},
		"html_url": page, "clone_url": page + ".git", "default_branch": "main", "visibility": "private",
		"private": true, "archived": false, "fork": false, "permissions": map[string]any{"pull": true},
	})
	writeJSON(w, http.StatusOK, string(body))
}

// useFakeGitHub gives d a fresh App's installationID with each source
// answered by handler, after a token revoke, which it answers 204 and
// records, and the installation's repositories list, which it answers.
func useFakeGitHub(t *testing.T, d *daemon, installationID int64, handler http.HandlerFunc, opts ...forgeapi.Option) *revokedTokens {
	t.Helper()
	github, revoked := fakeInstallation(handler)
	d.app = fakeApp(t, installationID)
	d.sourceOpts = slices.Concat([]forgeapi.Option{forgeapi.WithWireTransport(handlerTransport(github))}, opts)
	return revoked
}

// fakeInstallation is GitHub answering a token revoke with revoked's
// status, which it records, the installation's repositories list from
// revoked's repos, and every other request with handler.
func fakeInstallation(handler http.HandlerFunc) (http.HandlerFunc, *revokedTokens) {
	revoked := &revokedTokens{repos: map[string]int64{testRepo: testRepoID}, status: http.StatusNoContent}
	return revoked.serve(handler), revoked
}

// readBody is r's body, read whole.
func readBody(r *http.Request) []byte {
	body, _ := io.ReadAll(r.Body)
	return body
}

// fakeAnswer answers r, whose body a test already read, as revoked's fake
// installation does, minting tokenBody for a token request.
func fakeAnswer(revoked *revokedTokens, w http.ResponseWriter, r *http.Request, body []byte) {
	r.Body = io.NopCloser(bytes.NewReader(body))
	revoked.serve(func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, http.StatusCreated, tokenBody()) })(w, r)
}

// serve answers a revoke, the versions read and the repositories list as
// GitHub would, and every other request with handler.
func (revoked *revokedTokens) serve(handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodDelete && r.URL.Path == "/installation/token":
			revoked.mu.Lock()
			revoked.tokens = append(revoked.tokens, r.Header.Get("Authorization"))
			revoked.mu.Unlock()
			w.WriteHeader(revoked.status)
		case r.Method == http.MethodGet && r.URL.Path == "/versions":
			w.Header().Set("X-GitHub-Request-Id", "fake")
			writeJSON(w, http.StatusOK, `["2022-11-28"]`)
		case r.Method == http.MethodGet && r.URL.Path == "/installation/repositories":
			revoked.installationRepos(w)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repositories/"):
			revoked.installationRepo(w, strings.TrimPrefix(r.URL.Path, "/repositories/"))
		default:
			handler(w, r)
		}
	}
}

func writeJSON(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

func tokenBody() string {
	return tokenBodyExpiring(testTokenExpiry)
}

func tokenBodyExpiring(expiry string) string {
	return `{"token":"` + testToken + `","expires_at":"` + expiry + `","permissions":{"contents":"write"}}`
}

func TestLoadAppConfig(t *testing.T) {
	tests := []struct {
		env      map[string]string
		name     string
		wantErr  string
		wantApp  bool
		keyPKCS8 bool
	}{
		{name: "nothing set keeps token mode", env: map[string]string{}},
		{name: "PKCS#1 key", env: map[string]string{envAppID: "4242", envAppInstallationID: "77", envAppKeyFile: "@key"}, wantApp: true},
		{name: "PKCS#8 key", env: map[string]string{envAppID: "4242", envAppKeyFile: "@key"}, wantApp: true, keyPKCS8: true},
		{name: "App ID without key file", env: map[string]string{envAppID: "4242"}, wantErr: envAppKeyFile + " is required"},
		{name: "key file without App ID", env: map[string]string{envAppKeyFile: "@key"}, wantErr: envAppID + " is required"},
		{name: "installation ID alone", env: map[string]string{envAppInstallationID: "77"}, wantErr: envAppID + " is required"},
		{name: "non-numeric App ID", env: map[string]string{envAppID: "my-app", envAppKeyFile: "@key"}, wantErr: envAppID},
		{name: "zero App ID", env: map[string]string{envAppID: "0", envAppKeyFile: "@key"}, wantErr: "positive integer"},
		{name: "negative installation ID", env: map[string]string{envAppID: "1", envAppInstallationID: "-3", envAppKeyFile: "@key"}, wantErr: "positive integer"},
		{name: "inline key is refused", env: map[string]string{envAppKeyInline: "-----BEGIN RSA PRIVATE KEY-----"}, wantErr: "put the private key in a file"}, // gitleaks:allow (PEM header only, no key)
		{name: "missing key file", env: map[string]string{envAppID: "1", envAppKeyFile: "/nonexistent/drs-canary-5f1e9b7c/app.pem"}, wantErr: "no such file"},
		{name: "key file that is not PEM", env: map[string]string{envAppID: "1", envAppKeyFile: "@garbage"}, wantErr: envAppKeyFile + ": " + forgeapi.CodeAppKeyInvalid},
		{name: "PEM pasted as the key file path", env: map[string]string{envAppID: "1", envAppKeyFile: "-----BEGIN RSA PRIVATE KEY-----\nAAAA\n"}, wantErr: "holds key material"},
		{name: "blank key file path", env: map[string]string{envAppID: "1", envAppKeyFile: "  "}, wantErr: envAppKeyFile + ": secret file path is blank"},
		{name: "key file path with a .. component", env: map[string]string{envAppID: "1", envAppKeyFile: "/run/secrets/../app.pem"}, wantErr: envAppKeyFile + ": secret file path rejected"},
		{name: "relative key file path", env: map[string]string{envAppID: "1", envAppKeyFile: "app.pem"}, wantErr: envAppKeyFile + ": filesafe: unsafe path: not absolute"},
		{name: "directory as the key file", env: map[string]string{envAppID: "1", envAppKeyFile: "@dir"}, wantErr: envAppKeyFile + ": filesafe: not a regular file"},
		{name: "key file over the size cap", env: map[string]string{envAppID: "1", envAppKeyFile: "@big"}, wantErr: envAppKeyFile + ": filesafe: file too large"},
		{name: "a GitHub token and a shared Redis beside the App settings start App mode", env: map[string]string{envAppID: "4242", envAppKeyFile: "@key", "RENOVATE_TOKEN": "pat-wide", "RENOVATE_PACKAGES_PAT": testPAT, "RENOVATE_REDIS_URL": "redis://redis.invalid", "RENOVATE_CONFIG": `{"token":"pat-wide"}`}, wantApp: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			garbage := filepath.Join(t.TempDir(), "garbage.pem")
			if err := os.WriteFile(garbage, []byte("not a key"), 0o600); err != nil {
				t.Fatalf("write garbage key: %v", err)
			}
			big := filepath.Join(t.TempDir(), "big.pem")
			if err := os.WriteFile(big, make([]byte, maxKeyFileBytes+1), 0o600); err != nil {
				t.Fatalf("write oversized key: %v", err)
			}
			for _, k := range []string{envAppID, envAppInstallationID, envAppKeyFile, envAppKeyInline, "RENOVATE_TOKEN", "RENOVATE_PACKAGES_PAT", "RENOVATE_REDIS_URL", "RENOVATE_CONFIG"} {
				t.Setenv(k, "")
			}
			var keyPath string
			for k, v := range tt.env {
				switch v {
				case "@key":
					v = writeKeyFile(t, tt.keyPKCS8)
				case "@garbage":
					v = garbage
				case "@big":
					v = big
				case "@dir":
					v = t.TempDir()
				}
				if k == envAppKeyFile {
					keyPath = v
				}
				t.Setenv(k, v)
			}

			app, err := loadAppConfig(t.Context())

			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("loadAppConfig() error = %v, want one containing %q", err, tt.wantErr)
				}
				if strings.TrimSpace(keyPath) != "" && strings.Contains(err.Error(), keyPath) {
					t.Errorf("loadAppConfig() error = %q, which quotes the %s path", err, envAppKeyFile)
				}
				return
			}
			if err != nil {
				t.Fatalf("loadAppConfig() error = %v", err)
			}
			if (app != nil) != tt.wantApp {
				t.Fatalf("loadAppConfig() app = %v, want app mode %v", app, tt.wantApp)
			}
			if app == nil {
				return
			}
			jwt, err := app.key.JWT(t.Context())
			if err != nil {
				t.Fatalf("app key JWT() error = %v", err)
			}
			if claims := verifyJWT(t, jwt.Reveal()); claims["iss"] != "4242" {
				t.Errorf("app key JWT iss = %v, want %s's value \"4242\"", claims["iss"], envAppID)
			}
		})
	}
}

func TestReadAppKey_ErrorNeverEchoesTheFileContent(t *testing.T) {
	tests := []struct {
		name    string
		content string
		secret  string
	}{
		{
			name:    "corrupt key body",
			content: "-----BEGIN RSA PRIVATE KEY-----\nc2VjcmV0LWtleS1ieXRlcw==\n-----END RSA PRIVATE KEY-----\n", // gitleaks:allow (fake key, error-text test fixture)
			secret:  "c2VjcmV0",
		},
		{
			name:    "secret as the PEM label",
			content: "-----BEGIN ghp_misplaced-secret-value-----\nAAAA\n-----END ghp_misplaced-secret-value-----\n",
			secret:  "ghp_misplaced-secret-value",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "app.pem")
			if err := os.WriteFile(path, []byte(tt.content), 0o600); err != nil {
				t.Fatalf("write key file: %v", err)
			}

			_, err := readAppKey(t.Context(), path, testAppID)
			if err == nil {
				t.Fatal("readAppKey() error = nil for an unusable key file, want a failure")
			}
			if strings.Contains(err.Error(), tt.secret) {
				t.Errorf("readAppKey() error = %q, which echoes file content", err)
			}
		})
	}
}

// TestLoadAppConfig_FIFOKeyFileIsRefusedWithoutBlocking puts a named pipe
// with no writer at the key path: opening one for reading blocks until a
// writer arrives, so a read that waited would hang the daemon's start.
func TestLoadAppConfig_FIFOKeyFileIsRefusedWithoutBlocking(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.pem")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	for _, k := range []string{envAppInstallationID, envAppKeyInline} {
		t.Setenv(k, "")
	}
	t.Setenv(envAppID, "4242")
	t.Setenv(envAppKeyFile, path)
	done := make(chan error, 1)

	go func() {
		_, err := loadAppConfig(t.Context())
		done <- err
	}()

	select {
	case err := <-done:
		if !errors.Is(err, filesafe.ErrNotRegular) {
			t.Fatalf("loadAppConfig() error = %v, want filesafe.ErrNotRegular", err)
		}
		if !strings.HasPrefix(err.Error(), envAppKeyFile+": ") {
			t.Errorf("loadAppConfig() error = %q, want it to name %s", err, envAppKeyFile)
		}
		if strings.Contains(err.Error(), path) {
			t.Errorf("loadAppConfig() error = %q, which quotes the path", err)
		}
	case <-time.After(5 * time.Second):
		// Opening the FIFO's write end releases a reader blocked in open, so
		// the goroutine ends before the test does.
		if w, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			_ = w.Close()
		}
		t.Fatal("loadAppConfig() blocked on a FIFO at the key path")
	}
}

// TestRunDaemon_AppModeStartNeverLogsTheKeyPath boots the daemon in App mode
// with a key file whose path holds a token-shaped string. Not parallel: it
// swaps the global slog default and uses healthMarkerPath().
func TestRunDaemon_AppModeStartNeverLogsTheKeyPath(t *testing.T) {
	const tokenShaped = "ghp_misplaced-secret-value"
	keyPath := filepath.Join(t.TempDir(), tokenShaped)
	block := &pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(testAppKey())}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatalf("write key file: %v", err)
	}
	useRoots(t)
	t.Setenv("RUN_INTERVAL", "off")
	t.Setenv("RUN_TIMEOUT", "1h")
	t.Setenv(envAppID, "4242")
	t.Setenv(envAppInstallationID, "77")
	t.Setenv(envAppKeyFile, keyPath)
	t.Setenv(envAppKeyInline, "")
	var buf bytes.Buffer
	var mu sync.Mutex
	capture.SwapDefault(t, slog.New(slog.NewTextHandler(&lockedWriter{w: &buf, mu: &mu}, &slog.HandlerOptions{Level: slog.LevelDebug})))
	logged := func() string {
		mu.Lock()
		defer mu.Unlock()
		return buf.String()
	}

	cancel, done, runErr := startDaemonForTest(t, recordingRunner("true", nil))
	waitFor(t, 5*time.Second, func() bool { return strings.Contains(logged(), `msg="container started"`) },
		"the App-mode daemon never logged its start line")
	cancel()
	awaitDaemonStopped(t, done)
	if err := *runErr; err != nil {
		t.Fatalf("runDaemon() = %v, want nil", err)
	}

	if !strings.Contains(logged(), `msg="github auth mode" mode=app`) {
		t.Fatalf("log lacks the App auth-mode line, so the test did not reach it:\n%s", logged())
	}
	if strings.Contains(logged(), tokenShaped) {
		t.Errorf("log quotes the key file path, which here holds a credential:\n%s", logged())
	}
}

// TestRunDaemon_UnreadableKeyFileFailsAtStart pins that a broken App setting
// stops the daemon before it binds the trigger socket. Not parallel: it
// swaps the global slog default.
func TestRunDaemon_UnreadableKeyFileFailsAtStart(t *testing.T) {
	useRoots(t)
	t.Setenv("RUN_INTERVAL", "off")
	t.Setenv(envAppID, "4242")
	t.Setenv(envAppKeyFile, filepath.Join(t.TempDir(), "missing.pem"))
	rec := capture.Default(t)
	sock := testSocketPath(t)

	err := runDaemon(t.Context(), sock, recordingRunner("true", nil))

	if err == nil {
		t.Fatal("runDaemon() error = nil, want a start failure for the unreadable key file")
	}
	if got := rec.CountLevel(slog.LevelError, "github app configuration invalid"); got != 1 {
		t.Errorf("ERROR 'github app configuration invalid' lines = %d, want 1", got)
	}
	if _, statErr := os.Stat(sock); statErr == nil {
		t.Error("trigger socket was bound, want the daemon to stop before serving")
	}
}

// TestRunDaemon_MisplacedSecretNeverReachesTheLog puts a credential where a
// number or a path belongs and requires that neither the start error nor any
// rendered log line quotes it. Not parallel: it swaps the global slog default.
func TestRunDaemon_MisplacedSecretNeverReachesTheLog(t *testing.T) {
	const tokenShaped = "ghp_misplaced-secret-value"
	pemShaped := "-----BEGIN RSA PRIVATE KEY-----\nbWlzcGxhY2VkLWtleQ==\n-----END RSA PRIVATE KEY-----\n"
	tests := []struct {
		env    map[string]string
		name   string
		secret string
	}{
		{
			name: "token as App ID", secret: tokenShaped,
			env: map[string]string{envAppID: tokenShaped, envAppKeyFile: "@key"},
		},
		{
			name: "token as installation ID", secret: tokenShaped,
			env: map[string]string{envAppID: "4242", envAppInstallationID: tokenShaped, envAppKeyFile: "@key"},
		},
		{
			name: "PEM as key file path", secret: "bWlzcGxhY2VkLWtleQ", // gitleaks:allow (fake key, redaction test fixture)
			env: map[string]string{envAppID: "4242", envAppKeyFile: pemShaped},
		},
		{
			name: "token as key file path", secret: tokenShaped,
			env: map[string]string{envAppID: "4242", envAppKeyFile: tokenShaped},
		},
		{
			name: "token as the key file's PEM label", secret: tokenShaped,
			env: map[string]string{envAppID: "4242", envAppKeyFile: "@label"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			useRoots(t)
			t.Setenv("RUN_INTERVAL", "off")
			for _, k := range []string{envAppID, envAppInstallationID, envAppKeyFile, envAppKeyInline} {
				t.Setenv(k, "")
			}
			for k, v := range tt.env {
				switch v {
				case "@key":
					v = writeKeyFile(t, false)
				case "@label":
					v = filepath.Join(t.TempDir(), "app.pem")
					label := "-----BEGIN " + tokenShaped + "-----\nAAAA\n-----END " + tokenShaped + "-----\n"
					if err := os.WriteFile(v, []byte(label), 0o600); err != nil {
						t.Fatalf("write key file: %v", err)
					}
				}
				t.Setenv(k, v)
			}
			var buf bytes.Buffer
			capture.SwapDefault(t, slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))

			err := runDaemon(t.Context(), testSocketPath(t), recordingRunner("true", nil))

			if err == nil {
				t.Fatal("runDaemon() error = nil, want a start failure")
			}
			if strings.Contains(err.Error(), tt.secret) {
				t.Errorf("runDaemon() error = %q, which quotes the misplaced secret", err)
			}
			if logged := buf.String(); strings.Contains(logged, tt.secret) {
				t.Errorf("log quotes the misplaced secret:\n%s", logged)
			}
		})
	}
}

// appModeDaemon returns a daemon whose App source is answered by handler.
func appModeDaemon(t *testing.T, runner runCommand, handler http.HandlerFunc, opts ...forgeapi.Option) *daemon {
	t.Helper()
	d, _ := newBareDaemon(t, runner)
	useFakeGitHub(t, d, testInstallation, handler, opts...)
	d.installationID = testInstallation
	return d
}

// TestRepoTimeoutFitsInTheTokensLife: the per-run cap ends well
// before the hour its installation token lasts, so no run outlives its
// token.
func TestRepoTimeoutFitsInTheTokensLife(t *testing.T) {
	if repoTimeout > installationTokenLife-2*time.Minute {
		t.Errorf("repoTimeout = %s, want it at least 2m inside the token's %s", repoTimeout, installationTokenLife)
	}
}

// TestAppPass_ARepositoryRunStopsAtItsCapOrTheDeadline: a repository's run
// gets the shorter of its 15-minute cap and the time left before RUN_TIMEOUT.
func TestAppPass_ARepositoryRunStopsAtItsCapOrTheDeadline(t *testing.T) {
	for _, tc := range []struct {
		name             string
		runTimeout, want time.Duration
	}{
		{"the repository's cap", time.Hour, repoTimeout},
		{"the time RUN_TIMEOUT leaves", 10 * time.Minute, 10 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useRoots(t)
			d := appModeDaemon(t, recordingRunner("true", nil), func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(w, http.StatusCreated, tokenBody())
			})
			d.timeout = tc.runTimeout
			var got time.Duration
			d.runOnce = discovering(func(_ context.Context, timeout time.Duration, _ string, _ *launch, _ runCommand) runResult {
				got = timeout
				return runResult{outcome: runComplete}
			})
			j := newJob("interval", nil, nil)
			d.execute(t.Context(), t.Context().Done(), j)
			<-j.Result()
			if got > tc.want || got < tc.want-5*time.Second {
				t.Errorf("repository run timeout = %s, want %s", got, tc.want)
			}
		})
	}
}

// TestExecute_AppModeMintsWithTheAppIDAndRenovatesPermissions: a
// repository's token request carries the App's JWT and asks for
// renovatePermissions alone, over that repository's ID alone.
func TestExecute_AppModeMintsWithTheAppIDAndRenovatesPermissions(t *testing.T) {
	useRoots(t)
	var gotMethod, gotPath, gotAuth string
	var gotBody []byte
	d := appModeDaemon(t, recordingRunner("true", nil), func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath, gotAuth = r.Method, r.URL.Path, r.Header.Get("Authorization")
		if r.Body != nil {
			gotBody, _ = io.ReadAll(r.Body)
		}
		writeJSON(w, http.StatusCreated, tokenBody())
	})

	j := newJob("interval", nil, nil)
	d.execute(t.Context(), t.Context().Done(), j)
	if out := <-j.Result(); !out.OK {
		t.Fatalf("run outcome ok = false (reason %q), want a minted token and a run", out.Reason)
	}

	if gotMethod != http.MethodPost || gotPath != "/app/installations/77/access_tokens" {
		t.Errorf("request = %s %s, want POST /app/installations/77/access_tokens", gotMethod, gotPath)
	}
	jwt, ok := strings.CutPrefix(gotAuth, "Bearer ")
	if !ok {
		t.Fatalf("Authorization = %q, want a Bearer JWT", gotAuth)
	}
	if iss, want := verifyJWT(t, jwt)["iss"], strconv.Itoa(d.app.appID); iss != want {
		t.Errorf("bearer JWT iss = %v, want the App ID %s", iss, want)
	}
	wantGrant(t, gotBody, []int64{testRepoID})
}

// TestRunGrant: a run's token asks for the repository permissions
// Renovate's GitHub App documentation lists, written out here so a change
// to the list fails, over the repositories named, or the whole installation.
func TestRunGrant(t *testing.T) {
	documented := map[string]string{
		"administration": "read", "checks": "write", "contents": "write", "issues": "write", "merge_queues": "write",
		"metadata": "read", "pull_requests": "write", "statuses": "write", "vulnerability_alerts": "read", "workflows": "write",
	}
	for _, ids := range [][]int64{nil, {42}} {
		if g := runGrant(ids...); !maps.Equal(g.Permissions, documented) || !slices.Equal(g.RepositoryIDs, ids) || g.Repositories != nil {
			t.Errorf("runGrant(%v) = %+v, want the documented permissions over %v", ids, g, ids)
		}
	}
}

// wantGrant fails t unless body, a token request's, asks for
// renovatePermissions over ids, or over the whole installation for none.
func wantGrant(t *testing.T, body []byte, ids []int64) {
	t.Helper()
	var got struct {
		Permissions   map[string]string `json:"permissions"`
		Repositories  []string          `json:"repositories"`
		RepositoryIDs []int64           `json:"repository_ids"`
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("token request body %q is not JSON: %v", body, err)
	}
	if !maps.Equal(got.Permissions, renovatePermissions) || got.Repositories != nil || !slices.Equal(got.RepositoryIDs, ids) {
		t.Errorf("token request asks %+v, want renovatePermissions over %v", got, ids)
	}
}

// TestExecute_RevokesTheRunsTokenAtItsEnd: every token a pass got, the
// listing's and each repository's, ends at GitHub afterwards, whatever
// Renovate did, and a revoke that fails leaves the run's outcome alone with
// one warning each. Not parallel: it swaps the global slog default.
func TestExecute_RevokesTheRunsTokenAtItsEnd(t *testing.T) {
	for _, tc := range []struct {
		name, exit string
		status     int
		ok         bool
	}{
		{"a complete run", "0", http.StatusNoContent, true},
		{"a failed repository run", "1", http.StatusNoContent, false},
		{"a revoke GitHub refuses", "0", http.StatusForbidden, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useRoots(t)
			rec := capture.Default(t)
			d, _ := newBareDaemon(t, func(l *launch) []string {
				if l.report == discoveredFile {
					return []string{"/bin/sh", "-c", reported(l, "exit 0")}
				}
				return []string{"/bin/sh", "-c", reported(l, "exit "+tc.exit)}
			})
			revoked := useFakeGitHub(t, d, testInstallation, func(w http.ResponseWriter, r *http.Request) {
				writeJSON(w, http.StatusCreated, tokenBody())
			}, forgeapi.WithRetries(0))
			revoked.status = tc.status
			j := newJob("interval", nil, nil)
			d.execute(t.Context(), t.Context().Done(), j)
			if out := <-j.Result(); out.OK != tc.ok {
				t.Errorf("run outcome ok = %v (reason %q), want %v", out.OK, out.Reason, tc.ok)
			}
			got := revoked.got()
			if len(got) != 2 || !strings.Contains(got[0], testToken) || !strings.Contains(got[1], testToken) {
				t.Errorf("revokes = %q, want the listing token's and the repository token's", got)
			}
			if n, want := rec.CountLevel(slog.LevelWarn, "github app installation token not revoked; it ends at its expiry"), 2*boolDigit(tc.status != http.StatusNoContent); n != want {
				t.Errorf("not-revoked warnings = %d, want %d", n, want)
			}
		})
	}
}

func TestExecute_AppModeRunsRenovateWithTheMintedToken(t *testing.T) {
	useRoots(t)
	d := appModeDaemon(t, shellAssertRunner(`[ "$RENOVATE_TOKEN" = "`+testToken+`" ]`),
		func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, http.StatusCreated, tokenBody()) })

	j := newJob("external", nil, []string{"PATH=" + os.Getenv("PATH")})
	d.execute(t.Context(), t.Context().Done(), j)

	if out := <-j.Result(); !out.OK {
		t.Errorf("run outcome ok = false (reason %q), want the child to see the minted token", out.Reason)
	}
}

// TestExecute_AppModeDropsATriggersGitHubToken: in App mode a trigger's
// variable RUN_KEEP_ENV does not list never reaches the run, which runs,
// and drs names it alone; one RUN_KEEP_ENV lists reaches it, with a warning
// that names what it holds. Serial: swaps slog.Default.
func TestExecute_AppModeDropsATriggersGitHubToken(t *testing.T) {
	for _, tc := range []struct {
		name, keep, check, want, attr, value string
	}{
		{"not listed", "", `[ -z "${RENOVATE_PACKAGES_PAT+set}" ]`, "renovate runs do not inherit these variables", "settings", "[RENOVATE_PACKAGES_PAT]"},
		{"listed in RUN_KEEP_ENV", "RENOVATE_PACKAGES_PAT", `[ "$RENOVATE_PACKAGES_PAT" = "` + testPAT + `" ]`, "a variable RUN_KEEP_ENV names is passed to renovate runs", "setting", "RENOVATE_PACKAGES_PAT"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useRoots(t)
			rec := capture.Default(t)
			d := appModeDaemon(t, shellAssertRunner(`[ "$RENOVATE_TOKEN" = "`+testToken+`" ] && `+tc.check),
				func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, http.StatusCreated, tokenBody()) })
			d.keepEnv = strings.Split(tc.keep, ",")
			j := newJob("external", nil, []string{"RENOVATE_PACKAGES_PAT=" + testPAT})
			d.execute(t.Context(), t.Context().Done(), j)

			if out := <-j.Result(); !out.OK {
				t.Errorf("run outcome = %+v, want the run to start and its check to pass", out)
			}
			w := requireSingle(t, rec, slog.LevelWarn, tc.want)
			if got := requireRecordAttr(t, w, tc.attr).String(); got != tc.value {
				t.Errorf("%s = %q, want %q", tc.attr, got, tc.value)
			}
			if key, value, found := leakedRecord(rec, "A1b2C3d4"); found {
				t.Errorf("record attribute %s = %q holds the token's value", key, value)
			}
		})
	}
}

// TestExecute_AppModeWithoutAForwardedEnvKeepsTheDaemonEnvironment covers
// the built-in schedule, whose jobs carry a nil env: the run gets what
// RUN_KEEP_ENV lists of drs's environment and nothing else of it.
func TestExecute_AppModeWithoutAForwardedEnvKeepsTheDaemonEnvironment(t *testing.T) {
	useRoots(t)
	t.Setenv("RENOVATE_TEST_AMBIENT", "from-the-daemon")
	t.Setenv("RENOVATE_TEST_UNLISTED", "from-the-daemon")
	d := appModeDaemon(t, shellAssertRunner(
		`[ "$RENOVATE_TOKEN" = "`+testToken+`" ] && [ "$RENOVATE_TEST_AMBIENT" = "from-the-daemon" ] && [ -z "${RENOVATE_TEST_UNLISTED+set}" ]`,
	),
		func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, http.StatusCreated, tokenBody()) })
	d.keepEnv = []string{"RENOVATE_TEST_AMBIENT"}

	j := newJob("interval", nil, nil)
	d.execute(t.Context(), t.Context().Done(), j)

	if out := <-j.Result(); !out.OK {
		t.Errorf("run outcome ok = false (reason %q), want the child to see the minted token and the listed variable alone", out.Reason)
	}
}

func TestExecute_TokenModeLeavesTheForwardedTokenAlone(t *testing.T) {
	useRoots(t)
	d, _ := newBareDaemon(t, shellAssertRunner(`[ "$RENOVATE_TOKEN" = "pat-from-the-exec" ]`))

	j := newJob("external", nil, []string{"RENOVATE_TOKEN=pat-from-the-exec", "PATH=" + os.Getenv("PATH")})
	d.execute(t.Context(), t.Context().Done(), j)

	if out := <-j.Result(); !out.OK {
		t.Errorf("run outcome ok = false (reason %q), want the child to see the forwarded PAT unchanged", out.Reason)
	}
}

// TestExecute_ResolvesTheSingleInstallationWhenNoIDIsSet is not parallel: it
// swaps the global slog default.
func TestExecute_ResolvesTheSingleInstallationWhenNoIDIsSet(t *testing.T) {
	useRoots(t)
	rec := capture.Default(t)
	var posted []string
	d, _ := newBareDaemon(t, recordingRunner("true", nil))
	useFakeGitHub(t, d, 0, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/app/installations" {
			writeJSON(w, http.StatusOK, `[{"id":91,"account":{"login":"octo"}}]`)
			return
		}
		posted = append(posted, r.URL.Path)
		writeJSON(w, http.StatusCreated, tokenBody())
	})

	for range 2 {
		j := newJob("interval", nil, nil)
		d.execute(t.Context(), t.Context().Done(), j)
		if out := <-j.Result(); !out.OK {
			t.Fatalf("run outcome ok = false (reason %q), want the resolved installation's token", out.Reason)
		}
	}

	// Each pass mints its listing token and its repository's.
	if want := slices.Repeat([]string{"/app/installations/91/access_tokens"}, 4); !slices.Equal(posted, want) {
		t.Errorf("token requests = %q, want %q", posted, want)
	}
	if got := rec.CountExact("github app installation resolved"); got != 1 {
		t.Errorf("'github app installation resolved' lines = %d, want 1: the installation stayed the same", got)
	}
}

// TestExecute_TheNextRunFindsAReinstall covers an App reinstalled under a
// new installation ID: the pass on the old ID fails, and the next pass's own
// sources look the installation up again, mint for the new one, the
// repository's token still naming that repository's ID alone, and log it
// once. Not parallel: it swaps the global slog default.
func TestExecute_TheNextRunFindsAReinstall(t *testing.T) {
	useRoots(t)
	var mu sync.Mutex
	installed, minted, bodies := "42", []string(nil), [][]byte(nil)
	stale := false
	handler := func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodGet && r.URL.Path == "/app/installations" {
			found := installed
			if stale {
				found, stale = "42", false
			}
			writeJSON(w, http.StatusOK, `[{"id":`+found+`,"account":{"login":"octo"}}]`)
			return
		}
		if r.URL.Path != "/app/installations/"+installed+"/access_tokens" {
			writeJSON(w, http.StatusNotFound, `{"message":"Not Found"}`)
			return
		}
		body, _ := io.ReadAll(r.Body)
		minted, bodies = append(minted, installed), append(bodies, body)
		writeJSON(w, http.StatusCreated, tokenBody())
	}
	rec := capture.Default(t)
	d, _ := newBareDaemon(t, recordingRunner("true", nil))
	useFakeGitHub(t, d, 0, handler)
	run := func() trigger.Result {
		t.Helper()
		j := newJob("interval", nil, nil)
		d.execute(t.Context(), t.Context().Done(), j)
		return <-j.Result()
	}

	if out := run(); !out.OK {
		t.Fatalf("run before the reinstall = ok false (reason %q), want a token for installation 42", out.Reason)
	}
	mu.Lock()
	installed, stale = "43", true
	mu.Unlock()
	if out := run(); out.OK || out.Reason != mintFailedReason {
		t.Fatalf("run whose lookup still finds 42 = ok %v reason %q, want a failure with %q", out.OK, out.Reason, mintFailedReason)
	}
	if out := run(); !out.OK {
		t.Fatalf("next run = ok false (reason %q), want a token for installation 43", out.Reason)
	}

	if !slices.Equal(minted, []string{"42", "42", "43", "43"}) {
		t.Errorf("tokens minted for %q, want each good pass's two for its installation", minted)
	}
	if got := rec.AttrValuesExact("github app installation token issued", "installation_id"); !slices.Equal(got, []string{"42", "42", "43", "43"}) {
		t.Errorf("issued lines' installation_id = %q, want the installation each token was minted for", got)
	}
	if len(bodies) == 4 {
		wantGrant(t, bodies[3], []int64{testRepoID})
	}
	if got := rec.AttrValuesExact("github app installation resolved", "installation_id"); !slices.Equal(got, []string{"42", "43"}) {
		t.Errorf("resolved lines' installation_id = %q, want [42 43]: one line for each installation", got)
	}
}

// TestExecute_TokenFailureFailsTheRunWithoutStartingRenovate covers the
// refusals only a human can repair. Not parallel: it swaps the global slog
// default.
func TestExecute_TokenFailureFailsTheRunWithoutStartingRenovate(t *testing.T) {
	tests := []struct {
		handler  http.HandlerFunc
		name     string
		wantHint string
	}{
		{
			name:     "a rejected key",
			wantHint: envAppID,
			handler: func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(w, http.StatusUnauthorized, `{"message":"Bad credentials"}`)
			},
		},
		{
			name:     "a missing installation",
			wantHint: envAppInstallationID,
			handler: func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(w, http.StatusNotFound, `{"message":"Not Found"}`)
			},
		},
		{
			name:     "a permission the App does not grant",
			wantHint: "Renovate's documented permissions",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(w, http.StatusUnprocessableEntity, `{"message":"The permissions requested are not granted to this installation."}`)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			useRoots(t)
			rec := capture.Default(t)
			var started [][]string
			d := appModeDaemon(t, recordingRunner("true", &started), tt.handler)
			d.status.Set(true)

			j := newJob("interval", nil, nil)
			d.execute(t.Context(), t.Context().Done(), j)

			out := <-j.Result()
			if out.OK || out.Reason != mintFailedReason {
				t.Errorf("outcome = ok %v reason %q, want a failure with reason %q", out.OK, out.Reason, mintFailedReason)
			}
			if len(started) != 0 {
				t.Errorf("renovate started %d times, want 0 without a token", len(started))
			}
			if d.status.Healthy() {
				t.Error("health marker healthy after a token failure, want unhealthy")
			}
			if !rec.AttrContains("github app token request failed", "hint", tt.wantHint) {
				t.Errorf("the failure line's hint does not name %s", tt.wantHint)
			}
		})
	}
}

// TestExecute_SeveralInstallationsFailTheRunNamingTheCount is not parallel: it
// swaps the global slog default.
func TestExecute_SeveralInstallationsFailTheRunNamingTheCount(t *testing.T) {
	useRoots(t)
	rec := capture.Default(t)
	d, _ := newBareDaemon(t, recordingRunner("true", nil))
	useFakeGitHub(t, d, 0, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, `[{"id":1,"account":{"login":"a"}},{"id":2,"account":{"login":"b"}}]`)
	})

	j := newJob("interval", nil, nil)
	d.execute(t.Context(), t.Context().Done(), j)

	if out := <-j.Result(); out.OK || out.Reason != mintFailedReason {
		t.Errorf("outcome = ok %v reason %q, want a failure with reason %q", out.OK, out.Reason, mintFailedReason)
	}
	if !rec.AttrContains("github app token request failed", "error", "2 installations") {
		t.Error("the failure line's error does not name the 2 installations")
	}
	if !rec.AttrContains("github app token request failed", "hint", envAppInstallationID) {
		t.Errorf("the failure line's hint does not name %s", envAppInstallationID)
	}
}

// TestTransientMintError separates what a GitHub outage causes from a fault
// that waiting does not fix, over the answers GitHub gives a token request.
func TestTransientMintError(t *testing.T) {
	t.Parallel()
	tests := []struct {
		header http.Header
		name   string
		status int
		want   bool
	}{
		{name: "a server error", status: http.StatusServiceUnavailable, want: true},
		{name: "a secondary rate limit", status: http.StatusTooManyRequests, want: true},
		{name: "a spent primary rate limit", status: http.StatusForbidden, header: http.Header{"X-Ratelimit-Remaining": {"0"}}, want: true},
		{name: "a rejected key", status: http.StatusUnauthorized},
		{name: "a missing installation", status: http.StatusNotFound},
		{name: "a suspended installation", status: http.StatusForbidden},
		{name: "a refused grant", status: http.StatusUnprocessableEntity},
		{name: "an answer that settles nothing", status: http.StatusBadRequest, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			src := fakeGitHub(t, fakeApp(t, testInstallation), func(w http.ResponseWriter, _ *http.Request) {
				maps.Copy(w.Header(), tt.header)
				writeJSON(w, tt.status, `{"message":"refused"}`)
			}, forgeapi.WithRetries(0))

			_, err := src.Mint(t.Context())
			if err == nil {
				t.Fatalf("Mint() error = nil for HTTP %d, want a failure", tt.status)
			}
			if got := transientMintError(err); got != tt.want {
				t.Errorf("transientMintError(%v) = %v, want %v", err, got, tt.want)
			}
		})
	}
	t.Run("a GitHub that never answers", func(t *testing.T) {
		t.Parallel()
		src := fakeGitHub(t, fakeApp(t, testInstallation), nil, forgeapi.WithWireTransport(hangingTransport{}),
			forgeapi.WithRetries(0), forgeapi.WithOperationTimeout(300*time.Millisecond))

		_, err := src.Mint(t.Context())
		if err == nil {
			t.Fatal("Mint() error = nil from a GitHub that never answers, want the budget's end")
		}
		if !transientMintError(err) {
			t.Errorf("transientMintError(%v) = false, want true: the mint's budget ran out", err)
		}
	})
}

// hangingTransport accepts every request and never answers it, as a GitHub
// holding the connection open does.
type hangingTransport struct{}

func (hangingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	<-r.Context().Done()
	return nil, r.Context().Err()
}

// TestExecute_TokenOutageIsToleratedForTheGrace covers a GitHub outage: like
// a repository error it passes as a warning until it has lasted failureGrace,
// while a rejected key (above) fails at once.
func TestExecute_TokenOutageIsToleratedForTheGrace(t *testing.T) {
	useRoots(t)
	var started [][]string
	d := appModeDaemon(t, recordingRunner("true", &started),
		func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusServiceUnavailable, `{"message":"unavailable"}`)
		}, forgeapi.WithRetries(0))
	d.status.Set(true)
	run := func() trigger.Result {
		t.Helper()
		j := newJob("interval", nil, nil)
		d.execute(t.Context(), t.Context().Done(), j)
		return <-j.Result()
	}

	if out := run(); !out.OK || out.Reason != toleratedReason {
		t.Fatalf("token outage = ok %v reason %q, want ok with %q", out.OK, out.Reason, toleratedReason)
	}
	if !d.status.Healthy() {
		t.Error("health unhealthy after a tolerated token outage, want it untouched")
	}

	d.failingSince = d.failingSince.Add(-failureGrace)
	if out := run(); out.OK || out.Reason != mintFailedReason {
		t.Errorf("token outage past the grace = ok %v reason %q, want a failure with %q", out.OK, out.Reason, mintFailedReason)
	}
	if d.status.Healthy() {
		t.Error("health healthy after a token outage lasting the grace, want unhealthy")
	}
	if len(started) != 0 {
		t.Errorf("renovate started %d times, want 0 without a token", len(started))
	}
}

// rateLimitedGitHub answers the first limited token requests 429 with
// Retry-After: 30, and every later one with a token, recording when each
// request arrived.
func rateLimitedGitHub(limited ...int) (http.HandlerFunc, func() []time.Time, func() [][]byte) {
	var mu sync.Mutex
	var asked []time.Time
	var bodies [][]byte
	handler := func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		asked, bodies = append(asked, time.Now()), append(bodies, body)
		n := len(asked)
		mu.Unlock()
		if slices.Contains(limited, n) {
			w.Header().Set("Retry-After", "30")
			writeJSON(w, http.StatusTooManyRequests, `{"message":"You have exceeded a secondary rate limit"}`)
			return
		}
		writeJSON(w, http.StatusCreated, tokenBody())
	}
	return handler, func() []time.Time {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(asked)
		}, func() [][]byte {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(bodies)
		}
}

// TestExecute_RateLimitedMintDelaysTheRunUntilGitHubsWait covers a
// rate-limited token request, the listing's or a repository's: the same
// source mints again, with the same grant, the repository's still naming its
// ID alone, once GitHub's wait has passed, sending nothing before it, and
// then Renovate starts. Not parallel: it swaps the global slog default.
func TestExecute_RateLimitedMintDelaysTheRunUntilGitHubsWait(t *testing.T) {
	for _, tc := range []struct {
		name    string
		limited int
		grants  [][]int64 // nil for the listing's grant
	}{
		{"the listing token", 1, [][]int64{nil, nil, {testRepoID}}},
		{"a repository's token", 2, [][]int64{nil, {testRepoID}, {testRepoID}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useRoots(t)
			synctest.Test(t, func(t *testing.T) {
				rec := capture.Default(t)
				handler, asked, bodies := rateLimitedGitHub(tc.limited)
				d := appModeDaemon(t, nil, handler)
				var runs int
				d.runOnce = discovering(func(context.Context, time.Duration, string, *launch, runCommand) runResult {
					runs++
					return runResult{outcome: runComplete}
				})

				j := newJob("interval", nil, nil)
				d.execute(t.Context(), t.Context().Done(), j)

				if out := <-j.Result(); !out.OK || out.Reason != "" {
					t.Errorf("outcome = ok %v reason %q, want the delayed run's success", out.OK, out.Reason)
				}
				if runs != 1 {
					t.Errorf("renovate started %d times for the repository, want once after GitHub's wait", runs)
				}
				got := asked()
				if len(got) != 3 {
					t.Fatalf("token requests = %d, want 3: the limited one again after the wait, and the other", len(got))
				}
				if waited := got[tc.limited].Sub(got[tc.limited-1]); waited < 30*time.Second {
					t.Errorf("the request after the limited one went %s after it, want no sooner than GitHub's 30s", waited)
				}
				for i, body := range bodies() {
					if ids := tc.grants[i]; ids == nil {
						wantListingGrant(t, body)
					} else {
						wantGrant(t, body, ids)
					}
				}
				if wait, ok := rec.Attr("renovate run delayed: github app token rate-limited", "retry_after"); !ok || wait.Duration() != 30*time.Second {
					t.Errorf("delayed line retry_after = %v (found %v), want GitHub's 30s", wait, ok)
				}
				if n := rec.CountExact("renovate run skipped: github app token unavailable"); n != 0 {
					t.Errorf("skipped lines = %d, want 0: a rate limit delays the run", n)
				}
				if !d.failingSince.IsZero() {
					t.Errorf("failingSince = %v, want zero: a wait is no failure", d.failingSince)
				}
			})
		})
	}
}

// TestExecute_ShutdownDuringARateLimitWaitCancelsTheRun is not parallel: it
// swaps the global slog default.
func TestExecute_ShutdownDuringARateLimitWaitCancelsTheRun(t *testing.T) {
	useRoots(t)
	synctest.Test(t, func(t *testing.T) {
		rec := capture.Default(t)
		handler, asked, _ := rateLimitedGitHub(1)
		d := appModeDaemon(t, nil, handler)
		reg := measure.NewRegistry(metricsPrefix)
		d.metrics = newRunMetrics(reg, "external", "app", runBoot{})
		var runs int
		d.runOnce = discovering(func(context.Context, time.Duration, string, *launch, runCommand) runResult {
			runs++
			return runResult{outcome: runComplete}
		})
		shutdown, stop := context.WithCancel(t.Context())
		defer stop()

		j := newJob("interval", nil, nil)
		go d.execute(context.WithoutCancel(shutdown), shutdown.Done(), j)
		synctest.Wait()
		stop()

		if out := <-j.Result(); out.OK || out.Reason != shutdownCancelReason {
			t.Errorf("outcome = ok %v reason %q, want the shutdown's cancel %q", out.OK, out.Reason, shutdownCancelReason)
		}
		if runs != 0 || len(asked()) != 1 {
			t.Errorf("renovate started %d times after %d token requests, want none after the limited one", runs, len(asked()))
		}
		if !rec.AttrContains("run cancelled by shutdown", "stage", "token wait") {
			t.Error("no 'run cancelled by shutdown' line with stage \"token wait\"")
		}
		if n := rec.CountExact(runFinishedMsg); n != 0 {
			t.Errorf("%q lines = %d, want 0: a run cancelled during the wait never completed", runFinishedMsg, n)
		}
		for key, v := range series(t, reg) {
			if strings.Contains(key, "_runs_total{") && v != 0 {
				t.Errorf("%s = %v, want 0 after a run cancelled during the wait", key, v)
			}
		}
	})
}

// TestExecute_ARateLimitWaitCountsNothingTowardTheGrace covers a run that
// waits out two hour-long rate limits and then fails in a way an outage
// causes: its failures count from the end of the wait, so a second failing
// run straight after it is still tolerated.
func TestExecute_ARateLimitWaitCountsNothingTowardTheGrace(t *testing.T) {
	tests := []struct {
		after   http.HandlerFunc
		outcome runOutcome
		name    string
	}{
		{
			name: "a token outage after the wait",
			after: func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(w, http.StatusServiceUnavailable, `{"message":"unavailable"}`)
			},
			outcome: runComplete,
		},
		{
			name:    "a repository error after the wait",
			after:   func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, http.StatusCreated, tokenBody()) },
			outcome: runRepositoryError,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			useRoots(t)
			synctest.Test(t, func(t *testing.T) {
				var mu sync.Mutex
				var asked []time.Time
				d := appModeDaemon(t, nil, func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					asked = append(asked, time.Now())
					n := len(asked)
					mu.Unlock()
					if n <= 2 {
						w.Header().Set("Retry-After", "3600")
						writeJSON(w, http.StatusTooManyRequests, `{"message":"You have exceeded a secondary rate limit"}`)
						return
					}
					tt.after(w, r)
				}, forgeapi.WithRetries(0))
				d.timeout = 3 * time.Hour
				d.runOnce = discovering(func(context.Context, time.Duration, string, *launch, runCommand) runResult {
					return runResult{outcome: tt.outcome}
				})
				run := func() trigger.Result {
					t.Helper()
					j := newJob("interval", nil, nil)
					d.execute(t.Context(), t.Context().Done(), j)
					return <-j.Result()
				}

				if out := run(); !out.OK || out.Reason != toleratedReason {
					t.Fatalf("first failing run after the wait = ok %v reason %q, want ok with %q", out.OK, out.Reason, toleratedReason)
				}
				mu.Lock()
				got := slices.Clone(asked)
				mu.Unlock()
				if len(got) < 3 || got[2].Sub(got[0]) < 2*time.Hour {
					t.Fatalf("token requests = %v, want the third after GitHub's two hour-long waits", got)
				}
				afterWait := got[2]
				if d.failingSince.Before(afterWait.Add(-time.Second)) {
					t.Errorf("failingSince is %s before the request after the wait, want no earlier than it", afterWait.Sub(d.failingSince))
				}
				if out := run(); !out.OK || out.Reason != toleratedReason {
					t.Errorf("second failing run straight after = ok %v reason %q, want ok with %q: the failures have lasted minutes", out.OK, out.Reason, toleratedReason)
				}
			})
		})
	}
}

// TestExecute_TokenNeverReachesTheLog renders every scheduler line at debug,
// through a mint GitHub answers 502, a successful run and a failed one, and requires
// neither the token nor the JWT in the output. Not parallel: it swaps the
// global slog default.
func TestExecute_TokenNeverReachesTheLog(t *testing.T) {
	useRoots(t)
	var buf bytes.Buffer
	var mu sync.Mutex
	capture.SwapDefault(t, slog.New(slog.NewTextHandler(&lockedWriter{w: &buf, mu: &mu}, &slog.HandlerOptions{Level: slog.LevelDebug})))

	var calls atomic.Int32
	var jwts []string
	d := appModeDaemon(t, recordingRunner("false", nil), func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		jwts = append(jwts, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		mu.Unlock()
		switch calls.Add(1) {
		case 1:
			writeJSON(w, http.StatusBadGateway, `{"message":"Server Error"}`)
		case 2:
			writeJSON(w, http.StatusCreated, tokenBody())
		default:
			writeJSON(w, http.StatusCreated, `{"token":"`+testToken)
		}
	}, forgeapi.WithRetries(1))

	for range 2 {
		j := newJob("interval", []string{"owner/repo"}, nil)
		d.execute(t.Context(), t.Context().Done(), j)
		<-j.Result()
	}

	mu.Lock()
	defer mu.Unlock()
	logged := buf.String()
	if !strings.Contains(logged, "github app installation token issued") {
		t.Fatalf("log lacks the issued line, so the test did not reach a mint:\n%s", logged)
	}
	if strings.Contains(logged, testToken) {
		t.Errorf("log carries the installation token:\n%s", logged)
	}
	for _, jwt := range jwts {
		if jwt != "" && strings.Contains(logged, jwt) {
			t.Errorf("log carries the App JWT:\n%s", logged)
		}
	}
}

// TestExecute_AReflectedJWTNeverReachesTheLog uses a server that echoes the
// bearer JWT in its error message, which no line may carry. Not parallel: it
// swaps the global slog default.
func TestExecute_AReflectedJWTNeverReachesTheLog(t *testing.T) {
	tests := []struct {
		name   string
		status int
	}{
		{name: "a rejected key", status: http.StatusUnauthorized},
		{name: "a refused grant", status: http.StatusUnprocessableEntity},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			useRoots(t)
			var buf bytes.Buffer
			var mu sync.Mutex
			capture.SwapDefault(t, slog.New(slog.NewTextHandler(&lockedWriter{w: &buf, mu: &mu}, &slog.HandlerOptions{Level: slog.LevelDebug})))
			var jwts []string
			d := appModeDaemon(t, recordingRunner("true", nil), func(w http.ResponseWriter, r *http.Request) {
				jwt := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
				mu.Lock()
				jwts = append(jwts, jwt)
				mu.Unlock()
				writeJSON(w, tt.status, `{"message":"echoed `+jwt+`"}`)
			})

			j := newJob("interval", nil, nil)
			d.execute(t.Context(), t.Context().Done(), j)
			<-j.Result()

			mu.Lock()
			defer mu.Unlock()
			logged := buf.String()
			if !strings.Contains(logged, "github app token request failed") {
				t.Fatalf("log lacks the failure line, so the test did not reach a refusal:\n%s", logged)
			}
			if strings.Contains(logged, "echoed") {
				t.Errorf("log carries GitHub's message:\n%s", logged)
			}
			for _, jwt := range jwts {
				// A length cap alone would keep the header, the claims and part
				// of the signature, so look for a signature fragment.
				sig := jwt[strings.LastIndex(jwt, ".")+1:]
				if strings.Contains(logged, sig[:16]) {
					t.Errorf("log carries the reflected App JWT:\n%s", logged)
				}
			}
		})
	}
}

type lockedWriter struct {
	w  *bytes.Buffer
	mu *sync.Mutex
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// TestRunDaemon_DatesTheDeadlineOneLeaseAfterTheStartupRunInAppMode reads the
// page a real App-mode daemon serves after its startup run: the deadline sits
// two intervals and one RUN_TIMEOUT after the run ended, as in token mode. Not parallel: it sets githubOptions and uses healthMarkerPath().
func TestRunDaemon_DatesTheDeadlineOneLeaseAfterTheStartupRunInAppMode(t *testing.T) {
	const (
		interval   = time.Hour
		runTimeout = 30 * time.Minute
	)
	addr := freeAddr(t)
	useRoots(t)
	t.Setenv("RUN_INTERVAL", interval.String())
	t.Setenv("RUN_TIMEOUT", runTimeout.String())
	t.Setenv("METRICS_LISTEN_ADDR", addr)
	t.Setenv(envAppID, strconv.Itoa(testAppID))
	t.Setenv(envAppInstallationID, strconv.Itoa(testInstallation))
	t.Setenv(envAppKeyFile, writeKeyFile(t, false))
	t.Setenv(envAppKeyInline, "")
	github, _ := fakeInstallation(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusCreated, tokenBody())
	})
	githubOptions = []forgeapi.Option{forgeapi.WithWireTransport(handlerTransport(github)), forgeapi.WithRetries(0)}
	t.Cleanup(func() { githubOptions = nil })

	cancel, done, runErr := startDaemonForTest(t, recordingRunner("true", nil))
	var body string
	waitFor(t, 10*time.Second, func() bool {
		_, body = getMetrics(t, addr)
		return strings.Contains(body, metricsPrefix+`_last_success_timestamp_seconds{scope="full"}`)
	}, "the startup run never completed")
	var ended float64
	for line := range strings.SplitSeq(body, "\n") {
		if v, ok := strings.CutPrefix(line, metricsPrefix+`_last_success_timestamp_seconds{scope="full"} `); ok {
			ended, _ = strconv.ParseFloat(v, 64)
		}
	}
	lease := 2*interval + runTimeout
	if got, want := sampleValue(t, body, metricsPrefix+"_run_deadline_timestamp_seconds"), ended+lease.Seconds(); got != want {
		t.Errorf("run_deadline_timestamp_seconds = %.0f, want the run's end %.0f plus %s", got, ended, lease)
	}
	cancel()
	awaitDaemonStopped(t, done)
	if err := *runErr; err != nil {
		t.Errorf("runDaemon() = %v, want nil", err)
	}
}

// TestRunDaemon_TokenModeNamesNoVariable: in token mode every run gets drs's
// environment, so the start names no variable, not even a GitHub token.
// Serial: swaps slog.Default and the environment.
func TestRunDaemon_TokenModeNamesNoVariable(t *testing.T) {
	useRoots(t)
	clearAppEnv(t)
	t.Setenv("RUN_INTERVAL", "off")
	t.Setenv("RENOVATE_TOKEN", "start-operator-token")
	t.Setenv("RENOVATE_PACKAGES_PAT", testPAT)
	rec := capture.Default(t)
	cancel, done, runErr := startDaemonForTest(t, recordingRunner("true", nil))
	waitFor(t, 2*time.Second, func() bool {
		_, ok := findRecord(rec, "github auth mode")
		return ok
	}, "drs did not log its auth mode")
	cancel()
	awaitDaemonStopped(t, done)
	if *runErr != nil {
		t.Errorf("runDaemon() = %v, want nil", *runErr)
	}
	for _, msg := range []string{
		"renovate runs do not inherit these variables", "renovate runs do not get this variable",
		"a variable RUN_KEEP_ENV names is passed to renovate runs: each repository's code can read it",
	} {
		if _, found := findRecord(rec, msg); found {
			t.Errorf("token mode logged %q, want no variable named", msg)
		}
	}
}

// TestRunDaemon_AppModeLogsWhatRunsDoNotGet: at start in App mode drs names,
// by name alone, the variables of its own environment no run inherits, and
// warns of RENOVATE_TOKEN and of a listed one classify flags, with no value.
// Serial: swaps slog.Default and the environment.
func TestRunDaemon_AppModeLogsWhatRunsDoNotGet(t *testing.T) {
	useRoots(t)
	clearAppEnv(t)
	t.Setenv("RUN_INTERVAL", "off")
	t.Setenv(envAppID, "4242")
	t.Setenv(envAppKeyFile, writeKeyFile(t, false))
	t.Setenv("RENOVATE_PACKAGES_PAT", testPAT)
	t.Setenv("RENOVATE_TOKEN", "start-operator-token")
	t.Setenv("RENOVATE_REDIS_URL", "redis://user:start-redis-password@redis.invalid")
	t.Setenv("RENOVATE_HOST_RULES", "[{matchHost: 'ghcr.io', password: 'json5-password'}]")
	t.Setenv(envRunKeepEnv, "RENOVATE_REDIS_URL")
	rec := capture.Default(t)
	cancel, done, runErr := startDaemonForTest(t, recordingRunner("true", nil))
	waitFor(t, 2*time.Second, func() bool {
		_, ok := findRecord(rec, "renovate runs do not inherit these variables")
		return ok
	}, "drs did not name the variables runs do not inherit")
	cancel()
	awaitDaemonStopped(t, done)
	if *runErr != nil {
		t.Errorf("runDaemon() = %v, want nil", *runErr)
	}
	omitted, _ := findRecord(rec, "renovate runs do not inherit these variables")
	names, _ := requireRecordAttr(t, omitted, "settings").Any().([]string)
	for name, want := range map[string]bool{
		"RENOVATE_PACKAGES_PAT": true, "RENOVATE_HOST_RULES": true, "RENOVATE_REDIS_URL": false, "RENOVATE_TOKEN": false, envAppKeyFile: false, "HOME": false,
	} {
		if slices.Contains(names, name) != want {
			t.Errorf("settings = %q, want %s among them: %t", names, name, want)
		}
	}
	for msg, setting := range map[string]string{
		"renovate runs do not get this variable":                                                       "RENOVATE_TOKEN",
		"a variable RUN_KEEP_ENV names is passed to renovate runs: each repository's code can read it": "RENOVATE_REDIS_URL",
	} {
		if got := requireRecordAttr(t, requireSingle(t, rec, slog.LevelWarn, msg), "setting").String(); got != setting {
			t.Errorf("%q names %q, want %q", msg, got, setting)
		}
	}
	for _, value := range []string{"A1b2C3d4", "start-operator-token", "start-redis-password", "json5-password"} {
		if key, v, found := leakedRecord(rec, value); found {
			t.Errorf("record attribute %s = %q holds a value", key, v)
		}
	}
}
