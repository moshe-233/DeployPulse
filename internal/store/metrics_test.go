package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/moshe-233/DeployPulse/internal/domain"
)

func TestMetricsSnapshotAggregatesDurableState(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, OpenOptions{
		Path:               filepath.Join(t.TempDir(), "metrics.sqlite"),
		BusyTimeout:        5 * time.Second,
		MaxReadConnections: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	if err := db.RegisterServices(ctx, []string{"demo"}, now); err != nil {
		t.Fatal(err)
	}
	depID := "d_" + strings.Repeat("1", 32)
	_, _, err = db.Admit(ctx, Admission{
		Deployment: domain.Deployment{
			ID:         depID,
			Service:    "demo",
			Trigger:    domain.CLI,
			Artifact:   domain.Artifact{Version: "v1"},
			TargetSlot: domain.Blue,
		},
		InstanceID:    "i_test",
		PID:           1234,
		Now:           now,
		LockExpiresAt: now.Add(time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Fail(ctx, Failure{
		Transition:       Transition{DeployID: depID, From: domain.Pending, To: domain.Failed, Now: now.Add(time.Second)},
		Reason:           "probe_failed",
		FailureThreshold: 3,
		ForceOpen:        true,
	}); err != nil {
		t.Fatal(err)
	}

	snap, err := db.MetricsSnapshot(ctx)
	if err != nil {
		t.Fatalf("MetricsSnapshot() error = %v", err)
	}
	if len(snap.Services) != 1 || snap.Services[0].Service != "demo" || !snap.Services[0].CircuitOpen {
		t.Fatalf("Services = %+v", snap.Services)
	}
	if len(snap.Deployments) != 1 || snap.Deployments[0].Result != "failed" || snap.Deployments[0].Count != 1 {
		t.Fatalf("Deployments = %+v", snap.Deployments)
	}
}
