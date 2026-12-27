package main

import (
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/cplieger/go/health/v2"
	"github.com/cplieger/go/slogx/capture"
)

func TestConditionCodes_AreWhole(t *testing.T) {
	if err := conditionCodes().Validate(); err != nil {
		t.Error(err)
	}
}

// TestOpenDoors_NameOnlyTokensRunsGet: of the variables drs's environment
// holds, only a listed one with a GitHub token is a door; RENOVATE_TOKEN,
// which App mode replaces, and a Redis login are none.
func TestOpenDoors_NameOnlyTokensRunsGet(t *testing.T) {
	doors := openDoors{}
	doors.tokensInRuns([]envFlag{
		{name: envRenovateToken, holds: heldRunToken},
		{name: "GITHUB_COM_TOKEN", holds: heldGitHubToken},
		{name: "CACHE_LOGIN", holds: "something else"},
	})
	doors.tokensInRuns([]envFlag{{name: "GITHUB_COM_TOKEN", holds: heldGitHubToken}})
	if got := doors[codeTokenInRun]; len(doors) != 1 || len(got) != 1 || got[0] != "env:github_com_token" {
		t.Errorf("open doors = %v, want env:github_com_token once", doors)
	}
}

// TestCheckDataDir_WarnsWhereARunCouldWrite: the folder above drs's own is a
// door when its group, everybody or a run can write into it. As another user
// than root the run is not asked, so only the mode speaks.
func TestCheckDataDir_WarnsWhereARunCouldWrite(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode os.FileMode
		open bool
	}{
		{name: "as the image makes it", mode: 0o711},
		{name: "readable", mode: 0o755},
		{name: "writable by its group", mode: 0o775, open: true},
		{name: "writable by everybody", mode: 0o777, open: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(workerRoot(t), "data")
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(dir, tc.mode); err != nil {
				t.Fatal(err)
			}
			old := stateRoot
			t.Cleanup(func() { stateRoot = old })
			stateRoot = filepath.Join(dir, "drs")
			rec, doors := capture.Default(t), openDoors{}
			uid, gid := testWorker(t)
			checkDataDir(t.Context(), newFSGate(), worker{uid, gid}, doors)
			if n := rec.CountLevel(slog.LevelWarn, "data directory writable by others"); (n == 1) != tc.open {
				t.Errorf("warnings = %d, want one: %t; captured: %v", n, tc.open, rec.Messages())
			}
			if got := len(doors[health.DataReachWide().Name]); (got == 1) != tc.open {
				t.Errorf("open doors = %v, want the data folder: %t", doors, tc.open)
			}
		})
	}
}
