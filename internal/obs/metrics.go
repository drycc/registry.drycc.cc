package obs

import (
	"context"
	"net/http"
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// RouteInfo carries the matched rule and selected backend of one request back
// to the metrics recorder. Handlers mutate it; ServeHTTP reads it.
type RouteInfo struct {
	Rule    string
	Backend string
}

type routeKey struct{}

// WithRouteInfo attaches a mutable route record to the context.
func WithRouteInfo(ctx context.Context) (context.Context, *RouteInfo) {
	info := &RouteInfo{}
	return context.WithValue(ctx, routeKey{}, info), info
}

// RouteInfoFrom reads the route record stored on a context.
func RouteInfoFrom(ctx context.Context) (*RouteInfo, bool) {
	info, ok := ctx.Value(routeKey{}).(*RouteInfo)
	return info, ok
}

// Metrics holds the collectors described in the design specification,
// section 12. One instance owns its registry so tests do not share state.
type Metrics struct {
	Requests      *prometheus.CounterVec
	Probes        *prometheus.CounterVec
	ProbeDuration *prometheus.HistogramVec
	BreakerOpen   *prometheus.GaugeVec
	QueueDepth    *prometheus.GaugeVec
	SyncBytes     *prometheus.CounterVec
	SyncDuration  *prometheus.HistogramVec

	registry *prometheus.Registry
	once     sync.Once
}

// NewMetrics registers every collector.
func NewMetrics() *Metrics {
	registry := prometheus.NewRegistry()
	m := &Metrics{
		Requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "signpost_requests_total",
			Help: "Requests by method, kind, matched rule, backend and status.",
		}, []string{"method", "kind", "rule", "backend", "status"}),
		Probes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "signpost_probes_total",
			Help: "Mirror probes by backend and result.",
		}, []string{"backend", "result"}),
		ProbeDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "signpost_probe_duration_seconds",
			Help:    "Mirror probe latency.",
			Buckets: []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 3},
		}, []string{"backend"}),
		BreakerOpen: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "signpost_breaker_open",
			Help: "1 while a mirror breaker is open.",
		}, []string{"backend"}),
		QueueDepth: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "signpost_sync_queue_depth",
			Help: "Sync jobs by status.",
		}, []string{"status"}),
		SyncBytes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "signpost_sync_bytes_total",
			Help: "Bytes written to a mirror.",
		}, []string{"target"}),
		SyncDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "signpost_sync_duration_seconds",
			Help:    "Time to copy one blob to one target.",
			Buckets: []float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 120},
		}, []string{"target"}),
		registry: registry,
	}
	registry.MustRegister(m.Requests, m.Probes, m.ProbeDuration, m.BreakerOpen,
		m.QueueDepth, m.SyncBytes, m.SyncDuration)
	for _, status := range []string{"pending", "running", "done", "dead"} {
		m.QueueDepth.WithLabelValues(status).Set(0)
	}
	return m
}

// Predeclare creates zero-valued series for every backend, so probe, breaker
// and sync series are visible before the first observation.
func (m *Metrics) Predeclare(backends []string) {
	if m == nil {
		return
	}
	for _, backend := range backends {
		for _, result := range []string{"present", "absent", "failed", "refused"} {
			m.Probes.WithLabelValues(backend, result).Add(0)
		}
		m.BreakerOpen.WithLabelValues(backend).Set(0)
		m.SyncBytes.WithLabelValues(backend).Add(0)
		m.SyncDuration.WithLabelValues(backend).Observe(0)
	}
}

// Handler serves the collectors in Prometheus exposition format.
func (m *Metrics) Handler() http.Handler {
	m.once.Do(func() {})
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{})
}

// RecordRequest counts one completed request. A nil receiver is a no-op so
// callers never branch on metrics being enabled.
func (m *Metrics) RecordRequest(method, kind, rule, backend string, status int) {
	if m == nil {
		return
	}
	m.Requests.WithLabelValues(method, kind, rule, backend, httpStatusClass(status)).Inc()
}

// RecordProbe counts one mirror probe.
func (m *Metrics) RecordProbe(backend, result string, seconds float64) {
	if m == nil {
		return
	}
	m.Probes.WithLabelValues(backend, result).Inc()
	m.ProbeDuration.WithLabelValues(backend).Observe(seconds)
}

// SetBreakerOpen publishes breaker state.
func (m *Metrics) SetBreakerOpen(backend string, open bool) {
	if m == nil {
		return
	}
	value := 0.0
	if open {
		value = 1
	}
	m.BreakerOpen.WithLabelValues(backend).Set(value)
}

func httpStatusClass(status int) string {
	switch {
	case status >= 500:
		return "5xx"
	case status >= 400:
		return "4xx"
	case status >= 300:
		return "3xx"
	case status >= 200:
		return "2xx"
	default:
		return "1xx"
	}
}
