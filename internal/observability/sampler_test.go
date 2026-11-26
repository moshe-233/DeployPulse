package observability

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moshe-233/DeployPulse/internal/domain"
)

type samplerSource struct {
	mu             sync.Mutex
	state          ContainerState
	stats          ContainerStats
	inspectCalls   int
	statsCalls     int
	inspectStarted chan struct{}
	inspectRelease chan struct{}
	inspectBlock   bool
	inspectErr     error
	statsErr       error
}

func (s *samplerSource) Inspect(context.Context, string) (ContainerState, error) {
	s.mu.Lock()
	s.inspectCalls++
	started := s.inspectStarted
	release := s.inspectRelease
	block := s.inspectBlock
	err := s.inspectErr
	state := s.state
	s.mu.Unlock()

	if started != nil {
		select {
		case started <- struct{}{}:
		default:
		}
	}
	if block {
		<-release
	}
	return state, err
}

func (s *samplerSource) Stats(context.Context, string) (ContainerStats, error) {
	s.mu.Lock()
	s.statsCalls++
	stats := s.stats
	err := s.statsErr
	s.mu.Unlock()
	return stats, err
}

func (s *samplerSource) calls() (int, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inspectCalls, s.statsCalls
}

func testIdentity() domain.Identity {
	return domain.Identity{
		Service:  "demo",
		DeployID: "d_11111111111111111111111111111111",
		Version:  "v2",
		Slot:     domain.Green,
	}
}

func testSource() *samplerSource {
	return &samplerSource{
		state: ContainerState{
			PID:        1234,
			CgroupPath: "deploypulse/demo",
			Running:    true,
		},
		stats: ContainerStats{
			ReadAt:      time.Date(2026, 11, 26, 1, 0, 0, 0, time.UTC),
			CPUUsageNS:  42,
			MemoryBytes: 1024,
		},
	}
}

func testSamplerOptions(t *testing.T, root string) SamplerOptions {
	t.Helper()
	procRoot := filepath.Join(root, "proc")
	cgroupRoot := filepath.Join(root, "cgroup")
	if err := os.MkdirAll(filepath.Join(procRoot, "1234", "fd"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(procRoot, "1234", "net"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(cgroupRoot, "deploypulse", "demo"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(procRoot, "1234", "net", "tcp"), "sl\n")
	writeTestFile(t, filepath.Join(cgroupRoot, "deploypulse", "demo", "memory.current"), "1024\n")
	writeTestFile(t, filepath.Join(cgroupRoot, "deploypulse", "demo", "memory.swap.current"), "0\n")
	writeTestFile(t, filepath.Join(cgroupRoot, "deploypulse", "demo", "memory.max"), "33554432\n")
	writeTestFile(t, filepath.Join(cgroupRoot, "deploypulse", "demo", "memory.events"), "oom 0\n")
	writeTestFile(t, filepath.Join(cgroupRoot, "deploypulse", "demo", "memory.events.local"), "oom 0\n")

	return SamplerOptions{
		Interval:   200 * time.Millisecond,
		Capacity:   4,
		MaxBytes:   2 << 20,
		ProcRoot:   procRoot,
		CgroupRoot: cgroupRoot,
		Now: func() time.Time {
			return time.Date(2026, 11, 26, 1, 0, 0, 0, time.UTC)
		},
	}
}

func writeTestFile(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
}

func startAndFreeze(t *testing.T, sampler Sampler, identity domain.Identity, containerID string, wait time.Duration) Frozen {
	t.Helper()
	ctx := context.Background()
	if err := sampler.Start(ctx, identity, containerID); err != nil {
		t.Fatal(err)
	}
	if wait > 0 {
		time.Sleep(wait)
	}
	frozen, err := sampler.Freeze(ctx, containerID)
	if err != nil {
		t.Fatal(err)
	}
	if err := sampler.Stop(ctx, containerID); err != nil {
		t.Fatal(err)
	}
	return frozen
}

func TestSamplerRingCapacity(t *testing.T) {
	source := testSource()
	root := t.TempDir()
	options := testSamplerOptions(t, root)
	options.Capacity = 2
	sampler, err := NewSampler(source, options)
	if err != nil {
		t.Fatal(err)
	}

	if err := sampler.Start(context.Background(), testIdentity(), "container-1"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(650 * time.Millisecond)
	frozen, err := sampler.Freeze(context.Background(), "container-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := sampler.Stop(context.Background(), "container-1"); err != nil {
		t.Fatal(err)
	}

	if got := len(frozen.Frames); got != 2 {
		t.Fatalf("len(frames) = %d, want 2", got)
	}
	if frozen.FramesCaptured != len(frozen.Frames) {
		t.Fatalf("frames_captured = %d, len(frames) = %d", frozen.FramesCaptured, len(frozen.Frames))
	}
}

func TestSamplerRingMemoryBound(t *testing.T) {
	source := testSource()
	root := t.TempDir()
	options := testSamplerOptions(t, root)
	options.MaxBytes = 128
	writeTestFile(t, filepath.Join(root, "proc", "1234", "net", "tcp"), strings.Repeat("large-payload\n", 64))
	sampler, err := NewSampler(source, options)
	if err != nil {
		t.Fatal(err)
	}

	frozen := startAndFreeze(t, sampler, testIdentity(), "container-1", 250*time.Millisecond)
	if frozen.FramesCaptured != 0 {
		t.Fatalf("frames_captured = %d, want 0", frozen.FramesCaptured)
	}
	if frozen.UnavailableReason == "" {
		t.Fatal("unavailable reason is empty for an oversized frame")
	}
}

func TestSamplerFreezeBeforeInspect(t *testing.T) {
	source := testSource()
	source.inspectStarted = make(chan struct{}, 1)
	source.inspectRelease = make(chan struct{})
	source.inspectBlock = true
	root := t.TempDir()
	options := testSamplerOptions(t, root)
	sampler, err := NewSampler(source, options)
	if err != nil {
		t.Fatal(err)
	}

	if err := sampler.Start(context.Background(), testIdentity(), "container-1"); err != nil {
		t.Fatal(err)
	}
	frozen, err := sampler.Freeze(context.Background(), "container-1")
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(250 * time.Millisecond)
	inspectCalls, _ := source.calls()
	close(source.inspectRelease)
	if err := sampler.Stop(context.Background(), "container-1"); err != nil {
		t.Fatal(err)
	}
	if inspectCalls != 0 {
		t.Fatalf("inspect calls = %d, want 0 after freeze", inspectCalls)
	}
	if frozen.FramesCaptured != 0 {
		t.Fatalf("frames_captured = %d, want 0", frozen.FramesCaptured)
	}
}

func TestSamplerUnavailableProcFields(t *testing.T) {
	source := testSource()
	root := t.TempDir()
	options := testSamplerOptions(t, root)
	if err := os.RemoveAll(filepath.Join(root, "proc", "1234", "fd")); err != nil {
		t.Fatal(err)
	}
	sampler1, err := NewSampler(source, options)
	if err != nil {
		t.Fatal(err)
	}

	frozen := startAndFreeze(t, sampler1, testIdentity(), "container-1", 250*time.Millisecond)
	if len(frozen.Frames) != 1 {
		t.Fatalf("len(frames) = %d, want 1", len(frozen.Frames))
	}
	frame := frozen.Frames[0]
	if frame.FDCount.Status != "unavailable" || frame.FDCount.Value != nil {
		t.Fatalf("fd_count = %#v, want unavailable without value", frame.FDCount)
	}
	if !strings.Contains(frame.FDCount.UnavailableReason, "no such file") {
		t.Fatalf("fd_count reason = %q, want ENOENT detail", frame.FDCount.UnavailableReason)
	}

	source2 := testSource()
	root2 := t.TempDir()
	options2 := testSamplerOptions(t, root2)
	if err := os.Chmod(filepath.Join(root2, "proc", "1234", "fd"), 0o000); err != nil {
		t.Fatal(err)
	}
	sampler2, err := NewSampler(source2, options2)
	if err != nil {
		t.Fatal(err)
	}
	sampler2Impl := sampler2.(*sampler)
	sampler2Impl.readDir = func(string) ([]os.DirEntry, error) {
		return nil, fmt.Errorf("permission denied: %w", os.ErrPermission)
	}
	frozen2 := startAndFreeze(t, sampler2, testIdentity(), "container-2", 250*time.Millisecond)
	if len(frozen2.Frames) != 1 {
		t.Fatalf("len(frames) with EACCES fixture = %d, want 1", len(frozen2.Frames))
	}
	if !strings.Contains(strings.ToLower(frozen2.Frames[0].FDCount.UnavailableReason), "permission") {
		t.Fatalf("fd_count reason = %q, want permission detail", frozen2.Frames[0].FDCount.UnavailableReason)
	}
}

func TestSamplerInstantExitBeforeFirstTick(t *testing.T) {
	source := testSource()
	root := t.TempDir()
	options := testSamplerOptions(t, root)
	sampler, err := NewSampler(source, options)
	if err != nil {
		t.Fatal(err)
	}

	if err := sampler.Start(context.Background(), testIdentity(), "container-1"); err != nil {
		t.Fatal(err)
	}
	frozen, err := sampler.Freeze(context.Background(), "container-1")
	if err != nil {
		t.Fatal(err)
	}
	if frozen.FramesCaptured != 0 || len(frozen.Frames) != 0 {
		t.Fatalf("frozen = %#v, want zero frames", frozen)
	}
	if frozen.LastSampleAt != nil {
		t.Fatalf("last_sample_at = %v, want nil", frozen.LastSampleAt)
	}
	if frozen.UnavailableReason != "container_exited_before_first_sample" {
		t.Fatalf("unavailable_reason = %q", frozen.UnavailableReason)
	}
}

func TestSamplerSeparatesCgroupEventViews(t *testing.T) {
	source := testSource()
	root := t.TempDir()
	options := testSamplerOptions(t, root)
	cgroupDir := filepath.Join(root, "cgroup", "deploypulse", "demo")
	writeTestFile(t, filepath.Join(cgroupDir, "memory.events"), "oom 2\nhigh 7\n")
	writeTestFile(t, filepath.Join(cgroupDir, "memory.events.local"), "oom 1\nlow 3\n")
	sampler, err := NewSampler(source, options)
	if err != nil {
		t.Fatal(err)
	}

	frozen := startAndFreeze(t, sampler, testIdentity(), "container-1", 250*time.Millisecond)
	if len(frozen.Frames) != 1 {
		t.Fatalf("len(frames) = %d, want 1", len(frozen.Frames))
	}
	frame := frozen.Frames[0]
	if frame.MemoryEvents.Status != "available" || frame.MemoryEventsLocal.Status != "available" {
		t.Fatalf("event readings = %#v / %#v", frame.MemoryEvents, frame.MemoryEventsLocal)
	}
	if got := (*frame.MemoryEvents.Value)["oom"]; got != 2 {
		t.Fatalf("memory.events oom = %d, want 2", got)
	}
	if got := (*frame.MemoryEventsLocal.Value)["oom"]; got != 1 {
		t.Fatalf("memory.events.local oom = %d, want 1", got)
	}
	if _, ok := (*frame.MemoryEvents.Value)["low"]; ok {
		t.Fatal("memory.events unexpectedly contains local-only counter")
	}
}

func TestSamplerPreservesExplicitZeroStats(t *testing.T) {
	source := testSource()
	source.stats = ContainerStats{
		ReadAt:      time.Date(2026, 11, 26, 1, 0, 0, 0, time.UTC),
		CPUUsageNS:  0,
		MemoryBytes: 0,
	}
	root := t.TempDir()
	options := testSamplerOptions(t, root)
	sampler, err := NewSampler(source, options)
	if err != nil {
		t.Fatal(err)
	}

	frozen := startAndFreeze(t, sampler, testIdentity(), "container-1", 250*time.Millisecond)
	frame := frozen.Frames[0]
	if frame.CPUUsageNS.Status != "available" || frame.CPUUsageNS.Value == nil || *frame.CPUUsageNS.Value != 0 {
		t.Fatalf("cpu_usage_ns = %#v, want available zero", frame.CPUUsageNS)
	}
	if frame.MemoryBytes.Status != "available" || frame.MemoryBytes.Value == nil || *frame.MemoryBytes.Value != 0 {
		t.Fatalf("memory_bytes = %#v, want available zero", frame.MemoryBytes)
	}
}

func TestSamplerUsesCgroupMemoryWhenStatsUnavailable(t *testing.T) {
	source := testSource()
	source.statsErr = errors.New("docker_stats_unavailable")
	root := t.TempDir()
	options := testSamplerOptions(t, root)
	writeTestFile(t, filepath.Join(root, "cgroup", "deploypulse", "demo", "memory.current"), "2048\n")
	sampler, err := NewSampler(source, options)
	if err != nil {
		t.Fatal(err)
	}

	frozen := startAndFreeze(t, sampler, testIdentity(), "container-1", 250*time.Millisecond)
	memory := frozen.Frames[0].MemoryBytes
	if memory.Status != "available" || memory.Value == nil || *memory.Value != 2048 {
		t.Fatalf("memory_bytes = %#v, want cgroup memory.current fallback", memory)
	}
}

func TestSamplerStopIsIdempotent(t *testing.T) {
	source := testSource()
	root := t.TempDir()
	options := testSamplerOptions(t, root)
	sampler, err := NewSampler(source, options)
	if err != nil {
		t.Fatal(err)
	}

	if err := sampler.Start(context.Background(), testIdentity(), "container-1"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(250 * time.Millisecond)
	if err := sampler.Stop(context.Background(), "container-1"); err != nil {
		t.Fatal(err)
	}
	beforeInspect, beforeStats := source.calls()
	if err := sampler.Stop(context.Background(), "container-1"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(250 * time.Millisecond)
	afterInspect, afterStats := source.calls()
	if afterInspect != beforeInspect || afterStats != beforeStats {
		t.Fatalf("calls changed after repeated stop: before=(%d,%d), after=(%d,%d)", beforeInspect, beforeStats, afterInspect, afterStats)
	}
	frozen, err := sampler.Freeze(context.Background(), "container-1")
	if err != nil {
		t.Fatal(err)
	}
	if frozen.FramesCaptured != len(frozen.Frames) {
		t.Fatalf("frames_captured = %d, len(frames) = %d", frozen.FramesCaptured, len(frozen.Frames))
	}
}

func TestSamplerReadsUnlimitedMemoryLimit(t *testing.T) {
	source := testSource()
	root := t.TempDir()
	options := testSamplerOptions(t, root)
	writeTestFile(t, filepath.Join(root, "cgroup", "deploypulse", "demo", "memory.max"), "max\n")
	sampler, err := NewSampler(source, options)
	if err != nil {
		t.Fatal(err)
	}

	frozen := startAndFreeze(t, sampler, testIdentity(), "container-1", 250*time.Millisecond)
	limit := frozen.Frames[0].MemoryLimit
	if limit.Status != "available" || limit.Value == nil || !limit.Value.Unlimited || limit.Value.Bytes != nil {
		t.Fatalf("memory_limit = %#v, want unlimited with nil bytes", limit)
	}
}

func TestSamplerReadsTCPNetNSView(t *testing.T) {
	source := testSource()
	root := t.TempDir()
	options := testSamplerOptions(t, root)
	writeTestFile(t, filepath.Join(root, "proc", "1234", "net", "tcp"), strings.Join([]string{
		"  sl local_address rem_address st",
		"   0: 0100007F:1F90 00000000:0000 01",
		"   1: 0100007F:1F91 00000000:0000 0A",
	}, "\n"))
	sampler, err := NewSampler(source, options)
	if err != nil {
		t.Fatal(err)
	}

	frozen := startAndFreeze(t, sampler, testIdentity(), "container-1", 250*time.Millisecond)
	var tcp struct {
		Established uint64 `json:"established"`
	}
	if err := json.Unmarshal(*frozen.Frames[0].TCPNetNS.Value, &tcp); err != nil {
		t.Fatal(err)
	}
	if tcp.Established != 1 {
		t.Fatalf("established = %d, want 1", tcp.Established)
	}
}

func TestSamplerRejectsInvalidOptions(t *testing.T) {
	source := testSource()
	cases := []SamplerOptions{
		{Interval: 100 * time.Millisecond, Capacity: 1, MaxBytes: 1},
		{Interval: 200 * time.Millisecond, Capacity: 0, MaxBytes: 1},
		{Interval: 200 * time.Millisecond, Capacity: 1, MaxBytes: 0},
	}
	for index, options := range cases {
		t.Run(fmt.Sprintf("case_%d", index), func(t *testing.T) {
			if _, err := NewSampler(source, options); err == nil {
				t.Fatal("NewSampler returned nil error for invalid options")
			}
		})
	}
}

func TestSamplerConvertsInspectAndStatsErrors(t *testing.T) {
	source := testSource()
	source.inspectErr = errors.New("container_not_found")
	source.statsErr = errors.New("stats_unavailable")
	root := t.TempDir()
	options := testSamplerOptions(t, root)
	sampler, err := NewSampler(source, options)
	if err != nil {
		t.Fatal(err)
	}

	frozen := startAndFreeze(t, sampler, testIdentity(), "container-1", 250*time.Millisecond)
	if frozen.FramesCaptured != 1 {
		t.Fatalf("frames_captured = %d, want 1", frozen.FramesCaptured)
	}
	frame := frozen.Frames[0]
	if frame.CPUUsageNS.Status != "unavailable" || frame.MemoryBytes.Status != "unavailable" {
		t.Fatalf("stats readings = %#v / %#v", frame.CPUUsageNS, frame.MemoryBytes)
	}
}

func TestSamplerFreezeReturnsWhileInspectIsBlocked(t *testing.T) {
	source := testSource()
	source.inspectStarted = make(chan struct{}, 1)
	source.inspectRelease = make(chan struct{})
	source.inspectBlock = true
	root := t.TempDir()
	options := testSamplerOptions(t, root)
	sampler, err := NewSampler(source, options)
	if err != nil {
		t.Fatal(err)
	}
	if err := sampler.Start(context.Background(), testIdentity(), "container-1"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-source.inspectStarted:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("sampler did not start Inspect")
	}

	freezeDone := make(chan struct {
		frozen Frozen
		err    error
	}, 1)
	go func() {
		frozen, err := sampler.Freeze(context.Background(), "container-1")
		freezeDone <- struct {
			frozen Frozen
			err    error
		}{frozen: frozen, err: err}
	}()
	select {
	case result := <-freezeDone:
		if result.err != nil {
			t.Fatal(result.err)
		}
		if result.frozen.FramesCaptured != 0 {
			t.Fatalf("frames_captured = %d, want 0", result.frozen.FramesCaptured)
		}
	case <-time.After(300 * time.Millisecond):
		t.Fatal("Freeze waited for blocked Inspect")
	}
	close(source.inspectRelease)
	if err := sampler.Stop(context.Background(), "container-1"); err != nil {
		t.Fatal(err)
	}
}
