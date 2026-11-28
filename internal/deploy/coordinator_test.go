package deploy

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/moshe-233/DeployPulse/internal/config"
	"github.com/moshe-233/DeployPulse/internal/docker"
	"github.com/moshe-233/DeployPulse/internal/domain"
	"github.com/moshe-233/DeployPulse/internal/nginx"
	"github.com/moshe-233/DeployPulse/internal/observability"
	"github.com/moshe-233/DeployPulse/internal/store"
)

func TestTransitionGuardUsesOnlyTenLifecycleEdges(t *testing.T) {
	g := newTransitionGuard()
	for _, tc := range []struct {
		from, to domain.State
		ok       bool
	}{{domain.Pending, domain.Building, true}, {domain.Building, domain.Prechecking, true}, {domain.Prechecking, domain.Switching, true}, {domain.Switching, domain.Observing, true}, {domain.Observing, domain.Succeeded, true}, {domain.Observing, domain.Failed, true}, {domain.Succeeded, domain.Failed, false}, {domain.Pending, domain.Observing, false}} {
		err := g.Check("d1", tc.from, tc.to)
		if tc.ok && err != nil {
			t.Fatalf("%s->%s: %v", tc.from, tc.to, err)
		}
		if !tc.ok && !errors.Is(err, domain.ErrInvalidTransition) {
			t.Fatalf("%s->%s err=%v", tc.from, tc.to, err)
		}
	}
}

func TestProbeTimingUsesServiceConfiguration(t *testing.T) {
	service := config.Service{Probe: config.Probe{
		SingleTimeout:    "7ms",
		Interval:         "11ms",
		SuccessThreshold: 3,
		PrecheckTimeout:  "53ms",
	}}
	single, interval, budget, threshold, err := probeTiming(service)
	if err != nil {
		t.Fatal(err)
	}
	if single != 7*time.Millisecond || interval != 11*time.Millisecond || budget != 53*time.Millisecond || threshold != 3 {
		t.Fatalf("timing = %v, %v, %v, %d", single, interval, budget, threshold)
	}
}

func TestProbeWaitHonorsContextCancellation(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		http.Error(writer, "not ready", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	c := &coordinator{options: Options{HTTPClient: server.Client()}}
	service := config.Service{Probe: config.Probe{
		Path:             "/healthz",
		SingleTimeout:    "5ms",
		Interval:         "1ms",
		SuccessThreshold: 2,
		PrecheckTimeout:  "50ms",
	}}
	start := time.Now()
	err := c.probe(ctx, strings.TrimPrefix(server.URL, "http://"), service)
	if err == nil {
		t.Fatal("probe unexpectedly succeeded")
	}
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("probe ignored cancellation, elapsed=%s", elapsed)
	}
}

func TestClassifyEventSourceRequiresConfirmedOOM(t *testing.T) {
	tests := []struct {
		name      string
		source    domain.Source
		available bool
		oomKilled bool
		want      domain.Source
	}{
		{name: "oom false becomes die", source: domain.DockerOOM, available: true, oomKilled: false, want: domain.DockerDie},
		{name: "die with oom becomes oom", source: domain.DockerDie, available: true, oomKilled: true, want: domain.DockerOOM},
		{name: "unavailable oom remains provisional", source: domain.DockerOOM, available: false, oomKilled: false, want: domain.DockerOOM},
		{name: "alertmanager preserved", source: domain.Alertmanager, available: false, oomKilled: false, want: domain.Alertmanager},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := classifyEventSource(test.source, test.available, test.oomKilled); got != test.want {
				t.Fatalf("source = %s, want %s", got, test.want)
			}
		})
	}
}

func TestObservationDelayClampsExpiredDeadlines(t *testing.T) {
	now := time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC)
	if got := observationDelay(now, now.Add(-time.Second)); got != 0 {
		t.Fatalf("expired delay = %s, want 0", got)
	}
	if got := observationDelay(now, now.Add(150*time.Millisecond)); got != 150*time.Millisecond {
		t.Fatalf("future delay = %s, want 150ms", got)
	}
}

func TestCurrentCgroupEvidenceUsesLatestFrozenFrame(t *testing.T) {
	memoryEvents := map[string]uint64{"oom": 1}
	localEvents := map[string]uint64{"oom": 1}
	frozen := observability.Frozen{
		Frames: []observability.Snapshot{{
			MemoryEvents:      availableReading(memoryEvents),
			MemoryEventsLocal: availableReading(localEvents),
		}},
	}
	reading := currentCgroupReading(frozen)
	if reading.Status != "available" || reading.Value == nil {
		t.Fatalf("reading = %+v", reading)
	}
	if !strings.Contains(string(*reading.Value), `"memory_events"`) || !strings.Contains(string(*reading.Value), `"memory_events_local"`) {
		t.Fatalf("reading value = %s", *reading.Value)
	}
}

func availableReading[T any](value T) observability.Reading[T] {
	return observability.Reading[T]{Status: "available", Value: &value}
}

func TestSubmitChecksTargetSlotAfterDurableAdmission(t *testing.T) {
	now := time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)
	storeFake := &submitStoreFake{
		status: domain.ServiceStatus{
			Service: domain.Service{Name: "demo", ActiveSlot: pointer(domain.Blue)},
		},
		admitted: domain.Deployment{
			ID: "d_11111111111111111111111111111111", Service: "demo",
			Trigger: domain.CLI, Artifact: domain.Artifact{Version: "v1.2.3"},
			TargetSlot: domain.Green, State: domain.Pending,
		},
	}
	dockerFake := &submitDockerFake{managed: []docker.Container{{
		Identity: domain.Identity{Service: "demo", Slot: domain.Green},
	}}}
	coordinatorValue, err := NewCoordinator(Options{
		Store: storeFake, Docker: dockerFake,
		Nginx: &submitNginxFake{}, Sampler: &submitSamplerFake{},
		Targets: &submitTargetsFake{}, Reports: &submitReportsFake{},
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}

	_, _, err = coordinatorValue.Submit(context.Background(), domain.Intent{Service: "demo", Version: "v1.2.3", Trigger: domain.CLI})
	if !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("Submit error = %v, want target-slot conflict", err)
	}
	if !storeFake.admitCalled {
		t.Fatal("Submit checked Docker before durable admission")
	}
	if !storeFake.failCalled || storeFake.failedReason != "target_slot_occupied" {
		t.Fatalf("failed admission = %v %q, want target_slot_occupied", storeFake.failCalled, storeFake.failedReason)
	}
}

func TestSubmitRetriesAdmissionFailureCleanup(t *testing.T) {
	now := time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)
	storeFake := &submitStoreFake{
		status: domain.ServiceStatus{
			Service: domain.Service{Name: "demo", ActiveSlot: pointer(domain.Blue)},
		},
		admitted: domain.Deployment{
			ID: "d_11111111111111111111111111111111", Service: "demo",
			Trigger: domain.CLI, Artifact: domain.Artifact{Version: "v1.2.3"},
			TargetSlot: domain.Green, State: domain.Pending,
		},
		failuresBeforeSuccess: 1,
	}
	dockerFake := &submitDockerFake{managed: []docker.Container{{
		Identity: domain.Identity{Service: "demo", Slot: domain.Green},
	}}}
	coordinatorValue, err := NewCoordinator(Options{
		Store: storeFake, Docker: dockerFake,
		Nginx: &submitNginxFake{}, Sampler: &submitSamplerFake{},
		Targets: &submitTargetsFake{}, Reports: &submitReportsFake{},
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}

	_, _, err = coordinatorValue.Submit(context.Background(), domain.Intent{Service: "demo", Version: "v1.2.3", Trigger: domain.CLI})
	if !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("Submit error = %v, want target-slot conflict", err)
	}
	if storeFake.failCalls != 2 {
		t.Fatalf("cleanup attempts = %d, want 2", storeFake.failCalls)
	}
}

func TestSubmitRejectsFaultModeOutsideServiceWhitelistBeforeAdmission(t *testing.T) {
	storeFake := &submitStoreFake{
		status: domain.ServiceStatus{
			Service: domain.Service{Name: "demo"},
		},
	}
	coordinatorValue, err := NewCoordinator(Options{
		Store: storeFake, Docker: &submitDockerFake{},
		Nginx: &submitNginxFake{}, Sampler: &submitSamplerFake{},
		Targets: &submitTargetsFake{}, Reports: &submitReportsFake{},
		Config: config.Config{Services: []config.Service{{
			Name: "demo", FaultModes: []string{"none"},
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}

	_, _, err = coordinatorValue.Submit(context.Background(), domain.Intent{
		Service: "demo", Version: "v1.2.3", Trigger: domain.CLI, FaultMode: "oom",
	})
	if !errors.Is(err, domain.ErrInvalidInput) {
		t.Fatalf("Submit error = %v, want invalid input", err)
	}
	if storeFake.admitCalled {
		t.Fatal("Submit admitted a fault mode outside the service whitelist")
	}
}

func TestSubmitTargetConflictFailsAdmissionAndReleasesSQLiteLock(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)
	db, err := store.Open(ctx, store.OpenOptions{
		Path:        filepath.Join(t.TempDir(), "deploypulse.sqlite"),
		BusyTimeout: 5 * time.Second, MaxReadConnections: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.RegisterServices(ctx, []string{"demo"}, now); err != nil {
		t.Fatal(err)
	}
	seed, disposition, err := db.Admit(ctx, store.Admission{
		Deployment: domain.Deployment{
			ID: "seed", Service: "demo", Trigger: domain.CLI,
			Artifact: domain.Artifact{Version: "v1"}, TargetSlot: domain.Blue,
		},
		InstanceID: "seed-instance", PID: 123, Now: now, LockExpiresAt: now.Add(time.Minute),
	})
	if err != nil || disposition != domain.Accepted {
		t.Fatalf("seed admission = %+v, %s, %v", seed, disposition, err)
	}
	if err := db.Advance(ctx, store.Transition{
		DeployID: seed.ID, From: domain.Pending, To: domain.Building, Now: now.Add(time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Ready(ctx, store.BuildResult{
		Transition: store.Transition{DeployID: seed.ID, From: domain.Building, To: domain.Prechecking, Now: now.Add(2 * time.Second)},
		Artifact: domain.Artifact{
			Version: "v1", ImageTag: "demo:v1", ImageSHA256: "sha256:" + strings.Repeat("a", 64),
		},
		ContainerID: "seed-container",
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Advance(ctx, store.Transition{
		DeployID: seed.ID, From: domain.Prechecking, To: domain.Switching, Now: now.Add(3 * time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnterObservation(ctx, store.Switched{
		Transition:  store.Transition{DeployID: seed.ID, From: domain.Switching, To: domain.Observing, Now: now.Add(4 * time.Second)},
		ContainerID: "seed-container", SwitchedAt: now.Add(4 * time.Second),
		ObservationDeadline: now.Add(time.Minute),
	}, "seed-instance", 123); err != nil {
		t.Fatal(err)
	}
	if err := db.Complete(ctx, store.Completion{
		Transition:       store.Transition{DeployID: seed.ID, From: domain.Observing, To: domain.Succeeded, Now: now.Add(2 * time.Minute)},
		FailureThreshold: 3,
	}); err != nil {
		t.Fatal(err)
	}
	coordinatorValue, err := NewCoordinator(Options{
		Store: db, Docker: &submitDockerFake{managed: []docker.Container{{
			Identity: domain.Identity{Service: "demo", Slot: domain.Green},
		}}},
		Nginx: &submitNginxFake{}, Sampler: &submitSamplerFake{},
		Targets: &submitTargetsFake{}, Reports: &submitReportsFake{},
		Config: config.Config{Services: []config.Service{{Name: "demo", FaultModes: []string{"none"}}}},
		Now:    func() time.Time { return now }, InstanceID: "test-instance", PID: 123,
	})
	if err != nil {
		t.Fatal(err)
	}

	_, _, err = coordinatorValue.Submit(ctx, domain.Intent{Service: "demo", Version: "v1.2.3", Trigger: domain.CLI})
	if !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("Submit error = %v, want target-slot conflict", err)
	}
	history, err := db.History(ctx, domain.HistoryQuery{Service: "demo", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	var failed *domain.Deployment
	for index := range history.Items {
		if history.Items[index].Artifact.Version == "v1.2.3" {
			failed = &history.Items[index]
			break
		}
	}
	if failed == nil || failed.State != domain.Failed || failed.ErrorReason != "target_slot_occupied" {
		t.Fatalf("history = %+v, want failed target-slot admission", history.Items)
	}
	status, err := db.Status(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	if status.Lock != nil {
		t.Fatalf("status lock = %+v, want released lock", status.Lock)
	}
}

func TestContainerEnvironmentCarriesDurableFaultMode(t *testing.T) {
	environment := containerEnvironment(domain.Deployment{
		Service: "demo", FaultMode: "oom", Artifact: domain.Artifact{Version: "v1.2.3"}, TargetSlot: domain.Green,
	}, "")
	if environment["FAULT_MODE"] != "oom" {
		t.Fatalf("FAULT_MODE = %q, want oom", environment["FAULT_MODE"])
	}
	if environment["DEPLOYPULSE_SERVICE"] != "demo" || environment["DEPLOYPULSE_VERSION"] != "v1.2.3" ||
		environment["DEPLOYPULSE_SLOT"] != "green" {
		t.Fatalf("environment = %+v", environment)
	}
}

func TestCoordinatorWaitWaitsForBackgroundWork(t *testing.T) {
	coordinator := &coordinator{}
	started := make(chan struct{})
	release := make(chan struct{})
	coordinator.startBackground(func() {
		close(started)
		<-release
	})
	<-started

	waiting := make(chan struct{})
	go func() {
		coordinator.Wait()
		close(waiting)
	}()
	select {
	case <-waiting:
		t.Fatal("Wait returned before coordinator work stopped")
	case <-time.After(10 * time.Millisecond):
	}
	close(release)
	select {
	case <-waiting:
	case <-time.After(time.Second):
		t.Fatal("Wait did not return after coordinator work stopped")
	}
}

type submitStoreFake struct {
	store.Repository
	status                domain.ServiceStatus
	admitted              domain.Deployment
	admitCalled           bool
	failCalled            bool
	failCalls             int
	failedReason          string
	failuresBeforeSuccess int
}

func (f *submitStoreFake) Status(context.Context, string) (domain.ServiceStatus, error) {
	return f.status, nil
}

func (f *submitStoreFake) Admit(context.Context, store.Admission) (domain.Deployment, domain.Disposition, error) {
	f.admitCalled = true
	return f.admitted, domain.Accepted, nil
}

func (f *submitStoreFake) Fail(_ context.Context, failure store.Failure) error {
	f.failCalled = true
	f.failCalls++
	f.failedReason = failure.Reason
	if f.failuresBeforeSuccess > 0 {
		f.failuresBeforeSuccess--
		return errors.New("transient cleanup failure")
	}
	return nil
}

type submitDockerFake struct {
	docker.Engine
	managed []docker.Container
}

func (f *submitDockerFake) ListManaged(context.Context, string) ([]docker.Container, error) {
	return f.managed, nil
}

type submitNginxFake struct{ nginx.Controller }
type submitSamplerFake struct{ observability.Sampler }
type submitTargetsFake struct{ observability.Targets }
type submitReportsFake struct{ observability.Reports }
