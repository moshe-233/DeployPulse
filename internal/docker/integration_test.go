//go:build docker_integration

package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"strings"
	"testing"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/client"
	"github.com/moshe-233/DeployPulse/internal/domain"
)

const integrationBaseImage = "sha256:a7dbc319b1438115a207e11930dc4bb3e643dcb3ec0bdd694bb36cd8fad289ec"

const integrationOwnerLabel = "deploypulse.integration_run"

func TestDockerEngineIntegration(t *testing.T) {
	if !dockerIntegrationOptedIn() {
		t.Fatal("Docker integration test requires DEPLOYPULSE_DOCKER_INTEGRATION=1")
	}

	host := os.Getenv("DEPLOYPULSE_DOCKER_HOST")
	if host == "" {
		host = "unix:///var/run/docker.sock"
	}
	runID := fmt.Sprintf("task5-%d-%d", time.Now().UnixNano(), os.Getpid())
	service := "task5-" + runID
	imageTag := "deploypulse-task5:" + runID
	networkName := "deploypulse-task5-" + runID
	ownerLabels := map[string]string{integrationOwnerLabel: runID}

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	adapter, err := New(ctx, host)
	if err != nil {
		t.Fatalf("Docker integration prerequisites unavailable at %q: %v", host, err)
	}
	var engine Engine = adapter

	var built domain.Artifact
	var network Network
	var containers []Container
	cleanup := func() error {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cleanupCancel()
		var cleanupErr error

		for _, created := range containers {
			inspected, inspectErr := adapter.client.ContainerInspect(cleanupCtx, created.ID, client.ContainerInspectOptions{})
			if inspectErr != nil {
				cleanupErr = errors.Join(cleanupErr, fmt.Errorf("inspect owned container %q for cleanup: %w", created.ID, inspectErr))
				continue
			}
			if inspected.Container.ID != created.ID || inspected.Container.Config == nil || !ownsIntegrationContainer(inspected.Container.Config.Labels, runID, service, built.ImageSHA256) {
				cleanupErr = errors.Join(cleanupErr, fmt.Errorf("container %q ownership mismatch during cleanup: labels=%v image=%q", created.ID, integrationContainerLabels(inspected), inspected.Container.Image))
				continue
			}
			if inspected.Container.State == nil {
				cleanupErr = errors.Join(cleanupErr, fmt.Errorf("container %q state unavailable during cleanup", created.ID))
				continue
			}
			if inspected.Container.State.Running {
				if err := engine.SignalTERM(cleanupCtx, created.ID); err != nil {
					cleanupErr = errors.Join(cleanupErr, fmt.Errorf("signal owned container %q during cleanup: %w", created.ID, err))
					continue
				}
				if _, err := engine.WaitExited(cleanupCtx, created.ID); err != nil {
					cleanupErr = errors.Join(cleanupErr, fmt.Errorf("wait owned container %q during cleanup: %w", created.ID, err))
					continue
				}
			}
			if err := engine.Remove(cleanupCtx, created.ID, runID); err != nil {
				cleanupErr = errors.Join(cleanupErr, fmt.Errorf("remove owned container %q: %w", created.ID, err))
			}
		}

		remaining, err := adapter.client.ContainerList(cleanupCtx, client.ContainerListOptions{All: true, Filters: make(client.Filters).Add("label", labelService+"="+service)})
		if err != nil {
			cleanupErr = errors.Join(cleanupErr, fmt.Errorf("list owned containers after cleanup: %w", err))
		} else if len(remaining.Items) != 0 {
			cleanupErr = errors.Join(cleanupErr, fmt.Errorf("owned containers remain after cleanup: %+v", remaining.Items))
		}

		ownerFilter := make(client.Filters).Add("label", integrationOwnerLabel+"="+runID)
		owned, err := adapter.client.ContainerList(cleanupCtx, client.ContainerListOptions{All: true, Filters: ownerFilter})
		if err != nil {
			cleanupErr = errors.Join(cleanupErr, fmt.Errorf("list integration-owned containers after final cleanup: %w", err))
		} else {
			t.Logf("owner_label_inventory_before_intermediate_cleanup=%d run_id=%s", len(owned.Items), runID)
			for _, summary := range owned.Items {
				inspected, inspectErr := adapter.client.ContainerInspect(cleanupCtx, summary.ID, client.ContainerInspectOptions{})
				if inspectErr != nil {
					cleanupErr = errors.Join(cleanupErr, fmt.Errorf("inspect integration-owned container %q: %w", summary.ID, inspectErr))
					continue
				}
				if inspected.Container.ID != summary.ID || inspected.Container.Config == nil || inspected.Container.Config.Labels[integrationOwnerLabel] != runID {
					cleanupErr = errors.Join(cleanupErr, fmt.Errorf("integration-owned container %q owner mismatch: labels=%v", summary.ID, integrationContainerLabels(inspected)))
					continue
				}
				if inspected.Container.State == nil {
					cleanupErr = errors.Join(cleanupErr, fmt.Errorf("integration-owned container %q state unavailable", summary.ID))
					continue
				}
				if inspected.Container.State.Running {
					if err := engine.SignalTERM(cleanupCtx, summary.ID); err != nil {
						cleanupErr = errors.Join(cleanupErr, fmt.Errorf("signal integration-owned container %q: %w", summary.ID, err))
						continue
					}
					if _, err := engine.WaitExited(cleanupCtx, summary.ID); err != nil {
						cleanupErr = errors.Join(cleanupErr, fmt.Errorf("wait integration-owned container %q: %w", summary.ID, err))
						continue
					}
				}
				if _, err := adapter.client.ContainerRemove(cleanupCtx, summary.ID, client.ContainerRemoveOptions{}); err != nil {
					cleanupErr = errors.Join(cleanupErr, fmt.Errorf("remove integration-owned container %q: %w", summary.ID, err))
				}
			}
		}
		finalOwned, err := adapter.client.ContainerList(cleanupCtx, client.ContainerListOptions{All: true, Filters: ownerFilter})
		if err != nil {
			cleanupErr = errors.Join(cleanupErr, fmt.Errorf("final integration-owned container inventory: %w", err))
		} else if len(finalOwned.Items) != 0 {
			cleanupErr = errors.Join(cleanupErr, fmt.Errorf("integration-owned containers remain after cleanup: %+v", finalOwned.Items))
		} else {
			t.Logf("owner_label_inventory_final=0 run_id=%s", runID)
		}

		networkLookup := network.ID
		if networkLookup == "" {
			networkLookup = networkName
		}
		if inspected, err := engine.InspectNetwork(cleanupCtx, networkLookup); err != nil {
			if !cerrdefs.IsNotFound(err) {
				cleanupErr = errors.Join(cleanupErr, fmt.Errorf("inspect owned network %q for cleanup: %w", networkLookup, err))
			}
		} else if inspected.Name != networkName || (network.ID != "" && inspected.ID != network.ID) {
			cleanupErr = errors.Join(cleanupErr, fmt.Errorf("network ownership mismatch during cleanup: got %+v", inspected))
		} else if err := engine.RemoveNetwork(cleanupCtx, inspected.ID); err != nil {
			cleanupErr = errors.Join(cleanupErr, fmt.Errorf("remove owned network %q: %w", inspected.ID, err))
		}
		if _, err := engine.InspectNetwork(cleanupCtx, networkName); err == nil || !cerrdefs.IsNotFound(err) {
			cleanupErr = errors.Join(cleanupErr, fmt.Errorf("owned network %q remains after cleanup: %v", networkName, err))
		}

		info, err := adapter.client.ImageInspect(cleanupCtx, imageTag)
		if err == nil {
			labels := imageLabels(info)
			if labels[integrationOwnerLabel] != runID || (built.ImageSHA256 != "" && info.ID != built.ImageSHA256) {
				cleanupErr = errors.Join(cleanupErr, fmt.Errorf("image ownership mismatch during cleanup: id=%q labels=%v", info.ID, labels))
			} else if _, err := adapter.client.ImageRemove(cleanupCtx, imageTag, client.ImageRemoveOptions{PruneChildren: false}); err != nil {
				cleanupErr = errors.Join(cleanupErr, fmt.Errorf("remove owned image %q: %w", imageTag, err))
			}
		} else if !cerrdefs.IsNotFound(err) {
			cleanupErr = errors.Join(cleanupErr, fmt.Errorf("inspect owned image %q for cleanup: %w", imageTag, err))
		}
		if _, err := adapter.client.ImageInspect(cleanupCtx, imageTag); err == nil || !cerrdefs.IsNotFound(err) {
			cleanupErr = errors.Join(cleanupErr, fmt.Errorf("owned image %q remains after cleanup: %v", imageTag, err))
		}
		return cleanupErr
	}
	t.Cleanup(func() {
		cleanupErr := cleanup()
		if err := adapter.Close(); err != nil {
			cleanupErr = errors.Join(cleanupErr, fmt.Errorf("close Docker adapter: %w", err))
		}
		if cleanupErr != nil {
			t.Errorf("Docker integration cleanup failed: %v", cleanupErr)
		} else {
			t.Logf("cleanup_verified=true run_id=%s", runID)
		}
	})

	pingAPI, err := engine.Ping(ctx)
	if err != nil {
		t.Fatalf("Ping(): %v", err)
	}
	server, err := adapter.client.ServerVersion(ctx, client.ServerVersionOptions{})
	if err != nil {
		t.Fatalf("ServerVersion(): %v", err)
	}
	negotiatedAPI := adapter.client.ClientVersion()
	if pingAPI == "" || server.Version == "" || server.APIVersion == "" || negotiatedAPI == "" {
		t.Fatalf("incomplete Engine negotiation evidence: server=%+v ping_api=%q negotiated_client_api=%q", server, pingAPI, negotiatedAPI)
	}
	if pingAPI != server.APIVersion || negotiatedAPI != pingAPI {
		t.Fatalf("API negotiation mismatch: server_api=%q ping_api=%q negotiated_client_api=%q", server.APIVersion, pingAPI, negotiatedAPI)
	}
	t.Logf("engine_version=%s server_api=%s ping_api=%s negotiated_client_api=%s host=%s", server.Version, server.APIVersion, pingAPI, negotiatedAPI, host)

	base, err := engine.InspectImage(ctx, integrationBaseImage)
	if err != nil {
		t.Fatalf("preloaded base image %s unavailable; refusing to pull: %v", integrationBaseImage, err)
	}
	if base.ImageSHA256 != integrationBaseImage {
		t.Fatalf("base image digest = %q, want %q", base.ImageSHA256, integrationBaseImage)
	}
	if _, err := adapter.client.ImageInspect(ctx, imageTag); err == nil || !cerrdefs.IsNotFound(err) {
		t.Fatalf("unique build tag %q is already present: %v", imageTag, err)
	}

	buildContext, err := integrationBuildContext(runID)
	if err != nil {
		t.Fatalf("build context: %v", err)
	}
	built, err = engine.Build(ctx, BuildSpec{Context: buildContext, Dockerfile: "Dockerfile", Tag: imageTag, Labels: ownerLabels})
	if err != nil {
		t.Fatalf("Build(): %v", err)
	}
	if built.ImageTag != imageTag || built.ImageSHA256 == "" {
		t.Fatalf("Build() artifact = %+v", built)
	}
	inspectedImage, err := engine.InspectImage(ctx, imageTag)
	if err != nil {
		t.Fatalf("ImageInspect(): %v", err)
	}
	if inspectedImage != built {
		t.Fatalf("ImageInspect() = %+v, Build() = %+v", inspectedImage, built)
	}
	info, err := adapter.client.ImageInspect(ctx, imageTag)
	if err != nil || info.Config == nil || info.Config.Labels[integrationOwnerLabel] != runID {
		t.Fatalf("built image ownership = id=%q labels=%v error=%v", info.ID, imageLabels(info), err)
	}

	if _, err := adapter.client.NetworkInspect(ctx, networkName, client.NetworkInspectOptions{}); err == nil || !cerrdefs.IsNotFound(err) {
		t.Fatalf("unique network name %q is already present: %v", networkName, err)
	}
	network, err = engine.EnsureNetwork(ctx, networkName)
	if err != nil {
		t.Fatalf("Network Create(%q): %v", networkName, err)
	}
	if network.ID == "" || network.Name != networkName {
		t.Fatalf("Network Create() = %+v", network)
	}
	inspectedNetwork, err := engine.InspectNetwork(ctx, network.ID)
	if err != nil {
		t.Fatalf("Network Inspect(): %v", err)
	}
	if inspectedNetwork != network {
		t.Fatalf("Network Inspect() = %+v, Create() = %+v", inspectedNetwork, network)
	}
	networkInfo, err := adapter.client.NetworkInspect(ctx, network.ID, client.NetworkInspectOptions{})
	if err != nil || networkInfo.Network.Name != networkName || networkInfo.Network.ID != network.ID || networkInfo.Network.Driver != "bridge" {
		t.Fatalf("private network facts = name=%q id=%q driver=%q error=%v", networkInfo.Network.Name, networkInfo.Network.ID, networkInfo.Network.Driver, err)
	}

	identities := []domain.Identity{
		{Service: service, DeployID: runID, Version: "task5", Slot: domain.Blue},
		{Service: service, DeployID: runID, Version: "task5", Slot: domain.Green},
	}
	eventSince := time.Now().Add(-2 * time.Second)
	stream, err := engine.Events(ctx, eventSince)
	if err != nil {
		t.Fatalf("Events(): %v", err)
	}
	for _, identity := range identities {
		created, createErr := engine.Create(ctx, ContainerSpec{Identity: identity, ImageSHA256: built.ImageSHA256, NetworkID: network.ID, MemoryBytes: 64 << 20, MemorySwapBytes: 64 << 20})
		if createErr != nil {
			_ = stream.Close()
			t.Fatalf("Container Create(%s): %v", identity.Slot, createErr)
		}
		containers = append(containers, created)
		if created.ID == "" || created.ImageSHA256 != built.ImageSHA256 || created.Identity != identity {
			_ = stream.Close()
			t.Fatalf("Container Create(%s) = %+v", identity.Slot, created)
		}
	}

	for _, created := range containers {
		if err := engine.Start(ctx, created.ID); err != nil {
			_ = stream.Close()
			t.Fatalf("Container Start(%q): %v", created.ID, err)
		}
	}
	startEvents := make(map[string]Event, len(containers))
	eventCtx, eventCancel := context.WithTimeout(ctx, 10*time.Second)
	for len(startEvents) != len(containers) {
		event, nextErr := stream.Next(eventCtx)
		if nextErr != nil {
			eventCancel()
			_ = stream.Close()
			t.Fatalf("Events start replay: %v", nextErr)
		}
		for _, created := range containers {
			if event.ContainerID == created.ID && event.Action == "start" {
				if event.At.IsZero() {
					eventCancel()
					_ = stream.Close()
					t.Fatalf("start event for %q has zero timestamp", created.ID)
				}
				if !ownsIntegrationContainer(event.Labels, runID, service, built.ImageSHA256) {
					eventCancel()
					_ = stream.Close()
					t.Fatalf("start event for %q has unexpected labels: %v", created.ID, event.Labels)
				}
				startEvents[created.ID] = event
			}
		}
	}
	eventCancel()
	if err := closeIntegrationEvents(stream); err != nil {
		t.Fatalf("close live Events(): %v", err)
	}

	for _, created := range containers {
		raw, rawErr := adapter.client.ContainerInspect(ctx, created.ID, client.ContainerInspectOptions{})
		if rawErr != nil {
			t.Fatalf("raw Container Inspect(%q): %v", created.ID, rawErr)
		}
		if raw.Container.HostConfig == nil || raw.Container.Config == nil || raw.Container.NetworkSettings == nil {
			t.Fatalf("container isolation facts for %q are unavailable", created.ID)
		}
		wantLabels := map[string]string{
			labelService:          service,
			labelDeployID:         runID,
			labelSlot:             string(created.Identity.Slot),
			labelVersion:          created.Identity.Version,
			labelImageHash:        built.ImageSHA256,
			integrationOwnerLabel: runID,
		}
		if raw.Container.State == nil {
			t.Fatalf("Container Inspect(%q) has no state", created.ID)
		}
		if !raw.Container.State.Running || raw.Container.Image != built.ImageSHA256 || !maps.Equal(raw.Container.Config.Labels, wantLabels) {
			t.Fatalf("Container Inspect(%q) facts = running=%v image=%q labels=%v", created.ID, raw.Container.State.Running, raw.Container.Image, raw.Container.Config.Labels)
		}
		if len(raw.Container.NetworkSettings.Networks) != 1 {
			t.Fatalf("container %q attached networks = %#v, want only %q", created.ID, raw.Container.NetworkSettings.Networks, network.ID)
		}
		for _, endpoint := range raw.Container.NetworkSettings.Networks {
			if endpoint == nil || endpoint.NetworkID != network.ID {
				t.Fatalf("container %q attached to unexpected network: %#v", created.ID, raw.Container.NetworkSettings.Networks)
			}
		}
		if raw.Container.HostConfig.Resources.Memory != 64<<20 || raw.Container.HostConfig.Resources.MemorySwap != 64<<20 || len(raw.Container.HostConfig.Binds) != 0 || len(raw.Container.HostConfig.PortBindings) != 0 || len(raw.Container.Mounts) != 0 || len(raw.Container.Config.ExposedPorts) != 0 {
			t.Fatalf("container isolation/limits for %q: memory=%d swap=%d binds=%v ports=%v mounts=%v exposed=%v", created.ID, raw.Container.HostConfig.Resources.Memory, raw.Container.HostConfig.Resources.MemorySwap, raw.Container.HostConfig.Binds, raw.Container.HostConfig.PortBindings, raw.Container.Mounts, raw.Container.Config.ExposedPorts)
		}
		stats, statsErr := engine.Stats(ctx, created.ID)
		if statsErr != nil || stats.ReadAt.IsZero() {
			t.Fatalf("Stats(%q) = %+v, %v", created.ID, stats, statsErr)
		}
		ready, readyErr := waitForIntegrationOutput(ctx, engine, created.ID, "READY")
		if readyErr != nil || !ready {
			t.Fatalf("Logs(%q) did not show READY: %v", created.ID, readyErr)
		}
	}

	execResult, err := engine.Exec(ctx, containers[0].ID, []string{"sh", "-c", "printf EXEC_OK"})
	if err != nil || execResult.ExitCode != 0 || string(execResult.Stdout) != "EXEC_OK" || len(execResult.Stderr) != 0 {
		t.Fatalf("Exec() = %+v, %v", execResult, err)
	}

	firstStart := startEvents[containers[0].ID]
	replay, err := engine.Events(ctx, firstStart.At.Add(-time.Nanosecond))
	if err != nil {
		t.Fatalf("Events(overlap since): %v", err)
	}
	replayCtx, replayCancel := context.WithTimeout(ctx, 10*time.Second)
	var replayed Event
	for replayed.ContainerID == "" {
		event, nextErr := replay.Next(replayCtx)
		if nextErr != nil {
			replayCancel()
			_ = replay.Close()
			t.Fatalf("Events(overlap replay): %v", nextErr)
		}
		if event.ContainerID == firstStart.ContainerID && event.Action == "start" {
			replayed = event
		}
	}
	replayCancel()
	if err := closeIntegrationEvents(replay); err != nil {
		t.Fatalf("close overlap Events(): %v", err)
	}
	if !replayed.At.Equal(firstStart.At) {
		t.Fatalf("overlap replay timestamp = %s, original = %s", replayed.At, firstStart.At)
	}
	t.Logf("start_event=%s replayed_event=%s container=%s", firstStart.At.Format(time.RFC3339Nano), replayed.At.Format(time.RFC3339Nano), firstStart.ContainerID)

	for _, created := range containers {
		if err := engine.SignalTERM(ctx, created.ID); err != nil {
			t.Fatalf("SignalTERM(%q): %v", created.ID, err)
		}
		code, waitErr := engine.WaitExited(ctx, created.ID)
		if waitErr != nil || code != 0 {
			t.Fatalf("WaitExited(%q) = %d, %v", created.ID, code, waitErr)
		}
		inspect, inspectErr := engine.Inspect(ctx, created.ID)
		if inspectErr != nil || inspect.Identity != created.Identity || inspect.ImageSHA256 != built.ImageSHA256 || inspect.Running || inspect.ExitCode != 0 {
			t.Fatalf("Container Inspect(%q) after exit = %+v, %v", created.ID, inspect, inspectErr)
		}
		logs, logsErr := readIntegrationLogs(ctx, engine, created.ID)
		if logsErr != nil || !strings.Contains(logs, "TERM_HANDLED") {
			t.Fatalf("Logs(%q) = %q, %v; want TERM_HANDLED", created.ID, logs, logsErr)
		}
		t.Logf("container=%s exit=%d TERM_HANDLED=true event_timestamp=%s", created.ID, code, startEvents[created.ID].At.Format(time.RFC3339Nano))
	}
}

func integrationBuildContext(runID string) (io.Reader, error) {
	var contextBuffer bytes.Buffer
	archive := tar.NewWriter(&contextBuffer)
	dockerfile := fmt.Sprintf("FROM %s\nLABEL %s=%s\nCMD [\"sh\", \"-c\", \"trap 'echo TERM_HANDLED; exit 0' TERM; echo READY; while :; do sleep 1; done\"]\n", integrationBaseImage, integrationOwnerLabel, runID)
	if err := archive.WriteHeader(&tar.Header{Name: "Dockerfile", Mode: 0600, Size: int64(len(dockerfile))}); err != nil {
		return nil, err
	}
	if _, err := archive.Write([]byte(dockerfile)); err != nil {
		return nil, err
	}
	if err := archive.Close(); err != nil {
		return nil, err
	}
	return bytes.NewReader(contextBuffer.Bytes()), nil
}

func waitForIntegrationOutput(ctx context.Context, engine Engine, id, want string) (bool, error) {
	deadline, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for {
		logs, err := readIntegrationLogs(deadline, engine, id)
		if err != nil {
			return false, err
		}
		if strings.Contains(logs, want) {
			return true, nil
		}
		select {
		case <-deadline.Done():
			return false, deadline.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func readIntegrationLogs(ctx context.Context, engine Engine, id string) (string, error) {
	logs, err := engine.Logs(ctx, id, 200)
	if err != nil {
		return "", err
	}
	var stdout, stderr bytes.Buffer
	_, copyErr := stdcopy.StdCopy(&stdout, &stderr, logs)
	closeErr := logs.Close()
	return stdout.String() + stderr.String(), errors.Join(copyErr, closeErr)
}

func ownsIntegrationContainer(labels map[string]string, runID, service, imageDigest string) bool {
	return imageDigest != "" && labels[labelService] == service && labels[labelDeployID] == runID &&
		labels[labelVersion] == "task5" && labels[labelImageHash] == imageDigest &&
		labels[integrationOwnerLabel] == runID && (labels[labelSlot] == string(domain.Blue) || labels[labelSlot] == string(domain.Green))
}

func integrationContainerLabels(info client.ContainerInspectResult) map[string]string {
	if info.Container.Config == nil {
		return nil
	}
	return info.Container.Config.Labels
}

func closeIntegrationEvents(stream EventStream) error {
	err := stream.Close()
	if err == nil || errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

func imageLabels(info client.ImageInspectResult) map[string]string {
	if info.Config == nil {
		return nil
	}
	return info.Config.Labels
}
