// Package store owns all SQL transactions. No database/sql adapter is implemented
// in stage two. Each mutating operation is one bounded short transaction (<100ms
// target), with no Docker, filesystem, Nginx, HTTP or callback I/O inside it.
package store

import (
	"context"
	"github.com/moshe-233/DeployPulse/internal/domain"
	"time"
)

type Admission struct {
	Deployment         domain.Deployment
	InstanceID         string
	PID                int
	Now, LockExpiresAt time.Time
	// Delivery-derived deterministic ID plus (service, version=commit SHA,
	// trigger=webhook, created_at) window implement persistent dedup in four tables.
	WebhookWindow time.Duration
}
type Transition struct {
	DeployID string
	From, To domain.State
	Now      time.Time
}
type BuildResult struct {
	Transition  Transition
	Artifact    domain.Artifact
	ContainerID string
}
type Switched struct {
	Transition                      Transition
	ContainerID                     string
	SwitchedAt, ObservationDeadline time.Time
}
type Failure struct {
	Transition       Transition
	Reason           string
	ActiveSlot       *domain.Slot // T8 drain timeout or restart traffic confirmation.
	SwitchedAt       *time.Time   // Confirmed traffic time for S6; no observation window.
	FailureThreshold int64
	ForceOpen        bool // Both slots unhealthy / auto rollback failure, never clears OPEN.
}
type Completion struct {
	Transition       Transition
	FailureThreshold int64
}
type FaultCommit struct {
	Transition          Transition      // Only OBSERVING -> FAILED.
	Incident            domain.Incident // Both referenced report files already durable.
	ExpectedStable      *domain.Stable  // Transaction compares against current baseline.
	StableImageVerified bool
	Cooldown            time.Duration
	FailureThreshold    int64
	Rollback            *domain.Deployment // Preallocated ID; store decides eligibility atomically.
	InstanceID          string
	PID                 int
	LockExpiresAt       time.Time
}
type FaultResult struct {
	Disposition domain.Disposition
	Rollback    *domain.Deployment
	Opened      bool
}

type Repository interface {
	// RegisterServices runs at startup before reconciliation. Removed config
	// entries remain historical rows, but cannot be admitted by the API whitelist.
	RegisterServices(context.Context, []string, time.Time) error
	// Admit serializes via BEGIN IMMEDIATE, rechecks service/circuit/lock, then
	// inserts PENDING plus service lock together. Duplicate webhook returns the
	// original row before OPEN/lock checks (no new effects). Conflict => full rollback.
	Admit(context.Context, Admission) (domain.Deployment, domain.Disposition, error)
	// Advance only handles T1/T5; all state SQL has id+expected status and
	// RowsAffected==1. Zero rows => ErrConflict, no later side effects.
	Advance(context.Context, Transition) error
	// Ready records immutable build digest and container ID with T3. Creation
	// is done outside SQL; failed CAS leaves cleanup to ownership reconciliation.
	Ready(context.Context, BuildResult) error
	// EnterObservation atomically T7 + active_slot + time anchors + lock rebind.
	EnterObservation(context.Context, Switched, string, int) error
	// Fail handles T2/T4/T6/T8: required failure counting, OPEN and active-slot
	// effects plus ownership-checked lock release are indivisible. T8 S6 also
	// persists SwitchedAt with NULL observation_deadline for restart event filtering.
	Fail(context.Context, Failure) error
	// Complete handles only T9 and its trigger-specific stable/counter behavior;
	// manual stable_deploy_id is this rollback ID, auto preserves the old baseline.
	Complete(context.Context, Completion) error
	// CommitFault atomically inserts incident, CAS T10, increments failures once,
	// and either creates PENDING+rebinds lock+last_rollback_at or opens/releases.
	// Baseline/eligibility changes cause conflict and full rollback. Duplicate key
	// is a typed Duplicate outcome; all errors preserve the original lock/state.
	CommitFault(context.Context, FaultCommit) (FaultResult, error)
	// RecordIncident is for active SUCCEEDED/FAILED containers only; no lifecycle,
	// stable baseline, failure counter or lock changes. Unique key is idempotent.
	RecordIncident(context.Context, domain.Incident) (domain.Disposition, error)
	// RebindLock is startup-only after exclusive file lock acquisition; healthy
	// OBSERVING keeps its status/deadline unchanged. Never invoked as TTL takeover.
	RebindLock(context.Context, domain.Lock) error
	Unlock(context.Context, string, time.Time) (domain.Service, error)
	Status(context.Context, string) (domain.ServiceStatus, error)
	History(context.Context, domain.HistoryQuery) (domain.HistoryPage, error)
	Deployment(context.Context, string) (domain.Deployment, error)
	Unfinished(context.Context) ([]domain.Deployment, error)
	// PreviousStable is latest earlier SUCCEEDED with different digest, ordered
	// by finished_at,created_at,id. It never returns the current artifact itself.
	PreviousStable(context.Context, string, string) (domain.Deployment, error)
	Incident(context.Context, string) (domain.Incident, error)
	LatestIncident(context.Context, string) (domain.Incident, error)
}
