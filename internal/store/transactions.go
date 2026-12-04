package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/moshe-233/DeployPulse/internal/domain"
)

func allowedTransition(from, to domain.State) bool {
	switch from {
	case domain.Pending:
		return to == domain.Building || to == domain.Failed
	case domain.Building:
		return to == domain.Prechecking || to == domain.Failed
	case domain.Prechecking:
		return to == domain.Switching || to == domain.Failed
	case domain.Switching:
		return to == domain.Observing || to == domain.Failed
	case domain.Observing:
		return to == domain.Succeeded || to == domain.Failed
	default:
		return false
	}
}

func (db *DB) withWriteTx(ctx context.Context, work func(*sql.Tx) error) (err error) {
	tx, err := db.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin write transaction: %w", err)
	}
	defer func() {
		if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
			err = errors.Join(err, fmt.Errorf("roll back write transaction: %w", rollbackErr))
		}
	}()

	if err := work(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit write transaction: %w", err)
	}
	return nil
}

func execExactlyOne(ctx context.Context, tx *sql.Tx, statement string, args ...any) error {
	result, err := tx.ExecContext(ctx, statement, args...)
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("read affected row count: %w", err)
	}
	if affected != 1 {
		return fmt.Errorf("%w: affected %d rows, expected 1", domain.ErrConflict, affected)
	}
	return nil
}

func (db *DB) RegisterServices(ctx context.Context, services []string, now time.Time) error {
	return db.withWriteTx(ctx, func(tx *sql.Tx) error {
		for _, service := range services {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO services (name, updated_at) VALUES (?, ?)
				ON CONFLICT (name) DO UPDATE SET updated_at = excluded.updated_at`,
				service, now.UnixMilli(),
			); err != nil {
				return fmt.Errorf("register service %q: %w", service, err)
			}
		}
		return nil
	})
}

func (db *DB) Advance(ctx context.Context, transition Transition) error {
	if (transition.To != domain.Building && transition.To != domain.Switching) || !allowedTransition(transition.From, transition.To) {
		return transitionError("advance", transition)
	}
	return db.withWriteTx(ctx, func(tx *sql.Tx) error {
		if err := execExactlyOne(ctx, tx, `
			UPDATE deployments SET status = ?, updated_at = ? WHERE id = ? AND status = ?`,
			transition.To, transition.Now.UnixMilli(), transition.DeployID, transition.From,
		); err != nil {
			return fmt.Errorf("advance deployment %q: %w", transition.DeployID, err)
		}
		return nil
	})
}

func (db *DB) Ready(ctx context.Context, result BuildResult) error {
	transition := result.Transition
	if transition.To != domain.Prechecking || !allowedTransition(transition.From, transition.To) {
		return transitionError("ready", transition)
	}
	if result.ContainerID == "" {
		return fmt.Errorf("ready deployment %q: %w: container ID is required", transition.DeployID, domain.ErrInvalidInput)
	}
	if result.Artifact.ImageTag == "" {
		return fmt.Errorf("ready deployment %q: %w: image tag is required", transition.DeployID, domain.ErrInvalidInput)
	}
	return db.withWriteTx(ctx, func(tx *sql.Tx) error {
		if err := execExactlyOne(ctx, tx, `
			UPDATE deployments SET status = ?, updated_at = ?, image_tag = ?, image_sha256 = ?, container_id = ?
			WHERE id = ? AND status = ?`, transition.To, transition.Now.UnixMilli(),
			result.Artifact.ImageTag, result.Artifact.ImageSHA256, result.ContainerID, transition.DeployID, transition.From,
		); err != nil {
			return fmt.Errorf("record build for deployment %q: %w", transition.DeployID, err)
		}
		return nil
	})
}

func transitionError(operation string, transition Transition) error {
	return fmt.Errorf("%s deployment %q from %s to %s: %w",
		operation, transition.DeployID, transition.From, transition.To, domain.ErrInvalidTransition)
}

func (db *DB) RebindLock(ctx context.Context, lock domain.Lock) error {
	return db.withWriteTx(ctx, func(tx *sql.Tx) error {
		if err := execExactlyOne(ctx, tx, `
			UPDATE service_locks SET holder_pid = ?, holder_instance_id = ?, acquired_at = ?, expires_at = ?
			WHERE service_name = ? AND deploy_id = ?`,
			lock.HolderPID, lock.HolderInstanceID, lock.AcquiredAt.UnixMilli(), lock.ExpiresAt.UnixMilli(),
			lock.Service, lock.DeployID,
		); err != nil {
			return fmt.Errorf("rebind lock for service %q deployment %q: %w", lock.Service, lock.DeployID, err)
		}
		return nil
	})
}

func (db *DB) Unlock(ctx context.Context, service string, now time.Time) (domain.Service, error) {
	var unlocked domain.Service
	err := db.withWriteTx(ctx, func(tx *sql.Tx) error {
		var held bool
		err := tx.QueryRowContext(ctx, `
			SELECT EXISTS (SELECT 1 FROM service_locks WHERE service_name = ?)`, service).Scan(&held)
		if err != nil {
			return fmt.Errorf("check lock for service %q: %w", service, err)
		}
		if held {
			return fmt.Errorf("unlock service %q: %w: service lock is held", service, domain.ErrConflict)
		}

		if _, err := tx.ExecContext(ctx, `
			UPDATE services SET circuit_state = 'CLOSED', consecutive_failures = 0, circuit_opened_at = NULL, updated_at = ?
			WHERE name = ? AND (circuit_state <> 'CLOSED' OR consecutive_failures <> 0)`,
			now.UnixMilli(), service,
		); err != nil {
			return fmt.Errorf("reset circuit for service %q: %w", service, err)
		}

		unlocked, err = scanService(tx.QueryRowContext(ctx, `SELECT `+serviceColumns+` FROM services WHERE name = ?`, service))
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("unlock service %q: %w", service, domain.ErrNotFound)
		}
		if err != nil {
			return fmt.Errorf("read unlocked service %q: %w", service, err)
		}
		return nil
	})
	if err != nil {
		return domain.Service{}, err
	}
	return unlocked, nil
}

const serviceColumns = `name, active_slot, stable_deploy_id, stable_version, stable_image_tag, stable_image_sha256,
	last_rollback_at, consecutive_failures, circuit_state, circuit_opened_at, updated_at`

const deploymentColumns = `id, service_name, trigger_type, source_repository, source_ref, fault_mode, version,
	image_tag, image_sha256, target_slot, status, error_reason, rollback_of, created_at, updated_at, finished_at,
	switched_at, observation_deadline, container_id`

type rowScanner interface {
	Scan(...any) error
}

func scanService(row rowScanner) (domain.Service, error) {
	var service domain.Service
	var activeSlot, stableID, stableVersion, stableTag, stableDigest sql.NullString
	var lastRollback, circuitOpened sql.NullInt64
	var updated int64
	if err := row.Scan(&service.Name, &activeSlot, &stableID, &stableVersion, &stableTag, &stableDigest,
		&lastRollback, &service.ConsecutiveFailures, &service.Circuit, &circuitOpened, &updated,
	); err != nil {
		return domain.Service{}, err
	}
	if activeSlot.Valid {
		slot := domain.Slot(activeSlot.String)
		service.ActiveSlot = &slot
	}
	if stableID.Valid {
		service.Stable = &domain.Stable{
			DeployID: stableID.String,
			Artifact: domain.Artifact{Version: stableVersion.String, ImageTag: stableTag.String, ImageSHA256: stableDigest.String},
		}
	}
	service.LastRollbackAt = nullableTime(lastRollback)
	service.CircuitOpenedAt = nullableTime(circuitOpened)
	service.UpdatedAt = timeFromMillis(updated)
	return service, nil
}

func timeFromMillis(milliseconds int64) time.Time {
	return time.UnixMilli(milliseconds).UTC()
}

func nullableTime(milliseconds sql.NullInt64) *time.Time {
	if !milliseconds.Valid {
		return nil
	}
	value := timeFromMillis(milliseconds.Int64)
	return &value
}

func checkedMillis(value time.Time) (int64, error) {
	milliseconds := value.UnixMilli()
	if value.IsZero() || milliseconds < 0 {
		return 0, fmt.Errorf("%w: time must be a non-negative Unix timestamp", domain.ErrInvalidInput)
	}
	return milliseconds, nil
}

func validTrigger(trigger domain.Trigger) bool {
	return trigger == domain.CLI || trigger == domain.Webhook ||
		trigger == domain.AutoRollback || trigger == domain.ManualRollback
}

func validSlot(slot domain.Slot) bool {
	return slot == domain.Blue || slot == domain.Green
}

func scanDeployment(row rowScanner) (domain.Deployment, error) {
	var deployment domain.Deployment
	var trigger string
	var sourceRepository, sourceRef, faultMode string
	var imageTag, imageDigest, errorReason, rollbackOf, containerID sql.NullString
	var targetSlot, state string
	var createdAt, updatedAt int64
	var finishedAt, switchedAt, observationDeadline sql.NullInt64
	if err := row.Scan(&deployment.ID, &deployment.Service, &trigger, &sourceRepository, &sourceRef, &faultMode,
		&deployment.Artifact.Version,
		&imageTag, &imageDigest, &targetSlot, &state, &errorReason, &rollbackOf,
		&createdAt, &updatedAt, &finishedAt, &switchedAt, &observationDeadline, &containerID); err != nil {
		return domain.Deployment{}, err
	}
	deployment.Trigger = domain.Trigger(trigger)
	deployment.SourceRepository = sourceRepository
	deployment.SourceRef = sourceRef
	deployment.FaultMode = faultMode
	if deployment.FaultMode == "" {
		deployment.FaultMode = "none"
	}
	deployment.TargetSlot = domain.Slot(targetSlot)
	deployment.State = domain.State(state)
	deployment.Artifact.ImageTag = imageTag.String
	deployment.Artifact.ImageSHA256 = imageDigest.String
	deployment.ErrorReason = errorReason.String
	if rollbackOf.Valid {
		deployment.RollbackOf = &rollbackOf.String
	}
	if containerID.Valid {
		deployment.ContainerID = &containerID.String
	}
	deployment.CreatedAt = timeFromMillis(createdAt)
	deployment.UpdatedAt = timeFromMillis(updatedAt)
	deployment.FinishedAt = nullableTime(finishedAt)
	deployment.SwitchedAt = nullableTime(switchedAt)
	deployment.ObservationDeadline = nullableTime(observationDeadline)
	return deployment, nil
}

func scanLock(row rowScanner) (domain.Lock, error) {
	var lock domain.Lock
	var acquiredAt, expiresAt int64
	if err := row.Scan(&lock.Service, &lock.DeployID, &lock.HolderInstanceID, &lock.HolderPID, &acquiredAt, &expiresAt); err != nil {
		return domain.Lock{}, err
	}
	lock.AcquiredAt = timeFromMillis(acquiredAt)
	lock.ExpiresAt = timeFromMillis(expiresAt)
	return lock, nil
}

func (db *DB) Admit(ctx context.Context, admission Admission) (domain.Deployment, domain.Disposition, error) {
	input := admission.Deployment
	now, err := checkedMillis(admission.Now)
	if err != nil {
		return domain.Deployment{}, "", err
	}
	expires, err := checkedMillis(admission.LockExpiresAt)
	if err != nil || expires <= now {
		return domain.Deployment{}, "", fmt.Errorf("%w: lock expiry must be after admission time", domain.ErrInvalidInput)
	}
	if input.ID == "" || input.Service == "" || input.Artifact.Version == "" ||
		!validTrigger(input.Trigger) || !validSlot(input.TargetSlot) ||
		input.State != "" && input.State != domain.Pending || admission.InstanceID == "" || admission.PID <= 0 {
		return domain.Deployment{}, "", fmt.Errorf("%w: invalid admission fields", domain.ErrInvalidInput)
	}
	if input.Trigger == domain.Webhook && (input.SourceRepository == "" || input.SourceRef == "") {
		return domain.Deployment{}, "", fmt.Errorf("%w: webhook source repository and ref are required", domain.ErrInvalidInput)
	}
	if input.Trigger == domain.Webhook && admission.WebhookWindow < 0 {
		return domain.Deployment{}, "", fmt.Errorf("%w: webhook window must be non-negative", domain.ErrInvalidInput)
	}
	if (input.Trigger == domain.AutoRollback || input.Trigger == domain.ManualRollback) &&
		(input.RollbackOf == nil || *input.RollbackOf == "") {
		return domain.Deployment{}, "", fmt.Errorf("%w: rollback reference is required", domain.ErrInvalidInput)
	}
	if input.Trigger != domain.AutoRollback && input.Trigger != domain.ManualRollback && input.RollbackOf != nil {
		return domain.Deployment{}, "", fmt.Errorf("%w: rollback reference requires a rollback trigger", domain.ErrInvalidInput)
	}

	var admitted domain.Deployment
	var disposition domain.Disposition
	err = db.withWriteTx(ctx, func(tx *sql.Tx) error {
		if input.Trigger == domain.Webhook {
			var duplicateErr error
			duplicateQuery := `SELECT ` + deploymentColumns + ` FROM deployments
				WHERE service_name = ? AND trigger_type = 'webhook' AND id = ?`
			admitted, duplicateErr = scanDeployment(tx.QueryRowContext(ctx, duplicateQuery, input.Service, input.ID))
			if duplicateErr == nil {
				disposition = domain.Duplicate
				return nil
			}
			if !errors.Is(duplicateErr, sql.ErrNoRows) {
				return fmt.Errorf("check webhook delivery %q: %w", input.ID, duplicateErr)
			}
			windowStart := now - admission.WebhookWindow.Milliseconds()
			admitted, duplicateErr = scanDeployment(tx.QueryRowContext(ctx, `
				SELECT `+deploymentColumns+` FROM deployments
				WHERE service_name = ? AND trigger_type = 'webhook' AND version = ? AND created_at >= ?
				ORDER BY created_at DESC, id DESC LIMIT 1`, input.Service, input.Artifact.Version, windowStart))
			if duplicateErr == nil {
				disposition = domain.Duplicate
				return nil
			}
			if !errors.Is(duplicateErr, sql.ErrNoRows) {
				return fmt.Errorf("check webhook window for service %q: %w", input.Service, duplicateErr)
			}
		}

		var circuit domain.Circuit
		if err := tx.QueryRowContext(ctx, "SELECT circuit_state FROM services WHERE name = ?", input.Service).Scan(&circuit); errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("admit service %q: %w", input.Service, domain.ErrNotFound)
		} else if err != nil {
			return fmt.Errorf("read service %q: %w", input.Service, err)
		} else if circuit == domain.Open && input.Trigger != domain.ManualRollback {
			return fmt.Errorf("admit service %q: %w", input.Service, domain.ErrCircuitOpen)
		}

		var held bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM service_locks WHERE service_name = ?)", input.Service).Scan(&held); err != nil {
			return fmt.Errorf("check lock for service %q: %w", input.Service, err)
		}
		if held {
			return fmt.Errorf("admit service %q: %w", input.Service, domain.ErrConflict)
		}
		if input.RollbackOf != nil {
			var referencedService string
			err := tx.QueryRowContext(ctx, "SELECT service_name FROM deployments WHERE id = ?", *input.RollbackOf).Scan(&referencedService)
			if err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return fmt.Errorf("%w: rollback reference must belong to service %q", domain.ErrInvalidInput, input.Service)
				}
				return fmt.Errorf("read rollback reference %q: %w", *input.RollbackOf, err)
			}
			if referencedService != input.Service {
				return fmt.Errorf("%w: rollback reference must belong to service %q", domain.ErrInvalidInput, input.Service)
			}
		}

		admitted = input
		admitted.State = domain.Pending
		if admitted.FaultMode == "" {
			admitted.FaultMode = "none"
		}
		admitted.CreatedAt = admission.Now.UTC()
		admitted.UpdatedAt = admission.Now.UTC()
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO deployments (id, service_name, trigger_type, source_repository, source_ref, fault_mode,
				version, target_slot, status, rollback_of, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, admitted.ID, admitted.Service, admitted.Trigger,
			admitted.SourceRepository, admitted.SourceRef, admitted.FaultMode, admitted.Artifact.Version,
			admitted.TargetSlot, admitted.State, admitted.RollbackOf, now, now); err != nil {
			return fmt.Errorf("insert deployment %q: %w", admitted.ID, err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO service_locks (service_name, deploy_id, holder_pid, holder_instance_id, acquired_at, expires_at)
			VALUES (?, ?, ?, ?, ?, ?)`, admitted.Service, admitted.ID, admission.PID, admission.InstanceID, now, expires); err != nil {
			return fmt.Errorf("insert lock for deployment %q: %w", admitted.ID, domain.ErrConflict)
		}
		disposition = domain.Accepted
		return nil
	})
	if err != nil {
		return domain.Deployment{}, "", err
	}
	return admitted, disposition, nil
}

func (db *DB) EnterObservation(ctx context.Context, switched Switched, instanceID string, pid int) error {
	transition := switched.Transition
	switchedAt, err := checkedMillis(switched.SwitchedAt)
	if err != nil {
		return err
	}
	deadline, err := checkedMillis(switched.ObservationDeadline)
	if err != nil || deadline <= switchedAt || switched.ContainerID == "" || instanceID == "" || pid <= 0 {
		return fmt.Errorf("%w: invalid observation fields", domain.ErrInvalidInput)
	}
	if transition.To != domain.Observing || !allowedTransition(transition.From, transition.To) {
		return transitionError("enter observation", transition)
	}
	now, err := checkedMillis(transition.Now)
	if err != nil {
		return err
	}
	return db.withWriteTx(ctx, func(tx *sql.Tx) error {
		var service string
		if err := tx.QueryRowContext(ctx, "SELECT service_name FROM deployments WHERE id = ? AND status = ?", transition.DeployID, transition.From).Scan(&service); errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("enter observation deployment %q: %w", transition.DeployID, domain.ErrConflict)
		} else if err != nil {
			return fmt.Errorf("read observation deployment %q: %w", transition.DeployID, err)
		}
		if err := execExactlyOne(ctx, tx, `
			UPDATE deployments SET status = ?, updated_at = ?, container_id = ?, switched_at = ?, observation_deadline = ?
			WHERE id = ? AND status = ?`, transition.To, now, switched.ContainerID, switchedAt, deadline, transition.DeployID, transition.From); err != nil {
			return fmt.Errorf("enter observation deployment %q: %w", transition.DeployID, err)
		}
		if err := execExactlyOne(ctx, tx, `
			UPDATE services SET active_slot = (SELECT target_slot FROM deployments WHERE id = ?), updated_at = ?
			WHERE name = ?`, transition.DeployID, now, service); err != nil {
			return fmt.Errorf("update active slot for service %q: %w", service, err)
		}
		if err := execExactlyOne(ctx, tx, `
			UPDATE service_locks SET holder_pid = ?, holder_instance_id = ?
			WHERE service_name = ? AND deploy_id = ?`, pid, instanceID, service, transition.DeployID); err != nil {
			return fmt.Errorf("rebind observation lock for deployment %q: %w", transition.DeployID, err)
		}
		return nil
	})
}

func (db *DB) Fail(ctx context.Context, failure Failure) error {
	transition := failure.Transition
	if transition.To != domain.Failed || !allowedTransition(transition.From, transition.To) ||
		(transition.From != domain.Pending && transition.From != domain.Building &&
			transition.From != domain.Prechecking && transition.From != domain.Switching) {
		return transitionError("fail", transition)
	}
	if failure.Reason == "" || failure.FailureThreshold <= 0 {
		return fmt.Errorf("%w: failure reason and threshold are required", domain.ErrInvalidInput)
	}
	now, err := checkedMillis(transition.Now)
	if err != nil {
		return err
	}
	var switchedAt int64
	if failure.SwitchedAt != nil {
		switchedAt, err = checkedMillis(*failure.SwitchedAt)
		if err != nil {
			return err
		}
	}

	return db.withWriteTx(ctx, func(tx *sql.Tx) error {
		var service string
		var trigger domain.Trigger
		if err := tx.QueryRowContext(ctx, `
			SELECT service_name, trigger_type FROM deployments WHERE id = ? AND status = ?`,
			transition.DeployID, transition.From).Scan(&service, &trigger); errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("fail deployment %q: %w", transition.DeployID, domain.ErrConflict)
		} else if err != nil {
			return fmt.Errorf("read failed deployment %q: %w", transition.DeployID, err)
		}

		if failure.Reason == "drain_timeout_in_flight" {
			if transition.From != domain.Switching || failure.SwitchedAt == nil || failure.ActiveSlot == nil {
				return fmt.Errorf("%w: drain timeout requires switched time and active slot", domain.ErrInvalidInput)
			}
			if err := execExactlyOne(ctx, tx, `
				UPDATE deployments SET status = ?, updated_at = ?, error_reason = ?, finished_at = ?,
					switched_at = ?, observation_deadline = NULL
				WHERE id = ? AND status = ?`, transition.To, now, failure.Reason, now, switchedAt, transition.DeployID, transition.From); err != nil {
				return fmt.Errorf("fail deployment %q: %w", transition.DeployID, err)
			}
		} else if err := execExactlyOne(ctx, tx, `
			UPDATE deployments SET status = ?, updated_at = ?, error_reason = ?, finished_at = ?
			WHERE id = ? AND status = ?`, transition.To, now, failure.Reason, now, transition.DeployID, transition.From); err != nil {
			return fmt.Errorf("fail deployment %q: %w", transition.DeployID, err)
		}

		var failures int64
		var circuit domain.Circuit
		var openedAt sql.NullInt64
		if err := tx.QueryRowContext(ctx, `
			SELECT consecutive_failures, circuit_state, circuit_opened_at FROM services WHERE name = ?`,
			service).Scan(&failures, &circuit, &openedAt); err != nil {
			return fmt.Errorf("read failure circuit for service %q: %w", service, err)
		}
		increment := transition.From == domain.Switching && trigger != domain.AutoRollback
		if increment {
			if failures == int64(^uint64(0)>>1) {
				return fmt.Errorf("%w: failure counter overflow", domain.ErrInvalidInput)
			}
			failures++
		}
		open := failure.ForceOpen || trigger == domain.AutoRollback
		if increment && failures >= failure.FailureThreshold {
			open = true
		}
		stable, err := hasStable(tx, ctx, service)
		if err != nil {
			return fmt.Errorf("read stable deployment for service %q: %w", service, err)
		}
		if trigger == domain.ManualRollback && !stable {
			open = true
		}
		if failure.ActiveSlot != nil {
			if !validSlot(*failure.ActiveSlot) {
				return fmt.Errorf("%w: invalid active slot", domain.ErrInvalidInput)
			}
			if open {
				if err := execExactlyOne(ctx, tx, `
					UPDATE services SET active_slot = ?, consecutive_failures = ?, circuit_state = 'OPEN',
						circuit_opened_at = COALESCE(circuit_opened_at, ?), updated_at = ? WHERE name = ?`,
					*failure.ActiveSlot, failures, now, now, service); err != nil {
					return fmt.Errorf("update failure service %q: %w", service, err)
				}
			} else if increment {
				if err := execExactlyOne(ctx, tx, `
					UPDATE services SET active_slot = ?, consecutive_failures = ?, updated_at = ? WHERE name = ?`,
					*failure.ActiveSlot, failures, now, service); err != nil {
					return fmt.Errorf("update failure service %q: %w", service, err)
				}
			} else if err := execExactlyOne(ctx, tx, `
				UPDATE services SET active_slot = ?, updated_at = ? WHERE name = ?`,
				*failure.ActiveSlot, now, service); err != nil {
				return fmt.Errorf("update failure service %q: %w", service, err)
			}
		} else if open || increment {
			if open {
				if err := execExactlyOne(ctx, tx, `
					UPDATE services SET consecutive_failures = ?, circuit_state = 'OPEN',
						circuit_opened_at = COALESCE(circuit_opened_at, ?), updated_at = ? WHERE name = ?`,
					failures, now, now, service); err != nil {
					return fmt.Errorf("update failure service %q: %w", service, err)
				}
			} else if err := execExactlyOne(ctx, tx, `
				UPDATE services SET consecutive_failures = ?, updated_at = ? WHERE name = ?`,
				failures, now, service); err != nil {
				return fmt.Errorf("update failure service %q: %w", service, err)
			}
		}
		if err := execExactlyOne(ctx, tx, `
			DELETE FROM service_locks WHERE service_name = ? AND deploy_id = ?`, service, transition.DeployID); err != nil {
			return fmt.Errorf("release failure lock for deployment %q: %w", transition.DeployID, err)
		}
		return nil
	})
}

func hasStable(tx *sql.Tx, ctx context.Context, service string) (bool, error) {
	var stableID sql.NullString
	if err := tx.QueryRowContext(ctx, "SELECT stable_deploy_id FROM services WHERE name = ?", service).Scan(&stableID); err != nil {
		return false, err
	}
	return stableID.Valid && stableID.String != "", nil
}

func (db *DB) Complete(ctx context.Context, completion Completion) error {
	transition := completion.Transition
	if transition.From != domain.Observing || transition.To != domain.Succeeded || !allowedTransition(transition.From, transition.To) {
		return transitionError("complete", transition)
	}
	if completion.FailureThreshold <= 0 {
		return fmt.Errorf("%w: failure threshold is required", domain.ErrInvalidInput)
	}
	now, err := checkedMillis(transition.Now)
	if err != nil {
		return err
	}
	return db.withWriteTx(ctx, func(tx *sql.Tx) error {
		var deployment domain.Deployment
		deployment, err = scanDeployment(tx.QueryRowContext(ctx, `SELECT `+deploymentColumns+` FROM deployments WHERE id = ? AND status = ?`, transition.DeployID, transition.From))
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("complete deployment %q: %w", transition.DeployID, domain.ErrConflict)
		}
		if err != nil {
			return fmt.Errorf("read completion deployment %q: %w", transition.DeployID, err)
		}
		if deployment.Artifact.ImageTag == "" || deployment.Artifact.ImageSHA256 == "" || deployment.ContainerID == nil {
			return fmt.Errorf("%w: completed deployment lacks build metadata", domain.ErrInvalidInput)
		}
		if err := execExactlyOne(ctx, tx, `
			UPDATE deployments SET status = ?, updated_at = ?, finished_at = ?
			WHERE id = ? AND status = ?`, transition.To, now, now, transition.DeployID, transition.From); err != nil {
			return fmt.Errorf("complete deployment %q: %w", transition.DeployID, err)
		}

		if deployment.Trigger == domain.AutoRollback {
			if err := execExactlyOne(ctx, tx, `UPDATE services SET updated_at = ? WHERE name = ?`, now, deployment.Service); err != nil {
				return fmt.Errorf("preserve auto rollback service %q: %w", deployment.Service, err)
			}
		} else if deployment.Trigger == domain.ManualRollback {
			if err := execExactlyOne(ctx, tx, `
				UPDATE services SET stable_deploy_id = ?, stable_version = ?, stable_image_tag = ?, stable_image_sha256 = ?,
					updated_at = ? WHERE name = ?`, deployment.ID, deployment.Artifact.Version, deployment.Artifact.ImageTag,
				deployment.Artifact.ImageSHA256, now, deployment.Service); err != nil {
				return fmt.Errorf("update manual rollback stable service %q: %w", deployment.Service, err)
			}
		} else if err := execExactlyOne(ctx, tx, `
			UPDATE services SET stable_deploy_id = ?, stable_version = ?, stable_image_tag = ?, stable_image_sha256 = ?,
				consecutive_failures = 0, circuit_state = 'CLOSED', circuit_opened_at = NULL, updated_at = ? WHERE name = ?`,
			deployment.ID, deployment.Artifact.Version, deployment.Artifact.ImageTag, deployment.Artifact.ImageSHA256, now, deployment.Service); err != nil {
			return fmt.Errorf("update stable service %q: %w", deployment.Service, err)
		}
		if err := execExactlyOne(ctx, tx, `
			DELETE FROM service_locks WHERE service_name = ? AND deploy_id = ?`, deployment.Service, deployment.ID); err != nil {
			return fmt.Errorf("release completion lock for deployment %q: %w", deployment.ID, err)
		}
		return nil
	})
}

func (db *DB) Deployment(ctx context.Context, id string) (domain.Deployment, error) {
	if id == "" {
		return domain.Deployment{}, fmt.Errorf("%w: deployment ID is required", domain.ErrInvalidInput)
	}
	deployment, err := scanDeployment(db.readDB.QueryRowContext(ctx, `SELECT `+deploymentColumns+` FROM deployments WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Deployment{}, fmt.Errorf("deployment %q: %w", id, domain.ErrNotFound)
	}
	if err != nil {
		return domain.Deployment{}, fmt.Errorf("read deployment %q: %w", id, err)
	}
	return deployment, nil
}

func (db *DB) Unfinished(ctx context.Context) ([]domain.Deployment, error) {
	rows, err := db.readDB.QueryContext(ctx, `SELECT `+deploymentColumns+` FROM deployments
		WHERE status IN ('PENDING','BUILDING','PRECHECKING','SWITCHING','OBSERVING')
		ORDER BY created_at ASC, id ASC`)
	if err != nil {
		return nil, fmt.Errorf("list unfinished deployments: %w", err)
	}
	defer rows.Close()
	var deployments []domain.Deployment
	for rows.Next() {
		deployment, err := scanDeployment(rows)
		if err != nil {
			return nil, fmt.Errorf("scan unfinished deployment: %w", err)
		}
		deployments = append(deployments, deployment)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate unfinished deployments: %w", err)
	}
	return deployments, nil
}

func (db *DB) Status(ctx context.Context, service string) (domain.ServiceStatus, error) {
	if service == "" {
		return domain.ServiceStatus{}, fmt.Errorf("%w: service is required", domain.ErrInvalidInput)
	}
	status := domain.ServiceStatus{}
	var err error
	status.Service, err = scanService(db.readDB.QueryRowContext(ctx, `SELECT `+serviceColumns+` FROM services WHERE name = ?`, service))
	if errors.Is(err, sql.ErrNoRows) {
		return domain.ServiceStatus{}, fmt.Errorf("status service %q: %w", service, domain.ErrNotFound)
	}
	if err != nil {
		return domain.ServiceStatus{}, fmt.Errorf("read status service %q: %w", service, err)
	}
	var current domain.Deployment
	current, err = scanDeployment(db.readDB.QueryRowContext(ctx, `SELECT `+deploymentColumns+` FROM deployments
		WHERE service_name = ? AND status IN ('PENDING','BUILDING','PRECHECKING','SWITCHING','OBSERVING')
		ORDER BY created_at DESC, id DESC LIMIT 1`, service))
	if errors.Is(err, sql.ErrNoRows) {
		status.Current = nil
	} else if err != nil {
		return domain.ServiceStatus{}, fmt.Errorf("read current deployment for service %q: %w", service, err)
	} else {
		status.Current = &current
	}
	var lock domain.Lock
	lock, err = scanLock(db.readDB.QueryRowContext(ctx, `
		SELECT service_name, deploy_id, holder_instance_id, holder_pid, acquired_at, expires_at
		FROM service_locks WHERE service_name = ?`, service))
	if errors.Is(err, sql.ErrNoRows) {
		status.Lock = nil
	} else if err != nil {
		return domain.ServiceStatus{}, fmt.Errorf("read service lock for %q: %w", service, err)
	} else {
		status.Lock = &lock
	}
	return status, nil
}

func (db *DB) History(ctx context.Context, query domain.HistoryQuery) (domain.HistoryPage, error) {
	if query.Service == "" || query.Limit < 0 || query.Limit > 100 {
		return domain.HistoryPage{}, fmt.Errorf("%w: invalid history query", domain.ErrInvalidInput)
	}
	limit := query.Limit
	if limit == 0 {
		limit = 20
	}
	cursorTime := int64(0)
	if query.BeforeID != "" {
		var err error
		err = db.readDB.QueryRowContext(ctx, "SELECT created_at FROM deployments WHERE service_name = ? AND id = ?", query.Service, query.BeforeID).Scan(&cursorTime)
		if errors.Is(err, sql.ErrNoRows) {
			return domain.HistoryPage{}, fmt.Errorf("history cursor %q: %w", query.BeforeID, domain.ErrNotFound)
		}
		if err != nil {
			return domain.HistoryPage{}, fmt.Errorf("read history cursor: %w", err)
		}
	}
	args := []any{query.Service}
	where := "service_name = ?"
	if query.BeforeID != "" {
		where += " AND (created_at < ? OR (created_at = ? AND id < ?))"
		args = append(args, cursorTime, cursorTime, query.BeforeID)
	}
	args = append(args, limit+1)
	rows, err := db.readDB.QueryContext(ctx, `SELECT `+deploymentColumns+` FROM deployments WHERE `+where+`
		ORDER BY created_at DESC, id DESC LIMIT ?`, args...)
	if err != nil {
		return domain.HistoryPage{}, fmt.Errorf("query deployment history: %w", err)
	}
	defer rows.Close()
	page := domain.HistoryPage{Items: make([]domain.Deployment, 0, limit)}
	for rows.Next() {
		deployment, err := scanDeployment(rows)
		if err != nil {
			return domain.HistoryPage{}, fmt.Errorf("scan deployment history: %w", err)
		}
		page.Items = append(page.Items, deployment)
		if len(page.Items) == limit+1 {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return domain.HistoryPage{}, fmt.Errorf("iterate deployment history: %w", err)
	}
	if len(page.Items) > limit {
		page.NextBeforeID = page.Items[limit-1].ID
		page.Items = page.Items[:limit]
	}
	return page, nil
}

func (db *DB) PreviousStable(ctx context.Context, service, currentDeployID string) (domain.Deployment, error) {
	if service == "" || currentDeployID == "" {
		return domain.Deployment{}, fmt.Errorf("%w: service and current deployment ID are required", domain.ErrInvalidInput)
	}
	var current domain.Deployment
	var err error
	current, err = scanDeployment(db.readDB.QueryRowContext(ctx, `SELECT `+deploymentColumns+`
		FROM deployments WHERE service_name = ? AND id = ?`, service, currentDeployID))
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Deployment{}, fmt.Errorf("current deployment %q: %w", currentDeployID, domain.ErrNotFound)
	}
	if err != nil {
		return domain.Deployment{}, fmt.Errorf("read current deployment %q: %w", currentDeployID, err)
	}
	if current.FinishedAt == nil || current.Artifact.ImageSHA256 == "" {
		return domain.Deployment{}, domain.ErrNoRollbackTarget
	}
	previous, err := scanDeployment(db.readDB.QueryRowContext(ctx, `SELECT `+deploymentColumns+`
		FROM deployments
		WHERE service_name = ? AND status = 'SUCCEEDED' AND id <> ? AND image_sha256 <> ?
			AND (finished_at < ? OR (finished_at = ? AND created_at < ?) OR
				(finished_at = ? AND created_at = ? AND id < ?))
		ORDER BY finished_at DESC, created_at DESC, id DESC LIMIT 1`,
		service, currentDeployID, current.Artifact.ImageSHA256,
		current.FinishedAt.UnixMilli(), current.FinishedAt.UnixMilli(), current.CreatedAt.UnixMilli(),
		current.FinishedAt.UnixMilli(), current.CreatedAt.UnixMilli(), current.ID))
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Deployment{}, domain.ErrNoRollbackTarget
	}
	if err != nil {
		return domain.Deployment{}, fmt.Errorf("read previous stable deployment for %q: %w", service, err)
	}
	return previous, nil
}

func validIncidentSource(source domain.Source) bool {
	return source == domain.Alertmanager || source == domain.DockerOOM || source == domain.DockerDie
}

func validReportBasePath(path string) bool {
	return len(path) > len("reports/") && strings.HasPrefix(path, "reports/") &&
		!strings.Contains(path, "..") && !strings.ContainsAny(path, "\\") &&
		!strings.HasSuffix(path, ".json") && !strings.HasSuffix(path, ".md")
}

func scanIncident(row rowScanner) (domain.Incident, error) {
	var incident domain.Incident
	var source string
	var createdAt int64
	if err := row.Scan(&incident.ID, &incident.Identity.Service, &incident.Identity.DeployID,
		&source, &incident.Summary, &incident.ReportBasePath, &incident.DedupKey, &createdAt); err != nil {
		return domain.Incident{}, err
	}
	incident.Source = domain.Source(source)
	incident.CreatedAt = timeFromMillis(createdAt)
	return incident, nil
}

func (db *DB) CommitFault(ctx context.Context, commit FaultCommit) (result FaultResult, err error) {
	transition := commit.Transition
	if transition.From != domain.Observing || transition.To != domain.Failed || !allowedTransition(transition.From, transition.To) {
		return result, transitionError("commit fault", transition)
	}
	now, err := checkedMillis(transition.Now)
	if err != nil {
		return result, err
	}
	if !validIncidentSource(commit.Incident.Source) || commit.Incident.ID == "" || commit.Incident.DedupKey == "" ||
		commit.Incident.Summary == "" || !validReportBasePath(commit.Incident.ReportBasePath) {
		return result, fmt.Errorf("%w: invalid incident fields", domain.ErrInvalidInput)
	}
	if commit.FailureThreshold <= 0 || (commit.Rollback != nil && (commit.PID <= 0 || commit.InstanceID == "")) {
		return result, fmt.Errorf("%w: invalid fault commit fields", domain.ErrInvalidInput)
	}
	incidentCreatedAt, err := checkedMillis(commit.Incident.CreatedAt)
	if err != nil {
		return result, err
	}

	err = db.withWriteTx(ctx, func(tx *sql.Tx) error {
		var existing domain.Incident
		if _, scanErr := scanIncident(tx.QueryRowContext(ctx, `
			SELECT id, service_name, deploy_id, trigger_source, summary, report_path, dedup_key, created_at
			FROM incident_reports WHERE dedup_key = ?`, commit.Incident.DedupKey)); scanErr == nil {
			result.Disposition = domain.Duplicate
			_ = existing
			return nil
		} else if !errors.Is(scanErr, sql.ErrNoRows) {
			return fmt.Errorf("check incident dedup key: %w", scanErr)
		}

		var deployment domain.Deployment
		deployment, err = scanDeployment(tx.QueryRowContext(ctx, `SELECT `+deploymentColumns+`
			FROM deployments WHERE id = ? AND status = ?`, transition.DeployID, transition.From))
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("fault deployment %q: %w", transition.DeployID, domain.ErrConflict)
		}
		if err != nil {
			return fmt.Errorf("read fault deployment %q: %w", transition.DeployID, err)
		}
		identity := commit.Incident.Identity
		if identity.Service != deployment.Service || identity.DeployID != deployment.ID ||
			identity.Version != deployment.Artifact.Version || identity.Slot != deployment.TargetSlot {
			return fmt.Errorf("%w: incident identity does not match deployment", domain.ErrConflict)
		}

		var service domain.Service
		service, err = scanService(tx.QueryRowContext(ctx, `SELECT `+serviceColumns+` FROM services WHERE name = ?`, deployment.Service))
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("fault service %q: %w", deployment.Service, domain.ErrNotFound)
			}
			return fmt.Errorf("read fault service %q: %w", deployment.Service, err)
		}
		if commit.ExpectedStable != nil && service.Stable != nil && *service.Stable != *commit.ExpectedStable {
			return fmt.Errorf("%w: stable baseline changed", domain.ErrConflict)
		}

		var held bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM service_locks WHERE service_name = ? AND deploy_id = ?)`,
			deployment.Service, deployment.ID).Scan(&held); err != nil {
			return fmt.Errorf("check fault lock: %w", err)
		}
		if !held {
			return fmt.Errorf("%w: fault lock owner changed", domain.ErrConflict)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO incident_reports (id, service_name, deploy_id, trigger_source, summary, report_path, dedup_key, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, commit.Incident.ID, deployment.Service, deployment.ID,
			commit.Incident.Source, commit.Incident.Summary, commit.Incident.ReportBasePath,
			commit.Incident.DedupKey, incidentCreatedAt); err != nil {
			return fmt.Errorf("insert incident %q: %w", commit.Incident.ID, err)
		}
		if err := execExactlyOne(ctx, tx, `
			UPDATE deployments SET status = ?, error_reason = ?, finished_at = ?, updated_at = ?
			WHERE id = ? AND status = ?`, domain.Failed, commit.Incident.Summary, now, now, deployment.ID, domain.Observing); err != nil {
			return fmt.Errorf("fail fault deployment %q: %w", deployment.ID, err)
		}

		failures := service.ConsecutiveFailures
		if deployment.Trigger != domain.AutoRollback {
			if failures == int64(^uint64(0)>>1) {
				return fmt.Errorf("%w: failure counter overflow", domain.ErrInvalidInput)
			}
			failures++
		}
		cooldown := false
		if service.LastRollbackAt != nil && commit.Cooldown > 0 && transition.Now.Sub(*service.LastRollbackAt) < commit.Cooldown {
			cooldown = true
		}
		opened := deployment.Trigger == domain.AutoRollback || failures >= commit.FailureThreshold || service.Stable == nil ||
			(!cooldown && (deployment.Trigger == domain.CLI || deployment.Trigger == domain.Webhook) && !commit.StableImageVerified)
		canRollback := commit.Rollback != nil && !opened && !cooldown &&
			(deployment.Trigger == domain.CLI || deployment.Trigger == domain.Webhook) &&
			service.Stable != nil && commit.StableImageVerified
		if canRollback {
			rb := commit.Rollback
			if rb.ID == "" || rb.Service != deployment.Service || rb.Trigger != domain.AutoRollback ||
				rb.State != "" && rb.State != domain.Pending || rb.RollbackOf == nil || *rb.RollbackOf != deployment.ID ||
				rb.Artifact.Version == "" || rb.Artifact.ImageTag == "" || rb.Artifact.ImageSHA256 == "" || !validSlot(rb.TargetSlot) {
				return fmt.Errorf("%w: invalid rollback deployment", domain.ErrInvalidInput)
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO deployments (id, service_name, trigger_type, version, image_tag, image_sha256, target_slot, status, rollback_of, created_at, updated_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, rb.ID, rb.Service, rb.Trigger, rb.Artifact.Version,
				rb.Artifact.ImageTag, rb.Artifact.ImageSHA256, rb.TargetSlot, domain.Pending, *rb.RollbackOf, now, now); err != nil {
				return fmt.Errorf("insert automatic rollback %q: %w", rb.ID, err)
			}
			if err := execExactlyOne(ctx, tx, `
				UPDATE services SET consecutive_failures = ?, last_rollback_at = ?, updated_at = ? WHERE name = ?`,
				failures, now, now, deployment.Service); err != nil {
				return fmt.Errorf("update rollback service %q: %w", deployment.Service, err)
			}
			if err := execExactlyOne(ctx, tx, `
				UPDATE service_locks SET deploy_id = ?, holder_pid = ?, holder_instance_id = ?, acquired_at = ?, expires_at = ?
				WHERE service_name = ? AND deploy_id = ?`, rb.ID, commit.PID, commit.InstanceID, commit.Incident.CreatedAt.UnixMilli(), commit.LockExpiresAt.UnixMilli(), deployment.Service, deployment.ID); err != nil {
				return fmt.Errorf("handover fault lock: %w", err)
			}
			rb.State = domain.Pending
			rb.CreatedAt, rb.UpdatedAt = transition.Now.UTC(), transition.Now.UTC()
			result.Rollback = rb
		} else {
			if opened {
				if err := execExactlyOne(ctx, tx, `
					UPDATE services SET consecutive_failures = ?, circuit_state = 'OPEN', circuit_opened_at = COALESCE(circuit_opened_at, ?), updated_at = ? WHERE name = ?`,
					failures, now, now, deployment.Service); err != nil {
					return fmt.Errorf("open fault service %q: %w", deployment.Service, err)
				}
			} else if err := execExactlyOne(ctx, tx, `
				UPDATE services SET consecutive_failures = ?, updated_at = ? WHERE name = ?`, failures, now, deployment.Service); err != nil {
				return fmt.Errorf("update fault service %q: %w", deployment.Service, err)
			}
			if err := execExactlyOne(ctx, tx, `DELETE FROM service_locks WHERE service_name = ? AND deploy_id = ?`, deployment.Service, deployment.ID); err != nil {
				return fmt.Errorf("release fault lock: %w", err)
			}
		}
		result.Opened = opened
		result.Disposition = domain.Accepted
		return nil
	})
	if err != nil {
		return FaultResult{}, err
	}
	return result, nil
}

func (db *DB) RecordIncident(ctx context.Context, incident domain.Incident) (domain.Disposition, error) {
	if !validIncidentSource(incident.Source) || incident.ID == "" || incident.DedupKey == "" || incident.Summary == "" || !validReportBasePath(incident.ReportBasePath) {
		return "", fmt.Errorf("%w: invalid incident fields", domain.ErrInvalidInput)
	}
	var disposition domain.Disposition
	err := db.withWriteTx(ctx, func(tx *sql.Tx) error {
		var existingID string
		err := tx.QueryRowContext(ctx, "SELECT id FROM incident_reports WHERE dedup_key = ?", incident.DedupKey).Scan(&existingID)
		if err == nil {
			disposition = domain.Duplicate
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("check incident dedup: %w", err)
		}
		var deployment domain.Deployment
		deployment, err = scanDeployment(tx.QueryRowContext(ctx, `SELECT `+deploymentColumns+` FROM deployments WHERE id = ?`, incident.Identity.DeployID))
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("incident deployment %q: %w", incident.Identity.DeployID, domain.ErrNotFound)
		}
		if err != nil {
			return fmt.Errorf("read incident deployment: %w", err)
		}
		if deployment.Service != incident.Identity.Service || deployment.Artifact.Version != incident.Identity.Version || deployment.TargetSlot != incident.Identity.Slot ||
			(deployment.State != domain.Succeeded && deployment.State != domain.Failed) || deployment.SwitchedAt == nil {
			return fmt.Errorf("%w: incident identity or terminal activity mismatch", domain.ErrConflict)
		}
		createdAt, err := checkedMillis(incident.CreatedAt)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO incident_reports (id, service_name, deploy_id, trigger_source, summary, report_path, dedup_key, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, incident.ID, deployment.Service, deployment.ID, incident.Source,
			incident.Summary, incident.ReportBasePath, incident.DedupKey, createdAt); err != nil {
			return fmt.Errorf("insert incident %q: %w", incident.ID, err)
		}
		disposition = domain.Accepted
		return nil
	})
	if err != nil {
		return "", err
	}
	return disposition, nil
}

func (db *DB) Incident(ctx context.Context, id string) (domain.Incident, error) {
	if id == "" {
		return domain.Incident{}, fmt.Errorf("%w: incident ID is required", domain.ErrInvalidInput)
	}
	incident, err := scanIncident(db.readDB.QueryRowContext(ctx, `
		SELECT id, service_name, deploy_id, trigger_source, summary, report_path, dedup_key, created_at
		FROM incident_reports WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Incident{}, fmt.Errorf("incident %q: %w", id, domain.ErrNotFound)
	}
	if err != nil {
		return domain.Incident{}, fmt.Errorf("read incident %q: %w", id, err)
	}
	var version string
	var slot domain.Slot
	if err := db.readDB.QueryRowContext(ctx, "SELECT version, target_slot FROM deployments WHERE id = ?", incident.Identity.DeployID).Scan(&version, &slot); err != nil {
		return domain.Incident{}, fmt.Errorf("read incident deployment %q: %w", incident.Identity.DeployID, err)
	}
	incident.Identity.Version = version
	incident.Identity.Slot = slot
	return incident, nil
}

func (db *DB) LatestIncident(ctx context.Context, deploymentID string) (domain.Incident, error) {
	if deploymentID == "" {
		return domain.Incident{}, fmt.Errorf("%w: deployment ID is required", domain.ErrInvalidInput)
	}
	incident, err := scanIncident(db.readDB.QueryRowContext(ctx, `
		SELECT id, service_name, deploy_id, trigger_source, summary, report_path, dedup_key, created_at
		FROM incident_reports
		WHERE deploy_id = ?
		ORDER BY created_at DESC, id DESC
		LIMIT 1`, deploymentID))
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Incident{}, fmt.Errorf("latest incident for deployment %q: %w", deploymentID, domain.ErrNotFound)
	}
	if err != nil {
		return domain.Incident{}, fmt.Errorf("read latest incident for deployment %q: %w", deploymentID, err)
	}
	var version string
	var slot domain.Slot
	if err := db.readDB.QueryRowContext(ctx, "SELECT version, target_slot FROM deployments WHERE id = ?", incident.Identity.DeployID).Scan(&version, &slot); err != nil {
		return domain.Incident{}, fmt.Errorf("read latest incident deployment %q: %w", incident.Identity.DeployID, err)
	}
	incident.Identity.Version = version
	incident.Identity.Slot = slot
	return incident, nil
}
