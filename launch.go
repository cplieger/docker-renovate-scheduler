package main

import (
	"encoding/json"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

const (
	// The image entrypoint initializes containerbase for docker-exec runs.
	renovateEntrypoint = "/usr/local/sbin/renovate-entrypoint.sh"
	renovateCmd        = "renovate"
	// discoveredFile is where in run/ the discovery run writes the
	// repositories Renovate would run, which the worker sends back.
	discoveredFile = "discovered.json"
)

// drsSettings are the settings drs reads for itself. workerStart strips each
// from a worker's environment, so none reaches Renovate or a repository's
// code; TestDrsSettings_NameEveryRead holds the list to the reads.
var drsSettings = [...]string{
	envAllowReadableKey, envAppID, envAppInstallationID, envAppKeyFile, envAppKeyInline,
	envAllowedHosts, envMetricsListenAddr, envRunInterval, envRunKeepEnv, envRunTimeout, envRunUIDRange,
}

// imageRuntime is the image's own runtime environment, the ENV of the
// Renovate base image at the digest the Dockerfile pins, which runEnv takes
// from drs's environment alone.
var imageRuntime = [...]string{"PATH", "LANG", "LC_ALL", "BASH_ENV", "ENV"}

// githubToken is a GitHub token in one of GitHub's formats: a prefixed
// token, a longer installation token, or a fine-grained token.
var githubToken = regexp.MustCompile(`\b(?:gh[opur]_[A-Za-z0-9]{36,}|ghs_[A-Za-z0-9._-]{36,}|github_pat_[A-Za-z0-9]{22}_[A-Za-z0-9]{59,})`)

// githubTokenSettings hold a GitHub token whatever its format: Renovate's
// platform and fork tokens, the github.com token it makes a host rule of,
// and the variables gh and GitHub's tools read.
var githubTokenSettings = [...]string{envRenovateToken, "RENOVATE_FORK_TOKEN", "RENOVATE_GITHUB_COM_TOKEN", "GITHUB_COM_TOKEN", "GITHUB_TOKEN", "GH_TOKEN"}

const (
	envRenovateToken = "RENOVATE_TOKEN"
	heldGitHubToken  = "a GitHub token" //nolint:gosec // a reason text, not a credential
	heldRunToken     = "the platform token, which App mode replaces with each run's own"
)

// classify is what name=value holds that drs recognises, "" for nothing,
// with the credentials it found: the whole value of a GitHub token setting
// or of a Redis URL, and in any value each GitHub token by GitHub's formats,
// in the text and in each string of a plain-JSON value. It names what a
// listed variable passes and what the needles mask; it never decides what a
// run gets.
func classify(name, value string) (holds string, found []string) {
	if value == "" {
		return "", nil
	}
	found = githubToken.FindAllString(value, -1)
	if doc, ok := plainJSON(value); ok {
		found = append(found, jsonTokens(doc)...)
	}
	switch {
	case slices.Contains(githubTokenSettings[:], name):
		return heldGitHubToken, append(found, value)
	case name == "RENOVATE_REDIS_URL":
		return "a Redis URL and its login", append(found, value)
	case len(found) == 0:
		return "", nil
	}
	return heldGitHubToken, found
}

// jsonTokens is each GitHub token, by format, in a string of v, a decoded
// JSON value.
func jsonTokens(v any) []string {
	var found []string
	switch v := v.(type) {
	case string:
		found = githubToken.FindAllString(v, -1)
	case []any:
		for _, e := range v {
			found = append(found, jsonTokens(e)...)
		}
	case map[string]any:
		for _, e := range v {
			found = append(found, jsonTokens(e)...)
		}
	}
	return found
}

// envFlag is one variable App mode names with what it holds: RENOVATE_TOKEN,
// which no run gets, or one RUN_KEEP_ENV lists that runs get.
type envFlag struct{ name, holds string }

// runEnv is what a run inherits of own, drs's environment, and trig, a
// trigger's, before forcedKeys; drsSettings never. imageRuntime comes from
// own alone in both modes: it is drs's contract with its image. In token
// mode every other name of both passes; in App mode only the names keep
// lists, from either. Where both pass a name, the trigger's value wins
// (effectiveEnv).
func runEnv(own, trig, keep []string, app bool) []string {
	runtime := func(name string) bool { return slices.Contains(imageRuntime[:], name) }
	if !app {
		return slices.Concat(withoutSettings(own), only(trig, func(name string) bool { return !runtime(name) }))
	}
	return slices.Concat(
		only(own, func(name string) bool { return slices.Contains(keep, name) || runtime(name) }),
		only(trig, func(name string) bool { return slices.Contains(keep, name) && !runtime(name) }),
	)
}

// runEnvironment is the environment of a run of w: what runEnv passes, then
// forcedKeys, each key once. workerStart starts every run on it, and
// envNotes judges a source against it.
func runEnvironment(w worker, app bool, token string, keep, own, trig []string, repo *repoEntry) []string {
	return effectiveEnv(slices.Concat(runEnv(own, trig, keep, app), forcedKeys(w, token, repo)))
}

// envNotes is what App mode names of src, drs's environment or a trigger's,
// for a run on env (runEnvironment): left, each variable of src env lacks
// that RUN_KEEP_ENV would pass; and flags, RENOVATE_TOKEN, which App mode
// replaces, and each variable env holds as src sets it that classify names.
// A trigger's imageRuntime names are neither: no run gets them.
func envNotes(src, env []string, trigger bool) (left []string, flags []envFlag) {
	for _, kv := range effectiveEnv(withoutSettings(src)) {
		name, value, _ := strings.Cut(kv, "=")
		switch {
		case trigger && slices.Contains(imageRuntime[:], name):
		case name == envRenovateToken:
			flags = append(flags, envFlag{name: name, holds: heldRunToken})
		case slices.Contains(env, kv):
			if holds, _ := classify(name, value); holds != "" {
				flags = append(flags, envFlag{name: name, holds: holds})
			}
		case setsKey(env, name):
			// drs sets it for the run: listing it changes nothing.
		default:
			left = append(left, name)
		}
	}
	slices.Sort(left)
	return left, flags
}

// platformCredentials is the run's login to its platform in env: its token
// and, in token mode, its password with its username as the Basic user, each
// as written and as Renovate uses it (platformSetting).
func platformCredentials(env []string, tokenMode bool) []credential {
	token, tokenUsed := platformSetting(env, "token")
	creds := []credential{{secret: token}, {secret: tokenUsed}}
	if tokenMode {
		user, userUsed := platformSetting(env, "username")
		password, passwordUsed := platformSetting(env, "password")
		creds = append(creds, credential{user: user, secret: password}, credential{user: userUsed, secret: passwordUsed})
	}
	return creds
}

// platformSetting is Renovate's setting name as Renovate reads it from env,
// as written and as Renovate uses it: RENOVATE_<NAME> unless empty, where
// Renovate's string coercion (config/parse/coersions.ts) turns each literal
// \n into a line end, else the string field name at the top of a plain-JSON
// RENOVATE_CONFIG, which Renovate parses first. A RENOVATE_CONFIG that is
// not plain JSON is not read.
func platformSetting(env []string, name string) (written, used string) {
	if value := lookupEnv(env, "RENOVATE_"+strings.ToUpper(name)); value != "" {
		return value, strings.ReplaceAll(value, `\n`, "\n")
	}
	doc, _ := plainJSON(lookupEnv(env, "RENOVATE_CONFIG"))
	fields, _ := doc.(map[string]any)
	value, _ := fields[name].(string)
	return value, value
}

// lookupEnv is key's last value in env, "" when env does not set it.
func lookupEnv(env []string, key string) string {
	value := ""
	for _, kv := range env {
		if k, v, _ := strings.Cut(kv, "="); k == key {
			value = v
		}
	}
	return value
}

// effectiveEnv is env with each key once, at its last value, as os/exec
// hands it on.
func effectiveEnv(env []string) []string {
	var out []string
	for i, kv := range env {
		key, _, _ := strings.Cut(kv, "=")
		if !slices.ContainsFunc(env[i+1:], func(later string) bool { return strings.HasPrefix(later, key+"=") }) {
			out = append(out, kv)
		}
	}
	return out
}

// worker is who one run of Renovate runs as: a UID of RUN_UID_RANGE and its
// GID, the UID's number, with its folder under repoStateRoot.
type worker struct{ uid, gid uint32 }

// newWorker is uid's worker; a variable so a test can start every run as
// the test's own UID.
var newWorker = func(uid uint32) worker { return worker{uid: uid, gid: uid} }

// path is name inside w's folder.
func (w worker) path(name string) string {
	return filepath.Join(repoStateRoot, strconv.FormatUint(uint64(w.uid), 10), name)
}

// repoEntry is one entry of Renovate's repositories list: the name of its
// repository, and the entry as JSON, the name or an object whose repository
// field holds it beside that repository's own settings; discovered is an
// entry of the discovery run's list, not a name a trigger gave.
type repoEntry struct {
	name       string
	entry      json.RawMessage
	discovered bool
}

// namedRepos are the entries of repositories drs knows by name alone.
func namedRepos(names []string) []repoEntry {
	entries := make([]repoEntry, 0, len(names))
	for _, name := range names {
		entry, _ := json.Marshal(name)
		entries = append(entries, repoEntry{name: name, entry: entry})
	}
	return entries
}

// launch is one start of Renovate, through renovateEntrypoint, as a worker.
// Only workerStart builds one.
type launch struct {
	report  string // the file of run/ the worker sends back: the discovery run's list
	args    []string
	env     []string
	needles []string
	repos   []string // the repository drs names to the run, none for the discovery run
	cred    syscall.Credential
}

// forcedKeys are the settings a run of w gets from drs, beating both
// sources: its folders, the boundary's settings, in App mode token, and for
// a run of repo its entry whole in RENOVATE_REPOSITORIES and, when the
// discovery run listed it, an autodiscoverFilter naming it alone
// (autodiscoverFilterFor).
func forcedKeys(w worker, token string, repo *repoEntry) []string {
	home := w.path("home")
	forced := []string{
		"HOME=" + home,
		"XDG_CONFIG_HOME=" + filepath.Join(home, ".config"),
		"XDG_CACHE_HOME=" + filepath.Join(home, ".cache"),
		"XDG_DATA_HOME=" + filepath.Join(home, ".local", "share"),
		"TMPDIR=" + w.path("run"),
		"RENOVATE_BASE_DIR=" + w.path("base"),
		"RENOVATE_CACHE_DIR=" + w.path("cache"),
		"RENOVATE_BINARY_SOURCE=global",
		"RENOVATE_INHERIT_CONFIG_STRICT=true",
		"RENOVATE_EXIT_CODE_FOR_ERRORS=true",
		"RENOVATE_PERSIST_REPO_DATA=true",
		// Renovate renames <ENV_PREFIX>X to RENOVATE_X after it reads the
		// environment, so a prefix would let a renamed key beat a forced one.
		"ENV_PREFIX=",
		// Keeps the per-run dumb-init from detaching Renovate into a new session.
		"DUMB_INIT_SETSID=0",
	}
	if token != "" {
		forced = append(forced, envRenovateToken+"="+token)
	}
	if repo != nil {
		// Never on the command line: Renovate's argument migration rewrites
		// substrings of every argument (lib/workers/global/config/parse/cli.ts
		// migrateArgs: org/foo--aliases would run as org/foo--registry-aliases).
		forced = append(forced, "RENOVATE_REPOSITORIES=["+string(repo.entry)+"]")
	}
	if repo != nil && repo.discovered {
		forced = append(forced, envAutodiscoverFilter+"="+autodiscoverFilterFor(repo.name))
	}
	return forced
}

// envAutodiscoverFilter is Renovate's autodiscoverFilter, which drs sets on
// the run of each repository the discovery run listed.
const envAutodiscoverFilter = "RENOVATE_AUTODISCOVER_FILTER"

// autodiscoverFilterFor is the autodiscoverFilter that keeps name alone, in
// any case: a JSON array of one regex pattern, which Renovate reads as
// /^name$/i (lib/util/string-match.ts). With the operator's autodiscover on,
// Renovate lists the platform's repositories again and applies its own
// autodiscover rules to this one (config/parse/index.ts: forkProcessing and
// onboardingNoDeps stay auto); with it off, Renovate ignores the filter.
func autodiscoverFilterFor(name string) string {
	filter, _ := json.Marshal([]string{"/^" + regexp.QuoteMeta(name) + "$/i"})
	return string(filter)
}

// workerStart builds every start of Renovate: as w with no supplementary
// group, through the image entrypoint, with Redis off and both config files
// kept, since every run of a pass reads them. A repository run writes no
// discovered list; one a trigger named runs with autodiscover off. token is
// the run's minted token in App mode and empty in token mode, keep is
// RUN_KEEP_ENV's list, and the needles are every spelling of the run's
// platform login and of the secrets classify finds in its environment.
func workerStart(w worker, token string, keep, own, trig []string, repo *repoEntry) launch {
	// Renovate ranks a scalar setting on its command line above the
	// environment and every config file, and an empty value there still
	// counts as set.
	args, names := []string{renovateCmd, "--redis-url=", "--delete-config-file=false", "--delete-additional-config-file=false"}, []string(nil)
	if repo != nil && !repo.discovered {
		args = append(args, "--autodiscover=false")
	}
	if repo != nil {
		args, names = append(args, "--write-discovered-repos="), []string{repo.name}
	}
	env := runEnvironment(w, token != "", token, keep, own, trig, repo)
	creds := platformCredentials(env, token == "")
	for _, kv := range env {
		name, value, _ := strings.Cut(kv, "=")
		_, found := classify(name, value)
		for _, s := range found {
			creds = append(creds, credential{secret: s})
		}
	}
	return launch{
		args:    args,
		env:     env,
		needles: needlesFor(creds),
		repos:   names,
		cred:    syscall.Credential{Uid: w.uid, Gid: w.gid, Groups: []uint32{}},
	}
}

// discoveryStart is the discovery run's start: workerStart with no
// repository, Renovate writing its repositories list to discoveredFile and
// running none of them (lib/workers/global/index.ts writeDiscoveredRepos).
func discoveryStart(w worker, token string, keep, own, trig []string) launch {
	l := workerStart(w, token, keep, own, trig, nil)
	l.args = append(l.args, "--write-discovered-repos="+filepath.Join(w.path("run"), discoveredFile))
	l.report = discoveredFile
	return l
}

// withoutSettings is env without drsSettings, in a new slice.
func withoutSettings(env []string) []string {
	return only(env, func(string) bool { return true })
}

// only is env without drsSettings and each variable pass refuses by name,
// in a new slice.
func only(env []string, pass func(name string) bool) []string {
	return slices.DeleteFunc(slices.Clone(env), func(kv string) bool {
		key, _, _ := strings.Cut(kv, "=")
		return slices.Contains(drsSettings[:], key) || !pass(key)
	})
}
