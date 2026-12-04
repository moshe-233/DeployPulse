package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/moshe-233/DeployPulse/internal/api"
	"github.com/moshe-233/DeployPulse/internal/config"
	"github.com/moshe-233/DeployPulse/internal/deploy"
	"github.com/moshe-233/DeployPulse/internal/docker"
	"github.com/moshe-233/DeployPulse/internal/domain"
	"github.com/moshe-233/DeployPulse/internal/nginx"
	"github.com/moshe-233/DeployPulse/internal/observability"
	"github.com/moshe-233/DeployPulse/internal/rollback"
	"github.com/moshe-233/DeployPulse/internal/store"
)

var errAlreadyRunning = errors.New("deploypulsed: another instance is already running")

type processLock struct {
	file *os.File
}

type daemonOptions struct {
	ConfigPath string
	Env        map[string]string
	LockPath   string
}

type containerSource struct {
	engine docker.Engine
}

type coordinatorPorts interface {
	deploy.Coordinator
	deploy.Queries
}

func main() {
	var options daemonOptions
	flag.StringVar(&options.ConfigPath, "config", "/etc/deploypulse/config.yaml", "")
	flag.Parse()
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	slog.SetDefault(logger)
	if err := runDaemon(context.Background(), options); err != nil {
		logger.Error("daemon_exit", "error", err)
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func runDaemon(parent context.Context, options daemonOptions) error {
	if parent == nil {
		return errors.New("deploypulsed: parent context is nil")
	}
	env := options.Env
	if env == nil {
		env = environmentMap()
	}
	cfg, err := loadConfig(parent, options.ConfigPath, env)
	if err != nil {
		return err
	}
	if options.LockPath == "" {
		options.LockPath = filepath.Join(filepath.Dir(cfg.Storage.Path), "deploypulsed.lock")
	}
	lock, err := acquireProcessLock(options.LockPath)
	if err != nil {
		return err
	}
	defer lock.Close()

	instanceID, err := newInstanceID()
	if err != nil {
		return err
	}
	root, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	defer stop()

	runtime, err := newRuntime(root, cfg, instanceID, env)
	if err != nil {
		return err
	}
	defer runtime.close()
	if err := runtime.store.RegisterServices(root, configuredServiceNames(cfg), time.Now().UTC()); err != nil {
		return err
	}
	if err := runtime.coordinator.ReconcileOnStartup(root, instanceID); err != nil {
		return fmt.Errorf("startup reconciliation: %w", err)
	}
	runtime.ready.Store(true)
	slog.Info("daemon_ready", "instance_id", instanceID, "management_listen", cfg.Management.Listen, "webhooks_listen", cfg.Webhooks.Listen)

	management := &http.Server{Addr: cfg.Management.Listen, Handler: runtime.http.ManagementHandler()}
	webhooks := &http.Server{Addr: cfg.Webhooks.Listen, Handler: runtime.http.WebhookHandler()}
	serverErrors := make(chan error, 3)
	background := &backgroundGroup{}
	background.Go(func() { serveHTTP(management, serverErrors) })
	background.Go(func() { serveHTTP(webhooks, serverErrors) })
	background.Go(func() {
		if err := runEventLoop(root, runtime.engine, runtime.coordinator, 2*time.Second); err != nil && !errors.Is(err, context.Canceled) {
			serverErrors <- err
		}
	})

	var runErr error
	select {
	case <-root.Done():
		slog.Info("daemon_shutdown_signal", "instance_id", instanceID)
	case err := <-serverErrors:
		slog.Error("daemon_server_error", "instance_id", instanceID, "error", err)
		stop()
		runErr = err
	}
	shutdownContext, cancel := context.WithTimeout(context.Background(), durationOr(cfg.Timing.AppShutdownTimeout, 10*time.Second))
	defer cancel()
	shutdownErrors := []error{management.Shutdown(shutdownContext), webhooks.Shutdown(shutdownContext)}
	stop()
	background.Wait()
	runtime.waitForWork()
	for _, shutdownErr := range shutdownErrors {
		if shutdownErr != nil && !errors.Is(shutdownErr, http.ErrServerClosed) {
			runErr = errors.Join(runErr, shutdownErr)
		}
	}
	slog.Info("daemon_stopped", "instance_id", instanceID, "error", runErr)
	return runErr
}

type daemonRuntime struct {
	engine      *docker.Adapter
	store       *store.DB
	coordinator coordinatorPorts
	http        *api.Server
	ready       atomic.Bool
	waitForWork func()
}

func newRuntime(ctx context.Context, cfg config.Config, instanceID string, env map[string]string) (*daemonRuntime, error) {
	engine, err := docker.New(ctx, cfg.Docker.Host)
	if err != nil {
		return nil, err
	}
	closeEngine := true
	defer func() {
		if closeEngine {
			_ = engine.Close()
		}
	}()
	database, err := store.Open(ctx, store.OpenOptions{
		Path: cfg.Storage.Path, BusyTimeout: time.Duration(cfg.Storage.BusyTimeoutMS) * time.Millisecond,
		MaxReadConnections: cfg.Storage.MaxReadConnections,
	})
	if err != nil {
		return nil, err
	}
	closeStore := true
	defer func() {
		if closeStore {
			_ = database.Close()
		}
	}()
	nginxController, err := nginx.New(engine, nginx.Options{
		HostConfigDir: cfg.Nginx.HostConfigDir, ContainerConfigDir: cfg.Nginx.ContainerConfigDir,
		NginxContainer: cfg.Nginx.Container, TrafficURL: cfg.Nginx.TrafficURL,
		StopTimeout:  durationOr(cfg.Timing.DockerStopTimeout, 20*time.Second),
		DrainTimeout: durationOr(cfg.Timing.DrainTimeout, 15*time.Second),
	})
	if err != nil {
		return nil, err
	}
	sampler, err := observability.NewSampler(containerSource{engine: engine}, observability.SamplerOptions{
		Interval: durationOr(cfg.Sampling.Interval, time.Second), Capacity: cfg.Sampling.Capacity,
		MaxBytes: cfg.Sampling.MaxBytes,
	})
	if err != nil {
		return nil, err
	}
	coordinatorValue, err := deploy.NewCoordinator(deploy.Options{
		Store: database, Docker: engine, Nginx: nginxController, Sampler: sampler,
		Targets: observability.NewTargetWriter(cfg.Nginx.TargetsDir),
		Reports: observability.NewReporter(filepath.Dir(cfg.Storage.Path)),
		Policy:  rollback.NewPolicy(), Config: cfg, InstanceID: instanceID, PID: os.Getpid(),
		RootContext: ctx, LockTTL: durationOr(cfg.Timing.DockerStopTimeout, 20*time.Second),
		Observe:       durationOr(cfg.Timing.ObserveDuration, time.Minute),
		Cooldown:      durationOr(cfg.Timing.Cooldown, 5*time.Minute),
		WebhookWindow: durationOr(cfg.Webhooks.DedupWindow, 5*time.Minute),
		FailureLimit:  int64(cfg.Timing.FailureThreshold), NetworkID: cfg.Docker.Network,
	})
	if err != nil {
		return nil, err
	}
	coordinator, ok := coordinatorValue.(coordinatorPorts)
	if !ok {
		return nil, errors.New("deploypulsed: coordinator does not expose query ports")
	}
	waitForWork := func() {}
	if waiter, ok := coordinator.(interface{ Wait() }); ok {
		waitForWork = waiter.Wait
	}
	runtime := &daemonRuntime{engine: engine, store: database, coordinator: coordinator, waitForWork: waitForWork}
	var latestSnapshots func() []observability.ContainerSnapshot
	if provider, ok := sampler.(interface{ LatestSnapshots() []observability.ContainerSnapshot }); ok {
		latestSnapshots = provider.LatestSnapshots
	}
	metricsCollector := observability.NewMetricsCollector(observability.MetricsOptions{
		ProcRoot:        "/proc",
		DiskPath:        filepath.Dir(cfg.Storage.Path),
		LatestSnapshots: latestSnapshots,
		DurableMetrics:  func(ctx context.Context) (observability.DurableMetrics, error) { return loadDurableMetrics(ctx, database) },
	})
	httpServer, err := api.NewHTTP(api.HTTPOptions{
		Coordinator: coordinator, Queries: coordinator, Services: cfg.Services,
		Token: lookupEnv(env, cfg.Management.TokenEnv), GitSecret: lookupEnv(env, cfg.Webhooks.GitSecretEnv),
		AllowedCIDRs: cfg.Webhooks.AllowedCIDRs, MaxBodyBytes: cfg.Webhooks.MaxBodyBytes,
		DedupWindow:  durationOr(cfg.Webhooks.DedupWindow, 5*time.Minute),
		ReportLookup: api.NewDurableReportLookup(database, filepath.Dir(cfg.Storage.Path)),
		MetricsFunc:  metricsCollector.Render,
		OnRejection:  metricsCollector.RecordRejection,
		Ready:        func() bool { return runtime.ready.Load() },
	})
	if err != nil {
		return nil, err
	}
	closeEngine = false
	closeStore = false
	runtime.http = httpServer
	return runtime, nil
}

func (runtime *daemonRuntime) close() error {
	if runtime == nil {
		return nil
	}
	return errors.Join(runtime.engine.Close(), runtime.store.Close())
}

func serveHTTP(server *http.Server, errorsChannel chan<- error) {
	err := server.ListenAndServe()
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		errorsChannel <- err
	}
}

func loadConfig(ctx context.Context, path string, env map[string]string) (config.Config, error) {
	if path == "" {
		return config.Config{}, errors.New("deploypulsed: config path is required")
	}
	file, err := os.Open(path)
	if err != nil {
		return config.Config{}, fmt.Errorf("open config: %w", err)
	}
	defer file.Close()
	if env == nil {
		env = environmentMap()
	}
	return config.NewLoader().Load(ctx, file, env)
}

func environmentMap() map[string]string {
	result := make(map[string]string)
	for _, entry := range os.Environ() {
		name, value, ok := strings.Cut(entry, "=")
		if ok {
			result[name] = value
		}
	}
	return result
}

func lookupEnv(env map[string]string, name string) string {
	if name == "" {
		return ""
	}
	return env[name]
}

type backgroundGroup struct {
	waitGroup sync.WaitGroup
}

func (group *backgroundGroup) Go(work func()) {
	group.waitGroup.Add(1)
	go func() {
		defer group.waitGroup.Done()
		work()
	}()
}

func (group *backgroundGroup) Wait() {
	group.waitGroup.Wait()
}

func configuredServiceNames(cfg config.Config) []string {
	names := make([]string, 0, len(cfg.Services))
	for _, service := range cfg.Services {
		names = append(names, service.Name)
	}
	return names
}

func acquireProcessLock(path string) (*processLock, error) {
	if path == "" {
		return nil, errors.New("deploypulsed: lock path is required")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("create lock directory: %w", err)
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open process lock: %w", err)
	}
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("secure process lock: %w", err)
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, errAlreadyRunning
		}
		return nil, fmt.Errorf("acquire process lock: %w", err)
	}
	return &processLock{file: file}, nil
}

func (lock *processLock) Close() error {
	if lock == nil || lock.file == nil {
		return nil
	}
	err := syscall.Flock(int(lock.file.Fd()), syscall.LOCK_UN)
	closeErr := lock.file.Close()
	return errors.Join(err, closeErr)
}

func newInstanceID() (string, error) {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", fmt.Errorf("generate holder instance ID: %w", err)
	}
	return "i_" + hex.EncodeToString(value[:]), nil
}

func runEventLoop(ctx context.Context, engine docker.Engine, coordinator deploy.Coordinator, overlap time.Duration) error {
	if ctx == nil {
		return errors.New("event loop context is nil")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if engine == nil || coordinator == nil {
		return errors.New("event loop dependencies are required")
	}
	since := time.Now().UTC().Add(-overlap)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		stream, err := engine.Events(ctx, since)
		if err != nil {
			if waitErr := waitForReconnect(ctx); waitErr != nil {
				return waitErr
			}
			continue
		}
		for {
			event, nextErr := stream.Next(ctx)
			if nextErr != nil {
				_ = stream.Close()
				if errors.Is(nextErr, context.Canceled) && ctx.Err() != nil {
					return ctx.Err()
				}
				since = time.Now().UTC().Add(-overlap)
				break
			}
			if !validDockerEvent(event) {
				continue
			}
			if err := dispatchDockerEvent(ctx, coordinator, event); err != nil {
				return fmt.Errorf("handle Docker event %q: %w", event.ContainerID, err)
			}
			if event.At.After(since) {
				since = event.At
			}
		}
	}
}

func dispatchDockerEvent(ctx context.Context, coordinator deploy.Coordinator, event docker.Event) error {
	if !validDockerEvent(event) {
		return nil
	}
	source := domain.DockerDie
	if event.Action == "oom" {
		source = domain.DockerOOM
	}
	identity, ok := identityFromDockerLabels(event.Labels)
	if !ok {
		return nil
	}
	_, err := coordinator.HandleEvent(ctx, domain.Event{
		Identity: identity, Source: source, StartsAt: event.At, ReceivedAt: time.Now().UTC(),
		ProviderKey: event.ContainerID + ":" + event.At.UTC().Format(time.RFC3339Nano), ContainerID: event.ContainerID, Firing: true,
	})
	if errors.Is(err, domain.ErrNotFound) {
		slog.Warn("ignore_untracked_docker_event", "container_id", event.ContainerID, "deploy_id", identity.DeployID, "action", event.Action)
		return nil
	}
	return err
}

func waitForReconnect(ctx context.Context) error {
	timer := time.NewTimer(250 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func validDockerEvent(event docker.Event) bool {
	return event.ContainerID != "" && !event.At.IsZero() && (event.Action == "oom" || event.Action == "die")
}

func identityFromDockerLabels(labels map[string]string) (domain.Identity, bool) {
	identity := domain.Identity{
		Service: labels["deploypulse.service"], DeployID: labels["deploypulse.deploy_id"],
		Version: labels["deploypulse.version"], Slot: domain.Slot(labels["deploypulse.slot"]),
	}
	if identity.Service == "" || identity.DeployID == "" || identity.Version == "" || (identity.Slot != domain.Blue && identity.Slot != domain.Green) {
		return domain.Identity{}, false
	}
	return identity, true
}

func durationOr(raw config.Duration, fallback time.Duration) time.Duration {
	if raw == "" {
		return fallback
	}
	value, err := time.ParseDuration(string(raw))
	if err != nil || value <= 0 {
		return fallback
	}
	return value
}

func parseDuration(name, raw string) (time.Duration, error) {
	if raw == "" {
		return 0, fmt.Errorf("%s is required", name)
	}
	value, err := time.ParseDuration(raw)
	if err != nil || value <= 0 {
		return 0, fmt.Errorf("%s must be a positive duration", name)
	}
	return value, nil
}

func (source containerSource) Inspect(ctx context.Context, id string) (observability.ContainerState, error) {
	container, err := source.engine.Inspect(ctx, id)
	if err != nil {
		return observability.ContainerState{}, err
	}
	return observability.ContainerState{PID: container.PID, CgroupPath: container.CgroupPath, Running: container.Running, OOMKilled: container.OOMKilled, ExitCode: container.ExitCode}, nil
}

func (source containerSource) Stats(ctx context.Context, id string) (observability.ContainerStats, error) {
	stats, err := source.engine.Stats(ctx, id)
	if err != nil {
		return observability.ContainerStats{}, err
	}
	return observability.ContainerStats{ReadAt: stats.ReadAt, CPUUsageNS: stats.CPUUsageNS, MemoryBytes: stats.MemoryBytes}, nil
}

func loadDurableMetrics(ctx context.Context, database *store.DB) (observability.DurableMetrics, error) {
	snap, err := database.MetricsSnapshot(ctx)
	if err != nil {
		return observability.DurableMetrics{}, err
	}
	result := observability.DurableMetrics{
		Services:    make([]observability.ServiceStateMetric, 0, len(snap.Services)),
		Deployments: make([]observability.DeploymentCounterMetric, 0, len(snap.Deployments)),
		Rollbacks:   make([]observability.DeploymentCounterMetric, 0, len(snap.Rollbacks)),
		Incidents:   make([]observability.IncidentCounterMetric, 0, len(snap.Incidents)),
	}
	for _, s := range snap.Services {
		result.Services = append(result.Services, observability.ServiceStateMetric{
			Service: s.Service, CircuitOpen: s.CircuitOpen, ConsecutiveFailures: s.ConsecutiveFailures,
		})
	}
	for _, d := range snap.Deployments {
		result.Deployments = append(result.Deployments, observability.DeploymentCounterMetric{
			Service: d.Service, TriggerType: d.TriggerType, Result: d.Result, Count: d.Count,
		})
	}
	for _, r := range snap.Rollbacks {
		result.Rollbacks = append(result.Rollbacks, observability.DeploymentCounterMetric{
			Service: r.Service, TriggerType: r.TriggerType, Result: r.Result, Count: r.Count,
		})
	}
	for _, i := range snap.Incidents {
		result.Incidents = append(result.Incidents, observability.IncidentCounterMetric{
			Service: i.Service, TriggerSource: i.TriggerSource, Count: i.Count,
		})
	}
	return result, nil
}

var _ observability.ContainerSource = containerSource{}
