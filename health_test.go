package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/cplieger/go/health/v2"
)

// healthSubcommand runs the health subcommand over the test's roots in a
// process of its own and returns its exit code.
func healthSubcommand(t *testing.T) int {
	t.Helper()
	cmd := exec.Command(os.Args[0], "health")
	cmd.Env = append(os.Environ(), "DRS_TEST_MAIN=1", "DRS_TEST_STATE_ROOT="+stateRoot,
		"DRS_TEST_RUNTIME_ROOT="+runtimeRoot, "RUN_INTERVAL=off")
	_ = cmd.Run()
	return cmd.ProcessState.ExitCode()
}

// TestHealthSubcommand_FailsClosed pins that the health subcommand reads the
// marker only from a runtime directory private to its own UID (in one another
// UID could write, a planted marker would read as healthy), and reports
// unhealthy without the marker or the directory. A fresh marker in a private
// directory is the positive control.
func TestHealthSubcommand_FailsClosed(t *testing.T) {
	useRoots(t)
	health.NewStatus(health.WithMarker(healthMarkerPath())).Set(true)
	if got := healthSubcommand(t); got != 0 {
		t.Errorf("health subcommand with a fresh marker exited %d, want 0", got)
	}
	if err := os.Chmod(runtimeRoot, 0o770); err != nil {
		t.Fatal(err)
	}
	if got := healthSubcommand(t); got != 1 {
		t.Errorf("health subcommand with the runtime dir at 0770 exited %d, want 1", got)
	}
	if err := os.Chmod(runtimeRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(healthMarkerPath()); err != nil {
		t.Fatal(err)
	}
	if got := healthSubcommand(t); got != 1 {
		t.Errorf("health subcommand with no marker exited %d, want 1", got)
	}
	runtimeRoot = filepath.Join(t.TempDir(), "missing")
	if got := healthSubcommand(t); got != 1 {
		t.Errorf("health subcommand with no runtime dir exited %d, want 1", got)
	}
}

// TestProbeLease pins the freshness deadline the health subcommand arms: two
// run intervals plus one RUN_TIMEOUT in both modes, and none in external
// mode. Serial: it sets the environment.
func TestProbeLease(t *testing.T) {
	for _, tc := range []struct {
		name, interval, timeout string
		app                     bool
		want                    time.Duration
	}{
		{name: "built-in defaults", want: 2*6*time.Hour + time.Hour},
		{name: "two intervals and one run timeout", interval: "1m", timeout: "10s", want: 2*time.Minute + 10*time.Second},
		{name: "GitHub App mode adds nothing", interval: "1h", timeout: "30m", app: true, want: 2*time.Hour + 30*time.Minute},
		{name: "external mode arms none", interval: "off"},
		{name: "external mode in GitHub App mode arms none", interval: "off", app: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearAppEnv(t)
			t.Setenv("RUN_INTERVAL", tc.interval)
			t.Setenv("RUN_TIMEOUT", tc.timeout)
			if tc.app {
				t.Setenv(envAppID, strconv.Itoa(testAppID))
				t.Setenv(envAppKeyFile, writeKeyFile(t, false))
			}
			if got := probeLease(); got != tc.want {
				t.Errorf("probeLease(RUN_INTERVAL=%q, RUN_TIMEOUT=%q, app=%v) = %v, want %v", tc.interval, tc.timeout, tc.app, got, tc.want)
			}
		})
	}
}

// TestProbeLeaseStaysArmedAtTheDurationLimit: RUN_INTERVAL and RUN_TIMEOUT
// have no ceiling, so their sum can pass int64. A wrapped negative lease reads
// as none and would disarm the stuck-schedule check, so it saturates instead.
// Serial: it sets the environment.
func TestProbeLeaseStaysArmedAtTheDurationLimit(t *testing.T) {
	for _, tc := range []struct {
		name, interval, timeout string
		app                     bool
		atLeast                 time.Duration
	}{
		{name: "an interval whose double passes int64", interval: "1500000h", timeout: "1s", atLeast: 1500000 * time.Hour},
		{name: "a timeout near int64 in GitHub App mode", interval: "1h", timeout: "2562047h47m", app: true, atLeast: 2562047*time.Hour + 47*time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearAppEnv(t)
			t.Setenv("RUN_INTERVAL", tc.interval)
			t.Setenv("RUN_TIMEOUT", tc.timeout)
			if tc.app {
				t.Setenv(envAppID, strconv.Itoa(testAppID))
				t.Setenv(envAppKeyFile, writeKeyFile(t, false))
			}
			if got := probeLease(); got < tc.atLeast {
				t.Errorf("probeLease() = %v, want at least %v", got, tc.atLeast)
			}
		})
	}
}
