package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

func serverTestConfig(mode FaultMode) Config {
	return Config{
		ListenAddress:   "127.0.0.1:0",
		FaultMode:       mode,
		SlowDuration:    25 * time.Millisecond,
		ShutdownTimeout: 500 * time.Millisecond,
		Service:         "checkout",
		Version:         "v42",
		Slot:            "green",
	}
}

func TestHandlerRoutesAndIdentity(t *testing.T) {
	config := serverTestConfig(FaultModeNone)
	metrics := NewMetrics()
	handler := newHandler(config, metrics)

	for _, path := range []string{"/healthz", "/api/ping"} {
		t.Run(path, func(t *testing.T) {
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))

			if response.Code != http.StatusOK {
				t.Fatalf("status = %d, want %d", response.Code, http.StatusOK)
			}
			if got := response.Header().Get("Content-Type"); got != "application/json" {
				t.Fatalf("Content-Type = %q, want application/json", got)
			}

			var body map[string]string
			if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			for key, want := range map[string]string{
				"service":    config.Service,
				"version":    config.Version,
				"slot":       config.Slot,
				"fault_mode": string(config.FaultMode),
			} {
				if body[key] != want {
					t.Errorf("%s = %q, want %q", key, body[key], want)
				}
			}
		})
	}
}

func TestHandlerRecordsMetricsAfterRendering(t *testing.T) {
	metrics := NewMetrics()
	handler := newHandler(serverTestConfig(FaultModeNone), metrics)

	first := httptest.NewRecorder()
	handler.ServeHTTP(first, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if strings.Contains(first.Body.String(), `route="/metrics"`) {
		t.Fatalf("first metrics render included its own observation:\n%s", first.Body.String())
	}

	second := httptest.NewRecorder()
	handler.ServeHTTP(second, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	want := `http_requests_total{route="/metrics",method="GET",status="200"} 1`
	if !strings.Contains(second.Body.String(), want) {
		t.Fatalf("second metrics render missing prior scrape %q:\n%s", want, second.Body.String())
	}
}

func TestHandlerRecordsFinalStatus(t *testing.T) {
	metrics := NewMetrics()
	handler := newHandler(serverTestConfig(FaultModeError5xx), metrics)

	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/ping", nil))
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want %d", response.Code, http.StatusInternalServerError)
	}

	metricsResponse := httptest.NewRecorder()
	metrics.Handler().ServeHTTP(metricsResponse, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	want := `http_requests_total{route="/api/ping",method="GET",status="500"} 1`
	if !strings.Contains(metricsResponse.Body.String(), want) {
		t.Fatalf("metrics missing final status %q:\n%s", want, metricsResponse.Body.String())
	}
}

func TestCustomMethodsUseFixedMetricLabel(t *testing.T) {
	metrics := NewMetrics()
	handler := newHandler(serverTestConfig(FaultModeNone), metrics)

	for _, method := range []string{"X-EXTENSION-ONE", "X-EXTENSION-TWO"} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(method, "/api/ping", nil))
		if response.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s status = %d, want %d", method, response.Code, http.StatusMethodNotAllowed)
		}
	}

	metricsResponse := httptest.NewRecorder()
	metrics.Handler().ServeHTTP(metricsResponse, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body := metricsResponse.Body.String()
	if strings.Contains(body, "X-EXTENSION-ONE") || strings.Contains(body, "X-EXTENSION-TWO") {
		t.Fatalf("extension methods leaked into metrics:\n%s", body)
	}
	if !strings.Contains(body, `http_requests_total{route="/api/ping",method="OTHER",status="405"} 2`) {
		t.Fatalf("fixed extension method label missing:\n%s", body)
	}
}

func TestFaultModes(t *testing.T) {
	tests := []struct {
		name        string
		mode        FaultMode
		path        string
		wantStatus  int
		wantElapsed time.Duration
	}{
		{name: "none health", mode: FaultModeNone, path: "/healthz", wantStatus: http.StatusOK},
		{name: "probe fail health", mode: FaultModeProbeFail, path: "/healthz", wantStatus: http.StatusServiceUnavailable},
		{name: "probe fail business", mode: FaultModeProbeFail, path: "/api/ping", wantStatus: http.StatusOK},
		{name: "slow business", mode: FaultModeSlow, path: "/api/ping", wantStatus: http.StatusOK, wantElapsed: 15 * time.Millisecond},
		{name: "error business", mode: FaultModeError5xx, path: "/api/ping", wantStatus: http.StatusInternalServerError},
		{name: "oom health", mode: FaultModeOOM, path: "/healthz", wantStatus: http.StatusOK},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			handler := newHandler(serverTestConfig(test.mode), NewMetrics())
			start := time.Now()
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, test.path, nil))

			if response.Code != test.wantStatus {
				t.Fatalf("status = %d, want %d", response.Code, test.wantStatus)
			}
			if test.wantElapsed > 0 && time.Since(start) < test.wantElapsed {
				t.Fatalf("request completed in %v, want at least %v", time.Since(start), test.wantElapsed)
			}
		})
	}
}

func TestOOMPingAttemptsAllocationOnceAndReportsFailure(t *testing.T) {
	var attempts atomic.Int32
	started := make(chan struct{})
	allocatorContext, releaseAllocator := context.WithCancel(context.Background())
	defer releaseAllocator()
	handler := newHandlerWithAllocator(
		serverTestConfig(FaultModeOOM),
		NewMetrics(),
		func() {
			if attempts.Add(1) == 1 {
				close(started)
				<-allocatorContext.Done()
			}
		},
	)

	request := func(path string) *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		return response
	}
	startRequest := func(path string) <-chan *httptest.ResponseRecorder {
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() { done <- request(path) }()
		return done
	}
	awaitResponse := func(done <-chan *httptest.ResponseRecorder) *httptest.ResponseRecorder {
		t.Helper()
		select {
		case response := <-done:
			return response
		case <-time.After(time.Second):
			t.Fatal("request did not complete")
			return nil
		}
	}

	first := startRequest("/api/ping")
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("OOM allocator did not start")
	}

	if response := awaitResponse(startRequest("/healthz")); response.Code != http.StatusOK {
		t.Errorf("health status during allocation = %d, want %d", response.Code, http.StatusOK)
	}
	if response := awaitResponse(startRequest("/api/ping")); response.Code != http.StatusInternalServerError {
		t.Errorf("concurrent ping status = %d, want %d", response.Code, http.StatusInternalServerError)
	}

	releaseAllocator()
	response := awaitResponse(first)
	if response.Code != http.StatusInternalServerError {
		t.Errorf("status after allocation returned = %d, want %d", response.Code, http.StatusInternalServerError)
	}
	if !strings.Contains(response.Body.String(), "allocation completed without an OOM kill") {
		t.Errorf("response did not explain why OOM injection failed: %s", response.Body.String())
	}
	if response := awaitResponse(startRequest("/api/ping")); response.Code != http.StatusInternalServerError {
		t.Errorf("later ping status = %d, want %d", response.Code, http.StatusInternalServerError)
	}
	if got := attempts.Load(); got != 1 {
		t.Errorf("allocator attempts = %d, want 1", got)
	}
}

func TestMethodReturns405AndAllowHeader(t *testing.T) {
	handler := newHandler(serverTestConfig(FaultModeNone), NewMetrics())

	for _, method := range []string{http.MethodHead, http.MethodPost} {
		t.Run(method, func(t *testing.T) {
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequest(method, "/api/ping", nil))

			if response.Code != http.StatusMethodNotAllowed {
				t.Fatalf("status = %d, want %d", response.Code, http.StatusMethodNotAllowed)
			}
			if got := response.Header().Get("Allow"); got != http.MethodGet {
				t.Fatalf("Allow = %q, want %q", got, http.MethodGet)
			}
		})
	}
}

func TestServeRecordsOptionsStarOnRealListener(t *testing.T) {
	config := serverTestConfig(FaultModeNone)
	metrics := NewMetrics()
	listener, err := net.Listen("tcp", config.ListenAddress)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- serve(ctx, listener, config, metrics, slog.New(slog.NewJSONHandler(io.Discard, nil)))
	}()

	connection := dialListener(t, listener.Addr().String())
	if _, err := fmt.Fprint(
		connection,
		"OPTIONS * HTTP/1.1\r\nHost: example.test\r\nConnection: close\r\n\r\n",
	); err != nil {
		t.Fatalf("write OPTIONS * request: %v", err)
	}
	response, err := http.ReadResponse(bufio.NewReader(connection), nil)
	if err != nil {
		t.Fatalf("read OPTIONS * response: %v", err)
	}
	if response.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("OPTIONS * status = %d, want %d", response.StatusCode, http.StatusMethodNotAllowed)
	}
	if got := response.Header.Get("Allow"); got != http.MethodGet {
		t.Fatalf("OPTIONS * Allow = %q, want %q", got, http.MethodGet)
	}
	response.Body.Close()
	connection.Close()

	client := &http.Client{Timeout: time.Second}
	metricsResponse, err := client.Get("http://" + listener.Addr().String() + "/metrics")
	if err != nil {
		t.Fatalf("scrape metrics: %v", err)
	}
	metricsBody, err := io.ReadAll(metricsResponse.Body)
	metricsResponse.Body.Close()
	if err != nil {
		t.Fatalf("read metrics: %v", err)
	}
	want := `http_requests_total{route="unknown",method="OPTIONS",status="405"} 1`
	if !strings.Contains(string(metricsBody), want) {
		t.Fatalf("metrics missing OPTIONS * observation %q:\n%s", want, metricsBody)
	}

	cancel()
	select {
	case serveErr := <-serveDone:
		if serveErr != nil {
			t.Fatalf("serve() error = %v, want nil", serveErr)
		}
	case <-time.After(time.Second):
		t.Fatal("serve() did not return")
	}
}

func TestUnknownPathUsesFixedMetricRoute(t *testing.T) {
	metrics := NewMetrics()
	handler := newHandler(serverTestConfig(FaultModeNone), metrics)
	rawPath := "/arbitrary/customer-123"

	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, rawPath, nil))
	if response.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want %d", response.Code, http.StatusNotFound)
	}

	metricsResponse := httptest.NewRecorder()
	metrics.Handler().ServeHTTP(metricsResponse, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body := metricsResponse.Body.String()
	if strings.Contains(body, rawPath) {
		t.Fatalf("raw path leaked into metrics:\n%s", body)
	}
	want := `http_requests_total{route="unknown",method="GET",status="404"} 1`
	if !strings.Contains(body, want) {
		t.Fatalf("metrics missing fixed unknown route %q:\n%s", want, body)
	}
}

func TestSlowRequestCancellationStopsWaitingAndBalancesGauge(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		config := serverTestConfig(FaultModeSlow)
		config.SlowDuration = 200 * time.Millisecond
		metrics := NewMetrics()
		handler := newHandler(config, metrics)

		requestContext, cancel := context.WithCancel(context.Background())
		defer cancel()
		request := httptest.NewRequestWithContext(requestContext, http.MethodGet, "/api/ping", nil)
		response := httptest.NewRecorder()
		done := make(chan struct{})
		start := time.Now()
		go func() {
			handler.ServeHTTP(response, request)
			close(done)
		}()

		synctest.Wait()
		if got := metrics.inFlight.Load(); got != 1 {
			t.Fatalf("in-flight gauge before cancellation = %d, want 1", got)
		}
		cancel()

		select {
		case <-done:
		case <-time.After(100 * time.Millisecond):
			t.Fatal("canceled slow request did not return promptly")
		}
		if elapsed := time.Since(start); elapsed >= config.SlowDuration {
			t.Fatalf("canceled request took %v, want less than %v", elapsed, config.SlowDuration)
		}
		if response.Code != 499 {
			t.Errorf("canceled response status = %d, want 499", response.Code)
		}

		metricsResponse := httptest.NewRecorder()
		metrics.Handler().ServeHTTP(metricsResponse, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		body := metricsResponse.Body.String()
		for _, want := range []string{
			`http_requests_total{route="/api/ping",method="GET",status="499"} 1`,
			`http_request_duration_seconds_count{route="/api/ping",method="GET"} 1`,
			`http_request_duration_seconds_bucket{route="/api/ping",method="GET",le="+Inf"} 1`,
			`http_in_flight_requests 0`,
		} {
			if !strings.Contains(body, want+"\n") {
				t.Errorf("metrics missing %q:\n%s", want, body)
			}
		}
	})
}

type shutdownTestListener struct {
	net.Listener
	closed chan struct{}
}

func (listener shutdownTestListener) Close() error {
	err := listener.Listener.Close()
	close(listener.closed)
	return err
}

func TestGracefulShutdownDrainsInFlightAndRejectsNewWork(t *testing.T) {
	config := serverTestConfig(FaultModeSlow)
	config.SlowDuration = 250 * time.Millisecond
	metrics := NewMetrics()
	listener, err := net.Listen("tcp", config.ListenAddress)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer listener.Close()
	shutdownListener := shutdownTestListener{Listener: listener, closed: make(chan struct{})}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type shutdownResult struct {
		err      error
		inFlight int64
	}
	serveDone := make(chan shutdownResult, 1)
	go func() {
		serveErr := serve(ctx, shutdownListener, config, metrics, slog.New(slog.NewJSONHandler(io.Discard, nil)))
		serveDone <- shutdownResult{err: serveErr, inFlight: metrics.inFlight.Load()}
	}()

	client := &http.Client{
		Transport: &http.Transport{DisableKeepAlives: true},
		Timeout:   time.Second,
	}
	address := listener.Addr().String()
	waitForServer(t, client, address)
	type requestResult struct {
		status int
		body   []byte
		err    error
	}
	requestDone := make(chan requestResult, 1)
	go func() {
		response, requestErr := client.Get("http://" + address + "/api/ping")
		if requestErr != nil {
			requestDone <- requestResult{err: requestErr}
			return
		}
		body, readErr := io.ReadAll(response.Body)
		response.Body.Close()
		requestDone <- requestResult{status: response.StatusCode, body: body, err: readErr}
	}()

	waitForInFlight(t, client, address, 1)
	cancel()

	select {
	case <-shutdownListener.closed:
	case <-time.After(time.Second):
		t.Fatal("shutdown did not close the listener")
	}
	if response, requestErr := client.Get("http://" + address + "/api/ping"); requestErr == nil {
		response.Body.Close()
		t.Fatal("new request was accepted after shutdown began")
	}

	select {
	case result := <-requestDone:
		if result.err != nil {
			t.Fatalf("in-flight request error = %v", result.err)
		}
		if result.status != http.StatusOK {
			t.Fatalf("in-flight request status = %d, want %d", result.status, http.StatusOK)
		}
		if !strings.Contains(string(result.body), `"fault_mode":"slow"`) {
			t.Fatalf("in-flight response body = %q, want complete slow response", result.body)
		}
	case <-time.After(time.Second):
		t.Fatal("in-flight request did not complete")
	}

	select {
	case result := <-serveDone:
		if result.err != nil {
			t.Fatalf("serve() error = %v, want nil", result.err)
		}
		if result.inFlight != 0 {
			t.Fatalf("in-flight gauge when serve returned = %d, want 0", result.inFlight)
		}
	case <-time.After(time.Second):
		t.Fatal("serve() did not return")
	}
}

func TestGracefulShutdownReturnsTimeoutError(t *testing.T) {
	config := serverTestConfig(FaultModeSlow)
	config.SlowDuration = 100 * time.Millisecond
	config.ShutdownTimeout = 10 * time.Millisecond
	metrics := NewMetrics()
	listener, err := net.Listen("tcp", config.ListenAddress)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- serve(ctx, listener, config, metrics, slog.New(slog.NewJSONHandler(io.Discard, nil)))
	}()

	client := &http.Client{Timeout: time.Second}
	waitForServer(t, client, listener.Addr().String())
	requestDone := make(chan struct {
		response *http.Response
		body     []byte
		err      error
	}, 1)
	go func() {
		response, requestErr := client.Get("http://" + listener.Addr().String() + "/api/ping")
		if requestErr != nil {
			requestDone <- struct {
				response *http.Response
				body     []byte
				err      error
			}{err: requestErr}
			return
		}
		body, readErr := io.ReadAll(response.Body)
		response.Body.Close()
		requestDone <- struct {
			response *http.Response
			body     []byte
			err      error
		}{response: response, body: body, err: readErr}
	}()

	waitForInFlight(t, client, listener.Addr().String(), 1)
	cancel()

	select {
	case serveErr := <-serveDone:
		if !errors.Is(serveErr, context.DeadlineExceeded) {
			t.Fatalf("serve() error = %v, want context.DeadlineExceeded", serveErr)
		}
	case <-time.After(time.Second):
		t.Fatal("serve() did not return after shutdown timeout")
	}

	select {
	case result := <-requestDone:
		if result.err != nil {
			t.Fatalf("in-flight request error = %v", result.err)
		}
		if result.response.StatusCode != http.StatusOK {
			t.Fatalf("in-flight response status = %d, want %d", result.response.StatusCode, http.StatusOK)
		}
		if !strings.Contains(string(result.body), `"fault_mode":"slow"`) {
			t.Fatalf("in-flight response body = %q, want complete slow response", result.body)
		}
	case <-time.After(time.Second):
		t.Fatal("in-flight request did not finish after timeout return")
	}
}

func TestSignalProcessHelper(t *testing.T) {
	if os.Getenv("DEPLOYPULSE_SIGNAL_HELPER") != "1" {
		return
	}

	metrics := NewMetrics()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fmt.Printf("LISTEN_ERROR %v\n", err)
		return
	}
	defer listener.Close()

	fmt.Printf("READY %s\n", listener.Addr().String())
	err = run(
		os.Getenv,
		func(string, string) (net.Listener, error) {
			return listener, nil
		},
		metrics,
		slog.New(slog.NewJSONHandler(os.Stdout, nil)),
	)
	fmt.Printf("FINAL_IN_FLIGHT %d\n", metrics.inFlight.Load())
	if err != nil {
		fmt.Printf("SERVE_ERROR %v\n", err)
	}
}

func TestSignalLifecycle(t *testing.T) {
	for _, signalValue := range []os.Signal{syscall.SIGTERM, os.Interrupt} {
		t.Run(signalValue.String(), func(t *testing.T) {
			commandContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			command := exec.CommandContext(commandContext, os.Args[0], "-test.run=TestSignalProcessHelper")
			command.Env = append(
				os.Environ(),
				"DEPLOYPULSE_SIGNAL_HELPER=1",
				"FAULT_MODE=slow",
				"DEMO_SLOW_DURATION=500ms",
				"APP_SHUTDOWN_TIMEOUT=1s",
			)
			output, input, err := os.Pipe()
			if err != nil {
				t.Fatalf("create output pipe: %v", err)
			}
			defer output.Close()
			command.Stdout = input
			command.Stderr = io.Discard
			if err := command.Start(); err != nil {
				input.Close()
				t.Fatalf("start helper: %v", err)
			}
			input.Close()

			reader := bufio.NewReader(output)
			readyLine := make(chan string, 1)
			go func() {
				line, readErr := reader.ReadString('\n')
				if readErr != nil {
					readyLine <- "READ_ERROR " + readErr.Error()
					return
				}
				readyLine <- line
			}()

			var line string
			select {
			case line = <-readyLine:
			case <-time.After(time.Second):
				_ = command.Process.Kill()
				t.Fatal("helper did not become ready")
			}
			if !strings.HasPrefix(line, "READY ") {
				_ = command.Process.Kill()
				t.Fatalf("helper readiness = %q", line)
			}
			address := strings.TrimSpace(strings.TrimPrefix(line, "READY "))

			client := &http.Client{Timeout: time.Second}
			requestDone := make(chan struct {
				status int
				body   []byte
				err    error
			}, 1)
			go func() {
				response, requestErr := client.Get("http://" + address + "/api/ping")
				if requestErr != nil {
					requestDone <- struct {
						status int
						body   []byte
						err    error
					}{err: requestErr}
					return
				}
				body, readErr := io.ReadAll(response.Body)
				response.Body.Close()
				requestDone <- struct {
					status int
					body   []byte
					err    error
				}{status: response.StatusCode, body: body, err: readErr}
			}()
			waitForInFlight(t, client, address, 1)

			if err := command.Process.Signal(signalValue); err != nil {
				t.Fatalf("send %s: %v", signalValue, err)
			}

			waitErr := command.Wait()
			if waitErr != nil {
				t.Fatalf("helper exit error = %v", waitErr)
			}
			select {
			case result := <-requestDone:
				if result.err != nil {
					t.Fatalf("in-flight request error = %v", result.err)
				}
				if result.status != http.StatusOK {
					t.Fatalf("in-flight status = %d, want %d", result.status, http.StatusOK)
				}
				if !strings.Contains(string(result.body), `"fault_mode":"slow"`) {
					t.Fatalf("in-flight response body = %q, want complete slow response", result.body)
				}
			case <-time.After(time.Second):
				t.Fatal("in-flight request did not finish")
			}

			remaining, readErr := io.ReadAll(reader)
			if readErr != nil {
				t.Fatalf("read helper output: %v", readErr)
			}
			outputLines := strings.Split(string(remaining), "\n")
			hasShutdownRecord := false
			hasFinalZero := false
			for _, outputLine := range outputLines {
				if strings.Contains(outputLine, `"msg":"server_shutdown"`) &&
					strings.Contains(outputLine, `"in_flight":0`) {
					hasShutdownRecord = true
				}
				if outputLine == "FINAL_IN_FLIGHT 0" {
					hasFinalZero = true
				}
			}
			if !hasShutdownRecord {
				t.Fatalf("helper output has no successful shutdown record:\n%s", remaining)
			}
			if !hasFinalZero {
				t.Fatalf("helper output has no final zero in-flight gauge:\n%s", remaining)
			}
		})
	}
}

func waitForServer(t *testing.T, client *http.Client, address string) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		response, err := client.Get("http://" + address + "/healthz")
		if err == nil {
			response.Body.Close()
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("server at %s did not become ready", address)
}

func waitForInFlight(t *testing.T, client *http.Client, address string, want int) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	wantGauge := fmt.Sprintf("http_in_flight_requests %d\n", want)
	for time.Now().Before(deadline) {
		response, err := client.Get("http://" + address + "/metrics")
		if err == nil {
			body, readErr := io.ReadAll(response.Body)
			response.Body.Close()
			if readErr == nil && strings.Contains(string(body), wantGauge) {
				return
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("server at %s did not report in-flight gauge %d", address, want)
}

func dialListener(t *testing.T, address string) net.Conn {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		connection, err := net.Dial("tcp", address)
		if err == nil {
			return connection
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("listener at %s did not accept connections", address)
	return nil
}

func TestPingBoundedDelayQuery(t *testing.T) {
	metrics := NewMetrics()
	handler := newHandler(serverTestConfig(FaultModeNone), metrics)

	start := time.Now()
	okResp := httptest.NewRecorder()
	handler.ServeHTTP(okResp, httptest.NewRequest(http.MethodGet, "/api/ping?delay_ms=25", nil))
	if okResp.Code != http.StatusOK {
		t.Fatalf("valid delay_ms status = %d, want 200", okResp.Code)
	}
	if elapsed := time.Since(start); elapsed < 20*time.Millisecond {
		t.Fatalf("valid delay_ms elapsed = %v, want >= 20ms", elapsed)
	}

	cancelCtx, cancel := context.WithCancel(context.Background())
	cancelReq := httptest.NewRequest(http.MethodGet, "/api/ping?delay_ms=5000", nil).WithContext(cancelCtx)
	cancelResp := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		handler.ServeHTTP(cancelResp, cancelReq)
	}()
	time.Sleep(15 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("canceled delay_ms request did not stop")
	}
	if cancelResp.Code != clientClosedRequestStatus {
		t.Fatalf("canceled delay_ms status = %d, want %d", cancelResp.Code, clientClosedRequestStatus)
	}

	for _, raw := range []string{"-1", "20001", "abc", "1.5"} {
		resp := httptest.NewRecorder()
		handler.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/api/ping?delay_ms="+raw, nil))
		if resp.Code != http.StatusBadRequest {
			t.Fatalf("delay_ms=%q status = %d, want 400", raw, resp.Code)
		}
	}
}

func TestSlowRouteIsBoundedCountedAndIndependentOfFaultMode(t *testing.T) {
	tests := []struct {
		name        string
		mode        FaultMode
		query       string
		wantStatus  int
		wantElapsed time.Duration
	}{
		{name: "none delay", mode: FaultModeNone, query: "?delay_ms=25", wantStatus: http.StatusOK, wantElapsed: 20 * time.Millisecond},
		{name: "zero delay", mode: FaultModeNone, query: "?delay_ms=0", wantStatus: http.StatusOK},
		{name: "no query", mode: FaultModeNone, query: "", wantStatus: http.StatusOK},
		{name: "fault mode slow is independent", mode: FaultModeSlow, query: "?delay_ms=5", wantStatus: http.StatusOK},
		{name: "fault mode error_5xx is independent", mode: FaultModeError5xx, query: "?delay_ms=5", wantStatus: http.StatusOK},
		{name: "fault mode probe_fail is independent", mode: FaultModeProbeFail, query: "?delay_ms=5", wantStatus: http.StatusOK},
		{name: "overflow", mode: FaultModeNone, query: "?delay_ms=20001", wantStatus: http.StatusBadRequest},
		{name: "negative", mode: FaultModeNone, query: "?delay_ms=-1", wantStatus: http.StatusBadRequest},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			handler := newHandler(serverTestConfig(test.mode), NewMetrics())
			start := time.Now()
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/slow"+test.query, nil))
			if response.Code != test.wantStatus {
				t.Fatalf("status = %d, want %d", response.Code, test.wantStatus)
			}
			if test.wantElapsed > 0 && time.Since(start) < test.wantElapsed {
				t.Fatalf("elapsed = %v, want >= %v", time.Since(start), test.wantElapsed)
			}
		})
	}
}

func TestSlowRouteRecordsFixedMetricRouteAndInFlight(t *testing.T) {
	metrics := NewMetrics()
	handler := newHandler(serverTestConfig(FaultModeNone), metrics)
	request := httptest.NewRequest(http.MethodGet, "/api/slow?delay_ms=5", nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		handler.ServeHTTP(httptest.NewRecorder(), request)
	}()
	waitForGauge(t, metrics, 1)
	metricsResponse := httptest.NewRecorder()
	handler.ServeHTTP(metricsResponse, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if !strings.Contains(metricsResponse.Body.String(), "http_in_flight_requests 1") {
		t.Fatalf("metrics missing in-flight count while /api/slow is running:\n%s", metricsResponse.Body.String())
	}
	<-done
	waitForGauge(t, metrics, 0)
	final := httptest.NewRecorder()
	handler.ServeHTTP(final, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if !strings.Contains(final.Body.String(), `route="/api/slow"`) {
		t.Fatalf("metrics missing fixed /api/slow route label after completion:\n%s", final.Body.String())
	}
}

func waitForGauge(t *testing.T, metrics *Metrics, want int64) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if metrics.inFlight.Load() == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("in-flight gauge = %d, want %d", metrics.inFlight.Load(), want)
}
