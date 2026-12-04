package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moshe-233/DeployPulse/internal/domain"
)

func TestStateTransitionMatrix(t *testing.T) {
	states := []domain.State{
		domain.Pending, domain.Building, domain.Prechecking, domain.Switching,
		domain.Observing, domain.Succeeded, domain.Failed,
	}
	legal := map[[2]domain.State]bool{
		{domain.Pending, domain.Building}:      true,
		{domain.Pending, domain.Failed}:        true,
		{domain.Building, domain.Prechecking}:  true,
		{domain.Building, domain.Failed}:       true,
		{domain.Prechecking, domain.Switching}: true,
		{domain.Prechecking, domain.Failed}:    true,
		{domain.Switching, domain.Observing}:   true,
		{domain.Switching, domain.Failed}:      true,
		{domain.Observing, domain.Succeeded}:   true,
		{domain.Observing, domain.Failed}:      true,
	}
	for _, from := range states {
		for _, to := range states {
			t.Run(string(from)+"_to_"+string(to), func(t *testing.T) {
				if got, want := allowedTransition(from, to), legal[[2]domain.State{from, to}]; got != want {
					t.Fatalf("allowedTransition(%s, %s) = %t, want %t", from, to, got, want)
				}
			})
		}
	}
}

func TestCASTransitions(t *testing.T) {
	db, ctx, now := newTransactionTestDB(t)
	seedTransactionDeployment(t, db, "deploy", "app", domain.Pending, now)
	seedTransactionLock(t, db, "app", "deploy", now)

	first := Transition{DeployID: "deploy", From: domain.Pending, To: domain.Building, Now: now.Add(time.Second)}
	if err := db.Advance(ctx, first); err != nil {
		t.Fatal(err)
	}
	first.Now = first.Now.Add(time.Second)
	requireTransactionError(t, db.Advance(ctx, first), domain.ErrConflict)
	requireTransactionError(t, db.Advance(ctx, Transition{
		DeployID: "missing", From: domain.Pending, To: domain.Building, Now: first.Now,
	}), domain.ErrConflict)
	assertTransactionDeployment(t, db, "deploy", domain.Building, now.Add(time.Second), "", "", "")

	build := BuildResult{
		Transition:  Transition{DeployID: "deploy", From: domain.Building, To: domain.Prechecking, Now: now.Add(3 * time.Second)},
		Artifact:    domain.Artifact{Version: "build-version", ImageTag: "app:build", ImageSHA256: "sha256:" + strings.Repeat("a", 64)},
		ContainerID: "container",
	}
	if err := db.Advance(ctx, build.Transition); !errors.Is(err, domain.ErrInvalidTransition) {
		t.Fatalf("Advance(T3) = %v, want ErrInvalidTransition", err)
	}
	invalid := build
	invalid.Artifact.ImageSHA256 = "invalid"
	if err := db.Ready(ctx, invalid); err == nil {
		t.Fatal("Ready accepted an invalid digest")
	}
	assertTransactionDeployment(t, db, "deploy", domain.Building, now.Add(time.Second), "", "", "")

	if err := db.Ready(ctx, build); err != nil {
		t.Fatal(err)
	}
	stale := build
	stale.Transition.Now = now.Add(4 * time.Second)
	stale.Artifact.ImageTag = "app:stale"
	stale.Artifact.ImageSHA256 = "sha256:" + strings.Repeat("b", 64)
	stale.ContainerID = "stale"
	requireTransactionError(t, db.Ready(ctx, stale), domain.ErrConflict)
	assertTransactionDeployment(t, db, "deploy", domain.Prechecking, build.Transition.Now,
		build.Artifact.ImageTag, build.Artifact.ImageSHA256, build.ContainerID)

	switching := Transition{DeployID: "deploy", From: domain.Prechecking, To: domain.Switching, Now: now.Add(5 * time.Second)}
	invalid = build
	invalid.Transition = switching
	requireTransactionError(t, db.Ready(ctx, invalid), domain.ErrInvalidTransition)
	if err := db.Advance(ctx, switching); err != nil {
		t.Fatal(err)
	}
	assertTransactionDeployment(t, db, "deploy", domain.Switching, switching.Now,
		build.Artifact.ImageTag, build.Artifact.ImageSHA256, build.ContainerID)
	assertTransactionLock(t, db, domain.Lock{
		Service: "app", DeployID: "deploy", HolderInstanceID: "original", HolderPID: 123,
		AcquiredAt: now, ExpiresAt: now.Add(time.Second),
	})
}

func TestReadyRejectsMissingBuildFields(t *testing.T) {
	cases := []struct {
		name        string
		imageTag    string
		containerID string
	}{
		{name: "empty_container_id", imageTag: "app:v1"},
		{name: "empty_image_tag", containerID: "container"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			db, ctx, now := newTransactionTestDB(t)
			seedTransactionDeployment(t, db, "deploy", "app", domain.Building, now)
			seedTransactionLock(t, db, "app", "deploy", now)

			err := db.Ready(ctx, BuildResult{
				Transition: Transition{DeployID: "deploy", From: domain.Building, To: domain.Prechecking, Now: now.Add(time.Second)},
				Artifact: domain.Artifact{
					Version: "v1", ImageTag: testCase.imageTag, ImageSHA256: "sha256:" + strings.Repeat("a", 64),
				},
				ContainerID: testCase.containerID,
			})
			if !errors.Is(err, domain.ErrInvalidInput) {
				t.Errorf("Ready returned %v, want ErrInvalidInput", err)
			}
			assertTransactionLock(t, db, domain.Lock{
				Service: "app", DeployID: "deploy", HolderInstanceID: "original", HolderPID: 123,
				AcquiredAt: now, ExpiresAt: now.Add(time.Second),
			})
			assertTransactionDeployment(t, db, "deploy", domain.Building, now, "", "", "")
		})
	}
}

func TestTransitionRejectsTerminalUpdates(t *testing.T) {
	db, ctx, now := newTransactionTestDB(t)
	seedTransactionDeployment(t, db, "terminal", "app", domain.Failed, now)
	later := now.Add(time.Second)
	requireTransactionError(t, db.Advance(ctx, Transition{
		DeployID: "terminal", From: domain.Failed, To: domain.Building, Now: later,
	}), domain.ErrInvalidTransition)
	requireTransactionError(t, db.Advance(ctx, Transition{
		DeployID: "terminal", From: domain.Pending, To: domain.Building, Now: later,
	}), domain.ErrConflict)
	requireTransactionError(t, db.Ready(ctx, BuildResult{
		Transition:  Transition{DeployID: "terminal", From: domain.Building, To: domain.Prechecking, Now: later},
		Artifact:    domain.Artifact{ImageTag: "app:v1", ImageSHA256: "sha256:" + strings.Repeat("c", 64)},
		ContainerID: "container",
	}), domain.ErrConflict)
	assertTransactionDeployment(t, db, "terminal", domain.Failed, now, "", "", "")
}

func TestRegisterServicesPreservesHistory(t *testing.T) {
	db, ctx, now := newTransactionTestDB(t)
	if err := db.RegisterServices(ctx, []string{"app", "retired"}, now); err != nil {
		t.Fatal(err)
	}
	seedTransactionDeployment(t, db, "historic", "retired", domain.Failed, now)
	execTransactionFixture(t, db, `
		UPDATE services SET active_slot = 'blue', consecutive_failures = 3,
			circuit_state = 'OPEN', circuit_opened_at = ? WHERE name = 'app'`, now.UnixMilli())

	later := now.Add(time.Second)
	if err := db.RegisterServices(ctx, []string{"app", "new", "app"}, later); err != nil {
		t.Fatal(err)
	}
	assertNames(t, db.readDB, "SELECT name FROM services ORDER BY name", []string{"app", "new", "retired"})
	assertTransactionDeployment(t, db, "historic", domain.Failed, now, "", "", "")
	var slot, circuit string
	var failures, openedAt, updatedAt int64
	if err := db.readDB.QueryRowContext(ctx, `
		SELECT active_slot, circuit_state, consecutive_failures, circuit_opened_at, updated_at
		FROM services WHERE name = 'app'`).Scan(&slot, &circuit, &failures, &openedAt, &updatedAt); err != nil {
		t.Fatal(err)
	}
	if slot != "blue" || circuit != "OPEN" || failures != 3 || openedAt != now.UnixMilli() || updatedAt != later.UnixMilli() {
		t.Fatalf("registered app = (%s, %s, %d, %d, %d)", slot, circuit, failures, openedAt, updatedAt)
	}
}

func TestRegisterServicesRollsBackBatch(t *testing.T) {
	db, ctx, now := newTransactionTestDB(t)
	execTransactionFixture(t, db, `
		CREATE TRIGGER reject_test_service BEFORE INSERT ON services
		WHEN NEW.name = 'rejected' BEGIN SELECT RAISE(ABORT, 'test rejection'); END`)
	if err := db.RegisterServices(ctx, []string{"new", "rejected"}, now); err == nil {
		t.Fatal("RegisterServices accepted the rejected service")
	}
	assertNames(t, db.readDB, "SELECT name FROM services ORDER BY name", []string{"app"})
	if err := db.RegisterServices(ctx, []string{"new"}, now); err != nil {
		t.Fatalf("register after rollback: %v", err)
	}
}

func TestRegisterServicesRecoversFromDeferredCommitFailure(t *testing.T) {
	db, ctx, now := newTransactionTestDB(t)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	execTransactionFixture(t, db, `
		CREATE TEMP TRIGGER reject_stable_at_commit AFTER INSERT ON main.services
		WHEN NEW.name = 'rejected'
		BEGIN
			UPDATE services SET stable_deploy_id = 'missing-deployment', stable_version = 'v1',
				stable_image_tag = 'app:v1', stable_image_sha256 = 'sha256:' || printf('%064d', 0)
			WHERE name = NEW.name;
		END`)

	err := db.RegisterServices(ctx, []string{"new", "rejected"}, now)
	if err == nil || !strings.HasPrefix(err.Error(), "commit write transaction: ") ||
		!strings.Contains(err.Error(), "FOREIGN KEY constraint failed") {
		t.Fatalf("RegisterServices returned %v, want a deferred foreign key error at commit", err)
	}
	assertNames(t, db.readDB, "SELECT name FROM services ORDER BY name", []string{"app"})

	if err := db.RegisterServices(ctx, []string{"new"}, now); err != nil {
		t.Fatalf("register after failed commit: %v", err)
	}
	assertNames(t, db.readDB, "SELECT name FROM services ORDER BY name", []string{"app", "new"})
	var triggerName string
	if err := db.writeDB.QueryRowContext(ctx, `
		SELECT name FROM sqlite_temp_master WHERE type = 'trigger' AND name = 'reject_stable_at_commit'`,
	).Scan(&triggerName); err != nil {
		t.Fatalf("check connection-local trigger after retry: %v", err)
	}
}

func TestRebindLockRequiresMatchingOwner(t *testing.T) {
	db, ctx, now := newTransactionTestDB(t)
	seedTransactionDeployment(t, db, "owner", "app", domain.Building, now)
	seedTransactionDeployment(t, db, "other", "app", domain.Pending, now)
	seedTransactionLock(t, db, "app", "owner", now)
	original := domain.Lock{
		Service: "app", DeployID: "owner", HolderInstanceID: "original", HolderPID: 123,
		AcquiredAt: now, ExpiresAt: now.Add(time.Second),
	}
	next := domain.Lock{
		Service: "app", DeployID: "other", HolderInstanceID: "restarted", HolderPID: 456,
		AcquiredAt: now.Add(2 * time.Second), ExpiresAt: now.Add(time.Minute),
	}
	requireTransactionError(t, db.RebindLock(ctx, next), domain.ErrConflict)
	next.DeployID = "owner"
	next.Service = "wrong-service"
	requireTransactionError(t, db.RebindLock(ctx, next), domain.ErrConflict)
	assertTransactionLock(t, db, original)

	next.Service = "app"
	if err := db.RebindLock(ctx, next); err != nil {
		t.Fatal(err)
	}
	assertTransactionLock(t, db, next)
	assertTransactionDeployment(t, db, "owner", domain.Building, now, "", "", "")

	execTransactionFixture(t, db, "DELETE FROM service_locks WHERE service_name = 'app' AND deploy_id = 'owner'")
	requireTransactionError(t, db.RebindLock(ctx, next), domain.ErrConflict)
	assertNames(t, db.readDB, "SELECT service_name FROM service_locks", nil)
}

func TestUnlockRefusesHeldLockAndResetsOnlyCircuitFields(t *testing.T) {
	db, ctx, now := newTransactionTestDB(t)
	digest := "sha256:" + strings.Repeat("d", 64)
	execTransactionFixture(t, db, `
		INSERT INTO deployments (id, service_name, trigger_type, version, image_tag, image_sha256, target_slot,
			status, created_at, updated_at, finished_at, switched_at, observation_deadline, container_id)
		VALUES ('stable', 'app', 'cli', 'v1', 'app:stable', ?, 'blue', 'SUCCEEDED', ?, ?, ?, ?, ?, 'stable-container')`,
		digest, now.UnixMilli(), now.UnixMilli(), now.UnixMilli(), now.UnixMilli(), now.Add(time.Second).UnixMilli())
	execTransactionFixture(t, db, `
		UPDATE services SET active_slot = 'blue', stable_deploy_id = 'stable', stable_version = 'v1',
			stable_image_tag = 'app:stable', stable_image_sha256 = ?, last_rollback_at = ?,
			consecutive_failures = 3, circuit_state = 'OPEN', circuit_opened_at = ?
		WHERE name = 'app'`, digest, now.UnixMilli(), now.UnixMilli())
	seedTransactionDeployment(t, db, "owner", "app", domain.Building, now)
	seedTransactionLock(t, db, "app", "owner", now)

	later := now.Add(2 * time.Second)
	_, err := db.Unlock(ctx, "app", later)
	requireTransactionError(t, err, domain.ErrConflict)
	var failures, openedAt, updatedAt int64
	var circuit domain.Circuit
	if err := db.readDB.QueryRowContext(ctx, `
		SELECT circuit_state, consecutive_failures, circuit_opened_at, updated_at FROM services WHERE name = 'app'`,
	).Scan(&circuit, &failures, &openedAt, &updatedAt); err != nil {
		t.Fatal(err)
	}
	if circuit != domain.Open || failures != 3 || openedAt != now.UnixMilli() || updatedAt != now.UnixMilli() {
		t.Fatalf("rejected unlock changed circuit fields to (%s, %d, %d, %d)", circuit, failures, openedAt, updatedAt)
	}
	assertTransactionLock(t, db, domain.Lock{
		Service: "app", DeployID: "owner", HolderInstanceID: "original", HolderPID: 123,
		AcquiredAt: now, ExpiresAt: now.Add(time.Second),
	})

	execTransactionFixture(t, db, "DELETE FROM service_locks WHERE service_name = 'app' AND deploy_id = 'owner'")
	for _, unlockAt := range []time.Time{later, later.Add(time.Second)} {
		got, err := db.Unlock(ctx, "app", unlockAt)
		if err != nil {
			t.Fatal(err)
		}
		wantStable := domain.Stable{DeployID: "stable", Artifact: domain.Artifact{Version: "v1", ImageTag: "app:stable", ImageSHA256: digest}}
		if got.Name != "app" || got.Circuit != domain.Closed || got.ConsecutiveFailures != 0 || got.CircuitOpenedAt != nil ||
			got.ActiveSlot == nil || *got.ActiveSlot != domain.Blue || got.Stable == nil || *got.Stable != wantStable ||
			got.LastRollbackAt == nil || *got.LastRollbackAt != now || got.UpdatedAt != later {
			t.Fatalf("Unlock(%s) returned %+v, want closed circuit and intact baseline", unlockAt, got)
		}
	}
	_, err = db.Unlock(ctx, "unknown", later)
	requireTransactionError(t, err, domain.ErrNotFound)
}

func TestUnlockMapsNullsAndResetsClosedFailureCount(t *testing.T) {
	db, ctx, now := newTransactionTestDB(t)
	execTransactionFixture(t, db, "UPDATE services SET consecutive_failures = 2 WHERE name = 'app'")
	later := now.Add(time.Second)
	got, err := db.Unlock(ctx, "app", later)
	if err != nil {
		t.Fatal(err)
	}
	want := domain.Service{Name: "app", Circuit: domain.Closed, UpdatedAt: later}
	if got != want {
		t.Fatalf("Unlock returned %+v, want %+v", got, want)
	}
}

func TestAdmitConcurrentCallersHaveOneWinner(t *testing.T) {
	db, _, now := newTransactionTestDB(t)
	const callers = 12
	results := make(chan error, callers)
	var group sync.WaitGroup
	for i := 0; i < callers; i++ {
		group.Add(1)
		go func(number int) {
			defer group.Done()
			_, disposition, err := db.Admit(t.Context(), Admission{
				Deployment: domain.Deployment{
					ID:         "admit-" + strings.Repeat(string(rune('a'+number)), 1),
					Service:    "app",
					Trigger:    domain.CLI,
					Artifact:   domain.Artifact{Version: "v1"},
					TargetSlot: domain.Blue,
					State:      domain.Pending,
				},
				InstanceID:    "instance",
				PID:           1000 + number,
				Now:           now.Add(time.Duration(number) * time.Millisecond),
				LockExpiresAt: now.Add(time.Minute),
			})
			if err == nil && disposition != domain.Accepted {
				err = errors.New("admission returned non-accepted disposition")
			}
			results <- err
		}(i)
	}
	group.Wait()
	close(results)

	var winners int
	for err := range results {
		if err == nil {
			winners++
			continue
		}
		if !errors.Is(err, domain.ErrConflict) {
			t.Fatalf("admission error = %v, want conflict for losers", err)
		}
	}
	if winners != 1 {
		t.Fatalf("admission winners = %d, want 1", winners)
	}
	var deployments, locks, failed int
	if err := db.readDB.QueryRowContext(t.Context(), "SELECT count(*) FROM deployments").Scan(&deployments); err != nil {
		t.Fatal(err)
	}
	if err := db.readDB.QueryRowContext(t.Context(), "SELECT count(*) FROM service_locks").Scan(&locks); err != nil {
		t.Fatal(err)
	}
	if err := db.readDB.QueryRowContext(t.Context(), "SELECT count(*) FROM deployments WHERE status = 'FAILED'").Scan(&failed); err != nil {
		t.Fatal(err)
	}
	if deployments != 1 || locks != 1 || failed != 0 {
		t.Fatalf("admission rows = deployments %d, locks %d, failed %d, want 1, 1, 0", deployments, locks, failed)
	}
}

func TestAdmitPersistsFaultModeAndDefaultsLegacyEmptyValue(t *testing.T) {
	db, ctx, now := newTransactionTestDB(t)

	accepted, disposition, err := db.Admit(ctx, Admission{
		Deployment: domain.Deployment{
			ID: "fault-mode", Service: "app", Trigger: domain.CLI,
			FaultMode: "oom", Artifact: domain.Artifact{Version: "v1"},
			TargetSlot: domain.Blue, State: domain.Pending,
		},
		InstanceID: "instance", PID: 99, Now: now, LockExpiresAt: now.Add(time.Minute),
	})
	if err != nil || disposition != domain.Accepted || accepted.FaultMode != "oom" {
		t.Fatalf("admission = %+v, %s, %v", accepted, disposition, err)
	}
	stored, err := db.Deployment(ctx, accepted.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.FaultMode != "oom" {
		t.Fatalf("stored fault mode = %q, want oom", stored.FaultMode)
	}

	if err := db.Fail(ctx, Failure{
		Transition: Transition{DeployID: accepted.ID, From: domain.Pending, To: domain.Failed, Now: now.Add(time.Second)},
		Reason:     "test_cleanup", FailureThreshold: 3,
	}); err != nil {
		t.Fatal(err)
	}
	legacy, disposition, err := db.Admit(ctx, Admission{
		Deployment: domain.Deployment{
			ID: "fault-mode-default", Service: "app", Trigger: domain.CLI,
			Artifact:   domain.Artifact{Version: "v2"},
			TargetSlot: domain.Blue, State: domain.Pending,
		},
		InstanceID: "instance", PID: 99, Now: now.Add(2 * time.Second), LockExpiresAt: now.Add(time.Minute),
	})
	if err != nil || disposition != domain.Accepted || legacy.FaultMode != "none" {
		t.Fatalf("legacy admission = %+v, %s, %v", legacy, disposition, err)
	}
}

func TestAdmitRejectsInvalidOpenAndDeduplicatesWebhookBeforeLock(t *testing.T) {
	db, ctx, now := newTransactionTestDB(t)
	_, _, err := db.Admit(ctx, Admission{
		Deployment: domain.Deployment{
			ID: "missing-service", Service: "missing", Trigger: domain.CLI,
			Artifact: domain.Artifact{Version: "v1"}, TargetSlot: domain.Blue, State: domain.Pending,
		},
		InstanceID: "instance", PID: 10, Now: now, LockExpiresAt: now.Add(time.Minute),
	})
	requireTransactionError(t, err, domain.ErrNotFound)

	execTransactionFixture(t, db, "UPDATE services SET circuit_state = 'OPEN', circuit_opened_at = ? WHERE name = 'app'", now.UnixMilli())
	_, _, err = db.Admit(ctx, Admission{
		Deployment: domain.Deployment{
			ID: "open-service", Service: "app", Trigger: domain.CLI,
			Artifact: domain.Artifact{Version: "v1"}, TargetSlot: domain.Blue, State: domain.Pending,
		},
		InstanceID: "instance", PID: 10, Now: now, LockExpiresAt: now.Add(time.Minute),
	})
	requireTransactionError(t, err, domain.ErrCircuitOpen)

	execTransactionFixture(t, db, "UPDATE services SET circuit_state = 'CLOSED', circuit_opened_at = NULL WHERE name = 'app'")
	first := admissionFor("webhook-1", domain.Webhook, "v2", now)
	original, disposition, err := db.Admit(ctx, first)
	if err != nil || disposition != domain.Accepted {
		t.Fatalf("first webhook admission = %+v, %s, %v", original, disposition, err)
	}
	duplicate := first
	duplicate.Deployment.ID = "webhook-2"
	duplicate.InstanceID = "different"
	duplicate.PID = 20
	duplicate.Now = now.Add(time.Second)
	got, disposition, err := db.Admit(ctx, duplicate)
	if err != nil {
		t.Fatal(err)
	}
	if disposition != domain.Duplicate || got.ID != original.ID {
		t.Fatalf("duplicate admission = %+v, %s, want original and duplicate", got, disposition)
	}
	var deployments, locks int
	if err := db.readDB.QueryRowContext(ctx, "SELECT count(*) FROM deployments").Scan(&deployments); err != nil {
		t.Fatal(err)
	}
	if err := db.readDB.QueryRowContext(ctx, "SELECT count(*) FROM service_locks").Scan(&locks); err != nil {
		t.Fatal(err)
	}
	if deployments != 1 || locks != 1 {
		t.Fatalf("duplicate effects = deployments %d, locks %d, want 1, 1", deployments, locks)
	}
}

func TestAdmitPersistsRollbackReferenceAndPreservesNormalNull(t *testing.T) {
	tests := []struct {
		name    string
		trigger domain.Trigger
		normal  bool
	}{
		{name: "auto rollback", trigger: domain.AutoRollback},
		{name: "manual rollback", trigger: domain.ManualRollback},
		{name: "cli", trigger: domain.CLI, normal: true},
		{name: "webhook", trigger: domain.Webhook, normal: true},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			db, ctx, now := newTransactionTestDB(t)
			targetID := "target-" + strings.ReplaceAll(testCase.name, " ", "-")
			seedCompletedDeployment(t, db, targetID, "app", "stable", "app:stable",
				"sha256:"+strings.Repeat("a", 64), now)

			admission := admissionFor("admitted-"+strings.ReplaceAll(testCase.name, " ", "-"),
				testCase.trigger, "v2", now.Add(time.Second))
			if !testCase.normal {
				admission.Deployment.RollbackOf = &targetID
			}
			deployment, disposition, err := db.Admit(ctx, admission)
			if err != nil {
				t.Fatalf("Admit returned error: %v", err)
			}
			if disposition != domain.Accepted {
				t.Fatalf("Admit disposition = %s, want accepted", disposition)
			}
			if testCase.normal && deployment.RollbackOf != nil {
				t.Fatalf("normal deployment rollback_of = %q, want nil", *deployment.RollbackOf)
			}
			if !testCase.normal && (deployment.RollbackOf == nil || *deployment.RollbackOf != targetID) {
				t.Fatalf("admitted deployment rollback_of = %v, want %q", deployment.RollbackOf, targetID)
			}

			var rollbackOf sql.NullString
			if err := db.readDB.QueryRowContext(ctx,
				"SELECT rollback_of FROM deployments WHERE id = ?", deployment.ID,
			).Scan(&rollbackOf); err != nil {
				t.Fatal(err)
			}
			want := sql.NullString{String: targetID, Valid: !testCase.normal}
			if testCase.normal {
				want = sql.NullString{}
			}
			if rollbackOf != want {
				t.Fatalf("stored rollback_of = %v, want %v", rollbackOf, want)
			}
		})
	}
}

func TestAdmitRejectsInvalidRollbackReferenceWithoutEffects(t *testing.T) {
	db, ctx, now := newTransactionTestDB(t)
	if err := db.RegisterServices(ctx, []string{"other"}, now); err != nil {
		t.Fatal(err)
	}
	seedCompletedDeployment(t, db, "other-target", "other", "stable", "other:stable",
		"sha256:"+strings.Repeat("b", 64), now)

	tests := []struct {
		name       string
		rollbackOf *string
	}{
		{name: "missing", rollbackOf: nil},
		{name: "cross service", rollbackOf: stringPtr("other-target")},
		{name: "nonexistent", rollbackOf: stringPtr("missing-target")},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			admission := admissionFor("invalid-"+strings.ReplaceAll(testCase.name, " ", "-"),
				domain.ManualRollback, "v2", now)
			admission.Deployment.RollbackOf = testCase.rollbackOf
			_, _, err := db.Admit(ctx, admission)
			if !errors.Is(err, domain.ErrInvalidInput) {
				t.Fatalf("Admit error = %v, want ErrInvalidInput", err)
			}

			var deployments, locks int
			if err := db.readDB.QueryRowContext(ctx,
				"SELECT count(*) FROM deployments WHERE id = ?", admission.Deployment.ID,
			).Scan(&deployments); err != nil {
				t.Fatal(err)
			}
			if err := db.readDB.QueryRowContext(ctx,
				"SELECT count(*) FROM service_locks WHERE deploy_id = ?", admission.Deployment.ID,
			).Scan(&locks); err != nil {
				t.Fatal(err)
			}
			if deployments != 0 || locks != 0 {
				t.Fatalf("invalid rollback effects = deployments %d, locks %d, want 0, 0", deployments, locks)
			}
		})
	}
}

func TestHasStableQueryErrorRollsBackSchemaRename(t *testing.T) {
	db, ctx, _ := newTransactionTestDB(t)
	err := db.withWriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "ALTER TABLE services RENAME TO services_broken"); err != nil {
			return err
		}
		stable, err := hasStable(tx, ctx, "app")
		if err == nil {
			t.Fatal("hasStable succeeded after services was renamed")
		}
		if stable {
			t.Fatal("hasStable reported a stable deployment after query failure")
		}
		return err
	})
	if err == nil {
		t.Fatal("withWriteTx committed after hasStable query failure")
	}

	var service string
	if err := db.readDB.QueryRowContext(ctx, "SELECT name FROM services WHERE name = 'app'").Scan(&service); err != nil {
		t.Fatalf("services table after rollback: %v", err)
	}
}

func TestLifecycleT7T8T9AndOwnerCASAreAtomic(t *testing.T) {
	db, ctx, now := newTransactionTestDB(t)
	seedTransactionDeployment(t, db, "switching", "app", domain.Switching, now)
	seedTransactionLock(t, db, "app", "switching", now)
	execTransactionFixture(t, db, `
		UPDATE deployments SET image_tag = 'app:v1', image_sha256 = ? WHERE id = 'switching'`,
		"sha256:"+strings.Repeat("1", 64))
	switchedAt := now.Add(time.Second)
	deadline := now.Add(time.Minute)
	if err := db.EnterObservation(ctx, Switched{
		Transition:  Transition{DeployID: "switching", From: domain.Switching, To: domain.Observing, Now: switchedAt},
		ContainerID: "new-container", SwitchedAt: switchedAt, ObservationDeadline: deadline,
	}, "new-instance", 501); err != nil {
		t.Fatal(err)
	}
	var slot domain.Slot
	if err := db.readDB.QueryRowContext(ctx, "SELECT active_slot FROM services WHERE name = 'app'").Scan(&slot); err != nil {
		t.Fatal(err)
	}
	if slot != domain.Blue {
		t.Fatalf("active slot = %s, want blue", slot)
	}
	assertTransactionLock(t, db, domain.Lock{
		Service: "app", DeployID: "switching", HolderInstanceID: "new-instance", HolderPID: 501,
		AcquiredAt: now, ExpiresAt: now.Add(time.Second),
	})

	execTransactionFixture(t, db, "DELETE FROM service_locks WHERE service_name = 'app'")
	requireTransactionError(t, db.EnterObservation(ctx, Switched{
		Transition:  Transition{DeployID: "switching", From: domain.Switching, To: domain.Observing, Now: now.Add(2 * time.Second)},
		ContainerID: "wrong-container", SwitchedAt: now.Add(2 * time.Second), ObservationDeadline: now.Add(time.Minute),
	}, "wrong-instance", 502), domain.ErrConflict)
	assertTransactionDeployment(t, db, "switching", domain.Observing, switchedAt, "app:v1",
		"sha256:"+strings.Repeat("1", 64), "new-container")

	seedTransactionDeployment(t, db, "draining", "app", domain.Switching, now.Add(3*time.Second))
	seedTransactionLock(t, db, "app", "draining", now.Add(3*time.Second))
	drainSwitchedAt := now.Add(4 * time.Second)
	if err := db.Fail(ctx, Failure{
		Transition: Transition{DeployID: "draining", From: domain.Switching, To: domain.Failed, Now: now.Add(5 * time.Second)},
		Reason:     "drain_timeout_in_flight", ActiveSlot: ptrSlot(domain.Green), SwitchedAt: &drainSwitchedAt,
		FailureThreshold: 3,
	}); err != nil {
		t.Fatal(err)
	}
	var observationDeadline sql.NullInt64
	var persistedSwitched int64
	if err := db.readDB.QueryRowContext(ctx, `
		SELECT switched_at, observation_deadline FROM deployments WHERE id = 'draining'`,
	).Scan(&persistedSwitched, &observationDeadline); err != nil {
		t.Fatal(err)
	}
	if persistedSwitched != drainSwitchedAt.UnixMilli() || observationDeadline.Valid {
		t.Fatalf("drain anchor = switched %d, deadline %v, want %d and NULL", persistedSwitched, observationDeadline, drainSwitchedAt.UnixMilli())
	}
	var lockCount int
	if err := db.readDB.QueryRowContext(ctx, "SELECT count(*) FROM service_locks").Scan(&lockCount); err != nil {
		t.Fatal(err)
	}
	if lockCount != 0 {
		t.Fatalf("locks after T8 = %d, want 0", lockCount)
	}

	seedCompletedDeployment(t, db, "success", "app", "v2", "app:v2", "sha256:"+strings.Repeat("2", 64), now.Add(10*time.Second))
	execTransactionFixture(t, db, `
		UPDATE services SET circuit_state = 'CLOSED', circuit_opened_at = NULL, consecutive_failures = 1`)
	seedTransactionDeployment(t, db, "observing-success", "app", domain.Observing, now.Add(20*time.Second))
	seedTransactionLock(t, db, "app", "observing-success", now.Add(20*time.Second))
	execTransactionFixture(t, db, `
		UPDATE deployments SET image_tag = 'app:v3', image_sha256 = ?, container_id = 'c3',
			switched_at = ?, observation_deadline = ? WHERE id = 'observing-success'`,
		"sha256:"+strings.Repeat("3", 64), now.Add(20*time.Second).UnixMilli(), now.Add(time.Minute).UnixMilli())
	if err := db.Complete(ctx, Completion{
		Transition:       Transition{DeployID: "observing-success", From: domain.Observing, To: domain.Succeeded, Now: now.Add(30 * time.Second)},
		FailureThreshold: 3,
	}); err != nil {
		t.Fatal(err)
	}
	service, err := db.Status(ctx, "app")
	if err != nil {
		t.Fatal(err)
	}
	if service.Service.Stable == nil || service.Service.Stable.DeployID != "observing-success" ||
		service.Service.ConsecutiveFailures != 0 || service.Service.Circuit != domain.Closed {
		t.Fatalf("completed service = %+v, want new stable and cleared circuit", service.Service)
	}
}

func TestReadsHistoryStatusAndPreviousStableUseStableOrdering(t *testing.T) {
	db, ctx, now := newTransactionTestDB(t)
	seedCompletedDeployment(t, db, "older", "app", "v1", "app:v1", "sha256:"+strings.Repeat("1", 64), now)
	seedCompletedDeployment(t, db, "same-time-high", "app", "v2", "app:v2", "sha256:"+strings.Repeat("2", 64), now.Add(time.Second))
	seedCompletedDeployment(t, db, "same-time-low", "app", "v3", "app:v3", "sha256:"+strings.Repeat("3", 64), now.Add(time.Second))
	if err := db.RegisterServices(ctx, []string{"app"}, now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	current, err := db.Deployment(ctx, "same-time-low")
	if err != nil {
		t.Fatal(err)
	}
	if current.ID != "same-time-low" || current.FinishedAt == nil || current.FinishedAt.Location() != time.UTC {
		t.Fatalf("deployment read = %+v, want UTC terminal timestamps", current)
	}
	previous, err := db.PreviousStable(ctx, "app", "same-time-low")
	if err != nil {
		t.Fatal(err)
	}
	if previous.ID != "same-time-high" {
		t.Fatalf("previous stable = %s, want same-time-high", previous.ID)
	}
	page, err := db.History(ctx, domain.HistoryQuery{Service: "app", Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 2 || page.Items[0].ID != "same-time-low" || page.Items[1].ID != "same-time-high" ||
		page.NextBeforeID != "same-time-high" {
		t.Fatalf("history page = %+v, want stable cursor ordering", page)
	}
	next, err := db.History(ctx, domain.HistoryQuery{Service: "app", BeforeID: page.NextBeforeID, Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(next.Items) != 1 || next.Items[0].ID != "older" || next.NextBeforeID != "" {
		t.Fatalf("history next page = %+v, want older only", next)
	}
	status, err := db.Status(ctx, "app")
	if err != nil {
		t.Fatal(err)
	}
	if status.Current != nil || status.Lock != nil {
		t.Fatalf("terminal status = %+v, want no current deployment or lock", status)
	}
}

func TestCommitFaultDeduplicatesIncidentAndRollback(t *testing.T) {
	db, ctx, now := newTransactionTestDB(t)
	seedCompletedDeployment(t, db, "stable", "app", "stable", "app:stable",
		"sha256:"+strings.Repeat("a", 64), now.Add(-2*time.Minute))
	seedTransactionDeployment(t, db, "observing", "app", domain.Observing, now)
	seedTransactionLock(t, db, "app", "observing", now)
	execTransactionFixture(t, db, `
		UPDATE services SET active_slot = 'blue', stable_deploy_id = 'stable',
			stable_version = 'stable', stable_image_tag = 'app:stable',
			stable_image_sha256 = ? WHERE name = 'app'`,
		"sha256:"+strings.Repeat("a", 64))

	incident := incidentFor("observing", now)
	commit := faultCommitFor(incident, now)
	got, err := db.CommitFault(ctx, commit)
	if err != nil {
		t.Fatal(err)
	}
	if got.Disposition != domain.Accepted || got.Rollback == nil || got.Rollback.ID != "rollback-1" {
		t.Fatalf("first fault result = %+v, want accepted rollback-1", got)
	}

	duplicateCommit := commit
	duplicateCommit.Rollback = rollbackDeployment("rollback-2", "observing")
	got, err = db.CommitFault(ctx, duplicateCommit)
	if err != nil {
		t.Fatal(err)
	}
	if got.Disposition != domain.Duplicate || got.Rollback != nil {
		t.Fatalf("duplicate fault result = %+v, want duplicate without rollback", got)
	}

	var incidents, rollbacks, failures int
	var state domain.State
	if err := db.readDB.QueryRowContext(ctx, `
		SELECT
			(SELECT count(*) FROM incident_reports),
			(SELECT count(*) FROM deployments WHERE trigger_type = 'auto_rollback'),
			(SELECT consecutive_failures FROM services WHERE name = 'app'),
			(SELECT status FROM deployments WHERE id = 'observing')`).Scan(&incidents, &rollbacks, &failures, &state); err != nil {
		t.Fatal(err)
	}
	if incidents != 1 || rollbacks != 1 || failures != 1 || state != domain.Failed {
		t.Fatalf("dedup effects = incidents %d, rollbacks %d, failures %d, state %s, want 1, 1, 1, FAILED",
			incidents, rollbacks, failures, state)
	}
	assertTransactionLock(t, db, domain.Lock{
		Service: "app", DeployID: "rollback-1", HolderInstanceID: "rollback-instance", HolderPID: 456,
		AcquiredAt: now, ExpiresAt: now.Add(time.Minute),
	})
	incidentRead, err := db.Incident(ctx, incident.ID)
	if err != nil {
		t.Fatal(err)
	}
	if incidentRead != incident {
		t.Fatalf("incident read = %+v, want %+v", incidentRead, incident)
	}
}

func TestLatestIncidentUsesDatabaseOrder(t *testing.T) {
	db, ctx, now := newTransactionTestDB(t)
	seedTransactionDeployment(t, db, "deployment", "app", domain.Failed, now)
	execTransactionFixture(t, db, `
		INSERT INTO incident_reports (id, service_name, deploy_id, trigger_source, summary, report_path, dedup_key, created_at)
		VALUES
			('older', 'app', 'deployment', 'alertmanager', 'older', 'reports/older', 'older-key', ?),
			('newer', 'app', 'deployment', 'docker_die', 'newer', 'reports/newer', 'newer-key', ?)`,
		now.UnixMilli(), now.Add(time.Second).UnixMilli())

	incident, err := db.LatestIncident(ctx, "deployment")
	if err != nil {
		t.Fatal(err)
	}
	if incident.ID != "newer" || incident.ReportBasePath != "reports/newer" ||
		incident.Identity.DeployID != "deployment" || incident.Identity.Version != "v1" ||
		incident.Identity.Slot != domain.Blue {
		t.Fatalf("latest incident = %+v", incident)
	}
}

func TestCommitFaultRollsBackOnIdentityBaselineAndLockMismatch(t *testing.T) {
	tests := []struct {
		name   string
		setup  func(*testing.T, *DB, time.Time, domain.Incident)
		mutate func(*FaultCommit)
	}{
		{
			name: "identity mismatch",
			mutate: func(commit *FaultCommit) {
				commit.Incident.Identity.Version = "wrong-version"
			},
		},
		{
			name: "baseline mismatch",
			setup: func(t *testing.T, db *DB, now time.Time, incident domain.Incident) {
				execTransactionFixture(t, db, `
					UPDATE services SET stable_version = 'changed' WHERE name = 'app'`)
			},
		},
		{
			name: "lock mismatch",
			setup: func(t *testing.T, db *DB, now time.Time, incident domain.Incident) {
				execTransactionFixture(t, db, `
					DELETE FROM service_locks WHERE service_name = 'app' AND deploy_id = 'observing'`)
			},
		},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			db, ctx, now := newTransactionTestDB(t)
			seedCompletedDeployment(t, db, "stable", "app", "stable", "app:stable",
				"sha256:"+strings.Repeat("a", 64), now.Add(-2*time.Minute))
			seedTransactionDeployment(t, db, "observing", "app", domain.Observing, now)
			seedTransactionLock(t, db, "app", "observing", now)
			execTransactionFixture(t, db, `
				UPDATE services SET active_slot = 'blue', stable_deploy_id = 'stable',
					stable_version = 'stable', stable_image_tag = 'app:stable',
					stable_image_sha256 = ? WHERE name = 'app'`,
				"sha256:"+strings.Repeat("a", 64))
			incident := incidentFor("observing", now)
			if testCase.setup != nil {
				testCase.setup(t, db, now, incident)
			}
			commit := faultCommitFor(incident, now)
			if testCase.mutate != nil {
				testCase.mutate(&commit)
			}

			_, err := db.CommitFault(ctx, commit)
			if err == nil {
				t.Fatal("CommitFault succeeded for invalid input")
			}
			var incidents, rollbacks, failures int
			var state domain.State
			if err := db.readDB.QueryRowContext(ctx, `
				SELECT
					(SELECT count(*) FROM incident_reports),
					(SELECT count(*) FROM deployments WHERE trigger_type = 'auto_rollback'),
					(SELECT consecutive_failures FROM services WHERE name = 'app'),
					(SELECT status FROM deployments WHERE id = 'observing')`).Scan(&incidents, &rollbacks, &failures, &state); err != nil {
				t.Fatal(err)
			}
			if incidents != 0 || rollbacks != 0 || failures != 0 || state != domain.Observing {
				t.Fatalf("failed fault effects = incidents %d, rollbacks %d, failures %d, state %s, want 0, 0, 0, OBSERVING",
					incidents, rollbacks, failures, state)
			}
			if testCase.name == "lock mismatch" {
				var lockCount int
				if err := db.readDB.QueryRowContext(ctx, "SELECT count(*) FROM service_locks WHERE service_name = 'app'").Scan(&lockCount); err != nil {
					t.Fatal(err)
				}
				if lockCount != 0 {
					t.Fatalf("lock mismatch retained %d locks, want 0", lockCount)
				}
			} else {
				assertTransactionLock(t, db, domain.Lock{
					Service: "app", DeployID: "observing", HolderInstanceID: "original", HolderPID: 123,
					AcquiredAt: now, ExpiresAt: now.Add(time.Second),
				})
			}
		})
	}
}

func TestCommitFaultCooldownRecordsIncidentWithoutRollback(t *testing.T) {
	db, ctx, now := newTransactionTestDB(t)
	seedCompletedDeployment(t, db, "stable", "app", "stable", "app:stable",
		"sha256:"+strings.Repeat("a", 64), now.Add(-2*time.Minute))
	seedTransactionDeployment(t, db, "observing", "app", domain.Observing, now)
	seedTransactionLock(t, db, "app", "observing", now)
	execTransactionFixture(t, db, `
		UPDATE services SET active_slot = 'blue', stable_deploy_id = 'stable',
			stable_version = 'stable', stable_image_tag = 'app:stable',
			stable_image_sha256 = ?, last_rollback_at = ? WHERE name = 'app'`,
		"sha256:"+strings.Repeat("a", 64), now.Add(-time.Second).UnixMilli())

	incident := incidentFor("observing", now)
	commit := faultCommitFor(incident, now)
	commit.Cooldown = time.Minute
	result, err := db.CommitFault(ctx, commit)
	if err != nil {
		t.Fatal(err)
	}
	if result.Disposition != domain.Accepted || result.Rollback != nil || result.Opened {
		t.Fatalf("cooldown fault result = %+v, want accepted without rollback and CLOSED", result)
	}
	var incidents, failures, rollbacks int
	var state domain.State
	var circuit domain.Circuit
	if err := db.readDB.QueryRowContext(ctx, `
		SELECT
			(SELECT count(*) FROM incident_reports),
			(SELECT consecutive_failures FROM services WHERE name = 'app'),
			(SELECT count(*) FROM deployments WHERE trigger_type = 'auto_rollback' AND rollback_of = 'auto-observing'),
			(SELECT status FROM deployments WHERE id = 'observing'),
			(SELECT circuit_state FROM services WHERE name = 'app')`).Scan(
		&incidents, &failures, &rollbacks, &state, &circuit); err != nil {
		t.Fatal(err)
	}
	if incidents != 1 || failures != 1 || rollbacks != 0 || state != domain.Failed || circuit != domain.Closed {
		t.Fatalf("cooldown effects = incidents %d, failures %d, rollbacks %d, state %s, circuit %s",
			incidents, failures, rollbacks, state, circuit)
	}
	if err := db.readDB.QueryRowContext(ctx, `
		SELECT count(*) FROM service_locks WHERE service_name = 'app'`).Scan(&rollbacks); err != nil {
		t.Fatal(err)
	}
	if rollbacks != 0 {
		t.Fatalf("cooldown lock count = %d, want 0", rollbacks)
	}
}

func TestCommitFaultOpensAndReleasesWithoutStableOrAtThreshold(t *testing.T) {
	tests := []struct {
		name       string
		stable     bool
		failures   int64
		wantOpened bool
	}{
		{name: "no stable", stable: false, failures: 0, wantOpened: true},
		{name: "threshold", stable: true, failures: 2, wantOpened: true},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			db, ctx, now := newTransactionTestDB(t)
			if testCase.stable {
				seedCompletedDeployment(t, db, "stable", "app", "stable", "app:stable",
					"sha256:"+strings.Repeat("a", 64), now.Add(-2*time.Minute))
				execTransactionFixture(t, db, `
					UPDATE services SET stable_deploy_id = 'stable',
						stable_version = 'stable', stable_image_tag = 'app:stable',
						stable_image_sha256 = ? WHERE name = 'app'`,
					"sha256:"+strings.Repeat("a", 64))
			}
			seedTransactionDeployment(t, db, "observing", "app", domain.Observing, now)
			seedTransactionLock(t, db, "app", "observing", now)
			execTransactionFixture(t, db, `
				UPDATE services SET consecutive_failures = ? WHERE name = 'app'`,
				testCase.failures)
			incident := incidentFor("observing", now)
			commit := faultCommitFor(incident, now)
			commit.Rollback = nil
			result, err := db.CommitFault(ctx, commit)
			if err != nil {
				t.Fatal(err)
			}
			if result.Disposition != domain.Accepted || result.Rollback != nil || result.Opened != testCase.wantOpened {
				t.Fatalf("fault result = %+v, want accepted opened=%t", result, testCase.wantOpened)
			}
			var circuit domain.Circuit
			var lockCount int
			if err := db.readDB.QueryRowContext(ctx, `
				SELECT circuit_state FROM services WHERE name = 'app'`).Scan(&circuit); err != nil {
				t.Fatal(err)
			}
			if err := db.readDB.QueryRowContext(ctx, `
				SELECT count(*) FROM service_locks WHERE service_name = 'app'`).Scan(&lockCount); err != nil {
				t.Fatal(err)
			}
			if circuit != domain.Open || lockCount != 0 {
				t.Fatalf("opened effects = circuit %s, locks %d, want OPEN and 0", circuit, lockCount)
			}
		})
	}
}

func TestCommitFaultAutoRollbackFailureNeverRecurses(t *testing.T) {
	db, ctx, now := newTransactionTestDB(t)
	seedTransactionDeployment(t, db, "auto-observing", "app", domain.Observing, now)
	seedTransactionLock(t, db, "app", "auto-observing", now)
	seedCompletedDeployment(t, db, "source", "app", "source", "app:source",
		"sha256:"+strings.Repeat("a", 64), now.Add(-2*time.Minute))
	execTransactionFixture(t, db, `
		UPDATE deployments SET trigger_type = 'auto_rollback', rollback_of = 'source'
		WHERE id = 'auto-observing'`)
	execTransactionFixture(t, db, `
		UPDATE services SET consecutive_failures = 2 WHERE name = 'app'`)

	incident := incidentFor("auto-observing", now)
	commit := faultCommitFor(incident, now)
	commit.Rollback = rollbackDeployment("rollback-ignored", "auto-observing")
	result, err := db.CommitFault(ctx, commit)
	if err != nil {
		t.Fatal(err)
	}
	if result.Disposition != domain.Accepted || result.Rollback != nil || !result.Opened {
		t.Fatalf("auto rollback fault result = %+v, want accepted open without recursion", result)
	}
	var circuit domain.Circuit
	var failures, rollbacks, lockCount int
	if err := db.readDB.QueryRowContext(ctx, `
		SELECT
			(SELECT circuit_state FROM services WHERE name = 'app'),
			(SELECT consecutive_failures FROM services WHERE name = 'app'),
			(SELECT count(*) FROM deployments WHERE trigger_type = 'auto_rollback' AND rollback_of = 'auto-observing'),
			(SELECT count(*) FROM service_locks WHERE service_name = 'app')`).Scan(
		&circuit, &failures, &rollbacks, &lockCount); err != nil {
		t.Fatal(err)
	}
	if circuit != domain.Open || failures != 2 || rollbacks != 0 || lockCount != 0 {
		t.Fatalf("auto failure effects = circuit %s, failures %d, rollbacks %d, locks %d, want OPEN, 2, 0, 0",
			circuit, failures, rollbacks, lockCount)
	}
}

func TestRecordIncidentForActiveTerminalDeploymentIsImmutable(t *testing.T) {
	for _, state := range []domain.State{domain.Succeeded, domain.Failed} {
		t.Run(string(state), func(t *testing.T) {
			db, ctx, now := newTransactionTestDB(t)
			if state == domain.Failed {
				execTransactionFixture(t, db, `
					INSERT INTO deployments (id, service_name, trigger_type, version, image_tag, image_sha256,
						target_slot, status, error_reason, created_at, updated_at, finished_at, switched_at, observation_deadline, container_id)
					VALUES ('terminal', 'app', 'cli', 'v1', 'app:v1', ?, 'blue', 'FAILED', 'failed', ?, ?, ?, ?, ?, 'terminal-container')`,
					"sha256:"+strings.Repeat("1", 64), now.UnixMilli(), now.UnixMilli(), now.UnixMilli(), now.UnixMilli(), now.Add(time.Minute).UnixMilli())
			} else {
				seedTransactionDeployment(t, db, "terminal", "app", state, now)
			}
			incident := incidentFor("terminal", now)
			disposition, err := db.RecordIncident(ctx, incident)
			if err != nil {
				t.Fatal(err)
			}
			if disposition != domain.Accepted {
				t.Fatalf("RecordIncident disposition = %s, want accepted", disposition)
			}
			duplicate, err := db.RecordIncident(ctx, incident)
			if err != nil {
				t.Fatal(err)
			}
			if duplicate != domain.Duplicate {
				t.Fatalf("duplicate RecordIncident disposition = %s, want duplicate", duplicate)
			}
			var failures, locks, reports int
			var gotState domain.State
			if err := db.readDB.QueryRowContext(ctx, `
				SELECT
					(SELECT consecutive_failures FROM services WHERE name = 'app'),
					(SELECT count(*) FROM service_locks WHERE service_name = 'app'),
					(SELECT count(*) FROM incident_reports),
					(SELECT status FROM deployments WHERE id = 'terminal')`).Scan(
				&failures, &locks, &reports, &gotState); err != nil {
				t.Fatal(err)
			}
			if failures != 0 || locks != 0 || reports != 1 || gotState != state {
				t.Fatalf("terminal incident effects = failures %d, locks %d, reports %d, state %s",
					failures, locks, reports, gotState)
			}
		})
	}
}

func TestConcurrentFaultDedupAndSQLiteIntegrity(t *testing.T) {
	db, ctx, now := newTransactionTestDB(t)
	seedCompletedDeployment(t, db, "stable", "app", "stable", "app:stable",
		"sha256:"+strings.Repeat("a", 64), now.Add(-2*time.Minute))
	seedTransactionDeployment(t, db, "observing", "app", domain.Observing, now)
	seedTransactionLock(t, db, "app", "observing", now)
	execTransactionFixture(t, db, `
		UPDATE services SET active_slot = 'blue', stable_deploy_id = 'stable',
			stable_version = 'stable', stable_image_tag = 'app:stable', stable_image_sha256 = ?
		WHERE name = 'app'`, "sha256:"+strings.Repeat("a", 64))

	const callers = 12
	results := make(chan FaultResult, callers)
	errorsOut := make(chan error, callers)
	var group sync.WaitGroup
	for i := 0; i < callers; i++ {
		group.Add(1)
		go func() {
			defer group.Done()
			incident := incidentFor("observing", now)
			commit := faultCommitFor(incident, now)
			commit.Rollback = rollbackDeployment("rollback-concurrent", "observing")
			result, err := db.CommitFault(ctx, commit)
			results <- result
			errorsOut <- err
		}()
	}
	group.Wait()
	close(results)
	close(errorsOut)

	accepted, duplicates := 0, 0
	for result := range results {
		switch result.Disposition {
		case domain.Accepted:
			accepted++
		case domain.Duplicate:
			duplicates++
		default:
			t.Fatalf("unexpected concurrent fault disposition: %s", result.Disposition)
		}
	}
	for err := range errorsOut {
		if err != nil {
			t.Fatalf("concurrent fault error: %v", err)
		}
	}
	if accepted != 1 || duplicates != callers-1 {
		t.Fatalf("concurrent fault outcomes = accepted %d, duplicate %d, want 1, %d", accepted, duplicates, callers-1)
	}
	var integrity, foreignKeys string
	if err := db.writeDB.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&integrity); err != nil {
		t.Fatal(err)
	}
	if integrity != "ok" {
		t.Fatalf("integrity_check = %q, want ok", integrity)
	}
	if err := db.writeDB.QueryRowContext(ctx, "PRAGMA foreign_key_check").Scan(&foreignKeys); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("foreign_key_check error = %v, want no rows", err)
	}
}

func incidentFor(deployID string, now time.Time) domain.Incident {
	return domain.Incident{
		ID: "r-" + deployID,
		Identity: domain.Identity{
			Service: "app", DeployID: deployID, Version: "v1", Slot: domain.Blue,
		},
		Source:         domain.Alertmanager,
		DedupKey:       "incident:" + deployID,
		Summary:        "fault observed",
		ReportBasePath: "reports/" + deployID,
		CreatedAt:      now,
	}
}

func rollbackDeployment(id, rollbackOf string) *domain.Deployment {
	return &domain.Deployment{
		ID: id, Service: "app", Trigger: domain.AutoRollback, Artifact: domain.Artifact{
			Version: "stable", ImageTag: "app:stable", ImageSHA256: "sha256:" + strings.Repeat("a", 64),
		},
		TargetSlot: domain.Green, State: domain.Pending, RollbackOf: stringPtr(rollbackOf),
	}
}

func faultCommitFor(incident domain.Incident, now time.Time) FaultCommit {
	return FaultCommit{
		Transition: Transition{
			DeployID: incident.Identity.DeployID, From: domain.Observing, To: domain.Failed, Now: now.Add(time.Second),
		},
		Incident:            incident,
		ExpectedStable:      &domain.Stable{DeployID: "stable", Artifact: domain.Artifact{Version: "stable", ImageTag: "app:stable", ImageSHA256: "sha256:" + strings.Repeat("a", 64)}},
		StableImageVerified: true,
		FailureThreshold:    3,
		Rollback:            rollbackDeployment("rollback-1", incident.Identity.DeployID),
		InstanceID:          "rollback-instance",
		PID:                 456,
		LockExpiresAt:       now.Add(time.Minute),
	}
}

func admissionFor(id string, trigger domain.Trigger, version string, now time.Time) Admission {
	return Admission{
		Deployment: domain.Deployment{
			ID: id, Service: "app", Trigger: trigger,
			SourceRepository: func() string {
				if trigger == domain.Webhook {
					return "example/repo"
				}
				return ""
			}(),
			SourceRef: func() string {
				if trigger == domain.Webhook {
					return "refs/heads/main"
				}
				return ""
			}(),
			Artifact: domain.Artifact{Version: version}, TargetSlot: domain.Blue, State: domain.Pending,
		},
		InstanceID: "instance", PID: 99, Now: now, LockExpiresAt: now.Add(time.Minute),
		WebhookWindow: time.Minute,
	}
}

func ptrSlot(slot domain.Slot) *domain.Slot {
	return &slot
}

func stringPtr(value string) *string {
	return &value
}

func seedCompletedDeployment(t *testing.T, db *DB, id, service, version, tag, digest string, at time.Time) {
	t.Helper()
	execTransactionFixture(t, db, `
		INSERT INTO deployments (id, service_name, trigger_type, version, image_tag, image_sha256,
			target_slot, status, created_at, updated_at, finished_at, switched_at, observation_deadline, container_id)
		VALUES (?, ?, 'cli', ?, ?, ?, 'blue', 'SUCCEEDED', ?, ?, ?, ?, ?, ?)`,
		id, service, version, tag, digest, at.UnixMilli(), at.UnixMilli(), at.UnixMilli(),
		at.UnixMilli(), at.Add(time.Minute).UnixMilli(), "container-"+id)
}

func newTransactionTestDB(t *testing.T) (*DB, context.Context, time.Time) {
	t.Helper()
	db := openTestDB(t, 1)
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	now := time.UnixMilli(1_700_000_000_123).UTC()
	execTransactionFixture(t, db, "INSERT INTO services (name, updated_at) VALUES ('app', ?)", now.UnixMilli())
	return db, t.Context(), now
}

func execTransactionFixture(t *testing.T, db *DB, statement string, args ...any) {
	t.Helper()
	if _, err := db.writeDB.ExecContext(t.Context(), statement, args...); err != nil {
		t.Fatal(err)
	}
}

func seedTransactionDeployment(t *testing.T, db *DB, id, service string, state domain.State, now time.Time) {
	t.Helper()
	var finishedAt any
	if state == domain.Failed || state == domain.Succeeded {
		finishedAt = now.UnixMilli()
	}
	var imageTag, imageDigest, containerID, switchedAt, observationDeadline any
	if state == domain.Observing || state == domain.Succeeded {
		imageTag = "app:v1"
		imageDigest = "sha256:" + strings.Repeat("0", 64)
		containerID = "container-" + id
		switchedAt = now.UnixMilli()
		observationDeadline = now.Add(time.Minute).UnixMilli()
	}
	execTransactionFixture(t, db, `
		INSERT INTO deployments (id, service_name, trigger_type, version, image_tag, image_sha256, target_slot,
			status, created_at, updated_at, finished_at, switched_at, observation_deadline, container_id)
		VALUES (?, ?, 'cli', 'v1', ?, ?, 'blue', ?, ?, ?, ?, ?, ?, ?)`,
		id, service, imageTag, imageDigest, state, now.UnixMilli(), now.UnixMilli(), finishedAt,
		switchedAt, observationDeadline, containerID)
}

func seedTransactionLock(t *testing.T, db *DB, service, id string, now time.Time) {
	t.Helper()
	execTransactionFixture(t, db, `
		INSERT INTO service_locks (service_name, deploy_id, holder_instance_id, holder_pid, acquired_at, expires_at)
		VALUES (?, ?, 'original', 123, ?, ?)`, service, id, now.UnixMilli(), now.Add(time.Second).UnixMilli())
}

func assertTransactionDeployment(t *testing.T, db *DB, id string, state domain.State, updated time.Time, tag, digest, container string) {
	t.Helper()
	var gotState domain.State
	var updatedAt int64
	var version string
	var gotTag, gotDigest, gotContainer sql.NullString
	err := db.readDB.QueryRowContext(t.Context(), `
		SELECT status, updated_at, version, image_tag, image_sha256, container_id FROM deployments WHERE id = ?`, id,
	).Scan(&gotState, &updatedAt, &version, &gotTag, &gotDigest, &gotContainer)
	if err != nil {
		t.Fatal(err)
	}
	if gotState != state || updatedAt != updated.UnixMilli() || version != "v1" ||
		gotTag != (sql.NullString{String: tag, Valid: tag != ""}) ||
		gotDigest != (sql.NullString{String: digest, Valid: digest != ""}) ||
		gotContainer != (sql.NullString{String: container, Valid: container != ""}) {
		t.Fatalf("deployment %s = (%s, %d, %s, %v, %v, %v), want (%s, %d, v1, %q, %q, %q)",
			id, gotState, updatedAt, version, gotTag, gotDigest, gotContainer, state, updated.UnixMilli(), tag, digest, container)
	}
}

func assertTransactionLock(t *testing.T, db *DB, want domain.Lock) {
	t.Helper()
	var got domain.Lock
	var acquired, expires int64
	err := db.readDB.QueryRowContext(t.Context(), `
		SELECT service_name, deploy_id, holder_instance_id, holder_pid, acquired_at, expires_at
		FROM service_locks WHERE service_name = ?`, want.Service,
	).Scan(&got.Service, &got.DeployID, &got.HolderInstanceID, &got.HolderPID, &acquired, &expires)
	if err != nil {
		t.Fatal(err)
	}
	got.AcquiredAt, got.ExpiresAt = time.UnixMilli(acquired).UTC(), time.UnixMilli(expires).UTC()
	if got != want {
		t.Fatalf("lock = %+v, want %+v", got, want)
	}
}

func requireTransactionError(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("error = %v, want %v", err, want)
	}
}

func TestCommitFaultOpensCircuitWhenStableImageUnverified(t *testing.T) {
	db, ctx, now := newTransactionTestDB(t)
	digest := "sha256:" + strings.Repeat("a", 64)
	seedCompletedDeployment(t, db, "stable", "app", "stable", "app:stable", digest, now.Add(-2*time.Minute))
	execTransactionFixture(t, db, `
		UPDATE services SET active_slot = 'blue', stable_deploy_id = 'stable',
			stable_version = 'stable', stable_image_tag = 'app:stable',
			stable_image_sha256 = ? WHERE name = 'app'`, digest)
	seedTransactionDeployment(t, db, "observing", "app", domain.Observing, now)
	seedTransactionLock(t, db, "app", "observing", now)

	incident := incidentFor("observing", now)
	commit := faultCommitFor(incident, now)
	commit.StableImageVerified = false
	commit.Rollback = nil

	result, err := db.CommitFault(ctx, commit)
	if err != nil {
		t.Fatal(err)
	}
	if result.Disposition != domain.Accepted || result.Rollback != nil || !result.Opened {
		t.Fatalf("unverified stable fault result = %+v, want Accepted Opened=true Rollback=nil", result)
	}
	var circuit domain.Circuit
	var openedAt sql.NullInt64
	var lockCount int
	if err := db.readDB.QueryRowContext(ctx, `
		SELECT circuit_state, circuit_opened_at, (SELECT count(*) FROM service_locks WHERE service_name = 'app')
		FROM services WHERE name = 'app'`).Scan(&circuit, &openedAt, &lockCount); err != nil {
		t.Fatal(err)
	}
	if circuit != domain.Open || !openedAt.Valid || lockCount != 0 {
		t.Fatalf("state = (%s, opened=%v, locks=%d), want OPEN with non-null circuit_opened_at and 0 locks", circuit, openedAt, lockCount)
	}
}
