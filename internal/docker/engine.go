package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/jsonstream"
	"github.com/moby/moby/client"
	"github.com/moshe-233/DeployPulse/internal/domain"
	"github.com/opencontainers/go-digest"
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

func (a *Adapter) EnsureNetwork(ctx context.Context, name string) (Network, error) {
	if err := a.validate(ctx); err != nil {
		return Network{}, err
	}
	inspected, err := a.client.NetworkInspect(ctx, name, client.NetworkInspectOptions{})
	if err == nil {
		return Network{ID: inspected.Network.ID, Name: inspected.Network.Name}, nil
	}
	if !cerrdefs.IsNotFound(err) {
		return Network{}, fmt.Errorf("docker: inspect network %q: %w", name, err)
	}
	created, err := a.client.NetworkCreate(ctx, name, client.NetworkCreateOptions{Driver: "bridge", Scope: "local"})
	if err != nil {
		return Network{}, fmt.Errorf("docker: create network %q: %w", name, err)
	}
	return Network{ID: created.ID, Name: name}, nil
}

func (a *Adapter) InspectNetwork(ctx context.Context, name string) (Network, error) {
	if err := a.validate(ctx); err != nil {
		return Network{}, err
	}
	inspected, err := a.client.NetworkInspect(ctx, name, client.NetworkInspectOptions{})
	if err != nil {
		return Network{}, fmt.Errorf("docker: inspect network %q: %w", name, err)
	}
	return Network{ID: inspected.Network.ID, Name: inspected.Network.Name}, nil
}

func (a *Adapter) RemoveNetwork(ctx context.Context, id string) error {
	if err := a.validate(ctx); err != nil {
		return err
	}
	if _, err := a.client.NetworkRemove(ctx, id, client.NetworkRemoveOptions{}); err != nil {
		return fmt.Errorf("docker: remove network %q: %w", id, err)
	}
	return nil
}

func (a *Adapter) Build(ctx context.Context, spec BuildSpec) (domain.Artifact, error) {
	if err := a.validate(ctx); err != nil {
		return domain.Artifact{}, err
	}
	if spec.Context == nil {
		return domain.Artifact{}, errors.New("docker: build context must not be nil")
	}
	result, err := a.client.ImageBuild(ctx, readerOnly{Reader: spec.Context}, client.ImageBuildOptions{
		Tags:       []string{spec.Tag},
		Dockerfile: spec.Dockerfile,
		Labels:     spec.Labels,
	})
	if err != nil {
		return domain.Artifact{}, fmt.Errorf("docker: build image %q: %w", spec.Tag, err)
	}
	if result.Body == nil {
		return domain.Artifact{}, errors.New("docker: build returned nil response body")
	}

	frameErr, decodeErr := drainBuildStream(result.Body)
	if decodeErr != nil {
		return domain.Artifact{}, fmt.Errorf("docker: read build response: %w", decodeErr)
	}
	if frameErr != nil {
		return domain.Artifact{}, frameErr
	}

	inspected, err := a.client.ImageInspect(ctx, spec.Tag)
	if err != nil {
		return domain.Artifact{}, fmt.Errorf("docker: inspect built image %q: %w", spec.Tag, err)
	}
	digestValue, err := validSHA256(inspected.ID)
	if err != nil {
		return domain.Artifact{}, fmt.Errorf("docker: inspect built image %q: %w", spec.Tag, err)
	}
	return domain.Artifact{ImageTag: spec.Tag, ImageSHA256: digestValue}, nil
}

func (a *Adapter) InspectImage(ctx context.Context, tag string) (domain.Artifact, error) {
	if err := a.validate(ctx); err != nil {
		return domain.Artifact{}, err
	}
	inspected, err := a.client.ImageInspect(ctx, tag)
	if err != nil {
		return domain.Artifact{}, fmt.Errorf("docker: inspect image %q: %w", tag, err)
	}
	digestValue, err := validSHA256(inspected.ID)
	if err != nil {
		return domain.Artifact{}, fmt.Errorf("docker: inspect image %q: %w", tag, err)
	}
	return domain.Artifact{ImageTag: tag, ImageSHA256: digestValue}, nil
}

func (a *Adapter) validate(ctx context.Context) error {
	if ctx == nil {
		return errors.New("docker: context must not be nil")
	}
	if a == nil || a.client == nil {
		return errors.New("docker: adapter is not initialized")
	}
	return nil
}

type readerOnly struct {
	io.Reader
}

func validSHA256(value string) (string, error) {
	parsed, err := digest.Parse(value)
	if err != nil || parsed.Algorithm() != digest.SHA256 {
		return "", fmt.Errorf("invalid image digest %q", value)
	}
	return parsed.String(), nil
}

func drainBuildStream(body io.ReadCloser) (frameErr, decodeErr error) {
	decoder := json.NewDecoder(body)
	for {
		var frame struct {
			Error       string            `json:"error"`
			ErrorDetail *jsonstream.Error `json:"errorDetail"`
		}
		if err := decoder.Decode(&frame); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			decodeErr = err
			break
		}
		if (frame.Error != "" || frame.ErrorDetail != nil) && frameErr == nil {
			message := frame.Error
			if frame.ErrorDetail != nil && frame.ErrorDetail.Message != "" {
				if message != "" {
					message += ": "
				}
				message += frame.ErrorDetail.Message
			}
			frameErr = fmt.Errorf("docker: image build failed: %s", message)
		}
	}
	if err := body.Close(); err != nil && frameErr == nil && decodeErr == nil {
		decodeErr = err
	}
	return frameErr, decodeErr
}
