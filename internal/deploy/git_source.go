package deploy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/moshe-233/DeployPulse/internal/config"
	"github.com/moshe-233/DeployPulse/internal/domain"
)

func archiveVerifiedContext(ctx context.Context, service config.Service, deployment domain.Deployment) (io.Reader, error) {
	if ctx == nil {
		return nil, errors.New("deploy: source verification context is nil")
	}
	if deployment.Trigger != domain.Webhook {
		return nil, fmt.Errorf("%w: verified source is required for webhook deployments", domain.ErrInvalidInput)
	}
	if service.ContextDir == "" || service.Repository == "" || len(service.Branches) == 0 ||
		deployment.SourceRepository == "" || deployment.SourceRef == "" || deployment.Artifact.Version == "" {
		return nil, fmt.Errorf("%w: incomplete webhook source proof", domain.ErrConflict)
	}
	if !contains(service.Branches, deployment.SourceRef) || deployment.SourceRepository != service.Repository {
		return nil, fmt.Errorf("%w: webhook source does not match configured repository and ref", domain.ErrConflict)
	}

	repository, err := gitOutput(ctx, service.ContextDir, "config", "--get", "remote.origin.url")
	if err != nil || normalizeGitHubRepository(repository) != service.Repository {
		return nil, fmt.Errorf("%w: checkout repository mismatch", domain.ErrConflict)
	}
	head, err := gitOutput(ctx, service.ContextDir, "rev-parse", "--verify", "HEAD")
	if err != nil || head != deployment.Artifact.Version {
		return nil, fmt.Errorf("%w: checkout HEAD does not match webhook commit", domain.ErrConflict)
	}
	ref, err := gitOutput(ctx, service.ContextDir, "symbolic-ref", "--quiet", "HEAD")
	if err != nil || ref != deployment.SourceRef {
		return nil, fmt.Errorf("%w: checkout ref does not match webhook ref", domain.ErrConflict)
	}
	refCommit, err := gitOutput(ctx, service.ContextDir, "rev-parse", "--verify", deployment.SourceRef)
	if err != nil || refCommit != deployment.Artifact.Version {
		return nil, fmt.Errorf("%w: configured ref does not point at webhook commit", domain.ErrConflict)
	}
	if clean, err := gitStatusClean(ctx, service.ContextDir); err != nil {
		return nil, err
	} else if !clean {
		return nil, fmt.Errorf("%w: checkout worktree is dirty", domain.ErrConflict)
	}

	archive, err := gitOutputBytes(ctx, service.ContextDir, "archive", "--format=tar", "--worktree-attributes", deployment.Artifact.Version)
	if err != nil {
		return nil, fmt.Errorf("%w: create verified source archive: %v", domain.ErrConflict, err)
	}

	finalHead, headErr := gitOutput(ctx, service.ContextDir, "rev-parse", "--verify", "HEAD")
	finalRef, refErr := gitOutput(ctx, service.ContextDir, "symbolic-ref", "--quiet", "HEAD")
	finalClean, cleanErr := gitStatusClean(ctx, service.ContextDir)
	if headErr != nil || refErr != nil || cleanErr != nil || !finalClean ||
		finalHead != deployment.Artifact.Version || finalRef != deployment.SourceRef {
		return nil, fmt.Errorf("%w: checkout changed during source archive", domain.ErrConflict)
	}
	return bytes.NewReader(archive), nil
}

func gitStatusClean(ctx context.Context, root string) (bool, error) {
	output, err := gitOutput(ctx, root, "status", "--porcelain=v1", "--untracked-files=all")
	if err != nil {
		return false, fmt.Errorf("%w: inspect checkout status: %v", domain.ErrConflict, err)
	}
	return output == "", nil
}

func gitOutput(ctx context.Context, root string, args ...string) (string, error) {
	output, err := gitOutputBytes(ctx, root, args...)
	return strings.TrimSpace(string(output)), err
}

func gitOutputBytes(ctx context.Context, root string, args ...string) ([]byte, error) {
	commandArgs := append([]string{"-C", filepath.Clean(root)}, args...)
	command := exec.CommandContext(ctx, "git", commandArgs...)
	output, err := command.Output()
	if err != nil {
		return nil, err
	}
	return output, nil
}

func normalizeGitHubRepository(remote string) string {
	remote = strings.TrimSpace(remote)
	if strings.HasPrefix(remote, "git@github.com:") {
		return strings.TrimSuffix(strings.TrimPrefix(remote, "git@github.com:"), ".git")
	}
	parsed, err := url.Parse(remote)
	if err != nil || parsed.Hostname() != "github.com" {
		return ""
	}
	return strings.TrimSuffix(strings.TrimPrefix(parsed.Path, "/"), ".git")
}

func contains(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}
