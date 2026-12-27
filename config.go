// Package main implements docker-renovate-scheduler.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cplieger/go/envx/v3"
	"github.com/cplieger/go/filesafe"
	"github.com/cplieger/go/health/v2"
	"github.com/cplieger/go/httpserver/v3"
	"github.com/cplieger/go/scheduler/v3"
	"github.com/cplieger/go/slogx"
)

const (
	defaultInterval   = 6 * time.Hour
	defaultRunTimeout = time.Hour
	// defaultRepoTimeout caps each Renovate of a pass, so one repository cannot
	// hold the rest of the pass until RUN_TIMEOUT.
	defaultRepoTimeout = 15 * time.Minute
	// maxAppRun keeps a run well inside the hour an installation token lasts.
	maxAppRun    = installationTokenLife - 10*time.Minute
	fsCallBudget = 10 * time.Second
	stampName    = "last-run"
	// completedStampName seeds the full scope's last-success series after a
	// restart.
	completedStampName = "last-complete"
	healthMarkerName   = "healthy"

	envAllowedHosts      = "ALLOWED_HOSTS"
	envMetricsListenAddr = "METRICS_LISTEN_ADDR"
	envRunInterval       = "RUN_INTERVAL"
	envRunKeepEnv        = "RUN_KEEP_ENV"
	envRunRepoTimeout    = "RUN_REPO_TIMEOUT"
	envRunTimeout        = "RUN_TIMEOUT"
)

// stateRoot holds what drs reads back after a restart: the stamps and the UID
// table, beside the lock file one daemon holds for its life. Whoever can write
// there can forge a stamp or a UID, so drs refuses a stateRoot that is not
// private to its own UID. A variable, as runtimeRoot is, so a test can point
// it at a temporary directory.
var stateRoot = "/data/drs"

// runtimeRoot holds what lives only while the daemon runs: the health marker
// and the trigger socket. Off the state volume, no fault there can block a
// health write or leave a healthy marker the daemon cannot remove; private to
// drs's UID, no other UID can plant the marker.
var runtimeRoot = "/run/drs"

// repoStateRoot holds one folder per repository UID, each that UID's own, on
// the volume beside stateRoot. A variable so a test can point it at a
// temporary directory.
var repoStateRoot = "/data/state"

// ensurePrivateDir is a seam so a test can stand in a filesystem that never
// answers.
var ensurePrivateDir = filesafe.EnsurePrivateDir

// errReachable is drs's refusal of a runtime root other users can reach,
// which filesafe reports and never refuses: it holds the trigger socket and
// the health marker, and a worker runs repository code as another UID.
var errReachable = errors.New("other users can reach this directory")

// refuseReach is errReachable with what the check found, or nil when the
// owner alone can reach the directory.
func refuseReach(reach *filesafe.Reach) error {
	if reach == nil {
		return nil
	}
	return fmt.Errorf("%w (%s)", errReachable, reach)
}

func setupLogger() {
	raw := envx.String(envx.K("LOG_LEVEL"))
	level, recognized := slogx.ParseLevel(raw, slog.LevelInfo)
	slogx.Setup(slogx.Options{Level: level})
	if !recognized {
		slog.Warn("unrecognized LOG_LEVEL, using default", "default", "info")
	}
}

// metricsListenAddr is METRICS_LISTEN_ADDR read as httpserver.ListenAddr reads it;
// empty opens no listener.
func metricsListenAddr() string {
	return httpserver.ListenAddr(envx.String(envx.K(envMetricsListenAddr)), "")
}

// allowedHosts gives one blank entry for an unset ALLOWED_HOSTS, which ListenOps
// skips, so only the container's own requests pass.
func allowedHosts() []string {
	return httpserver.SplitHostSetting(envx.String(envx.K(envAllowedHosts)))
}

// keepEnv is RUN_KEEP_ENV's comma list of variable names; runEnv decides
// which of them a run gets.
func keepEnv() []string {
	var names []string
	for name := range strings.SplitSeq(envx.String(envx.K(envRunKeepEnv)), ",") {
		if name = strings.TrimSpace(name); name != "" {
			names = append(names, name)
		}
	}
	return names
}

func completedStampPath() string { return filepath.Join(stateRoot, completedStampName) }

func stampPath() string { return filepath.Join(stateRoot, stampName) }

// socketPath is in a directory of its own, which ownersock creates at mode
// 0700, so only drs's own UID can connect: that limits trigger authority to it.
func socketPath() string { return filepath.Join(runtimeRoot, "trigger", "trigger.sock") }

func loadInterval() (interval time.Duration, scheduleEnabled bool) {
	// RunLoop's own floor, so the lease and startupDue use the interval it runs.
	floor, _ := scheduler.Scheduled(0).Every()
	s := scheduler.ParseInterval(os.Getenv(envRunInterval), defaultInterval,
		scheduler.WithName(envRunInterval), scheduler.WithBounds(floor, 0))
	return s.Interval, s.Mode == scheduler.ModeBuiltin
}

// loadTimeout is the positive duration key sets, def without one.
func loadTimeout(key envx.Key, def time.Duration) time.Duration {
	name := key.String()
	d, ok, err := envx.DurationStrict(key)
	switch {
	case err != nil:
		// The warning names the setting and the default it applied, never the
		// value: a miswired setting can hold a credential.
		slog.Warn("cannot parse "+name+", using default", "default", def)
		return def
	case !ok:
		return def
	case d <= 0:
		slog.Warn(name+" must be positive, using default", "value", d.String(), "default", def)
		return def
	}
	return d
}

// loadRepoTimeout is RUN_REPO_TIMEOUT. In App mode a run must end while its
// token is good, so a longer limit is cut to maxAppRun.
func loadRepoTimeout(app bool) time.Duration {
	d := loadTimeout(envx.K(envRunRepoTimeout), defaultRepoTimeout)
	if app && d > maxAppRun {
		slog.Warn("RUN_REPO_TIMEOUT is longer than a run's token lasts, using the longest", "value", d.String(), "longest", maxAppRun)
		return maxAppRun
	}
	return d
}

func logStateDirError(err error) {
	logDirError("state directory preflight failed", stateRoot, err,
		"mount a writable volume at "+filepath.Dir(stateRoot)+"; drs keeps its stamps in "+stateRoot+
			", a directory it owns with mode 0700")
}

func logRuntimeDirError(err error) {
	logDirError("runtime directory preflight failed", runtimeRoot, err,
		"mount a tmpfs at "+runtimeRoot+" with mode=0700, owned by the user drs runs as; "+
			"drs keeps its health marker and trigger socket there")
}

// prepareRuntimeRoot prepares runtimeRoot, refusing one others can reach.
func prepareRuntimeRoot(ctx context.Context, gate *fsGate) error {
	reach, err := gate.prepare(ctx, runtimeRoot)
	if err == nil {
		err = refuseReach(reach)
	}
	if err != nil {
		logRuntimeDirError(err)
	}
	return err
}

// prepareStateRoot prepares stateRoot. A grant the operator's setup adds is
// warned about, never refused or changed.
func prepareStateRoot(ctx context.Context, gate *fsGate, doors openDoors) error {
	reach, err := gate.prepare(ctx, stateRoot)
	if err != nil {
		logStateDirError(err)
		return err
	}
	if reach != nil {
		slog.Warn("state directory reachable by others", "path", stateRoot, "reach", reach.String(),
			"hint", "per-repository isolation does not hold for whoever the grant covers; make "+stateRoot+
				" mode 0700 with no access-control entries")
		doors.add(health.DataReachWide().Name, idStateRoot)
	}
	return nil
}

// logDirError logs why dir failed its preflight, with fix as the hint. A
// deadline means the filesystem never returned a verdict, so fix would not help.
func logDirError(msg, dir string, err error, fix string) {
	hint := fix
	if errors.Is(err, context.DeadlineExceeded) {
		hint = dir + " did not answer within " + fsCallBudget.String() +
			"; check that the filesystem behind it is mounted and responding"
	}
	slog.Error(msg, "path", dir, "error", err, "hint", hint)
}

// fsGate runs the filesystem calls drs must not wait on forever, one at a
// time, each bounded by fsCallBudget. A call can outlive its deadline, so the
// function do runs takes what it needs as values read before the call and
// hands back results only through variables its caller reads once do returns
// nil; state that outlives a call is touched only by functions do runs, which
// the slot orders.
type fsGate struct {
	// Held until a call returns, even past its deadline, so a call that never
	// returns makes the next one fail at its own deadline instead of piling up.
	slot chan struct{}
}

func newFSGate() *fsGate {
	return &fsGate{slot: make(chan struct{}, 1)}
}

// prepare makes dir a directory private to drs's UID, proves it writable and
// returns who else can still reach it, nil for drs alone; the caller logs or
// refuses that, so filesafe's own warning is discarded.
func (g *fsGate) prepare(ctx context.Context, dir string) (*filesafe.Reach, error) {
	ensure := ensurePrivateDir
	var reach *filesafe.Reach
	err := g.do(ctx, func(ctx context.Context) error {
		res, err := ensure(dir, filesafe.WithLogger(slog.New(slog.DiscardHandler)))
		if err != nil {
			return err
		}
		reach = res.Reach
		return probeDirWrite(ctx, dir)
	})
	if err != nil {
		return nil, err
	}
	return reach, nil
}

// verify proves stateRoot writable, so a stamp write after the run can land.
func (g *fsGate) verify(ctx context.Context) error {
	dir := stateRoot
	return g.do(ctx, func(ctx context.Context) error { return probeDirWrite(ctx, dir) })
}

// record writes ok to stamp.
func (g *fsGate) record(stamp *scheduler.Stamp, ok bool) error {
	return g.do(context.Background(), func(context.Context) error { return stamp.Record(ok) })
}

// do returns fn's error, or ctx's once fsCallBudget has passed or ctx is
// done, whether fn is still waiting for the slot or still running; fn never
// starts once ctx is done. A timeout leaves the outcome unknown: fn may still
// finish, and its write land, after do returns.
func (g *fsGate) do(ctx context.Context, fn func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, fsCallBudget)
	defer cancel()

	// A free slot is taken first, so only a held one makes do wait.
	select {
	case g.slot <- struct{}{}:
	default:
		select {
		case g.slot <- struct{}{}:
		case <-ctx.Done():
			return fmt.Errorf("stopped waiting for an earlier filesystem call to finish: %w", ctx.Err())
		}
	}
	if err := ctx.Err(); err != nil {
		<-g.slot
		return fmt.Errorf("filesystem call not started: %w", err)
	}

	done := make(chan error, 1)
	go func() {
		defer func() { <-g.slot }()
		if err := ctx.Err(); err != nil {
			done <- fmt.Errorf("filesystem call not started: %w", err)
			return
		}
		done <- fn(ctx)
	}()

	select {
	case <-ctx.Done():
		return fmt.Errorf("gave up on a filesystem call still running: %w", ctx.Err())
	case err := <-done:
		return err
	}
}

func probeDirWrite(ctx context.Context, dir string) error {
	res, err := filesafe.ProbeWritable(ctx, dir)
	if err != nil {
		return fmt.Errorf("%q write probe not attempted: %w", dir, err)
	}
	return probeResultError(dir, res)
}

func probeResultError(dir string, res filesafe.ProbeResult) error {
	if res.OK() {
		return nil
	}
	if res.Writable() {
		if res.Leaked {
			return fmt.Errorf("%q probe %q failed to %s and leaked its file: %w", dir, res.Name, res.Phase, res.Err)
		}
		slog.Warn("directory probe wrote and flushed but could not clean up",
			"path", dir, "stage", res.Phase, "name", res.Name,
			"leaked", res.Leaked, "error", res.Err)
		return nil
	}
	return fmt.Errorf("%q not writable, failed to %s: %w", dir, res.Phase, res.Err)
}
