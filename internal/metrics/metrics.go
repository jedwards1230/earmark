// Package metrics exposes a narrow Prometheus surface for earmark (CONTRACT
// §2.16). It is deliberately gauges/counters only — NO per-job series (high-
// cardinality per-job history belongs in Postgres/Grafana, not Prometheus).
//
// The metric NAMES here are load-bearing: downstream deployment alert rules
// and dashboards depend on them verbatim. Do not rename without updating
// CONTRACT §2.16 and those consumers.
//
// Design:
//   - Gauges that reflect current state (queue depth, backlog, coverage, ETA,
//     runner liveness/availability) are produced by a custom prometheus.Collector
//     (statsCollector) that reads QueueStats + the ETA model AT SCRAPE TIME, so
//     they never go stale and need no refresh goroutine.
//   - Counters (jobs failed) and the stage-duration histogram are registered and
//     incremented at the pipeline event-emit sites.
package metrics

import (
	"context"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	dto "github.com/prometheus/client_model/go"

	"github.com/jedwards1230/earmark/internal/db"
	"github.com/jedwards1230/earmark/internal/predict"
)

// StatsSource is the read seam the scrape-time collector needs. *db.DB satisfies
// it. Kept minimal + an interface so the collector is unit-testable with a fake.
type StatsSource interface {
	GetServiceStatus(ctx context.Context) (*db.QueueStats, error)
	GetPredictInputs(ctx context.Context) (predict.Inputs, error)
}

// Registry bundles the earmark metrics: a dedicated prometheus.Registry (so the
// surface is explicit and test-isolated), the event-driven counters/histogram,
// and the scrape-time collector. Build it with New, mount Handler() on /metrics,
// and call the Record* methods from the event-emit sites.
type Registry struct {
	reg *prometheus.Registry

	// extra holds additional gatherers served on the same /metrics — the
	// OpenTelemetry Prometheus exporter's registry (internal/telemetry), so
	// OTel instruments and these client_golang metrics share one endpoint.
	mu    sync.RWMutex
	extra []prometheus.Gatherer

	jobsFailedTotal    prometheus.Counter
	jobsCompletedTotal prometheus.Counter
	stageDuration      *prometheus.HistogramVec
	asrAPIRequests     *prometheus.CounterVec
}

// New builds the earmark metric registry backed by src for the scrape-time
// gauges. scrapeTimeout bounds each scrape's DB read (0 → 2s default).
func New(src StatsSource, scrapeTimeout time.Duration) *Registry {
	if scrapeTimeout <= 0 {
		scrapeTimeout = 2 * time.Second
	}
	reg := prometheus.NewRegistry()

	r := &Registry{
		reg: reg,
		jobsFailedTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "earmark_jobs_failed_total",
			Help: "Total transcription jobs observed failing (Go-side: stale-claim attempt-cap failures).",
		}),
		jobsCompletedTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "earmark_jobs_completed_total",
			Help: "Total embed-stage completions observed by the Go worker (best-effort; the runner owns the job 'done' transition, so this counts Go-observable embed finishes, not the runner's mark-done).",
		}),
		stageDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "earmark_stage_duration_seconds",
			Help: "Per-stage processing duration in seconds, observed at the Go-emitted finish events (labels: stage).",
			// Buckets span sub-second embeds to multi-hour transcribes.
			Buckets: []float64{0.5, 1, 2, 5, 10, 30, 60, 120, 300, 600, 1800, 3600, 7200},
		}, []string{"stage"}),
		asrAPIRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "earmark_asr_api_requests_total",
			Help: "ASR runner API requests (/api/v1/asr/*) by route pattern and HTTP status code, auth failures included.",
		}, []string{"route", "code"}),
	}

	reg.MustRegister(r.jobsFailedTotal, r.jobsCompletedTotal, r.stageDuration, r.asrAPIRequests)
	reg.MustRegister(newStatsCollector(src, scrapeTimeout))
	// Standard Go runtime + process collectors for baseline observability.
	reg.MustRegister(collectors.NewGoCollector())
	reg.MustRegister(collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))

	return r
}

// Handler returns the /metrics HTTP handler for this registry and every
// gatherer added with AddGatherer (looked up on each scrape, so the order of
// Handler and AddGatherer calls does not matter).
func (r *Registry) Handler() http.Handler {
	return promhttp.HandlerFor(gathererFunc(r.gather), promhttp.HandlerOpts{})
}

// Gatherer is this registry's own client_golang metrics (without any added
// gatherers) — what internal/telemetry bridges into the OTLP push.
func (r *Registry) Gatherer() prometheus.Gatherer { return r.reg }

// AddGatherer serves g's metrics on /metrics alongside this registry's. A nil
// g is ignored. Metric family names must not collide with this registry's.
func (r *Registry) AddGatherer(g prometheus.Gatherer) {
	if r == nil || g == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.extra = append(r.extra, g)
}

func (r *Registry) gather() ([]*dto.MetricFamily, error) {
	r.mu.RLock()
	gs := append(prometheus.Gatherers{r.reg}, r.extra...)
	r.mu.RUnlock()
	return gs.Gather()
}

// gathererFunc adapts a function to prometheus.Gatherer.
type gathererFunc func() ([]*dto.MetricFamily, error)

func (f gathererFunc) Gather() ([]*dto.MetricFamily, error) { return f() }

// RecordStageFinish observes a stage's duration (on a Go-emitted finish event)
// and bumps the completed counter for embed finishes. Safe to call on a nil
// Registry (no-op) so emit sites needn't nil-check.
func (r *Registry) RecordStageFinish(stage string, d time.Duration) {
	if r == nil {
		return
	}
	r.stageDuration.WithLabelValues(stage).Observe(d.Seconds())
	if stage == db.StageEmbed {
		r.jobsCompletedTotal.Inc()
	}
}

// RecordJobFailed increments the failed-jobs counter (Go-observable failures).
// Safe on a nil Registry.
func (r *Registry) RecordJobFailed() {
	if r == nil {
		return
	}
	r.jobsFailedTotal.Inc()
}

// RecordASRAPIRequest counts one ASR runner API request. route is the
// registered pattern (e.g. "/api/v1/asr/jobs/{id}/complete"), never the raw
// path, so the label set stays bounded. Safe on a nil Registry.
func (r *Registry) RecordASRAPIRequest(route string, code int) {
	if r == nil {
		return
	}
	r.asrAPIRequests.WithLabelValues(route, strconv.Itoa(code)).Inc()
}
