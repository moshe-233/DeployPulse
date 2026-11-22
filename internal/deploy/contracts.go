// Package deploy owns the per-service serialized executor. Stage two contains
// contracts only: no fake success constructors or executable orchestration.
package deploy

import (
	"context"
	"github.com/moshe-233/DeployPulse/internal/domain"
)

type Coordinator interface {
	// Submit returns after atomic admission, not after deployment success.
	// Request cancellation before admission aborts it; after durable admission
	// execution belongs to the daemon root context, not the HTTP request.
	Submit(context.Context, domain.Intent) (domain.Deployment, domain.Disposition, error)
	// ManualRollback selects an earlier different-digest SUCCEEDED artifact;
	// OPEN is permitted, a live service lock is not. rollback_of points at the
	// deployment being rolled back, while the selected artifact is independent.
	ManualRollback(context.Context, string) (domain.Deployment, error)
	// Unlock is rejected while a service lock is held; it only closes the
	// circuit and resets failures, never cancels work or deletes containers.
	Unlock(context.Context, string) (domain.Service, error)
	// HandleEvent serializes with T9 and persists evidence before T10/cleanup.
	HandleEvent(context.Context, domain.Event) (domain.EventResult, error)
	// ReconcileOnStartup runs under the exclusive process file lock before
	// admission is enabled. Unknown/mixed traffic fails closed, keeping resources.
	ReconcileOnStartup(context.Context, string) error
}
type Queries interface {
	Status(context.Context, string) (domain.ServiceStatus, error)
	History(context.Context, domain.HistoryQuery) (domain.HistoryPage, error)
	Incident(context.Context, string) (domain.Incident, error)
}

// TransitionGuard accepts precisely lifecycle.json's ten edges and returns a
// wrapped ErrInvalidTransition otherwise, before any side effect.
type TransitionGuard interface {
	Check(string, domain.State, domain.State) error
}
