package deploy

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/moshe-233/DeployPulse/internal/config"
	"github.com/moshe-233/DeployPulse/internal/docker"
	"github.com/moshe-233/DeployPulse/internal/domain"
	"github.com/moshe-233/DeployPulse/internal/nginx"
	"github.com/moshe-233/DeployPulse/internal/observability"
	"github.com/moshe-233/DeployPulse/internal/rollback"
	"github.com/moshe-233/DeployPulse/internal/store"
)

type Options struct {
	Store         store.Repository
	Docker        docker.Engine
	Nginx         nginx.Controller
	Sampler       observability.Sampler
	Targets       observability.Targets
	Reports       observability.Reports
	Policy        rollback.Policy
	Config        config.Config
	InstanceID    string
	PID           int
	RootContext   context.Context
	HTTPClient    *http.Client
	Now           func() time.Time
	LockTTL       time.Duration
	Observe       time.Duration
	Cooldown      time.Duration
	FailureLimit  int64
	BuildContext  func(config.Service) (io.Reader, error)
	NetworkID     string
	WebhookWindow time.Duration
}

type coordinator struct {
	options      Options
	root         context.Context
	mu           sync.Mutex
	queues       map[string]*sync.Mutex
	plannedStops map[string]struct{}
	work         sync.WaitGroup
}

func NewCoordinator(options Options) (Coordinator, error) {
	if options.Store == nil || options.Docker == nil || options.Nginx == nil || options.Sampler == nil || options.Targets == nil || options.Reports == nil {
		return nil, errors.New("deploy: store, docker, nginx, sampler, targets and reports are required")
	}
	if options.Policy == nil {
		options.Policy = rollback.NewPolicy()
	}
	if options.InstanceID == "" {
		options.InstanceID = "instance-default"
	}
	if options.PID <= 0 {
		options.PID = os.Getpid()
	}
	if options.RootContext == nil {
		options.RootContext = context.Background()
	}
	if options.Now == nil {
		options.Now = func() time.Time { return time.Now().UTC() }
	}
	if options.LockTTL <= 0 {
		options.LockTTL = 2 * time.Minute
	}
	if options.Observe <= 0 {
		options.Observe = 60 * time.Second
	}
	if options.FailureLimit <= 0 {
		options.FailureLimit = 3
	}
	if options.WebhookWindow <= 0 {
		options.WebhookWindow = 5 * time.Minute
	}
	if options.HTTPClient == nil {
		options.HTTPClient = &http.Client{Timeout: 5 * time.Second}
	}
	return &coordinator{options: options, root: options.RootContext, queues: make(map[string]*sync.Mutex), plannedStops: make(map[string]struct{})}, nil
}

func (c *coordinator) markPlannedStop(containerID string) {
	if containerID == "" {
		return
	}
	c.mu.Lock()
	c.plannedStops[containerID] = struct{}{}
	c.mu.Unlock()
}

func (c *coordinator) unmarkPlannedStop(containerID string) {
	if containerID == "" {
		return
	}
	c.mu.Lock()
	delete(c.plannedStops, containerID)
	c.mu.Unlock()
}

func (c *coordinator) isPlannedStop(containerID string) bool {
	if containerID == "" {
		return false
	}
	c.mu.Lock()
	_, ok := c.plannedStops[containerID]
	c.mu.Unlock()
	return ok
}

func (c *coordinator) serviceQueue(service string) *sync.Mutex {
	c.mu.Lock()
	defer c.mu.Unlock()
	if queue, ok := c.queues[service]; ok {
		return queue
	}
	queue := &sync.Mutex{}
	c.queues[service] = queue
	return queue
}

func (c *coordinator) Submit(ctx context.Context, intent domain.Intent) (domain.Deployment, domain.Disposition, error) {
	if ctx == nil {
		return domain.Deployment{}, "", errors.New("deploy: context is nil")
	}
	if intent.Service == "" || intent.Version == "" {
		return domain.Deployment{}, "", fmt.Errorf("%w: service and version are required", domain.ErrInvalidInput)
	}
	if len(c.options.Config.Services) > 0 {
		service, configErr := c.serviceConfig(intent.Service)
		if configErr != nil {
			return domain.Deployment{}, "", configErr
		}
		faultMode := intent.FaultMode
		if faultMode == "" {
			faultMode = "none"
		}
		if !contains(service.FaultModes, faultMode) {
			return domain.Deployment{}, "", fmt.Errorf("%w: fault mode %q is not enabled for service %q", domain.ErrInvalidInput, faultMode, intent.Service)
		}
	}
	status, err := c.options.Store.Status(ctx, intent.Service)
	if err != nil {
		return domain.Deployment{}, "", err
	}
	target := domain.Blue
	if status.Service.ActiveSlot != nil && *status.Service.ActiveSlot == domain.Blue {
		target = domain.Green
	}
	id := deploymentID(intent.Service, intent.Version, intent.Trigger, c.options.Now())
	if intent.Trigger == domain.Webhook && intent.DeliveryID != "" {
		id = intent.DeliveryID
	}
	admitted, disposition, err := c.options.Store.Admit(ctx, store.Admission{
		Deployment: domain.Deployment{
			ID: id, Service: intent.Service, Trigger: intent.Trigger, FaultMode: intent.FaultMode,
			SourceRepository: intent.SourceRepository, SourceRef: intent.SourceRef,
			Artifact: domain.Artifact{Version: intent.Version}, TargetSlot: target,
		},
		InstanceID: c.options.InstanceID, PID: c.options.PID, Now: c.options.Now(), LockExpiresAt: c.options.Now().Add(c.options.LockTTL), WebhookWindow: c.options.WebhookWindow,
	})
	if err != nil || disposition != domain.Accepted {
		return admitted, disposition, err
	}
	managed, err := c.options.Docker.ListManaged(c.root, intent.Service)
	if err != nil {
		failureErr := c.failAdmission(c.root, admitted, "list_managed_failed")
		return admitted, disposition, errors.Join(err, failureErr)
	}
	for _, existing := range managed {
		if existing.Identity.Slot == target {
			conflictErr := fmt.Errorf("%w: target slot %s is occupied", domain.ErrConflict, target)
			failureErr := c.failAdmission(c.root, admitted, "target_slot_occupied")
			return admitted, disposition, errors.Join(conflictErr, failureErr)
		}
	}
	c.startBackground(func() {
		queue := c.serviceQueue(admitted.Service)
		queue.Lock()
		defer queue.Unlock()
		_ = c.execute(c.root, admitted)
	})
	return admitted, disposition, nil
}

func (c *coordinator) ManualRollback(ctx context.Context, service string) (domain.Deployment, error) {
	status, err := c.options.Store.Status(ctx, service)
	if err != nil {
		return domain.Deployment{}, err
	}
	if status.Lock != nil || status.Current != nil {
		return domain.Deployment{}, fmt.Errorf("%w: service has an active deployment", domain.ErrConflict)
	}
	if status.Service.Stable == nil || status.Service.Stable.DeployID == "" {
		return domain.Deployment{}, domain.ErrNoRollbackTarget
	}
	currentID := status.Service.Stable.DeployID
	previous, err := c.options.Store.PreviousStable(ctx, service, currentID)
	if err != nil {
		return domain.Deployment{}, err
	}
	target := domain.Blue
	if status.Service.ActiveSlot != nil && *status.Service.ActiveSlot == domain.Blue {
		target = domain.Green
	}
	id := deploymentID(service, previous.Artifact.Version, domain.ManualRollback, c.options.Now())
	rollbackOf := currentID
	admitted, _, err := c.options.Store.Admit(ctx, store.Admission{Deployment: domain.Deployment{ID: id, Service: service, Trigger: domain.ManualRollback, Artifact: previous.Artifact, TargetSlot: target, RollbackOf: &rollbackOf}, InstanceID: c.options.InstanceID, PID: c.options.PID, Now: c.options.Now(), LockExpiresAt: c.options.Now().Add(c.options.LockTTL)})
	if err != nil {
		return domain.Deployment{}, err
	}
	c.startBackground(func() {
		q := c.serviceQueue(service)
		q.Lock()
		defer q.Unlock()
		_ = c.execute(c.root, admitted)
	})
	return admitted, nil
}

func (c *coordinator) Unlock(ctx context.Context, service string) (domain.Service, error) {
	return c.options.Store.Unlock(ctx, service, c.options.Now())
}

func (c *coordinator) Status(ctx context.Context, service string) (domain.ServiceStatus, error) {
	status, err := c.options.Store.Status(ctx, service)
	if err != nil {
		return domain.ServiceStatus{}, err
	}
	if page, histErr := c.options.Store.History(ctx, domain.HistoryQuery{Service: service, Limit: 1}); histErr == nil && len(page.Items) > 0 {
		latest := page.Items[0]
		if latest.State == domain.Failed && latest.ErrorReason == "drain_timeout_in_flight" {
			status.Warnings = append(status.Warnings, "active slot is serving without observation protection after drain_timeout_in_flight")
		}
	}
	if status.Service.ActiveSlot != nil && c.options.Docker != nil {
		if managed, listErr := c.options.Docker.ListManaged(ctx, service); listErr == nil {
			for _, ctr := range managed {
				if ctr.Running && ctr.Identity.Slot != *status.Service.ActiveSlot {
					status.Warnings = append(status.Warnings, fmt.Sprintf("residual %s slot container %s remains running", ctr.Identity.Slot, ctr.ID))
				}
			}
		}
	}
	return status, nil
}
func (c *coordinator) History(ctx context.Context, query domain.HistoryQuery) (domain.HistoryPage, error) {
	return c.options.Store.History(ctx, query)
}
func (c *coordinator) Incident(ctx context.Context, id string) (domain.Incident, error) {
	return c.options.Store.Incident(ctx, id)
}

func (c *coordinator) Wait() {
	c.work.Wait()
}

func (c *coordinator) startBackground(work func()) {
	c.work.Add(1)
	go func() {
		defer c.work.Done()
		work()
	}()
}

func (c *coordinator) execute(ctx context.Context, deployment domain.Deployment) error {
	now := c.options.Now()
	if err := c.options.Store.Advance(ctx, store.Transition{DeployID: deployment.ID, From: domain.Pending, To: domain.Building, Now: now}); err != nil {
		return err
	}
	service, err := c.serviceConfig(deployment.Service)
	if err != nil {
		return c.fail(ctx, deployment, domain.Building, "service_config", false)
	}
	artifact := deployment.Artifact
	if deployment.Trigger == domain.AutoRollback || deployment.Trigger == domain.ManualRollback {
		artifact, err = c.options.Docker.InspectImage(ctx, artifact.ImageTag)
		if err == nil && deployment.Artifact.ImageSHA256 != "" && artifact.ImageSHA256 != deployment.Artifact.ImageSHA256 {
			err = fmt.Errorf("image digest mismatch: got %s want %s", artifact.ImageSHA256, deployment.Artifact.ImageSHA256)
		}
	} else {
		var reader io.Reader
		reader, err = c.buildContext(ctx, service, deployment)
		if err == nil {
			artifact, err = c.options.Docker.Build(ctx, docker.BuildSpec{Context: reader, Dockerfile: service.Dockerfile, Tag: imageTag(service, deployment), Labels: map[string]string{"deploypulse.artifact_service": deployment.Service, "deploypulse.artifact_version": deployment.Artifact.Version}})
		}
		if err == nil {
			var inspectedArtifact domain.Artifact
			inspectedArtifact, err = c.options.Docker.InspectImage(ctx, artifact.ImageTag)
			if err == nil && inspectedArtifact.ImageSHA256 != artifact.ImageSHA256 {
				err = fmt.Errorf("image digest mismatch: got %s want %s", inspectedArtifact.ImageSHA256, artifact.ImageSHA256)
			}
		}
	}
	if err != nil {
		reason := "build_failed"
		if deployment.Trigger == domain.Webhook {
			reason = "source_verification_failed"
		}
		if deployment.Trigger == domain.AutoRollback || deployment.Trigger == domain.ManualRollback {
			reason = "stable_image_unavailable"
		}
		if strings.Contains(err.Error(), "image digest mismatch") {
			reason = "image_sha256_mismatch"
		}
		return c.fail(ctx, deployment, domain.Building, reason, false)
	}
	identity := domain.Identity{Service: deployment.Service, DeployID: deployment.ID, Version: deployment.Artifact.Version, Slot: deployment.TargetSlot}
	managed, err := c.options.Docker.ListManaged(ctx, deployment.Service)
	if err != nil {
		return c.fail(ctx, deployment, domain.Building, "list_managed_failed", false)
	}
	for _, existing := range managed {
		if existing.Identity.Slot == deployment.TargetSlot {
			return c.fail(ctx, deployment, domain.Building, "target_slot_occupied", false)
		}
	}
	faultMode := deployment.FaultMode
	if faultMode == "" {
		faultMode = "none"
	}
	container, err := c.options.Docker.Create(ctx, docker.ContainerSpec{Identity: identity, ImageSHA256: artifact.ImageSHA256, NetworkID: c.options.NetworkID, MemoryBytes: service.MemoryBytes, MemorySwapBytes: service.MemorySwapBytes, Port: service.ContainerPort, Environment: containerEnvironment(deployment, faultMode)})
	if err != nil {
		return c.fail(ctx, deployment, domain.Building, "container_create_failed", false)
	}
	samplerStarted := false
	targetRegistered := false
	cleanupNew := func() {
		if targetRegistered {
			_ = c.options.Targets.Remove(ctx, identity)
		}
		if samplerStarted {
			_ = c.options.Sampler.Stop(ctx, container.ID)
		}
		if state, inspectErr := c.options.Docker.Inspect(ctx, container.ID); inspectErr == nil && state.Running {
			c.markPlannedStop(container.ID)
			_ = c.options.Docker.SignalTERM(ctx, container.ID)
			_, _ = c.options.Docker.WaitExited(ctx, container.ID)
		}
		_ = c.options.Docker.Remove(ctx, container.ID, deployment.ID)
	}
	if err := c.options.Store.Ready(ctx, store.BuildResult{Transition: store.Transition{DeployID: deployment.ID, From: domain.Building, To: domain.Prechecking, Now: c.options.Now()}, Artifact: artifact, ContainerID: container.ID}); err != nil {
		cleanupNew()
		return err
	}
	if err := c.options.Docker.Start(ctx, container.ID); err != nil {
		cleanupNew()
		return c.fail(ctx, deployment, domain.Prechecking, "start_failed", false)
	}
	if err := c.options.Sampler.Start(ctx, identity, container.ID); err != nil {
		cleanupNew()
		return c.fail(ctx, deployment, domain.Prechecking, "sampler_start_failed", false)
	}
	samplerStarted = true
	inspected, err := c.options.Docker.Inspect(ctx, container.ID)
	if err != nil {
		cleanupNew()
		return c.fail(ctx, deployment, domain.Prechecking, "inspect_failed", false)
	}
	address := containerAddress(inspected.Address, service.ContainerPort)
	if err := c.options.Targets.Register(ctx, identity, address); err != nil {
		cleanupNew()
		return c.fail(ctx, deployment, domain.Prechecking, "target_register_failed", false)
	}
	targetRegistered = true
	if err := c.probe(ctx, address, service); err != nil {
		cleanupNew()
		return c.fail(ctx, deployment, domain.Prechecking, "probe_failed", false)
	}
	if err := c.options.Store.Advance(ctx, store.Transition{DeployID: deployment.ID, From: domain.Prechecking, To: domain.Switching, Now: c.options.Now()}); err != nil {
		cleanupNew()
		return err
	}
	old, oldErr := c.options.Nginx.ReadActive(ctx, deployment.Service)
	if oldErr != nil && !errors.Is(oldErr, domain.ErrNotFound) {
		cleanupNew()
		return c.fail(ctx, deployment, domain.Switching, "read_active_failed", false)
	}
	change, err := c.options.Nginx.BeginChange(ctx, deployment.Service)
	if err != nil {
		cleanupNew()
		return c.fail(ctx, deployment, domain.Switching, "nginx_begin_failed", false)
	}
	candidate, err := change.Prepare(ctx, nginx.Upstream{Identity: identity, ContainerID: container.ID, Address: address})
	activated := false
	if err == nil {
		err = change.Validate(ctx, candidate)
	}
	if err == nil {
		err = change.Activate(ctx, candidate)
		activated = err == nil
	}
	if err == nil {
		err = c.awaitActiveTraffic(ctx, deployment.Service, identity)
	}
	if err != nil {
		slog.Error("nginx_switch_failed", "service", deployment.Service, "deploy_id", deployment.ID, "error", err)
		var restoreErr error
		if activated {
			restoreErr = change.Restore(ctx, candidate)
		}
		_ = change.Close()
		cleanupNew()
		if restoreErr != nil {
			switched := c.options.Now()
			return c.options.Store.Fail(ctx, store.Failure{
				Transition: store.Transition{DeployID: deployment.ID, From: domain.Switching, To: domain.Failed, Now: switched},
				Reason:     "nginx_restore_failed", ActiveSlot: &deployment.TargetSlot, SwitchedAt: &switched,
				FailureThreshold: c.options.FailureLimit, ForceOpen: deployment.Trigger == domain.AutoRollback,
			})
		}
		return c.fail(ctx, deployment, domain.Switching, "nginx_switch_failed", false)
	}
	_ = change.Close()
	var drainedOld *nginx.Upstream
	if old.ContainerID != "" && old.ContainerID != container.ID {
		c.markPlannedStop(old.ContainerID)
		drain, drainErr := c.options.Nginx.Drain(ctx, old)
		if drainErr != nil {
			c.unmarkPlannedStop(old.ContainerID)
			switched := c.options.Now()
			return c.options.Store.Fail(ctx, store.Failure{Transition: store.Transition{DeployID: deployment.ID, From: domain.Switching, To: domain.Failed, Now: switched}, Reason: "drain_failed", ActiveSlot: &deployment.TargetSlot, SwitchedAt: &switched, FailureThreshold: c.options.FailureLimit, ForceOpen: deployment.Trigger == domain.AutoRollback})
		}
		if !drain.Completed {
			c.unmarkPlannedStop(old.ContainerID)
			switched := c.options.Now()
			return c.options.Store.Fail(ctx, store.Failure{Transition: store.Transition{DeployID: deployment.ID, From: domain.Switching, To: domain.Failed, Now: switched}, Reason: "drain_timeout_in_flight", ActiveSlot: &deployment.TargetSlot, SwitchedAt: &switched, FailureThreshold: c.options.FailureLimit, ForceOpen: deployment.Trigger == domain.AutoRollback})
		}
		drainedOld = &old
	}
	switched := c.options.Now()
	err = c.options.Store.EnterObservation(ctx, store.Switched{Transition: store.Transition{DeployID: deployment.ID, From: domain.Switching, To: domain.Observing, Now: switched}, ContainerID: container.ID, SwitchedAt: switched, ObservationDeadline: switched.Add(c.options.Observe)}, c.options.InstanceID, c.options.PID)
	if err != nil {
		return err
	}
	if drainedOld != nil {
		_ = c.options.Targets.Remove(ctx, drainedOld.Identity)
		_ = c.options.Sampler.Stop(ctx, drainedOld.ContainerID)
		_ = c.options.Docker.Remove(ctx, drainedOld.ContainerID, drainedOld.Identity.DeployID)
	}
	c.scheduleObservation(deployment.Service, deployment.ID, switched.Add(c.options.Observe))
	return nil
}

func (c *coordinator) scheduleObservation(service, deploymentID string, deadline time.Time) {
	c.startBackground(func() {
		delay := observationDelay(c.options.Now(), deadline)
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-c.root.Done():
			return
		}
		queue := c.serviceQueue(service)
		queue.Lock()
		defer queue.Unlock()
		deployment, err := c.options.Store.Deployment(c.root, deploymentID)
		if err != nil || deployment.State != domain.Observing || deployment.ObservationDeadline == nil || c.options.Now().Before(*deployment.ObservationDeadline) {
			return
		}
		_ = c.options.Store.Complete(c.root, store.Completion{
			Transition:       store.Transition{DeployID: deploymentID, From: domain.Observing, To: domain.Succeeded, Now: c.options.Now()},
			FailureThreshold: c.options.FailureLimit,
		})
	})
}

func (c *coordinator) buildContext(ctx context.Context, service config.Service, deployment domain.Deployment) (io.Reader, error) {
	if deployment.Trigger == domain.Webhook {
		return archiveVerifiedContext(ctx, service, deployment)
	}
	if c.options.BuildContext != nil {
		return c.options.BuildContext(service)
	}
	return archiveContext(service.ContextDir)
}

func observationDelay(now, deadline time.Time) time.Duration {
	if !deadline.After(now) {
		return 0
	}
	return deadline.Sub(now)
}

func (c *coordinator) fail(ctx context.Context, deployment domain.Deployment, from domain.State, reason string, force bool) error {
	return c.options.Store.Fail(ctx, store.Failure{Transition: store.Transition{DeployID: deployment.ID, From: from, To: domain.Failed, Now: c.options.Now()}, Reason: reason, FailureThreshold: c.options.FailureLimit, ForceOpen: force || deployment.Trigger == domain.AutoRollback})
}

func (c *coordinator) failAdmission(ctx context.Context, deployment domain.Deployment, reason string) error {
	var failures []error
	for attempt := 0; attempt < 3; attempt++ {
		if err := c.fail(ctx, deployment, domain.Pending, reason, false); err == nil {
			return nil
		} else {
			failures = append(failures, err)
		}
		if err := ctx.Err(); err != nil {
			break
		}
	}
	return errors.Join(failures...)
}

func (c *coordinator) awaitActiveTraffic(ctx context.Context, service string, want domain.Identity) error {
	deadlineCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var lastErr error
	for {
		attemptCtx, attemptCancel := context.WithTimeout(deadlineCtx, 2*time.Second)
		traffic, err := c.options.Nginx.ObserveTraffic(attemptCtx, service)
		attemptCancel()
		if err == nil && traffic.Identity == want {
			return nil
		}
		if err != nil {
			lastErr = err
		} else {
			lastErr = fmt.Errorf("nginx traffic identity mismatch: got %+v want %+v", traffic.Identity, want)
		}
		timer := time.NewTimer(100 * time.Millisecond)
		select {
		case <-deadlineCtx.Done():
			timer.Stop()
			return lastErr
		case <-timer.C:
		}
	}
}

func (c *coordinator) probe(ctx context.Context, address string, service config.Service) error {
	path := service.Probe.Path
	if path == "" {
		path = "/healthz"
	}
	singleTimeout, interval, budget, threshold, err := probeTiming(service)
	if err != nil {
		return err
	}
	probeCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	successes := 0
	for {
		if err := probeCtx.Err(); err != nil {
			return fmt.Errorf("probe timeout: %w", err)
		}
		requestCtx, requestCancel := context.WithTimeout(probeCtx, singleTimeout)
		req, requestErr := http.NewRequestWithContext(requestCtx, http.MethodGet, "http://"+address+path, nil)
		if requestErr != nil {
			successes = 0
		} else {
			resp, doErr := c.options.HTTPClient.Do(req)
			if doErr != nil {
				successes = 0
			} else {
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				if resp.StatusCode >= 200 && resp.StatusCode < 300 {
					successes++
					if successes >= threshold {
						requestCancel()
						return nil
					}
				} else {
					successes = 0
				}
			}
		}
		requestCancel()
		timer := time.NewTimer(interval)
		select {
		case <-probeCtx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return fmt.Errorf("probe timeout: %w", probeCtx.Err())
		case <-timer.C:
		}
	}
}

func probeTiming(service config.Service) (singleTimeout, interval, budget time.Duration, threshold int, err error) {
	singleTimeout = 1 * time.Second
	interval = 100 * time.Millisecond
	budget = 30 * time.Second
	if raw := string(service.Probe.SingleTimeout); raw != "" {
		singleTimeout, err = time.ParseDuration(raw)
		if err != nil || singleTimeout <= 0 {
			return 0, 0, 0, 0, fmt.Errorf("invalid probe single timeout %q", raw)
		}
	}
	if raw := string(service.Probe.Interval); raw != "" {
		interval, err = time.ParseDuration(raw)
		if err != nil || interval <= 0 {
			return 0, 0, 0, 0, fmt.Errorf("invalid probe interval %q", raw)
		}
	}
	if raw := string(service.Probe.PrecheckTimeout); raw != "" {
		budget, err = time.ParseDuration(raw)
		if err != nil || budget <= 0 {
			return 0, 0, 0, 0, fmt.Errorf("invalid probe precheck timeout %q", raw)
		}
	}
	threshold = service.Probe.SuccessThreshold
	if threshold <= 0 {
		threshold = 1
	}
	if threshold > int((time.Duration(1<<63-1))/interval) || interval*time.Duration(threshold) >= budget {
		return 0, 0, 0, 0, errors.New("probe interval and success threshold exceed precheck timeout")
	}
	return singleTimeout, interval, budget, threshold, nil
}

func (c *coordinator) HandleEvent(ctx context.Context, event domain.Event) (domain.EventResult, error) {
	queue := c.serviceQueue(event.Identity.Service)
	queue.Lock()
	defer queue.Unlock()
	return c.handleEventLocked(ctx, event)
}

func (c *coordinator) handleEventLocked(ctx context.Context, event domain.Event) (domain.EventResult, error) {
	if event.Source == domain.DockerDie && c.isPlannedStop(event.ContainerID) {
		return domain.EventResult{Disposition: domain.Ignored, Reason: "planned_shutdown"}, nil
	}
	deployment, err := c.options.Store.Deployment(ctx, event.Identity.DeployID)
	if err != nil {
		return domain.EventResult{}, err
	}
	serviceStatus, err := c.options.Store.Status(ctx, event.Identity.Service)
	if err != nil {
		return domain.EventResult{}, err
	}
	stableImageVerified := false
	if serviceStatus.Service.Stable != nil && deployment.State == domain.Observing &&
		(deployment.Trigger == domain.CLI || deployment.Trigger == domain.Webhook) {
		verified, verifyErr := c.options.Docker.InspectImage(ctx, serviceStatus.Service.Stable.Artifact.ImageTag)
		stableImageVerified = verifyErr == nil && verified.ImageSHA256 == serviceStatus.Service.Stable.Artifact.ImageSHA256
	}
	decision, err := c.options.Policy.Evaluate(rollback.Input{Deployment: deployment, Service: serviceStatus.Service, Event: event, Now: c.options.Now(), Cooldown: c.options.Cooldown, FailureThreshold: c.options.FailureLimit, StableImageVerified: stableImageVerified})
	if err != nil {
		return domain.EventResult{}, err
	}
	if decision.Disposition != domain.Accepted || !decision.CountFailure {
		if decision.Disposition == domain.Accepted &&
			(deployment.State == domain.Succeeded || deployment.State == domain.Failed) {
			phase := "post_observation"
			dedupKey := rollback.PostObservationKey(rollback.Input{Deployment: deployment, Event: event})
			if deployment.State == domain.Failed && deployment.ErrorReason == "drain_timeout_in_flight" {
				phase = "unobserved_active"
				dedupKey = rollback.UnobservedActiveKey(rollback.Input{Deployment: deployment, Event: event})
			}
			existingID := c.incidentFor(event, dedupKey, decision.Reason).ID
			if _, lookupErr := c.options.Store.Incident(ctx, existingID); lookupErr == nil {
				return domain.EventResult{Disposition: domain.Duplicate, Reason: decision.Reason, IncidentID: existingID}, nil
			}
			incident, evidenceErr := c.persistIncident(ctx, deployment, event, decision, phase)
			if evidenceErr != nil {
				return domain.EventResult{}, evidenceErr
			}
			disposition, recordErr := c.options.Store.RecordIncident(ctx, incident)
			return domain.EventResult{Disposition: disposition, Reason: decision.Reason, IncidentID: incident.ID}, recordErr
		}
		return domain.EventResult{Disposition: decision.Disposition, Reason: decision.Reason}, nil
	}
	existingObsID := c.incidentFor(event, decision.DedupKey, decision.Reason).ID
	if _, lookupErr := c.options.Store.Incident(ctx, existingObsID); lookupErr == nil {
		return domain.EventResult{Disposition: domain.Duplicate, Reason: decision.Reason, IncidentID: existingObsID}, nil
	}
	evidence, err := c.persistIncident(ctx, deployment, event, decision, "observation")
	if err != nil {
		return domain.EventResult{}, err
	}
	var rollbackDeployment *domain.Deployment
	if decision.CreateRollback && serviceStatus.Service.Stable != nil && stableImageVerified {
		rbID := deploymentID(deployment.Service, serviceStatus.Service.Stable.Artifact.Version, domain.AutoRollback, c.options.Now())
		of := deployment.ID
		rb := domain.Deployment{ID: rbID, Service: deployment.Service, Trigger: domain.AutoRollback, Artifact: serviceStatus.Service.Stable.Artifact, TargetSlot: oppositeSlot(deployment.TargetSlot), RollbackOf: &of}
		rollbackDeployment = &rb
	}
	result, err := c.options.Store.CommitFault(ctx, store.FaultCommit{Transition: store.Transition{DeployID: deployment.ID, From: domain.Observing, To: domain.Failed, Now: c.options.Now()}, Incident: evidence, ExpectedStable: serviceStatus.Service.Stable, StableImageVerified: stableImageVerified, Cooldown: c.options.Cooldown, FailureThreshold: c.options.FailureLimit, Rollback: rollbackDeployment, InstanceID: c.options.InstanceID, PID: c.options.PID, LockExpiresAt: c.options.Now().Add(c.options.LockTTL)})
	if err != nil {
		return domain.EventResult{}, err
	}
	if result.Rollback != nil {
		rb := *result.Rollback
		c.startBackground(func() {
			q := c.serviceQueue(rb.Service)
			q.Lock()
			defer q.Unlock()
			_ = c.execute(c.root, rb)
		})
	}
	return domain.EventResult{Disposition: result.Disposition, Reason: decision.Reason, IncidentID: evidence.ID}, nil
}

func (c *coordinator) persistIncident(ctx context.Context, deployment domain.Deployment, event domain.Event, decision rollback.Decision, phase string) (domain.Incident, error) {
	identity := domain.Identity{Service: deployment.Service, DeployID: deployment.ID, Version: deployment.Artifact.Version, Slot: deployment.TargetSlot}
	sampleInterval := c.sampleInterval()
	frozen := observability.Frozen{
		Identity:          identity,
		SampleInterval:    sampleInterval,
		EventReceivedAt:   event.ReceivedAt,
		UnavailableReason: "sampler_unavailable",
	}
	inspectReading := observability.Reading[json.RawMessage]{Status: "unavailable", UnavailableReason: "container_unavailable"}
	logReading := observability.Reading[[]string]{Status: "unavailable", UnavailableReason: "container_unavailable"}
	var inspected docker.Container
	inspectAvailable := false
	if deployment.ContainerID != nil {
		if sampled, sampleErr := c.options.Sampler.Freeze(ctx, *deployment.ContainerID); sampleErr == nil {
			frozen = sampled
			if frozen.Identity == (domain.Identity{}) {
				frozen.Identity = identity
			}
			if frozen.SampleInterval <= 0 {
				frozen.SampleInterval = sampleInterval
			}
		} else {
			frozen.UnavailableReason = sampleErr.Error()
		}
		if value, inspectErr := c.options.Docker.Inspect(ctx, *deployment.ContainerID); inspectErr == nil {
			inspected = value
			inspectAvailable = true
			raw, marshalErr := json.Marshal(map[string]any{"container_id": value.ID, "oom_killed": value.OOMKilled, "exit_code": value.ExitCode})
			if marshalErr != nil {
				inspectReading.UnavailableReason = marshalErr.Error()
			} else {
				inspectReading = observability.Reading[json.RawMessage]{Status: "available", Value: pointer(json.RawMessage(raw))}
			}
		} else {
			inspectReading.UnavailableReason = "docker_inspect_unavailable"
		}
		if logs, logsErr := c.options.Docker.Logs(ctx, *deployment.ContainerID, 200); logsErr == nil {
			data, readErr := io.ReadAll(logs)
			_ = logs.Close()
			if readErr != nil {
				logReading.UnavailableReason = readErr.Error()
			} else {
				lines := demuxDockerLogLines(data)
				logReading = observability.Reading[[]string]{Status: "available", Value: &lines}
			}
		} else {
			logReading.UnavailableReason = "docker_logs_unavailable"
		}
	}
	event.Source = classifyEventSource(event.Source, inspectAvailable, inspected.OOMKilled)
	if event.Source == domain.DockerOOM && !inspectAvailable {
		return domain.Incident{}, fmt.Errorf("%w: docker OOM classification requires Inspect.OOMKilled", domain.ErrEvidenceUnavailable)
	}
	dedupKey := decision.DedupKey
	switch phase {
	case "unobserved_active":
		dedupKey = rollback.UnobservedActiveKey(rollback.Input{Deployment: deployment, Event: event})
	case "post_observation":
		dedupKey = rollback.PostObservationKey(rollback.Input{Deployment: deployment, Event: event})
	}
	incident := c.incidentFor(event, dedupKey, decision.Reason)
	traffic := observability.Traffic{Observed: event.Source == domain.Alertmanager, P99Seconds: nil}
	evidence, err := c.options.Reports.Persist(ctx, observability.Evidence{
		Incident:      incident,
		Event:         event,
		Phase:         phase,
		Traffic:       traffic,
		Frozen:        frozen,
		Inspect:       inspectReading,
		Logs:          logReading,
		CurrentCgroup: currentCgroupReading(frozen),
	})
	if err != nil {
		return domain.Incident{}, err
	}
	return evidence, nil
}

func currentCgroupReading(frozen observability.Frozen) observability.Reading[json.RawMessage] {
	if len(frozen.Frames) == 0 {
		return observability.Reading[json.RawMessage]{Status: "unavailable", UnavailableReason: "cgroup_sample_unavailable"}
	}
	frame := frozen.Frames[len(frozen.Frames)-1]
	if frame.MemoryEvents.Status != "available" || frame.MemoryEvents.Value == nil ||
		frame.MemoryEventsLocal.Status != "available" || frame.MemoryEventsLocal.Value == nil {
		return observability.Reading[json.RawMessage]{Status: "unavailable", UnavailableReason: "cgroup_sample_unavailable"}
	}
	raw, err := json.Marshal(map[string]map[string]uint64{
		"memory_events":       *frame.MemoryEvents.Value,
		"memory_events_local": *frame.MemoryEventsLocal.Value,
	})
	if err != nil {
		return observability.Reading[json.RawMessage]{Status: "unavailable", UnavailableReason: err.Error()}
	}
	return observability.Reading[json.RawMessage]{Status: "available", Value: pointer(json.RawMessage(raw))}
}

func classifyEventSource(source domain.Source, inspectAvailable, oomKilled bool) domain.Source {
	switch source {
	case domain.DockerOOM:
		if inspectAvailable && !oomKilled {
			return domain.DockerDie
		}
	case domain.DockerDie:
		if inspectAvailable && oomKilled {
			return domain.DockerOOM
		}
	}
	return source
}

func (c *coordinator) sampleInterval() time.Duration {
	if raw := string(c.options.Config.Sampling.Interval); raw != "" {
		if interval, err := time.ParseDuration(raw); err == nil && interval > 0 {
			return interval
		}
	}
	return time.Second
}

func (c *coordinator) ReconcileOnStartup(ctx context.Context, instanceID string) error {
	unfinished, err := c.options.Store.Unfinished(ctx)
	if err != nil {
		return err
	}
	if instanceID == "" {
		instanceID = c.options.InstanceID
	}
	for _, deployment := range unfinished {
		queue := c.serviceQueue(deployment.Service)
		queue.Lock()
		err = c.reconcileDeployment(ctx, deployment, instanceID)
		queue.Unlock()
		if err != nil {
			return err
		}
	}
	return nil
}

func (c *coordinator) incidentFor(event domain.Event, dedupKey, reason string) domain.Incident {
	sum := sha256.Sum256([]byte(dedupKey))
	id := "r_" + hex.EncodeToString(sum[:])[:32]
	return domain.Incident{ID: id, Identity: event.Identity, Source: event.Source, DedupKey: dedupKey, Summary: reason, ReportBasePath: "reports/" + id, CreatedAt: c.options.Now()}
}

func (c *coordinator) serviceConfig(service string) (config.Service, error) {
	for _, candidate := range c.options.Config.Services {
		if candidate.Name == service {
			return candidate, nil
		}
	}
	return config.Service{}, fmt.Errorf("%w: service %q is not configured", domain.ErrNotFound, service)
}

func archiveContext(root string) (io.Reader, error) {
	var buffer bytes.Buffer
	writer := tar.NewWriter(&buffer)
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		header, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		header.Name = filepath.ToSlash(rel)
		if err := writer.WriteHeader(header); err != nil {
			return err
		}
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		defer file.Close()
		_, err = io.Copy(writer, file)
		return err
	})
	if closeErr := writer.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return nil, err
	}
	return bytes.NewReader(buffer.Bytes()), nil
}

func deploymentID(service, version string, trigger domain.Trigger, now time.Time) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%s|%d", service, version, trigger, now.UnixNano())))
	return "d_" + hex.EncodeToString(sum[:])[:32]
}
func imageTag(service config.Service, deployment domain.Deployment) string {
	prefix := service.ImagePrefix
	if prefix == "" {
		prefix = "deploypulse/" + service.Name
	}
	return prefix + ":" + deployment.Artifact.Version
}
func pointer[T any](v T) *T { return &v }

func containerEnvironment(deployment domain.Deployment, faultMode string) map[string]string {
	if faultMode == "" {
		faultMode = deployment.FaultMode
	}
	if faultMode == "" {
		faultMode = "none"
	}
	return map[string]string{
		"DEPLOYPULSE_SERVICE": deployment.Service,
		"DEPLOYPULSE_VERSION": deployment.Artifact.Version,
		"DEPLOYPULSE_SLOT":    string(deployment.TargetSlot),
		"FAULT_MODE":          faultMode,
	}
}

func valueOrEmpty(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}

func oppositeSlot(slot domain.Slot) domain.Slot {
	if slot == domain.Blue {
		return domain.Green
	}
	return domain.Blue
}

func containerAddress(raw string, port int) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || port <= 0 {
		return trimmed
	}
	if _, _, err := net.SplitHostPort(trimmed); err == nil {
		return trimmed
	}
	return net.JoinHostPort(trimmed, strconv.Itoa(port))
}

func demuxDockerLogLines(raw []byte) []string {
	decoded := decodeDockerMultiplexed(raw)
	text := strings.TrimSuffix(string(decoded), "\n")
	if text == "" {
		return []string{}
	}
	lines := strings.Split(text, "\n")
	if len(lines) > 200 {
		lines = lines[len(lines)-200:]
	}
	return lines
}

func decodeDockerMultiplexed(raw []byte) []byte {
	if len(raw) < 8 {
		return raw
	}
	var out bytes.Buffer
	offset := 0
	frames := 0
	for offset < len(raw) {
		if len(raw)-offset < 8 {
			return raw
		}
		stream := raw[offset]
		if (stream != 1 && stream != 2) || raw[offset+1] != 0 || raw[offset+2] != 0 || raw[offset+3] != 0 {
			return raw
		}
		size := int(binary.BigEndian.Uint32(raw[offset+4 : offset+8]))
		offset += 8
		if size < 0 || offset+size > len(raw) {
			return raw
		}
		out.Write(raw[offset : offset+size])
		offset += size
		frames++
	}
	if frames == 0 {
		return raw
	}
	return out.Bytes()
}
