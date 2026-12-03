package docker

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/client"
	"github.com/moshe-233/DeployPulse/internal/domain"
)

const testImageDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

var testIdentity = domain.Identity{Service: "payments", DeployID: "deploy-123", Version: "v7", Slot: domain.Blue}

func TestContainerCreateUsesImmutableImageAndOwnershipConfiguration(t *testing.T) {
	adapter, _ := newHTTPAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/containers/create" {
			http.NotFound(w, r)
			return
		}
		var request struct {
			Image        string            `json:"Image"`
			Env          []string          `json:"Env"`
			Labels       map[string]string `json:"Labels"`
			ExposedPorts map[string]any
			HostConfig   struct {
				Memory       int64          `json:"Memory"`
				MemorySwap   int64          `json:"MemorySwap"`
				Binds        []string       `json:"Binds"`
				PortBindings map[string]any `json:"PortBindings"`
			} `json:"HostConfig"`
			NetworkingConfig struct {
				EndpointsConfig map[string]any `json:"EndpointsConfig"`
			} `json:"NetworkingConfig"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode create request: %v", err)
			return
		}
		if request.Image != testImageDigest {
			t.Errorf("image = %q, want immutable digest", request.Image)
		}
		wantLabels := map[string]string{
			"deploypulse.service":      testIdentity.Service,
			"deploypulse.deploy_id":    testIdentity.DeployID,
			"deploypulse.slot":         string(testIdentity.Slot),
			"deploypulse.version":      testIdentity.Version,
			"deploypulse.image_sha256": testImageDigest,
		}
		if !maps.Equal(request.Labels, wantLabels) {
			t.Errorf("labels = %#v, want %#v", request.Labels, wantLabels)
		}
		if request.HostConfig.Memory != 64<<20 || request.HostConfig.MemorySwap != 128<<20 {
			t.Errorf("limits = (%d, %d)", request.HostConfig.Memory, request.HostConfig.MemorySwap)
		}
		if !slices.Equal(request.Env, []string{"PORT=8080"}) || len(request.ExposedPorts) != 1 {
			t.Errorf("env = %v, exposed ports = %v", request.Env, request.ExposedPorts)
		}
		if _, ok := request.ExposedPorts["8080/tcp"]; !ok {
			t.Errorf("missing exposed 8080/tcp: %v", request.ExposedPorts)
		}
		if len(request.HostConfig.Binds) != 0 || len(request.HostConfig.PortBindings) != 0 {
			t.Errorf("host exposure = binds %v ports %v", request.HostConfig.Binds, request.HostConfig.PortBindings)
		}
		if _, ok := request.NetworkingConfig.EndpointsConfig["network-1"]; !ok {
			t.Errorf("network attachment = %#v", request.NetworkingConfig.EndpointsConfig)
		}
		_, _ = io.WriteString(w, `{"Id":"container-1"}`)
	})
	defer adapter.Close()

	got, err := adapter.Create(context.Background(), ContainerSpec{Identity: testIdentity, ImageSHA256: testImageDigest, NetworkID: "network-1", MemoryBytes: 64 << 20, MemorySwapBytes: 128 << 20, Port: 8080, Environment: map[string]string{"PORT": "8080"}})
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	if got.ID != "container-1" || got.Identity != testIdentity || got.ImageSHA256 != testImageDigest {
		t.Fatalf("Create() = %#v", got)
	}
}

func TestContainerLifecycleMapsInspectListSignalWaitAndStart(t *testing.T) {
	adapter, _ := newHTTPAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/containers/c-1/start":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && r.URL.Path == "/containers/c-1/json":
			_, _ = io.WriteString(w, `{"Id":"c-1","Image":"`+testImageDigest+`","State":{"Running":true,"OOMKilled":true,"Pid":0,"ExitCode":9},"Config":{"Labels":{"deploypulse.service":"payments","deploypulse.deploy_id":"deploy-123","deploypulse.slot":"blue","deploypulse.version":"v7","deploypulse.image_sha256":"`+testImageDigest+`"}},"NetworkSettings":{"Networks":{"network-1":{"IPAddress":"10.0.0.8"}}}}`)
		case r.Method == http.MethodGet && r.URL.Path == "/containers/json":
			var filters map[string]map[string]bool
			if err := json.Unmarshal([]byte(r.URL.Query().Get("filters")), &filters); err != nil ||
				len(filters) != 1 || !maps.Equal(filters["label"], map[string]bool{"deploypulse.service=payments": true}) ||
				r.URL.Query().Get("all") != "1" {
				t.Errorf("list query = %v", r.URL.Query())
			}
			_, _ = io.WriteString(w, `[{"Id":"c-1","Image":"`+testImageDigest+`","Labels":{"deploypulse.service":"payments","deploypulse.deploy_id":"deploy-123","deploypulse.slot":"blue","deploypulse.version":"v7","deploypulse.image_sha256":"`+testImageDigest+`"}}]`)
		case r.Method == http.MethodPost && r.URL.Path == "/containers/c-1/kill":
			if r.URL.Query().Get("signal") != "SIGTERM" {
				t.Errorf("signal = %q", r.URL.Query().Get("signal"))
			}
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/containers/c-1/wait":
			_, _ = io.WriteString(w, `{"StatusCode":17}`)
		default:
			http.NotFound(w, r)
		}
	})
	defer adapter.Close()
	if err := adapter.Start(context.Background(), "c-1"); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	got, err := adapter.Inspect(context.Background(), "c-1")
	if err != nil {
		t.Fatalf("Inspect() error = %v", err)
	}
	if got.ID != "c-1" || got.Identity != testIdentity || got.ImageSHA256 != testImageDigest || got.Address != "10.0.0.8" || got.PID != 0 || got.CgroupPath != "" || !got.Running || !got.OOMKilled || got.ExitCode != 9 {
		t.Fatalf("Inspect() = %#v", got)
	}
	managed, err := adapter.ListManaged(context.Background(), "payments")
	if err != nil || len(managed) != 1 || managed[0] != got {
		t.Fatalf("ListManaged() = %#v, error = %v", managed, err)
	}
	if err := adapter.SignalTERM(context.Background(), "c-1"); err != nil {
		t.Fatalf("SignalTERM() error = %v", err)
	}
	if code, err := adapter.WaitExited(context.Background(), "c-1"); err != nil || code != 17 {
		t.Fatalf("WaitExited() = %d, %v", code, err)
	}
}

func TestContainerExecUsesStdCopyAndInspectsExitCode(t *testing.T) {
	adapter, _ := newHTTPAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/containers/c-1/exec":
			var request struct {
				Tty, AttachStdout, AttachStderr, AttachStdin bool
				Cmd                                          []string
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.Tty || request.AttachStdin || !request.AttachStdout || !request.AttachStderr || !slices.Equal(request.Cmd, []string{"echo", "ok"}) {
				t.Errorf("exec create request = %+v, error = %v", request, err)
			}
			_, _ = io.WriteString(w, `{"Id":"exec-1"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/exec/exec-1/json":
			_, _ = io.WriteString(w, `{"ExitCode":23,"Running":false}`)
		case r.Method == http.MethodPost && r.URL.Path == "/exec/exec-1/start":
			var request struct{ Detach, Tty bool }
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.Detach || request.Tty {
				t.Errorf("exec attach request = %+v, error = %v", request, err)
			}
			var stream bytes.Buffer
			writeExecFrame(&stream, 1, []byte("out"))
			writeExecFrame(&stream, 2, []byte("err"))
			writeHijackedExec(t, w, stream.Bytes())
		default:
			http.NotFound(w, r)
		}
	})
	defer adapter.Close()
	got, err := adapter.Exec(context.Background(), "c-1", []string{"echo", "ok"})
	if err != nil {
		t.Fatalf("Exec() error = %v", err)
	}
	if got.ExitCode != 23 || string(got.Stdout) != "out" || string(got.Stderr) != "err" {
		t.Fatalf("Exec() = %#v", got)
	}
}

func TestContainerRemoveChecksOwnershipBeforeDeletingWithoutForce(t *testing.T) {
	for _, tc := range []struct {
		name, deploy, version, imageHash, reject string
		running                                  bool
	}{
		{name: "running", deploy: "deploy-123", version: "v7", imageHash: testImageDigest, running: true, reject: "running"},
		{name: "wrong deployment", deploy: "other", version: "v7", imageHash: testImageDigest, reject: "ownership"},
		{name: "incomplete identity", deploy: "deploy-123", imageHash: testImageDigest, reject: "ownership"},
		{name: "wrong image label", deploy: "deploy-123", version: "v7", imageHash: "wrong", reject: "ownership"},
		{name: "owned and exited", deploy: "deploy-123", version: "v7", imageHash: testImageDigest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			adapter, requests := newHTTPAdapter(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/containers/by-name/json":
					_, _ = fmt.Fprintf(w, `{"Id":"inspected-id","Image":%q,"State":{"Running":%t},"Config":{"Labels":{"deploypulse.service":"payments","deploypulse.deploy_id":%q,"deploypulse.slot":"blue","deploypulse.version":%q,"deploypulse.image_sha256":%q}}}`, testImageDigest, tc.running, tc.deploy, tc.version, tc.imageHash)
				case r.Method == http.MethodDelete && r.URL.Path == "/containers/inspected-id" && tc.reject == "":
					if r.URL.Query().Has("force") {
						t.Errorf("force was sent: %s", r.URL.RawQuery)
					}
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
					http.NotFound(w, r)
				}
			})
			defer adapter.Close()
			err := adapter.Remove(context.Background(), "by-name", "deploy-123")
			if tc.reject != "" {
				if err == nil || !strings.Contains(err.Error(), tc.reject) {
					t.Fatalf("Remove() error = %v, want %q", err, tc.reject)
				}
				return
			}
			if err != nil {
				t.Fatalf("Remove() error = %v", err)
			}
			deleteSeen := false
			for len(requests) > 0 {
				deleteSeen = strings.HasPrefix(<-requests, "DELETE ") || deleteSeen
			}
			if !deleteSeen {
				t.Fatal("Remove did not send DELETE")
			}
		})
	}
}

func TestInspectReadsLivePIDCgroup(t *testing.T) {
	pid := os.Getpid()
	cgroup, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		t.Skipf("host cgroup unavailable: %v", err)
	}
	_, cgroupPath, found := strings.Cut(strings.TrimSpace(string(cgroup)), "0::")
	if !found {
		t.Skip("host does not expose a cgroup v2 path")
	}

	adapter, _ := newHTTPAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, `{"Id":"live","State":{"Running":true,"OOMKilled":false,"Pid":%d,"ExitCode":0}}`, pid)
	})
	defer adapter.Close()
	got, err := adapter.Inspect(context.Background(), "live")
	if err != nil || got.PID != pid || got.CgroupPath != cgroupPath {
		t.Fatalf("Inspect(live) = %+v, %v; want PID %d, cgroup %q", got, err, pid, cgroupPath)
	}
}

func TestInspectRequiresExplicitStateFacts(t *testing.T) {
	for _, tc := range []struct{ name, state string }{
		{"explicit clean exit", `,"State":{"Running":false,"OOMKilled":false,"Pid":0,"ExitCode":0}`},
		{"absent state", ""},
		{"null state", `,"State":null`},
		{"missing running", `,"State":{"OOMKilled":false,"Pid":0,"ExitCode":0}`},
		{"missing oom", `,"State":{"Running":false,"Pid":0,"ExitCode":0}`},
		{"missing pid", `,"State":{"Running":false,"OOMKilled":false,"ExitCode":0}`},
		{"missing exit", `,"State":{"Running":false,"OOMKilled":false,"Pid":0}`},
		{"null exit", `,"State":{"Running":false,"OOMKilled":false,"Pid":0,"ExitCode":null}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			adapter, _ := newHTTPAdapter(t, func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, `{"Id":"c-1"`+tc.state+`}`)
			})
			defer adapter.Close()
			got, err := adapter.Inspect(context.Background(), "c-1")
			if tc.name == "explicit clean exit" {
				if err != nil || got.ID != "c-1" || got.Running || got.OOMKilled || got.ExitCode != 0 {
					t.Fatalf("Inspect() = %+v, %v; want an explicit clean exit", got, err)
				}
			} else if !errors.Is(err, domain.ErrEvidenceUnavailable) {
				t.Fatalf("Inspect() = %+v, %v; want evidence unavailable", got, err)
			}
		})
	}
}

func TestInspectDoesNotUseSecondaryEndpointForDeploymentNetwork(t *testing.T) {
	for _, tc := range []struct{ name, mode, primary, want string }{
		{"valid primary by ID", "network-id", `{"NetworkID":"network-id","IPAddress":"10.0.0.8"}`, "10.0.0.8"},
		{"primary by name without IP", "primary", `{}`, ""},
		{"primary by ID without IP", "network-id", `{"NetworkID":"network-id"}`, ""},
		{"null primary", "primary", `null`, ""},
		{"missing primary", "missing", `{}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			adapter, _ := newHTTPAdapter(t, func(w http.ResponseWriter, r *http.Request) {
				_, _ = fmt.Fprintf(w, `{"Id":"c-1","State":{"Running":false,"OOMKilled":false,"Pid":0,"ExitCode":0},"HostConfig":{"NetworkMode":%q},"NetworkSettings":{"Networks":{"secondary":{"IPAddress":"192.0.2.5"},"primary":%s}}}`, tc.mode, tc.primary)
			})
			defer adapter.Close()
			got, err := adapter.Inspect(context.Background(), "c-1")
			if err != nil || got.Address != tc.want {
				t.Fatalf("Inspect() address = %q, %v; want %q", got.Address, err, tc.want)
			}
		})
	}
}

func TestWaitExitedDeadlineDoesNotSendSignal(t *testing.T) {
	adapter, requests := newHTTPAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/containers/c-1/wait" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	defer adapter.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	if _, err := adapter.WaitExited(ctx, "c-1"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("WaitExited() error = %v; want deadline exceeded", err)
	}
	waitSeen := false
	for len(requests) > 0 {
		req := <-requests
		if strings.Contains(req, "/kill") || strings.Contains(req, "/stop") {
			t.Errorf("wait sent a signal: %s", req)
		}
		waitSeen = waitSeen || strings.Contains(req, "/c-1/wait")
	}
	if !waitSeen {
		t.Fatal("no wait request was sent")
	}
}

func TestExecRejectsUnconfirmedExitAndTruncatedFrames(t *testing.T) {
	var frame bytes.Buffer
	writeExecFrame(&frame, 1, []byte("partial"))
	for _, tc := range []struct {
		name, inspect string
		stream        []byte
		wantErr       error
	}{
		{name: "explicit zero exit", inspect: `{"Running":false,"ExitCode":0}`, stream: frame.Bytes()},
		{name: "running after early close", inspect: `{"Running":true,"ExitCode":null}`, wantErr: domain.ErrEvidenceUnavailable},
		{name: "null exit code", inspect: `{"Running":false,"ExitCode":null}`, wantErr: domain.ErrEvidenceUnavailable},
		{name: "missing exit code", inspect: `{"Running":false}`, wantErr: domain.ErrEvidenceUnavailable},
		{name: "missing running flag", inspect: `{"ExitCode":0}`, wantErr: domain.ErrEvidenceUnavailable},
		{name: "cut header", inspect: `{"Running":false,"ExitCode":0}`, stream: frame.Bytes()[:4], wantErr: io.ErrUnexpectedEOF},
		{name: "cut payload", inspect: `{"Running":false,"ExitCode":0}`, stream: frame.Bytes()[:frame.Len()-1], wantErr: io.ErrUnexpectedEOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			adapter, _ := newHTTPAdapter(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/containers/c-1/exec":
					_, _ = io.WriteString(w, `{"Id":"exec-1"}`)
				case r.Method == http.MethodGet && r.URL.Path == "/exec/exec-1/json":
					_, _ = io.WriteString(w, tc.inspect)
				case r.Method == http.MethodPost && r.URL.Path == "/exec/exec-1/start":
					if _, err := io.Copy(io.Discard, r.Body); err != nil {
						t.Error(err)
						return
					}
					writeHijackedExec(t, w, tc.stream)
				default:
					http.NotFound(w, r)
				}
			})
			defer adapter.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			got, err := adapter.Exec(ctx, "c-1", []string{"true"})
			if !errors.Is(err, tc.wantErr) || (tc.wantErr == nil && (got.ExitCode != 0 || string(got.Stdout) != "partial")) {
				t.Fatalf("Exec() = %+v, %v; want error %v", got, err, tc.wantErr)
			}
		})
	}
}

func TestInspectReportsUnavailableCgroup(t *testing.T) {
	adapter, _ := newHTTPAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"Id":"gone","State":{"Running":true,"Pid":2147483647,"OOMKilled":false,"ExitCode":0}}`)
	})
	defer adapter.Close()
	if _, err := adapter.Inspect(context.Background(), "gone"); err == nil || !strings.Contains(err.Error(), "cgroup path unavailable") {
		t.Fatalf("Inspect(gone) error = %v", err)
	}
}

func writeHijackedExec(t *testing.T, w http.ResponseWriter, stream []byte) {
	t.Helper()
	conn, rw, err := w.(http.Hijacker).Hijack()
	if err != nil {
		t.Error(err)
		return
	}
	defer conn.Close()
	_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: tcp\r\nContent-Type: application/vnd.docker.multiplexed-stream\r\n\r\n")
	_, _ = rw.Write(stream)
	if err := rw.Flush(); err != nil {
		t.Error(err)
	}
}

func writeExecFrame(w io.Writer, stream byte, payload []byte) {
	header := make([]byte, 8)
	header[0] = stream
	binary.BigEndian.PutUint32(header[4:], uint32(len(payload)))
	_, _ = w.Write(header)
	_, _ = w.Write(payload)
}

func TestEnsureNetworkInspectsExistingNetwork(t *testing.T) {
	adapter, requests := newHTTPAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/networks/deploypulse" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, `{"Id":"network-id","Name":"deploypulse","Driver":"bridge"}`)
	})
	defer adapter.Close()

	got, err := adapter.EnsureNetwork(context.Background(), "deploypulse")
	if err != nil {
		t.Fatalf("EnsureNetwork() error = %v", err)
	}
	if got != (Network{ID: "network-id", Name: "deploypulse"}) {
		t.Fatalf("EnsureNetwork() = %#v", got)
	}
	for {
		if got := <-requests; got == "GET /v1.57/networks/deploypulse" || got == "GET /networks/deploypulse" {
			break
		}
	}
}

func TestEnsureNetworkCreatesMissingLocalBridgeAndRemoveNetwork(t *testing.T) {
	adapter, requests := newHTTPAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/networks/deploypulse":
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"message":"network not found"}`)
		case r.Method == http.MethodPost && r.URL.Path == "/networks/create":
			var request struct {
				Name   string `json:"Name"`
				Driver string `json:"Driver"`
				Scope  string `json:"Scope"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Errorf("decode network create request: %v", err)
			} else if request.Name != "deploypulse" || request.Driver != "bridge" || request.Scope != "local" {
				t.Errorf("network create request = %#v", request)
			}
			_, _ = io.WriteString(w, `{"Id":"created-id"}`)
		case r.Method == http.MethodDelete && r.URL.Path == "/networks/created-id":
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	})
	defer adapter.Close()

	got, err := adapter.EnsureNetwork(context.Background(), "deploypulse")
	if err != nil {
		t.Fatalf("EnsureNetwork() error = %v", err)
	}
	if got != (Network{ID: "created-id", Name: "deploypulse"}) {
		t.Fatalf("EnsureNetwork() = %#v", got)
	}
	if err := adapter.RemoveNetwork(context.Background(), got.ID); err != nil {
		t.Fatalf("RemoveNetwork() error = %v", err)
	}
	_ = requests
}

func TestBuildDrainsNormalJSONAndReturnsVerifiedDigestWithoutClosingContext(t *testing.T) {
	adapter, _ := newHTTPAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/build":
			if got := r.URL.Query().Get("dockerfile"); got != "Dockerfile.release" {
				t.Errorf("Dockerfile query = %q", got)
			}
			if got := r.URL.Query().Get("t"); got != "registry/app:release" {
				t.Errorf("tag query = %q", got)
			}
			if got := r.URL.Query().Get("rm"); got == "0" {
				t.Errorf("rm query = %q, want enabled (omitted or 1)", got)
			}
			if got := r.URL.Query().Get("forcerm"); got != "1" {
				t.Errorf("forcerm query = %q, want 1", got)
			}
			_, _ = io.WriteString(w, `{"stream":"Step 1/1\n"}`+"\n")
		case r.Method == http.MethodGet && r.URL.Path == "/images/registry/app:release/json":
			_, _ = io.WriteString(w, `{"Id":"`+testImageDigest+`"}`)
		default:
			http.NotFound(w, r)
		}
	})
	defer adapter.Close()
	input := &closeTrackingReader{Reader: strings.NewReader("build context")}

	got, err := adapter.Build(context.Background(), BuildSpec{
		Context:    input,
		Dockerfile: "Dockerfile.release",
		Tag:        "registry/app:release",
		Labels:     map[string]string{"deploypulse.service": "app"},
	})
	if err != nil {
		t.Fatalf("Build() error = %v", err)
	}
	if got != (domain.Artifact{ImageTag: "registry/app:release", ImageSHA256: testImageDigest}) {
		t.Fatalf("Build() = %#v", got)
	}
	if input.closed {
		t.Fatal("Build() closed caller-owned context")
	}
}

func TestBuildReturnsDockerErrorFrameEvenWithSuccessfulHTTP(t *testing.T) {
	adapter, _ := newHTTPAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/build" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, `{"stream":"Step 1/1\n"}`+"\n"+`{"error":"build failed","errorDetail":{"message":"compiler failed"}}`+"\n")
	})
	defer adapter.Close()

	_, err := adapter.Build(context.Background(), BuildSpec{Context: bytes.NewReader(nil), Tag: "app:bad"})
	if err == nil || !strings.Contains(err.Error(), "build failed") || !strings.Contains(err.Error(), "compiler failed") {
		t.Fatalf("Build() error = %v, want Docker error frame", err)
	}
}

func TestInspectImageReturnsTagAndDigestAndRejectsInvalidDigest(t *testing.T) {
	adapter, _ := newHTTPAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/images/app:valid/json" {
			_, _ = io.WriteString(w, `{"Id":"`+testImageDigest+`"}`)
			return
		}
		if r.URL.Path == "/images/app:invalid/json" {
			_, _ = io.WriteString(w, `{"Id":"sha256:bad"}`)
			return
		}
		http.NotFound(w, r)
	})
	defer adapter.Close()

	got, err := adapter.InspectImage(context.Background(), "app:valid")
	if err != nil {
		t.Fatalf("InspectImage(valid) error = %v", err)
	}
	if got != (domain.Artifact{ImageTag: "app:valid", ImageSHA256: testImageDigest}) {
		t.Fatalf("InspectImage(valid) = %#v", got)
	}
	if _, err := adapter.InspectImage(context.Background(), "app:invalid"); err == nil {
		t.Fatal("InspectImage(invalid) returned nil error")
	}
}

type closeTrackingReader struct {
	io.Reader
	closed bool
}

func (r *closeTrackingReader) Close() error {
	r.closed = true
	return nil
}

func newHTTPAdapter(t *testing.T, handler http.HandlerFunc) (*Adapter, <-chan string) {
	t.Helper()
	requests := make(chan string, 16)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handledPath := strings.TrimPrefix(r.URL.Path, "/v1.57")
		query := r.URL.RawQuery
		if query != "" {
			query = "?" + query
		}
		requests <- r.Method + " " + r.URL.Path + query
		if handledPath == "/_ping" {
			w.Header().Set("API-Version", "1.57")
			w.WriteHeader(http.StatusOK)
			return
		}
		copy := r.Clone(r.Context())
		copy.URL.Path = handledPath
		handler(w, copy)
	}))
	t.Cleanup(server.Close)
	adapter, err := newEngineAdapter("tcp://" + server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return adapter, requests
}

func TestNewNegotiatesAgainstSuppliedHost(t *testing.T) {
	const negotiatedAPI = "1.56"
	var requests []string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.URL.Path)
		switch r.URL.Path {
		case "/_ping":
			w.Header().Set("API-Version", negotiatedAPI)
			w.WriteHeader(http.StatusOK)
		case "/version", "/v1.56/version":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Version":"29.9.3","ApiVersion":"1.56","MinAPIVersion":"1.24"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	adapter, err := New(context.Background(), server.URL)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	defer func() {
		if err := adapter.Close(); err != nil {
			t.Errorf("Close() error = %v", err)
		}
	}()

	wantRequests := []string{"HEAD /_ping", "GET /v1.56/version"}
	if len(requests) != len(wantRequests) {
		t.Fatalf("SDK request sequence = %v, want %v", requests, wantRequests)
	}
	for i := range wantRequests {
		if requests[i] != wantRequests[i] {
			t.Fatalf("SDK request %d = %q, want %q; full sequence %v", i, requests[i], wantRequests[i], requests)
		}
	}

	got, err := adapter.Ping(context.Background())
	if err != nil {
		t.Fatalf("Ping() error = %v", err)
	}
	if got != negotiatedAPI {
		t.Fatalf("Ping() API version = %q, want %q", got, negotiatedAPI)
	}
}

func TestExecDialCancellation(t *testing.T) {
	socketDir, err := os.MkdirTemp("", "dp-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(socketDir) })
	socket := filepath.Join(socketDir, "docker.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	adapter, err := newEngineAdapter("unix://" + socket)
	if err != nil {
		t.Fatal(err)
	}
	defer adapter.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// ExecAttach uses this SDK dialer before setting up the HTTP upgrade.
	conn, err := adapter.client.Dialer()(ctx)
	if conn != nil {
		_ = conn.Close()
		t.Fatal("ExecAttach dialer opened a Unix connection with an already-canceled context")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("ExecAttach dialer error = %v, want context.Canceled", err)
	}
}

func TestAdapterCloseClosesBothProductionPools(t *testing.T) {
	primary, inspect := make(chan string, 1), make(chan string, 1)
	closed := make(chan string, 8)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodHead && r.URL.Path == "/_ping":
			w.Header().Set("API-Version", "1.56")
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && r.URL.Path == "/v1.56/version":
			primary <- r.RemoteAddr
			_, _ = io.WriteString(w, `{"Version":"29.9.3","ApiVersion":"1.56"}`)
		case r.Method == http.MethodPost && r.URL.Path == "/v1.56/containers/c-1/exec":
			_, _ = io.WriteString(w, `{"Id":"exec-1"}`)
		case r.Method == http.MethodPost && r.URL.Path == "/v1.56/exec/exec-1/start":
			if _, err := io.Copy(io.Discard, r.Body); err != nil {
				t.Error(err)
				return
			}
			writeHijackedExec(t, w, nil)
		case r.Method == http.MethodGet && r.URL.Path == "/v1.56/exec/exec-1/json":
			inspect <- r.RemoteAddr
			_, _ = io.WriteString(w, `{"Running":false,"ExitCode":0}`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}))
	server.Config.ConnState = func(conn net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			closed <- conn.RemoteAddr().String()
		}
	}
	server.Start()
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	adapter, err := New(ctx, "tcp://"+server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer adapter.Close()
	if got, err := adapter.Exec(ctx, "c-1", []string{"true"}); err != nil || got.ExitCode != 0 {
		t.Fatalf("Exec() = %+v, %v", got, err)
	}
	primaryAddr, inspectAddr := <-primary, <-inspect
	if primaryAddr == inspectAddr {
		t.Fatal("primary and captured ExecInspect reused the same pooled connection")
	}
	select {
	case addr := <-closed:
		t.Fatalf("pooled connection %s closed before Adapter.Close()", addr)
	default:
	}
	if err := adapter.Close(); err != nil {
		t.Fatal(err)
	}
	pending := map[string]bool{primaryAddr: true, inspectAddr: true}
	timeout := time.After(time.Second)
	for len(pending) != 0 {
		select {
		case addr := <-closed:
			delete(pending, addr)
		case <-timeout:
			t.Fatalf("Adapter.Close() left pooled connections open: %v", pending)
		}
	}
}

func TestAdapterCloseClosesSDKIdleConnection(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/_ping" {
			w.Header().Set("API-Version", "1.56")
			w.WriteHeader(http.StatusOK)
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	adapter, closed := newTestAdapterWithTrackedTransport(t, server.URL)
	if _, err := adapter.Ping(context.Background()); err != nil {
		t.Fatalf("Ping() error = %v", err)
	}
	if err := adapter.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("Adapter.Close() did not close the SDK-owned idle connection")
	}
}

func TestLogsRejectsTailAboveTwoHundred(t *testing.T) {
	adapter, _ := newHTTPAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("ContainerLogs should not be called for an invalid tail")
	})
	defer adapter.Close()

	if _, err := adapter.Logs(context.Background(), "container-1", 201); err == nil {
		t.Fatal("Logs() accepted a tail above 200")
	}
}

func TestLogsReturnsCloseableMultiplexedStream(t *testing.T) {
	adapter, _ := newHTTPAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/containers/container-1/logs" || r.URL.Query().Get("stdout") != "1" || r.URL.Query().Get("stderr") != "1" || r.URL.Query().Get("tail") != "200" {
			t.Fatalf("logs request = %s %s", r.Method, r.URL)
		}
		writeExecFrame(w, 1, []byte("hello\n"))
	})
	defer adapter.Close()

	logs, err := adapter.Logs(context.Background(), "container-1", 200)
	if err != nil {
		t.Fatalf("Logs() error = %v", err)
	}
	if logs == nil {
		t.Fatal("Logs() returned a nil stream")
	}
	if err := logs.Close(); err != nil {
		t.Fatalf("Logs().Close() error = %v", err)
	}
}

func TestStatsMapsOneShotFactsAndPreservesZero(t *testing.T) {
	adapter, _ := newHTTPAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/containers/container-1/stats" || r.URL.Query().Get("stream") != "false" || r.URL.Query().Get("one-shot") != "true" {
			t.Fatalf("stats request = %s", r.URL)
		}
		_, _ = io.WriteString(w, `{"read":"2026-11-23T01:02:03.000000004Z","cpu_stats":{"cpu_usage":{"total_usage":0}},"memory_stats":{"usage":0}}`)
	})
	defer adapter.Close()

	got, err := adapter.Stats(context.Background(), "container-1")
	if err != nil {
		t.Fatalf("Stats() error = %v", err)
	}
	wantRead, _ := time.Parse(time.RFC3339Nano, "2026-11-23T01:02:03.000000004Z")
	if got.ReadAt != wantRead || got.CPUUsageNS != 0 || got.MemoryBytes != 0 {
		t.Fatalf("Stats() = %+v, want explicit zero facts at %s", got, wantRead)
	}
}

func TestStatsRejectsMissingNumericOrReadFacts(t *testing.T) {
	for _, body := range []string{
		`{"cpu_stats":{"cpu_usage":{"total_usage":1}},"memory_stats":{"usage":2}}`,
		`{"read":"2026-11-23T01:02:03Z","memory_stats":{"usage":2}}`,
		`{"read":"2026-11-23T01:02:03Z","cpu_stats":{"cpu_usage":{"total_usage":1}}}`,
	} {
		t.Run(body, func(t *testing.T) {
			adapter, _ := newHTTPAdapter(t, func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, body) })
			defer adapter.Close()
			if _, err := adapter.Stats(context.Background(), "container-1"); !errors.Is(err, domain.ErrEvidenceUnavailable) {
				t.Fatalf("Stats() error = %v, want evidence unavailable", err)
			}
		})
	}
}

func TestEventsMapsContainerEventsAndUsesOverlapSince(t *testing.T) {
	since := time.Date(2026, 11, 23, 1, 2, 3, 4, time.UTC)
	adapter, _ := newHTTPAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/events" || r.URL.Query().Get("since") != fmt.Sprintf("%d.%09d", since.Unix(), since.Nanosecond()) || !strings.Contains(r.URL.Query().Get("filters"), `"type":{"container":true}`) {
			t.Fatalf("events request = %s", r.URL)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"Type":"container","Action":"start","Actor":{"ID":"c-1","Attributes":{"deploypulse.service":"payments"}},"time":1732323723,"timeNano":1732323723000000004}`+"\n"+`{"Type":"container","Action":"die","Actor":{"ID":"c-1","Attributes":{"x":"y"}},"time":1732323724}`+"\n"+`{"Type":"container","Action":"oom","Actor":{"ID":"c-1","Attributes":{}}}`+"\n"+`{"Type":"container","Action":"rename","Actor":{"ID":"c-1","Attributes":{}}}`+"\n")
	})
	defer adapter.Close()

	stream, err := adapter.Events(context.Background(), since)
	if err != nil {
		t.Fatalf("Events() error = %v", err)
	}
	for _, want := range []struct {
		action string
		at     time.Time
	}{
		{"start", time.Unix(1732323723, 4)},
		{"die", time.Unix(1732323724, 0)},
		{"oom", time.Unix(0, 0)},
		{"rename", time.Unix(0, 0)},
	} {
		got, err := stream.Next(context.Background())
		if err != nil || got.Action != want.action || !got.At.Equal(want.at) {
			t.Fatalf("Next() = %+v, %v; want %s at %s", got, err, want.action, want.at)
		}
	}
	if err := stream.Close(); err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, context.Canceled) {
		t.Fatalf("Events().Close() error = %v", err)
	}
}

func TestEventsPropagatesEOFAndCloseAfterTerminalError(t *testing.T) {
	adapter, _ := newHTTPAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"Type":"container","Action":"start","Actor":{"ID":"c-1"}}`+"\n")
	})
	defer adapter.Close()

	stream, err := adapter.Events(context.Background(), time.Time{})
	if err != nil {
		t.Fatalf("Events() error = %v", err)
	}
	if _, err := stream.Next(context.Background()); err != nil {
		t.Fatalf("first Next() error = %v", err)
	}
	if _, err := stream.Next(context.Background()); !errors.Is(err, io.EOF) {
		t.Fatalf("second Next() error = %v, want EOF", err)
	}
	done := make(chan error, 1)
	go func() { done <- stream.Close() }()
	select {
	case err := <-done:
		if err != nil && !errors.Is(err, io.EOF) {
			t.Fatalf("Close() after EOF error = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Close() hung after terminal EOF")
	}
}

func TestEventStreamCloseAfterObservedTerminalErrorCancelsAndPreservesError(t *testing.T) {
	terminal := errors.New("terminal transport error")
	messages := make(chan events.Message)
	errs := make(chan error, 1)
	errs <- terminal
	canceled := make(chan struct{})
	requestDone := make(chan struct{})
	go func() {
		<-canceled
		close(requestDone)
		close(errs)
	}()
	stream := &eventStream{
		cancel:   func() { close(canceled) },
		messages: messages,
		errs:     errs,
	}

	if _, err := stream.Next(context.Background()); !errors.Is(err, terminal) {
		t.Fatalf("Next() error = %v, want terminal error", err)
	}
	done := make(chan error, 1)
	go func() { done <- stream.Close() }()
	select {
	case err := <-done:
		if !errors.Is(err, terminal) {
			t.Fatalf("Close() error = %v, want original terminal error", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Close() hung waiting for the request to terminate")
	}
	select {
	case <-requestDone:
	case <-time.After(time.Second):
		t.Fatal("Close() did not cancel the request")
	}
}

func TestEventsPropagatesCancellationAndTransportError(t *testing.T) {
	adapter, _ := newHTTPAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	defer adapter.Close()

	ctx, cancel := context.WithCancel(context.Background())
	stream, err := adapter.Events(ctx, time.Time{})
	if err != nil {
		t.Fatalf("Events() error = %v", err)
	}
	cancel()
	if _, err := stream.Next(context.Background()); !errors.Is(err, context.Canceled) {
		t.Fatalf("Next() error = %v, want context.Canceled", err)
	}
	done := make(chan error, 1)
	go func() { done <- stream.Close() }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Close() hung after cancellation")
	}
}

func TestEventsPropagatesTransportError(t *testing.T) {
	adapter, _ := newHTTPAdapter(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, "not-json\n")
	})
	defer adapter.Close()

	stream, err := adapter.Events(context.Background(), time.Time{})
	if err != nil {
		t.Fatalf("Events() error = %v", err)
	}
	if _, err := stream.Next(context.Background()); err == nil || strings.Contains(err.Error(), "EOF") {
		t.Fatalf("Next() error = %v, want transport/decode error", err)
	}
	if err := stream.Close(); err == nil {
		t.Fatal("Close() hid terminal transport error")
	}
}

func TestNewIgnoresDockerAPIVersionEnvironment(t *testing.T) {
	t.Setenv("DOCKER_API_VERSION", "9.99")

	const negotiatedAPI = "1.56"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/_ping" {
			w.Header().Set("API-Version", negotiatedAPI)
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.URL.Path == "/version" || r.URL.Path == "/v1.56/version" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Version":"29.9.3","ApiVersion":"1.56"}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	adapter, err := New(context.Background(), server.URL)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	defer adapter.Close()

	got, err := adapter.Ping(context.Background())
	if err != nil {
		t.Fatalf("Ping() error = %v", err)
	}
	if got != negotiatedAPI {
		t.Fatalf("Ping() API version = %q, want %q despite DOCKER_API_VERSION", got, negotiatedAPI)
	}
}

func TestNewRejectsNilContextAndEmptyHost(t *testing.T) {
	if _, err := New(nil, "tcp://example.invalid:2375"); err == nil {
		t.Fatal("New(nil, host) returned nil error")
	}
	if _, err := New(context.Background(), ""); err == nil {
		t.Fatal("New(ctx, empty host) returned nil error")
	}
}

func TestDockerIntegrationRequiresExplicitOptIn(t *testing.T) {
	t.Setenv("DEPLOYPULSE_DOCKER_INTEGRATION", "")
	if dockerIntegrationOptedIn() {
		t.Fatal("empty integration opt-in must be rejected")
	}

	t.Setenv("DEPLOYPULSE_DOCKER_INTEGRATION", "0")
	if dockerIntegrationOptedIn() {
		t.Fatal("non-1 integration opt-in must be rejected")
	}

	t.Setenv("DEPLOYPULSE_DOCKER_INTEGRATION", "1")
	if !dockerIntegrationOptedIn() {
		t.Fatal("integration opt-in value 1 must be accepted")
	}
}

func dockerIntegrationOptedIn() bool {
	return os.Getenv("DEPLOYPULSE_DOCKER_INTEGRATION") == "1"
}

type trackedConn struct {
	net.Conn
	onClose func()
	once    sync.Once
}

func (c *trackedConn) Close() error {
	c.once.Do(c.onClose)
	return c.Conn.Close()
}

func newTestAdapterWithTrackedTransport(t *testing.T, host string) (*Adapter, <-chan struct{}) {
	t.Helper()

	closed := make(chan struct{})
	var closeOnce sync.Once
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			conn, err := (&net.Dialer{}).DialContext(ctx, network, address)
			if err != nil {
				return nil, err
			}
			return &trackedConn{
				Conn: conn,
				onClose: func() {
					closeOnce.Do(func() { close(closed) })
				},
			}, nil
		},
	}
	apiClient, err := client.New(
		client.WithHost(host),
		client.WithHTTPClient(&http.Client{Transport: transport}),
	)
	if err != nil {
		t.Fatalf("client.New() error = %v", err)
	}
	return &Adapter{client: apiClient}, closed
}
