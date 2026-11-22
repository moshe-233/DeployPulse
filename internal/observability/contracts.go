package observability

import (
	"context"
	"encoding/json"
	"github.com/moshe-233/DeployPulse/internal/domain"
	"time"
)

// Reading unavailable values must omit numeric data and retain the actual cause.
type Reading[T any] struct {
	Status            string
	Value             *T
	UnavailableReason string
}

// MemoryLimit is read from cgroup memory.max, never inferred from config.
// Unlimited corresponds to the literal "max"; Bytes must be nil in that case.
type MemoryLimit struct {
	Unlimited bool
	Bytes     *uint64
}
type Snapshot struct {
	At                              time.Time
	CPUUsageNS                      Reading[uint64]
	MemoryBytes, SwapBytes          Reading[uint64]
	MemoryLimit                     Reading[MemoryLimit]
	FDCount                         Reading[uint64]
	TCPNetNS                        Reading[json.RawMessage]
	MemoryEvents, MemoryEventsLocal Reading[map[string]uint64]
}
type Frozen struct {
	Identity          domain.Identity
	Frames            []Snapshot
	SampleInterval    time.Duration
	FramesCaptured    int
	LastSampleAt      *time.Time
	EventReceivedAt   time.Time
	UnavailableReason string
}
type Sampler interface {
	// Start covers PRECHECKING through observation; a bounded buffer is <=2 MiB.
	Start(context.Context, domain.Identity, string) error
	Freeze(context.Context, string) (Frozen, error)
	Stop(context.Context, string) error
}
type Targets interface {
	// These operations merge under one writer, fsync+rename+dir fsync, preserving
	// other deployments. Remove only targets matching the complete Identity.
	Register(context.Context, domain.Identity, string) error
	Remove(context.Context, domain.Identity) error
}
type Evidence struct {
	Incident      domain.Incident
	Event         domain.Event // Original StartsAt and ReceivedAt remain distinct.
	Phase         string       // observation, post_observation or unobserved_active.
	Traffic       Traffic
	Frozen        Frozen
	Inspect       Reading[json.RawMessage]
	Logs          Reading[[]string]
	CurrentCgroup Reading[json.RawMessage]
}
type Traffic struct {
	Observed   bool
	P99Seconds *float64 // nil for zero traffic or unavailable; never NaN/Inf or fake 0.
}
type Reports interface {
	// Persist renders both formats from Evidence, with fsync and atomic rename.
	// It returns only after both are durable. It does not write SQLite or delete
	// containers. Retry uses the same incident ID and verifies content digests.
	Persist(context.Context, Evidence) (domain.Incident, error)
	// Recover completes Markdown/DB-reference handoff from durable canonical
	// JSON without recollecting evidence. JSON is renamed before Markdown;
	// unfinished temporary files alone are not valid evidence.
	Recover(context.Context, string) (domain.Incident, error)
}
