package config

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestValidationRules(t *testing.T) {
	cases := []struct {
		name, location string
		mutate         func(*Config)
	}{
		{"version", "version", func(c *Config) { c.Version = 2 }},
		{"listen empty", "management.listen", func(c *Config) { c.Management.Listen = "" }},
		{"bad env", "management.token_env", func(c *Config) { c.Management.TokenEnv = "bad_name" }},
		{"bad webhook env", "webhooks.git_secret_env", func(c *Config) { c.Webhooks.GitSecretEnv = "1BAD" }},
		{"empty network", "docker.network", func(c *Config) { c.Docker.Network = "" }},
		{"docker host", "docker.host", func(c *Config) { c.Docker.Host = "tcp://localhost:2375" }},
		{"empty unix socket", "docker.host", func(c *Config) { c.Docker.Host = "unix:///" }},
		{"body too small", "webhooks.max_body_bytes", func(c *Config) { c.Webhooks.MaxBodyBytes = 1023 }},
		{"body too large", "webhooks.max_body_bytes", func(c *Config) { c.Webhooks.MaxBodyBytes = 16777217 }},
		{"busy timeout", "storage.busy_timeout_ms", func(c *Config) { c.Storage.BusyTimeoutMS = 4999 }},
		{"connections low", "storage.max_read_connections", func(c *Config) { c.Storage.MaxReadConnections = 0 }},
		{"connections high", "storage.max_read_connections", func(c *Config) { c.Storage.MaxReadConnections = 17 }},
		{"nginx container", "nginx.container", func(c *Config) { c.Nginx.Container = "" }},
		{"traffic https", "nginx.traffic_url", func(c *Config) { c.Nginx.TrafficURL = "https://localhost/" }},
		{"traffic no host", "nginx.traffic_url", func(c *Config) { c.Nginx.TrafficURL = "http:///path" }},
		{"traffic invalid port", "nginx.traffic_url", func(c *Config) { c.Nginx.TrafficURL = "http://127.0.0.1:99999/" }},
		{"failure threshold", "timing.failure_threshold", func(c *Config) { c.Timing.FailureThreshold = 0 }},
		{"A1", "A1", func(c *Config) { c.Timing.MaxRequestDuration = "10s" }},
		{"A2", "A2", func(c *Config) { c.Timing.AppShutdownTimeout = "15s" }},
		{"A3", "A3", func(c *Config) { c.Timing.DrainTimeout = "20s" }},
		{"B equality", "B", func(c *Config) { c.Timing.ObserveDuration = "50s" }},
		{"B overflow", "B", func(c *Config) { c.Timing.ScrapeInterval = "5000000000s" }},
		{"sampling low", "sampling_min", func(c *Config) { c.Sampling.Interval = "199ms" }},
		{"sampling high", "sampling_max", func(c *Config) { c.Sampling.Interval = "5001ms" }},
		{"capacity low", "sampling.capacity", func(c *Config) { c.Sampling.Capacity = 0 }},
		{"capacity high", "sampling.capacity", func(c *Config) { c.Sampling.Capacity = 4097 }},
		{"payload low", "sampling.max_bytes", func(c *Config) { c.Sampling.MaxBytes = 0 }},
		{"payload high", "sampling.max_bytes", func(c *Config) { c.Sampling.MaxBytes = 2097153 }},
		{"no services", "services", func(c *Config) { c.Services = nil }},
		{"service duplicate", "services[1].name", func(c *Config) { c.Services = append(c.Services, c.Services[0]) }},
		{"service name", "services[0].name", func(c *Config) { c.Services[0].Name = "Bad" }},
		{"repository", "services[0].repository", func(c *Config) { c.Services[0].Repository = "https://github.com/a/b" }},
		{"branch", "services[0].branches", func(c *Config) { c.Services[0].Branches = []string{"main"} }},
		{"empty branches", "services[0].branches", func(c *Config) { c.Services[0].Branches = nil }},
		{"branch duplicate", "services[0].branches", func(c *Config) { c.Services[0].Branches = []string{"refs/heads/main", "refs/heads/main"} }},
		{"image prefix", "services[0].image_prefix", func(c *Config) { c.Services[0].ImagePrefix = "Bad:tag" }},
		{"memory", "services[0].memory_bytes", func(c *Config) { c.Services[0].MemoryBytes = 33554431 }},
		{"swap", "services[0].memory_swap_bytes", func(c *Config) { c.Services[0].MemorySwapBytes = 0 }},
		{"port low", "services[0].container_port", func(c *Config) { c.Services[0].ContainerPort = 0 }},
		{"port high", "services[0].container_port", func(c *Config) { c.Services[0].ContainerPort = 65536 }},
		{"fault mode", "services[0].fault_modes", func(c *Config) { c.Services[0].FaultModes = []string{"bad"} }},
		{"fault duplicate", "services[0].fault_modes", func(c *Config) { c.Services[0].FaultModes = []string{"oom", "oom"} }},
		{"empty fault modes", "services[0].fault_modes", func(c *Config) { c.Services[0].FaultModes = nil }},
		{"probe kind", "services[0].probe.kind", func(c *Config) { c.Services[0].Probe.Kind = "exec" }},
		{"probe path", "services[0].probe.path", func(c *Config) { c.Services[0].Probe.Path = "healthz" }},
		{"single timeout", "probe_single", func(c *Config) { c.Services[0].Probe.SingleTimeout = "31s" }},
		{"probe threshold", "services[0].probe.success_threshold", func(c *Config) { c.Services[0].Probe.SuccessThreshold = 0 }},
		{"probe budget", "probe_budget", func(c *Config) { c.Services[0].Probe.Interval = "10s" }},
		{"probe overflow", "probe_budget", func(c *Config) { c.Services[0].Probe.Interval = "5000000000s" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := configFixture(t)
			tc.mutate(&c)
			assertConfigError(t, validateConfig(c, configEnv()), tc.location)
		})
	}
}

func TestValidationValidBoundaries(t *testing.T) {
	for _, interval := range []Duration{"200ms", "5s"} {
		t.Run(string(interval), func(t *testing.T) {
			c := configFixture(t)
			c.Sampling.Interval = interval
			c.Docker.Network = "0s"
			c.Services[0].Probe.Kind = "tcp"
			c.Services[0].Probe.SingleTimeout = "30s"
			c.Management.TokenEnv = ""
			c.Webhooks.GitSecretEnv = ""
			if err := validateConfig(c, nil); err != nil {
				t.Fatalf("valid boundary: %v", err)
			}
		})
	}
}

func TestValidationSecrets(t *testing.T) {
	for _, name := range []string{"ADMIN_TOKEN", "DEPLOYPULSE_GIT_SECRET"} {
		for _, empty := range []bool{false, true} {
			c, env := configFixture(t), configEnv()
			if empty {
				env[name] = ""
			} else {
				delete(env, name)
			}
			field := "management.token_env"
			if name != "ADMIN_TOKEN" {
				field = "webhooks.git_secret_env"
			}
			assertConfigError(t, validateConfig(c, env), field)
		}
	}
}

func TestDurationSyntaxAndOverflow(t *testing.T) {
	for _, tc := range []struct {
		input Duration
		want  time.Duration
	}{
		{"1ms", time.Millisecond}, {"2s", 2 * time.Second}, {"3m", 3 * time.Minute}, {"4h", 4 * time.Hour}, {"0001s", time.Second}, {"9223372036854ms", 9223372036854000000},
	} {
		t.Run(string(tc.input), func(t *testing.T) {
			got, err := parseDuration(tc.input, "timing.cooldown")
			if err != nil || got != tc.want {
				t.Fatalf("duration got %v, err %v", got, err)
			}
		})
	}
	for _, value := range []Duration{"", "100", "300", "1", "0001", "0", "0s", "000ms", "-1s", "+1s", "1.5s", "1us", "1ns", "1d", "1m1s", "1 s", "9223372036855ms", "999999999999999999999999999999h"} {
		t.Run("reject/"+string(value), func(t *testing.T) {
			_, err := parseDuration(value, "timing.cooldown")
			assertConfigError(t, err, "timing.cooldown")
		})
	}
}

func TestPrivateCIDREntireNetwork(t *testing.T) {
	for _, raw := range []string{
		"172.16.0.1/8", "172.16.0.1/11", "192.168.0.1/8", "192.168.0.1/15",
		"10.0.0.1/7", "fd00::1/6", "fc00::1/6", "8.8.8.8/32", "2001:db8::1/128",
	} {
		t.Run("reject/"+raw, func(t *testing.T) {
			c := configFixture(t)
			c.Webhooks.AllowedCIDRs = []string{raw}
			assertConfigError(t, validateConfig(c, configEnv()), "private_webhook")
		})
	}
	for _, raw := range []string{
		"10.1.2.3/8", "10.255.255.255/32", "172.16.0.1/12", "172.31.255.1/24",
		"192.168.0.1/16", "192.168.255.255/32", "fc00::1/7", "fd00::1/8", "fd12:3456::1/64", "fdff::1/128",
	} {
		t.Run("accept/"+raw, func(t *testing.T) {
			c := configFixture(t)
			c.Webhooks.AllowedCIDRs = []string{raw}
			if err := validateConfig(c, configEnv()); err != nil {
				t.Fatalf("private subnet rejected: %v", err)
			}
		})
	}
}

func TestRuntimePathsSameFilesystem(t *testing.T) {
	base := configFixture(t)
	info, err := os.Stat(filepath.Dir(base.Services[0].ContextDir))
	if err != nil {
		t.Fatal(err)
	}
	baseStat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatal("device metadata unavailable for fixture")
	}
	// Read existing mounts only; no mount or directory creation is required.
	other := ""
	for _, candidate := range []string{"/dev/shm", "/proc", "/sys"} {
		info, err := os.Stat(candidate)
		if err != nil || !info.IsDir() {
			continue
		}
		if stat, ok := info.Sys().(*syscall.Stat_t); ok && stat.Dev != baseStat.Dev {
			other = candidate
			break
		}
	}
	if other == "" {
		t.Skip("requires an existing directory on a second device")
	}
	for _, field := range []string{"storage.path", "nginx.host_config_dir", "nginx.targets_dir"} {
		for _, kind := range []string{"missing", "existing", "symlink parent"} {
			t.Run(field+"/"+kind, func(t *testing.T) {
				c := configFixture(t)
				// Include a symlink so device comparison must follow the target.
				link := filepath.Join(c.Services[0].ContextDir, "other-device")
				if err := os.Symlink(other, link); err != nil {
					t.Fatal(err)
				}
				path := link
				if kind == "missing" {
					path = filepath.Join(link, filepath.Base(c.Services[0].ContextDir), "new-runtime")
					if _, err := os.Lstat(filepath.Dir(path)); !os.IsNotExist(err) {
						t.Fatalf("expected missing fixture parent: %v", err)
					}
				} else if kind == "symlink parent" {
					info, err := os.Stat(filepath.Dir(other))
					if err != nil {
						t.Fatal(err)
					}
					stat, ok := info.Sys().(*syscall.Stat_t)
					if !ok || stat.Dev == baseStat.Dev {
						t.Skip("second-device parent must also be on another device")
					}
					// Preserve .. for the kernel to resolve after the symlink.
					path = link + "/../" + filepath.Base(c.Services[0].ContextDir) + "/new-runtime"
				}
				switch field {
				case "storage.path":
					c.Storage.Path = path + "/deploypulse.sqlite"
					if kind == "symlink parent" {
						prefix, _, hasParent := strings.Cut(c.Storage.Path, "/../")
						if !hasParent {
							t.Fatalf("storage fixture lost symlink/..: %q", c.Storage.Path)
						}
						info, err := os.Stat(prefix + "/..")
						if err != nil {
							t.Fatal(err)
						}
						stat, ok := info.Sys().(*syscall.Stat_t)
						if !ok || stat.Dev == baseStat.Dev {
							t.Fatalf("storage fixture must resolve to another device: %q", c.Storage.Path)
						}
					}
				case "nginx.host_config_dir":
					c.Nginx.HostConfigDir = path
				case "nginx.targets_dir":
					c.Nginx.TargetsDir = path
				}
				assertConfigError(t, validateConfig(c, configEnv()), field)
				if kind != "existing" {
					if _, err := os.Lstat(path); !os.IsNotExist(err) {
						t.Fatalf("validation created runtime directory: %v", err)
					}
				}
			})
		}
	}
}

func TestRuntimeCanonicalPathsAndContainerBoundary(t *testing.T) {
	c := configFixture(t)
	dir := c.Services[0].ContextDir
	for _, name := range []string{"data", "nginx", "targets"} {
		if err := os.Mkdir(filepath.Join(dir, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(c.Storage.Path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(dir, "alias")
	if err := os.Symlink(dir, alias); err != nil {
		t.Fatal(err)
	}
	c.Storage.Path = filepath.Join(alias, "data", "deploypulse.sqlite")
	c.Nginx.HostConfigDir = filepath.Join(alias, "nginx")
	c.Nginx.TargetsDir = filepath.Join(alias, "targets", "missing", "nested")
	// This is an existing host file, but only denotes a container directory.
	c.Nginx.ContainerConfigDir = filepath.Join(dir, "Dockerfile")
	if err := validateConfig(c, configEnv()); err != nil {
		t.Fatalf("canonical same-device paths or container-only path rejected: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "targets", "missing")); !os.IsNotExist(err) {
		t.Fatalf("validation created missing runtime directory: %v", err)
	}
}

func TestRuntimeUncheckablePaths(t *testing.T) {
	for _, name := range []string{"dangling", "loop", "file parent"} {
		t.Run(name, func(t *testing.T) {
			c := configFixture(t)
			dir := c.Services[0].ContextDir
			path := filepath.Join(dir, "bad")
			switch name {
			case "dangling":
				if err := os.Symlink(filepath.Join(dir, "absent"), path); err != nil {
					t.Fatal(err)
				}
			case "loop":
				if err := os.Symlink(path, path); err != nil {
					t.Fatal(err)
				}
			case "file parent":
				path = filepath.Join(dir, "Dockerfile")
			}
			c.Nginx.HostConfigDir = filepath.Join(path, "new", "nested")
			assertConfigError(t, validateConfig(c, configEnv()), "nginx.host_config_dir")
		})
	}
}

func TestDurationEveryTypedField(t *testing.T) {
	mutations := []struct {
		field string
		set   func(*Config, Duration)
	}{
		{"webhooks.dedup_window", func(c *Config, d Duration) { c.Webhooks.DedupWindow = d }},
		{"timing.max_request_duration", func(c *Config, d Duration) { c.Timing.MaxRequestDuration = d }},
		{"timing.app_shutdown_timeout", func(c *Config, d Duration) { c.Timing.AppShutdownTimeout = d }},
		{"timing.drain_timeout", func(c *Config, d Duration) { c.Timing.DrainTimeout = d }},
		{"timing.docker_stop_timeout", func(c *Config, d Duration) { c.Timing.DockerStopTimeout = d }},
		{"timing.observe_duration", func(c *Config, d Duration) { c.Timing.ObserveDuration = d }},
		{"timing.scrape_interval", func(c *Config, d Duration) { c.Timing.ScrapeInterval = d }},
		{"timing.eval_interval", func(c *Config, d Duration) { c.Timing.EvalInterval = d }},
		{"timing.alert_for", func(c *Config, d Duration) { c.Timing.AlertFor = d }},
		{"timing.group_wait", func(c *Config, d Duration) { c.Timing.GroupWait = d }},
		{"timing.delivery_margin", func(c *Config, d Duration) { c.Timing.DeliveryMargin = d }},
		{"timing.cooldown", func(c *Config, d Duration) { c.Timing.Cooldown = d }},
		{"sampling.interval", func(c *Config, d Duration) { c.Sampling.Interval = d }},
		{"services[0].probe.single_timeout", func(c *Config, d Duration) { c.Services[0].Probe.SingleTimeout = d }},
		{"services[0].probe.interval", func(c *Config, d Duration) { c.Services[0].Probe.Interval = d }},
		{"services[0].probe.precheck_timeout", func(c *Config, d Duration) { c.Services[0].Probe.PrecheckTimeout = d }},
	}
	for _, m := range mutations {
		t.Run(m.field, func(t *testing.T) {
			c := configFixture(t)
			m.set(&c, "0s")
			assertConfigError(t, validateConfig(c, configEnv()), m.field)
		})
	}
}

func TestListenerAndCIDRValidation(t *testing.T) {
	for _, tc := range []struct {
		name, field string
		mutate      func(*Config)
	}{
		{"malformed", "management.listen", func(c *Config) { c.Management.Listen = "localhost" }},
		{"port zero", "management.listen", func(c *Config) { c.Management.Listen = "127.0.0.1:0" }},
		{"port service", "management.listen", func(c *Config) { c.Management.Listen = "127.0.0.1:http" }},
		{"port overflow", "webhooks.listen", func(c *Config) { c.Webhooks.Listen = "172.30.0.1:65536" }},
		{"wildcard clash", "private_webhook", func(c *Config) { c.Management.Listen = ":9081" }},
		{"ipv6 wildcard clash", "private_webhook", func(c *Config) { c.Management.Listen = "[::]:9081" }},
		{"same binding", "private_webhook", func(c *Config) { c.Management.Listen = c.Webhooks.Listen }},
		{"public webhook", "webhooks.listen", func(c *Config) { c.Webhooks.Listen = "8.8.8.8:9081" }},
		{"wildcard webhook", "webhooks.listen", func(c *Config) { c.Webhooks.Listen = "0.0.0.0:9081" }},
		{"malformed CIDR", "webhooks.allowed_cidrs", func(c *Config) { c.Webhooks.AllowedCIDRs = []string{"172.30.0.0"} }},
		{"public CIDR", "private_webhook", func(c *Config) { c.Webhooks.AllowedCIDRs = []string{"8.8.8.0/24"} }},
		{"broad private start", "private_webhook", func(c *Config) { c.Webhooks.AllowedCIDRs = []string{"10.0.0.0/7"} }},
		{"no CIDR", "webhooks.allowed_cidrs", func(c *Config) { c.Webhooks.AllowedCIDRs = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := configFixture(t)
			tc.mutate(&c)
			assertConfigError(t, validateConfig(c, configEnv()), tc.field)
		})
	}
	c := configFixture(t)
	c.Webhooks.Listen = "[fd00::1]:9081"
	c.Webhooks.AllowedCIDRs = []string{"fd00::/64"}
	if err := validateConfig(c, configEnv()); err != nil {
		t.Fatalf("IPv6 private: %v", err)
	}
}

func TestPathValidation(t *testing.T) {
	for _, tc := range []struct {
		name, field string
		mutate      func(*Config)
	}{
		{"relative DB", "storage.path", func(c *Config) { c.Storage.Path = "relative.sqlite" }},
		{"DB directory", "storage.path", func(c *Config) { c.Storage.Path = c.Services[0].ContextDir }},
		{"relative runtime", "nginx.host_config_dir", func(c *Config) { c.Nginx.HostConfigDir = "generated" }},
		{"relative container dir", "nginx.container_config_dir", func(c *Config) { c.Nginx.ContainerConfigDir = "generated" }},
		{"relative targets", "nginx.targets_dir", func(c *Config) { c.Nginx.TargetsDir = "targets" }},
		{"runtime file", "nginx.targets_dir", func(c *Config) { c.Nginx.TargetsDir = filepath.Join(c.Services[0].ContextDir, "Dockerfile") }},
		{"relative context", "services[0].context_dir", func(c *Config) { c.Services[0].ContextDir = "." }},
		{"missing context", "services[0].context_dir", func(c *Config) { c.Services[0].ContextDir += "/missing" }},
		{"file context", "services[0].context_dir", func(c *Config) { c.Services[0].ContextDir += "/Dockerfile" }},
		{"absolute Dockerfile", "services[0].dockerfile", func(c *Config) { c.Services[0].Dockerfile = "/Dockerfile" }},
		{"parent Dockerfile", "services[0].dockerfile", func(c *Config) { c.Services[0].Dockerfile = "sub/../Dockerfile" }},
		{"missing Dockerfile", "services[0].dockerfile", func(c *Config) { c.Services[0].Dockerfile = "missing" }},
		{"directory Dockerfile", "services[0].dockerfile", func(c *Config) { c.Services[0].Dockerfile = "." }},
		{"nul path", "storage.path", func(c *Config) { c.Storage.Path += "\x00" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := configFixture(t)
			tc.mutate(&c)
			assertConfigError(t, validateConfig(c, configEnv()), tc.field)
		})
	}
}

func TestPathSymlinkContainmentAndNoMutation(t *testing.T) {
	c := configFixture(t)
	dir := c.Services[0].ContextDir
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "Dockerfile"), []byte("outside"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "Dockerfile"), filepath.Join(dir, "escape")); err != nil {
		t.Fatal(err)
	}
	c.Services[0].Dockerfile = "escape"
	assertConfigError(t, validateConfig(c, configEnv()), "services[0].dockerfile")
	if err := os.Symlink(filepath.Join(dir, "Dockerfile"), filepath.Join(dir, "inside")); err != nil {
		t.Fatal(err)
	}
	c.Services[0].Dockerfile = "inside"
	if err := validateConfig(c, configEnv()); err != nil {
		t.Fatalf("contained symlink: %v", err)
	}
	alias := filepath.Join(outside, "context")
	if err := os.Symlink(dir, alias); err != nil {
		t.Fatal(err)
	}
	c.Services[0].ContextDir = alias
	if err := validateConfig(c, configEnv()); err != nil {
		t.Fatalf("canonical context: %v", err)
	}
	for _, path := range []string{filepath.Dir(c.Storage.Path), c.Nginx.HostConfigDir, c.Nginx.TargetsDir} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("validation mutated runtime path: %v", err)
		}
	}
}
