package observability

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/moshe-233/DeployPulse/internal/domain"
)

func TestMetricsCollectorEmitsAllContractSeriesAndOmitsUnavailable(t *testing.T) {
	procRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(procRoot, "sys", "fs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(procRoot, "stat"), []byte("cpu  100 0 50 999 0 0 10 0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(procRoot, "meminfo"), []byte("MemTotal: 1000 kB\nMemAvailable: 400 kB\nSwapTotal: 200 kB\nSwapFree: 150 kB\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(procRoot, "sys", "fs", "file-nr"), []byte("128\t0\t65536\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cpuVal := uint64(2_500_000_000)
	memVal := uint64(123456)
	limitVal := uint64(33554432)
	swapVal := uint64(0)
	tcpRaw := json.RawMessage(`{"established":7}`)
	id := domain.Identity{Service: "demo", DeployID: "d_" + strings.Repeat("a", 32), Version: "v2", Slot: domain.Green}

	collector := NewMetricsCollector(MetricsOptions{
		ProcRoot: procRoot,
		DiskPath: procRoot,
		LatestSnapshots: func() []ContainerSnapshot {
			return []ContainerSnapshot{{
				Identity:    id,
				ContainerID: "ctr-1",
				HasSample:   true,
				Latest: Snapshot{
					CPUUsageNS:  Reading[uint64]{Status: "available", Value: &cpuVal},
					MemoryBytes: Reading[uint64]{Status: "available", Value: &memVal},
					MemoryLimit: Reading[MemoryLimit]{Status: "available", Value: &MemoryLimit{Unlimited: false, Bytes: &limitVal}},
					SwapBytes:   Reading[uint64]{Status: "available", Value: &swapVal},
					FDCount:     Reading[uint64]{Status: "unavailable", UnavailableReason: "EACCES: permission denied"},
					TCPNetNS:    Reading[json.RawMessage]{Status: "available", Value: &tcpRaw},
				},
			}}
		},
		DurableMetrics: func(context.Context) (DurableMetrics, error) {
			return DurableMetrics{
				Services:    []ServiceStateMetric{{Service: "demo", CircuitOpen: true, ConsecutiveFailures: 3}},
				Deployments: []DeploymentCounterMetric{{Service: "demo", TriggerType: "cli", Result: "succeeded", Count: 2}},
				Rollbacks:   []DeploymentCounterMetric{{Service: "demo", TriggerType: "auto_rollback", Result: "succeeded", Count: 1}},
				Incidents:   []IncidentCounterMetric{{Service: "demo", TriggerSource: "docker_oom", Count: 1}},
			}, nil
		},
	})
	collector.RecordRejection("demo", "circuit_open")
	collector.SetTrafficObserved(id, true)

	output := collector.Render(context.Background())

	required := []string{
		"deploypulse_host_cpu_usage_seconds_total 1.6",
		"deploypulse_host_memory_bytes 614400",
		"deploypulse_host_swap_bytes 51200",
		"deploypulse_host_disk_available_bytes ",
		"deploypulse_host_fd_count 128",
		`deploypulse_container_cpu_usage_seconds_total{service="demo",deploy_id="` + id.DeployID + `",version="v2",slot="green"} 2.5`,
		`deploypulse_container_memory_bytes{service="demo",deploy_id="` + id.DeployID + `",version="v2",slot="green"} 123456`,
		`deploypulse_container_memory_limit_bytes{service="demo",deploy_id="` + id.DeployID + `",version="v2",slot="green"} 33554432`,
		`deploypulse_container_swap_bytes{service="demo",deploy_id="` + id.DeployID + `",version="v2",slot="green"} 0`,
		`deploypulse_container_tcp_established{service="demo",deploy_id="` + id.DeployID + `",version="v2",slot="green"} 7`,
		`deploypulse_collection_available{service="demo",deploy_id="` + id.DeployID + `",version="v2",slot="green",field="fd_count",reason="eacces"} 0`,
		`deploypulse_deployments_total{service="demo",trigger_type="cli",result="succeeded"} 2`,
		`deploypulse_rollbacks_total{service="demo",trigger_type="auto_rollback",result="succeeded"} 1`,
		`deploypulse_rejections_total{service="demo",reason="circuit_open"} 1`,
		`deploypulse_incidents_total{service="demo",trigger_source="docker_oom"} 1`,
		`deploypulse_circuit_open{service="demo"} 1`,
		`deploypulse_consecutive_failures{service="demo"} 3`,
		`deploypulse_traffic_observed{service="demo",deploy_id="` + id.DeployID + `",version="v2",slot="green"} 1`,
	}
	for _, want := range required {
		if !strings.Contains(output, want) {
			t.Errorf("missing expected metric line %q\nfull output:\n%s", want, output)
		}
	}
	if strings.Contains(output, "deploypulse_container_fd_count{") {
		t.Fatalf("unavailable fd_count was zero-filled instead of omitted:\n%s", output)
	}
}

func TestMetricsCollectorOmitsUnlimitedMemoryLimitAndUnreadableHostProc(t *testing.T) {
	id := domain.Identity{Service: "demo", DeployID: "d_" + strings.Repeat("b", 32), Version: "v1", Slot: domain.Blue}
	collector := NewMetricsCollector(MetricsOptions{
		ProcRoot: filepath.Join(t.TempDir(), "missing-proc"),
		DiskPath: filepath.Join(t.TempDir(), "missing-disk"),
		LatestSnapshots: func() []ContainerSnapshot {
			return []ContainerSnapshot{{
				Identity:    id,
				ContainerID: "ctr-unlim",
				HasSample:   true,
				Latest: Snapshot{
					MemoryLimit: Reading[MemoryLimit]{Status: "available", Value: &MemoryLimit{Unlimited: true}},
				},
			}}
		},
	})
	output := collector.Render(context.Background())
	for _, forbidden := range []string{
		"deploypulse_container_memory_limit_bytes",
		"deploypulse_host_cpu_usage_seconds_total",
		"deploypulse_host_memory_bytes",
		"deploypulse_host_fd_count",
	} {
		if strings.Contains(output, forbidden) {
			t.Fatalf("forbidden zero-filled/unlimited metric %q appeared:\n%s", forbidden, output)
		}
	}
}
