package deploy

import (
	"context"
	"errors"
	"time"

	"github.com/moshe-233/DeployPulse/internal/docker"
	"github.com/moshe-233/DeployPulse/internal/domain"
	"github.com/moshe-233/DeployPulse/internal/nginx"
	"github.com/moshe-233/DeployPulse/internal/store"
)

func (c *coordinator) reconcileDeployment(ctx context.Context, deployment domain.Deployment, instanceID string) error {
	if deployment.State == domain.Switching {
		return c.reconcileSwitching(ctx, deployment, instanceID)
	}
	if deployment.State == domain.Observing {
		return c.reconcileObserving(ctx, deployment, instanceID)
	}
	if deployment.State == domain.Building || deployment.State == domain.Prechecking {
		c.cleanupInterrupted(ctx, deployment)
	}
	return c.options.Store.Fail(ctx, storeFailure(c, deployment, "interrupted_by_restart", deployment.Trigger == domain.AutoRollback))
}
func (c *coordinator) reconcileSwitching(ctx context.Context, d domain.Deployment, instanceID string) error {
	active, activeErr := c.options.Nginx.ReadActive(ctx, d.Service)
	traffic, err := c.options.Nginx.ObserveTraffic(ctx, d.Service)
	identity := domain.Identity{Service: d.Service, DeployID: d.ID, Version: d.Artifact.Version, Slot: d.TargetSlot}
	if err == nil && activeErr == nil && traffic.Identity == identity && active.Identity == identity && d.ContainerID != nil {
		old, oldErr := c.previousUpstream(ctx, d)
		if oldErr != nil {
			return oldErr
		}
		var drainedOld *nginx.Upstream
		if old.ContainerID != "" {
			c.markPlannedStop(old.ContainerID)
			drain, drainErr := c.options.Nginx.Drain(ctx, old)
			if drainErr != nil {
				c.unmarkPlannedStop(old.ContainerID)
				return c.options.Store.Fail(ctx, storeFailure(c, d, "drain_failed", d.Trigger == domain.AutoRollback))
			}
			if !drain.Completed {
				c.unmarkPlannedStop(old.ContainerID)
				switched := c.options.Now()
				return c.options.Store.Fail(ctx, store.Failure{
					Transition: store.Transition{DeployID: d.ID, From: domain.Switching, To: domain.Failed, Now: switched},
					Reason:     "drain_timeout_in_flight", ActiveSlot: &d.TargetSlot, SwitchedAt: &switched,
					FailureThreshold: c.options.FailureLimit, ForceOpen: d.Trigger == domain.AutoRollback,
				})
			}
			drainedOld = &old
		}
		now := c.options.Now()
		deadline := now.Add(c.options.Observe)
		if err := c.options.Store.EnterObservation(ctx, store.Switched{
			Transition:  store.Transition{DeployID: d.ID, From: domain.Switching, To: domain.Observing, Now: now},
			ContainerID: valueOrEmpty(d.ContainerID), SwitchedAt: now, ObservationDeadline: deadline,
		}, instanceID, c.options.PID); err != nil {
			return err
		}
		if drainedOld != nil {
			_ = c.options.Targets.Remove(ctx, drainedOld.Identity)
			_ = c.options.Sampler.Stop(ctx, drainedOld.ContainerID)
			_ = c.options.Docker.Remove(ctx, drainedOld.ContainerID, drainedOld.Identity.DeployID)
		}
		_ = c.options.Sampler.Start(c.root, identity, *d.ContainerID)
		c.scheduleObservation(d.Service, d.ID, deadline)
		return nil
	}
	if err != nil && c.bothSlotsUnhealthy(ctx, d) {
		return c.options.Store.Fail(ctx, storeFailure(c, d, "interrupted_both_slots_unhealthy", true))
	}
	if activeErr == nil && active.Identity == identity {
		if candidate, recoverErr := c.options.Nginx.RecoverChange(ctx, d.Service); recoverErr == nil && candidate.Upstream.Identity == identity {
			if change, beginErr := c.options.Nginx.BeginChange(ctx, d.Service); beginErr == nil {
				_ = change.Restore(ctx, candidate)
				_ = change.Close()
			}
		}
	}
	c.cleanupInterrupted(ctx, d)
	return c.options.Store.Fail(ctx, storeFailure(c, d, "interrupted_before_reload", d.Trigger == domain.AutoRollback))
}

func (c *coordinator) bothSlotsUnhealthy(ctx context.Context, d domain.Deployment) bool {
	if c.options.Docker == nil {
		return false
	}
	managed, err := c.options.Docker.ListManaged(ctx, d.Service)
	if err != nil {
		return false
	}
	for _, ctr := range managed {
		if ctr.Running {
			return false
		}
	}
	if d.ContainerID != nil {
		if state, inspectErr := c.options.Docker.Inspect(ctx, *d.ContainerID); inspectErr == nil && state.Running {
			return false
		}
	}
	return true
}
func (c *coordinator) reconcileObserving(ctx context.Context, d domain.Deployment, instanceID string) error {
	if d.ContainerID == nil {
		return errors.New("deploy: observing deployment missing container")
	}
	state, err := c.options.Docker.Inspect(ctx, *d.ContainerID)
	if err != nil || !state.Running {
		eventAt := c.options.Now()
		if d.ObservationDeadline != nil && !eventAt.Before(*d.ObservationDeadline) {
			eventAt = d.ObservationDeadline.Add(-time.Nanosecond)
		}
		if d.SwitchedAt != nil && eventAt.Before(*d.SwitchedAt) {
			eventAt = *d.SwitchedAt
		}
		_, err = c.handleEventLocked(ctx, domain.Event{
			Identity:    domain.Identity{Service: d.Service, DeployID: d.ID, Version: d.Artifact.Version, Slot: d.TargetSlot},
			Source:      domain.DockerDie,
			ContainerID: *d.ContainerID,
			ProviderKey: *d.ContainerID + ":startup-reconcile",
			StartsAt:    eventAt,
			ReceivedAt:  eventAt,
			Firing:      true,
		})
		return err
	}
	traffic, trafficErr := c.options.Nginx.ObserveTraffic(ctx, d.Service)
	identity := domain.Identity{Service: d.Service, DeployID: d.ID, Version: d.Artifact.Version, Slot: d.TargetSlot}
	if trafficErr != nil || traffic.Identity != identity {
		if trafficErr != nil {
			return trafficErr
		}
		return errors.New("deploy: observing traffic identity mismatch")
	}
	if d.ObservationDeadline != nil && !c.options.Now().Before(*d.ObservationDeadline) {
		return c.options.Store.Complete(ctx, store.Completion{Transition: store.Transition{DeployID: d.ID, From: domain.Observing, To: domain.Succeeded, Now: c.options.Now()}, FailureThreshold: c.options.FailureLimit})
	}
	if err := c.options.Sampler.Start(ctx, identity, *d.ContainerID); err != nil {
		return err
	}
	if d.ObservationDeadline != nil {
		c.scheduleObservation(d.Service, d.ID, *d.ObservationDeadline)
	}
	return c.options.Store.RebindLock(ctx, domain.Lock{Service: d.Service, DeployID: d.ID, HolderInstanceID: instanceID, HolderPID: c.options.PID, AcquiredAt: c.options.Now(), ExpiresAt: c.options.Now().Add(c.options.LockTTL)})
}

func (c *coordinator) previousUpstream(ctx context.Context, deployment domain.Deployment) (nginx.Upstream, error) {
	managed, err := c.options.Docker.ListManaged(ctx, deployment.Service)
	if err != nil {
		return nginx.Upstream{}, err
	}
	port := 0
	if svc, svcErr := c.serviceConfig(deployment.Service); svcErr == nil {
		port = svc.ContainerPort
	}
	for _, container := range managed {
		if container.Identity.Service != deployment.Service || container.Identity.Slot == deployment.TargetSlot || container.ID == valueOrEmpty(deployment.ContainerID) {
			continue
		}
		if container.Address == "" {
			continue
		}
		return nginx.Upstream{Identity: container.Identity, ContainerID: container.ID, Address: containerAddress(container.Address, port)}, nil
	}
	return nginx.Upstream{}, nil
}

func (c *coordinator) cleanupInterrupted(ctx context.Context, deployment domain.Deployment) {
	identity := domain.Identity{Service: deployment.Service, DeployID: deployment.ID, Version: deployment.Artifact.Version, Slot: deployment.TargetSlot}
	containers := make([]docker.Container, 0, 1)
	if deployment.ContainerID != nil {
		if state, err := c.options.Docker.Inspect(ctx, *deployment.ContainerID); err == nil {
			containers = append(containers, state)
		}
	} else if managed, err := c.options.Docker.ListManaged(ctx, deployment.Service); err == nil {
		for _, container := range managed {
			if container.Identity == identity {
				containers = append(containers, container)
			}
		}
	}
	for _, container := range containers {
		if container.Identity != identity {
			continue
		}
		_ = c.options.Targets.Remove(ctx, identity)
		_ = c.options.Sampler.Stop(ctx, container.ID)
		if container.Running {
			c.markPlannedStop(container.ID)
			_ = c.options.Docker.SignalTERM(ctx, container.ID)
			_, _ = c.options.Docker.WaitExited(ctx, container.ID)
		}
		_ = c.options.Docker.Remove(ctx, container.ID, deployment.ID)
	}
}

func storeFailure(c *coordinator, d domain.Deployment, reason string, force bool) store.Failure {
	return store.Failure{Transition: store.Transition{DeployID: d.ID, From: d.State, To: domain.Failed, Now: c.options.Now()}, Reason: reason, FailureThreshold: c.options.FailureLimit, ForceOpen: force || d.Trigger == domain.AutoRollback}
}
func switchedFor(d domain.Deployment, now time.Time, observe time.Duration) store.Switched {
	return store.Switched{Transition: store.Transition{DeployID: d.ID, From: domain.Switching, To: domain.Observing, Now: now}, ContainerID: valueOrEmpty(d.ContainerID), SwitchedAt: now, ObservationDeadline: now.Add(observe)}
}
