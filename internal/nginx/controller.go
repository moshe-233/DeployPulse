package nginx

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/moshe-233/DeployPulse/internal/docker"
	"github.com/moshe-233/DeployPulse/internal/domain"
)

type Options struct {
	HostConfigDir      string
	ContainerConfigDir string
	NginxContainer     string
	TrafficURL         string
	StopTimeout        time.Duration
	DrainTimeout       time.Duration
	PollInterval       time.Duration
	HTTPClient         *http.Client
}

type controller struct {
	engine docker.Engine
	opts   Options
	gate   chan struct{}
}

var writers sync.Map

type change struct {
	controller *controller
	service    string
	closed     bool
	mu         sync.Mutex
	prepared   map[string]Candidate
	validated  map[string]string
}

type manifest struct {
	Service             string   `json:"service"`
	CandidatePath       string   `json:"candidate_path"`
	BackupPath          string   `json:"backup_path"`
	SHA256              string   `json:"sha256"`
	Revision            string   `json:"revision"`
	PreviousRevision    string   `json:"previous_revision"`
	OldWorkerGeneration string   `json:"old_worker_generation"`
	Upstream            Upstream `json:"upstream"`
}

type trafficResponse struct {
	Service  string      `json:"service"`
	DeployID string      `json:"deploy_id"`
	Version  string      `json:"version"`
	Slot     domain.Slot `json:"slot"`
}

func New(engine docker.Engine, options Options) (Controller, error) {
	if engine == nil {
		return nil, errors.New("nginx: engine is nil")
	}
	if options.HostConfigDir == "" || options.ContainerConfigDir == "" || options.NginxContainer == "" || options.TrafficURL == "" {
		return nil, errors.New("nginx: host config directory, container config directory, nginx container and traffic URL are required")
	}
	root, err := filepath.Abs(options.HostConfigDir)
	if err != nil {
		return nil, fmt.Errorf("nginx: resolve host config directory: %w", err)
	}
	options.HostConfigDir = filepath.Clean(root)
	if options.StopTimeout == 0 {
		options.StopTimeout = 20 * time.Second
	}
	if options.DrainTimeout <= 0 {
		options.DrainTimeout = 15 * time.Second
	}
	if options.PollInterval <= 0 {
		options.PollInterval = 250 * time.Millisecond
	}
	if options.HTTPClient == nil {
		options.HTTPClient = &http.Client{Timeout: 5 * time.Second}
	}
	if err := os.MkdirAll(options.HostConfigDir, 0o755); err != nil {
		return nil, fmt.Errorf("nginx: create host config directory: %w", err)
	}
	gateAny, _ := writers.LoadOrStore(options.HostConfigDir, make(chan struct{}, 1))
	gate := gateAny.(chan struct{})
	return &controller{engine: engine, opts: options, gate: gate}, nil
}

func (c *controller) BeginChange(ctx context.Context, service string) (Change, error) {
	if err := contextErr(ctx); err != nil {
		return nil, err
	}
	if err := validateService(service); err != nil {
		return nil, err
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case c.gate <- struct{}{}:
	}
	return &change{controller: c, service: service, prepared: make(map[string]Candidate), validated: make(map[string]string)}, nil
}

func (c *controller) ObserveTraffic(ctx context.Context, service string) (Traffic, error) {
	if err := contextErr(ctx); err != nil {
		return Traffic{}, err
	}
	if err := validateService(service); err != nil {
		return Traffic{}, err
	}
	probe, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var observed Traffic
	for range 3 {
		req, err := http.NewRequestWithContext(probe, http.MethodGet, c.opts.TrafficURL, nil)
		if err != nil {
			return Traffic{}, err
		}
		if req.URL.Path == "" || req.URL.Path == "/" {
			req.URL.Path = "/api/ping"
			req.URL.RawPath = ""
		}
		req.Host = service
		req.Close = true
		resp, err := c.opts.HTTPClient.Do(req)
		if err != nil {
			return Traffic{}, err
		}
		var payload trafficResponse
		err = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&payload)
		resp.Body.Close()
		if err != nil || (resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusInternalServerError) {
			return Traffic{}, fmt.Errorf("nginx: traffic probe HTTP %d: %v", resp.StatusCode, err)
		}
		header := resp.Header.Get("X-DeployPulse-Deploy-ID")
		if payload.DeployID != "" && header != "" && header != payload.DeployID {
			return Traffic{}, errors.New("nginx: conflicting response identities")
		}
		if header != "" {
			payload.DeployID = header
		}
		id := domain.Identity{Service: payload.Service, DeployID: payload.DeployID, Version: payload.Version, Slot: payload.Slot}
		if id.Service != service || !validID(id) || observed.Requests > 0 && observed.Identity != id {
			return Traffic{}, errors.New("nginx: mixed or unknown traffic identity")
		}
		observed.Identity = id
		observed.Requests++
		observed.ObservedAt = time.Now().UTC()
	}
	return observed, nil
}

func (c *controller) Drain(ctx context.Context, upstream Upstream) (DrainResult, error) {
	if err := contextErr(ctx); err != nil {
		return DrainResult{}, err
	}
	if err := validateUpstream(upstream); err != nil {
		return DrainResult{}, err
	}
	m, err := c.readManifest(upstream.Identity.Service)
	if err != nil {
		return DrainResult{}, err
	}
	backup, err := os.ReadFile(m.BackupPath)
	if err != nil {
		return DrainResult{}, err
	}
	previous, err := parseRoutes(backup)
	if err != nil || digest(backup) != m.PreviousRevision || previous[m.Service] != upstream {
		return DrainResult{}, errors.New("nginx: missing drain ownership")
	}
	if m.OldWorkerGeneration == "" {
		return DrainResult{}, errors.New("nginx: worker generation unavailable")
	}
	old := strings.Fields(m.OldWorkerGeneration)
	timed, cancel := context.WithTimeout(ctx, c.opts.DrainTimeout)
	defer cancel()
	var last DrainResult
	for {
		state, err := c.engine.Inspect(timed, upstream.ContainerID)
		if err == nil && (state.ID != upstream.ContainerID || state.Identity != upstream.Identity) {
			return last, errors.New("nginx: drain ownership mismatch")
		}
		if err == nil && !state.Running {
			return DrainResult{Completed: true}, nil
		}
		if err == nil {
			last.InFlight, err = c.readInFlight(timed, upstream)
		}
		if err == nil {
			var current string
			current, err = c.workers(timed)
			last.OldWorkersAlive = slices.ContainsFunc(strings.Fields(current), func(pid string) bool { return slices.Contains(old, pid) })
		}
		if err != nil && timed.Err() == nil {
			return last, err
		}
		if timed.Err() == nil && last.InFlight == 0 && !last.OldWorkersAlive {
			stop, done := context.WithTimeout(ctx, c.opts.StopTimeout)
			defer done()
			if err := c.engine.SignalTERM(stop, state.ID); err != nil {
				return last, err
			}
			if _, err := c.engine.WaitExited(stop, state.ID); err != nil {
				return last, err
			}
			last.Completed = true
			return last, nil
		}
		select {
		case <-timed.Done():
			return last, ctx.Err()
		case <-time.After(c.opts.PollInterval):
		}
	}
}
func (c *controller) ReadActive(ctx context.Context, service string) (Upstream, error) {
	if err := ctx.Err(); err != nil {
		return Upstream{}, err
	}
	data, err := os.ReadFile(c.livePath())
	if err != nil {
		return Upstream{}, err
	}
	routes, err := parseRoutes(data)
	if err != nil {
		return Upstream{}, err
	}
	up, ok := routes[service]
	if !ok {
		return Upstream{}, domain.ErrNotFound
	}
	return up, nil
}

func (c *controller) RecoverChange(ctx context.Context, service string) (Candidate, error) {
	if err := contextErr(ctx); err != nil {
		return Candidate{}, err
	}
	m, err := c.readManifest(service)
	if err != nil {
		return Candidate{}, err
	}
	return candidateFromManifest(m), nil
}

func (ch *change) Prepare(ctx context.Context, upstream Upstream) (Candidate, error) {
	if err := ch.checkOpen(ctx); err != nil {
		return Candidate{}, err
	}
	if upstream.Identity.Service != ch.service {
		return Candidate{}, fmt.Errorf("nginx: upstream service %q does not match change service %q", upstream.Identity.Service, ch.service)
	}
	if err := validateUpstream(upstream); err != nil {
		return Candidate{}, err
	}
	livePath := ch.controller.livePath()
	live, err := os.ReadFile(livePath)
	if err != nil {
		return Candidate{}, fmt.Errorf("nginx: read live config: %w", err)
	}
	previous := digest(live)
	routes, err := parseRoutes(live)
	if err != nil {
		return Candidate{}, err
	}
	routes[ch.service] = upstream
	candidateData := renderConfig(routes)
	revision := digest(candidateData)
	candidatePath := filepath.Join(ch.controller.opts.HostConfigDir, "nginx.conf.candidate-"+ch.service+"-"+upstream.Identity.DeployID)
	backupPath := filepath.Join(ch.controller.opts.HostConfigDir, "nginx.conf.backup-"+ch.service)
	if err := atomicWriteFile(candidatePath, candidateData, 0o644); err != nil {
		return Candidate{}, fmt.Errorf("nginx: write candidate: %w", err)
	}
	if err := atomicWriteFile(backupPath, live, 0o644); err != nil {
		return Candidate{}, fmt.Errorf("nginx: write backup: %w", err)
	}
	candidate := Candidate{Path: candidatePath, BackupPath: backupPath, SHA256: revision, Upstream: upstream, Revision: revision, PreviousRevision: previous}
	if err := ch.controller.writeManifest(manifestFromCandidate(candidate)); err != nil {
		return Candidate{}, err
	}
	ch.mu.Lock()
	ch.prepared[candidateKey(candidate)] = candidate
	ch.mu.Unlock()
	return candidate, nil
}

func (ch *change) Validate(ctx context.Context, candidate Candidate) error {
	if err := ch.checkOpen(ctx); err != nil {
		return err
	}
	if err := ch.validateCandidate(candidate); err != nil {
		return err
	}
	ch.mu.Lock()
	prepared := ch.prepared[candidateKey(candidate)]
	delete(ch.validated, candidateKey(candidate))
	ch.mu.Unlock()
	if prepared != candidate {
		return errors.New("nginx: not the prepared candidate")
	}
	data, err := os.ReadFile(candidate.Path)
	if err != nil {
		return err
	}
	if digest(data) != candidate.SHA256 {
		return errors.New("nginx: candidate digest mismatch")
	}
	result, err := ch.controller.engine.Exec(ctx, ch.controller.opts.NginxContainer, []string{"nginx", "-t", "-c", ch.controller.containerPath(candidate.Path)})
	if err != nil {
		return fmt.Errorf("nginx: validate candidate: %w", err)
	}
	if result.ExitCode != 0 {
		return fmt.Errorf("nginx: candidate validation failed: %s", strings.TrimSpace(string(result.Stderr)))
	}
	ch.mu.Lock()
	ch.validated[candidateKey(candidate)] = candidate.SHA256
	ch.mu.Unlock()
	return nil
}

func (ch *change) Activate(ctx context.Context, candidate Candidate) error {
	if err := ch.checkOpen(ctx); err != nil {
		return err
	}
	if err := ch.validateCandidate(candidate); err != nil {
		return err
	}
	ch.mu.Lock()
	validated, ok := ch.validated[candidateKey(candidate)]
	ch.mu.Unlock()
	if !ok || validated != candidate.SHA256 {
		return errors.New("nginx: candidate was not validated")
	}
	data, err := os.ReadFile(candidate.Path)
	if err != nil {
		return fmt.Errorf("nginx: read candidate: %w", err)
	}
	if digest(data) != candidate.SHA256 {
		return errors.New("nginx: candidate changed after validation")
	}
	live, err := os.ReadFile(ch.controller.livePath())
	if err != nil {
		return err
	}
	if digest(live) != candidate.PreviousRevision {
		return errors.New("nginx: live revision changed")
	}
	generation, err := ch.controller.workers(ctx)
	if err != nil {
		return err
	}
	candidate.OldWorkerGeneration = generation
	if err := ch.controller.writeManifest(manifestFromCandidate(candidate)); err != nil {
		return err
	}
	if err := syncRename(candidate.Path, ch.controller.livePath()); err != nil {
		return fmt.Errorf("nginx: activate candidate: %w", err)
	}
	result, err := ch.controller.engine.Exec(ctx, ch.controller.opts.NginxContainer, []string{"nginx", "-s", "reload", "-c", filepath.Join(ch.controller.opts.ContainerConfigDir, "nginx.conf")})
	if err != nil {
		return fmt.Errorf("nginx: reload: %w", err)
	}
	if result.ExitCode != 0 {
		return fmt.Errorf("nginx: reload failed: %s", strings.TrimSpace(string(result.Stderr)))
	}
	return nil
}

func (ch *change) Restore(ctx context.Context, candidate Candidate) error {
	if err := ch.checkOpen(ctx); err != nil {
		return err
	}
	if err := ch.validateCandidate(candidate); err != nil {
		return err
	}
	stored, err := ch.controller.readManifest(ch.service)
	if err != nil {
		return err
	}
	if stored.Revision != candidate.Revision || stored.PreviousRevision != candidate.PreviousRevision || stored.BackupPath != candidate.BackupPath {
		return errors.New("nginx: stale restore candidate")
	}
	backup, err := os.ReadFile(candidate.BackupPath)
	if err != nil {
		return err
	}
	live, err := os.ReadFile(ch.controller.livePath())
	if err != nil {
		return err
	}
	if digest(backup) != candidate.PreviousRevision || digest(live) != candidate.Revision && digest(live) != candidate.PreviousRevision {
		return errors.New("nginx: stale live config or corrupt backup")
	}
	if err := atomicWriteFile(ch.controller.livePath(), backup, 0644); err != nil {
		return err
	}
	result, err := ch.controller.engine.Exec(ctx, ch.controller.opts.NginxContainer, []string{"nginx", "-s", "reload", "-c", filepath.Join(ch.controller.opts.ContainerConfigDir, "nginx.conf")})
	if err != nil {
		return fmt.Errorf("nginx: restore reload: %w", err)
	}
	if result.ExitCode != 0 {
		return fmt.Errorf("nginx: restore reload failed: %s", strings.TrimSpace(string(result.Stderr)))
	}
	return nil
}

func (ch *change) Close() error {
	ch.mu.Lock()
	if ch.closed {
		ch.mu.Unlock()
		return nil
	}
	ch.closed = true
	ch.mu.Unlock()
	<-ch.controller.gate
	return nil
}

func (ch *change) checkOpen(ctx context.Context) error {
	if err := contextErr(ctx); err != nil {
		return err
	}
	ch.mu.Lock()
	closed := ch.closed
	ch.mu.Unlock()
	if closed {
		return errors.New("nginx: change is closed")
	}
	return nil
}

func (ch *change) validateCandidate(candidate Candidate) error {
	if candidate.Upstream.Identity.Service != ch.service {
		return errors.New("nginx: candidate service mismatch")
	}
	if err := validateUpstream(candidate.Upstream); err != nil {
		return err
	}
	if filepath.Clean(candidate.Path) != filepath.Clean(filepath.Join(ch.controller.opts.HostConfigDir, "nginx.conf.candidate-"+ch.service+"-"+candidate.Upstream.Identity.DeployID)) {
		return errors.New("nginx: candidate path is outside controlled directory")
	}
	if filepath.Clean(candidate.BackupPath) != filepath.Clean(filepath.Join(ch.controller.opts.HostConfigDir, "nginx.conf.backup-"+ch.service)) {
		return errors.New("nginx: backup path is outside controlled directory")
	}
	if candidate.Revision == "" || candidate.PreviousRevision == "" {
		return errors.New("nginx: candidate revision is required")
	}
	return nil
}

func (c *controller) livePath() string { return filepath.Join(c.opts.HostConfigDir, "nginx.conf") }
func (c *controller) manifestPath(service string) string {
	return filepath.Join(c.opts.HostConfigDir, "nginx.conf.manifest-"+service+".json")
}
func (c *controller) containerPath(hostPath string) string {
	return filepath.Join(c.opts.ContainerConfigDir, filepath.Base(hostPath))
}

func (c *controller) writeManifest(m manifest) error {
	data, err := json.Marshal(m)
	if err != nil {
		return fmt.Errorf("nginx: marshal manifest: %w", err)
	}
	if err := atomicWriteFile(c.manifestPath(m.Service), append(data, '\n'), 0o644); err != nil {
		return fmt.Errorf("nginx: write manifest: %w", err)
	}
	return nil
}

func (c *controller) readManifest(service string) (manifest, error) {
	if err := validateService(service); err != nil {
		return manifest{}, err
	}
	data, err := os.ReadFile(c.manifestPath(service))
	if err != nil {
		return manifest{}, fmt.Errorf("nginx: read manifest: %w", err)
	}
	var m manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return manifest{}, fmt.Errorf("nginx: decode manifest: %w", err)
	}
	if m.Service != service {
		return manifest{}, errors.New("nginx: manifest service mismatch")
	}
	return m, nil
}

func manifestFromCandidate(c Candidate) manifest {
	return manifest{Service: c.Upstream.Identity.Service, CandidatePath: c.Path, BackupPath: c.BackupPath, SHA256: c.SHA256, Revision: c.Revision, PreviousRevision: c.PreviousRevision, OldWorkerGeneration: c.OldWorkerGeneration, Upstream: c.Upstream}
}
func candidateFromManifest(m manifest) Candidate {
	return Candidate{Path: m.CandidatePath, BackupPath: m.BackupPath, SHA256: m.SHA256, Revision: m.Revision, PreviousRevision: m.PreviousRevision, OldWorkerGeneration: m.OldWorkerGeneration, Upstream: m.Upstream}
}
func candidateKey(c Candidate) string { return c.Path + "\x00" + c.Revision }

func (c *controller) readInFlight(ctx context.Context, upstream Upstream) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+upstream.Address+"/metrics", nil)
	if err != nil {
		return 0, err
	}
	resp, err := c.opts.HTTPClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return 0, fmt.Errorf("metrics HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "http_in_flight_requests" {
			value, err := strconv.ParseInt(fields[1], 10, 64)
			if err != nil || value < 0 {
				return 0, fmt.Errorf("nginx: invalid in-flight metric %q", strings.TrimSpace(line))
			}
			return value, nil
		}
	}
	return 0, errors.New("nginx: in-flight metric unavailable")
}

// Identify master children by PID and kernel start time. Include draining generations.
const workerProbe = `set -eu
master=$(cat /tmp/nginx.pid)
children=$(cat /proc/$master/task/$master/children)
for pid in $children; do
  if test -r /proc/$pid/stat; then awk '{print $1 ":" $22}' /proc/$pid/stat; fi
done`

func (c *controller) workers(ctx context.Context) (string, error) {
	r, err := c.engine.Exec(ctx, c.opts.NginxContainer, []string{"sh", "-c", workerProbe})
	if err != nil {
		return "", err
	}
	v := strings.TrimSpace(string(r.Stdout))
	if r.ExitCode != 0 || v == "" {
		return "", fmt.Errorf("nginx: worker generation unavailable: %s", r.Stderr)
	}
	return v, nil
}

const routePrefix = "# deploypulse-route "

func parseRoutes(data []byte) (map[string]Upstream, error) {
	routes := map[string]Upstream{}
	for _, line := range strings.Split(string(data), "\n") {
		if raw, ok := strings.CutPrefix(line, routePrefix); ok {
			var u Upstream
			if err := json.Unmarshal([]byte(raw), &u); err != nil {
				return nil, err
			}
			if err := validateUpstream(u); err != nil {
				return nil, err
			}
			if _, dup := routes[u.Identity.Service]; dup {
				return nil, errors.New("nginx: duplicate route")
			}
			routes[u.Identity.Service] = u
		}
	}
	return routes, nil
}
func renderConfig(routes map[string]Upstream) []byte {
	var b strings.Builder
	b.WriteString(`worker_processes auto;
pid /tmp/nginx.pid;
events { worker_connections 1024; }
http {
 include /etc/nginx/mime.types;
 include /etc/nginx/deploypulse/proxy.conf;
 access_log /dev/stdout;
 error_log /dev/stderr warn;
 server {
  listen 80 default_server;
  server_name _;
  location = /readyz { return 200 "ready\n"; }
  location = /api/ping { default_type application/json; return 503 '{"status":"unconfigured"}'; }
  location / { default_type text/plain; return 503 "DeployPulse Nginx runtime is unconfigured\n"; }
 }
`)
	for _, service := range slices.Sorted(maps.Keys(routes)) {
		u := routes[service]
		raw, _ := json.Marshal(u)
		fmt.Fprintf(&b, "%s%s\n# deploy_id=%s version=%s slot=%s\n", routePrefix, raw, u.Identity.DeployID, u.Identity.Version, u.Identity.Slot)
		fmt.Fprintf(&b, ` server {
  listen 80;
  server_name %s;
  location = /readyz { return 200 "ready\n"; }
  location / {
   proxy_hide_header X-DeployPulse-Deploy-ID;
   add_header X-DeployPulse-Deploy-ID %s always;
   proxy_pass http://%s;
  }
 }
`, service, u.Identity.DeployID, u.Address)
	}
	b.WriteString("}\n")
	return []byte(b.String())
}

func syncRename(source, target string) error {
	file, err := os.Open(source)
	if err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(source, target); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(target))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func atomicWriteFile(path string, data []byte, mode os.FileMode) error {
	parent := filepath.Dir(path)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	file, err := os.CreateTemp(parent, ".deploypulse-nginx-*")
	if err != nil {
		return err
	}
	temp := file.Name()
	keep := false
	defer func() {
		_ = file.Close()
		if !keep {
			_ = os.Remove(temp)
		}
	}()
	if err := file.Chmod(mode); err != nil {
		return err
	}
	if _, err := file.Write(data); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(temp, path); err != nil {
		return err
	}
	keep = true
	dir, err := os.Open(parent)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

var serviceRE = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
var tokenRE = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)

func validID(i domain.Identity) bool {
	return serviceRE.MatchString(i.Service) && tokenRE.MatchString(i.DeployID) && tokenRE.MatchString(i.Version) && (i.Slot == domain.Blue || i.Slot == domain.Green)
}
func validateService(s string) error {
	if !serviceRE.MatchString(s) {
		return errors.New("nginx: invalid service")
	}
	return nil
}
func validateUpstream(u Upstream) error {
	ap, err := netip.ParseAddrPort(u.Address)
	if !validID(u.Identity) || !tokenRE.MatchString(u.ContainerID) || err != nil || !ap.Addr().Is4() || ap.Port() == 0 {
		return errors.New("nginx: invalid upstream")
	}
	return nil
}
func contextErr(ctx context.Context) error {
	if ctx == nil {
		return errors.New("nginx: context is nil")
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
		return nil
	}
}
