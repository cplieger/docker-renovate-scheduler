// Package main implements docker-renovate-scheduler.
package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/cplieger/go/envx/v3"
	"github.com/cplieger/go/filesafe"
	"github.com/cplieger/go/httpserver/v3"
	"github.com/cplieger/go/scheduler/v3"
	"github.com/cplieger/go/slogx"
)

const (
	defaultInterval    = 6 * time.Hour
	defaultRunTimeout  = time.Hour
	baseDirProbeBudget = 10 * time.Second
	defaultBaseDir     = "/tmp/renovate"
	// The socket sits in a directory of its own that ownersock creates at mode
	// 0700, and only the container user can connect: that limits trigger
	// authority to it.
	socketPath = "/tmp/docker-renovate-scheduler/trigger.sock"
	stampName  = ".docker-renovate-scheduler-last-run"
	// completedStampName seeds the full scope's last-success series after a
	// restart.
	completedStampName = ".docker-renovate-scheduler-last-complete"
)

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
	return httpserver.ListenAddr(envx.String(envx.K("METRICS_LISTEN_ADDR")), "")
}

// allowedHosts gives one blank entry for an unset ALLOWED_HOSTS, which ListenOps
// skips, so only the container's own requests pass.
func allowedHosts() []string {
	return httpserver.SplitHostSetting(envx.String(envx.K("ALLOWED_HOSTS")))
}

func completedStampPath() string {
	return filepath.Join(baseDir(), completedStampName)
}

func baseDir() string {
	return cmp.Or(envx.String(envx.K("RENOVATE_BASE_DIR")), defaultBaseDir)
}

// stampPath derives from the daemon's boot-time base dir only; a per-run
// RENOVATE_BASE_DIR forwarded with a trigger never moves the stamp.
func stampPath() string {
	return filepath.Join(baseDir(), stampName)
}

func baseDirForEnv(env []string) string {
	if env == nil {
		return baseDir()
	}
	for _, kv := range slices.Backward(env) {
		key, value, ok := strings.Cut(kv, "=")
		if ok && key == "RENOVATE_BASE_DIR" {
			if value == "" {
				return defaultBaseDir
			}
			return value
		}
	}
	return defaultBaseDir
}

func loadInterval() (interval time.Duration, scheduleEnabled bool) {
	// RunLoop's own floor, so the lease and startupDue use the interval it runs.
	floor, _ := scheduler.Scheduled(0).Every()
	s := scheduler.ParseInterval(os.Getenv("RUN_INTERVAL"), defaultInterval,
		scheduler.WithName("RUN_INTERVAL"), scheduler.WithBounds(floor, 0))
	return s.Interval, s.Mode == scheduler.ModeBuiltin
}

func loadRunTimeout() time.Duration {
	d, ok, err := envx.DurationStrict(envx.K("RUN_TIMEOUT"))
	switch {
	case err != nil:
		// The warning names the setting and the default it applied, never the
		// value: a miswired RUN_TIMEOUT can hold a credential.
		slog.Warn("cannot parse RUN_TIMEOUT, using default", "default", defaultRunTimeout)
		return defaultRunTimeout
	case !ok:
		return defaultRunTimeout
	case d <= 0:
		slog.Warn("RUN_TIMEOUT must be positive, using default",
			"value", d.String(), "default", defaultRunTimeout)
		return defaultRunTimeout
	}
	return d
}

func logBaseDirError(dir string, err error) {
	// A deadline means the probe never returned a verdict, so the volume is
	// not the thing to change.
	hint := "mount a writable volume at RENOVATE_BASE_DIR (the image default is /data); a read_only container needs a /data volume or tmpfs"
	if errors.Is(err, context.DeadlineExceeded) {
		hint = "the base directory did not answer within " + baseDirProbeBudget.String() +
			"; check that the volume backing RENOVATE_BASE_DIR is mounted and responding"
	}
	slog.Error("base directory preflight failed", "path", dir, "error", err, "hint", hint)
}

type baseDirVerifier struct {
	// Keep the slot until an uninterruptible filesystem probe returns.
	slot chan struct{}
}

func newBaseDirVerifier() *baseDirVerifier {
	return &baseDirVerifier{slot: make(chan struct{}, 1)}
}

func (v *baseDirVerifier) verify(ctx context.Context) error {
	return v.verifyAt(ctx, baseDir())
}

func (v *baseDirVerifier) verifyAt(ctx context.Context, dir string) error {
	ctx, cancel := context.WithTimeout(ctx, baseDirProbeBudget)
	defer cancel()

	select {
	case v.slot <- struct{}{}:
	case <-ctx.Done():
		return fmt.Errorf("base dir verification timed out waiting for an earlier probe to finish: %w", ctx.Err())
	}

	done := make(chan error, 1)
	go func() {
		defer func() { <-v.slot }()
		done <- probeBaseDirWrite(ctx, dir)
	}()

	select {
	case <-ctx.Done():
		return fmt.Errorf("base dir verification timed out: %w", ctx.Err())
	case err := <-done:
		return err
	}
}

func probeBaseDirWrite(ctx context.Context, dir string) error {
	res, err := filesafe.ProbeWritable(ctx, dir, filesafe.WithMkdirMode(0o700))
	if err != nil {
		return fmt.Errorf("base dir %q write probe not attempted: %w", dir, err)
	}
	return baseDirProbeResultError(dir, res)
}

func baseDirProbeResultError(dir string, res filesafe.ProbeResult) error {
	if res.OK() {
		return nil
	}
	if res.Writable() {
		if res.Leaked {
			return fmt.Errorf("base dir %q probe %q failed to %s and leaked its file: %w", dir, res.Name, res.Phase, res.Err)
		}
		slog.Warn("base dir probe wrote and flushed but could not clean up",
			"path", dir, "stage", res.Phase, "name", res.Name,
			"leaked", res.Leaked, "error", res.Err)
		return nil
	}
	return fmt.Errorf("base dir %q not writable, failed to %s: %w", dir, res.Phase, res.Err)
}
