// Package domain defines shared values, not orchestration or adapters.
package domain

import "time"

type State string

const (
	Pending     State = "PENDING"
	Building    State = "BUILDING"
	Prechecking State = "PRECHECKING"
	Switching   State = "SWITCHING"
	Observing   State = "OBSERVING"
	Succeeded   State = "SUCCEEDED"
	Failed      State = "FAILED"
)

type Trigger string

const (
	CLI            Trigger = "cli"
	Webhook        Trigger = "webhook"
	AutoRollback   Trigger = "auto_rollback"
	ManualRollback Trigger = "manual_rollback"
)

type Slot string

const (
	Blue  Slot = "blue"
	Green Slot = "green"
)

type Circuit string

const (
	Closed Circuit = "CLOSED"
	Open   Circuit = "OPEN"
)

type Source string

const (
	Alertmanager Source = "alertmanager"
	DockerOOM    Source = "docker_oom"
	DockerDie    Source = "docker_die"
)

// Identity must be matched as a complete tuple, never just service or version.
type Identity struct {
	Service  string
	DeployID string
	Version  string
	Slot     Slot
}

type Artifact struct{ Version, ImageTag, ImageSHA256 string }
type Deployment struct {
	ID, Service                                 string
	Trigger                                     Trigger
	SourceRepository, SourceRef                 string
	FaultMode                                   string
	Artifact                                    Artifact
	TargetSlot                                  Slot
	State                                       State
	ErrorReason                                 string
	RollbackOf                                  *string
	ContainerID                                 *string
	CreatedAt, UpdatedAt                        time.Time
	SwitchedAt, ObservationDeadline, FinishedAt *time.Time
}
type Stable struct {
	DeployID string
	Artifact Artifact
}
type Service struct {
	Name                string
	ActiveSlot          *Slot
	Stable              *Stable
	LastRollbackAt      *time.Time
	ConsecutiveFailures int64
	Circuit             Circuit
	CircuitOpenedAt     *time.Time
	UpdatedAt           time.Time
}
type Lock struct {
	Service, DeployID, HolderInstanceID string
	HolderPID                           int
	AcquiredAt, ExpiresAt               time.Time // ExpiresAt is diagnostic, never a takeover lease.
}
type Incident struct {
	ID                                string
	Identity                          Identity
	Source                            Source
	DedupKey, Summary, ReportBasePath string
	CreatedAt                         time.Time
}

// Intent accepts business identifiers only. Build paths come from config.
type Intent struct {
	Service, Version            string
	Trigger                     Trigger
	FaultMode                   string
	SourceRepository, SourceRef string
	DeliveryID                  string // GitHub delivery UUID; empty for CLI.
}
type HistoryQuery struct {
	Service  string
	BeforeID string
	Limit    int
}
type HistoryPage struct {
	Items        []Deployment
	NextBeforeID string
}
type ServiceStatus struct {
	Service  Service
	Current  *Deployment
	Lock     *Lock
	Warnings []string // Includes unobserved active slot and residual old container.
}

// Event carries authenticated, ownership-matched source input. For Docker the
// source is provisional until AFTER Freeze then Inspect; only final report
// classification may claim OOMKilled. ReceivedAt never replaces StartsAt.
// Deadline ties are serialized with T9 under the per-service executor.
type Event struct {
	Identity             Identity
	Source               Source
	StartsAt, ReceivedAt time.Time
	ProviderKey          string
	ContainerID          string
	Firing               bool
}
type Disposition string

const (
	Accepted  Disposition = "accepted"
	Ignored   Disposition = "ignored"
	Duplicate Disposition = "duplicate"
)

type EventResult struct {
	Disposition Disposition
	Reason      string
	IncidentID  string
}
