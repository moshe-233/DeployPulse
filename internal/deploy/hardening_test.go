package deploy

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moshe-233/DeployPulse/internal/config"
	"github.com/moshe-233/DeployPulse/internal/docker"
	"github.com/moshe-233/DeployPulse/internal/domain"
	"github.com/moshe-233/DeployPulse/internal/nginx"
	"github.com/moshe-233/DeployPulse/internal/observability"
	"github.com/moshe-233/DeployPulse/internal/rollback"
	"github.com/moshe-233/DeployPulse/internal/store"
)

func dockerMultiplexFrame(stream byte, payload string) []byte {
	var buf bytes.Buffer
	header := make([]byte, 8)
	header[0] = stream
	binary.BigEndian.PutUint32(header[4:], uint32(len(payload)))
	buf.Write(header)
	buf.WriteString(payload)
	return buf.Bytes()
}

func TestExecuteNormalizesBareIPWithServicePort(t *testing.T) {
	healthServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer healthServer.Close()

	addrPort := netip.MustParseAddrPort(healthServer.Listener.Addr().String())
	bareIP := addrPort.Addr().String()
	wantAddr := addrPort.String()
	digest := "sha256:" + strings.Repeat("a", 64)

	var registeredAddr string
	var preparedAddr string

	st := &fullLifecycleStoreFake{
		deployments: map[string]domain.Deployment{},
		service:     domain.Service{Name: "demo", Circuit: domain.Closed},
	}
	dep := domain.Deployment{
		ID:         "d_" + strings.Repeat("1", 32),
		Service:    "demo",
		Trigger:    domain.CLI,
		Artifact:   domain.Artifact{Version: "v1"},
		TargetSlot: domain.Blue,
		State:      domain.Pending,
	}
	st.deployments[dep.ID] = dep

	dk := &fullLifecycleDockerFake{
		built:     domain.Artifact{ImageTag: "deploypulse/demo:v1", ImageSHA256: digest},
		inspected: docker.Container{ID: "ctr-1", Address: bareIP, Running: true},
	}
	ng := &fullLifecycleNginxFake{
		onPrepare: func(u nginx.Upstream) { preparedAddr = u.Address },
		traffic:   nginx.Traffic{Identity: domain.Identity{Service: "demo", DeployID: dep.ID, Version: "v1", Slot: domain.Blue}, Requests: 3},
	}
	tg := &recordingTargetsFake{onRegister: func(addr string) { registeredAddr = addr }}

	coord, err := NewCoordinator(Options{
		Store:   st,
		Docker:  dk,
		Nginx:   ng,
		Sampler: noopSamplerFake{},
		Targets: tg,
		Reports: noopReportsFake{},
		Config: config.Config{
			Services: []config.Service{{
				Name:          "demo",
				Dockerfile:    "Dockerfile",
				ImagePrefix:   "deploypulse/demo",
				ContainerPort: int(addrPort.Port()),
				FaultModes:    []string{"none"},
				Probe: config.Probe{
					Path:             "/healthz",
					SingleTimeout:    "1s",
					Interval:         "10ms",
					SuccessThreshold: 1,
					PrecheckTimeout:  "2s",
				},
			}},
		},
		BuildContext: func(config.Service) (io.Reader, error) { return bytes.NewReader(nil), nil },
		Observe:      time.Hour,
		HTTPClient:   healthServer.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	c := coord.(*coordinator)
	if err := c.execute(context.Background(), dep); err != nil {
		t.Fatalf("execute() error = %v", err)
	}
	if registeredAddr != wantAddr {
		t.Fatalf("Targets.Register address = %q, want %q", registeredAddr, wantAddr)
	}
	if preparedAddr != wantAddr {
		t.Fatalf("Nginx.Prepare address = %q, want %q", preparedAddr, wantAddr)
	}
	if st.deployments[dep.ID].State != domain.Observing {
		t.Fatalf("deployment state = %s, want OBSERVING", st.deployments[dep.ID].State)
	}
}

func TestPersistIncidentDemuxesDockerLogFrames(t *testing.T) {
	var payload bytes.Buffer
	payload.Write(dockerMultiplexFrame(1, "stdout line 1\n"))
	payload.Write(dockerMultiplexFrame(2, "stderr OOM line 2\n"))

	var captured observability.Evidence
	ctrID := "ctr-oom"
	dep := domain.Deployment{
		ID:          "d_" + strings.Repeat("2", 32),
		Service:     "demo",
		Trigger:     domain.CLI,
		Artifact:    domain.Artifact{Version: "v2"},
		TargetSlot:  domain.Green,
		State:       domain.Observing,
		ContainerID: &ctrID,
	}
	dk := &fullLifecycleDockerFake{
		inspected: docker.Container{ID: ctrID, OOMKilled: true, ExitCode: 137},
		logsData:  payload.Bytes(),
	}
	rp := &capturingReportsFake{onPersist: func(e observability.Evidence) { captured = e }}
	coord, err := NewCoordinator(Options{
		Store:   &fullLifecycleStoreFake{deployments: map[string]domain.Deployment{dep.ID: dep}},
		Docker:  dk,
		Nginx:   &fullLifecycleNginxFake{},
		Sampler: noopSamplerFake{},
		Targets: &recordingTargetsFake{},
		Reports: rp,
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	_, err = coord.(*coordinator).persistIncident(context.Background(), dep, domain.Event{
		Identity:   domain.Identity{Service: "demo", DeployID: dep.ID, Version: "v2", Slot: domain.Green},
		Source:     domain.DockerOOM,
		StartsAt:   now,
		ReceivedAt: now,
		Firing:     true,
	}, rollback.Decision{DedupKey: "incident:v1:demo:" + dep.ID + ":v2:green:observation", Reason: "observation_fault"}, "observation")
	if err != nil {
		t.Fatalf("persistIncident() error = %v", err)
	}
	if captured.Logs.Status != "available" || captured.Logs.Value == nil {
		t.Fatalf("logs reading = %+v", captured.Logs)
	}
	got := *captured.Logs.Value
	want := []string{"stdout line 1", "stderr OOM line 2"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("demuxed logs = %q, want %q", got, want)
	}
}

type fullLifecycleStoreFake struct {
	store.Repository
	deployments       map[string]domain.Deployment
	service           domain.Service
	lock              *domain.Lock
	failed            []store.Failure
	previousStable    domain.Deployment
	lastPrevCurrentID string
	history           []domain.Deployment
}

func (f *fullLifecycleStoreFake) Admit(_ context.Context, admission store.Admission) (domain.Deployment, domain.Disposition, error) {
	d := admission.Deployment
	d.State = domain.Pending
	f.deployments[d.ID] = d
	return d, domain.Accepted, nil
}

func (f *fullLifecycleStoreFake) PreviousStable(_ context.Context, _ string, currentID string) (domain.Deployment, error) {
	f.lastPrevCurrentID = currentID
	if f.previousStable.ID == "" {
		return domain.Deployment{}, domain.ErrNoRollbackTarget
	}
	return f.previousStable, nil
}

func (f *fullLifecycleStoreFake) History(_ context.Context, _ domain.HistoryQuery) (domain.HistoryPage, error) {
	return domain.HistoryPage{Items: f.history}, nil
}

func (f *fullLifecycleStoreFake) Advance(_ context.Context, tr store.Transition) error {
	d := f.deployments[tr.DeployID]
	d.State = tr.To
	f.deployments[tr.DeployID] = d
	return nil
}

func (f *fullLifecycleStoreFake) Ready(_ context.Context, res store.BuildResult) error {
	d := f.deployments[res.Transition.DeployID]
	d.State = res.Transition.To
	d.Artifact = res.Artifact
	cid := res.ContainerID
	d.ContainerID = &cid
	f.deployments[res.Transition.DeployID] = d
	return nil
}

func (f *fullLifecycleStoreFake) EnterObservation(_ context.Context, sw store.Switched, _ string, _ int) error {
	d := f.deployments[sw.Transition.DeployID]
	d.State = sw.Transition.To
	sa := sw.SwitchedAt
	dl := sw.ObservationDeadline
	d.SwitchedAt = &sa
	d.ObservationDeadline = &dl
	f.deployments[sw.Transition.DeployID] = d
	slot := d.TargetSlot
	f.service.ActiveSlot = &slot
	return nil
}

func (f *fullLifecycleStoreFake) Fail(_ context.Context, fail store.Failure) error {
	f.failed = append(f.failed, fail)
	d := f.deployments[fail.Transition.DeployID]
	d.State = domain.Failed
	d.ErrorReason = fail.Reason
	f.deployments[fail.Transition.DeployID] = d
	return nil
}

func (f *fullLifecycleStoreFake) Deployment(_ context.Context, id string) (domain.Deployment, error) {
	d, ok := f.deployments[id]
	if !ok {
		return domain.Deployment{}, domain.ErrNotFound
	}
	return d, nil
}

func (f *fullLifecycleStoreFake) Status(_ context.Context, _ string) (domain.ServiceStatus, error) {
	return domain.ServiceStatus{Service: f.service, Lock: f.lock}, nil
}

func (f *fullLifecycleStoreFake) Incident(_ context.Context, _ string) (domain.Incident, error) {
	return domain.Incident{}, domain.ErrNotFound
}

type fullLifecycleDockerFake struct {
	docker.Engine
	built     domain.Artifact
	inspected docker.Container
	managed   []docker.Container
	logsData  []byte
}

func (f *fullLifecycleDockerFake) Build(context.Context, docker.BuildSpec) (domain.Artifact, error) {
	return f.built, nil
}
func (f *fullLifecycleDockerFake) InspectImage(context.Context, string) (domain.Artifact, error) {
	return f.built, nil
}
func (f *fullLifecycleDockerFake) ListManaged(context.Context, string) ([]docker.Container, error) {
	return f.managed, nil
}
func (f *fullLifecycleDockerFake) Create(_ context.Context, spec docker.ContainerSpec) (docker.Container, error) {
	c := f.inspected
	c.Identity = spec.Identity
	c.ImageSHA256 = spec.ImageSHA256
	if c.ID == "" {
		c.ID = "ctr-" + strconv.Itoa(spec.Port)
	}
	return c, nil
}
func (f *fullLifecycleDockerFake) Start(context.Context, string) error { return nil }
func (f *fullLifecycleDockerFake) Inspect(context.Context, string) (docker.Container, error) {
	return f.inspected, nil
}
func (f *fullLifecycleDockerFake) SignalTERM(context.Context, string) error { return nil }
func (f *fullLifecycleDockerFake) WaitExited(context.Context, string) (int, error) { return 0, nil }
func (f *fullLifecycleDockerFake) Remove(context.Context, string, string) error { return nil }
func (f *fullLifecycleDockerFake) Logs(context.Context, string, int) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(f.logsData)), nil
}

type fullLifecycleNginxFake struct {
	nginx.Controller
	active     nginx.Upstream
	activeErr  error
	traffic    nginx.Traffic
	trafficErr error
	onPrepare  func(nginx.Upstream)
}

func (f *fullLifecycleNginxFake) ReadActive(context.Context, string) (nginx.Upstream, error) {
	if f.active.ContainerID == "" {
		if f.activeErr != nil {
			return nginx.Upstream{}, f.activeErr
		}
		return nginx.Upstream{}, domain.ErrNotFound
	}
	return f.active, nil
}
func (f *fullLifecycleNginxFake) BeginChange(context.Context, string) (nginx.Change, error) {
	return &fullLifecycleNginxChangeFake{parent: f}, nil
}
func (f *fullLifecycleNginxFake) ObserveTraffic(context.Context, string) (nginx.Traffic, error) {
	if f.trafficErr != nil {
		return nginx.Traffic{}, f.trafficErr
	}
	return f.traffic, nil
}

type fullLifecycleNginxChangeFake struct{ parent *fullLifecycleNginxFake }

func (c *fullLifecycleNginxChangeFake) Prepare(_ context.Context, u nginx.Upstream) (nginx.Candidate, error) {
	if c.parent.onPrepare != nil {
		c.parent.onPrepare(u)
	}
	return nginx.Candidate{Upstream: u}, nil
}
func (c *fullLifecycleNginxChangeFake) Validate(context.Context, nginx.Candidate) error { return nil }
func (c *fullLifecycleNginxChangeFake) Activate(context.Context, nginx.Candidate) error { return nil }
func (c *fullLifecycleNginxChangeFake) Restore(context.Context, nginx.Candidate) error  { return nil }
func (c *fullLifecycleNginxChangeFake) Close() error                                    { return nil }

type noopSamplerFake struct{}

func (noopSamplerFake) Start(context.Context, domain.Identity, string) error { return nil }
func (noopSamplerFake) Freeze(context.Context, string) (observability.Frozen, error) {
	return observability.Frozen{}, nil
}
func (noopSamplerFake) Stop(context.Context, string) error { return nil }

type recordingTargetsFake struct {
	onRegister func(string)
}

func (f *recordingTargetsFake) Register(_ context.Context, _ domain.Identity, addr string) error {
	if f.onRegister != nil {
		f.onRegister(addr)
	}
	return nil
}
func (f *recordingTargetsFake) Remove(context.Context, domain.Identity) error { return nil }

type noopReportsFake struct{}

func (noopReportsFake) Persist(_ context.Context, e observability.Evidence) (domain.Incident, error) {
	return e.Incident, nil
}
func (noopReportsFake) Recover(context.Context, string) (domain.Incident, error) {
	return domain.Incident{}, nil
}

type capturingReportsFake struct {
	onPersist func(observability.Evidence)
}

func (f *capturingReportsFake) Persist(_ context.Context, e observability.Evidence) (domain.Incident, error) {
	if f.onPersist != nil {
		f.onPersist(e)
	}
	return e.Incident, nil
}
func (f *capturingReportsFake) Recover(context.Context, string) (domain.Incident, error) {
	return domain.Incident{}, nil
}

func TestManualRollbackUsesStableDeploymentWhenIdle(t *testing.T) {
	digestV1 := "sha256:" + strings.Repeat("1", 64)
	digestV2 := "sha256:" + strings.Repeat("2", 64)
	blue := domain.Blue
	green := domain.Green
	stableID := "d_" + strings.Repeat("b", 32)
	prevID := "d_" + strings.Repeat("a", 32)

	st := &fullLifecycleStoreFake{
		deployments: map[string]domain.Deployment{},
		service: domain.Service{
			Name:       "demo",
			ActiveSlot: &green,
			Circuit:    domain.Closed,
			Stable: &domain.Stable{
				DeployID: stableID,
				Artifact: domain.Artifact{Version: "v2", ImageTag: "deploypulse/demo:v2", ImageSHA256: digestV2},
			},
		},
		previousStable: domain.Deployment{
			ID:         prevID,
			Service:    "demo",
			Artifact:   domain.Artifact{Version: "v1", ImageTag: "deploypulse/demo:v1", ImageSHA256: digestV1},
			TargetSlot: blue,
			State:      domain.Succeeded,
		},
	}
	dk := &fullLifecycleDockerFake{
		built: domain.Artifact{ImageTag: "deploypulse/demo:v1", ImageSHA256: digestV1},
	}
	coord, err := NewCoordinator(Options{
		Store:   st,
		Docker:  dk,
		Nginx:   &fullLifecycleNginxFake{},
		Sampler: noopSamplerFake{},
		Targets: &recordingTargetsFake{},
		Reports: noopReportsFake{},
	})
	if err != nil {
		t.Fatal(err)
	}
	c := coord.(*coordinator)
	admitted, err := c.ManualRollback(context.Background(), "demo")
	c.Wait()
	if err != nil {
		t.Fatalf("ManualRollback() error = %v", err)
	}
	if admitted.Trigger != domain.ManualRollback || admitted.RollbackOf == nil || *admitted.RollbackOf != stableID {
		t.Fatalf("admitted = %+v, want manual_rollback of %s", admitted, stableID)
	}
	if st.lastPrevCurrentID != stableID {
		t.Fatalf("PreviousStable called with %q, want %q", st.lastPrevCurrentID, stableID)
	}
}

func TestProbeResetsConsecutiveSuccessesOnNetworkError(t *testing.T) {
	attempts := 0
	client := &http.Client{
		Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
			attempts++
			switch attempts {
			case 1, 2:
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("ok"))}, nil
			case 3:
				return nil, io.ErrUnexpectedEOF
			default:
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("ok"))}, nil
			}
		}),
	}
	coord, err := NewCoordinator(Options{
		Store:      &fullLifecycleStoreFake{deployments: map[string]domain.Deployment{}},
		Docker:     &fullLifecycleDockerFake{},
		Nginx:      &fullLifecycleNginxFake{},
		Sampler:    noopSamplerFake{},
		Targets:    &recordingTargetsFake{},
		Reports:    noopReportsFake{},
		HTTPClient: client,
	})
	if err != nil {
		t.Fatal(err)
	}
	svc := config.Service{
		Name: "demo",
		Probe: config.Probe{
			Path:             "/healthz",
			SingleTimeout:    "100ms",
			Interval:         "5ms",
			SuccessThreshold: 3,
			PrecheckTimeout:  "500ms",
		},
	}
	if err := coord.(*coordinator).probe(context.Background(), "127.0.0.1:8080", svc); err != nil {
		t.Fatalf("probe() error = %v", err)
	}
	if attempts < 6 {
		t.Fatalf("probe succeeded after %d attempts, want >= 6 (2 ok + 1 net err reset + 3 consecutive ok)", attempts)
	}
}

func TestReconcileSwitchingDualFailOpensCircuit(t *testing.T) {
	newID := "ctr-new"
	dep := domain.Deployment{
		ID:          "d_" + strings.Repeat("5", 32),
		Service:     "demo",
		Trigger:     domain.CLI,
		Artifact:    domain.Artifact{Version: "v2"},
		TargetSlot:  domain.Green,
		State:       domain.Switching,
		ContainerID: &newID,
	}
	st := &fullLifecycleStoreFake{
		deployments: map[string]domain.Deployment{dep.ID: dep},
		service:     domain.Service{Name: "demo", Circuit: domain.Closed},
	}
	dk := &fullLifecycleDockerFake{
		inspected: docker.Container{ID: newID, Running: false},
		managed:   []docker.Container{{ID: newID, Identity: domain.Identity{Service: "demo", DeployID: dep.ID, Version: "v2", Slot: domain.Green}, Running: false}},
	}
	ng := &fullLifecycleNginxFake{
		trafficErr: io.ErrUnexpectedEOF,
	}
	coord, err := NewCoordinator(Options{
		Store:   st,
		Docker:  dk,
		Nginx:   ng,
		Sampler: noopSamplerFake{},
		Targets: &recordingTargetsFake{},
		Reports: noopReportsFake{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := coord.(*coordinator).reconcileSwitching(context.Background(), dep, "i_new"); err != nil {
		t.Fatalf("reconcileSwitching() error = %v", err)
	}
	if len(st.failed) != 1 || st.failed[0].Reason != "interrupted_both_slots_unhealthy" || !st.failed[0].ForceOpen {
		t.Fatalf("failed = %+v, want interrupted_both_slots_unhealthy with ForceOpen=true", st.failed)
	}
}

func TestPlannedShutdownDieEventIsIgnored(t *testing.T) {
	sw := time.Now().UTC().Add(-time.Minute)
	ctrID := "ctr-old-drained"
	dep := domain.Deployment{
		ID:          "d_" + strings.Repeat("6", 32),
		Service:     "demo",
		Trigger:     domain.CLI,
		Artifact:    domain.Artifact{Version: "v1"},
		TargetSlot:  domain.Blue,
		State:       domain.Succeeded,
		SwitchedAt:  &sw,
		ContainerID: &ctrID,
	}
	st := &fullLifecycleStoreFake{
		deployments: map[string]domain.Deployment{dep.ID: dep},
		service:     domain.Service{Name: "demo", Circuit: domain.Closed},
	}
	coord, err := NewCoordinator(Options{
		Store:   st,
		Docker:  &fullLifecycleDockerFake{inspected: docker.Container{ID: ctrID, OOMKilled: false, ExitCode: 0}},
		Nginx:   &fullLifecycleNginxFake{},
		Sampler: noopSamplerFake{},
		Targets: &recordingTargetsFake{},
		Reports: noopReportsFake{},
	})
	if err != nil {
		t.Fatal(err)
	}
	c := coord.(*coordinator)
	c.markPlannedStop(ctrID)
	res, err := c.HandleEvent(context.Background(), domain.Event{
		Identity:    domain.Identity{Service: "demo", DeployID: dep.ID, Version: "v1", Slot: domain.Blue},
		Source:      domain.DockerDie,
		ContainerID: ctrID,
		StartsAt:    time.Now().UTC(),
		ReceivedAt:  time.Now().UTC(),
		Firing:      true,
	})
	if err != nil {
		t.Fatalf("HandleEvent() error = %v", err)
	}
	if res.Disposition != domain.Ignored || res.Reason != "planned_shutdown" {
		t.Fatalf("result = %+v, want Ignored(planned_shutdown)", res)
	}
}

func TestStatusWarnsAfterS6DrainTimeout(t *testing.T) {
	green := domain.Green
	dep := domain.Deployment{
		ID:          "d_" + strings.Repeat("7", 32),
		Service:     "demo",
		TargetSlot:  green,
		State:       domain.Failed,
		ErrorReason: "drain_timeout_in_flight",
	}
	st := &fullLifecycleStoreFake{
		deployments: map[string]domain.Deployment{dep.ID: dep},
		service:     domain.Service{Name: "demo", ActiveSlot: &green, Circuit: domain.Closed},
		history:     []domain.Deployment{dep},
	}
	dk := &fullLifecycleDockerFake{
		managed: []docker.Container{
			{ID: "ctr-old", Identity: domain.Identity{Service: "demo", Slot: domain.Blue}, Running: true},
			{ID: "ctr-new", Identity: domain.Identity{Service: "demo", Slot: domain.Green}, Running: true},
		},
	}
	coord, err := NewCoordinator(Options{
		Store:   st,
		Docker:  dk,
		Nginx:   &fullLifecycleNginxFake{},
		Sampler: noopSamplerFake{},
		Targets: &recordingTargetsFake{},
		Reports: noopReportsFake{},
	})
	if err != nil {
		t.Fatal(err)
	}
	status, err := coord.(*coordinator).Status(context.Background(), "demo")
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(status.Warnings, " | ")
	if !strings.Contains(joined, "observation") || !strings.Contains(joined, "residual") {
		t.Fatalf("status.Warnings = %v, want observation protection and residual container warnings", status.Warnings)
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (fn roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

func TestAwaitActiveTrafficRetriesAfterAsyncReload(t *testing.T) {
	want := domain.Identity{Service: "demo", DeployID: "d_" + strings.Repeat("8", 32), Version: "v2", Slot: domain.Green}
	calls := 0
	ng := &flakyTrafficNginxFake{
		fn: func() (nginx.Traffic, error) {
			calls++
			if calls < 3 {
				return nginx.Traffic{}, io.ErrUnexpectedEOF
			}
			return nginx.Traffic{Identity: want, Requests: 3}, nil
		},
	}
	coord, err := NewCoordinator(Options{
		Store:   &fullLifecycleStoreFake{deployments: map[string]domain.Deployment{}},
		Docker:  &fullLifecycleDockerFake{},
		Nginx:   ng,
		Sampler: noopSamplerFake{},
		Targets: &recordingTargetsFake{},
		Reports: noopReportsFake{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := coord.(*coordinator).awaitActiveTraffic(context.Background(), "demo", want); err != nil {
		t.Fatalf("awaitActiveTraffic() error = %v", err)
	}
	if calls != 3 {
		t.Fatalf("ObserveTraffic calls = %d, want 3", calls)
	}
}

type flakyTrafficNginxFake struct {
	nginx.Controller
	fn func() (nginx.Traffic, error)
}

func (f *flakyTrafficNginxFake) ObserveTraffic(context.Context, string) (nginx.Traffic, error) {
	return f.fn()
}

func TestAwaitActiveTrafficSurvivesSlowOldWorkersThenConverges(t *testing.T) {
	want := domain.Identity{Service: "demo", DeployID: "d_" + strings.Repeat("9", 32), Version: "v2", Slot: domain.Blue}
	var calls int64
	ng := &flakyTrafficNginxFake{
		fn: func() (nginx.Traffic, error) {
			atomic.AddInt64(&calls, 1)
			if atomic.LoadInt64(&calls) < 3 {
				// Old Nginx workers keep hanging on the dead upstream.
				time.Sleep(2500 * time.Millisecond)
				return nginx.Traffic{}, errors.New("context deadline exceeded")
			}
			return nginx.Traffic{Identity: want, Requests: 3}, nil
		},
	}
	coord, err := NewCoordinator(Options{
		Store:   &fullLifecycleStoreFake{deployments: map[string]domain.Deployment{}},
		Docker:  &fullLifecycleDockerFake{},
		Nginx:   ng,
		Sampler: noopSamplerFake{},
		Targets: &recordingTargetsFake{},
		Reports: noopReportsFake{},
	})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := coord.(*coordinator).awaitActiveTraffic(context.Background(), "demo", want); err != nil {
		t.Fatalf("awaitActiveTraffic() error = %v", err)
	}
	if elapsed := time.Since(start); elapsed > 25*time.Second {
		t.Fatalf("awaitActiveTraffic took %s, expected bounded convergence", elapsed)
	}
}

func TestReconcileOnStartupDeadObservingContainerDoesNotDeadlockAndCommitsFault(t *testing.T) {
	now := time.Date(2026, 12, 4, 1, 0, 0, 0, time.UTC)
	switched := now.Add(-2 * time.Minute)
	deadline := now.Add(-time.Minute) // already expired while daemon was down
	ctrID := "ctr-dead-observing"
	dep := domain.Deployment{
		ID:                  "d_" + strings.Repeat("d", 32),
		Service:             "demo",
		Trigger:             domain.CLI,
		Artifact:            domain.Artifact{Version: "v2", ImageTag: "deploypulse/demo:v2", ImageSHA256: "sha256:" + strings.Repeat("2", 64)},
		TargetSlot:          domain.Green,
		State:               domain.Observing,
		ContainerID:         &ctrID,
		SwitchedAt:          &switched,
		ObservationDeadline: &deadline,
	}
	st := &reconcileDeadStoreFake{
		fullLifecycleStoreFake: fullLifecycleStoreFake{
			deployments: map[string]domain.Deployment{dep.ID: dep},
			service: domain.Service{
				Name:    "demo",
				Circuit: domain.Closed,
			},
		},
		unfinished: []domain.Deployment{dep},
	}
	dk := &fullLifecycleDockerFake{
		inspected: docker.Container{ID: ctrID, Running: false, OOMKilled: false, ExitCode: 137},
	}
	coord, err := NewCoordinator(Options{
		Store:   st,
		Docker:  dk,
		Nginx:   &fullLifecycleNginxFake{},
		Sampler: noopSamplerFake{},
		Targets: &recordingTargetsFake{},
		Reports: noopReportsFake{},
		Now:     func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- coord.ReconcileOnStartup(context.Background(), "i_restarted")
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ReconcileOnStartup() error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ReconcileOnStartup deadlocked on dead OBSERVING container")
	}
	if !st.commitFaultCalled {
		t.Fatal("expected CommitFault (T10) to run for dead OBSERVING container before expiry completion")
	}
}

func TestManualRollbackDetectsTamperedImageDigestDuringBuilding(t *testing.T) {
	digestV1 := "sha256:" + strings.Repeat("1", 64)
	digestV2 := "sha256:" + strings.Repeat("2", 64)
	digestEvil := "sha256:" + strings.Repeat("e", 64)
	blue := domain.Blue
	green := domain.Green
	stableID := "d_" + strings.Repeat("b", 32)
	prevID := "d_" + strings.Repeat("a", 32)

	st := &fullLifecycleStoreFake{
		deployments: map[string]domain.Deployment{},
		service: domain.Service{
			Name:       "demo",
			ActiveSlot: &green,
			Circuit:    domain.Closed,
			Stable: &domain.Stable{
				DeployID: stableID,
				Artifact: domain.Artifact{Version: "v2", ImageTag: "deploypulse/demo:v2", ImageSHA256: digestV2},
			},
		},
		previousStable: domain.Deployment{
			ID:         prevID,
			Service:    "demo",
			Artifact:   domain.Artifact{Version: "v1", ImageTag: "deploypulse/demo:v1", ImageSHA256: digestV1},
			TargetSlot: blue,
			State:      domain.Succeeded,
		},
	}
	dk := &fullLifecycleDockerFake{
		built: domain.Artifact{ImageTag: "deploypulse/demo:v1", ImageSHA256: digestEvil},
	}
	coord, err := NewCoordinator(Options{
		Store:   st,
		Docker:  dk,
		Nginx:   &fullLifecycleNginxFake{},
		Sampler: noopSamplerFake{},
		Targets: &recordingTargetsFake{},
		Reports: noopReportsFake{},
		Config: config.Config{
			Services: []config.Service{{Name: "demo", FaultModes: []string{"none"}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	c := coord.(*coordinator)
	admitted, err := c.ManualRollback(context.Background(), "demo")
	if err != nil {
		t.Fatalf("ManualRollback() should admit so BUILDING verifies digest and records T4, got error = %v", err)
	}
	c.Wait()
	if len(st.failed) != 1 || st.failed[0].Transition.From != domain.Building || st.failed[0].Reason != "image_sha256_mismatch" {
		t.Fatalf("failed = %+v, want single T4 BUILDING->FAILED(image_sha256_mismatch) for %s", st.failed, admitted.ID)
	}
}

func TestHandleEventMissingLocalStableImagePassesUnverifiedToCommitFault(t *testing.T) {
	now := time.Date(2026, 12, 4, 1, 0, 0, 0, time.UTC)
	switched := now.Add(-10 * time.Second)
	deadline := now.Add(50 * time.Second)
	ctrID := "ctr-obs"
	dep := domain.Deployment{
		ID:                  "d_" + strings.Repeat("c", 32),
		Service:             "demo",
		Trigger:             domain.CLI,
		Artifact:            domain.Artifact{Version: "v2", ImageTag: "deploypulse/demo:v2", ImageSHA256: "sha256:" + strings.Repeat("2", 64)},
		TargetSlot:          domain.Green,
		State:               domain.Observing,
		ContainerID:         &ctrID,
		SwitchedAt:          &switched,
		ObservationDeadline: &deadline,
	}
	st := &reconcileDeadStoreFake{
		fullLifecycleStoreFake: fullLifecycleStoreFake{
			deployments: map[string]domain.Deployment{dep.ID: dep},
			service: domain.Service{
				Name:    "demo",
				Circuit: domain.Closed,
				Stable: &domain.Stable{
					DeployID: "d_" + strings.Repeat("1", 32),
					Artifact: domain.Artifact{Version: "v1", ImageTag: "deploypulse/demo:v1", ImageSHA256: "sha256:" + strings.Repeat("1", 64)},
				},
			},
		},
	}
	dk := &missingImageDockerFake{
		fullLifecycleDockerFake: fullLifecycleDockerFake{
			inspected: docker.Container{ID: ctrID, Running: true},
		},
		inspectImageErr: errors.New("No such image"),
	}
	coord, err := NewCoordinator(Options{
		Store:   st,
		Docker:  dk,
		Nginx:   &fullLifecycleNginxFake{},
		Sampler: noopSamplerFake{},
		Targets: &recordingTargetsFake{},
		Reports: noopReportsFake{},
		Now:     func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = coord.HandleEvent(context.Background(), domain.Event{
		Identity:    domain.Identity{Service: "demo", DeployID: dep.ID, Version: "v2", Slot: domain.Green},
		Source:      domain.Alertmanager,
		StartsAt:    now.Add(-time.Second),
		ReceivedAt:  now,
		ProviderKey: "fp1",
		Firing:      true,
	})
	if err != nil {
		t.Fatalf("HandleEvent() error = %v", err)
	}
	if !st.commitFaultCalled || st.lastCommit.StableImageVerified || st.lastCommit.Rollback != nil || st.lastCommit.Incident.Summary != "stable_image_unavailable" {
		t.Fatalf("commit = %+v, want StableImageVerified=false Rollback=nil Summary=stable_image_unavailable", st.lastCommit)
	}
}

type reconcileDeadStoreFake struct {
	fullLifecycleStoreFake
	unfinished        []domain.Deployment
	commitFaultCalled bool
	lastCommit        store.FaultCommit
}

func (f *reconcileDeadStoreFake) Unfinished(context.Context) ([]domain.Deployment, error) {
	return f.unfinished, nil
}

func (f *reconcileDeadStoreFake) CommitFault(_ context.Context, commit store.FaultCommit) (store.FaultResult, error) {
	f.commitFaultCalled = true
	f.lastCommit = commit
	return store.FaultResult{Disposition: domain.Accepted, Opened: true}, nil
}

type missingImageDockerFake struct {
	fullLifecycleDockerFake
	inspectImageErr error
}

func (f *missingImageDockerFake) InspectImage(context.Context, string) (domain.Artifact, error) {
	return domain.Artifact{}, f.inspectImageErr
}

func TestHandleEventDeduplicatesReplayedTerminalIncidentWithoutError(t *testing.T) {
	now := time.Date(2026, 12, 4, 2, 0, 0, 0, time.UTC)
	sw := now.Add(-time.Minute)
	ctrID := "ctr-ok"
	dep := domain.Deployment{
		ID:          "d_" + strings.Repeat("e", 32),
		Service:     "demo",
		Trigger:     domain.CLI,
		Artifact:    domain.Artifact{Version: "v1"},
		TargetSlot:  domain.Blue,
		State:       domain.Succeeded,
		ContainerID: &ctrID,
		SwitchedAt:  &sw,
	}
	ev := domain.Event{
		Identity:    domain.Identity{Service: "demo", DeployID: dep.ID, Version: "v1", Slot: domain.Blue},
		Source:      domain.Alertmanager,
		StartsAt:    sw.Add(10 * time.Second),
		ReceivedAt:  now,
		ProviderKey: "fp-replay",
		Firing:      true,
	}
	dedupKey := rollback.PostObservationKey(rollback.Input{Deployment: dep, Event: ev})
	st := &dedupIncidentStoreFake{
		fullLifecycleStoreFake: fullLifecycleStoreFake{
			deployments: map[string]domain.Deployment{dep.ID: dep},
			service:     domain.Service{Name: "demo", Circuit: domain.Closed},
		},
		incidents: map[string]domain.Incident{},
	}
	// Pre-populate the deterministic incident ID as already persisted.
	coord, err := NewCoordinator(Options{
		Store:   st,
		Docker:  &fullLifecycleDockerFake{inspected: docker.Container{ID: ctrID, Running: true}},
		Nginx:   &fullLifecycleNginxFake{},
		Sampler: noopSamplerFake{},
		Targets: &recordingTargetsFake{},
		Reports: failingReportsFake{}, // Persist MUST NOT be called again for an existing incident ID.
		Now:     func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	existing := coord.(*coordinator).incidentFor(ev, dedupKey, "terminal_state")
	st.incidents[existing.ID] = existing

	res, err := coord.HandleEvent(context.Background(), ev)
	if err != nil {
		t.Fatalf("HandleEvent(replay) error = %v, want nil", err)
	}
	if res.Disposition != domain.Duplicate || res.IncidentID != existing.ID {
		t.Fatalf("result = %+v, want Duplicate(%s)", res, existing.ID)
	}
}

type dedupIncidentStoreFake struct {
	fullLifecycleStoreFake
	incidents map[string]domain.Incident
}

func (f *dedupIncidentStoreFake) Incident(_ context.Context, id string) (domain.Incident, error) {
	inc, ok := f.incidents[id]
	if !ok {
		return domain.Incident{}, domain.ErrNotFound
	}
	return inc, nil
}

type failingReportsFake struct{}

func (failingReportsFake) Persist(context.Context, observability.Evidence) (domain.Incident, error) {
	return domain.Incident{}, errors.New("canonical report already exists with different bytes")
}
func (failingReportsFake) Recover(context.Context, string) (domain.Incident, error) {
	return domain.Incident{}, nil
}
