package obs

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestMetricsExposeEverySeries(t *testing.T) {
	m := NewMetrics()
	m.Predeclare([]string{"aws_us"})
	m.RecordRequest(http.MethodGet, "blob", "rules[1]", "aws_us", http.StatusTemporaryRedirect)
	m.RecordProbe("aws_us", "present", 0.01)
	m.SetBreakerOpen("aws_us", true)
	m.QueueDepth.WithLabelValues("pending").Set(3)
	m.SyncBytes.WithLabelValues("aws_us").Add(1024)
	m.SyncDuration.WithLabelValues("aws_us").Observe(0.5)

	recorder := httptest.NewRecorder()
	m.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d", recorder.Code)
	}
	body := recorder.Body.String()
	for _, series := range []string{
		"signpost_requests_total",
		"signpost_probes_total",
		"signpost_probe_duration_seconds",
		"signpost_breaker_open",
		"signpost_sync_queue_depth",
		"signpost_sync_bytes_total",
		"signpost_sync_duration_seconds",
	} {
		if !strings.Contains(body, series) {
			t.Errorf("metrics output is missing %s", series)
		}
	}
}

func TestNilMetricsIsSafe(t *testing.T) {
	var m *Metrics
	m.RecordRequest(http.MethodGet, "blob", "", "", http.StatusOK)
	m.RecordProbe("m", "present", 0.1)
	m.SetBreakerOpen("m", true)
}
