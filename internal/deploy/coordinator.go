package deploy

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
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
	Store        store.Repository
	Docker       docker.Engine
	Nginx        nginx.Controller
	Sampler      observability.Sampler
	Targets      observability.Targets
	Reports      observability.Reports
	Policy       rollback.Policy
	Config       config.Config
	InstanceID   string
	PID          int
	RootContext  context.Context
	HTTPClient   *http.Client
	Now          func() time.Time
	LockTTL      time.Duration
	Observe      time.Duration
	Cooldown     time.Duration
	FailureLimit int64
	BuildContext func(config.Service) (io.Reader, error)
	NetworkID    string
}

type coordinator struct {
	options Options
	root    context.Context
	mu      sync.Mutex
	queues  map[string]*sync.Mutex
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
	if options.HTTPClient == nil {
		options.HTTPClient = &http.Client{Timeout: 5 * time.Second}
	}
	return &coordinator{options: options, root: options.RootContext, queues: make(map[string]*sync.Mutex)}, nil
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
	status, err := c.options.Store.Status(ctx, intent.Service)
	if err != nil {
		return domain.Deployment{}, "", err
	}
	target := domain.Blue
	if status.Service.ActiveSlot != nil && *status.Service.ActiveSlot == domain.Blue {
		target = domain.Green
	}
	id := deploymentID(intent.Service, intent.Version, intent.Trigger, c.options.Now())
	admitted, disposition, err := c.options.Store.Admit(ctx, store.Admission{
		Deployment: domain.Deployment{ID: id, Service: intent.Service, Trigger: intent.Trigger, Artifact: domain.Artifact{Version: intent.Version}, TargetSlot: target},
		InstanceID: c.options.InstanceID, PID: c.options.PID, Now: c.options.Now(), LockExpiresAt: c.options.Now().Add(c.options.LockTTL), WebhookWindow: 5 * time.Minute,
	})
	if err != nil || disposition != domain.Accepted {
		return admitted, disposition, err
	}
	go func() {
		queue := c.serviceQueue(admitted.Service)
		queue.Lock()
		defer queue.Unlock()
		_ = c.execute(c.root, admitted)
	}()
	return admitted, disposition, nil
}

func (c *coordinator) ManualRollback(ctx context.Context, service string) (domain.Deployment, error) {
	status, err := c.options.Store.Status(ctx, service)
	if err != nil {
		return domain.Deployment{}, err
	}
	if status.Current == nil {
		return domain.Deployment{}, domain.ErrNoRollbackTarget
	}
	previous, err := c.options.Store.PreviousStable(ctx, service, status.Current.ID)
	if err != nil {
		return domain.Deployment{}, err
	}
	verified, err := c.options.Docker.InspectImage(ctx, previous.Artifact.ImageTag)
	if err != nil || verified.ImageSHA256 != previous.Artifact.ImageSHA256 {
		return domain.Deployment{}, fmt.Errorf("%w: stable image digest mismatch", domain.ErrConflict)
	}
	target := domain.Blue
	if status.Service.ActiveSlot != nil && *status.Service.ActiveSlot == domain.Blue {
		target = domain.Green
	}
	id := deploymentID(service, previous.Artifact.Version, domain.ManualRollback, c.options.Now())
	rollbackOf := status.Current.ID
	admitted, _, err := c.options.Store.Admit(ctx, store.Admission{Deployment: domain.Deployment{ID: id, Service: service, Trigger: domain.ManualRollback, Artifact: previous.Artifact, TargetSlot: target, RollbackOf: &rollbackOf}, InstanceID: c.options.InstanceID, PID: c.options.PID, Now: c.options.Now(), LockExpiresAt: c.options.Now().Add(c.options.LockTTL)})
	if err != nil {
		return domain.Deployment{}, err
	}
	go func() { q := c.serviceQueue(service); q.Lock(); defer q.Unlock(); _ = c.execute(c.root, admitted) }()
	return admitted, nil
}

func (c *coordinator) Unlock(ctx context.Context, service string) (domain.Service, error) {
	return c.options.Store.Unlock(ctx, service, c.options.Now())
}

func (c *coordinator) Status(ctx context.Context, service string) (domain.ServiceStatus, error) {
	return c.options.Store.Status(ctx, service)
}
func (c *coordinator) History(ctx context.Context, query domain.HistoryQuery) (domain.HistoryPage, error) {
	return c.options.Store.History(ctx, query)
}
func (c *coordinator) Incident(ctx context.Context, id string) (domain.Incident, error) {
	return c.options.Store.Incident(ctx, id)
}

func (c *coordinator) execute(ctx context.Context, deployment domain.Deployment) error {
	now := c.options.Now()
	if err := c.options.Store.Advance(ctx, store.Transition{DeployID: deployment.ID, From: domain.Pending, To: domain.Building, Now: now}); err != nil {
		return err
	}
	service, err := c.serviceConfig(deployment.Service)
	if err != nil {
		return c.fail(ctx, deployment, domain.Pending, "service_config", false)
	}
	artifact := deployment.Artifact
	if deployment.Trigger == domain.AutoRollback || deployment.Trigger == domain.ManualRollback {
		artifact, err = c.options.Docker.InspectImage(ctx, artifact.ImageTag)
	} else {
		var reader io.Reader
		if c.options.BuildContext != nil {
			reader, err = c.options.BuildContext(service)
		} else {
			reader, err = archiveContext(service.ContextDir)
		}
		if err == nil {
			artifact, err = c.options.Docker.Build(ctx, docker.BuildSpec{Context: reader, Dockerfile: service.Dockerfile, Tag: imageTag(service, deployment), Labels: map[string]string{"deploypulse.service": deployment.Service, "deploypulse.deploy_id": deployment.ID, "deploypulse.version": deployment.Artifact.Version, "deploypulse.slot": string(deployment.TargetSlot)}})
		}
	}
	if err != nil {
		return c.fail(ctx, deployment, domain.Building, "build_failed", false)
	}
	identity := domain.Identity{Service: deployment.Service, DeployID: deployment.ID, Version: deployment.Artifact.Version, Slot: deployment.TargetSlot}
	container, err := c.options.Docker.Create(ctx, docker.ContainerSpec{Identity: identity, ImageSHA256: artifact.ImageSHA256, NetworkID: c.options.NetworkID, MemoryBytes: service.MemoryBytes, MemorySwapBytes: service.MemorySwapBytes, Port: service.ContainerPort, Environment: map[string]string{"DEPLOYPULSE_SERVICE": deployment.Service, "DEPLOYPULSE_VERSION": deployment.Artifact.Version, "DEPLOYPULSE_SLOT": string(deployment.TargetSlot)}})
	if err != nil {
		return c.fail(ctx, deployment, domain.Building, "container_create_failed", false)
	}
	if err := c.options.Store.Ready(ctx, store.BuildResult{Transition: store.Transition{DeployID: deployment.ID, From: domain.Building, To: domain.Prechecking, Now: c.options.Now()}, Artifact: artifact, ContainerID: container.ID}); err != nil {
		_ = c.options.Docker.Remove(ctx, container.ID, deployment.ID)
		return err
	}
	if err := c.options.Docker.Start(ctx, container.ID); err != nil {
		return c.fail(ctx, deployment, domain.Prechecking, "start_failed", false)
	}
	if err := c.options.Sampler.Start(ctx, identity, container.ID); err != nil {
		return c.fail(ctx, deployment, domain.Prechecking, "sampler_start_failed", false)
	}
	inspected, err := c.options.Docker.Inspect(ctx, container.ID)
	if err != nil {
		return c.fail(ctx, deployment, domain.Prechecking, "inspect_failed", false)
	}
	if err := c.options.Targets.Register(ctx, identity, inspected.Address); err != nil {
		return c.fail(ctx, deployment, domain.Prechecking, "target_register_failed", false)
	}
	if err := c.probe(ctx, inspected.Address, service); err != nil {
		_ = c.options.Targets.Remove(ctx, identity)
		_ = c.options.Sampler.Stop(ctx, container.ID)
		_ = c.options.Docker.SignalTERM(ctx, container.ID)
		_, _ = c.options.Docker.WaitExited(ctx, container.ID)
		_ = c.options.Docker.Remove(ctx, container.ID, deployment.ID)
		return c.fail(ctx, deployment, domain.Prechecking, "probe_failed", false)
	}
	if err := c.options.Store.Advance(ctx, store.Transition{DeployID: deployment.ID, From: domain.Prechecking, To: domain.Switching, Now: c.options.Now()}); err != nil {
		return err
	}
	change, err := c.options.Nginx.BeginChange(ctx, deployment.Service)
	if err != nil {
		return c.fail(ctx, deployment, domain.Switching, "nginx_begin_failed", false)
	}
	candidate, err := change.Prepare(ctx, nginx.Upstream{Identity: identity, ContainerID: container.ID, Address: inspected.Address})
	if err == nil {
		err = change.Validate(ctx, candidate)
	}
	if err == nil {
		err = change.Activate(ctx, candidate)
	}
	if err == nil {
		_, err = c.options.Nginx.ObserveTraffic(ctx, deployment.Service)
	}
	_ = change.Close()
	if err != nil {
		return c.fail(ctx, deployment, domain.Switching, "nginx_switch_failed", false)
	}
	old, _ := c.options.Nginx.ReadActive(ctx, deployment.Service)
	if old.ContainerID != "" && old.ContainerID != container.ID {
		drain, drainErr := c.options.Nginx.Drain(ctx, old)
		if drainErr != nil {
			return c.fail(ctx, deployment, domain.Switching, "drain_failed", false)
		}
		if !drain.Completed {
			switched := c.options.Now()
			return c.options.Store.Fail(ctx, store.Failure{Transition: store.Transition{DeployID: deployment.ID, From: domain.Switching, To: domain.Failed, Now: switched}, Reason: "drain_timeout_in_flight", ActiveSlot: &deployment.TargetSlot, SwitchedAt: &switched, FailureThreshold: c.options.FailureLimit})
		}
	}
	switched := c.options.Now()
	return c.options.Store.EnterObservation(ctx, store.Switched{Transition: store.Transition{DeployID: deployment.ID, From: domain.Switching, To: domain.Observing, Now: switched}, ContainerID: container.ID, SwitchedAt: switched, ObservationDeadline: switched.Add(c.options.Observe)}, c.options.InstanceID, c.options.PID)
}

func (c *coordinator) fail(ctx context.Context, deployment domain.Deployment, from domain.State, reason string, force bool) error {
	return c.options.Store.Fail(ctx, store.Failure{Transition: store.Transition{DeployID: deployment.ID, From: from, To: domain.Failed, Now: c.options.Now()}, Reason: reason, FailureThreshold: c.options.FailureLimit, ForceOpen: force})
}

func (c *coordinator) probe(ctx context.Context, address string, service config.Service) error {
	path := service.Probe.Path
	if path == "" {
		path = "/healthz"
	}
	interval := 100 * time.Millisecond
	threshold := service.Probe.SuccessThreshold
	if threshold <= 0 {
		threshold = 1
	}
	deadline := time.Now().Add(30 * time.Second)
	successes := 0
	for time.Now().Before(deadline) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+address+path, nil)
		if err == nil {
			resp, requestErr := c.options.HTTPClient.Do(req)
			if requestErr == nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if resp.StatusCode >= 200 && resp.StatusCode < 300 {
					successes++
					if successes >= threshold {
						return nil
					}
				} else {
					successes = 0
				}
			}
		}
		time.Sleep(interval)
	}
	return errors.New("probe timeout")
}

func (c *coordinator) HandleEvent(ctx context.Context, event domain.Event) (domain.EventResult, error) {
	queue := c.serviceQueue(event.Identity.Service)
	queue.Lock()
	defer queue.Unlock()
	deployment, err := c.options.Store.Deployment(ctx, event.Identity.DeployID)
	if err != nil {
		return domain.EventResult{}, err
	}
	serviceStatus, err := c.options.Store.Status(ctx, event.Identity.Service)
	if err != nil {
		return domain.EventResult{}, err
	}
	decision, err := c.options.Policy.Evaluate(rollback.Input{Deployment: deployment, Service: serviceStatus.Service, Event: event, Now: c.options.Now(), Cooldown: c.options.Cooldown, FailureThreshold: c.options.FailureLimit, StableImageVerified: serviceStatus.Service.Stable != nil})
	if err != nil {
		return domain.EventResult{}, err
	}
	if decision.Disposition != domain.Accepted || !decision.CountFailure {
		return domain.EventResult{Disposition: decision.Disposition, Reason: decision.Reason}, nil
	}
	if deployment.State == domain.Succeeded || deployment.State == domain.Failed {
		incident := c.incidentFor(event, decision.DedupKey, decision.Reason)
		disposition, err := c.options.Store.RecordIncident(ctx, incident)
		return domain.EventResult{Disposition: disposition, Reason: decision.Reason, IncidentID: incident.ID}, err
	}
	if deployment.ContainerID == nil {
		return domain.EventResult{}, fmt.Errorf("%w: deployment has no container", domain.ErrEvidenceUnavailable)
	}
	frozen, err := c.options.Sampler.Freeze(ctx, *deployment.ContainerID)
	if err != nil {
		return domain.EventResult{}, err
	}
	inspected, inspectErr := c.options.Docker.Inspect(ctx, *deployment.ContainerID)
	if inspectErr != nil {
		return domain.EventResult{}, inspectErr
	}
	logs, logsErr := c.options.Docker.Logs(ctx, *deployment.ContainerID, 200)
	if logsErr != nil {
		return domain.EventResult{}, logsErr
	}
	defer logs.Close()
	incident := c.incidentFor(event, decision.DedupKey, decision.Reason)
	inspectJSON, _ := json.Marshal(map[string]any{"container_id": inspected.ID, "oom_killed": inspected.OOMKilled, "exit_code": inspected.ExitCode})
	logBytes, _ := io.ReadAll(logs)
	lines := strings.Split(strings.TrimSuffix(string(logBytes), "\n"), "\n")
	if len(lines) == 1 && lines[0] == "" {
		lines = []string{}
	}
	evidence, err := c.options.Reports.Persist(ctx, observability.Evidence{Incident: incident, Event: event, Phase: "observation", Frozen: frozen, Inspect: observability.Reading[json.RawMessage]{Status: "available", Value: pointer(json.RawMessage(inspectJSON))}, Logs: observability.Reading[[]string]{Status: "available", Value: &lines}, CurrentCgroup: observability.Reading[json.RawMessage]{Status: "unavailable", UnavailableReason: "cgroup_read_not_wired"}})
	if err != nil {
		return domain.EventResult{}, err
	}
	var rollbackDeployment *domain.Deployment
	if decision.CreateRollback && serviceStatus.Service.Stable != nil {
		rbID := deploymentID(deployment.Service, serviceStatus.Service.Stable.Artifact.Version, domain.AutoRollback, c.options.Now())
		of := deployment.ID
		rb := domain.Deployment{ID: rbID, Service: deployment.Service, Trigger: domain.AutoRollback, Artifact: serviceStatus.Service.Stable.Artifact, TargetSlot: deployment.TargetSlot, RollbackOf: &of}
		rollbackDeployment = &rb
	}
	result, err := c.options.Store.CommitFault(ctx, store.FaultCommit{Transition: store.Transition{DeployID: deployment.ID, From: domain.Observing, To: domain.Failed, Now: c.options.Now()}, Incident: evidence, ExpectedStable: serviceStatus.Service.Stable, StableImageVerified: serviceStatus.Service.Stable != nil, Cooldown: c.options.Cooldown, FailureThreshold: c.options.FailureLimit, Rollback: rollbackDeployment, InstanceID: c.options.InstanceID, PID: c.options.PID, LockExpiresAt: c.options.Now().Add(c.options.LockTTL)})
	if err != nil {
		return domain.EventResult{}, err
	}
	if result.Rollback != nil {
		go func(rb domain.Deployment) {
			q := c.serviceQueue(rb.Service)
			q.Lock()
			defer q.Unlock()
			_ = c.execute(c.root, rb)
		}(*result.Rollback)
	}
	return domain.EventResult{Disposition: result.Disposition, Reason: decision.Reason, IncidentID: evidence.ID}, nil
}

func (c *coordinator) ReconcileOnStartup(ctx context.Context, instanceID string) error {
	unfinished, err := c.options.Store.Unfinished(ctx)
	if err != nil {
		return err
	}
	for _, deployment := range unfinished {
		queue := c.serviceQueue(deployment.Service)
		queue.Lock()
		switch deployment.State {
		case domain.Pending:
			err = c.options.Store.Fail(ctx, store.Failure{Transition: store.Transition{DeployID: deployment.ID, From: domain.Pending, To: domain.Failed, Now: c.options.Now()}, Reason: "interrupted_by_restart", FailureThreshold: c.options.FailureLimit, ForceOpen: deployment.Trigger == domain.AutoRollback})
		case domain.Building:
			err = c.options.Store.Fail(ctx, store.Failure{Transition: store.Transition{DeployID: deployment.ID, From: domain.Building, To: domain.Failed, Now: c.options.Now()}, Reason: "interrupted_by_restart", FailureThreshold: c.options.FailureLimit, ForceOpen: deployment.Trigger == domain.AutoRollback})
		case domain.Prechecking:
			err = c.options.Store.Fail(ctx, store.Failure{Transition: store.Transition{DeployID: deployment.ID, From: domain.Prechecking, To: domain.Failed, Now: c.options.Now()}, Reason: "interrupted_by_restart", FailureThreshold: c.options.FailureLimit, ForceOpen: deployment.Trigger == domain.AutoRollback})
		case domain.Switching:
			traffic, trafficErr := c.options.Nginx.ObserveTraffic(ctx, deployment.Service)
			if trafficErr == nil && traffic.Identity.DeployID == deployment.ID {
				now := c.options.Now()
				err = c.options.Store.EnterObservation(ctx, store.Switched{Transition: store.Transition{DeployID: deployment.ID, From: domain.Switching, To: domain.Observing, Now: now}, ContainerID: valueOrEmpty(deployment.ContainerID), SwitchedAt: now, ObservationDeadline: now.Add(c.options.Observe)}, instanceID, c.options.PID)
			} else {
				err = c.options.Store.Fail(ctx, store.Failure{Transition: store.Transition{DeployID: deployment.ID, From: domain.Switching, To: domain.Failed, Now: c.options.Now()}, Reason: "interrupted_before_reload", ActiveSlot: &deployment.TargetSlot, FailureThreshold: c.options.FailureLimit, ForceOpen: deployment.Trigger == domain.AutoRollback})
			}
		case domain.Observing:
			if deployment.ObservationDeadline != nil && !c.options.Now().Before(*deployment.ObservationDeadline) {
				err = c.options.Store.Complete(ctx, store.Completion{Transition: store.Transition{DeployID: deployment.ID, From: domain.Observing, To: domain.Succeeded, Now: c.options.Now()}, FailureThreshold: c.options.FailureLimit})
			} else {
				err = c.options.Store.RebindLock(ctx, domain.Lock{Service: deployment.Service, DeployID: deployment.ID, HolderInstanceID: instanceID, HolderPID: c.options.PID, AcquiredAt: c.options.Now(), ExpiresAt: c.options.Now().Add(c.options.LockTTL)})
			}
		}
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
func valueOrEmpty(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}
