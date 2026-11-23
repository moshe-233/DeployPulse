package docker

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/client"
	"github.com/moshe-233/DeployPulse/internal/domain"
)

const testImageDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestEnsureNetworkInspectsExistingNetwork(t *testing.T) {
	adapter, requests := newHTTPAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/networks/deploypulse" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, `{"Id":"network-id","Name":"deploypulse","Driver":"bridge"}`)
	})
	defer adapter.Close()

	got, err := adapter.EnsureNetwork(context.Background(), "deploypulse")
	if err != nil {
		t.Fatalf("EnsureNetwork() error = %v", err)
	}
	if got != (Network{ID: "network-id", Name: "deploypulse"}) {
		t.Fatalf("EnsureNetwork() = %#v", got)
	}
	for {
		if got := <-requests; got == "GET /v1.57/networks/deploypulse" || got == "GET /networks/deploypulse" {
			break
		}
	}
}

func TestEnsureNetworkCreatesMissingLocalBridgeAndRemoveNetwork(t *testing.T) {
	adapter, requests := newHTTPAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/networks/deploypulse":
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"message":"network not found"}`)
		case r.Method == http.MethodPost && r.URL.Path == "/networks/create":
			var request struct {
				Name   string `json:"Name"`
				Driver string `json:"Driver"`
				Scope  string `json:"Scope"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Errorf("decode network create request: %v", err)
			} else if request.Name != "deploypulse" || request.Driver != "bridge" || request.Scope != "local" {
				t.Errorf("network create request = %#v", request)
			}
			_, _ = io.WriteString(w, `{"Id":"created-id"}`)
		case r.Method == http.MethodDelete && r.URL.Path == "/networks/created-id":
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	})
	defer adapter.Close()

	got, err := adapter.EnsureNetwork(context.Background(), "deploypulse")
	if err != nil {
		t.Fatalf("EnsureNetwork() error = %v", err)
	}
	if got != (Network{ID: "created-id", Name: "deploypulse"}) {
		t.Fatalf("EnsureNetwork() = %#v", got)
	}
	if err := adapter.RemoveNetwork(context.Background(), got.ID); err != nil {
		t.Fatalf("RemoveNetwork() error = %v", err)
	}
	_ = requests
}

func TestBuildDrainsNormalJSONAndReturnsVerifiedDigestWithoutClosingContext(t *testing.T) {
	adapter, _ := newHTTPAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/build":
			if got := r.URL.Query().Get("dockerfile"); got != "Dockerfile.release" {
				t.Errorf("Dockerfile query = %q", got)
			}
			if got := r.URL.Query().Get("t"); got != "registry/app:release" {
				t.Errorf("tag query = %q", got)
			}
			_, _ = io.WriteString(w, `{"stream":"Step 1/1\n"}`+"\n")
		case r.Method == http.MethodGet && r.URL.Path == "/images/registry/app:release/json":
			_, _ = io.WriteString(w, `{"Id":"`+testImageDigest+`"}`)
		default:
			http.NotFound(w, r)
		}
	})
	defer adapter.Close()
	input := &closeTrackingReader{Reader: strings.NewReader("build context")}

	got, err := adapter.Build(context.Background(), BuildSpec{
		Context:    input,
		Dockerfile: "Dockerfile.release",
		Tag:        "registry/app:release",
		Labels:     map[string]string{"deploypulse.service": "app"},
	})
	if err != nil {
		t.Fatalf("Build() error = %v", err)
	}
	if got != (domain.Artifact{ImageTag: "registry/app:release", ImageSHA256: testImageDigest}) {
		t.Fatalf("Build() = %#v", got)
	}
	if input.closed {
		t.Fatal("Build() closed caller-owned context")
	}
}

func TestBuildReturnsDockerErrorFrameEvenWithSuccessfulHTTP(t *testing.T) {
	adapter, _ := newHTTPAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/build" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, `{"stream":"Step 1/1\n"}`+"\n"+`{"error":"build failed","errorDetail":{"message":"compiler failed"}}`+"\n")
	})
	defer adapter.Close()

	_, err := adapter.Build(context.Background(), BuildSpec{Context: bytes.NewReader(nil), Tag: "app:bad"})
	if err == nil || !strings.Contains(err.Error(), "build failed") || !strings.Contains(err.Error(), "compiler failed") {
		t.Fatalf("Build() error = %v, want Docker error frame", err)
	}
}

func TestInspectImageReturnsTagAndDigestAndRejectsInvalidDigest(t *testing.T) {
	adapter, _ := newHTTPAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/images/app:valid/json" {
			_, _ = io.WriteString(w, `{"Id":"`+testImageDigest+`"}`)
			return
		}
		if r.URL.Path == "/images/app:invalid/json" {
			_, _ = io.WriteString(w, `{"Id":"sha256:bad"}`)
			return
		}
		http.NotFound(w, r)
	})
	defer adapter.Close()

	got, err := adapter.InspectImage(context.Background(), "app:valid")
	if err != nil {
		t.Fatalf("InspectImage(valid) error = %v", err)
	}
	if got != (domain.Artifact{ImageTag: "app:valid", ImageSHA256: testImageDigest}) {
		t.Fatalf("InspectImage(valid) = %#v", got)
	}
	if _, err := adapter.InspectImage(context.Background(), "app:invalid"); err == nil {
		t.Fatal("InspectImage(invalid) returned nil error")
	}
}

type closeTrackingReader struct {
	io.Reader
	closed bool
}

func (r *closeTrackingReader) Close() error {
	r.closed = true
	return nil
}

func newHTTPAdapter(t *testing.T, handler http.HandlerFunc) (*Adapter, <-chan string) {
	t.Helper()
	requests := make(chan string, 16)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handledPath := strings.TrimPrefix(r.URL.Path, "/v1.57")
		query := r.URL.RawQuery
		if query != "" {
			query = "?" + query
		}
		requests <- r.Method + " " + r.URL.Path + query
		copy := r.Clone(r.Context())
		copy.URL.Path = handledPath
		handler(w, copy)
	}))
	t.Cleanup(server.Close)
	apiClient, err := client.New(client.WithHost(server.URL))
	if err != nil {
		t.Fatalf("client.New() error = %v", err)
	}
	return &Adapter{client: apiClient}, requests
}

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
