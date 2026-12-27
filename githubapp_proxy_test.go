package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cplieger/forgeapi/v3"
	"github.com/cplieger/forgeapi/v3/creds"
	"github.com/cplieger/go/httpclient/v2"
	"github.com/cplieger/go/slogx/capture"
)

const proxyPassword = "proxy-pass"

var proxyVars = []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "NO_PROXY", "no_proxy"}

// setProxyEnv gives t App settings and unsets every proxy variable, then sets
// env. Not parallel: it sets the process environment.
func setProxyEnv(t *testing.T, env map[string]string) {
	t.Helper()
	for _, name := range proxyVars {
		t.Setenv(name, "") // restores the variable after t
		if err := os.Unsetenv(name); err != nil {
			t.Fatalf("os.Unsetenv(%s) error = %v", name, err)
		}
	}
	useRoots(t)
	t.Setenv(envAppID, "4242")
	t.Setenv(envAppInstallationID, "77")
	t.Setenv(envAppKeyFile, writeKeyFile(t, false))
	t.Setenv(envAppKeyInline, "")
	for k, v := range env {
		t.Setenv(k, v)
	}
}

func TestLoadAppConfig_EachProxySchemeReachesForgeapiWithItsCredentialsSplitOut(t *testing.T) {
	for _, scheme := range []string{"http", "https", "socks5"} {
		t.Run(scheme, func(t *testing.T) {
			setProxyEnv(t, map[string]string{"HTTPS_PROXY": scheme + "://renovate:" + proxyPassword + "@proxy.example:3128"})

			app := loadProxyConfig(t)

			if want := scheme + "://proxy.example:3128"; app.proxy.url != want {
				t.Errorf("app proxy = %q, want %q", app.proxy.url, want)
			}
			if app.proxy.username != "renovate" || app.proxy.password.Reveal() != proxyPassword {
				t.Errorf("app proxy credentials = %q and a %d-byte password, want the URL's", app.proxy.username, len(app.proxy.password.Reveal()))
			}
		})
	}
}

func TestLoadAppConfig_ASocks5hProxyIsRefusedNamingItsVariableAndNotItsValue(t *testing.T) {
	const value = "socks5h://renovate:" + proxyPassword + "@proxy.example:1080"
	for _, tt := range []struct {
		name string
		env  map[string]string
		want []string
	}{
		{name: "HTTPS_PROXY", env: map[string]string{"HTTPS_PROXY": value}, want: []string{"HTTPS_PROXY"}},
		{name: "https_proxy", env: map[string]string{"https_proxy": value}, want: []string{"https_proxy"}},
		{name: "both spellings", env: map[string]string{"HTTPS_PROXY": value, "https_proxy": value}, want: []string{"HTTPS_PROXY", "https_proxy"}},
		{name: "upper-case scheme", env: map[string]string{"HTTPS_PROXY": "SOCKS5H://proxy.example:1080"}, want: []string{"HTTPS_PROXY"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			setProxyEnv(t, tt.env)

			app, err := loadAppConfig(t.Context())

			if err == nil {
				t.Fatalf("loadAppConfig() = %+v, nil, want a socks5h refusal", app)
			}
			msg := err.Error()
			for _, name := range tt.want {
				if !strings.Contains(msg, name) {
					t.Errorf("loadAppConfig() error = %q, want one naming %s", msg, name)
				}
			}
			if !strings.Contains(msg, "use socks5://") {
				t.Errorf("loadAppConfig() error = %q, want one telling the operator to use socks5://", msg)
			}
			if strings.Contains(msg, proxyPassword) || strings.Contains(msg, "proxy.example") {
				t.Errorf("loadAppConfig() error = %q, which quotes the value", msg)
			}
		})
	}
}

func TestLoadAppConfig_TwoSpellingsOfAProxyVariableThatDifferAreRefused(t *testing.T) {
	const one = "http://renovate:" + proxyPassword + "@one.example:3128"
	for _, tt := range []struct{ name, upper, lower, upperValue, lowerValue string }{
		{name: "HTTPS_PROXY differs", upper: "HTTPS_PROXY", lower: "https_proxy", upperValue: one, lowerValue: "http://two.example:3128"},
		{name: "HTTPS_PROXY empty", upper: "HTTPS_PROXY", lower: "https_proxy", upperValue: "", lowerValue: one},
		{name: "NO_PROXY differs", upper: "NO_PROXY", lower: "no_proxy", upperValue: "one.example", lowerValue: "two.example"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			setProxyEnv(t, map[string]string{tt.upper: tt.upperValue, tt.lower: tt.lowerValue})

			app, err := loadAppConfig(t.Context())

			if err == nil {
				t.Fatalf("loadAppConfig() = %+v, nil, want a refusal of %s and %s", app, tt.upper, tt.lower)
			}
			if msg := err.Error(); !strings.Contains(msg, tt.upper) || !strings.Contains(msg, tt.lower) {
				t.Errorf("loadAppConfig() error = %q, want one naming %s and %s", msg, tt.upper, tt.lower)
			}
			for _, value := range []string{proxyPassword, "one.example", "two.example"} {
				if strings.Contains(err.Error(), value) {
					t.Errorf("loadAppConfig() error = %q, which quotes %q", err, value)
				}
			}
		})
	}
}

func TestLoadAppConfig_TwoSpellingsOfAProxyVariableThatAgreeOrOneAloneAreAccepted(t *testing.T) {
	const proxy = "http://proxy.example:3128"
	for _, tt := range []struct {
		name string
		env  map[string]string
	}{
		{name: "HTTPS_PROXY equal", env: map[string]string{"HTTPS_PROXY": proxy, "https_proxy": proxy}},
		{name: "HTTPS_PROXY alone", env: map[string]string{"HTTPS_PROXY": proxy}},
		{name: "https_proxy alone", env: map[string]string{"https_proxy": proxy}},
		{name: "https_proxy empty", env: map[string]string{"HTTPS_PROXY": proxy, "https_proxy": ""}},
		{name: "HTTP_PROXY equal", env: map[string]string{"https_proxy": proxy, "HTTP_PROXY": proxy, "http_proxy": proxy}},
		{name: "HTTP_PROXY alone", env: map[string]string{"https_proxy": proxy, "HTTP_PROXY": proxy}},
		{name: "http_proxy alone", env: map[string]string{"https_proxy": proxy, "http_proxy": proxy}},
		{name: "NO_PROXY equal", env: map[string]string{"https_proxy": proxy, "NO_PROXY": "uploads.github.com", "no_proxy": "uploads.github.com"}},
		{name: "NO_PROXY alone", env: map[string]string{"https_proxy": proxy, "NO_PROXY": "uploads.github.com"}},
		{name: "no_proxy alone", env: map[string]string{"https_proxy": proxy, "no_proxy": "uploads.github.com"}},
		{name: "no_proxy empty", env: map[string]string{"https_proxy": proxy, "NO_PROXY": "uploads.github.com", "no_proxy": ""}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			setProxyEnv(t, tt.env)

			if app := loadProxyConfig(t); app.proxy.url != proxy {
				t.Errorf("app proxy = %q, want %q", app.proxy.url, proxy)
			}
		})
	}
}

func TestLoadAppConfig_NoProxyNamingTheAPIDialsDirectly(t *testing.T) {
	for _, tt := range []struct{ key, value string }{
		{key: "NO_PROXY", value: githubAPIHost},
		{key: "no_proxy", value: "github.com"},
		{key: "NO_PROXY", value: "*"},
	} {
		t.Run(tt.key+"="+tt.value, func(t *testing.T) {
			setProxyEnv(t, map[string]string{"HTTPS_PROXY": "http://proxy.example:3128", tt.key: tt.value})
			app := loadProxyConfig(t)

			if app.proxy.url != "" {
				t.Errorf("app proxy = %q, want none: %s exempts GitHub's API", app.proxy.url, tt.key)
			}
			requirePrivateRefused(t, app)
		})
	}
}

func TestLoadAppConfig_NoProxyNamingAnotherHostKeepsTheProxy(t *testing.T) {
	setProxyEnv(t, map[string]string{"HTTPS_PROXY": "http://proxy.example:3128", "NO_PROXY": "uploads.github.com"})

	if app := loadProxyConfig(t); app.proxy.url != "http://proxy.example:3128" {
		t.Errorf("app proxy = %q, want HTTPS_PROXY's", app.proxy.url)
	}
}

func TestLoadAppConfig_PrivateAddressesStayRefusedWithOrWithoutAProxy(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"no proxy": nil,
		"a proxy":  {"HTTPS_PROXY": "http://10.0.0.5:3128"},
		"socks5":   {"HTTPS_PROXY": "socks5://squid:1080"},
	} {
		t.Run(name, func(t *testing.T) {
			setProxyEnv(t, env)
			requirePrivateRefused(t, loadProxyConfig(t))
		})
	}
}

// TestLoadAppConfig_ARefusedProxyNamesItsVariableAndNotItsValue takes, for each
// httpclient.ProxyReason, a value the parser refuses for that reason; envx.Proxy
// answers each with the variable's name and its own fixed reason, never the
// parser's.
func TestLoadAppConfig_ARefusedProxyNamesItsVariableAndNotItsValue(t *testing.T) {
	const login = "renovate:" + proxyPassword + "@"
	tests := []struct {
		key, value string
		reason     httpclient.ProxyReason
	}{
		{key: "HTTPS_PROXY", value: login + "proxy.example:3128", reason: httpclient.ProxyNoScheme},
		{key: "https_proxy", value: "ftp://" + login + "proxy.example:21", reason: httpclient.ProxyUnsupportedScheme},
		{key: "HTTPS_PROXY", value: "http://" + login + "proxy.example:port", reason: httpclient.ProxyUnparsable},
		{key: "HTTPS_PROXY", value: "http://" + login + "proxy%zz.example:3128", reason: httpclient.ProxyUnparsable},
		{key: "HTTPS_PROXY", value: "http://" + login + "proxy.example:99999", reason: httpclient.ProxyBadPort},
		{key: "HTTPS_PROXY", value: "http://" + login + "proxy.example:0", reason: httpclient.ProxyBadPort},
		{key: "HTTPS_PROXY", value: "http://" + login + ":3128", reason: httpclient.ProxyNoHost},
		{key: "HTTPS_PROXY", value: "http://" + login + "proxy..example:3128", reason: httpclient.ProxyBadHost},
		{key: "HTTPS_PROXY", value: "http://" + login + "proxy.example:3128/path", reason: httpclient.ProxyHasPath},
		{key: "HTTPS_PROXY", value: "http://" + login + "proxy.example:3128?", reason: httpclient.ProxyHasQuery},
		{key: "HTTPS_PROXY", value: "http://" + login + "proxy.example:3128#frag", reason: httpclient.ProxyHasFragment},
		{key: "HTTPS_PROXY", value: "socks5://:" + proxyPassword + "@proxy.example:1080", reason: httpclient.ProxyBadUserinfo},
		{key: "http_proxy", value: login + "proxy.example:3128", reason: httpclient.ProxyNoScheme},
	}
	covered := map[httpclient.ProxyReason]bool{}
	for _, tt := range tests {
		covered[tt.reason] = true
	}
	// The reasons are numbered from one; String names each one the parser has.
	for r := httpclient.ProxyReason(1); !strings.HasPrefix(r.String(), "ProxyReason("); r++ {
		if !covered[r] {
			t.Errorf("no value is refused for %s", r)
		}
	}
	for _, tt := range tests {
		t.Run(tt.key+" "+tt.reason.String(), func(t *testing.T) {
			var perr *httpclient.ProxyError
			if _, err := httpclient.ProxyFunc("", tt.value, ""); !errors.As(err, &perr) || perr.Reason != tt.reason {
				t.Fatalf("httpclient.ProxyFunc refuses %s with %v, want the reason %s", tt.key, err, tt.reason)
			}
			setProxyEnv(t, map[string]string{tt.key: tt.value})

			app, err := loadAppConfig(t.Context())

			if err == nil {
				t.Fatalf("loadAppConfig() = %+v, nil, want a refusal of %s", app, tt.key)
			}
			if want := "environment variable " + tt.key + ": not a valid proxy setting"; err.Error() != want {
				t.Errorf("loadAppConfig() error = %q, want %q", err, want)
			}
			if strings.Contains(err.Error(), proxyPassword) || strings.Contains(err.Error(), "proxy.example") {
				t.Errorf("loadAppConfig() error = %q, which quotes the value", err)
			}
		})
	}
}

func TestLoadAppConfig_TheMintLeavesThroughHTTPSProxy(t *testing.T) {
	proxy := newFakeProxy(t)
	setProxyEnv(t, map[string]string{"HTTPS_PROXY": proxy.url("renovate:" + proxyPassword)})
	src := proxiedSource(t)

	if _, err := src.Mint(t.Context()); err == nil {
		t.Fatal("Mint() error = nil through a proxy that refuses every tunnel, want a failure")
	}
	got, auth := proxy.seen()
	if !slices.Equal(got, []string{"CONNECT api.github.com:443"}) {
		t.Errorf("proxy saw %q, want one tunnel to GitHub's API", got)
	}
	if want := "Basic " + base64.StdEncoding.EncodeToString([]byte("renovate:"+proxyPassword)); auth != want {
		t.Errorf("proxy Proxy-Authorization = %q, want the credentials HTTPS_PROXY carries", auth)
	}
}

func TestLoadAppConfig_ProxyCredentialsNeverReachALogOnAFailedMint(t *testing.T) {
	proxy := newFakeProxy(t)
	setProxyEnv(t, map[string]string{"HTTPS_PROXY": proxy.url("renovate:" + proxyPassword)})
	var buf bytes.Buffer
	var mu sync.Mutex
	capture.SwapDefault(t, slog.New(slog.NewTextHandler(&lockedWriter{w: &buf, mu: &mu}, &slog.HandlerOptions{Level: slog.LevelDebug})))
	d, _ := newBareDaemon(t, recordingRunner("true", nil))
	d.app, d.sourceOpts = loadProxyConfig(t), proxiedOptions
	d.installationID = testInstallation

	_, err := proxiedSource(t).Token(t.Context())
	j := newJob("interval", nil, nil)
	d.execute(t.Context(), t.Context().Done(), j)
	<-j.Result()

	if _, auth := proxy.seen(); auth == "" {
		t.Fatal("the proxy saw no credentials, so the test did not reach it")
	}
	if err == nil || strings.Contains(err.Error(), proxyPassword) {
		t.Errorf("Token() error = %v, want a failure that does not quote the proxy's password", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(buf.String(), "renovate run skipped: github app token unavailable") {
		t.Fatalf("log lacks the skipped run's line, so the test did not reach it:\n%s", buf.String())
	}
	if strings.Contains(buf.String(), proxyPassword) {
		t.Errorf("log quotes the proxy's password:\n%s", buf.String())
	}
}

func TestRunDaemon_ARefusedProxyStopsTheStartWithoutQuotingIt(t *testing.T) {
	setProxyEnv(t, map[string]string{"RUN_INTERVAL": "off", "HTTPS_PROXY": "ftp://renovate:" + proxyPassword + "@proxy.example:21"})
	var buf bytes.Buffer
	capture.SwapDefault(t, slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	// A daemon that accepted the value would serve until this ends.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	err := runDaemon(ctx, testSocketPath(t), recordingRunner("true", nil))

	if err == nil || !strings.Contains(err.Error(), "HTTPS_PROXY") {
		t.Fatalf("runDaemon() error = %v, want a start failure naming HTTPS_PROXY", err)
	}
	if strings.Contains(err.Error(), proxyPassword) {
		t.Errorf("runDaemon() error = %q, which quotes the proxy's password", err)
	}
	if !strings.Contains(buf.String(), `level=ERROR msg="github app configuration invalid"`) {
		t.Fatalf("log lacks the start failure's line, so the test did not reach it:\n%s", buf.String())
	}
	if strings.Contains(buf.String(), proxyPassword) {
		t.Errorf("log quotes the proxy's password:\n%s", buf.String())
	}
}

// TestLoadAppConfig_AProxyWithNoPortIsDialledOnItsSchemesDefault requires a
// mint that forgeapi's port allow-list lets reach the dial: net/http dials
// such a proxy on its scheme's default port, where nothing in the test listens.
func TestLoadAppConfig_AProxyWithNoPortIsDialledOnItsSchemesDefault(t *testing.T) {
	for _, value := range []string{"http://127.0.0.1", "socks5://127.0.0.1"} {
		t.Run(value, func(t *testing.T) {
			setProxyEnv(t, map[string]string{"HTTPS_PROXY": value})
			if app := loadProxyConfig(t); app.proxy.url != value {
				t.Errorf("app proxy = %q, want %q", app.proxy.url, value)
			}

			_, err := proxiedSource(t).Mint(t.Context())
			if err == nil {
				t.Fatal("Mint() error = nil through a proxy address nothing serves, want a failure")
			}
			if fe, ok := errors.AsType[*forgeapi.Error](err); ok && fe.Code == forgeapi.CodeRedirectPortRefused {
				t.Errorf("Mint() error = %v, want a dial to the proxy's default port, not %s", err, forgeapi.CodeRedirectPortRefused)
			}
		})
	}
}

// loadProxyConfig loads t's App settings.
func loadProxyConfig(t *testing.T) *appConfig {
	t.Helper()
	app, err := loadAppConfig(t.Context())
	if err != nil || app == nil {
		t.Fatalf("loadAppConfig() = %v, %v, want App settings", app, err)
	}
	return app
}

// proxiedOptions give a source one attempt, so a refused tunnel fails at
// once.
var proxiedOptions = []forgeapi.Option{forgeapi.WithRetries(0), forgeapi.WithOperationTimeout(10 * time.Second)}

// proxiedSource is t's App source, built as production builds it, with
// proxiedOptions.
func proxiedSource(t *testing.T) *creds.AppSource {
	t.Helper()
	src, err := newAppSource(loadProxyConfig(t), runGrant(), proxiedOptions...)
	if err != nil {
		t.Fatalf("newAppSource() error = %v", err)
	}
	return src
}

// requirePrivateRefused requires app's proxy and source options to keep
// forgeapi's refusal of a private address, by building a source on one.
func requirePrivateRefused(t *testing.T, app *appConfig) {
	t.Helper()
	_, err := creds.NewAppSource(forgeapi.Connection{
		Family: forgeapi.FamilyGitHub, WebBaseURL: "https://10.0.0.1", Proxy: app.proxy.url, ProxyUsername: app.proxy.username, ProxyPassword: app.proxy.password,
	}, app.key,
		creds.AppSourceConfig{Installation: creds.InstallationByID(testInstallation), Grant: creds.FullGrant()},
		appSourceOptions()...)
	if fe, ok := errors.AsType[*forgeapi.Error](err); !ok || fe.Code != forgeapi.CodePrivateAddressRefused {
		t.Errorf("NewAppSource() on a private address with the scheduler's options = %v, want %s", err, forgeapi.CodePrivateAddressRefused)
	}
}

// fakeProxy records each request a proxy is sent and refuses it with 502, as
// a proxy that cannot reach GitHub does.
type fakeProxy struct {
	srv  *httptest.Server
	got  []string
	auth string
	mu   sync.Mutex
}

func newFakeProxy(t *testing.T) *fakeProxy {
	t.Helper()
	p := &fakeProxy{}
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		p.got = append(p.got, r.Method+" "+r.Host)
		p.auth = r.Header.Get("Proxy-Authorization")
		p.mu.Unlock()
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(p.srv.Close)
	return p
}

// url is the proxy's URL, carrying userinfo when it is not empty.
func (p *fakeProxy) url(userinfo string) string {
	if userinfo == "" {
		return p.srv.URL
	}
	return "http://" + userinfo + "@" + p.srv.Listener.Addr().String()
}

func (p *fakeProxy) seen() (requests []string, auth string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.got), p.auth
}
