package deploy

import (
	"archive/tar"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/moshe-233/DeployPulse/internal/config"
	"github.com/moshe-233/DeployPulse/internal/domain"
)

func TestArchiveVerifiedContextReturnsExactWebhookCommitSnapshot(t *testing.T) {
	root, commit := newGitSourceFixture(t)
	service := gitSourceService(root)
	deployment := webhookDeployment(commit)

	reader, err := archiveVerifiedContext(context.Background(), service, deployment)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	tarReader := tar.NewReader(strings.NewReader(string(data)))
	found := false
	for {
		header, readErr := tarReader.Next()
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			t.Fatal(readErr)
		}
		if header.Name != "Dockerfile" {
			continue
		}
		body, readErr := io.ReadAll(tarReader)
		if readErr != nil {
			t.Fatal(readErr)
		}
		if string(body) != "FROM scratch\n" {
			t.Fatalf("Dockerfile snapshot = %q", body)
		}
		found = true
	}
	if !found {
		t.Fatal("snapshot does not contain Dockerfile")
	}
}

func TestArchiveVerifiedContextRejectsDirtyWorktree(t *testing.T) {
	root, commit := newGitSourceFixture(t)
	if err := os.WriteFile(filepath.Join(root, "Dockerfile"), []byte("FROM busybox\n"), 0600); err != nil {
		t.Fatal(err)
	}

	_, err := archiveVerifiedContext(context.Background(), gitSourceService(root), webhookDeployment(commit))
	if !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("dirty worktree error = %v, want conflict", err)
	}
}

func TestArchiveVerifiedContextRejectsRepositoryRefAndCommitMismatches(t *testing.T) {
	root, commit := newGitSourceFixture(t)
	tests := []struct {
		name       string
		service    config.Service
		deployment domain.Deployment
	}{
		{
			name:       "repository",
			service:    config.Service{Name: "demo", Repository: "other/repo", ContextDir: root, Branches: []string{"refs/heads/main"}},
			deployment: webhookDeployment(commit),
		},
		{
			name:       "commit",
			service:    gitSourceService(root),
			deployment: webhookDeployment(strings.Repeat("a", 40)),
		},
		{
			name:    "ref",
			service: gitSourceService(root),
			deployment: func() domain.Deployment {
				deployment := webhookDeployment(commit)
				deployment.SourceRef = "refs/heads/release"
				return deployment
			}(),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := archiveVerifiedContext(context.Background(), test.service, test.deployment)
			if !errors.Is(err, domain.ErrConflict) {
				t.Fatalf("error = %v, want conflict", err)
			}
		})
	}
}

func TestArchiveVerifiedContextRejectsCheckoutRemoteMismatch(t *testing.T) {
	root, commit := newGitSourceFixture(t)
	runGit(t, root, "remote", "set-url", "origin", "https://github.com/other/repo.git")

	_, err := archiveVerifiedContext(context.Background(), gitSourceService(root), webhookDeployment(commit))
	if !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("remote mismatch error = %v, want conflict", err)
	}
}

func TestArchiveVerifiedContextIgnoresIgnoredWorktreeAttributes(t *testing.T) {
	root, commit := newGitSourceFixture(t)
	excludePath := filepath.Join(root, ".git", "info", "exclude")
	exclude, err := os.OpenFile(excludePath, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := exclude.WriteString("\n.gitattributes\n"); err != nil {
		_ = exclude.Close()
		t.Fatal(err)
	}
	if err := exclude.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".gitattributes"), []byte("Dockerfile export-ignore\n"), 0600); err != nil {
		t.Fatal(err)
	}

	reader, err := archiveVerifiedContext(context.Background(), gitSourceService(root), webhookDeployment(commit))
	if err != nil {
		t.Fatal(err)
	}
	tarReader := tar.NewReader(reader)
	for {
		header, readErr := tarReader.Next()
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			t.Fatal(readErr)
		}
		if header.Name == "Dockerfile" {
			return
		}
	}
	t.Fatal("archive omitted committed Dockerfile because of ignored worktree attributes")
}

func TestWebhookBuildContextCannotUseUnverifiedOverride(t *testing.T) {
	root, commit := newGitSourceFixture(t)
	called := false
	coordinator := &coordinator{options: Options{
		BuildContext: func(config.Service) (io.Reader, error) {
			called = true
			return strings.NewReader("unverified"), nil
		},
	}}

	reader, err := coordinator.buildContext(context.Background(), gitSourceService(root), webhookDeployment(commit))
	if err != nil {
		t.Fatal(err)
	}
	if called {
		t.Fatal("webhook build context used the unverified override")
	}
	if _, err := io.ReadAll(reader); err != nil {
		t.Fatal(err)
	}
}

func newGitSourceFixture(t *testing.T) (string, string) {
	t.Helper()
	root := t.TempDir()
	runGit(t, root, "init", "-b", "main")
	runGit(t, root, "config", "user.email", "deploypulse@example.invalid")
	runGit(t, root, "config", "user.name", "DeployPulse Test")
	runGit(t, root, "remote", "add", "origin", "https://github.com/example/repo.git")
	if err := os.WriteFile(filepath.Join(root, "Dockerfile"), []byte("FROM scratch\n"), 0600); err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "add", "Dockerfile")
	runGit(t, root, "commit", "-m", "fixture")
	return root, strings.TrimSpace(runGit(t, root, "rev-parse", "HEAD"))
}

func gitSourceService(root string) config.Service {
	return config.Service{Name: "demo", Repository: "example/repo", ContextDir: root, Branches: []string{"refs/heads/main"}}
}

func webhookDeployment(commit string) domain.Deployment {
	return domain.Deployment{
		Service: "demo", Trigger: domain.Webhook, SourceRepository: "example/repo", SourceRef: "refs/heads/main",
		Artifact: domain.Artifact{Version: commit},
	}
}

func runGit(t *testing.T, root string, args ...string) string {
	t.Helper()
	command := exec.Command("git", append([]string{"-C", root}, args...)...)
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, output)
	}
	return string(output)
}
