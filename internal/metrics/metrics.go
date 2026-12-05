// Package metrics exposes the outcome of runs as Prometheus metrics, served
// over HTTP (with --interval) or written to a node_exporter textfile.
package metrics

import (
	"context"
	"errors"
	"net"
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/matthew-jones-uk/duller/internal/updater"
)

// containerStates are the values of duller_container_state's state label.
// An update leaves a container up to date; a rollback counts as failed.
var containerStates = []updater.State{updater.UpToDate, updater.Deferred, updater.UpdateAvailable, updater.Skipped, updater.Failed}

// Metrics holds duller's metrics in their own registry.
type Metrics struct {
	reg *prometheus.Registry

	state          *prometheus.GaugeVec
	imageAge       *prometheus.GaugeVec
	updates        *prometheus.CounterVec
	lastRun        prometheus.Gauge
	lastRunSuccess prometheus.Gauge
	lastRunSeconds prometheus.Gauge
	lastRunEnd     prometheus.Gauge
	nextRun        prometheus.Gauge
}

// New creates the metrics.
func New() *Metrics {
	m := &Metrics{
		reg: prometheus.NewRegistry(),
		state: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "duller_container_state",
			Help: "1 for the container's state after the last run (up_to_date, deferred, update_available, skipped, failed), 0 otherwise.",
		}, []string{"container", "image", "state"}),
		imageAge: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "duller_container_image_age_seconds",
			Help: "Age of the image the container runs after the last run, from its build time.",
		}, []string{"container", "image"}),
		updates: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "duller_updates_total",
			Help: "Update attempts by result (updated, failed, rolled_back). Counts since the process started.",
		}, []string{"container", "result"}),
		lastRun: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "duller_last_run_timestamp_seconds",
			Help: "When the last run started.",
		}),
		lastRunSuccess: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "duller_last_run_success",
			Help: "1 if the last run completed with no failures, 0 otherwise.",
		}),
		lastRunSeconds: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "duller_last_run_duration_seconds",
			Help: "How long the last run took.",
		}),
		lastRunEnd: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "duller_last_run_completed_timestamp_seconds",
			Help: "When the last run finished.",
		}),
		nextRun: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "duller_next_run_timestamp_seconds",
			Help: "When the next run is due (--interval mode only).",
		}),
	}
	m.reg.MustRegister(m.state, m.imageAge, m.updates, m.lastRun, m.lastRunSuccess, m.lastRunSeconds, m.lastRunEnd)
	return m
}

// Record replaces the per-container metrics with the report's results.
// Containers no longer managed disappear from the metrics.
func (m *Metrics) Record(rep updater.Report) {
	m.lastRun.Set(float64(rep.Started.Unix()))
	m.lastRunSeconds.Set(rep.Duration.Seconds())
	m.lastRunEnd.Set(float64(rep.Started.Add(rep.Duration).Unix()))
	if rep.OK() {
		m.lastRunSuccess.Set(1)
	} else {
		m.lastRunSuccess.Set(0)
	}
	// A run that could not list containers says nothing about them; keep
	// the previous values.
	if rep.Err != nil && len(rep.Results) == 0 {
		return
	}

	m.state.Reset()
	m.imageAge.Reset()
	for _, r := range rep.Results {
		current := r.State
		switch r.State {
		case updater.Updated:
			current = updater.UpToDate
		case updater.RolledBack:
			current = updater.Failed
		}
		for _, s := range containerStates {
			v := 0.0
			if s == current {
				v = 1
			}
			m.state.WithLabelValues(r.Container, r.Image, string(s)).Set(v)
		}
		if !r.ImageCreated.IsZero() {
			m.imageAge.WithLabelValues(r.Container, r.Image).Set(time.Since(r.ImageCreated).Seconds())
		}
		switch r.State {
		case updater.Updated, updater.RolledBack:
			m.updates.WithLabelValues(r.Container, string(r.State)).Inc()
		case updater.Failed:
			if r.Target != "" { // the check found an update; applying it failed
				m.updates.WithLabelValues(r.Container, string(updater.Failed)).Inc()
			}
		}
	}
}

// SetNextRun records when the next run is due and registers the metric on
// first use, so it only appears in --interval mode.
func (m *Metrics) SetNextRun(t time.Time) {
	if err := m.reg.Register(m.nextRun); err != nil {
		var already prometheus.AlreadyRegisteredError
		if !errors.As(err, &already) {
			panic(err)
		}
	}
	m.nextRun.Set(float64(t.Unix()))
}

// WriteFile writes the metrics in text format to path, atomically, for the
// node_exporter textfile collector.
func (m *Metrics) WriteFile(path string) error {
	return prometheus.WriteToTextfile(path, m.reg)
}

// Serve serves /metrics on ln until ctx is cancelled.
func (m *Metrics) Serve(ctx context.Context, ln net.Listener) error {
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.HandlerFor(m.reg, promhttp.HandlerOpts{}))
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()
	if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
