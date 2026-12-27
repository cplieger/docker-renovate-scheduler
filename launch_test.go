package main

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// effective is env as os/exec hands it on: the last value of each key.
func effective(env []string) map[string]string {
	m := make(map[string]string, len(env))
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		m[k] = v
	}
	return m
}

// TestWorkerStart_ForcedKeysBeatBothSources: whatever drs's environment and
// the trigger's say, listed or not, the worker gets its own folders, the
// boundary's settings, no ENV_PREFIX and, in App mode, the run's token; drs
// forces no report setting, so the operator's reach the run.
func TestWorkerStart_ForcedKeysBeatBothSources(t *testing.T) {
	top := filepath.Join(repoStateRoot, "200007")
	want := map[string]string{
		"HOME":                           top + "/home",
		"XDG_CONFIG_HOME":                top + "/home/.config",
		"XDG_CACHE_HOME":                 top + "/home/.cache",
		"XDG_DATA_HOME":                  top + "/home/.local/share",
		"TMPDIR":                         top + "/run",
		"RENOVATE_BASE_DIR":              top + "/base",
		"RENOVATE_CACHE_DIR":             top + "/cache",
		"RENOVATE_BINARY_SOURCE":         "global",
		"RENOVATE_INHERIT_CONFIG_STRICT": "true",
		"RENOVATE_EXIT_CODE_FOR_ERRORS":  "true",
		"RENOVATE_PERSIST_REPO_DATA":     "true",
		"ENV_PREFIX":                     "",
		"DUMB_INIT_SETSID":               "0",
		"RENOVATE_TOKEN":                 "minted-token-value",
	}
	var clash, keep []string
	for k := range want {
		clash, keep = append(clash, k+"=from-a-source"), append(keep, k)
	}
	got := effective(workerStart(worker{uid: 200007}, "minted-token-value", keep, clash, clash, nil).env)
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
	report := []string{"RENOVATE_REPORT_TYPE=s3", "RENOVATE_REPORT_PATH=s3://bucket/report.json"}
	for mode, token := range map[string]string{"App mode": "minted-token-value", "token mode": ""} {
		got := effective(workerStart(worker{uid: 200007}, token, []string{"RENOVATE_REPORT_TYPE", "RENOVATE_REPORT_PATH"}, report, nil, &namedRepos([]string{"a/b"})[0]).env)
		if got["RENOVATE_REPORT_TYPE"] != "s3" || got["RENOVATE_REPORT_PATH"] != "s3://bucket/report.json" {
			t.Errorf("%s: report settings = %q and %q, want the operator's", mode, got["RENOVATE_REPORT_TYPE"], got["RENOVATE_REPORT_PATH"])
		}
	}
}

// TestWorkerStart_LayersTheSources: drs's environment comes first and the
// trigger's beats it; neither carries drs's own settings; in token mode the
// operator's token reaches the run.
func TestWorkerStart_LayersTheSources(t *testing.T) {
	var own, trig []string
	for _, k := range drsSettings {
		own, trig = append(own, k+"=drs"), append(trig, k+"=trigger")
	}
	own = append(own, "LOG_LEVEL=debug", "HTTPS_PROXY=http://proxy.invalid:3128", "RENOVATE_X=own", "RENOVATE_TOKEN=operator-token")
	trig = append(trig, "RENOVATE_X=trigger")
	before := slices.Clone(own)
	got := effective(workerStart(worker{uid: 200001}, "", nil, own, trig, nil).env)
	for _, k := range drsSettings {
		if v, ok := got[k]; ok {
			t.Errorf("drs's own setting %s reached the worker as %q", k, v)
		}
	}
	for k, v := range map[string]string{
		"LOG_LEVEL": "debug", "HTTPS_PROXY": "http://proxy.invalid:3128", "RENOVATE_X": "trigger", "RENOVATE_TOKEN": "operator-token",
	} {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
	if !slices.Equal(own, before) {
		t.Error("workerStart changed its caller's slice")
	}
}

// TestWorkerStart_StartsRenovateAsTheWorker: with Redis off and the config
// files kept on the command line, discovery off for a run of a repository a
// trigger named and left to the operator for one the discovery run listed,
// neither sending a file back, as the worker's UID and GID with no
// supplementary group.
func TestWorkerStart_StartsRenovateAsTheWorker(t *testing.T) {
	for _, tc := range []struct {
		name       string
		repos      []string
		discovered bool
		want       []string
	}{
		{"every repository", nil, false, []string{"renovate", "--redis-url=", "--delete-config-file=false", "--delete-additional-config-file=false"}},
		{"a named repository", []string{"a/b"}, false, []string{"renovate", "--redis-url=", "--delete-config-file=false", "--delete-additional-config-file=false", "--autodiscover=false", "--write-discovered-repos="}},
		{"a discovered repository", []string{"a/b"}, true, []string{"renovate", "--redis-url=", "--delete-config-file=false", "--delete-additional-config-file=false", "--write-discovered-repos="}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var repo *repoEntry
			if tc.repos != nil {
				repo = &namedRepos(tc.repos)[0]
				repo.discovered = tc.discovered
			}
			l := workerStart(worker{uid: 200003, gid: 200004}, "", nil, nil, nil, repo)
			if !slices.Equal(l.args, tc.want) || !slices.Equal(l.repos, tc.repos) || l.report != "" {
				t.Errorf("arguments = %q for %q, report %q; want %q and none", l.args, l.repos, l.report, tc.want)
			}
			if c := l.cred; c.Uid != 200003 || c.Gid != 200004 || c.Groups == nil || len(c.Groups) != 0 || c.NoSetGroups {
				t.Errorf("credential = %+v, want the worker's UID 200003 and GID 200004 and an empty group list set", c)
			}
		})
	}
	w := worker{uid: 200003, gid: 200004}
	l := discoveryStart(w, "minted-token-value", nil, nil, nil)
	if want := []string{"renovate", "--redis-url=", "--delete-config-file=false", "--delete-additional-config-file=false", "--write-discovered-repos=" + w.path("run") + "/" + discoveredFile}; !slices.Equal(l.args, want) || l.report != discoveredFile || l.repos != nil {
		t.Errorf("discovery start: arguments %q, report %q, repos %q; want %q and its list sent back", l.args, l.report, l.repos, want)
	}
}

// TestWorkerStart_PassesTheRepositorysEntryInTheEnvironment: a run's
// repository reaches Renovate as its entry, a name or an object whole, in
// RENOVATE_REPOSITORIES, which beats both sources, and never on the command
// line, whose arguments Renovate's migration rewrites.
func TestWorkerStart_PassesTheRepositorysEntryInTheEnvironment(t *testing.T) {
	object := `{"repository":"a/b","labels":["deps"]}`
	clash := []string{`RENOVATE_REPOSITORIES=["x/y"]`}
	for _, repo := range []repoEntry{namedRepos([]string{"org/foo--aliases"})[0], {name: "a/b", entry: json.RawMessage(object)}} {
		for mode, token := range map[string]string{"App mode": "minted-token-value", "token mode": ""} {
			t.Run(mode+" "+repo.name, func(t *testing.T) {
				l := workerStart(worker{uid: 200001}, token, []string{"RENOVATE_REPOSITORIES"}, clash, clash, &repo)
				var got, want any
				setting := effective(l.env)["RENOVATE_REPOSITORIES"]
				if err := json.Unmarshal([]byte(setting), &got); err != nil || json.Unmarshal([]byte(`[`+string(repo.entry)+`]`), &want) != nil || !reflect.DeepEqual(got, want) {
					t.Errorf("RENOVATE_REPOSITORIES = %s (%v), want the entry %s whole", setting, err, repo.entry)
				}
				if i := slices.IndexFunc(l.args, func(a string) bool { return strings.Contains(a, "/") }); i >= 0 {
					t.Errorf("argument %q names a repository", l.args[i])
				}
				if !slices.Equal(l.repos, []string{repo.name}) {
					t.Errorf("repos = %q, want the entry's name", l.repos)
				}
			})
		}
	}
}

// TestWorkerStart_ADiscoveredRunKeepsAutodiscoverNarrowedToItsRepository: a
// run of a repository the discovery run listed gets an autodiscoverFilter
// naming it alone, which beats an operator's from either source, listed or
// not, in both modes; a run of a named repository gets none from drs.
func TestWorkerStart_ADiscoveredRunKeepsAutodiscoverNarrowedToItsRepository(t *testing.T) {
	operator := []string{envAutodiscoverFilter + `=["org/*"]`}
	for mode, token := range map[string]string{"App mode": "minted-token-value", "token mode": ""} {
		discovered := repoEntry{name: "Org/My.Repo", entry: json.RawMessage(`"Org/My.Repo"`), discovered: true}
		l := workerStart(worker{uid: 200001}, token, []string{envAutodiscoverFilter}, operator, operator, &discovered)
		if got, want := effective(l.env)[envAutodiscoverFilter], `["/^Org/My\\.Repo$/i"]`; got != want {
			t.Errorf("%s: discovered run's %s = %s, want %s", mode, envAutodiscoverFilter, got, want)
		}
		named := namedRepos([]string{"Org/My.Repo"})[0]
		if got := lookupEnv(workerStart(worker{uid: 200001}, token, nil, nil, nil, &named).env, envAutodiscoverFilter); got != "" {
			t.Errorf("%s: named run's %s = %s, want none from drs", mode, envAutodiscoverFilter, got)
		}
	}
}

// TestAutodiscoverFilterFor_MatchesItsNameAlone reads each filter as Renovate
// does (lib/util/string-match.ts: /pattern/i is a case-insensitive regex):
// it matches its name in any case, and no name that differs by a character
// a regex would read specially, by a suffix, a prefix or a parent.
func TestAutodiscoverFilterFor_MatchesItsNameAlone(t *testing.T) {
	for _, name := range []string{"Org/my.repo-x_y", "group/sub/Proj.JS", "a/b+c", "o/(r)"} {
		var patterns []string
		if err := json.Unmarshal([]byte(autodiscoverFilterFor(name)), &patterns); err != nil || len(patterns) != 1 {
			t.Fatalf("autodiscoverFilterFor(%q) = %s (%v), want a JSON array of one pattern", name, autodiscoverFilterFor(name), err)
		}
		body, prefixed := strings.CutPrefix(patterns[0], "/")
		body, suffixed := strings.CutSuffix(body, "/i")
		if !prefixed || !suffixed {
			t.Fatalf("pattern %q is not /.../i", patterns[0])
		}
		rx := regexp.MustCompile("(?i)" + body)
		for _, same := range []string{name, strings.ToUpper(name), strings.ToLower(name)} {
			if !rx.MatchString(same) {
				t.Errorf("%s does not match %q", patterns[0], same)
			}
		}
		for _, other := range []string{strings.NewReplacer(".", "x", "+", "", "(", "x").Replace(name), name + "2", "x" + name, name[:strings.LastIndex(name, "/")]} {
			if other != name && rx.MatchString(other) {
				t.Errorf("%s matches %q, another repository", patterns[0], other)
			}
		}
	}
}

// TestWorkerStart_NeedlesHoldThePlatformLoginAndWhatClassifyFinds: the
// needles cover the run's token and a GitHub token the run keeps, never an
// operator credential classify does not hold, nor a GitHub token App mode
// keeps out of the run.
func TestWorkerStart_NeedlesHoldThePlatformLoginAndWhatClassifyFinds(t *testing.T) {
	own := []string{`RENOVATE_HOST_RULES=[{"matchHost":"npm.invalid","password":"host-rule-password"}]`, "KEPT=" + testInstallationToken, "DROPPED=" + testPAT}
	l := workerStart(worker{uid: 200001}, "minted-token-value", []string{"KEPT"}, own, nil, nil)
	for _, s := range []string{"minted-token-value", testInstallationToken} {
		if !slices.Contains(l.needles, s) {
			t.Errorf("needles miss %q", s)
		}
	}
	for _, s := range []string{"host-rule-password", testPAT} {
		if slices.Contains(l.needles, s) {
			t.Errorf("needles hold %q", s)
		}
	}
	entry := `{"repository":"a/b","hostRules":[{"matchHost":"api.github.com","token":"` + testPAT + `"}]}`
	l = workerStart(worker{uid: 200001}, "minted-token-value", nil, nil, nil, &repoEntry{name: "a/b", entry: json.RawMessage(entry)})
	if !slices.Contains(l.needles, testPAT) {
		t.Errorf("needles miss the token of the run's repositories entry")
	}
}

// appNotes are envNotes' verdicts on own and on trig for an App-mode run
// of repo: what the start and a trigger name.
func appNotes(keep, own, trig []string, repo *repoEntry) (ownLeft []string, ownFlags []envFlag, trigLeft []string, trigFlags []envFlag) {
	ownLeft, ownFlags = envNotes(own, runEnvironment(worker{uid: 200001}, true, "", keep, own, nil, repo), false)
	trigLeft, trigFlags = envNotes(trig, runEnvironment(worker{uid: 200001}, true, "", keep, own, trig, repo), true)
	return ownLeft, ownFlags, trigLeft, trigFlags
}

// TestEnvNotes_AValueDrsSetsIsNeitherNamedNorMasked: a variable a forced
// key replaces never reaches the run, listed or not, from either source, so
// drs names nothing it holds and masks nothing for it: the folders, and on
// a run of a repository the repositories list. A discovery run gets a
// listed list as set, named and masked, and an unlisted one is left out.
func TestEnvNotes_AValueDrsSetsIsNeitherNamedNorMasked(t *testing.T) {
	list := `RENOVATE_REPOSITORIES=[{"repository":"x/y","token":"` + testPAT + `"}]`
	src := []string{"HOME=" + testFineGrained, "TMPDIR=" + testInstallationToken, list}
	repo := &namedRepos([]string{"a/b"})[0]
	for _, keep := range [][]string{{"HOME", "TMPDIR", "RENOVATE_REPOSITORIES"}, nil} {
		ownLeft, ownFlags, trigLeft, trigFlags := appNotes(keep, src, src, repo)
		if ownLeft != nil || ownFlags != nil || trigLeft != nil || trigFlags != nil {
			t.Errorf("keep %q: left %q and %q, flags %+v and %+v, want none", keep, ownLeft, trigLeft, ownFlags, trigFlags)
		}
		for mode, token := range map[string]string{"App mode": "minted-token-value", "token mode": ""} {
			l := workerStart(worker{uid: 200001}, token, keep, src, src, repo)
			for _, s := range []string{testPAT, testFineGrained, testInstallationToken} {
				if slices.Contains(l.needles, s) {
					t.Errorf("%s, keep %q: needles hold %q, a value the run never gets", mode, keep, s)
				}
			}
		}
	}
	keep := []string{"RENOVATE_REPOSITORIES"}
	_, ownFlags, _, trigFlags := appNotes(keep, []string{list}, []string{list}, nil)
	want := []envFlag{{name: "RENOVATE_REPOSITORIES", holds: heldGitHubToken}}
	if l := discoveryStart(worker{uid: 200001}, "minted-token-value", keep, nil, []string{list}); !slices.Contains(l.env, list) || !slices.Contains(l.needles, testPAT) || !slices.Equal(ownFlags, want) || !slices.Equal(trigFlags, want) {
		t.Errorf("discovery, listed: flags %+v and %+v, want the list passed, named and masked", ownFlags, trigFlags)
	}
	if ownLeft, _, trigLeft, _ := appNotes(nil, []string{list}, []string{list}, nil); !slices.Equal(ownLeft, keep) || !slices.Equal(trigLeft, keep) {
		t.Errorf("discovery, not listed: left %q and %q, want the list named as left out", ownLeft, trigLeft)
	}
}

// runNames are the names every run gets from forcedKeys, written out rather
// than read from forcedKeys, so a name it adds or drops fails
// TestRunEnvironment_HoldsExactlyTheNamesItMay until it is named here.
var runNames = []string{
	"DUMB_INIT_SETSID", "ENV_PREFIX", "HOME", "RENOVATE_BASE_DIR", "RENOVATE_BINARY_SOURCE", "RENOVATE_CACHE_DIR",
	"RENOVATE_EXIT_CODE_FOR_ERRORS", "RENOVATE_INHERIT_CONFIG_STRICT", "RENOVATE_PERSIST_REPO_DATA", "TMPDIR",
	"XDG_CACHE_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME",
}

// runtimeNames are the ENV names of the Renovate base image the Dockerfile
// pins, and settingNames the settings drs reads, both written out and sorted;
// the test below fails when imageRuntime or drsSettings gains or loses a name.
var (
	runtimeNames = []string{"BASH_ENV", "ENV", "LANG", "LC_ALL", "PATH"}
	settingNames = []string{
		"ALLOWED_HOSTS", "ALLOW_READABLE_APP_KEY", "GITHUB_APP_ID", "GITHUB_APP_INSTALLATION_ID", "GITHUB_APP_PRIVATE_KEY",
		"GITHUB_APP_PRIVATE_KEY_FILE", "METRICS_LISTEN_ADDR", "RUN_INTERVAL", "RUN_KEEP_ENV", "RUN_TIMEOUT", "RUN_UID_RANGE",
	}
)

// TestRunEnvironment_HoldsExactlyTheNamesItMay pins imageRuntime and
// drsSettings to the names above, and the whole name set of a run, which the
// image cannot observe. Both sources set every runtime name
// and every drs setting, and App mode lists them all. App mode: the runtime
// names, the other names RUN_KEEP_ENV lists, the run's names and the token,
// plus RENOVATE_REPOSITORIES and, for a discovered run, the autodiscover
// filter. Token mode: both sources but drs's settings, and the operator's
// token. In both, every runtime name holds drs's value.
func TestRunEnvironment_HoldsExactlyTheNamesItMay(t *testing.T) {
	if got := slices.Sorted(slices.Values(imageRuntime[:])); !slices.Equal(got, runtimeNames) {
		t.Errorf("imageRuntime = %q, want %q", got, runtimeNames)
	}
	if got := slices.Sorted(slices.Values(drsSettings[:])); !slices.Equal(got, settingNames) {
		t.Errorf("drsSettings = %q, want %q", got, settingNames)
	}
	var own, trig []string
	for _, name := range slices.Concat(runtimeNames, settingNames) {
		own, trig = append(own, name+"=own-"+name), append(trig, name+"=trigger-"+name)
	}
	own = append(own, "HOME=/root", "HOSTNAME=c0ffee", "KEPT_OWN=1", "UNLISTED_OWN=1", "RENOVATE_TOKEN=operator-token", `RENOVATE_REPOSITORIES=["x/y"]`)
	trig = append(trig, "KEPT_TRIG=1", "UNLISTED_TRIG=1", "HOME=/trigger", "TMPDIR=/trigger")
	keep := slices.Concat([]string{"KEPT_OWN", "KEPT_TRIG", "HOME", "TMPDIR"}, runtimeNames, settingNames)
	app := slices.Concat(runNames, runtimeNames, []string{"KEPT_OWN", "KEPT_TRIG", "RENOVATE_TOKEN"})
	tokenMode := slices.Concat(runNames, runtimeNames, []string{"HOSTNAME", "KEPT_OWN", "KEPT_TRIG", "RENOVATE_TOKEN", "UNLISTED_OWN", "UNLISTED_TRIG", "RENOVATE_REPOSITORIES"})
	named := namedRepos([]string{"a/b"})[0]
	discovered := repoEntry{name: "a/b", entry: json.RawMessage(`"a/b"`), discovered: true}
	for _, c := range []struct {
		name  string
		token string
		repo  *repoEntry
		want  []string
	}{
		{"App mode, the discovery run", "minted-token-value", nil, app},
		{"App mode, a named repository", "minted-token-value", &named, append(slices.Clone(app), "RENOVATE_REPOSITORIES")},
		{"App mode, a discovered repository", "minted-token-value", &discovered, append(slices.Clone(app), "RENOVATE_REPOSITORIES", "RENOVATE_AUTODISCOVER_FILTER")},
		{"token mode, the discovery run", "", nil, tokenMode},
		{"token mode, a named repository", "", &named, tokenMode},
		{"token mode, a discovered repository", "", &discovered, append(slices.Clone(tokenMode), "RENOVATE_AUTODISCOVER_FILTER")},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := worker{uid: 200001}
			env := runEnvironment(w, c.token != "", c.token, keep, own, trig, c.repo)
			var got []string
			for _, kv := range env {
				name, _, _ := strings.Cut(kv, "=")
				got = append(got, name)
			}
			slices.Sort(got)
			want := slices.Sorted(slices.Values(c.want))
			if !slices.Equal(got, want) {
				t.Fatalf("names = %q\nwant    %q", got, want)
			}
			values := effective(env)
			wantValues := map[string]string{
				"HOME": w.path("home"), "TMPDIR": w.path("run"), "RENOVATE_REPOSITORIES": `["x/y"]`,
				"RENOVATE_TOKEN": map[bool]string{true: "minted-token-value", false: "operator-token"}[c.token != ""],
			}
			for _, name := range runtimeNames {
				wantValues[name] = "own-" + name
			}
			switch {
			case c.repo != nil:
				wantValues["RENOVATE_REPOSITORIES"] = `["a/b"]`
			case c.token != "":
				delete(wantValues, "RENOVATE_REPOSITORIES")
			}
			for name, value := range wantValues {
				if values[name] != value {
					t.Errorf("%s = %q, want %q", name, values[name], value)
				}
			}
		})
	}
}

// TestWorkerStart_AppModePassesOnlyWhatIsListed: in App mode a run gets the
// image's runtime names from drs's environment and the names keep lists from
// either source, the trigger's value first; the trigger cannot pass another
// name or an image runtime value, listed or not, and a listed drs setting
// stays out. Each source is told of each variable it sets that listing would
// pass, never of one drs sets for the run or a trigger's runtime name.
func TestWorkerStart_AppModePassesOnlyWhatIsListed(t *testing.T) {
	own := []string{
		"PATH=/usr/bin", "LANG=C.UTF-8", "LOG_LEVEL=debug", "RENOVATE_ONBOARDING=false", "HOME=/root", "HOSTNAME=c0ffee",
		`RENOVATE_HOST_RULES=[{matchHost:'ghcr.io',password:'opaque-host-rule-value'}]`, "PKG_PAT=opaque-pkg-value", "LISTED=own",
		envAppKeyFile + "=/run/secrets/key",
	}
	trig := []string{"PATH=/trigger/bin", "LANG=C", "LC_ALL=C", "BASH_ENV=/trigger/env", "ENV=/trigger/env", "LISTED=trigger", "UNLISTED=x"}
	keep := []string{"RENOVATE_ONBOARDING", "LISTED", "PATH", "LANG", "LC_ALL", "BASH_ENV", "ENV", envAppKeyFile}
	l := workerStart(worker{uid: 200001}, "minted-token-value", keep, own, trig, nil)
	got := effective(l.env)
	for k, v := range map[string]string{"PATH": "/usr/bin", "LANG": "C.UTF-8", "RENOVATE_ONBOARDING": "false", "LISTED": "trigger", "RENOVATE_TOKEN": "minted-token-value"} {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
	for _, k := range []string{"LC_ALL", "BASH_ENV", "ENV", "LOG_LEVEL", "HOSTNAME", "RENOVATE_HOST_RULES", "PKG_PAT", "UNLISTED", envAppKeyFile} {
		if v, ok := got[k]; ok {
			t.Errorf("the run got %s = %q", k, v)
		}
	}
	ownLeft, ownFlags, trigLeft, trigFlags := appNotes(keep, own, trig, nil)
	if want := []string{"HOSTNAME", "LOG_LEVEL", "PKG_PAT", "RENOVATE_HOST_RULES"}; !slices.Equal(ownLeft, want) || ownFlags != nil {
		t.Errorf("drs's environment: left %q, flags %+v, want %q and no flag", ownLeft, ownFlags, want)
	}
	if want := []string{"UNLISTED"}; !slices.Equal(trigLeft, want) || trigFlags != nil {
		t.Errorf("the trigger's: left %q, flags %+v, want %q and no flag", trigLeft, trigFlags, want)
	}
	if _, _, trigLeft, _ := appNotes(keep, nil, trig, nil); !slices.Equal(trigLeft, []string{"UNLISTED"}) {
		t.Errorf("the trigger's, drs setting no runtime name: left %q, want UNLISTED alone", trigLeft)
	}
	same := []string{"PATH=/usr/bin:" + testPAT}
	if _, ownFlags, _, trigFlags := appNotes(nil, same, same, nil); trigFlags != nil || !slices.Equal(ownFlags, []envFlag{{name: "PATH", holds: heldGitHubToken}}) {
		t.Errorf("a trigger's PATH equal to drs's: flags %+v and %+v, want drs's PATH named alone", ownFlags, trigFlags)
	}
}

// flagCases are what classify names in a variable, each with the reason
// drs logs; written out rather than read from classify, so a case it stops
// naming fails here. "value-not-shown" and the tokens' characters mark each
// value.
var flagCases = []struct{ env, holds string }{
	{"RENOVATE_GITHUB_COM_TOKEN=value-not-shown", "a GitHub token"},
	{"RENOVATE_FORK_TOKEN=value-not-shown", "a GitHub token"},
	{"GITHUB_COM_TOKEN=value-not-shown", "a GitHub token"},
	{"GITHUB_TOKEN=value-not-shown", "a GitHub token"},
	{"GH_TOKEN=value-not-shown", "a GitHub token"},
	{"RENOVATE_PACKAGES_PAT=" + testPAT, "a GitHub token"},
	{"FINE_GRAINED=" + testFineGrained, "a GitHub token"},
	{"INSTALLATION=" + testInstallationToken, "a GitHub token"},
	{`RENOVATE_X={"a":["\u0067hp_A1b2C3d4E5f6G7h8I9j0K1l2M3n4O5p6Q7r8"]}`, "a GitHub token"}, // gitleaks:allow (made-up token)
	{"RENOVATE_REDIS_URL=redis://user:value-not-shown@redis.invalid", "a Redis URL and its login"},
}

// TestWorkerStart_AppModeFlagsWhatAListedVariableHolds: in App mode a case
// keep lists reaches the run and is named with its reason; one it does not
// list stays out and is only named as left out; token mode passes it;
// RENOVATE_TOKEN is the run's own token whatever keep says, and the
// operator's is named to each source that sets it.
func TestWorkerStart_AppModeFlagsWhatAListedVariableHolds(t *testing.T) {
	for _, tc := range flagCases {
		name, value, _ := strings.Cut(tc.env, "=")
		t.Run(name, func(t *testing.T) {
			keep := []string{"OTHER", name}
			l := workerStart(worker{uid: 200001}, "minted-token-value", keep, nil, []string{tc.env}, nil)
			_, _, trigLeft, trigFlags := appNotes(keep, nil, []string{tc.env}, nil)
			if !slices.Contains(l.env, tc.env) || trigLeft != nil || !slices.Equal(trigFlags, []envFlag{{name: name, holds: tc.holds}}) {
				t.Errorf("listed: left %q, flags %+v, want %s passed and named", trigLeft, trigFlags, name)
			}
			l = workerStart(worker{uid: 200001}, "minted-token-value", nil, []string{tc.env}, nil, nil)
			ownLeft, ownFlags, _, _ := appNotes(nil, []string{tc.env}, nil, nil)
			if slices.ContainsFunc(l.env, func(kv string) bool { return strings.Contains(kv, value) }) || ownFlags != nil || !slices.Equal(ownLeft, []string{name}) {
				t.Errorf("not listed: env %q, flags %+v, left %q, want %s left out and named so", l.env, ownFlags, ownLeft, name)
			}
			if l = workerStart(worker{uid: 200001}, "", nil, []string{tc.env}, nil, nil); !slices.Contains(l.env, tc.env) {
				t.Errorf("token mode: env %q, want %s passed", l.env, name)
			}
		})
	}
	for _, operator := range []string{testPAT, "opaque-operator-token"} {
		for _, keep := range [][]string{{"RENOVATE_TOKEN"}, nil} {
			src := []string{"RENOVATE_TOKEN=" + operator}
			l := workerStart(worker{uid: 200001}, "minted-token-value", keep, src, src, nil)
			ownLeft, ownFlags, trigLeft, trigFlags := appNotes(keep, src, src, nil)
			want := []envFlag{{name: "RENOVATE_TOKEN", holds: heldRunToken}}
			if got := effective(l.env)["RENOVATE_TOKEN"]; got != "minted-token-value" || !slices.Equal(ownFlags, want) || !slices.Equal(trigFlags, want) || ownLeft != nil || trigLeft != nil {
				t.Errorf("keep %q: RENOVATE_TOKEN = %q, flags %+v and %+v, left %q and %q, want the minted token and the operator's named to each", keep, got, ownFlags, trigFlags, ownLeft, trigLeft)
			}
		}
	}
	for _, kv := range []string{
		"RENOVATE_REDIS_URL=", `RENOVATE_CONFIG={"onboarding":false}`, "RENOVATE_TOKEN_X=y", "ghp_LIKE=short",
		"RENOVATE_X_REPOS=acme/github_pat_rotation_integration_tests", `RENOVATE_HOST_RULES=[{"matchHost":"api.github.com","token":"opaque-rule-token"}]`,
		"X=ghp_" + strings.Repeat("a", 35), "Y=xghp_A1b2C3d4E5f6G7h8I9j0K1l2M3n4O5p6Q7r8", "URL=https://opaque-url-token@github.com/o/r.git", // gitleaks:allow (made-up token)
	} {
		name, _, _ := strings.Cut(kv, "=")
		l := workerStart(worker{uid: 200001}, "minted-token-value", []string{name}, []string{kv}, nil, nil)
		if _, flags, _, _ := appNotes([]string{name}, []string{kv}, nil, nil); !slices.Contains(l.env, kv) || flags != nil {
			t.Errorf("%s: flags = %+v, want it passed and named for nothing: classify knows no GitHub token there", name, flags)
		}
	}
}

// TestWorkerStart_ALaterSourceDecides: the trigger's value of a listed
// variable is the one the run gets and the one classify judges, so a clean
// one replaces drs's GitHub token and a token the trigger brings is named.
func TestWorkerStart_ALaterSourceDecides(t *testing.T) {
	const pat = "RENOVATE_HOST_RULES=" + testPAT
	keep := []string{"RENOVATE_HOST_RULES"}
	l := workerStart(worker{uid: 200001}, "minted-token-value", keep, []string{pat}, []string{"RENOVATE_HOST_RULES=[]"}, nil)
	_, _, _, flags := appNotes(keep, []string{pat}, []string{"RENOVATE_HOST_RULES=[]"}, nil)
	if slices.Contains(l.env, pat) || !slices.Contains(l.env, "RENOVATE_HOST_RULES=[]") || flags != nil || slices.Contains(l.needles, testPAT) {
		t.Errorf("env %q, flags %+v, want the trigger's clean value alone and no needle for drs's", l.env, flags)
	}
	l = workerStart(worker{uid: 200001}, "minted-token-value", keep, []string{"RENOVATE_HOST_RULES=[]"}, []string{pat}, nil)
	_, _, _, flags = appNotes(keep, []string{"RENOVATE_HOST_RULES=[]"}, []string{pat}, nil)
	if !slices.Contains(l.env, pat) || !slices.Equal(flags, []envFlag{{name: "RENOVATE_HOST_RULES", holds: heldGitHubToken}}) || !slices.Contains(l.needles, testPAT) {
		t.Errorf("env %q, flags %+v, want the trigger's token passed, named and masked", l.env, flags)
	}
}

// sourceFiles parses the package's own files, its tests left out.
func sourceFiles(t *testing.T) (*token.FileSet, []*ast.File) {
	t.Helper()
	names, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var files []*ast.File
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	if len(files) == 0 {
		t.Fatal("no source file in the test's folder")
	}
	return fset, files
}

// eachFunc runs visit over every node of each function declared in files,
// with the function's name and the file's imports by the name they go by.
func eachFunc(files []*ast.File, visit func(fn string, imports map[string]string, n ast.Node)) {
	for _, f := range files {
		imports := map[string]string{}
		for _, imp := range f.Imports {
			path, _ := strconv.Unquote(imp.Path.Value)
			name := filepath.Base(path)
			if major := strings.TrimPrefix(name, "v"); major != name && strings.Trim(major, "0123456789") == "" {
				name = filepath.Base(filepath.Dir(path))
			}
			if imp.Name != nil {
				name = imp.Name.Name
			}
			imports[name] = path
		}
		for _, d := range f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok {
				ast.Inspect(fd, func(n ast.Node) bool {
					visit(fd.Name.Name, imports, n)
					return true
				})
			}
		}
	}
}

// calledFunc is the import path and name of the package function call
// calls, if it calls one.
func calledFunc(imports map[string]string, call *ast.CallExpr) (path, name string) {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return "", ""
	}
	if pkg, ok := sel.X.(*ast.Ident); ok {
		return imports[pkg.Name], sel.Sel.Name
	}
	return "", ""
}

// TestLaunch_OnlyWorkerStartBuildsOne: every start of Renovate goes through
// workerStart, because no other function makes a launch; drs starts a
// process only through asWorker, and the worker starts Renovate only in
// superviseRun, from the run drs built from a launch.
func TestLaunch_OnlyWorkerStartBuildsOne(t *testing.T) {
	fset, files := sourceFiles(t)
	isLaunch := func(e ast.Expr) bool { id, ok := e.(*ast.Ident); return ok && id.Name == "launch" }
	starters := []string{"asWorker", "superviseRun"}
	starts := map[string][]string{"os/exec": {"Command", "CommandContext"}, "os": {"StartProcess"}, "syscall": {"ForkExec", "StartProcess", "Exec"}}
	eachFunc(files, func(fn string, imports map[string]string, n ast.Node) {
		made := false
		switch v := n.(type) {
		case *ast.CompositeLit:
			made = isLaunch(v.Type)
			if sel, ok := v.Type.(*ast.SelectorExpr); ok && sel.Sel.Name == "Cmd" && imports[fmt.Sprint(sel.X)] == "os/exec" && !slices.Contains(starters, fn) {
				t.Errorf("%s: %s builds an exec.Cmd", fset.Position(v.Pos()), fn)
			}
		case *ast.ValueSpec:
			made = isLaunch(v.Type)
		case *ast.CallExpr:
			if id, ok := v.Fun.(*ast.Ident); ok && id.Name == "new" && len(v.Args) == 1 {
				made = isLaunch(v.Args[0])
			}
			if path, name := calledFunc(imports, v); slices.Contains(starts[path], name) && !slices.Contains(starters, fn) {
				t.Errorf("%s: %s starts a process with %s.%s", fset.Position(v.Pos()), fn, path, name)
			}
		}
		if made && fn != "workerStart" {
			t.Errorf("%s: %s makes a launch", fset.Position(n.Pos()), fn)
		}
	})
}

// sharedSettings are settings drs reads that Renovate reads too, so
// workerStart hands them on: the log level and the proxy spellings.
var sharedSettings = []string{"LOG_LEVEL", "HTTPS_PROXY", "https_proxy", "NO_PROXY", "no_proxy", "RENOVATE_PLATFORM", "RENOVATE_WRITE_DISCOVERED_REPOS"}

// TestDrsSettings_NameEveryRead derives drs's environment reads from its
// code, its imports resolved by path: each key envx.K makes or an os getter
// reads is one of drsSettings or of sharedSettings, every drsSettings entry is
// read, and a key the code passes as no constant is read only where the proxy
// settings are.
func TestDrsSettings_NameEveryRead(t *testing.T) {
	fset, files := sourceFiles(t)
	consts := map[string]string{}
	for _, f := range files {
		for _, d := range f.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			for _, spec := range gd.Specs {
				vs := spec.(*ast.ValueSpec)
				for i, v := range vs.Values {
					if lit, ok := v.(*ast.BasicLit); ok && lit.Kind == token.STRING {
						consts[vs.Names[i].Name], _ = strconv.Unquote(lit.Value)
					}
				}
			}
		}
	}
	read := map[string]bool{}
	eachFunc(files, func(fn string, imports map[string]string, n ast.Node) {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) == 0 {
			return
		}
		path, name := calledFunc(imports, call)
		if (path != "github.com/cplieger/go/envx/v3" || name != "K") && (path != "os" || name != "Getenv" && name != "LookupEnv") {
			return
		}
		var key string
		switch a := call.Args[0].(type) {
		case *ast.BasicLit:
			key, _ = strconv.Unquote(a.Value)
		case *ast.Ident:
			key = consts[a.Name]
		}
		switch {
		case key == "" && slices.Contains([]string{"proxySpellingsAgree", "socks5hRefused"}, fn):
		case key == "":
			t.Errorf("%s: %s.%s in %s reads a key that is no constant", fset.Position(call.Pos()), path, name, fn)
		case !slices.Contains(drsSettings[:], key) && !slices.Contains(sharedSettings, key):
			t.Errorf("%s: %s reads %s, which is in neither drsSettings nor sharedSettings", fset.Position(call.Pos()), fn, key)
		default:
			read[key] = true
		}
	})
	for _, k := range drsSettings {
		if !read[k] {
			t.Errorf("drsSettings lists %s, which no code reads", k)
		}
	}
	for _, pair := range proxySpellings {
		for _, k := range pair {
			if !slices.Contains(sharedSettings, k) {
				t.Errorf("proxySpellings reads %s, which sharedSettings does not name", k)
			}
		}
	}
}

// composeEnv reads the environment of compose.yaml's one service strictly:
// one `environment:` block of NAME: "value" lines, each value double-quoted
// with no escape and an optional ` # comment` after it. Any other line in the
// block, a name twice, a second block or a commented-out opener fails, so the
// test reads what compose reads or nothing.
func composeEnv(text string) (map[string]string, error) {
	row := regexp.MustCompile(`^([A-Z][A-Z0-9_]*): "([^"\\]*)"(?:\s+#.*)?$`)
	env := map[string]string{}
	blocks, open := 0, -1
	for i, line := range strings.Split(text, "\n") {
		text := strings.TrimSpace(line)
		indent := len(line) - len(strings.TrimLeft(line, " "))
		switch {
		case text == "environment:":
			blocks++
			open = indent
		case strings.TrimSpace(strings.TrimPrefix(text, "#")) == "environment:":
			return nil, fmt.Errorf("line %d: a commented-out environment block", i+1)
		case text == "" || strings.HasPrefix(text, "#"):
		case open >= 0 && indent > open:
			m := row.FindStringSubmatch(text)
			if m == nil {
				return nil, fmt.Errorf("line %d: %q is not a NAME: \"value\" line", i+1, text)
			}
			if _, twice := env[m[1]]; twice {
				return nil, fmt.Errorf("line %d: %s is set twice", i+1, m[1])
			}
			env[m[1]] = m[2]
		default:
			open = -1
		}
	}
	if blocks != 1 {
		return nil, fmt.Errorf("%d environment blocks, want one", blocks)
	}
	return env, nil
}

func TestComposeEnv(t *testing.T) {
	const svc = "services:\n  renovate:\n    environment:\n"
	for _, c := range []struct {
		name, text string
		want       map[string]string
	}{
		{"inline comment", svc + `      RUN_KEEP_ENV: "LOG_FORMAT,X"  # the runs inherit these` + "\n", map[string]string{"RUN_KEEP_ENV": "LOG_FORMAT,X"}},
		{"quoted hash", svc + `      A: "x # y"` + "\n", map[string]string{"A": "x # y"}},
		{"comment lines", svc + "      # a note\n      A: \"1\"\n\n    read_only: true\n", map[string]string{"A": "1"}},
		{"bare value", svc + "      A: 1\n", nil},
		{"list form", svc + "      - A=1\n", nil},
		{"name twice", svc + "      A: \"1\"\n      A: \"2\"\n", nil},
		{"two blocks", svc + "      A: \"1\"\n  other:\n    environment:\n      B: \"2\"\n", nil},
		{"commented opener", "services:\n  renovate:\n    # environment:\n", nil},
		{"no block", "services:\n  renovate:\n    read_only: true\n", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := composeEnv(c.text)
			if c.want == nil {
				if err == nil {
					t.Fatalf("composeEnv = %v, want an error", got)
				}
				return
			}
			if err != nil || !reflect.DeepEqual(got, c.want) {
				t.Fatalf("composeEnv = %v, %v; want %v", got, err, c.want)
			}
		})
	}
}

// TestComposeExample_EverySettingIsReadOrForwarded holds compose.yaml's App
// example to variables drs reads itself or forwards to the runs through
// RUN_KEEP_ENV, since an App run gets no other variable of drs's environment.
// It proves drs reads or forwards each name, not that Renovate reads it.
func TestComposeExample_EverySettingIsReadOrForwarded(t *testing.T) {
	b, err := os.ReadFile("compose.yaml")
	if err != nil {
		t.Fatal(err)
	}
	env, err := composeEnv(string(b))
	if err != nil {
		t.Fatalf("compose.yaml: %v", err)
	}
	if len(env) == 0 {
		t.Fatal("compose.yaml sets no environment, so nothing is checked")
	}
	t.Setenv(envRunKeepEnv, env[envRunKeepEnv])
	keep := keepEnv()
	for name := range env {
		if !slices.Contains(drsSettings[:], name) && !slices.Contains(sharedSettings, name) && !slices.Contains(keep, name) {
			t.Errorf("compose.yaml sets %s, which drs does not read and RUN_KEEP_ENV does not list, so no App run gets it", name)
		}
	}
}
