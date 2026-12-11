package main

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cplieger/go/apptest/alertrules"
)

const logqlRules = "alerts/logql.yaml"

var windowRe = regexp.MustCompile(`\[(\d+)(h|m)\]`)

func logqlRuleNamed(t *testing.T, name string) alertrules.Rule {
	t.Helper()
	for _, r := range alertrules.Load(t, logqlRules) {
		if r.Alert == name {
			return r
		}
	}
	t.Fatalf("%s has no %s rule", logqlRules, name)
	return alertrules.Rule{}
}

// ruleWindow returns the one range r reads.
func ruleWindow(t *testing.T, r alertrules.Rule) time.Duration {
	t.Helper()
	m := windowRe.FindAllStringSubmatch(r.Expr, -1)
	if len(m) != 1 {
		t.Fatalf("%s holds %d ranges in hours or minutes, want 1: %s", r.Alert, len(m), r.Expr)
	}
	n, _ := strconv.Atoi(m[0][1])
	unit := time.Hour
	if m[0][2] == "m" {
		unit = time.Minute
	}
	return time.Duration(n) * unit
}

// logqlLines runs every completed-run path and one daemon that stops on a
// refused setting, and returns every line they wrote through the production
// text handler.
func logqlLines(t *testing.T) []string {
	t.Helper()
	var out []string
	for i := range runPaths {
		if !runPaths[i].completed {
			continue
		}
		_, lines, _ := runLinesThrough(t, &runPaths[i])
		out = append(out, lines...)
	}
	read := logLines(t)
	t.Setenv(envAppID, "not-a-number")
	if err := runDaemon(t.Context(), testSocketPath(t), recordingRunner("true", nil)); err == nil {
		t.Fatal("runDaemon with an invalid GitHub App ID returned no error")
	}
	out = append(out, read()...)
	return slices.DeleteFunc(out, func(l string) bool { return l == "" })
}

// TestLogQLRules checks alerts/logql.yaml against the lines the daemon writes,
// and its alert names against alerts/promql.yaml's. Serial: swaps
// slog.Default.
func TestLogQLRules(t *testing.T) {
	alertrules.CheckLogQL(t, "alerts", alertrules.LogQL{
		Released:    map[string]string{"RenovateRunFailed": "", "RenovateNoRecentRun": "", "RenovateDaemonStopped": ""},
		Unpaired:    oneSided,
		Lines:       logqlLines(t),
		Alternative: true,
	})
}

// logqlOracles says which run finished records each rule over them keeps, per
// docs/monitoring.md: RenovateRunFailed reads every record, RenovateNoRecentRun
// counts only complete full runs.
var logqlOracles = map[string]func(rec map[string]string) bool{
	"RenovateRunFailed": func(map[string]string) bool { return true },
	"RenovateNoRecentRun": func(rec map[string]string) bool {
		return rec["scope"] == "full" && rec["result"] == resultComplete
	},
}

// TestLogQLRulesKeepTheRecordsTheyCount runs each rule over the run finished
// records the daemon writes on every completed-run path: it keeps exactly the
// records its oracle names. Serial: swaps slog.Default.
func TestLogQLRulesKeepTheRecordsTheyCount(t *testing.T) {
	lines := logqlLines(t)
	for name, oracle := range logqlOracles {
		t.Run(name, func(t *testing.T) {
			for _, line := range lines {
				rec := parseLogfmt(t, line)
				if rec["msg"] != runFinishedMsg {
					continue
				}
				if got, want := alertrules.Matches(t, logqlRules, name, line), oracle(rec); got != want {
					t.Errorf("keeps the %s %s record = %v, want %v: %s", rec["scope"], rec["result"], got, want, line)
				}
			}
		})
	}
}

// TestLogQLRulesSelectOneOfTheTwoRecords binds every rule to one message the
// daemon writes: the run finished record for a rule with an oracle, the daemon
// stopped line for the rest. It selects a line of that message and no line of
// another. Serial: swaps slog.Default.
func TestLogQLRulesSelectOneOfTheTwoRecords(t *testing.T) {
	lines := logqlLines(t)
	for _, r := range alertrules.Load(t, logqlRules) {
		t.Run(r.Alert, func(t *testing.T) {
			want := daemonStoppedMsg
			if _, ok := logqlOracles[r.Alert]; ok {
				want = runFinishedMsg
			}
			selected := false
			for _, line := range lines {
				if !alertrules.Matches(t, logqlRules, r.Alert, line) {
					continue
				}
				selected = true
				if msg := parseLogfmt(t, line)["msg"]; msg != want {
					t.Errorf("selects a %q line, want only %q lines: %s", msg, want, line)
				}
			}
			if !selected {
				t.Errorf("selects no %q line", want)
			}
		})
	}
}

type timedRecord struct {
	fields map[string]string
	at     time.Duration
}

// lastOK evaluates RenovateRunFailed's range aggregation at `at`: the ok of
// the latest record of each scope inside the window, keyed by scope.
func lastOK(t *testing.T, window time.Duration, records []timedRecord, at time.Duration) map[string]float64 {
	t.Helper()
	last := map[string]float64{}
	for _, rec := range records {
		if rec.at > at || at-rec.at >= window {
			continue
		}
		v, err := strconv.ParseFloat(rec.fields["ok"], 64)
		if err != nil {
			t.Fatalf("ok = %q: %v", rec.fields["ok"], err)
		}
		last[rec.fields["scope"]] = v
	}
	return last
}

func recordWith(scope, result, ok string) map[string]string {
	return map[string]string{"msg": runFinishedMsg, "scope": scope, "result": result, "ok": ok}
}

// TestLogQLRunFailedHoldsUntilTheNextGoodRunOfItsScope is the state rule's
// fixture: a failed run fires it for its scope, a good run of the other scope
// leaves it firing, and the next good run of the same scope resolves it.
func TestLogQLRunFailedHoldsUntilTheNextGoodRunOfItsScope(t *testing.T) {
	r := logqlRuleNamed(t, "RenovateRunFailed")
	expr := strings.TrimSpace(r.Expr)
	if !strings.HasPrefix(expr, "last_over_time(") || !strings.Contains(expr, "| unwrap ok [") ||
		!strings.HasSuffix(expr, ") by (container, scope) == 0") {
		t.Fatalf("%s is not last_over_time of ok by container and scope, firing on 0: %s", r.Alert, expr)
	}
	window := ruleWindow(t, r)
	firing := func(last map[string]float64, scope string) bool {
		v, ok := last[scope]
		return ok && v == 0
	}
	failed := recordWith("full", resultFailed, "0")
	recs := []timedRecord{{fields: failed}}
	if !firing(lastOK(t, window, recs, time.Hour), "full") {
		t.Error("does not fire one hour after a failed full run")
	}
	recs = append(recs, timedRecord{fields: recordWith("scoped", resultComplete, "1"), at: time.Hour})
	if !firing(lastOK(t, window, recs, 2*time.Hour), "full") {
		t.Error("a good scoped run resolved a failed full run")
	}
	recs = append(recs, timedRecord{fields: recordWith("full", resultRepositoryError, "1"), at: 2 * time.Hour})
	if firing(lastOK(t, window, recs, 3*time.Hour), "full") {
		t.Error("still fires after a tolerated full run, which the run client reports as ok")
	}
	recs = append(recs, timedRecord{fields: recordWith("full", resultComplete, "1"), at: 3 * time.Hour})
	if firing(lastOK(t, window, recs, 4*time.Hour), "full") {
		t.Error("still fires after a good full run followed inside the window")
	}
}

// TestLogQLNoRecentRunIsAnAbsenceRule pins the heartbeat's aggregation: it
// fires on silence, so a stopped schedule or lost logs raise it too.
func TestLogQLNoRecentRunIsAnAbsenceRule(t *testing.T) {
	r := logqlRuleNamed(t, "RenovateNoRecentRun")
	if !strings.HasPrefix(r.Expr, "absent_over_time(") {
		t.Errorf("%s is not an absent_over_time rule: %s", r.Alert, r.Expr)
	}
}

// TestLogQLWindowsAreTwiceTheDefaultRunCycle keeps the state rule's range equal
// to the heartbeat's, so a failed run is still the latest record when the
// heartbeat takes over, at twice the sum of RUN_INTERVAL and RUN_TIMEOUT.
func TestLogQLWindowsAreTwiceTheDefaultRunCycle(t *testing.T) {
	want := 2 * (defaultInterval + defaultRunTimeout)
	for _, name := range []string{"RenovateRunFailed", "RenovateNoRecentRun"} {
		if got := ruleWindow(t, logqlRuleNamed(t, name)); got != want {
			t.Errorf("%s ranges over %s, want %s", name, got, want)
		}
	}
}
