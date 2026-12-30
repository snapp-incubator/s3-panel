# Alerts

The alerts the chart renders with `metrics.prometheusRule.enabled`, and what to
do about each. Point `metrics.prometheusRule.runbookURL` at this page to link
them. `S3PanelDown` needs kube-state-metrics; the others read the panel's own
metrics (`metrics.enabled`, `metrics.serviceMonitor.enabled`).

### S3PanelDown

The panel has had no ready pod for 5 minutes. Look at the pod's events and at the
log of its last run (`kubectl logs --previous`). In `auth_mode = "iam"` it
refuses to start without a `cookie_key` or while the identity provider's
discovery fails. The storage itself keeps working.

### S3PanelMetricsMissing

Prometheus cannot scrape the panel. If the panel is up, check the ServiceMonitor,
the Service's `metrics` port and any NetworkPolicy between.

### S3PanelErrorRateHigh

More than 5% of requests answer `5xx`.
`sum by (route, status) (rate(s3panel_http_requests_total{status=~"5.."}[10m]))`
shows where. The panel's log has the errors.

### S3PanelDependencyFailing

More than 10% of the calls to one dependency fail or get no answer. `gateway` is
the S3 endpoint, `iam` the control endpoint (buckets, permissions, credentials).

### S3PanelDependencyDown

The readiness check of one dependency fails: `iam`, `oidc` or `gateway`. Without
`iam` nobody can use the panel. Without `oidc` nobody new can sign in. Without
`gateway` buckets are listed but do not open.
