package rollback

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/moshe-233/DeployPulse/internal/domain"
	"strings"
	"testing"
	"time"
)

func baseInput() Input {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	sw := now.Add(-time.Minute)
	dl := now.Add(time.Minute)
	return Input{Deployment: domain.Deployment{ID: "d1", Service: "demo", Trigger: domain.CLI, Artifact: domain.Artifact{Version: "v2", ImageSHA256: "sha2"}, TargetSlot: domain.Green, State: domain.Observing, SwitchedAt: &sw, ObservationDeadline: &dl}, Service: domain.Service{Name: "demo", Circuit: domain.Closed, Stable: &domain.Stable{DeployID: "d0", Artifact: domain.Artifact{Version: "v1", ImageSHA256: "sha1"}}}, Event: domain.Event{Identity: domain.Identity{Service: "demo", DeployID: "d1", Version: "v2", Slot: domain.Green}, Source: domain.Alertmanager, StartsAt: now.Add(-time.Second), ReceivedAt: now, ProviderKey: "fp", Firing: true}, Now: now, Cooldown: 5 * time.Minute, FailureThreshold: 3, StableImageVerified: true}
}
func TestPolicyObservationCreatesRollbackAndStableDedup(t *testing.T) {
	in := baseInput()
	got, err := NewPolicy().Evaluate(in)
	if err != nil {
		t.Fatal(err)
	}
	if got.Disposition != domain.Accepted || !got.CountFailure || !got.CreateRollback || got.DedupKey != "incident:v1:demo:d1:v2:green:observation" {
		t.Fatalf("decision=%+v", got)
	}
}
func TestPolicyFiltersOldResolvedAndOutsideWindow(t *testing.T) {
	for name, mut := range map[string]func(*Input){"old": func(i *Input) { i.Event.StartsAt = i.Deployment.SwitchedAt.Add(-time.Second) }, "resolved": func(i *Input) { i.Event.Firing = false }, "late": func(i *Input) { i.Event.ReceivedAt = *i.Deployment.ObservationDeadline }} {
		t.Run(name, func(t *testing.T) {
			in := baseInput()
			mut(&in)
			got, err := NewPolicy().Evaluate(in)
			if err != nil {
				t.Fatal(err)
			}
			if got.Disposition != domain.Ignored {
				t.Fatalf("decision=%+v", got)
			}
		})
	}
}
func TestPolicySuppressesCooldownButCountsAndNoRecursion(t *testing.T) {
	in := baseInput()
	last := in.Now.Add(-time.Minute)
	in.Service.LastRollbackAt = &last
	got, err := NewPolicy().Evaluate(in)
	if err != nil {
		t.Fatal(err)
	}
	if !got.CountFailure || got.CreateRollback {
		t.Fatalf("decision=%+v", got)
	}
	in.Deployment.Trigger = domain.AutoRollback
	got, err = NewPolicy().Evaluate(in)
	if err != nil {
		t.Fatal(err)
	}
	if !got.OpenCircuit || got.CreateRollback {
		t.Fatalf("auto decision=%+v", got)
	}
}
func TestPolicyOpensWithoutStableAndPostObservationDoesNotRollback(t *testing.T) {
	in := baseInput()
	in.Service.Stable = nil
	got, err := NewPolicy().Evaluate(in)
	if err != nil {
		t.Fatal(err)
	}
	if !got.OpenCircuit || got.CreateRollback {
		t.Fatalf("decision=%+v", got)
	}
	in = baseInput()
	in.Deployment.State = domain.Succeeded
	got, err = NewPolicy().Evaluate(in)
	if err != nil {
		t.Fatal(err)
	}
	if got.CreateRollback || got.CountFailure || got.DedupKey == "" {
		t.Fatalf("terminal decision=%+v", got)
	}
}

func TestPolicyUsesPostObservationDedupForTerminalDeployment(t *testing.T) {
	in := baseInput()
	in.Deployment.State = domain.Succeeded
	got, err := NewPolicy().Evaluate(in)
	if err != nil {
		t.Fatal(err)
	}
	if got.DedupKey != PostObservationKey(in) {
		t.Fatalf("dedup key = %q, want %q", got.DedupKey, PostObservationKey(in))
	}
	if got.CountFailure || got.CreateRollback {
		t.Fatalf("terminal decision = %+v", got)
	}
}

func TestPolicyIgnoresResolvedAndPreSwitchTerminalEvents(t *testing.T) {
	in := baseInput()
	in.Deployment.State = domain.Succeeded
	in.Event.Firing = false
	got, err := NewPolicy().Evaluate(in)
	if err != nil {
		t.Fatal(err)
	}
	if got.Disposition != domain.Ignored {
		t.Fatalf("resolved terminal decision = %+v", got)
	}

	in = baseInput()
	in.Deployment.State = domain.Failed
	in.Event.StartsAt = in.Deployment.SwitchedAt.Add(-time.Second)
	got, err = NewPolicy().Evaluate(in)
	if err != nil {
		t.Fatal(err)
	}
	if got.Disposition != domain.Ignored {
		t.Fatalf("pre-switch terminal decision = %+v", got)
	}

	in = baseInput()
	in.Deployment.State = domain.Failed
	in.Deployment.SwitchedAt = nil
	got, err = NewPolicy().Evaluate(in)
	if err != nil {
		t.Fatal(err)
	}
	if got.Disposition != domain.Ignored {
		t.Fatalf("pre-switch failed deployment decision = %+v", got)
	}
}
func TestPolicyRejectsInvalidInput(t *testing.T) {
	in := baseInput()
	in.Event.Source = domain.Source("bad")
	if _, err := NewPolicy().Evaluate(in); !errors.Is(err, domain.ErrInvalidInput) {
		t.Fatalf("err=%v", err)
	}
}

func TestPostObservationKeyUsesUTCJSONArrayEncoding(t *testing.T) {
	in := baseInput()
	in.Event.StartsAt = time.Date(2026, 1, 1, 8, 0, 0, 123, time.FixedZone("CST", 8*60*60))
	raw, err := json.Marshal([]any{in.Event.Source, in.Event.ProviderKey, in.Event.StartsAt.UTC().Format(time.RFC3339Nano)})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	want := fmt.Sprintf("incident:v1:demo:d1:v2:green:post:%s", hex.EncodeToString(sum[:]))
	if got := PostObservationKey(in); got != want {
		t.Fatalf("key = %q, want %q", got, want)
	}
}

func TestPolicyRejectsColonInDedupIdentifiers(t *testing.T) {
	in := baseInput()
	in.Deployment.Service = "demo:bad"
	in.Event.Identity.Service = in.Deployment.Service
	if _, err := NewPolicy().Evaluate(in); !errors.Is(err, domain.ErrInvalidInput) {
		t.Fatalf("err=%v", err)
	}
}

func TestPolicyOpensWithoutSchedulingRollbackWhenThresholdReached(t *testing.T) {
	in := baseInput()
	in.Service.ConsecutiveFailures = 2
	in.FailureThreshold = 3
	got, err := NewPolicy().Evaluate(in)
	if err != nil {
		t.Fatal(err)
	}
	if !got.CountFailure || !got.OpenCircuit || got.CreateRollback {
		t.Fatalf("decision = %+v, want CountFailure=true OpenCircuit=true CreateRollback=false", got)
	}
}

func TestPolicyUsesUnobservedPrefixForS6ActiveFailedDeployment(t *testing.T) {
	in := baseInput()
	in.Deployment.State = domain.Failed
	in.Deployment.ErrorReason = "drain_timeout_in_flight"
	got, err := NewPolicy().Evaluate(in)
	if err != nil {
		t.Fatal(err)
	}
	if got.Disposition != domain.Accepted || !strings.Contains(got.DedupKey, ":unobserved:") {
		t.Fatalf("decision = %+v, want Accepted with :unobserved: dedup key", got)
	}
}

func TestPolicyIgnoresEventsForAlreadyFailedNonS6Deployment(t *testing.T) {
	in := baseInput()
	in.Deployment.State = domain.Failed
	in.Deployment.ErrorReason = "observation_fault"
	got, err := NewPolicy().Evaluate(in)
	if err != nil {
		t.Fatal(err)
	}
	if got.Disposition != domain.Ignored || got.CreateRollback || got.CountFailure {
		t.Fatalf("decision = %+v, want Ignored for already-failed deployment (no duplicate post-incident amplification)", got)
	}
}
