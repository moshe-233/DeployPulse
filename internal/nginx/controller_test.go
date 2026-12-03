package nginx

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moshe-233/DeployPulse/internal/docker"
	"github.com/moshe-233/DeployPulse/internal/domain"
)

type controllerTestEngine struct {
	mu          sync.Mutex
	execResults map[string]docker.ExecResult
	commands    [][]string
	signalCount int
	inspect     docker.Container
	inspectSeq  []docker.Container
	workerSeq   []string
	workerIndex int
}

func (e *controllerTestEngine) Ping(context.Context) (string, error) { return "", errors.New("unused") }
func (e *controllerTestEngine) EnsureNetwork(context.Context, string) (docker.Network, error) {
	return docker.Network{}, errors.New("unused")
}
func (e *controllerTestEngine) InspectNetwork(context.Context, string) (docker.Network, error) {
	return docker.Network{}, errors.New("unused")
}
func (e *controllerTestEngine) RemoveNetwork(context.Context, string) error {
	return errors.New("unused")
}
func (e *controllerTestEngine) Build(context.Context, docker.BuildSpec) (domain.Artifact, error) {
	return domain.Artifact{}, errors.New("unused")
}
func (e *controllerTestEngine) InspectImage(context.Context, string) (domain.Artifact, error) {
	return domain.Artifact{}, errors.New("unused")
}
func (e *controllerTestEngine) Create(context.Context, docker.ContainerSpec) (docker.Container, error) {
	return docker.Container{}, errors.New("unused")
}
func (e *controllerTestEngine) Start(context.Context, string) error { return errors.New("unused") }
func (e *controllerTestEngine) Inspect(context.Context, string) (docker.Container, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.inspectSeq) > 0 {
		value := e.inspectSeq[0]
		e.inspectSeq = e.inspectSeq[1:]
		return value, nil
	}
	return e.inspect, nil
}
func (e *controllerTestEngine) ListManaged(context.Context, string) ([]docker.Container, error) {
	return nil, errors.New("unused")
}
func (e *controllerTestEngine) SignalTERM(context.Context, string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.signalCount++
	return nil
}
func (e *controllerTestEngine) WaitExited(context.Context, string) (int, error) { return 0, nil }
func (e *controllerTestEngine) Remove(context.Context, string, string) error    { return nil }
func (e *controllerTestEngine) Exec(_ context.Context, containerID string, command []string) (docker.ExecResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.commands = append(e.commands, append([]string(nil), command...))
	if result, ok := e.execResults[strings.Join(command, "\x00")]; ok {
		return result, nil
	}
	if len(command) == 3 && command[2] == workerProbe {
		if len(e.workerSeq) > 0 {
			index := e.workerIndex
			if index >= len(e.workerSeq) {
				index = len(e.workerSeq) - 1
			}
			e.workerIndex++
			return docker.ExecResult{Stdout: []byte(e.workerSeq[index])}, nil
		}
		return docker.ExecResult{Stdout: []byte("10:123")}, nil
	}
	if containerID == "nginx" {
		return docker.ExecResult{ExitCode: 1}, nil
	}
	return docker.ExecResult{}, nil
}
func (e *controllerTestEngine) Logs(context.Context, string, int) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("")), nil
}
func (e *controllerTestEngine) Stats(context.Context, string) (docker.Stats, error) {
	return docker.Stats{}, errors.New("unused")
}
func (e *controllerTestEngine) Events(context.Context, time.Time) (docker.EventStream, error) {
	return nil, errors.New("unused")
}

func newControllerTest(t *testing.T, engine *controllerTestEngine, root string) Controller {
	t.Helper()
	controller, err := New(engine, Options{
		HostConfigDir:      root,
		ContainerConfigDir: "/etc/nginx/generated",
		NginxContainer:     "nginx",
		TrafficURL:         "http://127.0.0.1:1/api/ping",
		DrainTimeout:       10 * time.Millisecond,
		PollInterval:       time.Millisecond,
		HTTPClient:         http.DefaultClient,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return controller
}

func TestChangePrepareWritesMetadataBackupAndRevision(t *testing.T) {
	root := t.TempDir()
	live := filepath.Join(root, "nginx.conf")
	if err := os.WriteFile(live, []byte("worker_processes auto;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	engine := &controllerTestEngine{execResults: map[string]docker.ExecResult{}}
	controller := newControllerTest(t, engine, root)

	change, err := controller.BeginChange(context.Background(), "payments")
	if err != nil {
		t.Fatal(err)
	}
	defer change.Close()
	candidate, err := change.Prepare(context.Background(), Upstream{
		Identity:    domain.Identity{Service: "payments", DeployID: "d_123", Version: "v2", Slot: domain.Green},
		ContainerID: "container-2",
		Address:     "172.30.0.8:8080",
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	data, err := os.ReadFile(candidate.Path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	for _, want := range []string{"deploy_id=d_123", "version=v2", "slot=green", "172.30.0.8:8080"} {
		if !strings.Contains(text, want) {
			t.Fatalf("candidate missing %q: %s", want, text)
		}
	}
	if candidate.BackupPath == "" || candidate.Revision == "" || candidate.PreviousRevision == "" {
		t.Fatalf("candidate metadata incomplete: %+v", candidate)
	}
	if _, err := os.Stat(candidate.BackupPath); err != nil {
		t.Fatalf("backup missing: %v", err)
	}
	liveAfter, err := os.ReadFile(live)
	if err != nil {
		t.Fatal(err)
	}
	if string(liveAfter) != "worker_processes auto;\n" {
		t.Fatalf("Prepare replaced live config: %q", liveAfter)
	}
}

func TestRenderedConfigKeepsDefaultReadinessServer(t *testing.T) {
	config := string(renderConfig(map[string]Upstream{
		"payments": {
			Identity:    domain.Identity{Service: "payments", DeployID: "d_123", Version: "v2", Slot: domain.Green},
			ContainerID: "container-2",
			Address:     "172.30.0.8:8080",
		},
	}))
	if !strings.Contains(config, "listen 80 default_server;") || !strings.Contains(config, `location = /readyz { return 200 "ready\n"; }`) {
		t.Fatalf("rendered config lost default readiness server:\n%s", config)
	}
}

func TestChangeRejectsInvalidCandidateAndStaleActivation(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "nginx.conf"), []byte("live\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	engine := &controllerTestEngine{execResults: map[string]docker.ExecResult{
		"nginx\x00-t\x00-c\x00/etc/nginx/generated/nginx.conf.candidate-payments-d_123": {ExitCode: 1, Stderr: []byte("syntax error")},
	}}
	controller := newControllerTest(t, engine, root)

	change, err := controller.BeginChange(context.Background(), "payments")
	if err != nil {
		t.Fatal(err)
	}
	defer change.Close()
	_, err = change.Prepare(context.Background(), Upstream{
		Identity:    domain.Identity{Service: "payments", DeployID: "d_123", Version: "v2", Slot: domain.Green},
		ContainerID: "container-2",
		Address:     "172.30.0.8:8080",
	})
	if err != nil {
		t.Fatal(err)
	}
	candidate := Candidate{
		Path:       filepath.Join(root, "nginx.conf.candidate-payments-d_123"),
		BackupPath: filepath.Join(root, "nginx.conf.backup-payments"),
		Upstream: Upstream{
			Identity:    domain.Identity{Service: "payments", DeployID: "d_123", Version: "v2", Slot: domain.Green},
			ContainerID: "container-2",
			Address:     "172.30.0.8:8080",
		},
	}
	if err := change.Validate(context.Background(), candidate); err == nil {
		t.Fatal("Validate accepted invalid nginx config")
	}
	if err := change.Activate(context.Background(), candidate); err == nil {
		t.Fatal("Activate accepted unvalidated candidate")
	}
	if err := change.Restore(context.Background(), Candidate{
		Path:             candidate.Path,
		BackupPath:       candidate.BackupPath,
		Revision:         "stale",
		PreviousRevision: "stale",
	}); err == nil {
		t.Fatal("Restore accepted stale candidate")
	}
}

func TestControllerSerializesGlobalChanges(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "nginx.conf"), []byte("live\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	controller := newControllerTest(t, &controllerTestEngine{execResults: map[string]docker.ExecResult{}}, root)
	first, err := controller.BeginChange(context.Background(), "one")
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()

	acquired := make(chan struct{})
	go func() {
		second, secondErr := controller.BeginChange(context.Background(), "two")
		if secondErr == nil {
			close(acquired)
			_ = second.Close()
		}
	}()
	select {
	case <-acquired:
		t.Fatal("second change acquired global gate before first closed")
	case <-time.After(10 * time.Millisecond):
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-acquired:
	case <-time.After(time.Second):
		t.Fatal("second change did not acquire gate after close")
	}
}

func TestObserveTrafficMatchesFullIdentity(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/api/ping" {
			t.Errorf("traffic probe path = %s, want /api/ping", request.URL.Path)
		}
		_, _ = io.WriteString(writer, `{"service":"payments","version":"v2","slot":"green","deploy_id":"d_123"}`)
	}))
	defer server.Close()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "nginx.conf"), []byte("live\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	engine := &controllerTestEngine{execResults: map[string]docker.ExecResult{}}
	controller, err := New(engine, Options{
		HostConfigDir: root, ContainerConfigDir: "/etc/nginx/generated", NginxContainer: "nginx",
		TrafficURL: server.URL, HTTPClient: server.Client(), PollInterval: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	traffic, err := controller.ObserveTraffic(context.Background(), "payments")
	if err != nil {
		t.Fatalf("ObserveTraffic: %v", err)
	}
	if traffic.Identity != (domain.Identity{Service: "payments", DeployID: "d_123", Version: "v2", Slot: domain.Green}) {
		t.Fatalf("traffic identity = %+v", traffic.Identity)
	}
}

func TestObserveTrafficPreservesExplicitHealthPathAndAcceptsUpstream500Identity(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/healthz" {
			t.Errorf("traffic probe path = %s, want /healthz", request.URL.Path)
		}
		writer.Header().Set("X-DeployPulse-Deploy-ID", "d_456")
		writer.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(writer, `{"service":"demo","version":"v-5xx","slot":"green"}`)
	}))
	defer server.Close()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "nginx.conf"), []byte("live\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	controller, err := New(&controllerTestEngine{execResults: map[string]docker.ExecResult{}}, Options{
		HostConfigDir: root, ContainerConfigDir: "/etc/nginx/generated", NginxContainer: "nginx",
		TrafficURL: server.URL + "/healthz", HTTPClient: server.Client(), PollInterval: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	traffic, err := controller.ObserveTraffic(context.Background(), "demo")
	if err != nil {
		t.Fatalf("ObserveTraffic: %v", err)
	}
	if traffic.Identity != (domain.Identity{Service: "demo", DeployID: "d_456", Version: "v-5xx", Slot: domain.Green}) {
		t.Fatalf("traffic identity = %+v", traffic.Identity)
	}
}

func TestActiveConfigAndRestoreAcrossServices(t *testing.T) {
	root := t.TempDir()
	live := filepath.Join(root, "nginx.conf")
	if err := os.WriteFile(live, []byte("bootstrap"), 0644); err != nil {
		t.Fatal(err)
	}
	engine := &controllerTestEngine{execResults: map[string]docker.ExecResult{}}
	ctl := newControllerTest(t, engine, root)
	prepare := func(service string) (Change, Candidate) {
		t.Helper()
		ch, err := ctl.BeginChange(t.Context(), service)
		if err != nil {
			t.Fatal(err)
		}
		c, err := ch.Prepare(t.Context(), Upstream{domain.Identity{Service: service, DeployID: "d_123", Version: "v1", Slot: domain.Blue}, "container", "127.0.0.1:8000"})
		if err != nil {
			t.Fatal(err)
		}
		engine.execResults["nginx\x00-t\x00-c\x00/etc/nginx/generated/"+filepath.Base(c.Path)] = docker.ExecResult{}
		engine.execResults["nginx\x00-s\x00reload\x00-c\x00/etc/nginx/generated/nginx.conf"] = docker.ExecResult{}
		return ch, c
	}
	ch, c := prepare("one")
	if _, err := ctl.ReadActive(t.Context(), "one"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("prepared config already active: %v", err)
	}
	if err := ch.Validate(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	if err := ch.Activate(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	ch.Close()
	ch2, c2 := prepare("two")
	if err := ch2.Validate(t.Context(), c2); err != nil {
		t.Fatal(err)
	}
	if err := ch2.Activate(t.Context(), c2); err != nil {
		t.Fatal(err)
	}
	ch2.Close()
	ch3, _ := ctl.BeginChange(t.Context(), "one")
	defer ch3.Close()
	if err := ch3.Restore(t.Context(), c); err == nil {
		t.Fatal("reverted a later service change")
	}
	for _, s := range []string{"one", "two"} {
		if _, err := ctl.ReadActive(t.Context(), s); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDrainRequiresBothSignalsBeforeTERM(t *testing.T) {
	root := t.TempDir()
	old := Upstream{Identity: domain.Identity{Service: "payments", DeployID: "d_old", Version: "v1", Slot: domain.Blue}, ContainerID: "old-container", Address: "127.0.0.1:18081"}
	newUpstream := Upstream{Identity: domain.Identity{Service: "payments", DeployID: "d_new", Version: "v2", Slot: domain.Green}, ContainerID: "new-container", Address: "127.0.0.1:18082"}
	metrics := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(writer, "http_in_flight_requests 0\n")
	}))
	defer metrics.Close()
	old.Address = strings.TrimPrefix(metrics.URL, "http://")
	if err := os.WriteFile(filepath.Join(root, "nginx.conf"), renderConfig(map[string]Upstream{"payments": old}), 0o644); err != nil {
		t.Fatal(err)
	}
	engine := &controllerTestEngine{
		execResults: map[string]docker.ExecResult{
			"nginx\x00-t\x00-c\x00/etc/nginx/generated/nginx.conf.candidate-payments-d_new": {},
			"nginx\x00-s\x00reload\x00-c\x00/etc/nginx/generated/nginx.conf":                {},
		},
		inspect:   docker.Container{ID: old.ContainerID, Identity: old.Identity, Running: true},
		workerSeq: []string{"10:123", "10:123", "20:456"},
	}
	controller := newControllerTest(t, engine, root)
	change, err := controller.BeginChange(t.Context(), "payments")
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := change.Prepare(t.Context(), newUpstream)
	if err != nil {
		t.Fatal(err)
	}
	if err := change.Validate(t.Context(), candidate); err != nil {
		t.Fatal(err)
	}
	if err := change.Activate(t.Context(), candidate); err != nil {
		t.Fatal(err)
	}
	if err := change.Close(); err != nil {
		t.Fatal(err)
	}
	result, err := controller.Drain(t.Context(), old)
	if err != nil {
		t.Fatal(err)
	}
	if !result.Completed || result.InFlight != 0 || result.OldWorkersAlive {
		t.Fatalf("drain result = %+v", result)
	}
	if engine.signalCount != 1 {
		t.Fatalf("SignalTERM count = %d, want 1", engine.signalCount)
	}
}

func TestDrainTimeoutDoesNotTERMOldContainer(t *testing.T) {
	root := t.TempDir()
	old := Upstream{Identity: domain.Identity{Service: "payments", DeployID: "d_old", Version: "v1", Slot: domain.Blue}, ContainerID: "old-container", Address: "127.0.0.1:18081"}
	newUpstream := Upstream{Identity: domain.Identity{Service: "payments", DeployID: "d_new", Version: "v2", Slot: domain.Green}, ContainerID: "new-container", Address: "127.0.0.1:18082"}
	metrics := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(writer, "http_in_flight_requests 1\n")
	}))
	defer metrics.Close()
	old.Address = strings.TrimPrefix(metrics.URL, "http://")
	if err := os.WriteFile(filepath.Join(root, "nginx.conf"), renderConfig(map[string]Upstream{"payments": old}), 0o644); err != nil {
		t.Fatal(err)
	}
	engine := &controllerTestEngine{
		execResults: map[string]docker.ExecResult{
			"nginx\x00-t\x00-c\x00/etc/nginx/generated/nginx.conf.candidate-payments-d_new": {},
			"nginx\x00-s\x00reload\x00-c\x00/etc/nginx/generated/nginx.conf":                {},
		},
		inspect:   docker.Container{ID: old.ContainerID, Identity: old.Identity, Running: true},
		workerSeq: []string{"10:123"},
	}
	controller, err := New(engine, Options{
		HostConfigDir: root, ContainerConfigDir: "/etc/nginx/generated", NginxContainer: "nginx",
		TrafficURL: "http://127.0.0.1:1/api/ping", DrainTimeout: 5 * time.Millisecond, PollInterval: time.Millisecond,
		HTTPClient: http.DefaultClient,
	})
	if err != nil {
		t.Fatal(err)
	}
	change, err := controller.BeginChange(t.Context(), "payments")
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := change.Prepare(t.Context(), newUpstream)
	if err != nil {
		t.Fatal(err)
	}
	if err := change.Validate(t.Context(), candidate); err != nil {
		t.Fatal(err)
	}
	if err := change.Activate(t.Context(), candidate); err != nil {
		t.Fatal(err)
	}
	_ = change.Close()
	result, err := controller.Drain(t.Context(), old)
	if err != nil {
		t.Fatal(err)
	}
	if result.Completed {
		t.Fatalf("drain unexpectedly completed: %+v", result)
	}
	if engine.signalCount != 0 {
		t.Fatalf("SignalTERM count = %d, want 0", engine.signalCount)
	}
}

func TestDrainRejectsOwnershipMismatchAndUnavailableWorkers(t *testing.T) {
	root := t.TempDir()
	old := Upstream{Identity: domain.Identity{Service: "payments", DeployID: "d_old", Version: "v1", Slot: domain.Blue}, ContainerID: "old-container", Address: "127.0.0.1:18081"}
	newUpstream := Upstream{Identity: domain.Identity{Service: "payments", DeployID: "d_new", Version: "v2", Slot: domain.Green}, ContainerID: "new-container", Address: "127.0.0.1:18082"}
	metrics := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(writer, "http_in_flight_requests 0\n")
	}))
	defer metrics.Close()
	old.Address = strings.TrimPrefix(metrics.URL, "http://")
	if err := os.WriteFile(filepath.Join(root, "nginx.conf"), renderConfig(map[string]Upstream{"payments": old}), 0o644); err != nil {
		t.Fatal(err)
	}
	engine := &controllerTestEngine{
		execResults: map[string]docker.ExecResult{
			"nginx\x00-t\x00-c\x00/etc/nginx/generated/nginx.conf.candidate-payments-d_new": {},
			"nginx\x00-s\x00reload\x00-c\x00/etc/nginx/generated/nginx.conf":                {},
		},
		inspect: docker.Container{ID: old.ContainerID, Identity: domain.Identity{Service: "payments", DeployID: "other", Version: "v1", Slot: domain.Blue}, Running: true},
	}
	controller := newControllerTest(t, engine, root)
	change, err := controller.BeginChange(t.Context(), "payments")
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := change.Prepare(t.Context(), newUpstream)
	if err != nil {
		t.Fatal(err)
	}
	if err := change.Validate(t.Context(), candidate); err != nil {
		t.Fatal(err)
	}
	if err := change.Activate(t.Context(), candidate); err != nil {
		t.Fatal(err)
	}
	_ = change.Close()
	if _, err := controller.Drain(t.Context(), old); err == nil {
		t.Fatal("Drain accepted ownership mismatch")
	}

	engine.inspect = docker.Container{ID: old.ContainerID, Identity: old.Identity, Running: true}
	engine.workerSeq = []string{""}
	if _, err := controller.Drain(t.Context(), old); err == nil {
		t.Fatal("Drain accepted unavailable worker generation")
	}
	if engine.signalCount != 0 {
		t.Fatalf("SignalTERM count = %d, want 0", engine.signalCount)
	}
}
