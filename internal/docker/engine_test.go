package docker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestNewNegotiatesAgainstSuppliedHost(t *testing.T) {
	const negotiatedAPI = "1.56"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/_ping":
			w.Header().Set("API-Version", negotiatedAPI)
			w.WriteHeader(http.StatusOK)
		case "/version", "/v1.56/version":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Version":"29.9.3","ApiVersion":"1.56","MinAPIVersion":"1.24"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	adapter, err := New(context.Background(), server.URL)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	defer func() {
		if err := adapter.Close(); err != nil {
			t.Errorf("Close() error = %v", err)
		}
	}()

	got, err := adapter.Ping(context.Background())
	if err != nil {
		t.Fatalf("Ping() error = %v", err)
	}
	if got != negotiatedAPI {
		t.Fatalf("Ping() API version = %q, want %q", got, negotiatedAPI)
	}
}

func TestNewIgnoresDockerAPIVersionEnvironment(t *testing.T) {
	t.Setenv("DOCKER_API_VERSION", "9.99")

	const negotiatedAPI = "1.56"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/_ping" {
			w.Header().Set("API-Version", negotiatedAPI)
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.URL.Path == "/version" || r.URL.Path == "/v1.56/version" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Version":"29.9.3","ApiVersion":"1.56"}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	adapter, err := New(context.Background(), server.URL)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	defer adapter.Close()

	got, err := adapter.Ping(context.Background())
	if err != nil {
		t.Fatalf("Ping() error = %v", err)
	}
	if got != negotiatedAPI {
		t.Fatalf("Ping() API version = %q, want %q despite DOCKER_API_VERSION", got, negotiatedAPI)
	}
}

func TestNewRejectsNilContextAndEmptyHost(t *testing.T) {
	if _, err := New(nil, "tcp://example.invalid:2375"); err == nil {
		t.Fatal("New(nil, host) returned nil error")
	}
	if _, err := New(context.Background(), ""); err == nil {
		t.Fatal("New(ctx, empty host) returned nil error")
	}
}
