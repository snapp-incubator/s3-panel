// Package metrics is what the panel tells Prometheus: requests by route, calls
// to the services it depends on, and whether readyz finds those services up.
//
// It is served on a listener of its own (server.metrics_port), never on the
// port the panel's host routes to, so it needs no authentication there.
//
// Labels hold only values from the code (route templates, dependency names).
// Bucket names, object keys and people never become labels: they are unbounded,
// and they are nobody else's business.
package metrics

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Results of a call to a dependency.
const (
	ResultOK = "ok"
	// ResultRefused is a 4xx: the dependency works and said no.
	ResultRefused = "refused"
	// ResultError is a 5xx or no answer at all.
	ResultError = "error"
	// ResultCanceled is a caller that went away first.
	ResultCanceled = "canceled"
)

// statusAborted stands in for a status on requests that ended without one,
// because the client left in the middle.
const statusAborted = "aborted"

// unmatched is the route of requests no route matched, whatever their path.
const unmatched = "unmatched"

var (
	requests = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "s3panel_http_requests_total",
		Help: "Requests answered, by route template.",
	}, []string{"method", "route", "status"})

	requestDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name: "s3panel_http_request_duration_seconds",
		Help: "Time to answer a request. Uploads and downloads last as long as the transfer.",
		// Up to minutes, for transfers.
		Buckets: []float64{.01, .05, .1, .25, .5, 1, 2.5, 5, 10, 30, 120, 600},
	}, []string{"method", "route"})

	inFlight = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "s3panel_http_requests_in_flight",
		Help: "Requests being answered now.",
	})

	dependencyRequests = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "s3panel_dependency_requests_total",
		Help: "Calls to a dependency by result: ok, refused (4xx), error (5xx or no answer), canceled.",
	}, []string{"dependency", "result"})

	dependencyDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "s3panel_dependency_request_duration_seconds",
		Help:    "Time until a dependency's response headers.",
		Buckets: prometheus.DefBuckets,
	}, []string{"dependency"})

	dependencyUp = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: "s3panel_dependency_up",
		Help: "Whether the last readyz check of a dependency passed.",
	}, []string{"dependency"})
)

// Handler serves the metrics.
func Handler() http.Handler { return promhttp.Handler() }

// SetDependencyUp records a readyz check's outcome.
func SetDependencyUp(dependency string, up bool) {
	v := 0.0
	if up {
		v = 1
	}
	dependencyUp.WithLabelValues(dependency).Set(v)
}

// Middleware counts and times every request. Register it first, so it sees the
// answers of the other middleware too.
func Middleware() echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) (err error) {
			inFlight.Inc()
			start := time.Now()
			defer func() {
				panicked := recover()
				inFlight.Dec()
				method, route := methodLabel(c.Request().Method), routeLabel(c)
				requests.WithLabelValues(method, route, statusLabel(c, err, panicked)).Inc()
				requestDuration.WithLabelValues(method, route).Observe(time.Since(start).Seconds())
				if panicked != nil {
					panic(panicked) // counted, not handled
				}
			}()
			return next(c)
		}
	}
}

// methodLabel bounds the method, which the client picks freely.
func methodLabel(m string) string {
	switch m {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut,
		http.MethodPatch, http.MethodDelete, http.MethodOptions:
		return m
	}
	return "other"
}

func routeLabel(c echo.Context) string {
	if p := c.Path(); p != "" {
		return p
	}
	return unmatched
}

func statusLabel(c echo.Context, err error, panicked any) string {
	if panicked != nil {
		if e, ok := panicked.(error); ok && errors.Is(e, http.ErrAbortHandler) {
			return statusAborted
		}
		return strconv.Itoa(http.StatusInternalServerError)
	}
	// An answer already on the wire keeps its status, whatever failed after it.
	if err == nil || c.Response().Committed {
		return strconv.Itoa(c.Response().Status)
	}
	if errors.Is(err, context.Canceled) {
		return statusAborted
	}
	var httpErr *echo.HTTPError
	if errors.As(err, &httpErr) {
		return strconv.Itoa(httpErr.Code)
	}
	return strconv.Itoa(http.StatusInternalServerError)
}

// Transport counts and times the calls made through base (nil is
// http.DefaultTransport) under a dependency's name.
func Transport(dependency string, base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	return &transport{dependency: dependency, base: base}
}

type transport struct {
	dependency string
	base       http.RoundTripper
}

func (t *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	start := time.Now()
	resp, err := t.base.RoundTrip(req)
	dependencyDuration.WithLabelValues(t.dependency).Observe(time.Since(start).Seconds())
	dependencyRequests.WithLabelValues(t.dependency, callResult(req, resp, err)).Inc()
	return resp, err
}

func callResult(req *http.Request, resp *http.Response, err error) string {
	switch {
	case err != nil && errors.Is(req.Context().Err(), context.Canceled):
		return ResultCanceled
	case err != nil || resp.StatusCode >= http.StatusInternalServerError:
		return ResultError
	case resp.StatusCode >= http.StatusBadRequest:
		return ResultRefused
	}
	return ResultOK
}

// Doer is Transport for a client that is an interface rather than an
// http.Client, as the AWS SDK's is: replacing that one's transport would lose
// the SDK's own timeouts and redirect rules.
func Doer(dependency string, base HTTPDoer) HTTPDoer {
	return doer{t: transport{dependency: dependency, base: roundTripFunc(base.Do)}}
}

// HTTPDoer sends one request.
type HTTPDoer interface {
	Do(req *http.Request) (*http.Response, error)
}

type doer struct{ t transport }

func (d doer) Do(req *http.Request) (*http.Response, error) { return d.t.RoundTrip(req) }

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }
