package metrics

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestMiddlewareLabels(t *testing.T) {
	requests.Reset()
	e := echo.New()
	e.Use(Middleware())
	e.GET("/bucket/:name", func(c echo.Context) error { return c.NoContent(http.StatusOK) })
	e.GET("/refused", func(echo.Context) error { return echo.NewHTTPError(http.StatusForbidden, "no") })
	e.GET("/broken", func(echo.Context) error { return errors.New("boom") })
	e.GET("/gone", func(echo.Context) error { return context.Canceled })
	e.GET("/late", func(c echo.Context) error {
		_ = c.String(http.StatusOK, "partial")
		return errors.New("after the answer")
	})

	send := func(method, path string) {
		e.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(method, path, nil))
	}
	send(http.MethodGet, "/bucket/secret-name")
	send(http.MethodGet, "/bucket/other-name")
	for _, p := range []string{"/refused", "/broken", "/gone", "/late", "/nowhere/a", "/nowhere/b"} {
		send(http.MethodGet, p)
	}
	send("BREW", "/nowhere/c")

	for _, want := range []struct {
		method, route, status string
		n                     float64
	}{
		{"GET", "/bucket/:name", "200", 2},
		{"GET", "/refused", "403", 1},
		{"GET", "/broken", "500", 1},
		{"GET", "/gone", "aborted", 1},
		{"GET", "/late", "200", 1},
		{"GET", unmatched, "404", 2},
		{"other", unmatched, "404", 1},
	} {
		if got := testutil.ToFloat64(requests.WithLabelValues(want.method, want.route, want.status)); got != want.n {
			t.Errorf("%s %s %s = %v, want %v", want.method, want.route, want.status, got, want.n)
		}
	}
	if got := testutil.CollectAndCount(requests); got != 7 {
		t.Errorf("%d series, want 7: a client's own text became a label", got)
	}
}

func TestMiddlewareCountsAPanicAndPassesItOn(t *testing.T) {
	requests.Reset()
	e := echo.New()
	e.Use(Middleware())
	e.GET("/panic", func(echo.Context) error { panic("bug") })
	e.GET("/abort", func(echo.Context) error { panic(http.ErrAbortHandler) })
	for path, status := range map[string]string{"/panic": "500", "/abort": "aborted"} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: the panic was swallowed", path)
				}
			}()
			e.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, path, nil))
		}()
		if got := testutil.ToFloat64(requests.WithLabelValues("GET", path, status)); got != 1 {
			t.Errorf("%s: counted %v times as %s, want once", path, got, status)
		}
	}
	if got := testutil.ToFloat64(inFlight); got != 0 {
		t.Errorf("in flight = %v after every request ended", got)
	}
}

func TestCallsToADependency(t *testing.T) {
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
	defer srv.Close()

	for name, do := range map[string]func(string, *http.Request) (*http.Response, error){
		"transport": func(dep string, r *http.Request) (*http.Response, error) {
			return (&http.Client{Transport: Transport(dep, nil)}).Do(r)
		},
		"doer": func(dep string, r *http.Request) (*http.Response, error) {
			return Doer(dep, http.DefaultClient).Do(r)
		},
	} {
		call := func(ctx context.Context, url string) {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
			if err != nil {
				t.Fatal(err)
			}
			if resp, err := do(name, req); err == nil {
				_ = resp.Body.Close()
			}
		}
		for _, status = range []int{200, 403, 503} {
			call(t.Context(), srv.URL)
		}
		call(t.Context(), "http://127.0.0.1:1") // nothing listens there
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		call(canceled, srv.URL)

		for result, want := range map[string]float64{ResultOK: 1, ResultRefused: 1, ResultError: 2, ResultCanceled: 1} {
			if got := testutil.ToFloat64(dependencyRequests.WithLabelValues(name, result)); got != want {
				t.Errorf("%s: %s = %v, want %v", name, result, got, want)
			}
		}
	}
}

func TestExposition(t *testing.T) {
	SetDependencyUp("iam", true)
	SetDependencyUp("gateway", false)
	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	for _, want := range []string{`s3panel_dependency_up{dependency="iam"} 1`, `s3panel_dependency_up{dependency="gateway"} 0`, "go_goroutines"} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("no %s in the exposition", want)
		}
	}
}
