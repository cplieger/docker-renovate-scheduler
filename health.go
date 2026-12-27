package main

import (
	"net/http"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/cplieger/go/envx/v3"
	"github.com/cplieger/go/health/v2"
)

// healthMarkerPath is the file the daemon mirrors its verdict to; Docker's
// HEALTHCHECK re-invokes the binary with the `health` subcommand, which reads it.
func healthMarkerPath() string { return filepath.Join(runtimeRoot, healthMarkerName) }

// probeLease is the lease the health subcommand arms: the daemon's runLease
// for the settings the environment holds.
func probeLease() time.Duration {
	interval, scheduleEnabled := loadInterval()
	return runLease(interval, scheduleEnabled, loadTimeout(envx.K(envRunTimeout), defaultRunTimeout))
}

// runLease is how old a healthy verdict may grow before the schedule counts as
// stuck: two intervals plus one job's budget, RUN_TIMEOUT, which also bounds an
// App pass's token requests and their waits. External mode arms none (0).
func runLease(interval time.Duration, scheduleEnabled bool, runTimeout time.Duration) time.Duration {
	if !scheduleEnabled {
		return 0
	}
	return health.Lease{Interval: interval, Cycles: 2, Timeout: runTimeout, Attempts: 1}.Duration()
}

// runGap is how long after a complete full run the next one is due: two runs
// of the schedule, each an interval after the run before it ended and
// RUN_TIMEOUT long at most, so one failed run between two good ones is no
// stall. External mode has none (0).
func runGap(interval time.Duration, scheduleEnabled bool, runTimeout time.Duration) time.Duration {
	if !scheduleEnabled {
		return 0
	}
	return health.Lease{Interval: interval + runTimeout, Cycles: 2, Attempts: 1}.Duration()
}

// Reasons /healthz lists. Fixed sentences, because the route answers with no login.
const (
	reasonRunFailed = "the last run failed, no run has finished since a start with a run due, or the container is stopping"
	reasonStuck     = "no run has finished within two run intervals plus one run's time budget, so the schedule may be stuck"
)

// newHealthz serves st's verdict as one check per fault, so each names itself.
func newHealthz(st *health.Status, lease time.Duration) http.Handler {
	return health.CheckHandler(
		health.Check{Signal: st, Reason: reasonRunFailed},
		health.Check{Signal: st.Fresh(lease), Reason: reasonStuck},
	)
}

// reasonStopping is the reason /readyz lists. The ops listener opens only
// after ready is set, so the one not-ready state it can report is a shutdown.
const reasonStopping = "the container is shutting down"

// newReadyz serves /readyz from ready alone. It never reads GitHub, so an
// outage there cannot take the container out of service.
func newReadyz(ready *atomic.Bool) http.Handler {
	return health.CheckHandler(health.Check{Signal: health.SignalFunc(ready.Load), Reason: reasonStopping})
}
