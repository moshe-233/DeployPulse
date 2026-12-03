package main

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/moshe-233/DeployPulse/internal/client"
	"github.com/moshe-233/DeployPulse/internal/wire"
)

func TestRunJSONKeepsStdoutDataOnly(t *testing.T) {
	fake := &cliFake{status: wire.StatusResponse{Service: wire.Service{Name: "demo", CircuitState: "CLOSED"}}}
	var stdout, stderr bytes.Buffer
	code := run([]string{"--json", "status", "demo"}, &stdout, &stderr, func(client.Options) (client.Client, error) {
		return fake, nil
	})
	if code != 0 {
		t.Fatalf("exit code = %d, stderr = %q", code, stderr.String())
	}
	if !strings.HasPrefix(stdout.String(), "{") || stderr.Len() != 0 {
		t.Fatalf("stdout = %q stderr = %q", stdout.String(), stderr.String())
	}
}

func TestRunMapsServerErrorsToContractExitCodes(t *testing.T) {
	tests := []struct {
		code string
		want int
	}{
		{code: "invalid_input", want: 2},
		{code: "not_found", want: 2},
		{code: "no_rollback_target", want: 2},
		{code: "service_busy", want: 3},
		{code: "slot_occupied", want: 3},
		{code: "circuit_open", want: 3},
		{code: "evidence_unavailable", want: 1},
	}
	for _, test := range tests {
		t.Run(test.code, func(t *testing.T) {
			var stderr bytes.Buffer
			code := run([]string{"status", "demo"}, io.Discard, &stderr, func(client.Options) (client.Client, error) {
				return &cliFake{statusErr: &client.ServerError{StatusCode: 500, Code: test.code, Message: "failure"}}, nil
			})
			if code != test.want {
				t.Fatalf("exit code = %d, want %d, stderr = %q", code, test.want, stderr.String())
			}
		})
	}
}

func TestRunRejectsReportJSONMarkdownConflict(t *testing.T) {
	var stderr bytes.Buffer
	code := run([]string{"--json", "report", "d_11111111111111111111111111111111", "--format", "markdown"}, io.Discard, &stderr, nil)
	if code != 2 || !strings.Contains(stderr.String(), "conflict") {
		t.Fatalf("code = %d stderr = %q", code, stderr.String())
	}
}

func TestRunDeployAndRollbackTableShowsAcceptedOutcome(t *testing.T) {
	admission := wire.AdmissionResponse{
		Outcome: "accepted",
		Deployment: wire.Deployment{
			ID:          "d_11111111111111111111111111111111",
			Service:     "demo",
			Version:     "v2",
			Status:      "PENDING",
			TriggerType: "cli",
			TargetSlot:  "green",
		},
	}
	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "deploy", args: []string{"deploy", "demo", "--version", "v2"}},
		{name: "rollback", args: []string{"rollback", "demo"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := run(tc.args, &stdout, &stderr, func(client.Options) (client.Client, error) {
				return &cliFake{admission: admission}, nil
			})
			if code != 0 {
				t.Fatalf("exit code = %d, stderr = %q", code, stderr.String())
			}
			out := stdout.String()
			if !strings.Contains(out, "OUTCOME") || !strings.Contains(out, "accepted") {
				t.Fatalf("table output = %q, want explicit OUTCOME/accepted", out)
			}
			if strings.Contains(out, "SUCCEEDED") {
				t.Fatalf("202 output unexpectedly claims SUCCEEDED: %q", out)
			}
		})
	}
}

type cliFake struct {
	status    wire.StatusResponse
	statusErr error
	admission wire.AdmissionResponse
}

func (f *cliFake) Deploy(context.Context, wire.ServiceName, wire.DeployRequest) (wire.AdmissionResponse, error) {
	return f.admission, nil
}

func (f *cliFake) Status(context.Context, wire.ServiceName) (wire.StatusResponse, error) {
	return f.status, f.statusErr
}

func (f *cliFake) History(context.Context, wire.ServiceName, int, *wire.DeploymentID) (wire.HistoryResponse, error) {
	return wire.HistoryResponse{}, nil
}

func (f *cliFake) Rollback(context.Context, wire.ServiceName) (wire.AdmissionResponse, error) {
	return f.admission, nil
}

func (f *cliFake) Unlock(context.Context, wire.ServiceName) (wire.Service, error) {
	return wire.Service{}, nil
}

func (f *cliFake) Report(context.Context, wire.DeploymentID, bool) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("")), nil
}

var _ = time.Second
var _ client.Client = (*cliFake)(nil)
