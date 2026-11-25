package main

import (
	"fmt"
	"time"
)

type FaultMode string

const (
	FaultModeNone      FaultMode = "none"
	FaultModeProbeFail FaultMode = "probe_fail"
	FaultModeSlow      FaultMode = "slow"
	FaultModeError5xx  FaultMode = "error_5xx"
	FaultModeOOM       FaultMode = "oom"
)

type Config struct {
	ListenAddress   string
	FaultMode       FaultMode
	SlowDuration    time.Duration
	ShutdownTimeout time.Duration
	Service         string
	Version         string
	Slot            string
}

func LoadConfig(getenv func(string) string) (Config, error) {
	if getenv == nil {
		getenv = func(string) string {
			return ""
		}
	}

	config := Config{
		ListenAddress:   ":8080",
		SlowDuration:    2 * time.Second,
		ShutdownTimeout: 10 * time.Second,
		Service:         getenv("DEPLOYPULSE_SERVICE"),
		Version:         getenv("DEPLOYPULSE_VERSION"),
		Slot:            getenv("DEPLOYPULSE_SLOT"),
	}

	mode := FaultMode(getenv("FAULT_MODE"))
	if mode == "" {
		mode = FaultModeNone
	}
	switch mode {
	case FaultModeNone, FaultModeProbeFail, FaultModeSlow, FaultModeError5xx, FaultModeOOM:
		config.FaultMode = mode
	default:
		return Config{}, fmt.Errorf("invalid FAULT_MODE %q", mode)
	}

	if raw := getenv("DEMO_SLOW_DURATION"); raw != "" {
		duration, err := time.ParseDuration(raw)
		if err != nil {
			return Config{}, fmt.Errorf("invalid DEMO_SLOW_DURATION %q: %w", raw, err)
		}
		if duration <= 0 || duration > 20*time.Second {
			return Config{}, fmt.Errorf("DEMO_SLOW_DURATION must be greater than zero and at most 20s")
		}
		config.SlowDuration = duration
	}

	if raw := getenv("APP_SHUTDOWN_TIMEOUT"); raw != "" {
		duration, err := time.ParseDuration(raw)
		if err != nil {
			return Config{}, fmt.Errorf("invalid APP_SHUTDOWN_TIMEOUT %q: %w", raw, err)
		}
		if duration <= 0 {
			return Config{}, fmt.Errorf("APP_SHUTDOWN_TIMEOUT must be greater than zero")
		}
		config.ShutdownTimeout = duration
	}

	return config, nil
}
