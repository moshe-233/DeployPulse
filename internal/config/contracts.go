// Package config owns loading and validation contracts. No loader is delivered
// in stage two. Durations use Go duration syntax; semantic rules live in
// contracts/config-rules.json and must be enforced at startup in stage three.
package config

import (
	"context"
	"io"
)

type Duration string
type Config struct {
	Version    int        `json:"version"`
	Management Management `json:"management"`
	Webhooks   Webhooks   `json:"webhooks"`
	Docker     Docker     `json:"docker"`
	Storage    Storage    `json:"storage"`
	Nginx      Nginx      `json:"nginx"`
	Timing     Timing     `json:"timing"`
	Sampling   Sampling   `json:"sampling"`
	Services   []Service  `json:"services"`
}
type Management struct {
	Listen   string `json:"listen"`
	TokenEnv string `json:"token_env"`
}
type Webhooks struct {
	Listen       string   `json:"listen"`
	AllowedCIDRs []string `json:"allowed_cidrs"`
	GitSecretEnv string   `json:"git_secret_env"`
	DedupWindow  Duration `json:"dedup_window"`
	MaxBodyBytes int64    `json:"max_body_bytes"`
}
type Docker struct {
	Host    string `json:"host"`
	Network string `json:"network"`
}
type Storage struct {
	Path               string `json:"path"`
	BusyTimeoutMS      int64  `json:"busy_timeout_ms"`
	MaxReadConnections int    `json:"max_read_connections"`
}
type Nginx struct {
	Container          string `json:"container"`
	HostConfigDir      string `json:"host_config_dir"`
	ContainerConfigDir string `json:"container_config_dir"`
	TrafficURL         string `json:"traffic_url"`
	TargetsDir         string `json:"targets_dir"`
}
type Timing struct {
	MaxRequestDuration         Duration `json:"max_request_duration"`
	AppShutdownTimeout         Duration `json:"app_shutdown_timeout"`
	DrainTimeout               Duration `json:"drain_timeout"`
	DockerStopTimeout          Duration `json:"docker_stop_timeout"`
	ObserveDuration            Duration `json:"observe_duration"`
	ScrapeInterval             Duration `json:"scrape_interval"`
	EvalInterval               Duration `json:"eval_interval"`
	AlertFor                   Duration `json:"alert_for"`
	GroupWait                  Duration `json:"group_wait"`
	DeliveryMargin             Duration `json:"delivery_margin"`
	Cooldown                   Duration `json:"cooldown"`
	FailureThreshold           int      `json:"failure_threshold"`
}
type Sampling struct {
	Interval Duration `json:"interval"`
	Capacity int      `json:"capacity"`
	MaxBytes int64    `json:"max_bytes"`
}
type Service struct {
	Name            string   `json:"name"`
	Repository      string   `json:"repository"`
	ContextDir      string   `json:"context_dir"`
	Dockerfile      string   `json:"dockerfile"`
	Branches        []string `json:"branches"`
	ImagePrefix     string   `json:"image_prefix"`
	MemoryBytes     int64    `json:"memory_bytes"`
	MemorySwapBytes int64    `json:"memory_swap_bytes"`
	ContainerPort   int      `json:"container_port"`
	FaultModes      []string `json:"fault_modes"`
	Probe           Probe    `json:"probe"`
}
type Probe struct {
	Kind             string   `json:"kind"`
	Path             string   `json:"path"`
	SingleTimeout    Duration `json:"single_timeout"`
	Interval         Duration `json:"interval"`
	SuccessThreshold int      `json:"success_threshold"`
	PrecheckTimeout  Duration `json:"precheck_timeout"`
}

// Loader rejects unknown/duplicate YAML fields, multiple documents, missing
// secrets named by *_env, invalid paths/symlinks and every semantic rule.
// env is injected; errors never print secret values. It does no Docker/DB I/O.
type Loader interface {
	Load(context.Context, io.Reader, map[string]string) (Config, error)
}
