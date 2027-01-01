// Package metrics tells Prometheus how the service and its clusters are.
package metrics

import (
	"crypto/subtle"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/sirupsen/logrus"

	"github.com/Ride7Thus/ovirt-k8s-service/internal/secret"
	"github.com/Ride7Thus/ovirt-k8s-service/internal/version"
)

const namespace = "ovirt_k8s_service"

// What this instance has done since it started.
var (
	requests = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: namespace, Name: "request_duration_seconds", Help: "Requests to the other services, the ones that failed included.",
		Buckets: []float64{.05, .1, .25, .5, 1, 2.5, 5, 10, 30},
	}, []string{"service"})
	requestErrors = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: namespace, Name: "request_errors_total",
		Help: "Requests to the other services that failed, by the HTTP status or \"unanswered\". 404 is none.",
	}, []string{"service", "reason"})
	passes = prometheus.NewHistogram(prometheus.HistogramOpts{
		Namespace: namespace, Name: "pass_duration_seconds", Help: "How long the controller looks at one cluster.",
		Buckets: []float64{.1, .5, 1, 2.5, 5, 10, 30, 60, 300},
	})
	passErrors = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: namespace, Name: "pass_errors_total", Help: "Looks at a cluster that ended with an error; they are repeated.",
	})
	answers = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: namespace, Name: "api_request_duration_seconds", Help: "Requests to the API of this service.",
		Buckets: []float64{.01, .05, .1, .5, 1, 5, 30},
	}, []string{"method", "code"})
)

// Request counts a request to another service. status is 0 when there was no answer.
func Request(service string, status int, took time.Duration) {
	requests.WithLabelValues(service).Observe(took.Seconds())
	switch {
	case status == 0:
		requestErrors.WithLabelValues(service, "unanswered").Inc()
	case status >= http.StatusMultipleChoices && status != http.StatusNotFound:
		requestErrors.WithLabelValues(service, strconv.Itoa(status)).Inc()
	}
}

// Pass counts a look of the controller at a cluster.
func Pass(took time.Duration, err error) {
	passes.Observe(took.Seconds())
	if err != nil {
		passErrors.Inc()
	}
}

// Answer counts a request to the API of this service.
func Answer(method string, status int, took time.Duration) {
	switch method {
	case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
	default:
		// anybody can send any word
		method = "other"
	}
	answers.WithLabelValues(method, strconv.Itoa(status)).Observe(took.Seconds())
}

// Handler answers GET /metrics. With a token it wants that as a bearer token.
func Handler(clusters Store, started time.Time, token secret.Text, logger *logrus.Logger) http.Handler {
	registry := prometheus.NewRegistry()
	info := prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: namespace, Name: "build_info", Help: "Version of the service.",
		ConstLabels: prometheus.Labels{"version": version.Version, "commit": version.Commit},
	})
	info.Set(1)
	start := prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: namespace, Name: "start_time_seconds", Help: "When the service started, Unix time.",
	})
	start.Set(float64(started.Unix()))
	registry.MustRegister(info, start, requests, requestErrors, passes, passErrors, answers,
		collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	if clusters != nil {
		registry.MustRegister(&state{store: clusters, logger: logger})
	}
	metrics := promhttp.HandlerFor(registry, promhttp.HandlerOpts{MaxRequestsInFlight: 3})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if token.IsSet() {
			given, bearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			if !bearer || subtle.ConstantTimeCompare([]byte(given), []byte(token.Reveal())) != 1 {
				w.Header().Set("WWW-Authenticate", "Bearer")
				http.Error(w, "The metrics need the token of [API] metrics-token", http.StatusUnauthorized)
				return
			}
		}
		metrics.ServeHTTP(w, r)
	})
}
