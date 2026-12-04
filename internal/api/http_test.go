package api

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moshe-233/DeployPulse/internal/config"
	"github.com/moshe-233/DeployPulse/internal/deploy"
	"github.com/moshe-233/DeployPulse/internal/domain"
	"github.com/moshe-233/DeployPulse/internal/wire"
)

func TestManagementRequiresBearerAndRejectsUnknownJSONBeforeAdmission(t *testing.T) {
	fake := &apiFake{}
	server := newTestServer(t, fake, HTTPOptions{Token: "secret"})

	request := httptest.NewRequest(http.MethodPost, "/v1/services/demo/deployments", strings.NewReader(`{"version":"v1","extra":true}`))
	request.Header.Set("Authorization", "Bearer secret")
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", recorder.Code)
	}
	if fake.submitCalls != 0 {
		t.Fatalf("submit calls = %d, want 0", fake.submitCalls)
	}

	request = httptest.NewRequest(http.MethodGet, "/v1/services/demo", nil)
	recorder = httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized status = %d, want 401", recorder.Code)
	}
}

func TestStatusDoesNotExposeInternalErrorDetails(t *testing.T) {
	fake := &apiFake{statusErr: errors.New(filepath.Join(t.TempDir(), "private", "state.sqlite"))}
	server := newTestServer(t, fake, HTTPOptions{})

	request := httptest.NewRequest(http.MethodGet, "/v1/services/demo", nil)
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)

	if recorder.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", recorder.Code)
	}
	if strings.Contains(recorder.Body.String(), "state.sqlite") {
		t.Fatalf("response leaked internal path: %s", recorder.Body.String())
	}
}

func TestDeployCarriesFaultModeAndReturnsAdmission(t *testing.T) {
	fake := &apiFake{deployment: testDeployment()}
	server := newTestServer(t, fake, HTTPOptions{Services: []config.Service{{
		Name: "demo", FaultModes: []string{"none", "probe_fail", "slow", "error_5xx", "oom"},
	}}})

	request := httptest.NewRequest(http.MethodPost, "/v1/services/demo/deployments", strings.NewReader(`{"version":"v1.2.3","fault_mode":"oom"}`))
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", recorder.Code)
	}
	if fake.lastIntent.FaultMode != "oom" || fake.lastIntent.Trigger != domain.CLI {
		t.Fatalf("intent = %+v", fake.lastIntent)
	}
	var response wire.AdmissionResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Outcome != string(domain.Accepted) || response.Deployment.ID != wire.DeploymentID(fake.deployment.ID) {
		t.Fatalf("response = %+v", response)
	}
}

func TestDeployRejectsFaultModeOutsideServiceWhitelist(t *testing.T) {
	fake := &apiFake{}
	server := newTestServer(t, fake, HTTPOptions{Services: []config.Service{{
		Name: "demo", FaultModes: []string{"none"},
	}}})

	request := httptest.NewRequest(http.MethodPost, "/v1/services/demo/deployments", strings.NewReader(`{"version":"v1.2.3","fault_mode":"oom"}`))
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)

	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", recorder.Code)
	}
	if fake.submitCalls != 0 {
		t.Fatalf("submit calls = %d, want 0", fake.submitCalls)
	}
}

func TestWriteRoutesRejectUntilStartupReconciliationCompletes(t *testing.T) {
	fake := &apiFake{deployment: testDeployment()}
	ready := false
	server := newTestServer(t, fake, HTTPOptions{Ready: func() bool { return ready }})
	request := httptest.NewRequest(http.MethodPost, "/v1/services/demo/deployments", strings.NewReader(`{"version":"v1.2.3"}`))
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("not-ready status = %d, want 503", recorder.Code)
	}
	if fake.submitCalls != 0 {
		t.Fatalf("not-ready submit calls = %d, want 0", fake.submitCalls)
	}

	ready = true
	request = httptest.NewRequest(http.MethodPost, "/v1/services/demo/deployments", strings.NewReader(`{"version":"v1.2.3"}`))
	recorder = httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusAccepted {
		t.Fatalf("ready status = %d, want 202", recorder.Code)
	}
}

func TestGitWebhookVerifiesRawBodyAndUsesDeterministicDeliveryID(t *testing.T) {
	fake := &apiFake{deployment: testDeployment()}
	server := newTestServer(t, fake, HTTPOptions{GitSecret: "git-secret", Services: []config.Service{{Name: "demo", Repository: "owner/repo", Branches: []string{"refs/heads/main"}}}})
	body := `{"ref":"refs/heads/main","after":"0123456789012345678901234567890123456789","repository":{"full_name":"owner/repo"},"extra_provider_field":"kept"}`
	signature := hmac.New(sha256.New, []byte("git-secret"))
	_, _ = signature.Write([]byte(body))

	request := httptest.NewRequest(http.MethodPost, "/webhook/git", strings.NewReader(body))
	request.RemoteAddr = "8.8.8.8:443"
	request.Header.Set("X-GitHub-Event", "push")
	request.Header.Set("X-GitHub-Delivery", "11111111-1111-1111-1111-111111111111")
	request.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(signature.Sum(nil)))
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", recorder.Code)
	}
	if fake.lastIntent.Trigger != domain.Webhook || fake.lastIntent.DeliveryID == "" {
		t.Fatalf("intent = %+v", fake.lastIntent)
	}
	if fake.lastIntent.SourceRepository != "owner/repo" || fake.lastIntent.SourceRef != "refs/heads/main" {
		t.Fatalf("source intent = %+v", fake.lastIntent)
	}
	if fake.submitCalls != 1 {
		t.Fatalf("submit calls = %d, want 1", fake.submitCalls)
	}

	request = httptest.NewRequest(http.MethodPost, "/webhook/git", strings.NewReader(body))
	request.Header.Set("X-GitHub-Event", "push")
	request.Header.Set("X-GitHub-Delivery", "11111111-1111-1111-1111-111111111111")
	request.Header.Set("X-Hub-Signature-256", "sha256=00")
	recorder = httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("bad signature status = %d, want 403", recorder.Code)
	}
	if fake.submitCalls != 1 {
		t.Fatalf("bad signature submit calls = %d, want 1", fake.submitCalls)
	}
}

func TestGitWebhookRejectsMalformedPushBeforeAdmission(t *testing.T) {
	fake := &apiFake{}
	server := newTestServer(t, fake, HTTPOptions{GitSecret: "git-secret"})
	body := `{"ref":"refs/heads/main","repository":{"full_name":"owner/repo"}}`
	signature := hmac.New(sha256.New, []byte("git-secret"))
	_, _ = signature.Write([]byte(body))
	request := httptest.NewRequest(http.MethodPost, "/webhook/git", strings.NewReader(body))
	request.Header.Set("X-GitHub-Event", "push")
	request.Header.Set("X-GitHub-Delivery", "delivery-1")
	request.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(signature.Sum(nil)))
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", recorder.Code)
	}
	if fake.submitCalls != 0 {
		t.Fatalf("submit calls = %d, want 0", fake.submitCalls)
	}
}

func TestGitWebhookRejectsInvalidDeliveryIDBeforeAdmission(t *testing.T) {
	fake := &apiFake{}
	server := newTestServer(t, fake, HTTPOptions{GitSecret: "git-secret"})
	body := `{"ref":"refs/heads/main","after":"0123456789012345678901234567890123456789","repository":{"full_name":"owner/repo"}}`
	signature := hmac.New(sha256.New, []byte("git-secret"))
	_, _ = signature.Write([]byte(body))
	request := httptest.NewRequest(http.MethodPost, "/webhook/git", strings.NewReader(body))
	request.Header.Set("X-GitHub-Event", "push")
	request.Header.Set("X-GitHub-Delivery", "delivery-1")
	request.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(signature.Sum(nil)))
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", recorder.Code)
	}
	if fake.submitCalls != 0 {
		t.Fatalf("submit calls = %d, want 0", fake.submitCalls)
	}
}

func TestGitWebhookRequiresEventHeader(t *testing.T) {
	fake := &apiFake{}
	server := newTestServer(t, fake, HTTPOptions{GitSecret: "git-secret"})
	body := `{"ref":"refs/heads/main","after":"0123456789012345678901234567890123456789","repository":{"full_name":"owner/repo"}}`
	signature := hmac.New(sha256.New, []byte("git-secret"))
	_, _ = signature.Write([]byte(body))
	request := httptest.NewRequest(http.MethodPost, "/webhook/git", strings.NewReader(body))
	request.Header.Set("X-GitHub-Delivery", "11111111-1111-1111-1111-111111111111")
	request.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(signature.Sum(nil)))
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", recorder.Code)
	}
	if fake.submitCalls != 0 {
		t.Fatalf("submit calls = %d, want 0", fake.submitCalls)
	}
}

func TestAlertmanagerRejectsForwardedPublicSource(t *testing.T) {
	fake := &apiFake{}
	server := newTestServer(t, fake, HTTPOptions{AllowedCIDRs: []string{"172.30.0.0/24"}})
	body := `{"alerts":[]}`
	request := httptest.NewRequest(http.MethodPost, "/webhook/alertmanager", strings.NewReader(body))
	request.RemoteAddr = "172.30.0.2:9000"
	request.Header.Set("X-Forwarded-For", "172.30.0.3")
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("private source status = %d, want 200", recorder.Code)
	}

	request = httptest.NewRequest(http.MethodPost, "/webhook/alertmanager", strings.NewReader(body))
	request.RemoteAddr = "8.8.8.8:9000"
	request.Header.Set("X-Forwarded-For", "172.30.0.3")
	recorder = httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("forwarded public source status = %d, want 403", recorder.Code)
	}
}

func TestAlertmanagerSummarizesInvalidAlertWithoutFailingBatch(t *testing.T) {
	fake := &apiFake{}
	server := newTestServer(t, fake, HTTPOptions{AllowedCIDRs: []string{"172.30.0.0/24"}})
	body := `{"alerts":[{"status":"firing","labels":{"service":"demo","deploy_id":"d_11111111111111111111111111111111","version":"v1","slot":"blue"},"startsAt":"2026-11-27T00:00:00Z","fingerprint":"invalid"}]}`
	request := httptest.NewRequest(http.MethodPost, "/webhook/alertmanager", strings.NewReader(body))
	request.RemoteAddr = "172.30.0.2:9000"
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", recorder.Code)
	}
	var response wire.AlertResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if len(response.Results) != 1 || response.Results[0].Outcome != string(domain.Ignored) || response.Results[0].Reason != "invalid_alert" {
		t.Fatalf("response = %+v", response)
	}
	if fake.submitCalls != 0 {
		t.Fatalf("submit calls = %d, want 0", fake.submitCalls)
	}
}

func TestReportNegotiatesMarkdown(t *testing.T) {
	fake := &apiFake{}
	server := newTestServer(t, fake, HTTPOptions{ReportLookup: reportLookupFake{report: Report{JSON: []byte(`{"id":"r_11111111111111111111111111111111"}`), Markdown: []byte("# report\n")}}})
	request := httptest.NewRequest(http.MethodGet, "/v1/deployments/d_11111111111111111111111111111111/report", nil)
	request.Header.Set("Accept", "text/markdown")
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK || recorder.Header().Get("Content-Type") != "text/markdown; charset=utf-8" {
		t.Fatalf("response = %d %q", recorder.Code, recorder.Header().Get("Content-Type"))
	}
	if recorder.Body.String() != "# report\n" {
		t.Fatalf("body = %q", recorder.Body.String())
	}
}

func TestDurableReportLookupUsesLatestIncidentPath(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "reports"), 0700); err != nil {
		t.Fatal(err)
	}
	const reportID = "r_11111111111111111111111111111111"
	if err := os.WriteFile(filepath.Join(root, "reports", reportID+".json"), []byte(`{"id":"r-latest"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "reports", reportID+".md"), []byte("# latest\n"), 0600); err != nil {
		t.Fatal(err)
	}
	lookup := NewDurableReportLookup(reportIncidentFake{
		incident: domain.Incident{ID: reportID, Identity: domain.Identity{DeployID: "d_11111111111111111111111111111111"}, ReportBasePath: "reports/" + reportID},
	}, root)

	report, err := lookup.Latest(context.Background(), "d_11111111111111111111111111111111")
	if err != nil {
		t.Fatal(err)
	}
	if string(report.JSON) != `{"id":"r-latest"}` || string(report.Markdown) != "# latest\n" {
		t.Fatalf("report = %+v", report)
	}
}

func TestDurableReportLookupRejectsSymlinkEscape(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "reports"), 0700); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	const reportID = "r_22222222222222222222222222222222"
	if err := os.WriteFile(filepath.Join(outside, "report.json"), []byte(`{"outside":true}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "reports", reportID+".md"), []byte("# inside\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "report.json"), filepath.Join(root, "reports", reportID+".json")); err != nil {
		t.Fatal(err)
	}

	lookup := NewDurableReportLookup(reportIncidentFake{
		incident: domain.Incident{
			ID: reportID, Identity: domain.Identity{DeployID: "d_11111111111111111111111111111111"},
			ReportBasePath: "reports/" + reportID,
		},
	}, root)
	_, err := lookup.Latest(context.Background(), "d_11111111111111111111111111111111")
	if !errors.Is(err, domain.ErrEvidenceUnavailable) {
		t.Fatalf("symlink escape error = %v, want evidence unavailable", err)
	}
}

type reportIncidentFake struct {
	incident domain.Incident
}

func (f reportIncidentFake) LatestIncident(context.Context, string) (domain.Incident, error) {
	return f.incident, nil
}

type apiFake struct {
	mu             sync.Mutex
	submitCalls    int
	lastIntent     domain.Intent
	deployment     domain.Deployment
	statusErr      error
	submitErr      error
	handleEventFn  func(domain.Event) (domain.EventResult, error)
}

func (f *apiFake) Submit(_ context.Context, intent domain.Intent) (domain.Deployment, domain.Disposition, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.submitCalls++
	f.lastIntent = intent
	if f.submitErr != nil {
		return domain.Deployment{}, "", f.submitErr
	}
	if f.deployment.ID == "" {
		f.deployment = testDeployment()
	}
	return f.deployment, domain.Accepted, nil
}

func (f *apiFake) ManualRollback(context.Context, string) (domain.Deployment, error) {
	return f.deployment, nil
}

func (f *apiFake) Unlock(context.Context, string) (domain.Service, error) {
	return domain.Service{Name: "demo", Circuit: domain.Closed, UpdatedAt: time.Now().UTC()}, nil
}

func (f *apiFake) HandleEvent(_ context.Context, event domain.Event) (domain.EventResult, error) {
	if f.handleEventFn != nil {
		return f.handleEventFn(event)
	}
	return domain.EventResult{Disposition: domain.Ignored, Reason: "ignored"}, nil
}

func (f *apiFake) ReconcileOnStartup(context.Context, string) error {
	return nil
}

func (f *apiFake) Status(context.Context, string) (domain.ServiceStatus, error) {
	if f.statusErr != nil {
		return domain.ServiceStatus{}, f.statusErr
	}
	return domain.ServiceStatus{Service: domain.Service{Name: "demo", Circuit: domain.Closed, UpdatedAt: time.Now().UTC()}}, nil
}

func (f *apiFake) History(context.Context, domain.HistoryQuery) (domain.HistoryPage, error) {
	return domain.HistoryPage{}, nil
}

func (f *apiFake) Incident(context.Context, string) (domain.Incident, error) {
	return domain.Incident{}, errors.New("unused")
}

var _ deploy.Coordinator = (*apiFake)(nil)
var _ deploy.Queries = (*apiFake)(nil)

type reportLookupFake struct {
	report Report
}

func (f reportLookupFake) Latest(context.Context, string) (Report, error) {
	return f.report, nil
}

func newTestServer(t *testing.T, fake *apiFake, options HTTPOptions) *Server {
	t.Helper()
	options.Coordinator = fake
	options.Queries = fake
	if options.Services == nil {
		options.Services = []config.Service{
			{
				Name: "demo", Repository: "owner/repo", Branches: []string{"refs/heads/main"},
				FaultModes: []string{"none", "probe_fail", "slow", "error_5xx", "oom"},
			},
		}
	}
	server, err := NewHTTP(options)
	if err != nil {
		t.Fatal(err)
	}
	return server
}

func testDeployment() domain.Deployment {
	return domain.Deployment{
		ID: "d_11111111111111111111111111111111", Service: "demo", Trigger: domain.CLI,
		Artifact: domain.Artifact{Version: "v1.2.3"}, TargetSlot: domain.Blue, State: domain.Pending,
		CreatedAt: time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC), UpdatedAt: time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC),
	}
}

func TestDynamicMetricsFuncAndRejectionHook(t *testing.T) {
	fake := &apiFake{submitErr: domain.ErrCircuitOpen}
	var rejectedService, rejectedReason string
	server := newTestServer(t, fake, HTTPOptions{
		AllowedCIDRs: []string{"172.30.0.0/24"},
		MetricsFunc: func(context.Context) string {
			return "deploypulse_circuit_open{service=\"demo\"} 1\n"
		},
		OnRejection: func(service, reason string) {
			rejectedService = service
			rejectedReason = reason
		},
	})

	req := httptest.NewRequest(http.MethodPost, "/v1/services/demo/deployments", strings.NewReader(`{"version":"v1"}`))
	res := httptest.NewRecorder()
	server.ManagementHandler().ServeHTTP(res, req)
	if res.Code != http.StatusLocked {
		t.Fatalf("status = %d, want 423", res.Code)
	}
	if rejectedService != "demo" || rejectedReason != "circuit_open" {
		t.Fatalf("rejection = (%q, %q), want (demo, circuit_open)", rejectedService, rejectedReason)
	}

	metricsReq := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	metricsReq.RemoteAddr = "172.30.0.10:12345"
	metricsRes := httptest.NewRecorder()
	server.WebhookHandler().ServeHTTP(metricsRes, metricsReq)
	if metricsRes.Code != http.StatusOK || !strings.Contains(metricsRes.Body.String(), `deploypulse_circuit_open{service="demo"} 1`) {
		t.Fatalf("metrics = %d %q", metricsRes.Code, metricsRes.Body.String())
	}
}

func TestAlertmanagerSummarizesUnknownOrMismatchedIdentityAsIgnored200(t *testing.T) {
	fake := &apiFake{
		handleEventFn: func(event domain.Event) (domain.EventResult, error) {
			if event.Identity.DeployID == "d_00000000000000000000000000000000" {
				return domain.EventResult{}, domain.ErrNotFound
			}
			return domain.EventResult{}, domain.ErrInvalidInput
		},
	}
	server := newTestServer(t, fake, HTTPOptions{AllowedCIDRs: []string{"172.30.0.0/24"}})
	body := `{"alerts":[
		{"status":"firing","labels":{"service":"demo","deploy_id":"d_00000000000000000000000000000000","version":"v1","slot":"blue"},"startsAt":"2026-12-04T00:00:00Z","fingerprint":"0123456789abcdef"},
		{"status":"firing","labels":{"service":"demo","deploy_id":"d_11111111111111111111111111111111","version":"v-wrong","slot":"green"},"startsAt":"2026-12-04T00:00:00Z","fingerprint":"fedcba9876543210"}
	]}`
	req := httptest.NewRequest(http.MethodPost, "/webhook/alertmanager", strings.NewReader(body))
	req.RemoteAddr = "172.30.0.2:9000"
	res := httptest.NewRecorder()
	server.WebhookHandler().ServeHTTP(res, req)
	if res.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body = %s", res.Code, res.Body.String())
	}
	var parsed wire.AlertResponse
	if err := json.Unmarshal(res.Body.Bytes(), &parsed); err != nil {
		t.Fatal(err)
	}
	if len(parsed.Results) != 2 || parsed.Results[0].Outcome != "ignored" || parsed.Results[1].Outcome != "ignored" {
		t.Fatalf("results = %+v, want 2 ignored results", parsed.Results)
	}
}
