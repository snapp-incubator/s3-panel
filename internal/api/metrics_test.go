package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.uber.org/zap"

	"github.com/snapp-incubator/S3-Panel/internal/config"
)

// TestMetricsAreNotOnThePublicPort: they carry no sign-in, so the port the
// panel's host routes to must not serve them, at the root or the base path.
func TestMetricsAreNotOnThePublicPort(t *testing.T) {
	s := newBasePathServer(t, "/storage")
	for _, path := range []string{"/metrics", "/storage/metrics"} {
		if rec := serve(s.Router, httptest.NewRequest(http.MethodGet, path, nil)); rec.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", path, rec.Code)
		}
	}
}

func TestMetricsListener(t *testing.T) {
	for _, port := range []string{"", "0", " "} {
		s := &Server{Config: config.DefaultConfig()}
		s.Config.Server.MetricsPort = port
		if s.metricsServer() != nil {
			t.Errorf("port %q started a listener", port)
		}
	}

	gateway := httptest.NewServer(http.NotFoundHandler())
	gateway.Close() // down
	s := &Server{Config: config.DefaultConfig(), logger: zap.NewNop()}
	s.Config.Server.Address, s.Config.Server.MetricsPort = "0.0.0.0", "9090"
	s.Config.ObjectStorage.URL = gateway.URL
	s.registerReadiness()
	srv := s.metricsServer()
	if srv.Addr != "0.0.0.0:9090" {
		t.Errorf("address %q", srv.Addr)
	}
	rec := httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	// Nobody asked readyz before: the scrape itself runs the check.
	if want := `s3panel_dependency_up{dependency="gateway"} 0`; !strings.Contains(rec.Body.String(), want) {
		t.Errorf("no %s after the first scrape", want)
	}
	rec = httptest.NewRecorder()
	srv.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("GET / on the metrics port = %d, want 404", rec.Code)
	}
}
