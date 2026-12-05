package metrics

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/matthew-jones-uk/duller/internal/updater"
)

func TestRecord(t *testing.T) {
	m := New()
	start := time.Unix(1_800_000_000, 0)
	m.Record(updater.Report{
		Started:  start,
		Duration: 2 * time.Second,
		Results: []updater.Result{
			{Container: "db", Image: "postgres:16", State: updater.Updated, Target: "postgres:16", ImageCreated: time.Now().Add(-time.Hour)},
			{Container: "web", Image: "app:1", State: updater.RolledBack, Target: "app:1.1"},
			{Container: "api", Image: "api:2", State: updater.Deferred},
		},
	})

	if v := testutil.ToFloat64(m.state.WithLabelValues("db", "postgres:16", "up_to_date")); v != 1 {
		t.Errorf("db up_to_date = %v", v)
	}
	if v := testutil.ToFloat64(m.state.WithLabelValues("web", "app:1", "failed")); v != 1 {
		t.Errorf("web failed = %v", v)
	}
	if v := testutil.ToFloat64(m.state.WithLabelValues("api", "api:2", "up_to_date")); v != 0 {
		t.Errorf("api up_to_date = %v", v)
	}
	if v := testutil.ToFloat64(m.updates.WithLabelValues("db", "updated")); v != 1 {
		t.Errorf("db updated count = %v", v)
	}
	if v := testutil.ToFloat64(m.updates.WithLabelValues("web", "rolled_back")); v != 1 {
		t.Errorf("web rolled_back count = %v", v)
	}
	if v := testutil.ToFloat64(m.lastRunSuccess); v != 0 {
		t.Errorf("last run success = %v, want 0 after a rollback", v)
	}
	if v := testutil.ToFloat64(m.lastRun); v != float64(start.Unix()) {
		t.Errorf("last run timestamp = %v", v)
	}
	if v := testutil.ToFloat64(m.lastRunEnd); v != float64(start.Unix()+2) {
		t.Errorf("last run completed = %v, want start + 2s", v)
	}
	if age := testutil.ToFloat64(m.imageAge.WithLabelValues("db", "postgres:16")); age < 3500 || age > 3700 {
		t.Errorf("db image age = %v", age)
	}

	// A later run without "web" drops its series; a failed listing keeps the last values.
	m.Record(updater.Report{Started: start, Results: []updater.Result{{Container: "db", Image: "postgres:16", State: updater.UpToDate}}})
	if n := testutil.CollectAndCount(m.state); n != len(containerStates) {
		t.Errorf("state series = %d, want %d (db only)", n, len(containerStates))
	}
	m.Record(updater.Report{Started: start, Err: errors.New("list containers: boom")})
	if n := testutil.CollectAndCount(m.state); n != len(containerStates) {
		t.Errorf("state series after failed run = %d, want previous values kept", n)
	}

	path := filepath.Join(t.TempDir(), "duller.prom")
	if err := m.WriteFile(path); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `duller_container_state{container="db",image="postgres:16",state="up_to_date"} 1`) {
		t.Errorf("metrics file missing db state:\n%s", b)
	}
}

func TestNextRun(t *testing.T) {
	m := New()
	path := filepath.Join(t.TempDir(), "duller.prom")
	if err := m.WriteFile(path); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); strings.Contains(string(b), "duller_next_run_timestamp_seconds") {
		t.Error("next run metric should not appear before SetNextRun (single-run mode)")
	}

	next := time.Unix(1_800_021_600, 0)
	m.SetNextRun(next)
	m.SetNextRun(next) // registering twice is fine
	if v := testutil.ToFloat64(m.nextRun); v != float64(next.Unix()) {
		t.Errorf("next run = %v", v)
	}
	if err := m.WriteFile(path); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); !strings.Contains(string(b), "duller_next_run_timestamp_seconds 1.8000216e+09") {
		t.Errorf("metrics file missing next run:\n%s", b)
	}
}
