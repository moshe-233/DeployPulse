package observability

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/moshe-233/DeployPulse/internal/domain"
)

// DurableMetrics summarizes persisted control-plane metrics from SQLite.
type DurableMetrics struct {
	Services    []ServiceStateMetric
	Deployments []DeploymentCounterMetric
	Rollbacks   []DeploymentCounterMetric
	Incidents   []IncidentCounterMetric
}

type ServiceStateMetric struct {
	Service             string
	CircuitOpen         bool
	ConsecutiveFailures int64
}

type DeploymentCounterMetric struct {
	Service     string
	TriggerType string
	Result      string
	Count       int64
}

type IncidentCounterMetric struct {
	Service       string
	TriggerSource string
	Count         int64
}

type MetricsOptions struct {
	ProcRoot        string
	DiskPath        string
	LatestSnapshots func() []ContainerSnapshot
	DurableMetrics  func(context.Context) (DurableMetrics, error)
}

type rejectionKey struct {
	service string
	reason  string
}

// MetricsCollector renders Prometheus text exposition 0.0.4 for all control-plane metrics.
type MetricsCollector struct {
	options MetricsOptions

	mu         sync.Mutex
	rejections map[rejectionKey]int64
	traffic    map[domain.Identity]bool
}

func NewMetricsCollector(options MetricsOptions) *MetricsCollector {
	if options.ProcRoot == "" {
		options.ProcRoot = "/proc"
	}
	if options.DiskPath == "" {
		options.DiskPath = "."
	}
	return &MetricsCollector{
		options:    options,
		rejections: make(map[rejectionKey]int64),
		traffic:    make(map[domain.Identity]bool),
	}
}

func (c *MetricsCollector) RecordRejection(service, reason string) {
	if c == nil {
		return
	}
	if service == "" {
		service = "unknown"
	}
	if reason == "" {
		reason = "unknown"
	}
	c.mu.Lock()
	c.rejections[rejectionKey{service: service, reason: reason}]++
	c.mu.Unlock()
}

func (c *MetricsCollector) SetTrafficObserved(identity domain.Identity, observed bool) {
	if c == nil || identity.Service == "" || identity.DeployID == "" {
		return
	}
	c.mu.Lock()
	c.traffic[identity] = observed
	c.mu.Unlock()
}

func (c *MetricsCollector) Render(ctx context.Context) string {
	var b strings.Builder

	b.WriteString("# HELP deploypulse_up DeployPulse control plane availability\n")
	b.WriteString("# TYPE deploypulse_up gauge\n")
	b.WriteString("deploypulse_up 1\n")

	c.renderHostMetrics(&b)
	c.renderContainerMetrics(&b)
	c.renderDurableMetrics(ctx, &b)
	c.renderRejectionMetrics(&b)
	c.renderTrafficObservedMetrics(&b)

	return b.String()
}

func (c *MetricsCollector) renderHostMetrics(b *strings.Builder) {
	if cpuSeconds, ok := readHostCPUSeconds(filepath.Join(c.options.ProcRoot, "stat")); ok {
		b.WriteString("# HELP deploypulse_host_cpu_usage_seconds_total Host CPU usage in seconds\n")
		b.WriteString("# TYPE deploypulse_host_cpu_usage_seconds_total counter\n")
		fmt.Fprintf(b, "deploypulse_host_cpu_usage_seconds_total %s\n", formatFloat(cpuSeconds))
	}
	if memBytes, swapBytes, memOK, swapOK := readHostMemInfo(filepath.Join(c.options.ProcRoot, "meminfo")); memOK || swapOK {
		if memOK {
			b.WriteString("# HELP deploypulse_host_memory_bytes Host memory usage in bytes\n")
			b.WriteString("# TYPE deploypulse_host_memory_bytes gauge\n")
			fmt.Fprintf(b, "deploypulse_host_memory_bytes %d\n", memBytes)
		}
		if swapOK {
			b.WriteString("# HELP deploypulse_host_swap_bytes Host swap usage in bytes\n")
			b.WriteString("# TYPE deploypulse_host_swap_bytes gauge\n")
			fmt.Fprintf(b, "deploypulse_host_swap_bytes %d\n", swapBytes)
		}
	}
	if diskBytes, ok := readHostDiskAvailable(c.options.DiskPath); ok {
		b.WriteString("# HELP deploypulse_host_disk_available_bytes Host available disk bytes on storage filesystem\n")
		b.WriteString("# TYPE deploypulse_host_disk_available_bytes gauge\n")
		fmt.Fprintf(b, "deploypulse_host_disk_available_bytes %d\n", diskBytes)
	}
	if fdCount, ok := readHostFDCount(filepath.Join(c.options.ProcRoot, "sys", "fs", "file-nr")); ok {
		b.WriteString("# HELP deploypulse_host_fd_count Host allocated file descriptors\n")
		b.WriteString("# TYPE deploypulse_host_fd_count gauge\n")
		fmt.Fprintf(b, "deploypulse_host_fd_count %d\n", fdCount)
	}
}

func (c *MetricsCollector) renderContainerMetrics(b *strings.Builder) {
	if c.options.LatestSnapshots == nil {
		return
	}
	snapshots := c.options.LatestSnapshots()
	if len(snapshots) == 0 {
		return
	}
	sort.Slice(snapshots, func(i, j int) bool {
		return identityLess(snapshots[i].Identity, snapshots[j].Identity)
	})

	var cpuLines, memLines, limitLines, swapLines, fdLines, tcpLines, availLines []string
	for _, item := range snapshots {
		if !item.HasSample {
			continue
		}
		idLabels := formatIdentityLabels(item.Identity)
		f := item.Latest

		if f.CPUUsageNS.Status == "available" && f.CPUUsageNS.Value != nil {
			cpuLines = append(cpuLines, fmt.Sprintf("deploypulse_container_cpu_usage_seconds_total{%s} %s\n", idLabels, formatFloat(float64(*f.CPUUsageNS.Value)/1e9)))
			availLines = append(availLines, availabilityLine(idLabels, "cpu_usage_ns", true, "ok"))
		} else {
			availLines = append(availLines, availabilityLine(idLabels, "cpu_usage_ns", false, boundedReason(f.CPUUsageNS.UnavailableReason)))
		}

		if f.MemoryBytes.Status == "available" && f.MemoryBytes.Value != nil {
			memLines = append(memLines, fmt.Sprintf("deploypulse_container_memory_bytes{%s} %d\n", idLabels, *f.MemoryBytes.Value))
			availLines = append(availLines, availabilityLine(idLabels, "memory_bytes", true, "ok"))
		} else {
			availLines = append(availLines, availabilityLine(idLabels, "memory_bytes", false, boundedReason(f.MemoryBytes.UnavailableReason)))
		}

		if f.MemoryLimit.Status == "available" && f.MemoryLimit.Value != nil {
			if !f.MemoryLimit.Value.Unlimited && f.MemoryLimit.Value.Bytes != nil {
				limitLines = append(limitLines, fmt.Sprintf("deploypulse_container_memory_limit_bytes{%s} %d\n", idLabels, *f.MemoryLimit.Value.Bytes))
			}
			availLines = append(availLines, availabilityLine(idLabels, "memory_limit", true, "ok"))
		} else {
			availLines = append(availLines, availabilityLine(idLabels, "memory_limit", false, boundedReason(f.MemoryLimit.UnavailableReason)))
		}

		if f.SwapBytes.Status == "available" && f.SwapBytes.Value != nil {
			swapLines = append(swapLines, fmt.Sprintf("deploypulse_container_swap_bytes{%s} %d\n", idLabels, *f.SwapBytes.Value))
			availLines = append(availLines, availabilityLine(idLabels, "swap_bytes", true, "ok"))
		} else {
			availLines = append(availLines, availabilityLine(idLabels, "swap_bytes", false, boundedReason(f.SwapBytes.UnavailableReason)))
		}

		if f.FDCount.Status == "available" && f.FDCount.Value != nil {
			fdLines = append(fdLines, fmt.Sprintf("deploypulse_container_fd_count{%s} %d\n", idLabels, *f.FDCount.Value))
			availLines = append(availLines, availabilityLine(idLabels, "fd_count", true, "ok"))
		} else {
			availLines = append(availLines, availabilityLine(idLabels, "fd_count", false, boundedReason(f.FDCount.UnavailableReason)))
		}

		if f.TCPNetNS.Status == "available" && f.TCPNetNS.Value != nil {
			var parsed struct {
				Established *uint64 `json:"established"`
			}
			if err := json.Unmarshal(*f.TCPNetNS.Value, &parsed); err == nil && parsed.Established != nil {
				tcpLines = append(tcpLines, fmt.Sprintf("deploypulse_container_tcp_established{%s} %d\n", idLabels, *parsed.Established))
				availLines = append(availLines, availabilityLine(idLabels, "tcp_netns", true, "ok"))
			} else {
				availLines = append(availLines, availabilityLine(idLabels, "tcp_netns", false, "invalid_data"))
			}
		} else {
			availLines = append(availLines, availabilityLine(idLabels, "tcp_netns", false, boundedReason(f.TCPNetNS.UnavailableReason)))
		}
	}

	writeSection(b, "deploypulse_container_cpu_usage_seconds_total", "counter", "Container CPU usage in seconds", cpuLines)
	writeSection(b, "deploypulse_container_memory_bytes", "gauge", "Container memory usage in bytes", memLines)
	writeSection(b, "deploypulse_container_memory_limit_bytes", "gauge", "Observed container cgroup memory.max limit in bytes", limitLines)
	writeSection(b, "deploypulse_container_swap_bytes", "gauge", "Container swap usage in bytes", swapLines)
	writeSection(b, "deploypulse_container_fd_count", "gauge", "Container open file descriptor count", fdLines)
	writeSection(b, "deploypulse_container_tcp_established", "gauge", "Established TCP sockets in container network namespace", tcpLines)
	writeSection(b, "deploypulse_collection_available", "gauge", "Container metric collection availability (1=available, 0=unavailable)", availLines)
}

func (c *MetricsCollector) renderDurableMetrics(ctx context.Context, b *strings.Builder) {
	if c.options.DurableMetrics == nil {
		return
	}
	durable, err := c.options.DurableMetrics(ctx)
	if err != nil {
		return
	}
	var circuitLines, failLines, deployLines, rollbackLines, incidentLines []string
	for _, svc := range durable.Services {
		openVal := 0
		if svc.CircuitOpen {
			openVal = 1
		}
		label := fmt.Sprintf(`service="%s"`, escapeLabel(svc.Service))
		circuitLines = append(circuitLines, fmt.Sprintf("deploypulse_circuit_open{%s} %d\n", label, openVal))
		failLines = append(failLines, fmt.Sprintf("deploypulse_consecutive_failures{%s} %d\n", label, svc.ConsecutiveFailures))
	}
	for _, item := range durable.Deployments {
		deployLines = append(deployLines, fmt.Sprintf(
			`deploypulse_deployments_total{service="%s",trigger_type="%s",result="%s"} %d`+"\n",
			escapeLabel(item.Service), escapeLabel(item.TriggerType), escapeLabel(item.Result), item.Count,
		))
	}
	for _, item := range durable.Rollbacks {
		rollbackLines = append(rollbackLines, fmt.Sprintf(
			`deploypulse_rollbacks_total{service="%s",trigger_type="%s",result="%s"} %d`+"\n",
			escapeLabel(item.Service), escapeLabel(item.TriggerType), escapeLabel(item.Result), item.Count,
		))
	}
	for _, item := range durable.Incidents {
		incidentLines = append(incidentLines, fmt.Sprintf(
			`deploypulse_incidents_total{service="%s",trigger_source="%s"} %d`+"\n",
			escapeLabel(item.Service), escapeLabel(item.TriggerSource), item.Count,
		))
	}

	writeSection(b, "deploypulse_deployments_total", "counter", "Terminal deployments by service, trigger type, and result", deployLines)
	writeSection(b, "deploypulse_rollbacks_total", "counter", "Terminal rollbacks by service, trigger type, and result", rollbackLines)
	writeSection(b, "deploypulse_incidents_total", "counter", "Unique persisted incidents by service and trigger source", incidentLines)
	writeSection(b, "deploypulse_circuit_open", "gauge", "Whether service circuit breaker is open (1=open, 0=closed)", circuitLines)
	writeSection(b, "deploypulse_consecutive_failures", "gauge", "Consecutive qualifying deployment failures per service", failLines)
}

func (c *MetricsCollector) renderRejectionMetrics(b *strings.Builder) {
	c.mu.Lock()
	keys := make([]rejectionKey, 0, len(c.rejections))
	for key := range c.rejections {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].service != keys[j].service {
			return keys[i].service < keys[j].service
		}
		return keys[i].reason < keys[j].reason
	})
	lines := make([]string, 0, len(keys))
	for _, key := range keys {
		lines = append(lines, fmt.Sprintf(
			`deploypulse_rejections_total{service="%s",reason="%s"} %d`+"\n",
			escapeLabel(key.service), escapeLabel(key.reason), c.rejections[key],
		))
	}
	c.mu.Unlock()
	writeSection(b, "deploypulse_rejections_total", "counter", "Pre-admission request rejections by service and reason", lines)
}

func (c *MetricsCollector) renderTrafficObservedMetrics(b *strings.Builder) {
	c.mu.Lock()
	ids := make([]domain.Identity, 0, len(c.traffic))
	for id := range c.traffic {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return identityLess(ids[i], ids[j]) })
	lines := make([]string, 0, len(ids))
	for _, id := range ids {
		val := 0
		if c.traffic[id] {
			val = 1
		}
		lines = append(lines, fmt.Sprintf("deploypulse_traffic_observed{%s} %d\n", formatIdentityLabels(id), val))
	}
	c.mu.Unlock()
	writeSection(b, "deploypulse_traffic_observed", "gauge", "Whether positive business traffic was observed for the deployment", lines)
}

func writeSection(b *strings.Builder, name, metricType, help string, lines []string) {
	if len(lines) == 0 {
		return
	}
	fmt.Fprintf(b, "# HELP %s %s\n", name, help)
	fmt.Fprintf(b, "# TYPE %s %s\n", name, metricType)
	for _, line := range lines {
		b.WriteString(line)
	}
}

func availabilityLine(idLabels, field string, available bool, reason string) string {
	val := 0
	if available {
		val = 1
	}
	return fmt.Sprintf(`deploypulse_collection_available{%s,field="%s",reason="%s"} %d`+"\n", idLabels, escapeLabel(field), escapeLabel(reason), val)
}

func boundedReason(raw string) string {
	lower := strings.ToLower(strings.TrimSpace(raw))
	switch {
	case lower == "":
		return "unavailable"
	case strings.Contains(lower, "eacces") || strings.Contains(lower, "permission denied"):
		return "eacces"
	case strings.Contains(lower, "enoent") || strings.Contains(lower, "no such file"):
		return "enoent"
	case strings.Contains(lower, "before_first_sample"):
		return "exited_before_first_sample"
	case strings.Contains(lower, "timeout") || strings.Contains(lower, "deadline"):
		return "timeout"
	case strings.Contains(lower, "budget"):
		return "memory_budget"
	default:
		return "unavailable"
	}
}

func formatIdentityLabels(id domain.Identity) string {
	return fmt.Sprintf(
		`service="%s",deploy_id="%s",version="%s",slot="%s"`,
		escapeLabel(id.Service), escapeLabel(id.DeployID), escapeLabel(id.Version), escapeLabel(string(id.Slot)),
	)
}

func identityLess(left, right domain.Identity) bool {
	if left.Service != right.Service {
		return left.Service < right.Service
	}
	if left.DeployID != right.DeployID {
		return left.DeployID < right.DeployID
	}
	if left.Version != right.Version {
		return left.Version < right.Version
	}
	return left.Slot < right.Slot
}

func escapeLabel(value string) string {
	replacer := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)
	return replacer.Replace(value)
}

func formatFloat(v float64) string {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return "0"
	}
	return strconv.FormatFloat(v, 'g', -1, 64)
}

func readHostCPUSeconds(statPath string) (float64, bool) {
	data, err := os.ReadFile(statPath)
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.HasPrefix(line, "cpu ") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 5 {
			return 0, false
		}
		var totalTicks uint64
		// user, nice, system, (skip idle=4, iowait=5), irq, softirq, steal
		for idx, raw := range fields[1:] {
			if idx == 3 || idx == 4 {
				continue
			}
			val, parseErr := strconv.ParseUint(raw, 10, 64)
			if parseErr != nil {
				return 0, false
			}
			totalTicks += val
		}
		return float64(totalTicks) / 100.0, true
	}
	return 0, false
}

func readHostMemInfo(meminfoPath string) (memUsed, swapUsed uint64, memOK, swapOK bool) {
	data, err := os.ReadFile(meminfoPath)
	if err != nil {
		return 0, 0, false, false
	}
	values := make(map[string]uint64)
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		key := strings.TrimSuffix(fields[0], ":")
		val, parseErr := strconv.ParseUint(fields[1], 10, 64)
		if parseErr != nil {
			continue
		}
		// /proc/meminfo reports kB
		values[key] = val * 1024
	}
	if total, ok := values["MemTotal"]; ok {
		if avail, hasAvail := values["MemAvailable"]; hasAvail && total >= avail {
			memUsed = total - avail
			memOK = true
		} else if free, hasFree := values["MemFree"]; hasFree && total >= free {
			memUsed = total - free
			memOK = true
		}
	}
	if swapTotal, ok := values["SwapTotal"]; ok {
		if swapFree, hasFree := values["SwapFree"]; hasFree && swapTotal >= swapFree {
			swapUsed = swapTotal - swapFree
			swapOK = true
		}
	}
	return memUsed, swapUsed, memOK, swapOK
}

func readHostDiskAvailable(path string) (uint64, bool) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return 0, false
	}
	if stat.Bsize <= 0 {
		return 0, false
	}
	return stat.Bavail * uint64(stat.Bsize), true
}

func readHostFDCount(fileNRPath string) (uint64, bool) {
	data, err := os.ReadFile(fileNRPath)
	if err != nil {
		return 0, false
	}
	fields := strings.Fields(string(data))
	if len(fields) < 1 {
		return 0, false
	}
	val, err := strconv.ParseUint(fields[0], 10, 64)
	if err != nil {
		return 0, false
	}
	return val, true
}
