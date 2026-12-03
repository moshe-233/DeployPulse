package docker

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/go-connections/sockets"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/api/types/jsonstream"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
	"github.com/moshe-233/DeployPulse/internal/domain"
	"github.com/opencontainers/go-digest"
)

// Adapter owns the direct Docker Engine SDK clients used by the adapter layer.
type Adapter struct {
	client               *client.Client
	execInspector        *client.Client
	execInspectTransport *http.Transport
}

// New creates an Engine adapter for host and verifies that the daemon is
// reachable while negotiating the SDK API version.
func New(ctx context.Context, host string) (*Adapter, error) {
	if ctx == nil {
		return nil, errors.New("docker: context must not be nil")
	}
	if host == "" {
		return nil, errors.New("docker: host must not be empty")
	}

	adapter, err := newEngineAdapter(host)
	if err != nil {
		return nil, fmt.Errorf("docker: create client: %w", err)
	}

	if _, err := adapter.client.Ping(ctx, client.PingOptions{NegotiateAPIVersion: true}); err != nil {
		_ = adapter.Close()
		return nil, fmt.Errorf("docker: negotiate API version: %w", err)
	}
	if _, err := adapter.client.ServerVersion(ctx, client.ServerVersionOptions{}); err != nil {
		_ = adapter.Close()
		return nil, fmt.Errorf("docker: query server version: %w", err)
	}

	return adapter, nil
}

func newEngineAdapter(host string) (*Adapter, error) {
	hostURL, err := client.ParseHostURL(host)
	if err != nil {
		return nil, err
	}
	// The primary SDK client must retain its native transport: ExecAttach
	// uses that transport's context-aware dialer before the HTTP upgrade.
	primary, err := client.New(client.WithHost(host))
	if err != nil {
		return nil, err
	}

	// Only the auxiliary SDK client observes ExecInspect response bodies.
	transport := &http.Transport{}
	if err := sockets.ConfigureTransport(transport, hostURL.Scheme, hostURL.Host); err != nil {
		return nil, errors.Join(err, primary.Close())
	}
	inspector, err := client.New(client.WithHost(host), client.WithHTTPClient(&http.Client{
		Transport:     execInspectTransport{transport},
		CheckRedirect: client.CheckRedirect,
	}))
	if err != nil {
		return nil, errors.Join(err, primary.Close())
	}
	return &Adapter{client: primary, execInspector: inspector, execInspectTransport: transport}, nil
}

// Close releases resources owned by both SDK clients.
func (a *Adapter) Close() error {
	if a == nil || a.client == nil {
		return nil
	}
	if a.execInspectTransport != nil {
		// The SDK does not close the bare transport beneath a wrapper.
		a.execInspectTransport.CloseIdleConnections()
	}
	if a.execInspector != nil {
		return errors.Join(a.client.Close(), a.execInspector.Close())
	}
	return a.client.Close()
}

// Ping verifies connectivity and returns the daemon API version reported by
// the SDK's ping response. The SDK retains the negotiated version internally.
func (a *Adapter) Ping(ctx context.Context) (string, error) {
	if ctx == nil {
		return "", errors.New("docker: context must not be nil")
	}
	if a == nil || a.client == nil {
		return "", errors.New("docker: adapter is not initialized")
	}

	result, err := a.client.Ping(ctx, client.PingOptions{NegotiateAPIVersion: true})
	if err != nil {
		return "", fmt.Errorf("docker: ping: %w", err)
	}
	return result.APIVersion, nil
}

func (a *Adapter) EnsureNetwork(ctx context.Context, name string) (Network, error) {
	if err := a.validate(ctx); err != nil {
		return Network{}, err
	}
	inspected, err := a.client.NetworkInspect(ctx, name, client.NetworkInspectOptions{})
	if err == nil {
		return Network{ID: inspected.Network.ID, Name: inspected.Network.Name}, nil
	}
	if !cerrdefs.IsNotFound(err) {
		return Network{}, fmt.Errorf("docker: inspect network %q: %w", name, err)
	}
	created, err := a.client.NetworkCreate(ctx, name, client.NetworkCreateOptions{Driver: "bridge", Scope: "local"})
	if err != nil {
		return Network{}, fmt.Errorf("docker: create network %q: %w", name, err)
	}
	return Network{ID: created.ID, Name: name}, nil
}

func (a *Adapter) InspectNetwork(ctx context.Context, name string) (Network, error) {
	if err := a.validate(ctx); err != nil {
		return Network{}, err
	}
	inspected, err := a.client.NetworkInspect(ctx, name, client.NetworkInspectOptions{})
	if err != nil {
		return Network{}, fmt.Errorf("docker: inspect network %q: %w", name, err)
	}
	return Network{ID: inspected.Network.ID, Name: inspected.Network.Name}, nil
}

func (a *Adapter) RemoveNetwork(ctx context.Context, id string) error {
	if err := a.validate(ctx); err != nil {
		return err
	}
	if _, err := a.client.NetworkRemove(ctx, id, client.NetworkRemoveOptions{}); err != nil {
		return fmt.Errorf("docker: remove network %q: %w", id, err)
	}
	return nil
}

func (a *Adapter) Build(ctx context.Context, spec BuildSpec) (domain.Artifact, error) {
	if err := a.validate(ctx); err != nil {
		return domain.Artifact{}, err
	}
	if spec.Context == nil {
		return domain.Artifact{}, errors.New("docker: build context must not be nil")
	}
	result, err := a.client.ImageBuild(ctx, readerOnly{Reader: spec.Context}, client.ImageBuildOptions{
		Tags:        []string{spec.Tag},
		Dockerfile:  spec.Dockerfile,
		Labels:      spec.Labels,
		Remove:      true,
		ForceRemove: true,
	})
	if err != nil {
		return domain.Artifact{}, fmt.Errorf("docker: build image %q: %w", spec.Tag, err)
	}
	if result.Body == nil {
		return domain.Artifact{}, errors.New("docker: build returned nil response body")
	}

	frameErr, decodeErr := drainBuildStream(result.Body)
	if decodeErr != nil {
		return domain.Artifact{}, fmt.Errorf("docker: read build response: %w", decodeErr)
	}
	if frameErr != nil {
		return domain.Artifact{}, frameErr
	}

	inspected, err := a.client.ImageInspect(ctx, spec.Tag)
	if err != nil {
		return domain.Artifact{}, fmt.Errorf("docker: inspect built image %q: %w", spec.Tag, err)
	}
	digestValue, err := validSHA256(inspected.ID)
	if err != nil {
		return domain.Artifact{}, fmt.Errorf("docker: inspect built image %q: %w", spec.Tag, err)
	}
	return domain.Artifact{ImageTag: spec.Tag, ImageSHA256: digestValue}, nil
}

func (a *Adapter) InspectImage(ctx context.Context, tag string) (domain.Artifact, error) {
	if err := a.validate(ctx); err != nil {
		return domain.Artifact{}, err
	}
	inspected, err := a.client.ImageInspect(ctx, tag)
	if err != nil {
		return domain.Artifact{}, fmt.Errorf("docker: inspect image %q: %w", tag, err)
	}
	digestValue, err := validSHA256(inspected.ID)
	if err != nil {
		return domain.Artifact{}, fmt.Errorf("docker: inspect image %q: %w", tag, err)
	}
	return domain.Artifact{ImageTag: tag, ImageSHA256: digestValue}, nil
}

const (
	labelService   = "deploypulse.service"
	labelDeployID  = "deploypulse.deploy_id"
	labelSlot      = "deploypulse.slot"
	labelVersion   = "deploypulse.version"
	labelImageHash = "deploypulse.image_sha256"
)

func (a *Adapter) Create(ctx context.Context, spec ContainerSpec) (Container, error) {
	if err := a.validate(ctx); err != nil {
		return Container{}, err
	}
	image, err := validSHA256(spec.ImageSHA256)
	if err != nil {
		return Container{}, fmt.Errorf("docker: create container: %w", err)
	}
	if spec.NetworkID == "" {
		return Container{}, errors.New("docker: network ID is required")
	}
	labels := map[string]string{
		labelService: spec.Identity.Service, labelDeployID: spec.Identity.DeployID,
		labelSlot: string(spec.Identity.Slot), labelVersion: spec.Identity.Version,
		labelImageHash: spec.ImageSHA256,
	}
	env := make([]string, 0, len(spec.Environment))
	for _, key := range slices.Sorted(maps.Keys(spec.Environment)) {
		env = append(env, key+"="+spec.Environment[key])
	}
	var ports network.PortSet
	if spec.Port != 0 {
		port, err := network.ParsePort(strconv.Itoa(spec.Port) + "/tcp")
		if err != nil {
			return Container{}, fmt.Errorf("docker: create container: %w", err)
		}
		ports = network.PortSet{port: {}}
	}
	result, err := a.client.ContainerCreate(ctx, client.ContainerCreateOptions{
		Config:           &container.Config{Image: image, Env: env, Labels: labels, ExposedPorts: ports},
		HostConfig:       &container.HostConfig{NetworkMode: container.NetworkMode(spec.NetworkID), Resources: container.Resources{Memory: spec.MemoryBytes, MemorySwap: spec.MemorySwapBytes}},
		NetworkingConfig: &network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{spec.NetworkID: {}}},
	})
	if err != nil {
		return Container{}, fmt.Errorf("docker: create container: %w", err)
	}
	return Container{ID: result.ID, Identity: spec.Identity, ImageSHA256: spec.ImageSHA256}, nil
}

func (a *Adapter) Start(ctx context.Context, id string) error {
	if err := a.validate(ctx); err != nil {
		return err
	}
	if _, err := a.client.ContainerStart(ctx, id, client.ContainerStartOptions{}); err != nil {
		return fmt.Errorf("docker: start container %q: %w", id, err)
	}
	return nil
}

func (a *Adapter) Inspect(ctx context.Context, id string) (Container, error) {
	if err := a.validate(ctx); err != nil {
		return Container{}, err
	}
	result, err := a.client.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		return Container{}, fmt.Errorf("docker: inspect container %q: %w", id, err)
	}
	if err := validateInspectState(result.Raw); err != nil {
		return Container{}, fmt.Errorf("docker: inspect container %q: %w", id, err)
	}
	return mapInspect(result.Container)
}

func (a *Adapter) ListManaged(ctx context.Context, service string) ([]Container, error) {
	if err := a.validate(ctx); err != nil {
		return nil, err
	}
	result, err := a.client.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: make(client.Filters).Add("label", labelService+"="+service)})
	if err != nil {
		return nil, fmt.Errorf("docker: list managed containers: %w", err)
	}
	containers := make([]Container, 0, len(result.Items))
	for _, item := range result.Items {
		mapped, err := a.Inspect(ctx, item.ID)
		if err != nil {
			return nil, err
		}
		if mapped.Identity.Service != service {
			return nil, fmt.Errorf("docker: container %q service ownership mismatch", item.ID)
		}
		containers = append(containers, mapped)
	}
	return containers, nil
}

func (a *Adapter) SignalTERM(ctx context.Context, id string) error {
	if err := a.validate(ctx); err != nil {
		return err
	}
	if _, err := a.client.ContainerKill(ctx, id, client.ContainerKillOptions{Signal: "SIGTERM"}); err != nil {
		return fmt.Errorf("docker: signal TERM to container %q: %w", id, err)
	}
	return nil
}

func (a *Adapter) WaitExited(ctx context.Context, id string) (int, error) {
	if err := a.validate(ctx); err != nil {
		return 0, err
	}
	wait := a.client.ContainerWait(ctx, id, client.ContainerWaitOptions{Condition: container.WaitConditionNotRunning})
	select {
	case result := <-wait.Result:
		if result.Error != nil {
			return 0, fmt.Errorf("docker: wait container %q: %s", id, result.Error.Message)
		}
		return int(result.StatusCode), nil
	case err := <-wait.Error:
		if err == nil {
			return 0, errors.New("docker: wait returned nil error")
		}
		return 0, fmt.Errorf("docker: wait container %q: %w", id, err)
	}
}

func (a *Adapter) Remove(ctx context.Context, id, deployID string) error {
	if err := a.validate(ctx); err != nil {
		return err
	}
	inspected, err := a.client.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		return fmt.Errorf("docker: inspect container %q for removal: %w", id, err)
	}
	if inspected.Container.State == nil {
		return fmt.Errorf("docker: container %q state unavailable for removal", id)
	}
	if inspected.Container.State.Running {
		return fmt.Errorf("docker: refuse removal of running container %q", id)
	}
	if !ownsContainer(inspected.Container, deployID) {
		return fmt.Errorf("docker: container %q ownership mismatch", id)
	}
	if _, err := a.client.ContainerRemove(ctx, inspected.Container.ID, client.ContainerRemoveOptions{}); err != nil {
		return fmt.Errorf("docker: remove container %q: %w", id, err)
	}
	return nil
}

func (a *Adapter) Exec(ctx context.Context, id string, command []string) (ExecResult, error) {
	if err := a.validate(ctx); err != nil {
		return ExecResult{}, err
	}
	created, err := a.client.ExecCreate(ctx, id, client.ExecCreateOptions{Cmd: command, TTY: false, AttachStdout: true, AttachStderr: true})
	if err != nil {
		return ExecResult{}, fmt.Errorf("docker: create exec: %w", err)
	}
	attached, err := a.client.ExecAttach(ctx, created.ID, client.ExecAttachOptions{TTY: false})
	if err != nil {
		return ExecResult{}, fmt.Errorf("docker: attach exec: %w", err)
	}
	defer attached.Close()
	stop := context.AfterFunc(ctx, attached.Close)
	defer stop()
	var out, errOut bytes.Buffer
	var frames execFrameBoundary
	_, err = stdcopy.StdCopy(&out, &errOut, io.TeeReader(attached.Reader, &frames))
	if ctx.Err() != nil {
		return ExecResult{}, fmt.Errorf("docker: read exec output: %w", ctx.Err())
	}
	if err != nil {
		return ExecResult{}, fmt.Errorf("docker: read exec output: %w", err)
	}
	if frames.headerBytes != 0 || frames.payloadLeft != 0 {
		return ExecResult{}, fmt.Errorf("docker: read exec output: %w", io.ErrUnexpectedEOF)
	}
	var raw bytes.Buffer
	inspectCtx := context.WithValue(ctx, execInspectCaptureKey{}, &raw)
	inspected, err := a.execInspector.ExecInspect(inspectCtx, created.ID, client.ExecInspectOptions{})
	if err != nil {
		return ExecResult{}, fmt.Errorf("docker: inspect exec: %w", err)
	}
	var facts struct {
		Running  *bool
		ExitCode *int
	}
	if err := json.Unmarshal(raw.Bytes(), &facts); err != nil {
		return ExecResult{}, fmt.Errorf("docker: inspect exec %q: %w: decode state: %w", created.ID, domain.ErrEvidenceUnavailable, err)
	}
	if inspected.Running || facts.Running == nil || facts.ExitCode == nil {
		return ExecResult{}, fmt.Errorf("docker: inspect exec %q: %w: exit not confirmed", created.ID, domain.ErrEvidenceUnavailable)
	}
	return ExecResult{ExitCode: inspected.ExitCode, Stdout: out.Bytes(), Stderr: errOut.Bytes()}, nil
}

func (a *Adapter) Logs(ctx context.Context, id string, tail int) (io.ReadCloser, error) {
	if err := a.validate(ctx); err != nil {
		return nil, err
	}
	if tail < 0 || tail > 200 {
		return nil, fmt.Errorf("docker: logs tail must be between 0 and 200, got %d", tail)
	}
	result, err := a.client.ContainerLogs(ctx, id, client.ContainerLogsOptions{
		ShowStdout: true,
		ShowStderr: true,
		Tail:       strconv.Itoa(tail),
	})
	if err != nil {
		return nil, fmt.Errorf("docker: logs container %q: %w", id, err)
	}
	return result, nil
}

func (a *Adapter) Stats(ctx context.Context, id string) (Stats, error) {
	if err := a.validate(ctx); err != nil {
		return Stats{}, err
	}
	result, err := a.client.ContainerStats(ctx, id, client.ContainerStatsOptions{Stream: false})
	if err != nil {
		return Stats{}, fmt.Errorf("docker: stats container %q: %w", id, err)
	}
	if result.Body == nil {
		return Stats{}, fmt.Errorf("docker: stats container %q: %w: nil response body", id, domain.ErrEvidenceUnavailable)
	}
	defer result.Body.Close()

	var response struct {
		Read     *time.Time `json:"read"`
		CPUStats *struct {
			CPUUsage *struct {
				TotalUsage *uint64 `json:"total_usage"`
			} `json:"cpu_usage"`
		} `json:"cpu_stats"`
		MemoryStats *struct {
			Usage *uint64 `json:"usage"`
		} `json:"memory_stats"`
	}
	if err := json.NewDecoder(result.Body).Decode(&response); err != nil {
		return Stats{}, fmt.Errorf("docker: stats container %q: %w: decode response: %w", id, domain.ErrEvidenceUnavailable, err)
	}
	missing := make([]string, 0, 3)
	if response.Read == nil {
		missing = append(missing, "read")
	}
	if response.CPUStats == nil || response.CPUStats.CPUUsage == nil || response.CPUStats.CPUUsage.TotalUsage == nil {
		missing = append(missing, "cpu_stats.cpu_usage.total_usage")
	}
	if response.MemoryStats == nil || response.MemoryStats.Usage == nil {
		missing = append(missing, "memory_stats.usage")
	}
	if len(missing) > 0 {
		return Stats{}, fmt.Errorf("docker: stats container %q: %w: absent or null facts: %s", id, domain.ErrEvidenceUnavailable, strings.Join(missing, ", "))
	}
	return Stats{ReadAt: *response.Read, CPUUsageNS: *response.CPUStats.CPUUsage.TotalUsage, MemoryBytes: *response.MemoryStats.Usage}, nil
}

func (a *Adapter) Events(ctx context.Context, since time.Time) (EventStream, error) {
	if err := a.validate(ctx); err != nil {
		return nil, err
	}
	options := client.EventsListOptions{Filters: make(client.Filters).Add("type", string(events.ContainerEventType))}
	if !since.IsZero() {
		options.Since = since.UTC().Format(time.RFC3339Nano)
	}
	streamCtx, cancel := context.WithCancel(ctx)
	result := a.client.Events(streamCtx, options)
	return &eventStream{
		cancel:   cancel,
		messages: result.Messages,
		errs:     result.Err,
	}, nil
}

type eventStream struct {
	mu       sync.Mutex
	cancel   context.CancelFunc
	messages <-chan events.Message
	errs     <-chan error
	terminal error
}

func (s *eventStream) Next(ctx context.Context) (Event, error) {
	if ctx == nil {
		return Event{}, errors.New("docker: event stream context must not be nil")
	}
	select {
	case message, ok := <-s.messages:
		if !ok {
			return s.finish(io.EOF)
		}
		return mapEvent(message), nil
	case err, ok := <-s.errs:
		if !ok {
			return s.finish(io.EOF)
		}
		if err == nil {
			err = io.EOF
		}
		return s.finish(err)
	case <-ctx.Done():
		return Event{}, ctx.Err()
	}
}

func (s *eventStream) finish(err error) (Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.terminal == nil {
		s.terminal = err
	}
	return Event{}, s.terminal
}

func (s *eventStream) Close() error {
	s.mu.Lock()
	terminal := s.terminal
	s.mu.Unlock()
	if s.cancel != nil {
		s.cancel()
	}
	var streamErr error
	for err := range s.errs {
		if streamErr == nil && err != nil {
			streamErr = err
		}
	}
	if terminal == nil {
		terminal = streamErr
		if terminal == nil {
			terminal = io.EOF
		}
	}
	s.mu.Lock()
	s.terminal = terminal
	s.mu.Unlock()
	return terminal
}

func mapEvent(message events.Message) Event {
	at := time.Unix(0, message.TimeNano)
	if message.TimeNano == 0 {
		at = time.Unix(message.Time, 0)
	}
	return Event{ContainerID: message.Actor.ID, Action: string(message.Action), At: at, Labels: maps.Clone(message.Actor.Attributes)}
}

type execInspectCaptureKey struct{}

type execInspectBody struct {
	io.Reader
	io.Closer
}

type execInspectTransport struct{ base *http.Transport }

// ExecInspectResult normalizes a null exit code to zero. Capture the wire
// response only for this call as the SDK reads it, retaining SDK body ownership.
func (t execInspectTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err == nil && resp.StatusCode == http.StatusOK && resp.Body != nil {
		if dst, ok := req.Context().Value(execInspectCaptureKey{}).(*bytes.Buffer); ok {
			resp.Body = execInspectBody{Reader: io.TeeReader(resp.Body, dst), Closer: resp.Body}
		}
	}
	return resp, err
}

// stdcopy treats EOF mid-frame as a clean stream end. Track only the framing
// boundary; stdcopy still decodes and routes all output.
type execFrameBoundary struct {
	header      [8]byte
	headerBytes int
	payloadLeft uint32
}

func (f *execFrameBoundary) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		if f.payloadLeft != 0 {
			size := min(uint64(f.payloadLeft), uint64(len(p)))
			f.payloadLeft -= uint32(size)
			p = p[size:]
			continue
		}
		size := copy(f.header[f.headerBytes:], p)
		f.headerBytes += size
		p = p[size:]
		if f.headerBytes == len(f.header) {
			f.payloadLeft = binary.BigEndian.Uint32(f.header[4:])
			f.headerBytes = 0
		}
	}
	return n, nil
}

func validateInspectState(raw json.RawMessage) error {
	var facts struct {
		State *struct {
			Running   *bool
			OOMKilled *bool
			Pid       *int
			ExitCode  *int
		}
	}
	if err := json.Unmarshal(raw, &facts); err != nil {
		return fmt.Errorf("%w: decode State: %w", domain.ErrEvidenceUnavailable, err)
	}
	if facts.State == nil {
		return fmt.Errorf("%w: absent or null State", domain.ErrEvidenceUnavailable)
	}
	var missing []string
	if facts.State.Running == nil {
		missing = append(missing, "Running")
	}
	if facts.State.OOMKilled == nil {
		missing = append(missing, "OOMKilled")
	}
	if facts.State.Pid == nil {
		missing = append(missing, "Pid")
	}
	if facts.State.ExitCode == nil {
		missing = append(missing, "ExitCode")
	}
	if len(missing) > 0 {
		return fmt.Errorf("%w: absent or null State fields: %s", domain.ErrEvidenceUnavailable, strings.Join(missing, ", "))
	}
	return nil
}

func mapInspect(value container.InspectResponse) (Container, error) {
	result := Container{ID: value.ID, ImageSHA256: value.Image}
	if value.Config != nil {
		result.Identity = identityFromLabels(value.Config.Labels)
	}
	if value.State != nil {
		result.Running, result.OOMKilled, result.PID, result.ExitCode = value.State.Running, value.State.OOMKilled, value.State.Pid, value.State.ExitCode
		if result.PID > 0 {
			path, err := readCgroupPath(result.PID)
			if err != nil {
				return Container{}, fmt.Errorf("docker: container %q cgroup path unavailable: %w", value.ID, err)
			}
			result.CgroupPath = path
		}
	}
	if value.NetworkSettings != nil {
		mode := ""
		if value.HostConfig != nil {
			mode = string(value.HostConfig.NetworkMode)
		}
		result.Address = endpointAddress(value.NetworkSettings.Networks, mode)
	}
	return result, nil
}

func endpointAddress(endpoints map[string]*network.EndpointSettings, mode string) string {
	if endpoint, ok := endpoints[mode]; mode != "" && ok {
		if endpoint != nil && endpoint.IPAddress.IsValid() && !endpoint.IPAddress.IsUnspecified() {
			return endpoint.IPAddress.String()
		}
		return ""
	}
	for _, name := range slices.Sorted(maps.Keys(endpoints)) {
		endpoint := endpoints[name]
		if endpoint != nil && (mode == "" || mode == endpoint.NetworkID) &&
			endpoint.IPAddress.IsValid() && !endpoint.IPAddress.IsUnspecified() {
			return endpoint.IPAddress.String()
		}
	}
	return ""
}

func readCgroupPath(pid int) (string, error) {
	path := "/proc/" + strconv.Itoa(pid) + "/cgroup"
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		if group, ok := strings.CutPrefix(line, "0::"); ok && strings.HasPrefix(group, "/") {
			return group, nil
		}
	}
	return "", fmt.Errorf("%s has no cgroup v2 path", path)
}

func identityFromLabels(labels map[string]string) domain.Identity {
	return domain.Identity{Service: labels[labelService], DeployID: labels[labelDeployID], Version: labels[labelVersion], Slot: domain.Slot(labels[labelSlot])}
}

func ownsContainer(value container.InspectResponse, deployID string) bool {
	if value.Config == nil || value.ID == "" {
		return false
	}
	labels := value.Config.Labels
	identity := identityFromLabels(labels)
	_, err := validSHA256(value.Image)
	return deployID != "" && identity.DeployID == deployID && identity.Service != "" &&
		identity.Version != "" && (identity.Slot == domain.Blue || identity.Slot == domain.Green) &&
		err == nil && labels[labelImageHash] == value.Image
}

func (a *Adapter) validate(ctx context.Context) error {
	if ctx == nil {
		return errors.New("docker: context must not be nil")
	}
	if a == nil || a.client == nil {
		return errors.New("docker: adapter is not initialized")
	}
	return nil
}

type readerOnly struct {
	io.Reader
}

func validSHA256(value string) (string, error) {
	parsed, err := digest.Parse(value)
	if err != nil || parsed.Algorithm() != digest.SHA256 {
		return "", fmt.Errorf("invalid image digest %q", value)
	}
	return parsed.String(), nil
}

func drainBuildStream(body io.ReadCloser) (frameErr, decodeErr error) {
	decoder := json.NewDecoder(body)
	for {
		var frame struct {
			Error       string            `json:"error"`
			ErrorDetail *jsonstream.Error `json:"errorDetail"`
		}
		if err := decoder.Decode(&frame); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			decodeErr = err
			break
		}
		if (frame.Error != "" || frame.ErrorDetail != nil) && frameErr == nil {
			message := frame.Error
			if frame.ErrorDetail != nil && frame.ErrorDetail.Message != "" {
				if message != "" {
					message += ": "
				}
				message += frame.ErrorDetail.Message
			}
			frameErr = fmt.Errorf("docker: image build failed: %s", message)
		}
	}
	if err := body.Close(); err != nil && frameErr == nil && decodeErr == nil {
		decodeErr = err
	}
	return frameErr, decodeErr
}
