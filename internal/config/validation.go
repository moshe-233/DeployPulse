package config

import (
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var (
	envNameRE     = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)
	serviceNameRE = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
	repositoryRE  = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	branchRE      = regexp.MustCompile(`^refs/heads/[^\x00]+$`)
	imageRE       = regexp.MustCompile(`^[a-z0-9][a-z0-9/._-]*$`)
	dockerfileRE  = regexp.MustCompile(`^[A-Za-z0-9_./-]+$`)
	privateCIDRs  = []netip.Prefix{
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("172.16.0.0/12"),
		netip.MustParsePrefix("192.168.0.0/16"),
		netip.MustParsePrefix("fc00::/7"),
	}
)

func validateConfig(c Config, env map[string]string) error {
	if c.Version != 1 {
		return ruleError("version", "version must be 1")
	}
	if err := validateEnv("management.token_env", c.Management.TokenEnv, env); err != nil {
		return err
	}
	if err := validateEnv("webhooks.git_secret_env", c.Webhooks.GitSecretEnv, env); err != nil {
		return err
	}
	if c.Management.Listen == "" {
		return ruleError("management.listen", "listen address is required")
	}
	if c.Webhooks.Listen == "" {
		return ruleError("webhooks.listen", "listen address is required")
	}
	management, err := parseListener(c.Management.Listen, "management.listen")
	if err != nil {
		return err
	}
	webhook, err := parseListener(c.Webhooks.Listen, "webhooks.listen")
	if err != nil {
		return err
	}
	if webhook.host == "" || webhook.host == "0.0.0.0" || webhook.host == "::" || webhook.host == "[::]" {
		return ruleError("webhooks.listen", "webhook listener must bind a private host")
	}
	if !isPrivateIP(net.ParseIP(webhook.host)) {
		return ruleError("webhooks.listen", "webhook listener must bind a private IP")
	}
	if listenersCollide(management, webhook) {
		return ruleError("private_webhook", "management and webhook listeners collide")
	}
	if len(c.Webhooks.AllowedCIDRs) == 0 {
		return ruleError("webhooks.allowed_cidrs", "at least one CIDR is required")
	}
	for i, raw := range c.Webhooks.AllowedCIDRs {
		if err := validatePrivateCIDR(raw, fmt.Sprintf("webhooks.allowed_cidrs[%d]", i)); err != nil {
			return err
		}
	}
	if err := validateDuration(c.Webhooks.DedupWindow, "webhooks.dedup_window"); err != nil {
		return err
	}
	if c.Webhooks.MaxBodyBytes < 1024 || c.Webhooks.MaxBodyBytes > 16*1024*1024 {
		return ruleError("webhooks.max_body_bytes", "outside schema range")
	}
	if !strings.HasPrefix(c.Docker.Host, "unix:///") || len(c.Docker.Host) <= len("unix:///") {
		return ruleError("docker.host", "must be a unix socket URL")
	}
	if c.Docker.Network == "" {
		return ruleError("docker.network", "network is required")
	}
	if err := validateAbsolutePath(c.Storage.Path, "storage.path"); err != nil {
		return err
	}
	if c.Storage.BusyTimeoutMS < 5000 {
		return ruleError("storage.busy_timeout_ms", "must be at least 5000")
	}
	if c.Storage.MaxReadConnections < 1 || c.Storage.MaxReadConnections > 16 {
		return ruleError("storage.max_read_connections", "outside schema range")
	}
	storageDevice, err := runtimeDirectoryDevice(c.Storage.Path, "storage.path", true)
	if err != nil {
		return err
	}
	if c.Nginx.Container == "" {
		return ruleError("nginx.container", "container is required")
	}
	for _, p := range []struct{ name, value string }{{"nginx.host_config_dir", c.Nginx.HostConfigDir}, {"nginx.container_config_dir", c.Nginx.ContainerConfigDir}, {"nginx.targets_dir", c.Nginx.TargetsDir}} {
		if err := validateAbsolutePath(p.value, p.name); err != nil {
			return err
		}
		// Container paths belong to the container's filesystem namespace.
		if p.name == "nginx.container_config_dir" {
			continue
		}
		device, err := runtimeDirectoryDevice(p.value, p.name, false)
		if err != nil {
			return err
		}
		if device != storageDevice {
			return ruleError(p.name, "must share storage.path filesystem for atomic rename")
		}
	}
	if err := validateTrafficURL(c.Nginx.TrafficURL); err != nil {
		return err
	}
	if err := validateTiming(c.Timing); err != nil {
		return err
	}
	if c.Timing.FailureThreshold < 1 {
		return ruleError("timing.failure_threshold", "must be positive")
	}
	if err := validateDuration(c.Sampling.Interval, "sampling.interval"); err != nil {
		return err
	}
	sampling, _ := parseDuration(c.Sampling.Interval, "sampling.interval")
	if sampling < 200*time.Millisecond {
		return ruleError("sampling_min", "sampling interval is below 200ms")
	}
	if sampling > 5*time.Second {
		return ruleError("sampling_max", "sampling interval is above 5s")
	}
	if c.Sampling.Capacity < 1 || c.Sampling.Capacity > 4096 {
		return ruleError("sampling.capacity", "outside schema range")
	}
	if c.Sampling.MaxBytes < 1 || c.Sampling.MaxBytes > 2*1024*1024 {
		return ruleError("sampling.max_bytes", "outside schema range")
	}
	if len(c.Services) == 0 {
		return ruleError("services", "at least one service is required")
	}
	seenServices := map[string]bool{}
	for i, service := range c.Services {
		if err := validateService(service, i, seenServices); err != nil {
			return err
		}
	}
	return nil
}

func ruleError(path, message string) error { return fmt.Errorf("%s: %s", path, message) }

func validateEnv(path, name string, env map[string]string) error {
	if name == "" {
		return nil
	}
	if !envNameRE.MatchString(name) {
		return ruleError(path, "invalid environment variable name")
	}
	if env == nil || env[name] == "" {
		return ruleError(path, "named secret is missing or empty")
	}
	return nil
}

type listener struct {
	host     string
	port     int
	wildcard bool
}

func parseListener(raw, path string) (listener, error) {
	host, portText, err := net.SplitHostPort(raw)
	if err != nil || portText == "" {
		return listener{}, ruleError(path, "invalid listener address")
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1 || port > 65535 {
		return listener{}, ruleError(path, "invalid listener port")
	}
	cleanHost := strings.Trim(host, "[]")
	ip := net.ParseIP(cleanHost)
	if ip == nil && host != "" && host != "localhost" {
		return listener{}, ruleError(path, "listener host must be an IP address")
	}
	wildcard := cleanHost == "0.0.0.0" || cleanHost == "::" || cleanHost == ""
	return listener{host: cleanHost, port: port, wildcard: wildcard}, nil
}

func listenersCollide(a, b listener) bool {
	if a.port != b.port {
		return false
	}
	if a.wildcard || b.wildcard {
		return true
	}
	return a.host == b.host
}

func isPrivateIP(ip net.IP) bool { return ip != nil && ip.IsPrivate() }

func validatePrivateCIDR(raw, path string) error {
	network, err := netip.ParsePrefix(raw)
	if err != nil {
		return ruleError(path, "invalid CIDR")
	}
	network = network.Masked()
	for _, private := range privateCIDRs {
		if network.Bits() >= private.Bits() && private.Contains(network.Addr()) {
			return nil
		}
	}
	return ruleError("private_webhook", "allowed CIDR must be entirely within RFC1918 or IPv6 ULA")
}

func validateTrafficURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.Host == "" || u.User != nil {
		return ruleError("nginx.traffic_url", "must be an HTTP URL")
	}
	if u.Port() != "" {
		p, err := strconv.Atoi(u.Port())
		if err != nil || p < 1 || p > 65535 {
			return ruleError("nginx.traffic_url", "invalid port")
		}
	}
	return nil
}

func validateTiming(t Timing) error {
	values := []struct {
		path  string
		value Duration
	}{
		{"timing.max_request_duration", t.MaxRequestDuration}, {"timing.app_shutdown_timeout", t.AppShutdownTimeout}, {"timing.drain_timeout", t.DrainTimeout}, {"timing.docker_stop_timeout", t.DockerStopTimeout},
		{"timing.observe_duration", t.ObserveDuration}, {"timing.scrape_interval", t.ScrapeInterval}, {"timing.eval_interval", t.EvalInterval}, {"timing.alert_for", t.AlertFor}, {"timing.group_wait", t.GroupWait}, {"timing.delivery_margin", t.DeliveryMargin}, {"timing.cooldown", t.Cooldown},
	}
	parsed := make([]time.Duration, len(values))
	for i, v := range values {
		var err error
		parsed[i], err = parseDuration(v.value, v.path)
		if err != nil {
			return err
		}
	}
	if !(parsed[0] < parsed[1]) {
		return ruleError("A1", "max_request_duration must be less than app_shutdown_timeout")
	}
	if !(parsed[1] < parsed[2]) {
		return ruleError("A2", "app_shutdown_timeout must be less than drain_timeout")
	}
	if !(parsed[2] < parsed[3]) {
		return ruleError("A3", "drain_timeout must be less than docker_stop_timeout")
	}
	sum, err := checkedAdd(parsed[5], parsed[6], parsed[7], parsed[8], parsed[9], parsed[5])
	if err != nil {
		return ruleError("B", "duration sum overflow")
	}
	if parsed[4] <= sum {
		return ruleError("B", "observe_duration must exceed observation budget")
	}
	return nil
}

func checkedAdd(values ...time.Duration) (time.Duration, error) {
	var total time.Duration
	for _, value := range values {
		if value > 0 && total > time.Duration(1<<63-1)-value {
			return 0, fmt.Errorf("overflow")
		}
		total += value
	}
	return total, nil
}

func parseDuration(raw Duration, path string) (time.Duration, error) {
	s := string(raw)
	if s == "" {
		return 0, ruleError(path, "duration is required")
	}
	var unit time.Duration
	for _, candidate := range []struct {
		suffix string
		unit   time.Duration
	}{{"ms", time.Millisecond}, {"s", time.Second}, {"m", time.Minute}, {"h", time.Hour}} {
		if strings.HasSuffix(s, candidate.suffix) {
			unit = candidate.unit
			s = strings.TrimSuffix(s, candidate.suffix)
			break
		}
	}
	if unit == 0 || !regexp.MustCompile(`^[0-9]+$`).MatchString(s) {
		return 0, ruleError(path, "duration must be an integer with ms, s, m or h")
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 || n > int64((time.Duration(1<<63-1))/unit) {
		return 0, ruleError(path, "duration is zero, negative or overflows")
	}
	return time.Duration(n) * unit, nil
}

func validateDuration(raw Duration, path string) error {
	_, err := parseDuration(raw, path)
	return err
}

func validateService(s Service, index int, seen map[string]bool) error {
	prefix := fmt.Sprintf("services[%d]", index)
	if !serviceNameRE.MatchString(s.Name) {
		return ruleError(prefix+".name", "invalid service name")
	}
	if seen[s.Name] {
		return ruleError(prefix+".name", "duplicate service name")
	}
	seen[s.Name] = true
	if !repositoryRE.MatchString(s.Repository) {
		return ruleError(prefix+".repository", "invalid repository")
	}
	if err := validateAbsolutePath(s.ContextDir, prefix+".context_dir"); err != nil {
		return err
	}
	if err := validateContextAndDockerfile(s.ContextDir, s.Dockerfile, prefix); err != nil {
		return err
	}
	if !imageRE.MatchString(s.ImagePrefix) {
		return ruleError(prefix+".image_prefix", "invalid image prefix")
	}
	if s.MemoryBytes < 33554432 {
		return ruleError(prefix+".memory_bytes", "below minimum")
	}
	if s.MemorySwapBytes < 33554432 {
		return ruleError(prefix+".memory_swap_bytes", "below minimum")
	}
	if s.ContainerPort < 1 || s.ContainerPort > 65535 {
		return ruleError(prefix+".container_port", "outside port range")
	}
	if len(s.Branches) == 0 {
		return ruleError(prefix+".branches", "at least one branch is required")
	}
	branches := map[string]bool{}
	for _, branch := range s.Branches {
		if !branchRE.MatchString(branch) {
			return ruleError(prefix+".branches", "invalid branch")
		}
		if branches[branch] {
			return ruleError(prefix+".branches", "duplicate branch")
		}
		branches[branch] = true
	}
	if len(s.FaultModes) == 0 {
		return ruleError(prefix+".fault_modes", "at least one fault mode is required")
	}
	faults := map[string]bool{}
	for _, mode := range s.FaultModes {
		switch mode {
		case "none", "probe_fail", "slow", "error_5xx", "oom":
		default:
			return ruleError(prefix+".fault_modes", "invalid fault mode")
		}
		if faults[mode] {
			return ruleError(prefix+".fault_modes", "duplicate fault mode")
		}
		faults[mode] = true
	}
	if s.Probe.Kind != "http" && s.Probe.Kind != "tcp" {
		return ruleError(prefix+".probe.kind", "invalid probe kind")
	}
	if !strings.HasPrefix(s.Probe.Path, "/") {
		return ruleError(prefix+".probe.path", "probe path must start with /")
	}
	single, err := parseDuration(s.Probe.SingleTimeout, prefix+".probe.single_timeout")
	if err != nil {
		return err
	}
	interval, err := parseDuration(s.Probe.Interval, prefix+".probe.interval")
	if err != nil {
		return err
	}
	precheck, err := parseDuration(s.Probe.PrecheckTimeout, prefix+".probe.precheck_timeout")
	if err != nil {
		return err
	}
	if s.Probe.SuccessThreshold < 1 {
		return ruleError(prefix+".probe.success_threshold", "must be positive")
	}
	if single > precheck {
		return ruleError("probe_single", "single_timeout exceeds precheck_timeout")
	}
	if interval > 0 && int64(s.Probe.SuccessThreshold) > int64((time.Duration(1<<63-1))/interval) {
		return ruleError("probe_budget", "probe multiplication overflows")
	}
	if interval*time.Duration(s.Probe.SuccessThreshold) >= precheck {
		return ruleError("probe_budget", "probe budget must be less than precheck_timeout")
	}
	return nil
}

func validateAbsolutePath(path, field string) error {
	if path == "" || !filepath.IsAbs(path) || strings.IndexByte(path, 0) >= 0 {
		return ruleError(field, "must be an absolute path")
	}
	return nil
}

// Inspect only existing canonical directories; never create runtime paths.
func runtimeDirectoryDevice(path, field string, database bool) (uint64, error) {
	info, err := os.Stat(path)
	if err == nil {
		if database && info.IsDir() {
			return 0, ruleError(field, "database path is a directory")
		}
		if !database && !info.IsDir() {
			return 0, ruleError(field, "runtime path is not a directory")
		}
		canonical, err := filepath.EvalSymlinks(path)
		if err != nil {
			return 0, ruleError(field, "cannot resolve runtime path")
		}
		path = canonical
		if database {
			path = filepath.Dir(path)
		}
	} else if !os.IsNotExist(err) {
		return 0, ruleError(field, "cannot inspect path")
	}
	separator := string(filepath.Separator)
	parent := path
	for {
		parent = strings.TrimRight(parent, separator)
		if parent == "" {
			parent = separator
		}
		// Lstat distinguishes a missing directory from a dangling symlink.
		if _, err := os.Lstat(parent); err == nil {
			canonical, err := filepath.EvalSymlinks(parent)
			if err != nil {
				return 0, ruleError(field, "cannot resolve runtime directory")
			}
			info, err := os.Stat(canonical)
			if err != nil {
				return 0, ruleError(field, "cannot inspect runtime directory")
			}
			if !info.IsDir() {
				return 0, ruleError(field, "parent is not a directory")
			}
			stat, ok := info.Sys().(*syscall.Stat_t)
			if !ok {
				return 0, ruleError(field, "filesystem device metadata is unavailable")
			}
			return uint64(stat.Dev), nil
		} else if !os.IsNotExist(err) {
			return 0, ruleError(field, "cannot inspect parent")
		}
		// Do not lexically clean symlink/.. before resolving an existing prefix.
		separatorIndex := strings.LastIndexByte(parent, filepath.Separator)
		if separatorIndex < 0 || parent == separator {
			return 0, ruleError(field, "no existing parent directory")
		}
		parent = parent[:separatorIndex+1]
	}
}

func validateContextAndDockerfile(contextDir, dockerfile, prefix string) error {
	canonical, err := filepath.EvalSymlinks(contextDir)
	if err != nil {
		return ruleError(prefix+".context_dir", "context directory is missing or unreadable")
	}
	info, err := os.Stat(canonical)
	if err != nil || !info.IsDir() {
		return ruleError(prefix+".context_dir", "context directory is not a directory")
	}
	if dockerfile == "" || filepath.IsAbs(dockerfile) || !dockerfileRE.MatchString(dockerfile) {
		return ruleError(prefix+".dockerfile", "invalid Dockerfile path")
	}
	for _, part := range strings.Split(filepath.ToSlash(dockerfile), "/") {
		if part == ".." {
			return ruleError(prefix+".dockerfile", "Dockerfile escapes context")
		}
	}
	candidate := filepath.Join(canonical, filepath.FromSlash(dockerfile))
	resolved, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return ruleError(prefix+".dockerfile", "Dockerfile is missing or unreadable")
	}
	resolved, err = filepath.Abs(resolved)
	if err != nil {
		return ruleError(prefix+".dockerfile", "Dockerfile path is invalid")
	}
	rel, err := filepath.Rel(canonical, resolved)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return ruleError(prefix+".dockerfile", "Dockerfile escapes context")
	}
	info, err = os.Stat(resolved)
	if err != nil || info.IsDir() {
		return ruleError(prefix+".dockerfile", "Dockerfile is not a regular file")
	}
	return nil
}
