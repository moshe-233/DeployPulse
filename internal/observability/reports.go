package observability

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/moshe-233/DeployPulse/internal/domain"
)

const (
	canonicalReportSchemaVersion = 1
	tcpViewContainerNetNS        = "container_network_namespace"
)

var (
	reportIDPattern   = regexp.MustCompile(`^r_[0-9a-f]{32}$`)
	servicePattern    = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
	deployIDPattern   = regexp.MustCompile(`^d_[0-9a-f]{32}$`)
	versionPattern    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	reportPathPattern = regexp.MustCompile(`^reports/r_[0-9a-f]{32}$`)
	reportPathMutexes sync.Map
)

type reporter struct {
	root  string
	hooks reportHooks
}

type reportHooks struct {
	syncFile func(*os.File) error
	rename   func(string, string) error
	syncDir  func(string) error
}

type canonicalReport struct {
	SchemaVersion  int                                `json:"schema_version"`
	ID             string                             `json:"id"`
	Identity       canonicalIdentity                  `json:"identity"`
	TriggerSource  domain.Source                      `json:"trigger_source"`
	DedupKey       string                             `json:"dedup_key"`
	Summary        string                             `json:"summary"`
	CreatedAt      time.Time                          `json:"created_at"`
	EventReceived  time.Time                          `json:"event_received_at"`
	EventStarted   time.Time                          `json:"event_started_at"`
	Phase          string                             `json:"phase"`
	Inspect        canonicalReading[canonicalInspect] `json:"inspect"`
	Logs           canonicalReading[[]string]         `json:"logs"`
	CurrentCgroup  canonicalReading[canonicalCgroup]  `json:"current_cgroup"`
	Samples        canonicalSamples                   `json:"samples"`
	Traffic        canonicalTraffic                   `json:"traffic"`
	TCPView        string                             `json:"tcp_view"`
	ReportBasePath string                             `json:"report_base_path"`
}

type canonicalIdentity struct {
	Service  string      `json:"service"`
	DeployID string      `json:"deploy_id"`
	Version  string      `json:"version"`
	Slot     domain.Slot `json:"slot"`
}

type canonicalReading[T any] struct {
	Status            string `json:"status"`
	Value             *T     `json:"value,omitempty"`
	UnavailableReason string `json:"unavailable_reason,omitempty"`
}

type canonicalInspect struct {
	OOMKilled   *bool  `json:"oom_killed"`
	ExitCode    *int   `json:"exit_code"`
	ContainerID string `json:"container_id"`
}

type canonicalCgroup struct {
	MemoryEvents      *map[string]uint64 `json:"memory_events"`
	MemoryEventsLocal *map[string]uint64 `json:"memory_events_local"`
}

type canonicalTCP struct {
	Established *uint64 `json:"established"`
}

type canonicalMemoryLimit struct {
	Unlimited bool    `json:"unlimited"`
	Bytes     *uint64 `json:"bytes,omitempty"`
}

type canonicalFrame struct {
	At                time.Time                              `json:"at"`
	CPUUsageNS        canonicalReading[uint64]               `json:"cpu_usage_ns"`
	MemoryBytes       canonicalReading[uint64]               `json:"memory_bytes"`
	SwapBytes         canonicalReading[uint64]               `json:"swap_bytes"`
	FDCount           canonicalReading[uint64]               `json:"fd_count"`
	TCPNetNS          canonicalReading[canonicalTCP]         `json:"tcp_netns"`
	MemoryEvents      canonicalReading[map[string]uint64]    `json:"memory_events"`
	MemoryEventsLocal canonicalReading[map[string]uint64]    `json:"memory_events_local"`
	MemoryLimit       canonicalReading[canonicalMemoryLimit] `json:"memory_limit"`
}

type canonicalSamples struct {
	SampleIntervalMS  int              `json:"sample_interval_ms"`
	FramesCaptured    int              `json:"frames_captured"`
	LastSampleAt      *time.Time       `json:"last_sample_at"`
	UnavailableReason *string          `json:"unavailable_reason"`
	Frames            []canonicalFrame `json:"frames"`
}

type canonicalTraffic struct {
	Observed   bool     `json:"traffic_observed"`
	P99Seconds *float64 `json:"p99_seconds"`
}

func NewReporter(root string) Reports {
	reporter := &reporter{root: root}
	reporter.resetHooks()
	return reporter
}

func (r *reporter) Persist(ctx context.Context, evidence Evidence) (domain.Incident, error) {
	if err := contextError(ctx); err != nil {
		return domain.Incident{}, err
	}
	canonical, err := canonicalizeEvidence(evidence)
	if err != nil {
		return domain.Incident{}, err
	}
	basePath, err := r.resolveReportBase(canonical.ReportBasePath)
	if err != nil {
		return domain.Incident{}, err
	}
	jsonPath := basePath + ".json"
	markdownPath := basePath + ".md"
	mutex := reportMutex(jsonPath)
	mutex.Lock()
	defer mutex.Unlock()

	data, err := marshalCanonical(canonical)
	if err != nil {
		return domain.Incident{}, err
	}
	if err := r.publishCanonicalJSON(jsonPath, data); err != nil {
		return domain.Incident{}, err
	}
	durableJSON, err := os.ReadFile(jsonPath)
	if err != nil {
		return domain.Incident{}, fmt.Errorf("read canonical report: %w", err)
	}
	decoded, err := decodeCanonical(durableJSON)
	if err != nil {
		return domain.Incident{}, fmt.Errorf("validate canonical report: %w", err)
	}
	markdown, err := renderMarkdown(decoded)
	if err != nil {
		return domain.Incident{}, err
	}
	if err := r.publishDerived(markdownPath, markdown); err != nil {
		return domain.Incident{}, err
	}
	return incidentFromCanonical(decoded), nil
}

func (r *reporter) Recover(ctx context.Context, incidentID string) (domain.Incident, error) {
	if err := contextError(ctx); err != nil {
		return domain.Incident{}, err
	}
	if !reportIDPattern.MatchString(incidentID) {
		return domain.Incident{}, fmt.Errorf("invalid incident id %q", incidentID)
	}
	basePath, err := r.resolveReportBase("reports/" + incidentID)
	if err != nil {
		return domain.Incident{}, err
	}
	jsonPath := basePath + ".json"
	markdownPath := basePath + ".md"
	mutex := reportMutex(jsonPath)
	mutex.Lock()
	defer mutex.Unlock()

	data, err := os.ReadFile(jsonPath)
	if err != nil {
		return domain.Incident{}, fmt.Errorf("read canonical report: %w", err)
	}
	canonical, err := decodeCanonical(data)
	if err != nil {
		return domain.Incident{}, fmt.Errorf("validate canonical report: %w", err)
	}
	if canonical.ID != incidentID {
		return domain.Incident{}, fmt.Errorf("canonical incident id %q does not match %q", canonical.ID, incidentID)
	}
	markdown, err := renderMarkdown(canonical)
	if err != nil {
		return domain.Incident{}, err
	}
	if err := r.publishDerived(markdownPath, markdown); err != nil {
		return domain.Incident{}, err
	}
	return incidentFromCanonical(canonical), nil
}

func (r *reporter) publishCanonicalJSON(path string, data []byte) error {
	existing, err := os.ReadFile(path)
	switch {
	case err == nil:
		if !bytes.Equal(existing, data) {
			return fmt.Errorf("canonical report digest mismatch: existing=%s expected=%s", digest(existing), digest(data))
		}
		return nil
	case !errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("read existing canonical report: %w", err)
	}
	return r.atomicWrite(path, data, false)
}

func (r *reporter) publishDerived(path string, data []byte) error {
	return r.atomicWrite(path, data, true)
}

func (r *reporter) atomicWrite(path string, data []byte, replace bool) error {
	parent := filepath.Dir(path)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return fmt.Errorf("create report directory: %w", err)
	}
	if !replace {
		if _, err := os.Stat(path); err == nil {
			return nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("inspect report path: %w", err)
		}
	}
	file, err := os.CreateTemp(parent, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("create report temporary file: %w", err)
	}
	tempPath := file.Name()
	renamed := false
	defer func() {
		_ = file.Close()
		if !renamed {
			_ = os.Remove(tempPath)
		}
	}()
	if err := file.Chmod(0o600); err != nil {
		return fmt.Errorf("set report temporary permissions: %w", err)
	}
	if _, err := file.Write(data); err != nil {
		return fmt.Errorf("write report temporary file: %w", err)
	}
	if err := r.hooks.syncFile(file); err != nil {
		return fmt.Errorf("sync report temporary file: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close report temporary file: %w", err)
	}
	if !replace {
		if _, err := os.Stat(path); err == nil {
			return nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("inspect report path before rename: %w", err)
		}
	}
	if err := r.hooks.rename(tempPath, path); err != nil {
		return fmt.Errorf("rename report file: %w", err)
	}
	renamed = true
	if err := r.hooks.syncDir(parent); err != nil {
		return fmt.Errorf("sync report directory: %w", err)
	}
	return nil
}

func (r *reporter) resolveReportBase(base string) (string, error) {
	if base == "" || filepath.IsAbs(base) || strings.HasSuffix(base, ".json") || strings.HasSuffix(base, ".md") {
		return "", fmt.Errorf("invalid report base path %q", base)
	}
	clean := filepath.Clean(base)
	if clean != base || strings.ContainsRune(base, 0) || !reportPathPattern.MatchString(filepath.ToSlash(base)) {
		return "", fmt.Errorf("invalid report base path %q", base)
	}
	root, err := filepath.Abs(r.root)
	if err != nil {
		return "", fmt.Errorf("resolve report root: %w", err)
	}
	info, err := os.Stat(root)
	if err != nil {
		return "", fmt.Errorf("stat report root: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("report root is not a directory")
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", fmt.Errorf("resolve report root symlinks: %w", err)
	}
	fullPath := filepath.Join(root, filepath.FromSlash(base))
	parent := filepath.Dir(fullPath)
	existing, err := existingDirectory(parent)
	if err != nil {
		return "", err
	}
	realExisting, err := filepath.EvalSymlinks(existing)
	if err != nil {
		return "", fmt.Errorf("resolve report parent symlinks: %w", err)
	}
	relative, err := filepath.Rel(realRoot, realExisting)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("report path escapes root")
	}
	return fullPath, nil
}

func existingDirectory(path string) (string, error) {
	for {
		info, err := os.Stat(path)
		if err == nil {
			if !info.IsDir() {
				return "", fmt.Errorf("report parent %q is not a directory", path)
			}
			return path, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("stat report parent %q: %w", path, err)
		}
		next := filepath.Dir(path)
		if next == path {
			return "", fmt.Errorf("report parent does not have an existing ancestor")
		}
		path = next
	}
}

func canonicalizeEvidence(evidence Evidence) (canonicalReport, error) {
	incident := evidence.Incident
	if !reportIDPattern.MatchString(incident.ID) {
		return canonicalReport{}, fmt.Errorf("invalid incident id %q", incident.ID)
	}
	if err := validateIdentity(incident.Identity); err != nil {
		return canonicalReport{}, err
	}
	if !validSource(incident.Source) {
		return canonicalReport{}, fmt.Errorf("invalid report source %q", incident.Source)
	}
	if incident.DedupKey == "" || incident.Summary == "" {
		return canonicalReport{}, errors.New("dedup key and summary are required")
	}
	if incident.CreatedAt.IsZero() || evidence.Event.StartsAt.IsZero() || evidence.Event.ReceivedAt.IsZero() {
		return canonicalReport{}, errors.New("incident and event timestamps are required")
	}
	if err := validatePhase(evidence.Phase); err != nil {
		return canonicalReport{}, err
	}
	if evidence.Frozen.Identity != incident.Identity {
		return canonicalReport{}, errors.New("frozen identity does not match incident identity")
	}
	if evidence.Event.Identity != (domain.Identity{}) && evidence.Event.Identity != incident.Identity {
		return canonicalReport{}, errors.New("event identity does not match incident identity")
	}
	if evidence.Frozen.SampleInterval < minSampleInterval || evidence.Frozen.SampleInterval > maxSampleInterval {
		return canonicalReport{}, errors.New("sample interval outside contract bounds")
	}
	if evidence.Frozen.FramesCaptured != len(evidence.Frozen.Frames) {
		return canonicalReport{}, errors.New("frames_captured does not match frames length")
	}
	if evidence.Frozen.FramesCaptured == 0 {
		if evidence.Frozen.LastSampleAt != nil || evidence.Frozen.UnavailableReason == "" {
			return canonicalReport{}, errors.New("zero-frame evidence requires null last sample and a reason")
		}
	} else if evidence.Frozen.LastSampleAt != nil && evidence.Frozen.LastSampleAt.IsZero() {
		return canonicalReport{}, errors.New("last sample timestamp is invalid")
	}
	if evidence.Traffic.P99Seconds != nil && (math.IsNaN(*evidence.Traffic.P99Seconds) || math.IsInf(*evidence.Traffic.P99Seconds, 0) || *evidence.Traffic.P99Seconds < 0) {
		return canonicalReport{}, errors.New("traffic p99 must be finite and non-negative")
	}
	if evidence.Logs.Status == "available" && evidence.Logs.Value != nil && len(*evidence.Logs.Value) > 200 {
		return canonicalReport{}, errors.New("logs exceed 200 lines")
	}
	if incident.ReportBasePath != "reports/"+incident.ID {
		return canonicalReport{}, fmt.Errorf("report base path must be reports/%s", incident.ID)
	}

	inspect, err := mapRawReading(evidence.Inspect, func(raw json.RawMessage) (canonicalInspect, error) {
		return decodeInspect(raw)
	})
	if err != nil {
		return canonicalReport{}, fmt.Errorf("inspect evidence: %w", err)
	}
	logs, err := mapLogs(evidence.Logs)
	if err != nil {
		return canonicalReport{}, fmt.Errorf("logs evidence: %w", err)
	}
	cgroup, err := mapRawReading(evidence.CurrentCgroup, decodeCgroup)
	if err != nil {
		return canonicalReport{}, fmt.Errorf("cgroup evidence: %w", err)
	}
	frames, err := mapFrames(evidence.Frozen.Frames)
	if err != nil {
		return canonicalReport{}, err
	}
	if incident.Source == domain.DockerOOM {
		if inspect.Status != "available" || inspect.Value == nil || inspect.Value.OOMKilled == nil || !*inspect.Value.OOMKilled {
			return canonicalReport{}, errors.New("docker_oom requires available OOMKilled=true Inspect evidence")
		}
	}
	unavailableReason := evidence.Frozen.UnavailableReason
	var reason *string
	if unavailableReason != "" {
		reason = &unavailableReason
	}
	lastSampleAt := copyTime(evidence.Frozen.LastSampleAt)
	p99 := evidence.Traffic.P99Seconds
	if !evidence.Traffic.Observed {
		p99 = nil
	}
	return canonicalReport{
		SchemaVersion: canonicalReportSchemaVersion,
		ID:            incident.ID,
		Identity: canonicalIdentity{
			Service:  incident.Identity.Service,
			DeployID: incident.Identity.DeployID,
			Version:  incident.Identity.Version,
			Slot:     incident.Identity.Slot,
		},
		TriggerSource: incident.Source,
		DedupKey:      incident.DedupKey,
		Summary:       incident.Summary,
		CreatedAt:     incident.CreatedAt.UTC(),
		EventReceived: evidence.Event.ReceivedAt.UTC(),
		EventStarted:  evidence.Event.StartsAt.UTC(),
		Phase:         evidence.Phase,
		Inspect:       inspect,
		Logs:          logs,
		CurrentCgroup: cgroup,
		Samples: canonicalSamples{
			SampleIntervalMS:  int(evidence.Frozen.SampleInterval / time.Millisecond),
			FramesCaptured:    evidence.Frozen.FramesCaptured,
			LastSampleAt:      lastSampleAt,
			UnavailableReason: reason,
			Frames:            frames,
		},
		Traffic:        canonicalTraffic{Observed: evidence.Traffic.Observed, P99Seconds: p99},
		TCPView:        tcpViewContainerNetNS,
		ReportBasePath: incident.ReportBasePath,
	}, nil
}

func mapFrames(frames []Snapshot) ([]canonicalFrame, error) {
	result := make([]canonicalFrame, 0, len(frames))
	for index, frame := range frames {
		if frame.At.IsZero() {
			return nil, fmt.Errorf("frame %d has zero timestamp", index)
		}
		cpu, err := mapReading(frame.CPUUsageNS, func(value uint64) (uint64, error) { return value, nil })
		if err != nil {
			return nil, fmt.Errorf("frame %d cpu usage: %w", index, err)
		}
		memory, err := mapReading(frame.MemoryBytes, func(value uint64) (uint64, error) { return value, nil })
		if err != nil {
			return nil, fmt.Errorf("frame %d memory: %w", index, err)
		}
		swap, err := mapReading(frame.SwapBytes, func(value uint64) (uint64, error) { return value, nil })
		if err != nil {
			return nil, fmt.Errorf("frame %d swap: %w", index, err)
		}
		fdCount, err := mapReading(frame.FDCount, func(value uint64) (uint64, error) { return value, nil })
		if err != nil {
			return nil, fmt.Errorf("frame %d fd count: %w", index, err)
		}
		tcp, err := mapRawReading(frame.TCPNetNS, decodeTCP)
		if err != nil {
			return nil, fmt.Errorf("frame %d tcp netns: %w", index, err)
		}
		events, err := mapReading(frame.MemoryEvents, func(value map[string]uint64) (map[string]uint64, error) {
			return copyCounters(value), nil
		})
		if err != nil {
			return nil, fmt.Errorf("frame %d memory events: %w", index, err)
		}
		localEvents, err := mapReading(frame.MemoryEventsLocal, func(value map[string]uint64) (map[string]uint64, error) {
			return copyCounters(value), nil
		})
		if err != nil {
			return nil, fmt.Errorf("frame %d local memory events: %w", index, err)
		}
		limit, err := mapReading(frame.MemoryLimit, func(value MemoryLimit) (canonicalMemoryLimit, error) {
			if value.Unlimited {
				if value.Bytes != nil {
					return canonicalMemoryLimit{}, errors.New("unlimited memory limit must not include bytes")
				}
				return canonicalMemoryLimit{Unlimited: true}, nil
			}
			if value.Bytes == nil {
				return canonicalMemoryLimit{}, errors.New("finite memory limit requires bytes")
			}
			bytes := *value.Bytes
			return canonicalMemoryLimit{Bytes: &bytes}, nil
		})
		if err != nil {
			return nil, fmt.Errorf("frame %d memory limit: %w", index, err)
		}
		result = append(result, canonicalFrame{
			At:                frame.At.UTC(),
			CPUUsageNS:        cpu,
			MemoryBytes:       memory,
			SwapBytes:         swap,
			FDCount:           fdCount,
			TCPNetNS:          tcp,
			MemoryEvents:      events,
			MemoryEventsLocal: localEvents,
			MemoryLimit:       limit,
		})
	}
	return result, nil
}

func mapLogs(reading Reading[[]string]) (canonicalReading[[]string], error) {
	return mapReading(reading, func(value []string) ([]string, error) {
		if value == nil {
			return nil, errors.New("available logs must contain an array")
		}
		if len(value) > 200 {
			return nil, errors.New("logs exceed 200 lines")
		}
		return append([]string(nil), value...), nil
	})
}

func mapRawReading[T any](reading Reading[json.RawMessage], decode func(json.RawMessage) (T, error)) (canonicalReading[T], error) {
	return mapReading(reading, decode)
}

func mapReading[T any, U any](reading Reading[T], convert func(T) (U, error)) (canonicalReading[U], error) {
	switch reading.Status {
	case "available":
		if reading.Value == nil {
			return canonicalReading[U]{}, errors.New("available reading has no value")
		}
		value, err := convert(*reading.Value)
		if err != nil {
			return canonicalReading[U]{}, err
		}
		return canonicalReading[U]{Status: "available", Value: &value}, nil
	case "unavailable":
		if reading.Value != nil {
			return canonicalReading[U]{}, errors.New("unavailable reading contains a value")
		}
		if reading.UnavailableReason == "" {
			return canonicalReading[U]{}, errors.New("unavailable reading has no reason")
		}
		return canonicalReading[U]{Status: "unavailable", UnavailableReason: reading.UnavailableReason}, nil
	default:
		return canonicalReading[U]{}, fmt.Errorf("invalid reading status %q", reading.Status)
	}
}

func decodeInspect(raw json.RawMessage) (canonicalInspect, error) {
	var value canonicalInspect
	if err := decodeStrict(raw, &value); err != nil {
		return canonicalInspect{}, err
	}
	if value.ContainerID == "" || value.OOMKilled == nil || value.ExitCode == nil {
		return canonicalInspect{}, errors.New("inspect required fields are missing")
	}
	return value, nil
}

func decodeTCP(raw json.RawMessage) (canonicalTCP, error) {
	var value struct {
		Established *uint64 `json:"established"`
	}
	if err := decodeStrict(raw, &value); err != nil {
		return canonicalTCP{}, err
	}
	if value.Established == nil {
		return canonicalTCP{}, errors.New("tcp established is required")
	}
	return canonicalTCP{Established: value.Established}, nil
}

func decodeCgroup(raw json.RawMessage) (canonicalCgroup, error) {
	var value struct {
		MemoryEvents      *map[string]uint64 `json:"memory_events"`
		MemoryEventsLocal *map[string]uint64 `json:"memory_events_local"`
	}
	if err := decodeStrict(raw, &value); err != nil {
		return canonicalCgroup{}, err
	}
	if value.MemoryEvents == nil || value.MemoryEventsLocal == nil {
		return canonicalCgroup{}, errors.New("both cgroup event views are required")
	}
	return canonicalCgroup{
		MemoryEvents:      pointer(copyCounters(*value.MemoryEvents)),
		MemoryEventsLocal: pointer(copyCounters(*value.MemoryEventsLocal)),
	}, nil
}

func decodeStrict[T any](raw []byte, target *T) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("multiple JSON values")
		}
		return err
	}
	return nil
}

func marshalCanonical(value canonicalReport) ([]byte, error) {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal canonical report: %w", err)
	}
	return append(data, '\n'), nil
}

func decodeCanonical(data []byte) (canonicalReport, error) {
	var value canonicalReport
	if err := decodeStrict(data, &value); err != nil {
		return canonicalReport{}, err
	}
	if err := validateCanonical(value); err != nil {
		return canonicalReport{}, err
	}
	return value, nil
}

func validateCanonical(value canonicalReport) error {
	if value.SchemaVersion != canonicalReportSchemaVersion {
		return errors.New("unsupported report schema version")
	}
	if !reportIDPattern.MatchString(value.ID) {
		return errors.New("invalid canonical incident id")
	}
	if err := validateIdentity(domain.Identity{
		Service:  value.Identity.Service,
		DeployID: value.Identity.DeployID,
		Version:  value.Identity.Version,
		Slot:     value.Identity.Slot,
	}); err != nil {
		return err
	}
	if !validSource(value.TriggerSource) || value.DedupKey == "" || value.Summary == "" {
		return errors.New("canonical report identity fields are incomplete")
	}
	if value.CreatedAt.IsZero() || value.EventReceived.IsZero() || value.EventStarted.IsZero() {
		return errors.New("canonical report timestamps are incomplete")
	}
	if err := validatePhase(value.Phase); err != nil {
		return err
	}
	if err := validateCanonicalReading(value.Inspect); err != nil {
		return fmt.Errorf("canonical inspect: %w", err)
	}
	if value.Inspect.Status == "available" {
		if value.Inspect.Value.ContainerID == "" || value.Inspect.Value.OOMKilled == nil || value.Inspect.Value.ExitCode == nil {
			return errors.New("canonical inspect required fields are missing")
		}
	}
	if err := validateCanonicalReading(value.Logs); err != nil {
		return fmt.Errorf("canonical logs: %w", err)
	}
	if value.Logs.Status == "available" && (value.Logs.Value == nil || len(*value.Logs.Value) > 200) {
		return errors.New("canonical logs are invalid")
	}
	if err := validateCanonicalReading(value.CurrentCgroup); err != nil {
		return fmt.Errorf("canonical cgroup: %w", err)
	}
	if value.CurrentCgroup.Status == "available" {
		if value.CurrentCgroup.Value.MemoryEvents == nil || value.CurrentCgroup.Value.MemoryEventsLocal == nil {
			return errors.New("canonical cgroup event views are incomplete")
		}
	}
	if value.Samples.SampleIntervalMS < 200 || value.Samples.SampleIntervalMS > 5000 {
		return errors.New("canonical sample interval is invalid")
	}
	if value.Samples.FramesCaptured != len(value.Samples.Frames) {
		return errors.New("canonical frame count does not match frames")
	}
	if value.Samples.FramesCaptured == 0 {
		if value.Samples.LastSampleAt != nil || value.Samples.UnavailableReason == nil || *value.Samples.UnavailableReason == "" {
			return errors.New("canonical zero-frame sample metadata is invalid")
		}
	}
	for index, frame := range value.Samples.Frames {
		if frame.At.IsZero() {
			return fmt.Errorf("canonical frame %d has no timestamp", index)
		}
		if err := validateCanonicalReading(frame.CPUUsageNS); err != nil {
			return fmt.Errorf("canonical frame %d cpu: %w", index, err)
		}
		if err := validateCanonicalReading(frame.MemoryBytes); err != nil {
			return fmt.Errorf("canonical frame %d memory: %w", index, err)
		}
		if err := validateCanonicalReading(frame.SwapBytes); err != nil {
			return fmt.Errorf("canonical frame %d swap: %w", index, err)
		}
		if err := validateCanonicalReading(frame.FDCount); err != nil {
			return fmt.Errorf("canonical frame %d fd: %w", index, err)
		}
		if err := validateCanonicalReading(frame.TCPNetNS); err != nil {
			return fmt.Errorf("canonical frame %d tcp: %w", index, err)
		}
		if frame.TCPNetNS.Status == "available" && frame.TCPNetNS.Value.Established == nil {
			return fmt.Errorf("canonical frame %d tcp established is missing", index)
		}
		if err := validateCanonicalReading(frame.MemoryEvents); err != nil {
			return fmt.Errorf("canonical frame %d events: %w", index, err)
		}
		if frame.MemoryEvents.Status == "available" && frame.MemoryEvents.Value == nil {
			return fmt.Errorf("canonical frame %d memory events are missing", index)
		}
		if err := validateCanonicalReading(frame.MemoryEventsLocal); err != nil {
			return fmt.Errorf("canonical frame %d local events: %w", index, err)
		}
		if frame.MemoryEventsLocal.Status == "available" && frame.MemoryEventsLocal.Value == nil {
			return fmt.Errorf("canonical frame %d local memory events are missing", index)
		}
		if err := validateCanonicalReading(frame.MemoryLimit); err != nil {
			return fmt.Errorf("canonical frame %d limit: %w", index, err)
		}
		if frame.MemoryLimit.Status == "available" {
			if frame.MemoryLimit.Value.Unlimited && frame.MemoryLimit.Value.Bytes != nil {
				return fmt.Errorf("canonical frame %d unlimited limit has bytes", index)
			}
			if !frame.MemoryLimit.Value.Unlimited && frame.MemoryLimit.Value.Bytes == nil {
				return fmt.Errorf("canonical frame %d finite limit has no bytes", index)
			}
		}
	}
	if value.Traffic.Observed && value.Traffic.P99Seconds != nil &&
		(math.IsNaN(*value.Traffic.P99Seconds) || math.IsInf(*value.Traffic.P99Seconds, 0) || *value.Traffic.P99Seconds < 0) {
		return errors.New("canonical traffic p99 is invalid")
	}
	if !value.Traffic.Observed && value.Traffic.P99Seconds != nil {
		return errors.New("canonical unobserved traffic has a p99 value")
	}
	if value.TCPView != tcpViewContainerNetNS {
		return errors.New("canonical tcp view is invalid")
	}
	if value.ReportBasePath != "reports/"+value.ID || !reportPathPattern.MatchString(value.ReportBasePath) {
		return errors.New("canonical report base path is invalid")
	}
	if value.TriggerSource == domain.DockerOOM &&
		(value.Inspect.Status != "available" || value.Inspect.Value == nil || value.Inspect.Value.OOMKilled == nil || !*value.Inspect.Value.OOMKilled) {
		return errors.New("canonical docker_oom report lacks OOMKilled proof")
	}
	if value.Samples.UnavailableReason != nil && *value.Samples.UnavailableReason == "" {
		return errors.New("canonical sample unavailable reason is empty")
	}
	return nil
}

func validateCanonicalReading[T any](reading canonicalReading[T]) error {
	switch reading.Status {
	case "available":
		if reading.Value == nil || reading.UnavailableReason != "" {
			return errors.New("available reading is malformed")
		}
	case "unavailable":
		if reading.Value != nil || reading.UnavailableReason == "" {
			return errors.New("unavailable reading is malformed")
		}
	default:
		return fmt.Errorf("invalid reading status %q", reading.Status)
	}
	return nil
}

func renderMarkdown(value canonicalReport) ([]byte, error) {
	data, err := marshalCanonical(value)
	if err != nil {
		return nil, err
	}
	var builder strings.Builder
	fmt.Fprintf(&builder, "# DeployPulse incident %s\n\n", value.ID)
	fmt.Fprintf(&builder, "- Source: `%s`\n", value.TriggerSource)
	fmt.Fprintf(&builder, "- Phase: `%s`\n", value.Phase)
	fmt.Fprintf(&builder, "- Identity: `%s` / `%s` / `%s` / `%s`\n", value.Identity.Service, value.Identity.DeployID, value.Identity.Version, value.Identity.Slot)
	fmt.Fprintf(&builder, "- Summary: %s\n\n", value.Summary)
	builder.WriteString("## Canonical JSON\n\n```json\n")
	builder.Write(data)
	builder.WriteString("```\n")
	return []byte(builder.String()), nil
}

func incidentFromCanonical(value canonicalReport) domain.Incident {
	return domain.Incident{
		ID: value.ID,
		Identity: domain.Identity{
			Service:  value.Identity.Service,
			DeployID: value.Identity.DeployID,
			Version:  value.Identity.Version,
			Slot:     value.Identity.Slot,
		},
		Source:         value.TriggerSource,
		DedupKey:       value.DedupKey,
		Summary:        value.Summary,
		ReportBasePath: value.ReportBasePath,
		CreatedAt:      value.CreatedAt,
	}
}

func validateIdentity(identity domain.Identity) error {
	if !servicePattern.MatchString(identity.Service) {
		return fmt.Errorf("invalid service %q", identity.Service)
	}
	if !deployIDPattern.MatchString(identity.DeployID) {
		return fmt.Errorf("invalid deploy id %q", identity.DeployID)
	}
	if !versionPattern.MatchString(identity.Version) {
		return fmt.Errorf("invalid version %q", identity.Version)
	}
	if identity.Slot != domain.Blue && identity.Slot != domain.Green {
		return fmt.Errorf("invalid slot %q", identity.Slot)
	}
	return nil
}

func validSource(source domain.Source) bool {
	return source == domain.Alertmanager || source == domain.DockerOOM || source == domain.DockerDie
}

func validatePhase(phase string) error {
	switch phase {
	case "observation", "post_observation", "unobserved_active":
		return nil
	default:
		return fmt.Errorf("invalid report phase %q", phase)
	}
}

func copyCounters(value map[string]uint64) map[string]uint64 {
	if value == nil {
		return map[string]uint64{}
	}
	result := make(map[string]uint64, len(value))
	for key, counter := range value {
		result[key] = counter
	}
	return result
}

func pointer[T any](value T) *T {
	return &value
}

func copyTime(value *time.Time) *time.Time {
	if value == nil {
		return nil
	}
	result := value.UTC()
	return &result
}

func contextError(ctx context.Context) error {
	if ctx == nil {
		return errors.New("report context is nil")
	}
	return ctx.Err()
}

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func reportMutex(path string) *sync.Mutex {
	mutex, _ := reportPathMutexes.LoadOrStore(path, &sync.Mutex{})
	return mutex.(*sync.Mutex)
}

func (r *reporter) resetHooks() {
	r.hooks = reportHooks{
		syncFile: func(file *os.File) error { return file.Sync() },
		rename:   os.Rename,
		syncDir: func(path string) error {
			file, err := os.Open(path)
			if err != nil {
				return err
			}
			defer file.Close()
			return file.Sync()
		},
	}
}
