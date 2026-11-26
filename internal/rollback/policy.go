package rollback

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/moshe-233/DeployPulse/internal/domain"
	"time"
)

type policy struct{}

func NewPolicy() Policy { return policy{} }
func (policy) Evaluate(in Input) (Decision, error) {
	if in.Deployment.ID == "" || in.Deployment.Service == "" || in.Event.Identity.Service != in.Deployment.Service || in.Event.Identity.DeployID != in.Deployment.ID || in.Event.Identity.Version != in.Deployment.Artifact.Version || in.Event.Identity.Slot != in.Deployment.TargetSlot {
		return Decision{}, fmt.Errorf("%w: event identity mismatch", domain.ErrInvalidInput)
	}
	if in.Event.Source != domain.Alertmanager && in.Event.Source != domain.DockerOOM && in.Event.Source != domain.DockerDie {
		return Decision{}, fmt.Errorf("%w: invalid event source", domain.ErrInvalidInput)
	}
	key := observationKey(in)
	if in.Deployment.State == domain.Succeeded || in.Deployment.State == domain.Failed {
		return Decision{Disposition: domain.Accepted, DedupKey: key, Reason: "terminal_state"}, nil
	}
	if in.Deployment.State != domain.Observing || !in.Event.Firing {
		return Decision{Disposition: domain.Ignored, DedupKey: key, Reason: "outside_observation"}, nil
	}
	if in.Deployment.SwitchedAt == nil || in.Deployment.ObservationDeadline == nil || in.Event.StartsAt.Before(*in.Deployment.SwitchedAt) || !in.Event.ReceivedAt.Before(*in.Deployment.ObservationDeadline) {
		return Decision{Disposition: domain.Ignored, DedupKey: key, Reason: "outside_observation"}, nil
	}
	d := Decision{Disposition: domain.Accepted, DedupKey: key, CountFailure: true, Reason: "observation_fault"}
	if in.Deployment.Trigger == domain.AutoRollback || in.Deployment.Trigger == domain.ManualRollback {
		d.OpenCircuit = in.Deployment.Trigger == domain.AutoRollback
		return d, nil
	}
	if in.Service.Stable == nil || !in.StableImageVerified {
		d.OpenCircuit = true
		d.Reason = "stable_image_unavailable"
		return d, nil
	}
	if in.Service.LastRollbackAt != nil && in.Cooldown > 0 && in.Now.Sub(*in.Service.LastRollbackAt) < in.Cooldown {
		return d, nil
	}
	d.CreateRollback = true
	return d, nil
}
func observationKey(in Input) string {
	return fmt.Sprintf("incident:v1:%s:%s:%s:%s:observation", in.Deployment.Service, in.Deployment.ID, in.Deployment.Artifact.Version, in.Deployment.TargetSlot)
}
func PostObservationKey(in Input) string {
	raw, _ := json.Marshal([]any{in.Event.Source, in.Event.ProviderKey, in.Event.StartsAt.UTC().Format(time.RFC3339Nano)})
	sum := sha256.Sum256(raw)
	return fmt.Sprintf("incident:v1:%s:%s:%s:%s:post:%s", in.Deployment.Service, in.Deployment.ID, in.Deployment.Artifact.Version, in.Deployment.TargetSlot, hex.EncodeToString(sum[:]))
}

var _ = errors.Is
