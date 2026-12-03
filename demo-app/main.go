package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"
)

const clientClosedRequestStatus = 499

type responseWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (w *responseWriter) WriteHeader(status int) {
	if w.wroteHeader {
		return
	}
	w.status = status
	w.wroteHeader = true
	w.ResponseWriter.WriteHeader(status)
}

func (w *responseWriter) Write(body []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(body)
}

func (w *responseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

type identityResponse struct {
	Service   string `json:"service"`
	Version   string `json:"version"`
	Slot      string `json:"slot"`
	FaultMode string `json:"fault_mode"`
	Message   string `json:"message,omitempty"`
}

func newHandler(config Config, metrics *Metrics) http.Handler {
	if metrics == nil {
		metrics = NewMetrics()
	}
	return newHandlerWithAllocator(config, metrics, allocateOOMMemory)
}

func newHandlerWithAllocator(config Config, metrics *Metrics, oomAllocator func()) http.Handler {
	var oomAttempted atomic.Bool
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		start := time.Now()
		route := metricRoute(request.URL.Path)
		recordingWriter := &responseWriter{ResponseWriter: writer}

		if (request.URL.Path == "/api/ping" || request.URL.Path == "/api/slow") && request.Method == http.MethodGet {
			release := metrics.BeginBusinessRequest()
			defer release()
		}

		switch {
		case request.Method != http.MethodGet:
			recordingWriter.Header().Set("Allow", http.MethodGet)
			writeJSON(recordingWriter, http.StatusMethodNotAllowed, config, "method not allowed")
		case request.URL.Path == "/healthz":
			status := http.StatusOK
			if config.FaultMode == FaultModeProbeFail {
				status = http.StatusServiceUnavailable
			}
			writeJSON(recordingWriter, status, config, "")
		case request.URL.Path == "/api/ping":
			handlePing(recordingWriter, request, config, oomAllocator, &oomAttempted)
		case request.URL.Path == "/api/slow":
			handleSlow(recordingWriter, request, config)
		case request.URL.Path == "/metrics":
			metrics.Handler().ServeHTTP(recordingWriter, request)
		default:
			writeJSON(recordingWriter, http.StatusNotFound, config, "not found")
		}

		status := recordingWriter.status
		if status == 0 {
			status = http.StatusOK
		}
		metrics.Observe(route, request.Method, status, time.Since(start))
	})
}

func metricRoute(path string) string {
	switch path {
	case "/healthz", "/api/ping", "/api/slow", "/metrics":
		return path
	default:
		return "unknown"
	}
}

func parseDelay(request *http.Request) (time.Duration, error) {
	rawDelay := request.URL.Query().Get("delay_ms")
	if rawDelay == "" {
		return 0, nil
	}
	delayMS, err := strconv.Atoi(rawDelay)
	if err != nil || delayMS < 0 || delayMS > 20000 {
		return 0, errors.New("delay_ms must be an integer between 0 and 20000")
	}
	return time.Duration(delayMS) * time.Millisecond, nil
}

// handleSlow serves the S1 bounded slow-request route. It is deliberately
// independent of FAULT_MODE so that zero-502 flood tests never collide with
// observing P99 alerts on /api/ping.
func handleSlow(writer http.ResponseWriter, request *http.Request, config Config) {
	delay, err := parseDelay(request)
	if err != nil {
		writeJSON(writer, http.StatusBadRequest, config, err.Error())
		return
	}
	if delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-request.Context().Done():
			writeJSON(writer, clientClosedRequestStatus, config, "request canceled")
			return
		}
	}
	writeJSON(writer, http.StatusOK, config, "")
}

func handlePing(writer http.ResponseWriter, request *http.Request, config Config, oomAllocator func(), oomAttempted *atomic.Bool) {
	requestedDelay, err := parseDelay(request)
	if err != nil {
		writeJSON(writer, http.StatusBadRequest, config, err.Error())
		return
	}

	switch config.FaultMode {
	case FaultModeSlow:
		timer := time.NewTimer(config.SlowDuration)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-request.Context().Done():
			writeJSON(writer, clientClosedRequestStatus, config, "request canceled")
			return
		}
	case FaultModeError5xx:
		writeJSON(writer, http.StatusInternalServerError, config, "injected server error")
		return
	case FaultModeOOM:
		if !oomAttempted.CompareAndSwap(false, true) {
			writeJSON(writer, http.StatusInternalServerError, config, "OOM injection already started")
			return
		}
		oomAllocator()
		writeJSON(writer, http.StatusInternalServerError, config, "OOM injection failed: allocation completed without an OOM kill")
		return
	default:
		if requestedDelay > 0 {
			timer := time.NewTimer(requestedDelay)
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-request.Context().Done():
				writeJSON(writer, clientClosedRequestStatus, config, "request canceled")
				return
			}
		}
	}

	writeJSON(writer, http.StatusOK, config, "")
}

func writeJSON(writer http.ResponseWriter, status int, config Config, message string) {
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(status)
	body := identityResponse{
		Service:   config.Service,
		Version:   config.Version,
		Slot:      config.Slot,
		FaultMode: string(config.FaultMode),
		Message:   message,
	}
	if err := json.NewEncoder(writer).Encode(body); err != nil {
		slog.Warn("write_json_response_failed", "error", err)
	}
}

func allocateOOMMemory() {
	const (
		blockSize  = 1 << 20
		blockCount = 40
	)

	pageSize := os.Getpagesize()
	blocks := make([][]byte, 0, blockCount)
	for blockIndex := 0; blockIndex < blockCount; blockIndex++ {
		block := make([]byte, blockSize)
		for offset := 0; offset < len(block); offset += pageSize {
			block[offset] = byte(blockIndex)
		}
		blocks = append(blocks, block)
		time.Sleep(time.Millisecond)
	}
	runtime.KeepAlive(blocks)
}

func serve(ctx context.Context, listener net.Listener, config Config, metrics *Metrics, logger *slog.Logger) error {
	if logger == nil {
		logger = slog.New(slog.NewJSONHandler(io.Discard, nil))
	}
	if metrics == nil {
		metrics = NewMetrics()
	}

	server := &http.Server{
		Handler:                      newHandler(config, metrics),
		DisableGeneralOptionsHandler: true,
	}
	logger.Info("server_start", "address", listener.Addr().String())

	serveDone := make(chan error, 1)
	go func() {
		serveDone <- server.Serve(listener)
	}()

	select {
	case err := <-serveDone:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		if err != nil {
			logger.Error("server_error", "error", err)
		}
		return err
	case <-ctx.Done():
		logger.Info("signal_received", "reason", ctx.Err())
	}

	shutdownStart := time.Now()
	shutdownContext, cancel := context.WithTimeout(context.Background(), config.ShutdownTimeout)
	defer cancel()
	shutdownErr := server.Shutdown(shutdownContext)
	shutdownDuration := time.Since(shutdownStart)
	inFlight := metrics.inFlight.Load()
	logger.Info(
		"server_shutdown",
		"duration", shutdownDuration,
		"in_flight", inFlight,
	)

	serveErr := <-serveDone
	if shutdownErr != nil {
		logger.Error(
			"server_shutdown_error",
			"error", shutdownErr,
			"duration", shutdownDuration,
			"in_flight", inFlight,
		)
		return fmt.Errorf("server shutdown: %w", shutdownErr)
	}
	if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
		return serveErr
	}
	return nil
}

func run(
	getenv func(string) string,
	listen func(string, string) (net.Listener, error),
	metrics *Metrics,
	logger *slog.Logger,
) error {
	if logger == nil {
		logger = slog.New(slog.NewJSONHandler(io.Discard, nil))
	}

	config, err := LoadConfig(getenv)
	if err != nil {
		logger.Error("load_config_failed", "error", err)
		return err
	}

	listener, err := listen("tcp", config.ListenAddress)
	if err != nil {
		logger.Error("listen_failed", "address", config.ListenAddress, "error", err)
		return err
	}
	defer listener.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	return serve(ctx, listener, config, metrics, logger)
}

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := run(os.Getenv, net.Listen, NewMetrics(), logger); err != nil {
		logger.Error("server_exit", "error", err)
		os.Exit(1)
	}
}
