package client

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/moshe-233/DeployPulse/internal/wire"
)

func TestHTTPClientSendsBearerAndDecodesAdmission(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/services/demo/deployments" {
			t.Fatalf("request = %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer secret" {
			t.Fatalf("authorization = %q", r.Header.Get("Authorization"))
		}
		var request wire.DeployRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatal(err)
		}
		if request.Version != "v1.2.3" {
			t.Fatalf("version = %q", request.Version)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(wire.AdmissionResponse{Outcome: "accepted"})
	}))
	defer server.Close()

	client, err := NewHTTP(Options{Endpoint: server.URL, Token: "secret", Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	response, err := client.Deploy(context.Background(), "demo", wire.DeployRequest{Version: "v1.2.3"})
	if err != nil {
		t.Fatal(err)
	}
	if response.Outcome != "accepted" {
		t.Fatalf("outcome = %q", response.Outcome)
	}
}

func TestHTTPClientReturnsTypedServerErrorWithoutRetry(t *testing.T) {
	var calls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusLocked)
		_ = json.NewEncoder(w).Encode(wire.ErrorResponse{Error: wire.ErrorDetail{Code: "circuit_open", Message: "open", RequestID: "req_1"}})
	}))
	defer server.Close()

	client, err := NewHTTP(Options{Endpoint: server.URL, Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.Deploy(context.Background(), "demo", wire.DeployRequest{Version: "v1"})
	if err == nil {
		t.Fatal("Deploy unexpectedly succeeded")
	}
	var serverError *ServerError
	if !errors.As(err, &serverError) || serverError.Code != "circuit_open" || serverError.StatusCode != http.StatusLocked {
		t.Fatalf("error = %T %v", err, err)
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1", calls)
	}
}

func TestHTTPClientAppliesPerCallTimeoutAndReportContentType(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/deployments/d_11111111111111111111111111111111/report" {
			t.Fatalf("path = %q", r.URL.Path)
		}
		if r.Header.Get("Accept") != "text/markdown" {
			t.Fatalf("accept = %q", r.Header.Get("Accept"))
		}
		w.Header().Set("Content-Type", "text/markdown")
		_, _ = io.WriteString(w, "# report\n")
	}))
	defer server.Close()

	client, err := NewHTTP(Options{Endpoint: server.URL, Timeout: 100 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	body, err := client.Report(context.Background(), "d_11111111111111111111111111111111", true)
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	data, err := io.ReadAll(body)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "# report\n" {
		t.Fatalf("body = %q", data)
	}

	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(50 * time.Millisecond)
	}))
	defer slow.Close()
	client, err = NewHTTP(Options{Endpoint: slow.URL, Timeout: 5 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.Status(context.Background(), "demo")
	if err == nil || !strings.Contains(err.Error(), "deadline") {
		t.Fatalf("timeout error = %v", err)
	}
}
