// Package api binds validated wire input to domain orchestration in stage three.
// It must not start deployment work until atomic admission has succeeded.
package api

import (
	"context"
	"github.com/moshe-233/DeployPulse/internal/wire"
)

// Service is a handler-facing port; implementations convert wire/domain values.
// Error mapping and routes are owned by contracts/openapi.json.
type Service interface {
	Deploy(context.Context, wire.ServiceName, wire.DeployRequest) (wire.AdmissionResponse, error)
	Status(context.Context, wire.ServiceName) (wire.StatusResponse, error)
	History(context.Context, wire.ServiceName, int, *wire.DeploymentID) (wire.HistoryResponse, error)
	Rollback(context.Context, wire.ServiceName) (wire.AdmissionResponse, error)
	Unlock(context.Context, wire.ServiceName) (wire.Service, error)
}
