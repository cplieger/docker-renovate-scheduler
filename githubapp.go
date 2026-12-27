package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/cplieger/forgeapi/v3"
	"github.com/cplieger/forgeapi/v3/creds"
	"github.com/cplieger/go/envx/v3"
	"github.com/cplieger/go/filesafe"
	"github.com/cplieger/go/httpclient/v2"
	"github.com/cplieger/go/masked"
)

// The scheduler's GitHub App settings stay outside RENOVATE_* so Renovate
// never reads them as its own options.
const (
	envAppID             = "GITHUB_APP_ID"
	envAppInstallationID = "GITHUB_APP_INSTALLATION_ID"
	envAppKeyFile        = "GITHUB_APP_PRIVATE_KEY_FILE"
	// envAppKeyInline is refused, never read: the key must come from a file.
	envAppKeyInline = "GITHUB_APP_PRIVATE_KEY"
)

const (
	githubWebBase = "https://github.com"
	// githubAPIHost is where forgeapi sends github.com's token requests.
	githubAPIHost   = "api.github.com"
	maxKeyFileBytes = 64 << 10
	// A mint gets up to four attempts while none reached GitHub, the last
	// ending within two minutes.
	tokenMintBudget  = 2 * time.Minute
	tokenMintRetries = 3
	// installationTokenLife is GitHub's documented token life, which drs
	// counts from the request on its own clock, so no clock skew stretches a
	// run past its token:
	// https://docs.github.com/en/apps/creating-github-apps/authenticating-with-a-github-app/generating-an-installation-access-token-for-a-github-app
	installationTokenLife = time.Hour
	// revokeBudget bounds the revoke of a run's token at the run's end.
	revokeBudget = 10 * time.Second
)

// renovatePermissions are the repository permissions Renovate's GitHub App
// documentation lists, all a run's token asks for:
// https://github.com/renovatebot/renovate/blob/45.41.3/lib/modules/platform/github/readme.md#running-as-a-github-app
var renovatePermissions = map[string]string{
	"administration": permRead, "checks": permWrite, "contents": permWrite, "issues": permWrite, "merge_queues": permWrite,
	"metadata": permRead, "pull_requests": permWrite, "statuses": permWrite, "vulnerability_alerts": permRead, "workflows": permWrite,
}

const (
	permRead  = "read"
	permWrite = "write"
)

// runGrant is what a run's token may do: renovatePermissions over the
// repositories ids names, or over the whole installation when it names none.
func runGrant(ids ...int64) creds.AppGrant {
	return creds.AppGrant{Permissions: renovatePermissions, RepositoryIDs: ids}
}

// discoveryGrant is what the listing token may do: read the metadata of
// every repository of the installation, which the discovery run and the
// installation's repository list need, and nothing else.
func discoveryGrant() creds.AppGrant {
	return creds.AppGrant{Permissions: map[string]string{"metadata": permRead}}
}

// appConfig is the validated GitHub App configuration. A nil *appConfig means
// the App settings are absent and Renovate uses its own token.
type appConfig struct {
	key            *creds.AppKey
	proxy          proxySetting // the proxy the token requests leave through; zero is a direct dial
	keyFile        string       // where key was read, for checkKeyReach
	keyShared      bool         // ALLOW_READABLE_APP_KEY let every run read keyFile
	appID          int
	installationID int64 // 0 resolves the App's single installation at first use
}

// appConfigured reports whether any GitHub App setting is set, the test
// loadAppConfig makes before it validates them.
func appConfigured() bool {
	return strings.TrimSpace(envx.String(envx.K(envAppID))) != "" ||
		strings.TrimSpace(envx.String(envx.K(envAppInstallationID))) != "" ||
		envx.String(envx.K(envAppKeyFile)) != ""
}

// loadAppConfig reads the App settings. Absent settings return (nil, nil);
// partial or unusable settings return an error so the daemon stops at start.
// No error quotes a setting's value: a miswired container can hold a token or
// the key itself in any of them.
func loadAppConfig(ctx context.Context) (*appConfig, error) {
	if envx.String(envx.K(envAppKeyInline)) != "" {
		return nil, fmt.Errorf("%s is not read: put the private key in a file and set %s to its path", envAppKeyInline, envAppKeyFile)
	}
	appID, idSet, err := envx.IntStrict(envx.K(envAppID))
	if err != nil {
		return nil, notPositiveInt(envAppID)
	}
	instID, instSet, err := envx.IntStrict(envx.K(envAppInstallationID))
	if err != nil {
		return nil, notPositiveInt(envAppInstallationID)
	}
	keyPath := envx.String(envx.K(envAppKeyFile))
	if !appConfigured() {
		return nil, nil
	}
	switch {
	case !idSet:
		return nil, fmt.Errorf("%s is required when %s or %s is set", envAppID, envAppKeyFile, envAppInstallationID)
	case keyPath == "":
		return nil, fmt.Errorf("%s is required when %s is set", envAppKeyFile, envAppID)
	case appID <= 0:
		return nil, notPositiveInt(envAppID)
	case instSet && instID <= 0:
		return nil, notPositiveInt(envAppInstallationID)
	case strings.ContainsAny(keyPath, "\r\n") || strings.Contains(keyPath, "-----BEGIN"):
		return nil, fmt.Errorf("%s holds key material, not a path: put the key in a file and set %s to that file's path", envAppKeyFile, envAppKeyFile)
	}
	return newAppConfig(ctx, appID, int64(instID))
}

// newAppConfig reads the key and the proxy the token requests take, once the
// settings are whole.
func newAppConfig(ctx context.Context, appID int, installationID int64) (*appConfig, error) {
	// envAppKeyFile is envAppKeyInline's _FILE companion, which SecretFilePath
	// resolves: a blank, unclean or ".." path is refused, naming the setting.
	path, _, err := envx.SecretFilePath(envx.K(envAppKeyInline))
	if err != nil {
		return nil, err
	}
	key, err := readAppKey(ctx, path, appID)
	if err != nil {
		return nil, err
	}
	proxy, err := githubAPIProxy()
	if err != nil {
		return nil, err
	}
	return &appConfig{key: key, keyFile: path, proxy: proxy, appID: appID, installationID: installationID}, nil
}

// githubAPIProxy is the proxy the token requests leave through, zero for a
// direct dial. It applies NO_PROXY with net/http's matching rules, since
// forgeapi reads no proxy variable.
func githubAPIProxy() (proxySetting, error) {
	if err := proxySpellingsAgree(); err != nil {
		return proxySetting{}, err
	}
	if err := socks5hRefused(); err != nil {
		return proxySetting{}, err
	}
	proxy, err := envx.Proxy(httpclient.ProxyFunc)
	if err != nil {
		return proxySetting{}, err
	}
	u, err := proxy(&http.Request{URL: &url.URL{Scheme: "https", Host: githubAPIHost}})
	if err != nil || u == nil {
		return proxySetting{}, err
	}
	return splitProxy(u), nil
}

// proxySpellings are the two spellings of each proxy variable the token
// requests read. Renovate reads the upper-case one (lib/proxy.ts) and
// envx.Proxy the lower-case one, so two that differ give the scheduler and
// Renovate different settings.
var proxySpellings = [...][2]string{
	{"HTTPS_PROXY", "https_proxy"},
	{"NO_PROXY", "no_proxy"},
}

// proxySpellingsAgree refuses each proxy variable whose two spellings are set
// to different values, naming both and neither value. It reads presence for
// the upper-case spelling only: Renovate takes an empty HTTPS_PROXY as no proxy
// where envx.Proxy falls through to https_proxy, while an empty https_proxy
// makes both read HTTPS_PROXY.
func proxySpellingsAgree() error {
	var errs []error
	for _, names := range proxySpellings {
		upper, upperSet := os.LookupEnv(names[0])
		lower := os.Getenv(names[1])
		if upperSet && lower != "" && upper != lower {
			errs = append(errs, fmt.Errorf("%s and %s are set to different values: Renovate reads %s and this scheduler reads %s, so unset one or give both the same value",
				names[0], names[1], names[0], names[1]))
		}
	}
	return errors.Join(errs...)
}

// socks5hRefused refuses each spelling of HTTPS_PROXY whose scheme is socks5h,
// naming it and never its value. forgeapi also refuses that scheme when the
// source is built, but its error names no variable.
func socks5hRefused() error {
	var named []string
	for _, name := range proxySpellings[0] {
		scheme, _, ok := strings.Cut(os.Getenv(name), "://")
		if ok && strings.EqualFold(scheme, "socks5h") {
			named = append(named, name)
		}
	}
	if len(named) == 0 {
		return nil
	}
	return fmt.Errorf("%s: a socks5h:// proxy is not supported, use socks5://", strings.Join(named, " and "))
}

// proxySetting is a proxy URL with its credentials split out, as forgeapi
// takes them: a Connection.Proxy holding userinfo is refused.
type proxySetting struct {
	password masked.Secret
	url      string
	username string
}

func splitProxy(u *url.URL) proxySetting {
	p := proxySetting{}
	if u.User != nil {
		p.username = u.User.Username()
		if pw, ok := u.User.Password(); ok {
			p.password = masked.NewSecret(pw)
		}
	}
	bare := *u
	bare.User = nil
	p.url = bare.String()
	return p
}

func notPositiveInt(key string) error {
	return fmt.Errorf("%s must be a positive integer", key)
}

// readAppKey reads the App's private key file, GitHub's PKCS#1 download or
// PKCS#8, as the key of the App GitHub names by appID. ReadBounded refuses a
// relative path and anything but a regular file, and its errors never render
// the path; the parse errors name no content.
func readAppKey(ctx context.Context, path string, appID int) (*creds.AppKey, error) {
	raw, err := filesafe.ReadBounded(ctx, path, maxKeyFileBytes)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", envAppKeyFile, err)
	}
	key, err := creds.ParseAppKeyPEM(strconv.Itoa(appID), raw)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", envAppKeyFile, err)
	}
	return key, nil
}

// newAppSource builds a token source of app's installation on github.com
// whose tokens carry grant. opts follow appSourceOptions, so they win.
func newAppSource(app *appConfig, grant creds.AppGrant, opts ...forgeapi.Option) (*creds.AppSource, error) {
	install := creds.OnlyInstallation()
	if app.installationID != 0 {
		install = creds.InstallationByID(app.installationID)
	}
	return creds.NewAppSource(appConnection(app), app.key,
		creds.AppSourceConfig{Installation: install, Grant: grant},
		slices.Concat(appSourceOptions(), opts)...)
}

// appConnection is github.com through app's proxy, as the token requests
// and the installation's repository list reach it.
func appConnection(app *appConfig) forgeapi.Connection {
	return forgeapi.Connection{
		Family: forgeapi.FamilyGitHub, WebBaseURL: githubWebBase, Proxy: app.proxy.url, ProxyUsername: app.proxy.username, ProxyPassword: app.proxy.password,
	}
}

// appSourceOptions is the scheduler's mint budget. A proxy on a private
// address needs no option.
func appSourceOptions() []forgeapi.Option {
	return []forgeapi.Option{
		forgeapi.WithRetries(tokenMintRetries),
		forgeapi.WithOperationTimeout(tokenMintBudget),
	}
}

// transientMintError reports whether a failed mint is one a GitHub outage
// causes: one forgeapi marks retryable (a server or network failure, a rate
// limit, an answer that settles nothing) or the mint's own budget running
// out. A refusal only a person repairs, such as a rejected key or a missing
// installation, stays a hard failure.
func transientMintError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	fe, ok := errors.AsType[*forgeapi.Error](err)
	return ok && fe.Retryable
}

// rateLimitWait is how long the App source holds mints after a rate limit:
// GitHub's stated wait, or forgeapi's own where GitHub stated none; zero where
// err is no rate limit.
func rateLimitWait(err error) time.Duration {
	if fe, ok := errors.AsType[*forgeapi.Error](err); ok && fe.Kind == forgeapi.KindRateLimited {
		return fe.RetryAfter
	}
	return 0
}

// mintHint is the failure line's pointer for a failed mint: GITHUB_APP_ID for
// a rejected key, GITHUB_APP_INSTALLATION_ID for a missing installation, and
// the GitHub App section of docs/configuration.md for any other failure.
func mintHint(err error) string {
	fe, _ := errors.AsType[*forgeapi.Error](err)
	switch {
	case fe != nil && fe.Kind == forgeapi.KindUnauthorized:
		return "check " + envAppID + " and that the private key belongs to that App"
	case fe != nil && fe.Kind == forgeapi.KindNotFound:
		return "check " + envAppInstallationID + " and that the App is installed"
	case fe != nil && fe.Kind == forgeapi.KindUpstream:
		return "check that the App grants Renovate's documented permissions; see docs/configuration.md, 'GitHub App authentication'"
	}
	return "see docs/configuration.md, 'GitHub App authentication'"
}

// logAuthMode records at start which credential Renovate runs with. It omits
// the key file path, which a miswired setting can turn into a credential.
func logAuthMode(app *appConfig) {
	if app == nil {
		slog.Info("github auth mode", "mode", "token",
			"source", "RENOVATE_TOKEN or Renovate's own configuration")
		return
	}
	installation := "resolved at the first run"
	if app.installationID != 0 {
		installation = strconv.FormatInt(app.installationID, 10)
	}
	slog.Info("github auth mode", "mode", "app", "app_id", app.appID,
		"installation_id", installation)
}
