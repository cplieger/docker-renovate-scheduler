package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cplieger/go/apptest/alertrules"
	"github.com/cplieger/go/measure/v3"
	"github.com/cplieger/go/scheduler/v3"
)

var ageSecondsRe = regexp.MustCompile(`time\(\)\s*-[^>]*>\s*(\d+)`)

// ruleExprs maps each alert of a shipped rule file to its expression.
func ruleExprs(t *testing.T, path string) map[string]string {
	t.Helper()
	rules := make(map[string]string)
	for _, r := range alertrules.Load(t, path) {
		rules[r.Alert] = r.Expr
	}
	return rules
}

// TestPromQLRules checks alerts/promql.yaml against the registry runDaemon
// serves, which has no condition family.
func TestPromQLRules(t *testing.T) {
	alertrules.CheckPromQL(t, "alerts", alertrules.PromQL{
		Build: func(t testing.TB, _ alertrules.ConditionRead) *measure.Registry {
			reg, _ := newMetricsRegistry("built-in", "token", scheduler.NewStamp(filepath.Join(t.TempDir(), "completed")), time.Hour)
			return reg
		},
		Released: map[string]string{"RenovateDown": "", "RenovateRunFailed": "", "RenovateNoRecentRun": ""},
	})
}

// oneSided names the alerts that exist in one rule file only, with the alert
// that covers the same problem in the other file.
var oneSided = map[string]string{
	"RenovateDaemonStopped": "RenovateDown",
	"RenovateDown":          "RenovateDaemonStopped",
}

// TestHeadersNameTheOneSidedAlerts keeps each one-sided alert and its cover in
// both file headers, where a user deciding which file to load reads them.
func TestHeadersNameTheOneSidedAlerts(t *testing.T) {
	for _, path := range []string{"alerts/promql.yaml", "alerts/logql.yaml"} {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		header, _, _ := strings.Cut(string(raw), "groups:")
		for alert, cover := range oneSided {
			if !strings.Contains(header, alert) || !strings.Contains(header, cover) {
				t.Errorf("%s header does not name %s and its cover %s", path, alert, cover)
			}
		}
	}
}

// TestPromQLNoRecentRunWindowIsTwiceTheDefaultRunCycle keeps every age the
// metric rule compares at the log rule's window: twice the sum of
// RUN_INTERVAL and RUN_TIMEOUT.
func TestPromQLNoRecentRunWindowIsTwiceTheDefaultRunCycle(t *testing.T) {
	want := 2 * (defaultInterval + defaultRunTimeout)
	expr, ok := ruleExprs(t, "alerts/promql.yaml")["RenovateNoRecentRun"]
	if !ok {
		t.Fatal("alerts/promql.yaml has no RenovateNoRecentRun rule")
	}
	matches := ageSecondsRe.FindAllStringSubmatch(expr, -1)
	if len(matches) == 0 {
		t.Fatalf("RenovateNoRecentRun compares no age in seconds: %s", expr)
	}
	for _, m := range matches {
		seconds, _ := strconv.Atoi(m[1])
		if got := time.Duration(seconds) * time.Second; got != want {
			t.Errorf("RenovateNoRecentRun waits %s, want %s", got, want)
		}
	}
}
