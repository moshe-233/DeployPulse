package nginx

import (
	"context"
	"github.com/moshe-233/DeployPulse/internal/domain"
	"time"
)

type Upstream struct {
	Identity             domain.Identity
	ContainerID, Address string
}
type Candidate struct {
	Path, BackupPath, SHA256   string
	Upstream                   Upstream
	Revision, PreviousRevision string
	OldWorkerGeneration        string // Captured pre-reload, not all current workers.
}
type Traffic struct {
	Identity   domain.Identity
	ObservedAt time.Time
	Requests   int
}
type DrainResult struct {
	InFlight        int64
	OldWorkersAlive bool
	Completed       bool
}
type Controller interface {
	// BeginChange serializes ALL services' full-config mutations, including
	// backup, validation, rename, traffic confirmation and restore. The caller
	// closes the session before waiting for old connections to drain.
	BeginChange(context.Context, string) (Change, error)
	ObserveTraffic(context.Context, string) (Traffic, error)
	Drain(context.Context, Upstream) (DrainResult, error)
	ReadActive(context.Context, string) (Upstream, error)
	// RecoverChange reads durable manifests/backups and worker generations;
	// startup still chooses direction from actual traffic, never this manifest.
	RecoverChange(context.Context, string) (Candidate, error)
}

type Change interface {
	// Prepare writes a candidate complete config on the same filesystem. It
	// records a durable backup and deploy metadata, never replaces live config.
	Prepare(context.Context, Upstream) (Candidate, error)
	// Validate executes nginx -t -c on the complete candidate in real Nginx.
	Validate(context.Context, Candidate) error
	// Activate only accepts a validated unchanged candidate; fsync, rename,
	// directory fsync, reload. Success here is not proof of actual traffic.
	Activate(context.Context, Candidate) error
	// Restore must reject a stale backup/version; it may not undo a different
	// service's later successful activation. All changes hold the global gate.
	Restore(context.Context, Candidate) error
	Close() error
}
