package observability

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moshe-233/DeployPulse/internal/domain"
)

const (
	testReportID     = "r_22222222222222222222222222222222"
	testReportDeploy = "d_11111111111111111111111111111111"
)

func testIncident() domain.Incident {
	return domain.Incident{
		ID: testReportID,
		Identity: domain.Identity{
			Service:  "demo",
			DeployID: testReportDeploy,
			Version:  "v2",
			Slot:     domain.Green,
		},
		Source:         domain.DockerDie,
		DedupKey:       "incident:v1:demo:d_11111111111111111111111111111111:v2:green:observation",
		Summary:        "container exited during observation",
		ReportBasePath: "reports/" + testReportID,
		CreatedAt:      time.Date(2026, 11, 26, 1, 0, 1, 0, time.UTC),
	}
}

func testEvidence() Evidence {
	started := time.Date(2026, 11, 26, 1, 0, 0, 0, time.UTC)
	received := started.Add(3 * time.Second)
	sampled := started.Add(2 * time.Second)
	cpu := uint64(42)
	memory := uint64(33554432)
	swap := uint64(0)
	fdCount := uint64(4)
	established := json.RawMessage(`{"established":2}`)
	events := map[string]uint64{"oom": 1}
	eventsLocal := map[string]uint64{"oom": 1}
	limitBytes := uint64(33554432)
	limit := MemoryLimit{Bytes: &limitBytes}

	return Evidence{
		Incident: testIncident(),
		Event: domain.Event{
			Identity:    testIncident().Identity,
			Source:      domain.DockerDie,
			StartsAt:    started,
			ReceivedAt:  received,
			ProviderKey: "provider-1",
			ContainerID: "container-1",
			Firing:      true,
		},
		Phase: "observation",
		Traffic: Traffic{
			Observed:   true,
			P99Seconds: float64Pointer(0.25),
		},
		Frozen: Frozen{
			Identity: testIncident().Identity,
			Frames: []Snapshot{{At: sampled,
				CPUUsageNS:        available(cpu),
				MemoryBytes:       available(memory),
				SwapBytes:         available(swap),
				MemoryLimit:       available(limit),
				FDCount:           available(fdCount),
				TCPNetNS:          available(established),
				MemoryEvents:      available(events),
				MemoryEventsLocal: available(eventsLocal),
			}},
			SampleInterval:  time.Second,
			FramesCaptured:  1,
			LastSampleAt:    &sampled,
			EventReceivedAt: received,
		},
		Inspect: available(json.RawMessage(`{"oom_killed":false,"exit_code":137,"container_id":"container-1"}`)),
		Logs:    available([]string{"line one", "line two"}),
		CurrentCgroup: available(json.RawMessage(
			`{"memory_events":{"oom":1},"memory_events_local":{"oom":1}}`,
		)),
	}
}

func float64Pointer(value float64) *float64 {
	return &value
}

func testReporter(t *testing.T) (*reporter, string) {
	t.Helper()
	root := t.TempDir()
	value := NewReporter(root)
	reporter, ok := value.(*reporter)
	if !ok {
		t.Fatalf("NewReporter returned %T, want *reporter", value)
	}
	return reporter, root
}

func reportJSONPath(root string) string {
	return filepath.Join(root, "reports", testReportID+".json")
}

func reportMarkdownPath(root string) string {
	return filepath.Join(root, "reports", testReportID+".md")
}

func readReportJSON(t *testing.T, root string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(reportJSONPath(root))
	if err != nil {
		t.Fatal(err)
	}
	var value map[string]any
	if err := json.Unmarshal(data, &value); err != nil {
		t.Fatal(err)
	}
	return value
}

func TestPersistProducesSchemaShapedJSON(t *testing.T) {
	reporter, root := testReporter(t)
	evidence := testEvidence()
	if _, err := reporter.Persist(context.Background(), evidence); err != nil {
		t.Fatal(err)
	}

	value := readReportJSON(t, root)
	for _, key := range []string{
		"schema_version", "id", "identity", "trigger_source", "dedup_key",
		"summary", "created_at", "event_received_at", "event_started_at",
		"phase", "inspect", "logs", "current_cgroup", "samples", "traffic",
		"tcp_view", "report_base_path",
	} {
		if _, ok := value[key]; !ok {
			t.Fatalf("canonical JSON missing %q", key)
		}
	}
	if value["event_started_at"] == value["event_received_at"] {
		t.Fatal("event start and receipt timestamps were collapsed")
	}
	if value["tcp_view"] != "container_network_namespace" {
		t.Fatalf("tcp_view = %v", value["tcp_view"])
	}
	samples := value["samples"].(map[string]any)
	if samples["frames_captured"] != float64(1) {
		t.Fatalf("frames_captured = %v", samples["frames_captured"])
	}
}

func TestPersistUnobservedTrafficSerializesNull(t *testing.T) {
	reporter, root := testReporter(t)
	evidence := testEvidence()
	evidence.Traffic.Observed = false
	evidence.Traffic.P99Seconds = float64Pointer(0.25)
	if _, err := reporter.Persist(context.Background(), evidence); err != nil {
		t.Fatal(err)
	}
	traffic := readReportJSON(t, root)["traffic"].(map[string]any)
	if traffic["traffic_observed"] != false || traffic["p99_seconds"] != nil {
		t.Fatalf("traffic = %#v, want false with null p99", traffic)
	}
}

func TestPersistUnavailableFieldsPreserveReasons(t *testing.T) {
	reporter, root := testReporter(t)
	evidence := testEvidence()
	evidence.Inspect = unavailable[json.RawMessage](errors.New("container_not_found"))
	evidence.Logs = unavailable[[]string](errors.New("docker_logs_read_failed"))
	evidence.CurrentCgroup = unavailable[json.RawMessage](errors.New("cgroup_path_removed"))
	evidence.Frozen.Frames = []Snapshot{{
		At:                time.Date(2026, 11, 26, 1, 0, 0, 0, time.UTC),
		CPUUsageNS:        unavailable[uint64](errors.New("proc_permission_denied")),
		MemoryBytes:       available(uint64(0)),
		SwapBytes:         unavailable[uint64](errors.New("swap_read_failed")),
		MemoryLimit:       unavailable[MemoryLimit](errors.New("memory_max_unreadable")),
		FDCount:           unavailable[uint64](errors.New("fd_read_failed")),
		TCPNetNS:          unavailable[json.RawMessage](errors.New("tcp_read_failed")),
		MemoryEvents:      unavailable[map[string]uint64](errors.New("memory_events_failed")),
		MemoryEventsLocal: unavailable[map[string]uint64](errors.New("memory_events_local_failed")),
	}}
	evidence.Frozen.FramesCaptured = 1
	if _, err := reporter.Persist(context.Background(), evidence); err != nil {
		t.Fatal(err)
	}

	value := readReportJSON(t, root)
	inspect := value["inspect"].(map[string]any)
	if inspect["status"] != "unavailable" || inspect["value"] != nil {
		t.Fatalf("inspect = %#v", inspect)
	}
	if inspect["unavailable_reason"] != "container_not_found" {
		t.Fatalf("inspect reason = %v", inspect["unavailable_reason"])
	}
	frame := value["samples"].(map[string]any)["frames"].([]any)[0].(map[string]any)
	cpu := frame["cpu_usage_ns"].(map[string]any)
	if cpu["value"] != nil || cpu["unavailable_reason"] != "proc_permission_denied" {
		t.Fatalf("cpu unavailable reading = %#v", cpu)
	}
	memory := frame["memory_bytes"].(map[string]any)
	if memory["status"] != "available" || memory["value"] != float64(0) {
		t.Fatalf("explicit zero memory reading = %#v", memory)
	}
}

func TestPersistRejectsNaNAndInf(t *testing.T) {
	for _, test := range []struct {
		name  string
		value float64
	}{
		{name: "nan", value: math.NaN()},
		{name: "positive_inf", value: math.Inf(1)},
		{name: "negative_inf", value: math.Inf(-1)},
	} {
		t.Run(test.name, func(t *testing.T) {
			reporter, root := testReporter(t)
			evidence := testEvidence()
			evidence.Traffic.P99Seconds = float64Pointer(test.value)
			if _, err := reporter.Persist(context.Background(), evidence); err == nil {
				t.Fatal("Persist accepted non-finite P99")
			}
			if _, err := os.Stat(reportJSONPath(root)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("canonical JSON exists after rejected P99, err=%v", err)
			}
		})
	}
}

func TestPersistRejectsMoreThanTwoHundredLogLines(t *testing.T) {
	reporter, root := testReporter(t)
	evidence := testEvidence()
	evidence.Logs = available(make([]string, 201))
	if _, err := reporter.Persist(context.Background(), evidence); err == nil {
		t.Fatal("Persist accepted more than 200 log lines")
	}
	if _, err := os.Stat(reportJSONPath(root)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("canonical JSON exists after log rejection, err=%v", err)
	}
}

func TestPersistRendersMarkdownFromCanonicalJSON(t *testing.T) {
	reporter, root := testReporter(t)
	evidence := testEvidence()
	if _, err := reporter.Persist(context.Background(), evidence); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(reportJSONPath(root))
	if err != nil {
		t.Fatal(err)
	}
	var canonical map[string]any
	if err := json.Unmarshal(data, &canonical); err != nil {
		t.Fatal(err)
	}
	canonical["summary"] = "summary changed in canonical JSON"
	changed, err := json.MarshalIndent(canonical, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(reportJSONPath(root), append(changed, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(reportMarkdownPath(root)); err != nil {
		t.Fatal(err)
	}
	if _, err := reporter.Recover(context.Background(), testReportID); err != nil {
		t.Fatal(err)
	}
	markdown, err := os.ReadFile(reportMarkdownPath(root))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(markdown), "summary changed in canonical JSON") {
		t.Fatalf("markdown was not rendered from canonical JSON:\n%s", markdown)
	}
}

func TestPersistRetryVerifiesJSONDigest(t *testing.T) {
	reporter, root := testReporter(t)
	evidence := testEvidence()
	if _, err := reporter.Persist(context.Background(), evidence); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(reportJSONPath(root))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reporter.Persist(context.Background(), evidence); err != nil {
		t.Fatal(err)
	}
	retry := evidence
	retry.Incident.Summary = "different retry content"
	if _, err := reporter.Persist(context.Background(), retry); err == nil {
		t.Fatal("Persist accepted a digest-mismatched retry")
	}
	after, err := os.ReadFile(reportJSONPath(root))
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("digest-mismatched retry replaced canonical JSON")
	}
}

func TestRecoverRebuildsMarkdownWithoutRecollecting(t *testing.T) {
	reporter, root := testReporter(t)
	if _, err := reporter.Persist(context.Background(), testEvidence()); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(reportMarkdownPath(root)); err != nil {
		t.Fatal(err)
	}
	if _, err := reporter.Recover(context.Background(), testReportID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(reportMarkdownPath(root)); err != nil {
		t.Fatal(err)
	}
}

func TestRecoverDoesNotReplaceCanonicalJSON(t *testing.T) {
	reporter, root := testReporter(t)
	if _, err := reporter.Persist(context.Background(), testEvidence()); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(reportJSONPath(root))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(reportMarkdownPath(root)); err != nil {
		t.Fatal(err)
	}
	if _, err := reporter.Recover(context.Background(), testReportID); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(reportJSONPath(root))
	if err != nil {
		t.Fatal(err)
	}
	if sha256.Sum256(before) != sha256.Sum256(after) {
		t.Fatal("Recover replaced canonical JSON")
	}
}

func TestRecoverDoesNotUseTemporaryJSON(t *testing.T) {
	reporter, root := testReporter(t)
	reportDir := filepath.Dir(reportJSONPath(root))
	if err := os.MkdirAll(reportDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(reportDir, testReportID+".json.tmp"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := reporter.Recover(context.Background(), testReportID); err == nil {
		t.Fatal("Recover used a temporary JSON file")
	}
}

func TestReportPathContainment(t *testing.T) {
	tests := []string{
		"/tmp/outside/r_22222222222222222222222222222222",
		"../escape/r_22222222222222222222222222222222",
		"reports/" + testReportID + ".json",
		"reports/" + testReportID + ".md",
	}
	for _, path := range tests {
		t.Run(strings.ReplaceAll(path, "/", "_"), func(t *testing.T) {
			reporter, root := testReporter(t)
			evidence := testEvidence()
			evidence.Incident.ReportBasePath = path
			if _, err := reporter.Persist(context.Background(), evidence); err == nil {
				t.Fatalf("Persist accepted report path %q", path)
			}
			if _, err := os.Stat(reportJSONPath(root)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("canonical JSON exists for rejected path %q", path)
			}
		})
	}

	reporter, root := testReporter(t)
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "reports")); err != nil {
		t.Fatal(err)
	}
	if _, err := reporter.Persist(context.Background(), testEvidence()); err == nil {
		t.Fatal("Persist accepted a symlink escape")
	}
}

func TestPersistCrashBoundaries(t *testing.T) {
	tests := []struct {
		name             string
		configure        func(*reporter)
		wantJSON         bool
		wantRecoverAfter bool
	}{
		{
			name: "file sync before json rename",
			configure: func(reporter *reporter) {
				reporter.hooks.syncFile = func(*os.File) error { return errors.New("injected file fsync failure") }
			},
			wantJSON: false,
		},
		{
			name: "rename before json publish",
			configure: func(reporter *reporter) {
				reporter.hooks.rename = func(string, string) error { return errors.New("injected rename failure") }
			},
			wantJSON: false,
		},
		{
			name: "directory sync after json rename",
			configure: func(reporter *reporter) {
				var calls atomic.Int32
				reporter.hooks.syncDir = func(string) error {
					if calls.Add(1) == 1 {
						return errors.New("injected json directory fsync failure")
					}
					return nil
				}
			},
			wantJSON:         true,
			wantRecoverAfter: true,
		},
		{
			name: "markdown file sync",
			configure: func(reporter *reporter) {
				var calls atomic.Int32
				reporter.hooks.syncFile = func(file *os.File) error {
					if calls.Add(1) == 2 {
						return errors.New("injected markdown fsync failure")
					}
					return file.Sync()
				}
			},
			wantJSON:         true,
			wantRecoverAfter: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			reporter, root := testReporter(t)
			test.configure(reporter)
			if _, err := reporter.Persist(context.Background(), testEvidence()); err == nil {
				t.Fatal("Persist succeeded across injected failure")
			}
			_, jsonErr := os.Stat(reportJSONPath(root))
			jsonExists := jsonErr == nil
			if jsonExists != test.wantJSON {
				t.Fatalf("json exists = %v, want %v, err=%v", jsonExists, test.wantJSON, jsonErr)
			}
			if test.wantRecoverAfter {
				reporter.resetHooks()
				if _, err := reporter.Recover(context.Background(), testReportID); err != nil {
					t.Fatal(err)
				}
				if _, err := os.Stat(reportMarkdownPath(root)); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestPersistRejectsMalformedCanonicalJSONOnRetry(t *testing.T) {
	reporter, root := testReporter(t)
	evidence := testEvidence()
	if _, err := reporter.Persist(context.Background(), evidence); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(reportJSONPath(root), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := reporter.Persist(context.Background(), evidence); err == nil {
		t.Fatal("Persist accepted malformed existing JSON")
	}
}

func TestRecoverRejectsMissingNestedRequiredFields(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(map[string]any)
	}{
		{
			name: "inspect container id",
			mutate: func(value map[string]any) {
				delete(value["inspect"].(map[string]any)["value"].(map[string]any), "container_id")
			},
		},
		{
			name: "cgroup local events",
			mutate: func(value map[string]any) {
				delete(value["current_cgroup"].(map[string]any)["value"].(map[string]any), "memory_events_local")
			},
		},
		{
			name: "tcp established",
			mutate: func(value map[string]any) {
				frame := value["samples"].(map[string]any)["frames"].([]any)[0].(map[string]any)
				delete(frame["tcp_netns"].(map[string]any)["value"].(map[string]any), "established")
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			reporter, root := testReporter(t)
			if _, err := reporter.Persist(context.Background(), testEvidence()); err != nil {
				t.Fatal(err)
			}
			data := readReportJSON(t, root)
			test.mutate(data)
			rewritten, err := json.MarshalIndent(data, "", "  ")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(reportJSONPath(root), append(rewritten, '\n'), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := reporter.Recover(context.Background(), testReportID); err == nil {
				t.Fatal("Recover accepted canonical JSON with a missing nested field")
			}
		})
	}
}
