// This command is a destructive-to-its-own-resources dependency probe only.
// It uses the local Docker socket, publishes no ports, mounts no host paths,
// and removes only IDs created here after checking the unique ownership label.
package main

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
)

const baseImage = "sha256:a7dbc319b1438115a207e11930dc4bb3e643dcb3ec0bdd694bb36cd8fad289ec"
const ownerKey = "deploypulse.r01.probe_run"

func containerLogs(ctx context.Context, c *client.Client, id string) (string, error) {
	r, err := c.ContainerLogs(ctx, id, client.ContainerLogsOptions{ShowStdout: true, ShowStderr: true, Tail: "200"})
	if err != nil {
		return "", err
	}
	var out, stderr bytes.Buffer
	_, err = stdcopy.StdCopy(&out, &stderr, r)
	err = errors.Join(err, r.Close())
	return out.String() + stderr.String(), err
}

func waitFor(ctx context.Context, fn func() (bool, error)) error {
	for {
		ok, err := fn()
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(40 * time.Millisecond):
		}
	}
}

func eventRound(ctx context.Context, c *client.Client, id, since string) (int64, error) {
	ectx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	stream := c.Events(ectx, client.EventsListOptions{Since: since, Filters: client.Filters{"container": {id: true}, "event": {"start": true}}})
	var stamp int64
	select {
	case e := <-stream.Messages:
		if e.Actor.ID != id || string(e.Action) != "start" || e.TimeNano <= 0 {
			return 0, fmt.Errorf("wrong event: %+v", e)
		}
		stamp = e.TimeNano
	case err := <-stream.Err:
		return 0, fmt.Errorf("event receive failed: %v", err)
	case <-ectx.Done():
		return 0, ectx.Err()
	}
	cancel()
	select {
	case err, ok := <-stream.Err:
		if !ok || !errors.Is(err, context.Canceled) {
			return 0, fmt.Errorf("cancellation error=%v open=%v", err, ok)
		}
	case <-time.After(3 * time.Second):
		return 0, fmt.Errorf("event stream cancellation timeout")
	}
	select {
	case _, ok := <-stream.Err:
		if ok {
			return 0, fmt.Errorf("stream not terminated")
		}
	case <-time.After(3 * time.Second):
		return 0, fmt.Errorf("error channel did not close")
	}
	return stamp, nil
}

func dockerRun(ctx context.Context) (result map[string]any, retErr error) {
	// Do not use FromEnv: a remote context or DOCKER_API_VERSION must not change
	// which daemon is mutated or disable default automatic negotiation.
	c, err := client.New(client.WithHost("unix:///var/run/docker.sock"))
	if err != nil {
		return nil, err
	}
	defer func() { retErr = errors.Join(retErr, c.Close()) }()
	runID := fmt.Sprintf("deploypulse-r01-%d", time.Now().UnixNano())
	labels := map[string]string{ownerKey: runID}
	var containerIDs []string
	var netID, imageID string
	imageTag := runID + ":probe"
	// Errors during cleanup turn this probe into a failure; no force removal.
	defer func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		for _, id := range containerIDs {
			info, e := c.ContainerInspect(cleanCtx, id, client.ContainerInspectOptions{})
			if e != nil {
				retErr = errors.Join(retErr, e)
				continue
			}
			if info.Container.Config.Labels[ownerKey] != runID {
				retErr = errors.Join(retErr, fmt.Errorf("cleanup ownership mismatch %s", id))
				continue
			}
			if info.Container.State.Running {
				_, e = c.ContainerKill(cleanCtx, id, client.ContainerKillOptions{Signal: "SIGTERM"})
				if e != nil {
					retErr = errors.Join(retErr, e)
					continue
				}
				w := c.ContainerWait(cleanCtx, id, client.ContainerWaitOptions{})
				select {
				case r := <-w.Result:
					if r.Error != nil {
						retErr = errors.Join(retErr, fmt.Errorf("cleanup wait: %s", r.Error.Message))
					}
				case e = <-w.Error:
					retErr = errors.Join(retErr, e)
				case <-cleanCtx.Done():
					retErr = errors.Join(retErr, cleanCtx.Err())
				}
			}
			_, e = c.ContainerRemove(cleanCtx, id, client.ContainerRemoveOptions{})
			retErr = errors.Join(retErr, e)
		}
		if netID != "" {
			info, e := c.NetworkInspect(cleanCtx, netID, client.NetworkInspectOptions{})
			if e == nil && info.Network.Labels[ownerKey] == runID {
				_, e = c.NetworkRemove(cleanCtx, netID, client.NetworkRemoveOptions{})
			} else if e == nil {
				e = fmt.Errorf("network ownership mismatch")
			}
			retErr = errors.Join(retErr, e)
		}
		if imageID != "" {
			info, e := c.ImageInspect(cleanCtx, imageID)
			if e == nil && info.Config.Labels[ownerKey] == runID {
				_, e = c.ImageRemove(cleanCtx, imageTag, client.ImageRemoveOptions{PruneChildren: false})
			} else if e == nil {
				e = fmt.Errorf("image ownership mismatch")
			}
			retErr = errors.Join(retErr, e)
		}
		// Fresh filtered inventories prove no owned objects remain.
		list, e := c.ContainerList(cleanCtx, client.ContainerListOptions{All: true, Filters: client.Filters{"label": {ownerKey + "=" + runID: true}}})
		retErr = errors.Join(retErr, e)
		if len(list.Items) != 0 {
			retErr = errors.Join(retErr, fmt.Errorf("owned containers remain"))
		}
		if retErr == nil && result != nil {
			result["cleanup_verified"] = true
		}
	}()
	server, err := c.ServerVersion(ctx, client.ServerVersionOptions{})
	if err != nil {
		return nil, err
	}
	ping, err := c.Ping(ctx, client.PingOptions{})
	if err != nil {
		return nil, err
	}
	base, err := c.ImageInspect(ctx, baseImage)
	if err != nil {
		return nil, err
	}
	if base.ID != baseImage {
		return nil, fmt.Errorf("base digest mismatch")
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	content := []byte("FROM " + baseImage + "\nLABEL " + ownerKey + "=" + runID + "\n")
	if err = tw.WriteHeader(&tar.Header{Name: "Dockerfile", Mode: 0600, Size: int64(len(content))}); err != nil {
		return nil, err
	}
	if _, err = tw.Write(content); err != nil {
		return nil, err
	}
	if err = tw.Close(); err != nil {
		return nil, err
	}
	built, err := c.ImageBuild(ctx, &buf, client.ImageBuildOptions{Tags: []string{imageTag}, Dockerfile: "Dockerfile", Remove: true, Labels: labels, NetworkMode: "none"})
	if err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(built.Body)
	frames := 0
	for {
		var frame struct {
			Error       string `json:"error"`
			ErrorDetail *struct {
				Message string `json:"message"`
			} `json:"errorDetail"`
		}
		err = decoder.Decode(&frame)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			break
		}
		frames++
		if frame.Error != "" || frame.ErrorDetail != nil {
			err = fmt.Errorf("build error: %+v", frame)
			break
		}
	}
	if errors.Is(err, io.EOF) {
		err = nil
	}
	err = errors.Join(err, built.Body.Close())
	if err != nil {
		return nil, err
	}
	builtInfo, err := c.ImageInspect(ctx, imageTag)
	if err != nil {
		return nil, err
	}
	imageID = builtInfo.ID
	if !strings.HasPrefix(imageID, "sha256:") || len(imageID) != 71 || builtInfo.Config.Labels[ownerKey] != runID {
		return nil, fmt.Errorf("image identity mismatch")
	}
	net, err := c.NetworkCreate(ctx, runID, client.NetworkCreateOptions{Driver: "bridge", Internal: true, Labels: labels})
	if err != nil {
		return nil, err
	}
	netID = net.ID
	ni, err := c.NetworkInspect(ctx, netID, client.NetworkInspectOptions{})
	if err != nil {
		return nil, err
	}
	if ni.Network.ID != netID || ni.Network.Labels[ownerKey] != runID {
		return nil, fmt.Errorf("network mismatch")
	}
	modes := []string{"SIGTERM", "StopMinusOne"}
	var runs []map[string]any
	for _, mode := range modes {
		since := strconv.FormatInt(time.Now().Add(-time.Second).Unix(), 10)
		ctr, err := c.ContainerCreate(ctx, client.ContainerCreateOptions{Name: runID + "-" + strings.ToLower(mode), Config: &container.Config{Image: imageID, Labels: labels, Cmd: []string{"sh", "-c", "trap 'echo TERM_HANDLED; exit 0' TERM; echo READY; while :; do sleep 1; done"}}, HostConfig: &container.HostConfig{Resources: container.Resources{Memory: 64 * 1024 * 1024, MemorySwap: 64 * 1024 * 1024}}, NetworkingConfig: &network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{runID: {}}}})
		if err != nil {
			return nil, err
		}
		id := ctr.ID
		containerIDs = append(containerIDs, id)
		if _, err = c.ContainerStart(ctx, id, client.ContainerStartOptions{}); err != nil {
			return nil, err
		}
		readyCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err = waitFor(readyCtx, func() (bool, error) { s, e := containerLogs(readyCtx, c, id); return strings.Contains(s, "READY"), e })
		cancel()
		if err != nil {
			return nil, err
		}
		ci, err := c.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
		if err != nil {
			return nil, err
		}
		if !ci.Container.State.Running || ci.Container.Image != imageID {
			return nil, fmt.Errorf("container/image mismatch")
		}
		exec, err := c.ExecCreate(ctx, id, client.ExecCreateOptions{Cmd: []string{"sh", "-c", "printf exec-ok > /tmp/r01-exec"}})
		if err != nil {
			return nil, err
		}
		if _, err = c.ExecStart(ctx, exec.ID, client.ExecStartOptions{Detach: true}); err != nil {
			return nil, err
		}
		err = waitFor(ctx, func() (bool, error) {
			r, e := c.ExecInspect(ctx, exec.ID, client.ExecInspectOptions{})
			if e == nil && !r.Running && r.ExitCode != 0 {
				e = fmt.Errorf("exec exit=%d", r.ExitCode)
			}
			return !r.Running, e
		})
		if err != nil {
			return nil, err
		}
		stat, err := c.ContainerStats(ctx, id, client.ContainerStatsOptions{Stream: false})
		if err != nil {
			return nil, err
		}
		var stats container.StatsResponse
		err = json.NewDecoder(stat.Body).Decode(&stats)
		err = errors.Join(err, stat.Body.Close())
		if err != nil {
			return nil, err
		}
		if stats.ID != id || stats.MemoryStats.Limit != 64*1024*1024 {
			return nil, fmt.Errorf("stats identity/limit mismatch")
		}
		first, err := eventRound(ctx, c, id, since)
		if err != nil {
			return nil, err
		}
		replay, err := eventRound(ctx, c, id, strconv.FormatInt(first/1e9-1, 10))
		if err != nil {
			return nil, err
		}
		if first != replay {
			return nil, fmt.Errorf("overlap replay lost original event")
		}
		started := time.Now()
		w := c.ContainerWait(ctx, id, client.ContainerWaitOptions{})
		if mode == "SIGTERM" {
			_, err = c.ContainerKill(ctx, id, client.ContainerKillOptions{Signal: "SIGTERM"})
		} else {
			timeout := -1
			_, err = c.ContainerStop(ctx, id, client.ContainerStopOptions{Timeout: &timeout, Signal: "SIGTERM"})
		}
		if err != nil {
			return nil, err
		}
		select {
		case r := <-w.Result:
			if r.Error != nil || r.StatusCode != 0 {
				return nil, fmt.Errorf("wait=%+v", r)
			}
		case err = <-w.Error:
			return nil, fmt.Errorf("wait error=%v", err)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		logs, err := containerLogs(ctx, c, id)
		if err != nil {
			return nil, err
		}
		if !strings.Contains(logs, "TERM_HANDLED") {
			return nil, fmt.Errorf("TERM handler not observed")
		}
		runs = append(runs, map[string]any{"mode": mode, "container_id": id, "exit": 0, "term_handler_observed": true, "stop_elapsed_ms": time.Since(started).Milliseconds(), "stats_memory_limit": stats.MemoryStats.Limit, "event_start_ns": first, "replayed_start_ns": replay})
	}
	result = map[string]any{"run_id": runID, "engine": server.Version, "daemon_api": ping.APIVersion, "negotiated_client_api": c.ClientVersion(), "base_image": baseImage, "built_image": imageID, "build_json_frames": frames, "network_id": netID, "runs": runs, "cleanup_verified": false}
	return result, nil
}

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	r, err := dockerRun(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	if err = enc.Encode(r); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
