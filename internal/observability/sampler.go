package observability

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/moshe-233/DeployPulse/internal/domain"
)

const (
	defaultSampleInterval = time.Second
	minSampleInterval     = 200 * time.Millisecond
	maxSampleInterval     = 5 * time.Second
)

type ContainerSource interface {
	Inspect(context.Context, string) (ContainerState, error)
	Stats(context.Context, string) (ContainerStats, error)
}

type ContainerState struct {
	PID        int
	CgroupPath string
	Running    bool
	OOMKilled  bool
	ExitCode   int
}

type ContainerStats struct {
	ReadAt      time.Time
	CPUUsageNS  uint64
	MemoryBytes uint64
}

type SamplerOptions struct {
	Interval   time.Duration
	Capacity   int
	MaxBytes   int64
	ProcRoot   string
	CgroupRoot string
	Now        func() time.Time
}

type sampler struct {
	source  ContainerSource
	options SamplerOptions
	readDir func(string) ([]os.DirEntry, error)

	mu      sync.Mutex
	entries map[string]*samplerEntry
}

type samplerEntry struct {
	mu        sync.Mutex
	collectMu sync.Mutex

	identity          domain.Identity
	containerID       string
	ring              frameRing
	cancel            context.CancelFunc
	done              chan struct{}
	frozen            bool
	started           bool
	lastSample        *time.Time
	unavailableReason string
}

type frameRing struct {
	capacity int
	maxBytes int64
	slots    []Snapshot
	head     int
	length   int
	bytes    int64
}

func NewSampler(source ContainerSource, options SamplerOptions) (Sampler, error) {
	if source == nil {
		return nil, errors.New("sampler source is nil")
	}
	if options.Interval == 0 {
		options.Interval = defaultSampleInterval
	}
	if options.Interval < minSampleInterval || options.Interval > maxSampleInterval {
		return nil, fmt.Errorf("sample interval %s outside %s..%s", options.Interval, minSampleInterval, maxSampleInterval)
	}
	if options.Capacity <= 0 {
		return nil, errors.New("sampler capacity must be positive")
	}
	if options.MaxBytes <= 0 {
		return nil, errors.New("sampler byte budget must be positive")
	}
	if options.ProcRoot == "" {
		options.ProcRoot = "/proc"
	}
	if options.CgroupRoot == "" {
		options.CgroupRoot = "/sys/fs/cgroup"
	}
	if options.Now == nil {
		options.Now = func() time.Time { return time.Now().UTC() }
	}
	return &sampler{
		source:  source,
		options: options,
		readDir: os.ReadDir,
		entries: make(map[string]*samplerEntry),
	}, nil
}

func (s *sampler) Start(parent context.Context, identity domain.Identity, containerID string) error {
	if parent == nil {
		return errors.New("sampler start context is nil")
	}
	if containerID == "" {
		return errors.New("container id is empty")
	}

	s.mu.Lock()
	if _, exists := s.entries[containerID]; exists {
		s.mu.Unlock()
		return fmt.Errorf("container %q already started", containerID)
	}
	ctx, cancel := context.WithCancel(parent)
	entry := &samplerEntry{
		identity:    identity,
		containerID: containerID,
		ring:        frameRing{capacity: s.options.Capacity, maxBytes: s.options.MaxBytes},
		cancel:      cancel,
		done:        make(chan struct{}),
	}
	s.entries[containerID] = entry
	s.mu.Unlock()

	go s.run(ctx, entry)
	return nil
}

func (s *sampler) run(ctx context.Context, entry *samplerEntry) {
	defer close(entry.done)
	ticker := time.NewTicker(s.options.Interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.collect(ctx, entry)
		}
	}
}

func (s *sampler) collect(ctx context.Context, entry *samplerEntry) {
	entry.collectMu.Lock()
	defer entry.collectMu.Unlock()

	entry.mu.Lock()
	if entry.frozen {
		entry.mu.Unlock()
		return
	}
	entry.started = true
	entry.mu.Unlock()

	now := s.options.Now().UTC()
	frame := Snapshot{At: now}
	state, inspectErr := s.source.Inspect(ctx, entry.containerID)
	stats, statsErr := s.source.Stats(ctx, entry.containerID)
	if statsErr == nil && !stats.ReadAt.IsZero() {
		frame.At = stats.ReadAt.UTC()
	}
	frame.CPUUsageNS, frame.MemoryBytes = statsReadings(stats, statsErr)
	frame.SwapBytes = unavailable[uint64](statsErrOrUnavailable(statsErr, "swap statistics unavailable"))

	if inspectErr != nil {
		frame.MemoryLimit = unavailable[MemoryLimit](inspectErr)
		frame.FDCount = unavailable[uint64](inspectErr)
		frame.TCPNetNS = unavailable[json.RawMessage](inspectErr)
		frame.MemoryEvents = unavailable[map[string]uint64](inspectErr)
		frame.MemoryEventsLocal = unavailable[map[string]uint64](inspectErr)
	} else {
		proc := s.readProc(state.PID)
		frame.FDCount = proc.fdCount
		frame.TCPNetNS = proc.tcpNetNS
		cgroup := s.readCgroup(state.CgroupPath)
		if frame.MemoryBytes.Status == "unavailable" && cgroup.memoryBytes.Status == "available" {
			frame.MemoryBytes = cgroup.memoryBytes
		}
		frame.SwapBytes = cgroup.swapBytes
		frame.MemoryLimit = cgroup.memoryLimit
		frame.MemoryEvents = cgroup.memoryEvents
		frame.MemoryEventsLocal = cgroup.memoryEventsLocal
	}

	entry.mu.Lock()
	defer entry.mu.Unlock()
	if entry.frozen {
		return
	}
	if !entry.ring.add(frame) {
		if entry.unavailableReason == "" {
			entry.unavailableReason = "sample_frame_exceeds_memory_budget"
		}
		return
	}
	sampleAt := frame.At
	entry.lastSample = &sampleAt
	entry.unavailableReason = ""
}

func (s *sampler) Freeze(ctx context.Context, containerID string) (Frozen, error) {
	if ctx == nil {
		return Frozen{}, errors.New("sampler freeze context is nil")
	}
	entry, err := s.entry(containerID)
	if err != nil {
		return Frozen{}, err
	}
	select {
	case <-ctx.Done():
		return Frozen{}, ctx.Err()
	default:
	}

	entry.mu.Lock()
	entry.frozen = true
	frames := entry.ring.snapshot()
	var lastSampleAt *time.Time
	if entry.lastSample != nil {
		value := *entry.lastSample
		lastSampleAt = &value
	}
	reason := entry.unavailableReason
	if len(frames) == 0 && reason == "" {
		reason = "container_exited_before_first_sample"
	}
	frozen := Frozen{
		Identity:          entry.identity,
		Frames:            frames,
		SampleInterval:    s.options.Interval,
		FramesCaptured:    len(frames),
		LastSampleAt:      lastSampleAt,
		EventReceivedAt:   s.options.Now().UTC(),
		UnavailableReason: reason,
	}
	entry.mu.Unlock()
	return frozen, nil
}

func (s *sampler) Stop(ctx context.Context, containerID string) error {
	if ctx == nil {
		return errors.New("sampler stop context is nil")
	}
	entry, err := s.entry(containerID)
	if err != nil {
		return err
	}
	entry.cancel()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-entry.done:
		return nil
	}
}

func (s *sampler) entry(containerID string) (*samplerEntry, error) {
	if containerID == "" {
		return nil, errors.New("container id is empty")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.entries[containerID]
	if !ok {
		return nil, fmt.Errorf("container %q is not started", containerID)
	}
	return entry, nil
}

type procReadings struct {
	fdCount  Reading[uint64]
	tcpNetNS Reading[json.RawMessage]
}

func (s *sampler) readProc(pid int) procReadings {
	if pid <= 0 {
		err := errors.New("container pid unavailable")
		return procReadings{
			fdCount:  unavailable[uint64](err),
			tcpNetNS: unavailable[json.RawMessage](err),
		}
	}
	pidRoot := filepath.Join(s.options.ProcRoot, strconv.Itoa(pid))
	fdEntries, fdErr := s.readDir(filepath.Join(pidRoot, "fd"))
	var fdReading Reading[uint64]
	if fdErr != nil {
		fdReading = unavailable[uint64](fdErr)
	} else {
		count := uint64(len(fdEntries))
		fdReading = available(count)
	}

	tcpBytes, tcpErr := os.ReadFile(filepath.Join(pidRoot, "net", "tcp"))
	var tcpReading Reading[json.RawMessage]
	if tcpErr != nil {
		tcpReading = unavailable[json.RawMessage](tcpErr)
	} else {
		established := countEstablishedTCP(tcpBytes)
		payload, err := json.Marshal(struct {
			Established uint64 `json:"established"`
		}{Established: established})
		if err != nil {
			tcpReading = unavailable[json.RawMessage](err)
		} else {
			tcpReading = available(json.RawMessage(payload))
		}
	}
	return procReadings{fdCount: fdReading, tcpNetNS: tcpReading}
}

type cgroupReadings struct {
	memoryBytes       Reading[uint64]
	swapBytes         Reading[uint64]
	memoryLimit       Reading[MemoryLimit]
	memoryEvents      Reading[map[string]uint64]
	memoryEventsLocal Reading[map[string]uint64]
}

func (s *sampler) readCgroup(path string) cgroupReadings {
	root, err := safeCgroupPath(s.options.CgroupRoot, path)
	if err != nil {
		return cgroupReadings{
			memoryBytes:       unavailable[uint64](err),
			swapBytes:         unavailable[uint64](err),
			memoryLimit:       unavailable[MemoryLimit](err),
			memoryEvents:      unavailable[map[string]uint64](err),
			memoryEventsLocal: unavailable[map[string]uint64](err),
		}
	}

	memoryBytes, memoryErr := os.ReadFile(filepath.Join(root, "memory.current"))
	memory := parseUintReading(memoryBytes, memoryErr)
	swapBytes, swapErr := os.ReadFile(filepath.Join(root, "memory.swap.current"))
	swap := parseUintReading(swapBytes, swapErr)
	limitBytes, limitErr := os.ReadFile(filepath.Join(root, "memory.max"))
	limit := parseMemoryLimit(limitBytes, limitErr)
	events := readEventFile(filepath.Join(root, "memory.events"))
	localEvents := readEventFile(filepath.Join(root, "memory.events.local"))
	return cgroupReadings{
		memoryBytes:       memory,
		swapBytes:         swap,
		memoryLimit:       limit,
		memoryEvents:      events,
		memoryEventsLocal: localEvents,
	}
}

func parseUintReading(data []byte, err error) Reading[uint64] {
	if err != nil {
		return unavailable[uint64](err)
	}
	value, parseErr := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
	if parseErr != nil {
		return unavailable[uint64](parseErr)
	}
	return available(value)
}

func safeCgroupPath(root, cgroupPath string) (string, error) {
	if cgroupPath == "" {
		return "", errors.New("cgroup path unavailable")
	}
	if filepath.IsAbs(cgroupPath) {
		return "", errors.New("absolute cgroup path rejected")
	}
	clean := filepath.Clean(cgroupPath)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", errors.New("cgroup path traversal rejected")
	}
	return filepath.Join(root, clean), nil
}

func parseMemoryLimit(data []byte, err error) Reading[MemoryLimit] {
	if err != nil {
		return unavailable[MemoryLimit](err)
	}
	value := strings.TrimSpace(string(data))
	if value == "max" {
		return available(MemoryLimit{Unlimited: true})
	}
	bytes, parseErr := strconv.ParseUint(value, 10, 64)
	if parseErr != nil {
		return unavailable[MemoryLimit](parseErr)
	}
	return available(MemoryLimit{Bytes: &bytes})
}

func readEventFile(path string) Reading[map[string]uint64] {
	data, err := os.ReadFile(path)
	if err != nil {
		return unavailable[map[string]uint64](err)
	}
	events := make(map[string]uint64)
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			if strings.TrimSpace(line) == "" {
				continue
			}
			return unavailable[map[string]uint64](fmt.Errorf("invalid cgroup event line %q", line))
		}
		value, parseErr := strconv.ParseUint(fields[1], 10, 64)
		if parseErr != nil {
			return unavailable[map[string]uint64](parseErr)
		}
		events[fields[0]] = value
	}
	return available(events)
}

func countEstablishedTCP(data []byte) uint64 {
	var count uint64
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 3 && fields[3] == "01" {
			count++
		}
	}
	return count
}

func statsReadings(stats ContainerStats, err error) (Reading[uint64], Reading[uint64]) {
	if err != nil {
		return unavailable[uint64](err), unavailable[uint64](err)
	}
	return available(stats.CPUUsageNS), available(stats.MemoryBytes)
}

func statsErrOrUnavailable(err error, fallback string) error {
	if err != nil {
		return err
	}
	return errors.New(fallback)
}

func available[T any](value T) Reading[T] {
	return Reading[T]{Status: "available", Value: &value}
}

func unavailable[T any](err error) Reading[T] {
	reason := "unavailable"
	if err != nil {
		reason = err.Error()
	}
	return Reading[T]{Status: "unavailable", UnavailableReason: reason}
}

func (r *frameRing) add(frame Snapshot) bool {
	estimate := estimateSnapshot(frame)
	if estimate > r.maxBytes {
		return false
	}
	if r.slots == nil {
		r.slots = make([]Snapshot, r.capacity)
	}
	for r.length >= r.capacity || r.bytes+estimate > r.maxBytes {
		if r.length == 0 {
			break
		}
		r.bytes -= estimateSnapshot(r.slots[r.head])
		r.slots[r.head] = Snapshot{}
		r.head = (r.head + 1) % r.capacity
		r.length--
	}
	index := (r.head + r.length) % r.capacity
	r.slots[index] = frame
	r.length++
	r.bytes += estimate
	return true
}

func (r *frameRing) snapshot() []Snapshot {
	frames := make([]Snapshot, r.length)
	for index := range frames {
		frames[index] = r.slots[(r.head+index)%r.capacity]
	}
	return frames
}

// ContainerSnapshot exposes the latest bounded sample for Prometheus exposition.
type ContainerSnapshot struct {
	Identity    domain.Identity
	ContainerID string
	HasSample   bool
	Latest      Snapshot
}

// LatestSnapshots returns the most recent sample recorded for each tracked container.
func (s *sampler) LatestSnapshots() []ContainerSnapshot {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	entries := make([]*samplerEntry, 0, len(s.entries))
	for _, entry := range s.entries {
		entries = append(entries, entry)
	}
	s.mu.Unlock()

	results := make([]ContainerSnapshot, 0, len(entries))
	for _, entry := range entries {
		entry.mu.Lock()
		snap := ContainerSnapshot{
			Identity:    entry.identity,
			ContainerID: entry.containerID,
		}
		if entry.ring.length > 0 {
			lastIdx := (entry.ring.head + entry.ring.length - 1) % entry.ring.capacity
			snap.HasSample = true
			snap.Latest = entry.ring.slots[lastIdx]
		}
		entry.mu.Unlock()
		results = append(results, snap)
	}
	return results
}

func estimateSnapshot(snapshot Snapshot) int64 {
	estimate := int64(128)
	estimate += estimateReading(snapshot.CPUUsageNS)
	estimate += estimateReading(snapshot.MemoryBytes)
	estimate += estimateReading(snapshot.SwapBytes)
	estimate += estimateReading(snapshot.MemoryLimit)
	estimate += estimateReading(snapshot.FDCount)
	estimate += estimateReading(snapshot.TCPNetNS)
	estimate += estimateReading(snapshot.MemoryEvents)
	estimate += estimateReading(snapshot.MemoryEventsLocal)
	return estimate + 32
}

func estimateReading[T any](reading Reading[T]) int64 {
	estimate := int64(32 + len(reading.Status) + len(reading.UnavailableReason))
	if reading.Value == nil {
		return estimate
	}
	switch value := any(*reading.Value).(type) {
	case uint64:
		return estimate + 8
	case MemoryLimit:
		return estimate + 24
	case json.RawMessage:
		return estimate + int64(len(value))
	case map[string]uint64:
		for key := range value {
			estimate += int64(len(key) + 16)
		}
		return estimate
	default:
		return estimate + 64
	}
}
