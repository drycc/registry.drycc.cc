package mirror

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/drycc/signpost/internal/selection"
)

func TestCheckOnceRecordsHealth(t *testing.T) {
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer good.Close()
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer bad.Close()

	health := selection.NewHealth(1, 1)
	checker := &HealthChecker{
		Targets: func() map[string]Mirror {
			return map[string]Mirror{
				"good": New("good", good.URL+"/sha256/", 1),
				"bad":  New("bad", bad.URL+"/sha256/", 1),
			}
		},
		Health:  health,
		Client:  &http.Client{},
		Timeout: time.Second,
		Log:     slog.New(slog.NewJSONHandler(io.Discard, nil)),
	}
	checker.CheckOnce(context.Background())
	if !health.Healthy("good") {
		t.Error("reachable mirror marked unhealthy")
	}
	if health.Healthy("bad") {
		t.Error("failing mirror still healthy")
	}
}
