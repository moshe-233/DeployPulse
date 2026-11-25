package main

import (
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func configGetter(values map[string]string) func(string) string {
	return func(key string) string {
		return values[key]
	}
}

func TestLoadConfigDefaults(t *testing.T) {
	config, err := LoadConfig(configGetter(nil))
	if err != nil {
		t.Fatalf("LoadConfig() error = %v", err)
	}

	if config.ListenAddress != ":8080" {
		t.Fatalf("ListenAddress = %q, want %q", config.ListenAddress, ":8080")
	}
	if config.FaultMode != FaultModeNone {
		t.Fatalf("FaultMode = %q, want %q", config.FaultMode, FaultModeNone)
	}
	if config.SlowDuration != 2*time.Second {
		t.Fatalf("SlowDuration = %v, want %v", config.SlowDuration, 2*time.Second)
	}
	if config.ShutdownTimeout != 10*time.Second {
		t.Fatalf("ShutdownTimeout = %v, want %v", config.ShutdownTimeout, 10*time.Second)
	}
	if config.Service != "" || config.Version != "" || config.Slot != "" {
		t.Fatalf("identity fields = %q/%q/%q, want empty values", config.Service, config.Version, config.Slot)
	}
}

func TestFaultModeValues(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  FaultMode
	}{
		{name: "none", value: "none", want: FaultModeNone},
		{name: "probe fail", value: "probe_fail", want: FaultModeProbeFail},
		{name: "slow", value: "slow", want: FaultModeSlow},
		{name: "error 5xx", value: "error_5xx", want: FaultModeError5xx},
		{name: "oom", value: "oom", want: FaultModeOOM},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			config, err := LoadConfig(configGetter(map[string]string{
				"FAULT_MODE": test.value,
			}))
			if err != nil {
				t.Fatalf("LoadConfig() error = %v", err)
			}
			if config.FaultMode != test.want {
				t.Fatalf("FaultMode = %q, want %q", config.FaultMode, test.want)
			}
		})
	}
}

func TestLoadConfigRejectsInvalidValues(t *testing.T) {
	tests := []struct {
		name   string
		values map[string]string
	}{
		{
			name: "unknown fault mode",
			values: map[string]string{
				"FAULT_MODE": "unknown",
			},
		},
		{
			name: "invalid slow duration",
			values: map[string]string{
				"DEMO_SLOW_DURATION": "later",
			},
		},
		{
			name: "slow duration above twenty seconds",
			values: map[string]string{
				"DEMO_SLOW_DURATION": "20.001s",
			},
		},
		{
			name:   "zero slow duration",
			values: map[string]string{"DEMO_SLOW_DURATION": "0s"},
		},
		{
			name:   "negative slow duration",
			values: map[string]string{"DEMO_SLOW_DURATION": "-1s"},
		},
		{
			name: "invalid shutdown timeout",
			values: map[string]string{
				"APP_SHUTDOWN_TIMEOUT": "never",
			},
		},
		{
			name:   "zero shutdown timeout",
			values: map[string]string{"APP_SHUTDOWN_TIMEOUT": "0s"},
		},
		{
			name:   "negative shutdown timeout",
			values: map[string]string{"APP_SHUTDOWN_TIMEOUT": "-1s"},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := LoadConfig(configGetter(test.values)); err == nil {
				t.Fatal("LoadConfig() error = nil, want validation error")
			}
		})
	}
}

func TestLoadConfigReadsIdentityFields(t *testing.T) {
	config, err := LoadConfig(configGetter(map[string]string{
		"FAULT_MODE":           "slow",
		"DEMO_SLOW_DURATION":   "20s",
		"APP_SHUTDOWN_TIMEOUT": "3s",
		"DEPLOYPULSE_SERVICE":  "checkout",
		"DEPLOYPULSE_VERSION":  "v42",
		"DEPLOYPULSE_SLOT":     "green",
	}))
	if err != nil {
		t.Fatalf("LoadConfig() error = %v", err)
	}

	if config.FaultMode != FaultModeSlow {
		t.Fatalf("FaultMode = %q", config.FaultMode)
	}
	if config.SlowDuration != 20*time.Second {
		t.Fatalf("SlowDuration = %v, want 20s", config.SlowDuration)
	}
	if config.ShutdownTimeout != 3*time.Second {
		t.Fatalf("ShutdownTimeout = %v", config.ShutdownTimeout)
	}
	if config.Service != "checkout" || config.Version != "v42" || config.Slot != "green" {
		t.Fatalf("identity fields = %q/%q/%q", config.Service, config.Version, config.Slot)
	}
}

func TestMetricsStatusCardinality(t *testing.T) {
	metrics := NewMetrics()
	metrics.Observe("/api/ping", "GET", 200, 5*time.Millisecond)
	metrics.Observe("/api/ping", "GET", 500, 10*time.Millisecond)

	response := httptest.NewRecorder()
	metrics.Handler().ServeHTTP(response, httptest.NewRequest("GET", "/metrics", nil))
	body := response.Body.String()

	if !strings.Contains(body, `http_requests_total{route="/api/ping",method="GET",status="200"} 1`) {
		t.Fatalf("missing status 200 counter in:\n%s", body)
	}
	if !strings.Contains(body, `http_requests_total{route="/api/ping",method="GET",status="500"} 1`) {
		t.Fatalf("missing status 500 counter in:\n%s", body)
	}
}

func TestMetricsHistogramBucketsAndTotals(t *testing.T) {
	metrics := NewMetrics()
	metrics.Observe("/api/ping", "GET", 200, 5*time.Millisecond)
	metrics.Observe("/api/ping", "GET", 500, 25*time.Millisecond)
	metrics.Observe("/api/ping", "GET", 200, 31*time.Second)

	response := httptest.NewRecorder()
	metrics.Handler().ServeHTTP(response, httptest.NewRequest("GET", "/metrics", nil))
	body := response.Body.String()

	for _, bucket := range []struct {
		bound string
		count int
	}{
		{"0.005", 1}, {"0.01", 1}, {"0.025", 2}, {"0.05", 2},
		{"0.1", 2}, {"0.25", 2}, {"0.5", 2}, {"1", 2},
		{"2.5", 2}, {"5", 2}, {"10", 2}, {"30", 2}, {"+Inf", 3},
	} {
		want := `http_request_duration_seconds_bucket{route="/api/ping",method="GET",le="` +
			bucket.bound + `"} ` + strconv.Itoa(bucket.count) + "\n"
		if !strings.Contains(body, want) {
			t.Fatalf("missing histogram sample %q in:\n%s", want, body)
		}
	}
	if !strings.Contains(body, "http_request_duration_seconds_sum{route=\"/api/ping\",method=\"GET\"} 31.03\n") {
		t.Fatalf("missing histogram sum in:\n%s", body)
	}
	if !strings.Contains(body, "http_request_duration_seconds_count{route=\"/api/ping\",method=\"GET\"} 3\n") {
		t.Fatalf("missing histogram count in:\n%s", body)
	}
}

func TestMetricsConcurrentUpdates(t *testing.T) {
	metrics := NewMetrics()
	const workers = 32
	const observationsPerWorker = 25

	var waitGroup sync.WaitGroup
	waitGroup.Add(workers)
	for worker := 0; worker < workers; worker++ {
		go func() {
			defer waitGroup.Done()
			finish := metrics.BeginBusinessRequest()
			defer finish()
			for observation := 0; observation < observationsPerWorker; observation++ {
				metrics.Observe("/api/ping", "GET", 200, time.Millisecond)
			}
		}()
	}
	handler := metrics.Handler()
	for scrape := 0; scrape < observationsPerWorker; scrape++ {
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/metrics", nil))
	}
	waitGroup.Wait()

	response := httptest.NewRecorder()
	metrics.Handler().ServeHTTP(response, httptest.NewRequest("GET", "/metrics", nil))
	body := response.Body.String()
	if !strings.Contains(body, `http_requests_total{route="/api/ping",method="GET",status="200"} 800`) {
		t.Fatalf("missing concurrent request total in:\n%s", body)
	}
	if !strings.Contains(body, `http_request_duration_seconds_count{route="/api/ping",method="GET"} 800`) {
		t.Fatalf("missing concurrent histogram count in:\n%s", body)
	}
}

func TestMetricsInFlightReturnsToZero(t *testing.T) {
	metrics := NewMetrics()
	releases := []func(){metrics.BeginBusinessRequest(), metrics.BeginBusinessRequest(), metrics.BeginBusinessRequest()}
	handler := metrics.Handler()
	request := httptest.NewRequest("GET", "/metrics", nil)
	active := httptest.NewRecorder()
	handler.ServeHTTP(active, request)
	if !strings.Contains(active.Body.String(), "http_in_flight_requests 3\n") {
		t.Fatalf("expected three active requests:\n%s", active.Body.String())
	}
	for _, release := range releases {
		release()
	}

	response := httptest.NewRecorder()
	metrics.Handler().ServeHTTP(response, httptest.NewRequest("GET", "/metrics", nil))
	body := response.Body.String()
	if !strings.Contains(body, "http_in_flight_requests 0\n") {
		t.Fatalf("in-flight gauge did not return to zero:\n%s", body)
	}
}

func TestMetricsUnknownRoutesShareOneLabel(t *testing.T) {
	metrics := NewMetrics()
	metrics.Observe("/arbitrary/123", "GET", 404, time.Millisecond)
	metrics.Observe("/arbitrary/456", "GET", 404, time.Millisecond)

	response := httptest.NewRecorder()
	metrics.Handler().ServeHTTP(response, httptest.NewRequest("GET", "/metrics", nil))
	body := response.Body.String()
	if strings.Contains(body, "/arbitrary/") ||
		!strings.Contains(body, "http_requests_total{route=\"unknown\",method=\"GET\",status=\"404\"} 2\n") {
		t.Fatalf("unknown paths did not share the fixed route label:\n%s", body)
	}
}

func TestMetricsEmptyScrapeHasNoFabricatedObservation(t *testing.T) {
	metrics := NewMetrics()
	response := httptest.NewRecorder()
	metrics.Handler().ServeHTTP(response, httptest.NewRequest("GET", "/metrics", nil))
	body := response.Body.String()

	if strings.Contains(body, "http_request_duration_seconds_sum") ||
		strings.Contains(body, "http_request_duration_seconds_count") {
		t.Fatalf("empty scrape contains fabricated duration observations:\n%s", body)
	}
	if !strings.Contains(body, "http_in_flight_requests 0\n") {
		t.Fatalf("empty scrape has an invalid in-flight gauge:\n%s", body)
	}
}
