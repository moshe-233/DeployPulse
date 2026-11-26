package deploy

import (
	"context"
	"errors"
	"github.com/moshe-233/DeployPulse/internal/domain"
	"github.com/moshe-233/DeployPulse/internal/store"
	"time"
)

func (c *coordinator) reconcileDeployment(ctx context.Context, deployment domain.Deployment, instanceID string) error {
	if deployment.State == domain.Switching {
		return c.reconcileSwitching(ctx, deployment, instanceID)
	}
	if deployment.State == domain.Observing {
		return c.reconcileObserving(ctx, deployment, instanceID)
	}
	return c.options.Store.Fail(ctx, storeFailure(deployment, "interrupted_by_restart", deployment.Trigger == domain.AutoRollback))
}
func (c *coordinator) reconcileSwitching(ctx context.Context, d domain.Deployment, instanceID string) error {
	traffic, err := c.options.Nginx.ObserveTraffic(ctx, d.Service)
	if err == nil && traffic.Identity.DeployID == d.ID && d.ContainerID != nil {
		return c.options.Store.EnterObservation(ctx, switchedFor(d, c.options.Now()), instanceID, c.options.PID)
	}
	return c.options.Store.Fail(ctx, storeFailure(d, "interrupted_before_reload", d.Trigger == domain.AutoRollback))
}
func (c *coordinator) reconcileObserving(ctx context.Context, d domain.Deployment, instanceID string) error {
	if d.ContainerID == nil {
		return errors.New("deploy: observing deployment missing container")
	}
	state, err := c.options.Docker.Inspect(ctx, *d.ContainerID)
	if err != nil || !state.Running {
		_, err = c.HandleEvent(ctx, domain.Event{Identity: domain.Identity{Service: d.Service, DeployID: d.ID, Version: d.Artifact.Version, Slot: d.TargetSlot}, Source: domain.DockerDie, ContainerID: *d.ContainerID, StartsAt: c.options.Now(), ReceivedAt: c.options.Now(), Firing: true})
		return err
	}
	if d.ObservationDeadline != nil && !c.options.Now().Before(*d.ObservationDeadline) {
		return c.options.Store.Complete(ctx, store.Completion{Transition: store.Transition{DeployID: d.ID, From: domain.Observing, To: domain.Succeeded, Now: c.options.Now()}, FailureThreshold: c.options.FailureLimit})
	}
	return c.options.Store.RebindLock(ctx, domain.Lock{Service: d.Service, DeployID: d.ID, HolderInstanceID: instanceID, HolderPID: c.options.PID, AcquiredAt: c.options.Now(), ExpiresAt: c.options.Now().Add(c.options.LockTTL)})
}

func storeFailure(d domain.Deployment, reason string, force bool) store.Failure {
	return store.Failure{Transition: store.Transition{DeployID: d.ID, From: d.State, To: domain.Failed, Now: time.Now().UTC()}, Reason: reason, FailureThreshold: 3, ForceOpen: force}
}
func switchedFor(d domain.Deployment, now time.Time) store.Switched {
	return store.Switched{Transition: store.Transition{DeployID: d.ID, From: domain.Switching, To: domain.Observing, Now: now}, ContainerID: valueOrEmpty(d.ContainerID), SwitchedAt: now, ObservationDeadline: now.Add(60 * time.Second)}
}
