package docker

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/client"
)

func TestNewNegotiatesAgainstSuppliedHost(t *testing.T) {
	const negotiatedAPI = "1.56"
	var requests []string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.URL.Path)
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

	wantRequests := []string{"HEAD /_ping", "GET /v1.56/version"}
	if len(requests) != len(wantRequests) {
		t.Fatalf("SDK request sequence = %v, want %v", requests, wantRequests)
	}
	for i := range wantRequests {
		if requests[i] != wantRequests[i] {
			t.Fatalf("SDK request %d = %q, want %q; full sequence %v", i, requests[i], wantRequests[i], requests)
		}
	}

	got, err := adapter.Ping(context.Background())
	if err != nil {
		t.Fatalf("Ping() error = %v", err)
	}
	if got != negotiatedAPI {
		t.Fatalf("Ping() API version = %q, want %q", got, negotiatedAPI)
	}
}

func TestAdapterCloseClosesSDKIdleConnection(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/_ping" {
			w.Header().Set("API-Version", "1.56")
			w.WriteHeader(http.StatusOK)
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	adapter, closed := newTestAdapterWithTrackedTransport(t, server.URL)
	if _, err := adapter.Ping(context.Background()); err != nil {
		t.Fatalf("Ping() error = %v", err)
	}
	if err := adapter.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("Adapter.Close() did not close the SDK-owned idle connection")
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

type trackedConn struct {
	net.Conn
	onClose func()
	once    sync.Once
}

func (c *trackedConn) Close() error {
	c.once.Do(c.onClose)
	return c.Conn.Close()
}

func newTestAdapterWithTrackedTransport(t *testing.T, host string) (*Adapter, <-chan struct{}) {
	t.Helper()

	closed := make(chan struct{})
	var closeOnce sync.Once
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			conn, err := (&net.Dialer{}).DialContext(ctx, network, address)
			if err != nil {
				return nil, err
			}
			return &trackedConn{
				Conn: conn,
				onClose: func() {
					closeOnce.Do(func() { close(closed) })
				},
			}, nil
		},
	}
	apiClient, err := client.New(
		client.WithHost(host),
		client.WithHTTPClient(&http.Client{Transport: transport}),
	)
	if err != nil {
		t.Fatalf("client.New() error = %v", err)
	}
	return &Adapter{client: apiClient}, closed
}
