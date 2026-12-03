package main

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var histogramBuckets = [...]float64{
	0.005,
	0.01,
	0.025,
	0.05,
	0.1,
	0.25,
	0.5,
	1,
	2.5,
	5,
	10,
	30,
}

var labelEscaper = strings.NewReplacer("\\", "\\\\", `"`, `\"`, "\n", `\n`)

type Metrics struct {
	mu        sync.Mutex
	requests  map[requestMetricKey]uint64
	durations map[durationMetricKey]*durationMetric
	inFlight  atomic.Int64
}

type requestMetricKey struct {
	route  string
	method string
	status int
}

type durationMetricKey struct {
	route  string
	method string
}

type durationMetric struct {
	buckets [len(histogramBuckets)]uint64
	sum     float64
	count   uint64
}

type metricsSnapshot struct {
	requests  []requestMetricSample
	durations []durationMetricSample
	inFlight  int64
}

type requestMetricSample struct {
	key   requestMetricKey
	count uint64
}

type durationMetricSample struct {
	key durationMetricKey
	durationMetric
}

func NewMetrics() *Metrics {
	return &Metrics{
		requests:  make(map[requestMetricKey]uint64),
		durations: make(map[durationMetricKey]*durationMetric),
	}
}

func (m *Metrics) BeginBusinessRequest() func() {
	m.inFlight.Add(1)
	var once sync.Once
	return func() {
		once.Do(func() {
			m.inFlight.Add(-1)
		})
	}
}

func (m *Metrics) Observe(route, method string, status int, duration time.Duration) {
	switch route {
	case "/healthz", "/api/ping", "/api/slow", "/metrics":
	default:
		route = "unknown"
	}
	method = normalizeMethod(method)
	key := requestMetricKey{
		route:  route,
		method: method,
		status: status,
	}
	durationKey := durationMetricKey{
		route:  route,
		method: method,
	}
	durationSeconds := duration.Seconds()

	m.mu.Lock()
	defer m.mu.Unlock()

	m.requests[key]++
	metric := m.durations[durationKey]
	if metric == nil {
		metric = &durationMetric{}
		m.durations[durationKey] = metric
	}
	for index, bucket := range histogramBuckets {
		if durationSeconds <= bucket {
			metric.buckets[index]++
		}
	}
	metric.sum += durationSeconds
	metric.count++
}

func normalizeMethod(method string) string {
	switch method {
	case http.MethodConnect,
		http.MethodDelete,
		http.MethodGet,
		http.MethodHead,
		http.MethodOptions,
		http.MethodPatch,
		http.MethodPost,
		http.MethodPut,
		http.MethodTrace:
		return method
	default:
		return "OTHER"
	}
}

func (m *Metrics) Handler() http.Handler {
	return http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		response.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		if _, err := io.WriteString(response, m.render()); err != nil {
			slog.Warn("write metrics response", "error", err)
		}
	})
}

func (m *Metrics) render() string {
	snapshot := m.snapshot()
	sort.Slice(snapshot.requests, func(left, right int) bool {
		leftKey := snapshot.requests[left].key
		rightKey := snapshot.requests[right].key
		if leftKey.route != rightKey.route {
			return leftKey.route < rightKey.route
		}
		if leftKey.method != rightKey.method {
			return leftKey.method < rightKey.method
		}
		return leftKey.status < rightKey.status
	})
	sort.Slice(snapshot.durations, func(left, right int) bool {
		leftKey := snapshot.durations[left].key
		rightKey := snapshot.durations[right].key
		if leftKey.route != rightKey.route {
			return leftKey.route < rightKey.route
		}
		return leftKey.method < rightKey.method
	})

	var output strings.Builder
	output.WriteString("# HELP http_requests_total Total HTTP requests.\n")
	output.WriteString("# TYPE http_requests_total counter\n")
	for _, sample := range snapshot.requests {
		fmt.Fprintf(
			&output,
			"http_requests_total{route=\"%s\",method=\"%s\",status=\"%d\"} %d\n",
			sample.key.route,
			labelEscaper.Replace(sample.key.method),
			sample.key.status,
			sample.count,
		)
	}

	output.WriteString("# HELP http_request_duration_seconds HTTP request duration in seconds.\n")
	output.WriteString("# TYPE http_request_duration_seconds histogram\n")
	for _, sample := range snapshot.durations {
		labels := fmt.Sprintf(`route="%s",method="%s"`, sample.key.route, labelEscaper.Replace(sample.key.method))
		for index, bucket := range sample.buckets {
			fmt.Fprintf(
				&output,
				"http_request_duration_seconds_bucket{%s,le=\"%s\"} %d\n",
				labels,
				formatFloat(histogramBuckets[index]),
				bucket,
			)
		}
		fmt.Fprintf(&output, "http_request_duration_seconds_bucket{%s,le=\"+Inf\"} %d\n", labels, sample.count)
		fmt.Fprintf(&output, "http_request_duration_seconds_sum{%s} %s\n", labels, formatFloat(sample.sum))
		fmt.Fprintf(&output, "http_request_duration_seconds_count{%s} %d\n", labels, sample.count)
	}

	output.WriteString("# HELP http_in_flight_requests Current business requests in flight.\n")
	output.WriteString("# TYPE http_in_flight_requests gauge\n")
	fmt.Fprintf(&output, "http_in_flight_requests %d\n", snapshot.inFlight)

	return output.String()
}

func (m *Metrics) snapshot() metricsSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()

	snapshot := metricsSnapshot{
		requests:  make([]requestMetricSample, 0, len(m.requests)),
		durations: make([]durationMetricSample, 0, len(m.durations)),
		inFlight:  m.inFlight.Load(),
	}
	for key, count := range m.requests {
		snapshot.requests = append(snapshot.requests, requestMetricSample{
			key:   key,
			count: count,
		})
	}
	for key, metric := range m.durations {
		snapshot.durations = append(snapshot.durations, durationMetricSample{
			key:            key,
			durationMetric: *metric,
		})
	}

	return snapshot
}

func formatFloat(value float64) string {
	return strconv.FormatFloat(value, 'g', -1, 64)
}
