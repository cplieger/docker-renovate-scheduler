package main

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/cplieger/go/health/v2"
	"github.com/cplieger/go/measure/v3"
)

// The condition ids, each a fixed name of what stands open. A listed
// variable's id is envIDPrefix and its name in small letters.
const (
	idAppKey    = "app_key:file"
	idDataDir   = "data_dir:folder"
	idStateRoot = "state_root:folder"
	envIDPrefix = "env:"

	codeTokenInRun = "github_token_in_run" //nolint:gosec // a condition's name, not a credential
)

// conditionCodes is drs's list of standing warnings. Each is known once drs
// has started and holds until its next start.
func conditionCodes() health.Codes {
	return health.Codes{
		health.DataReachWide(),
		{
			Name: codeTokenInRun, Subject: "setting", Level: health.LevelWarning,
			Meaning: "A variable RUN_KEEP_ENV names holds a GitHub token, so the code of every repository can read it.",
		},
	}
}

// openDoors are the conditions drs found while it started, by code and id.
type openDoors map[string][]string

func (o openDoors) add(code, id string) {
	if !slices.Contains(o[code], id) {
		o[code] = append(o[code], id)
	}
}

// tokensInRuns adds each of flags that hands every run a GitHub token.
func (o openDoors) tokensInRuns(flags []envFlag) {
	for _, f := range flags {
		if f.name != envRenovateToken && f.holds == heldGitHubToken {
			o.add(codeTokenInRun, envIDPrefix+strings.ToLower(f.name))
		}
	}
}

// register serves the family condition{code, id} on reg: 1 for each door
// found open, 0 for the others drs looks at, keep's variables among them.
func (o openDoors) register(reg *measure.Registry, keep []string) {
	var active []health.Condition
	for code, ids := range o {
		for _, id := range ids {
			active = append(active, health.Condition{Code: code, ID: id})
		}
	}
	names := make([]string, 0, len(keep))
	for _, name := range keep {
		names = append(names, envIDPrefix+strings.ToLower(name))
	}
	gauge := measure.NewLabeledGauge("condition",
		"1 while something stands open that a run could use beyond its own repository, by what it is; 0 otherwise.",
		measure.UnitNone, []string{"code", "id"})
	reg.MustRegister(gauge)
	for _, s := range conditionCodes().Series(active, map[string][]string{
		health.DataReachWide().Subject: {idAppKey, idDataDir, idStateRoot},
		"setting":                      names,
	}) {
		gauge.Set(float64(boolDigit(s.Active)), s.Code, s.ID)
	}
}

// checkDataDir warns when the folder above stateRoot belongs to another user,
// or a group, everybody or a run could write into it: each could then put a
// folder of its own in the place of drs's.
func checkDataDir(ctx context.Context, gate *fsGate, w worker, doors openDoors) {
	dir := filepath.Dir(stateRoot)
	open := false
	err := gate.do(ctx, func(ctx context.Context) error {
		fi, err := os.Stat(dir)
		if err != nil {
			return err
		}
		if owner, ownerErr := folderOwner(fi); ownerErr != nil || int(owner) != os.Geteuid() || fi.Mode().Perm()&0o022 != 0 {
			open = true
			return nil
		}
		open, err = workerCan(ctx, w, "write", dir)
		return err
	})
	switch {
	case err != nil:
		slog.Warn("data directory not checked", "path", dir, "error", err)
	case open:
		slog.Warn("data directory writable by others", "path", dir,
			"hint", "whoever can write there can replace drs's own folder; give "+dir+" to root alone (chown root:root, chmod 0711)")
		doors.add(health.DataReachWide().Name, idDataDir)
	}
}
