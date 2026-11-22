// Package client is the CLI's pure HTTP port. Neither it nor cmd/deploypulse may
// import store/Docker drivers, even indirectly through a server implementation.
package client

import (
	"context"
	"github.com/moshe-233/DeployPulse/internal/wire"
	"io"
)

type Client interface {
	Deploy(context.Context, wire.ServiceName, wire.DeployRequest) (wire.AdmissionResponse, error)
	Status(context.Context, wire.ServiceName) (wire.StatusResponse, error)
	History(context.Context, wire.ServiceName, int, *wire.DeploymentID) (wire.HistoryResponse, error)
	Rollback(context.Context, wire.ServiceName) (wire.AdmissionResponse, error)
	Unlock(context.Context, wire.ServiceName) (wire.Service, error)
	// Caller closes returned body; markdown selects text/markdown, otherwise JSON.
	Report(context.Context, wire.DeploymentID, bool) (io.ReadCloser, error)
}
