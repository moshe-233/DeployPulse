package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/moshe-233/DeployPulse/internal/deploy"
	"github.com/moshe-233/DeployPulse/internal/docker"
	"github.com/moshe-233/DeployPulse/internal/domain"
)

func TestProcessLockRejectsSecondHolderWithoutBlocking(t *testing.T) {
	path := filepath.Join(t.TempDir(), "deploypulsed.lock")
	first, err := acquireProcessLock(path)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()

	start := time.Now()
	second, err := acquireProcessLock(path)
	if err == nil {
		second.Close()
		t.Fatal("second lock unexpectedly acquired")
	}
	if !errors.Is(err, errAlreadyRunning) {
		t.Fatalf("error = %v, want errAlreadyRunning", err)
	}
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("lock acquisition blocked for %s", elapsed)
	}
}

func TestProcessLockReleasesForNextHolder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "deploypulsed.lock")
	first, err := acquireProcessLock(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second, err := acquireProcessLock(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestUniqueInstanceIDIsNonEmptyAndDifferent(t *testing.T) {
	first, err := newInstanceID()
	if err != nil {
		t.Fatal(err)
	}
	second, err := newInstanceID()
	if err != nil {
		t.Fatal(err)
	}
	if first == "" || second == "" || first == second {
		t.Fatalf("instance IDs = %q and %q", first, second)
	}
}

func TestParseDurationRejectsInvalidDaemonTiming(t *testing.T) {
	if _, err := parseDuration("app_shutdown_timeout", ""); err == nil {
		t.Fatal("empty duration unexpectedly accepted")
	}
	if _, err := parseDuration("app_shutdown_timeout", "0s"); err == nil {
		t.Fatal("zero duration unexpectedly accepted")
	}
}

func TestEventLoopStopsWhenRootContextIsCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := runEventLoop(ctx, nil, nil, time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context canceled", err)
	}
}

func TestDispatchDockerEventPropagatesCoordinatorError(t *testing.T) {
	expected := errors.New("incident persistence failed")
	coordinator := &eventCoordinatorFake{err: expected}
	event := docker.Event{
		ContainerID: "container-1",
		Action:      "die",
		At:          time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC),
		Labels: map[string]string{
			"deploypulse.service":   "demo",
			"deploypulse.deploy_id": "d_11111111111111111111111111111111",
			"deploypulse.version":   "v1",
			"deploypulse.slot":      "blue",
		},
	}
	if err := dispatchDockerEvent(context.Background(), coordinator, event); !errors.Is(err, expected) {
		t.Fatalf("error = %v, want %v", err, expected)
	}
}

func TestDispatchDockerEventIgnoresUntrackedDeployment(t *testing.T) {
	coordinator := &eventCoordinatorFake{err: domain.ErrNotFound}
	event := docker.Event{
		ContainerID: "container-stale",
		Action:      "die",
		At:          time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC),
		Labels: map[string]string{
			"deploypulse.service":   "demo",
			"deploypulse.deploy_id": "d_00000000000000000000000000000000",
			"deploypulse.version":   "v-old",
			"deploypulse.slot":      "blue",
		},
	}
	if err := dispatchDockerEvent(context.Background(), coordinator, event); err != nil {
		t.Fatalf("dispatchDockerEvent(ErrNotFound) = %v, want nil (ignore untracked container event)", err)
	}
}

func TestLockFileIsCreatedWithPrivatePermissions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "deploypulsed.lock")
	lock, err := acquireProcessLock(path)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("permissions = %o, want 600", info.Mode().Perm())
	}
}

func TestBackgroundGroupWaitsForWorkers(t *testing.T) {
	var group backgroundGroup
	started := make(chan struct{})
	release := make(chan struct{})
	group.Go(func() {
		close(started)
		<-release
	})
	<-started

	waiting := make(chan struct{})
	go func() {
		group.Wait()
		close(waiting)
	}()
	select {
	case <-waiting:
		t.Fatal("Wait returned before worker stopped")
	case <-time.After(10 * time.Millisecond):
	}
	close(release)
	select {
	case <-waiting:
	case <-time.After(time.Second):
		t.Fatal("Wait did not return after worker stopped")
	}
}

func TestLookupEnvUsesInjectedEnvironment(t *testing.T) {
	env := map[string]string{"DEPLOYPULSE_TOKEN": "injected"}
	if got := lookupEnv(env, "DEPLOYPULSE_TOKEN"); got != "injected" {
		t.Fatalf("lookupEnv = %q, want injected", got)
	}
	if got := lookupEnv(env, "MISSING"); got != "" {
		t.Fatalf("lookupEnv missing = %q, want empty", got)
	}
}

type eventCoordinatorFake struct {
	err error
}

func (f *eventCoordinatorFake) Submit(context.Context, domain.Intent) (domain.Deployment, domain.Disposition, error) {
	return domain.Deployment{}, "", nil
}

func (f *eventCoordinatorFake) ManualRollback(context.Context, string) (domain.Deployment, error) {
	return domain.Deployment{}, nil
}

func (f *eventCoordinatorFake) Unlock(context.Context, string) (domain.Service, error) {
	return domain.Service{}, nil
}

func (f *eventCoordinatorFake) HandleEvent(context.Context, domain.Event) (domain.EventResult, error) {
	return domain.EventResult{}, f.err
}

func (f *eventCoordinatorFake) ReconcileOnStartup(context.Context, string) error {
	return nil
}

var _ deploy.Coordinator = (*eventCoordinatorFake)(nil)
