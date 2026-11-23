package docker

import (
	"context"
	"errors"
	"fmt"

	"github.com/moby/moby/client"
)

// Adapter owns the direct Docker Engine SDK client used by the adapter layer.
type Adapter struct {
	client *client.Client
}

// New creates an Engine adapter for host and verifies that the daemon is
// reachable while negotiating the SDK API version.
func New(ctx context.Context, host string) (*Adapter, error) {
	if ctx == nil {
		return nil, errors.New("docker: context must not be nil")
	}
	if host == "" {
		return nil, errors.New("docker: host must not be empty")
	}

	apiClient, err := client.New(client.WithHost(host))
	if err != nil {
		return nil, fmt.Errorf("docker: create client: %w", err)
	}

	if _, err := apiClient.Ping(ctx, client.PingOptions{NegotiateAPIVersion: true}); err != nil {
		_ = apiClient.Close()
		return nil, fmt.Errorf("docker: negotiate API version: %w", err)
	}
	if _, err := apiClient.ServerVersion(ctx, client.ServerVersionOptions{}); err != nil {
		_ = apiClient.Close()
		return nil, fmt.Errorf("docker: query server version: %w", err)
	}

	return &Adapter{client: apiClient}, nil
}

// Close releases resources owned by the underlying SDK client.
func (a *Adapter) Close() error {
	if a == nil || a.client == nil {
		return nil
	}
	return a.client.Close()
}

// Ping verifies connectivity and returns the daemon API version reported by
// the SDK's ping response. The SDK retains the negotiated version internally.
func (a *Adapter) Ping(ctx context.Context) (string, error) {
	if ctx == nil {
		return "", errors.New("docker: context must not be nil")
	}
	if a == nil || a.client == nil {
		return "", errors.New("docker: adapter is not initialized")
	}

	result, err := a.client.Ping(ctx, client.PingOptions{NegotiateAPIVersion: true})
	if err != nil {
		return "", fmt.Errorf("docker: ping: %w", err)
	}
	return result.APIVersion, nil
}
