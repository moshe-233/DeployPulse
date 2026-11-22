// Package docker's production implementation must call github.com/moby/moby/client
// directly with default API negotiation. No CLI or production test double.
package docker

import (
	"context"
	"github.com/moshe-233/DeployPulse/internal/domain"
	"io"
	"time"
)

type Network struct{ ID, Name string }
type BuildSpec struct {
	Context         io.Reader
	Dockerfile, Tag string
	Labels          map[string]string
}
type ContainerSpec struct {
	Identity                     domain.Identity
	ImageSHA256, NetworkID       string
	MemoryBytes, MemorySwapBytes int64
	Port                         int
	Environment                  map[string]string // Only validated config-derived/whitelisted values.
}
type Container struct {
	ID                               string
	Identity                         domain.Identity
	ImageSHA256, Address, CgroupPath string
	PID                              int
	Running, OOMKilled               bool
	ExitCode                         int
}
type ExecResult struct {
	ExitCode       int
	Stdout, Stderr []byte
}
type Event struct {
	ContainerID, Action string
	At                  time.Time
	Labels              map[string]string
}
type Stats struct {
	ReadAt      time.Time
	CPUUsageNS  uint64
	MemoryBytes uint64
}

// EventStream reports terminal subscription errors (including EOF); the caller
// must reconnect with overlap and dedup, never silently lose monitoring.
type EventStream interface {
	Next(context.Context) (Event, error)
	Close() error
}
type Engine interface {
	Ping(context.Context) (string, error)
	EnsureNetwork(context.Context, string) (Network, error)
	InspectNetwork(context.Context, string) (Network, error)
	RemoveNetwork(context.Context, string) error
	// Build consumes Context but does not close caller-owned input. It consumes
	// and validates Docker JSON error frames even when HTTP status is 200.
	Build(context.Context, BuildSpec) (domain.Artifact, error)
	InspectImage(context.Context, string) (domain.Artifact, error)
	Create(context.Context, ContainerSpec) (Container, error)
	Start(context.Context, string) error
	Inspect(context.Context, string) (Container, error)
	ListManaged(context.Context, string) ([]Container, error)
	// SignalTERM is used only after verified drain. Never use Docker's timed
	// stop endpoint, which can escalate to SIGKILL when the timeout elapses.
	SignalTERM(context.Context, string) error
	WaitExited(context.Context, string) (int, error)
	// Remove refuses running containers and validates deploy ownership.
	Remove(context.Context, string, string) error
	Exec(context.Context, string, []string) (ExecResult, error)
	Logs(context.Context, string, int) (io.ReadCloser, error) // Caller closes; tail <= 200.
	Stats(context.Context, string) (Stats, error)
	Events(context.Context, time.Time) (EventStream, error)
}
