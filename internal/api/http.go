package api

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/moshe-233/DeployPulse/internal/config"
	"github.com/moshe-233/DeployPulse/internal/deploy"
	"github.com/moshe-233/DeployPulse/internal/domain"
	"github.com/moshe-233/DeployPulse/internal/wire"
)

var (
	serviceNamePattern  = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
	versionPattern      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	deploymentIDPattern = regexp.MustCompile(`^d_[0-9a-f]{32}$`)
	shaPattern          = regexp.MustCompile(`^[0-9a-f]{40}(?:[0-9a-f]{24})?$`)
	fingerprintPattern  = regexp.MustCompile(`^[0-9a-f]{16}$`)
	gitDeliveryPattern  = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	reportPathPattern   = regexp.MustCompile(`^reports/r_[0-9a-f]{32}$`)
)

type HTTPOptions struct {
	Coordinator  deploy.Coordinator
	Queries      deploy.Queries
	Services     []config.Service
	Token        string
	GitSecret    string
	AllowedCIDRs []string
	MaxBodyBytes int64
	DedupWindow  time.Duration
	ReportLookup ReportLookup
	Metrics      string
	MetricsFunc  func(context.Context) string
	OnRejection  func(service, reason string)
	Ready        func() bool
	Now          func() time.Time
}

type Report struct {
	Incident domain.Incident
	JSON     []byte
	Markdown []byte
}

type ReportLookup interface {
	Latest(context.Context, string) (Report, error)
}

type Server struct {
	options      HTTPOptions
	mux          *http.ServeMux
	services     map[string]config.Service
	allowedCIDRs []netip.Prefix
}

func NewHTTP(options HTTPOptions) (*Server, error) {
	if options.Coordinator == nil || options.Queries == nil {
		return nil, errors.New("api: coordinator and queries are required")
	}
	if options.MaxBodyBytes <= 0 {
		options.MaxBodyBytes = 1 << 20
	}
	if options.Now == nil {
		options.Now = func() time.Time { return time.Now().UTC() }
	}
	if options.ReportLookup == nil {
		options.ReportLookup = unconfiguredReportLookup{}
	}
	server := &Server{options: options, services: make(map[string]config.Service)}
	for _, service := range options.Services {
		if !serviceNamePattern.MatchString(service.Name) {
			return nil, fmt.Errorf("api: invalid configured service %q", service.Name)
		}
		server.services[service.Name] = service
	}
	for _, raw := range options.AllowedCIDRs {
		prefix, err := netip.ParsePrefix(raw)
		if err != nil {
			return nil, fmt.Errorf("api: invalid allowed CIDR %q: %w", raw, err)
		}
		server.allowedCIDRs = append(server.allowedCIDRs, prefix.Masked())
	}
	server.mux = http.NewServeMux()
	server.registerRoutes()
	return server, nil
}

func (s *Server) Handler() http.Handler {
	return s.mux
}

func (s *Server) ManagementHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/v1/") {
			http.NotFound(w, r)
			return
		}
		s.mux.ServeHTTP(w, r)
	})
}

func (s *Server) WebhookHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/metrics" && !strings.HasPrefix(r.URL.Path, "/webhook/") {
			http.NotFound(w, r)
			return
		}
		s.mux.ServeHTTP(w, r)
	})
}

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("GET /v1/services/{service}", s.withManagement(s.status))
	s.mux.HandleFunc("POST /v1/services/{service}/deployments", s.withManagement(s.deploy))
	s.mux.HandleFunc("GET /v1/services/{service}/deployments", s.withManagement(s.history))
	s.mux.HandleFunc("POST /v1/services/{service}/rollback", s.withManagement(s.rollback))
	s.mux.HandleFunc("POST /v1/services/{service}/unlock", s.withManagement(s.unlock))
	s.mux.HandleFunc("GET /v1/deployments/{deploy_id}/report", s.withManagement(s.report))
	s.mux.HandleFunc("POST /webhook/git", s.gitWebhook)
	s.mux.HandleFunc("POST /webhook/alertmanager", s.alertmanagerWebhook)
	s.mux.HandleFunc("GET /metrics", s.metrics)
}

func (s *Server) withManagement(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.authorizeManagement(w, r) {
			return
		}
		next(w, r)
	}
}

func (s *Server) authorizeManagement(w http.ResponseWriter, r *http.Request) bool {
	if s.options.Token == "" {
		return true
	}
	const prefix = "Bearer "
	header := r.Header.Get("Authorization")
	if !strings.HasPrefix(header, prefix) || !hmac.Equal([]byte(strings.TrimPrefix(header, prefix)), []byte(s.options.Token)) {
		s.writeError(w, r, http.StatusUnauthorized, "unauthorized", "missing or invalid bearer token")
		return false
	}
	return true
}

func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	service, ok := s.pathService(r)
	if !ok {
		s.writeError(w, r, http.StatusBadRequest, "invalid_input", "invalid service name")
		return
	}
	result, err := s.options.Queries.Status(r.Context(), service)
	if err != nil {
		s.writeMappedError(w, r, err)
		return
	}
	s.writeJSON(w, http.StatusOK, statusResponse(result))
}

func (s *Server) deploy(w http.ResponseWriter, r *http.Request) {
	if !s.ready(w, r) {
		return
	}
	service, ok := s.pathService(r)
	if !ok {
		s.writeError(w, r, http.StatusBadRequest, "invalid_input", "invalid service name")
		return
	}
	var request wire.DeployRequest
	if err := s.decodeStrictJSON(w, r, &request); err != nil {
		return
	}
	if err := validateDeployRequest(request); err != nil {
		s.writeError(w, r, http.StatusBadRequest, "invalid_input", err.Error())
		return
	}
	if configured, ok := s.services[service]; ok {
		faultMode := "none"
		if request.FaultMode != nil {
			faultMode = string(*request.FaultMode)
		}
		if !containsString(configured.FaultModes, faultMode) {
			s.writeError(w, r, http.StatusBadRequest, "invalid_input", "fault_mode is not enabled for service")
			return
		}
	}
	intent := domain.Intent{Service: service, Version: string(request.Version), Trigger: domain.CLI}
	if request.FaultMode != nil {
		intent.FaultMode = string(*request.FaultMode)
	}
	deployment, disposition, err := s.options.Coordinator.Submit(r.Context(), intent)
	if err != nil {
		s.writeMappedError(w, r, err)
		return
	}
	s.writeJSON(w, http.StatusAccepted, wire.AdmissionResponse{Deployment: deploymentResponse(deployment), Outcome: string(disposition)})
}

func (s *Server) history(w http.ResponseWriter, r *http.Request) {
	service, ok := s.pathService(r)
	if !ok {
		s.writeError(w, r, http.StatusBadRequest, "invalid_input", "invalid service name")
		return
	}
	limit, err := queryLimit(r.URL.Query().Get("limit"))
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "invalid_input", err.Error())
		return
	}
	before := r.URL.Query().Get("before")
	if before != "" && !deploymentIDPattern.MatchString(before) {
		s.writeError(w, r, http.StatusBadRequest, "invalid_input", "invalid before deployment ID")
		return
	}
	page, err := s.options.Queries.History(r.Context(), domain.HistoryQuery{Service: service, Limit: limit, BeforeID: before})
	if err != nil {
		s.writeMappedError(w, r, err)
		return
	}
	items := make([]wire.Deployment, 0, len(page.Items))
	for _, item := range page.Items {
		items = append(items, deploymentResponse(item))
	}
	var next *wire.DeploymentID
	if page.NextBeforeID != "" {
		value := wire.DeploymentID(page.NextBeforeID)
		next = &value
	}
	s.writeJSON(w, http.StatusOK, wire.HistoryResponse{Items: items, NextBeforeID: next})
}

func (s *Server) rollback(w http.ResponseWriter, r *http.Request) {
	if !s.ready(w, r) {
		return
	}
	service, ok := s.pathService(r)
	if !ok {
		s.writeError(w, r, http.StatusBadRequest, "invalid_input", "invalid service name")
		return
	}
	deployment, err := s.options.Coordinator.ManualRollback(r.Context(), service)
	if err != nil {
		s.writeMappedError(w, r, err)
		return
	}
	s.writeJSON(w, http.StatusAccepted, wire.AdmissionResponse{Deployment: deploymentResponse(deployment), Outcome: string(domain.Accepted)})
}

func (s *Server) unlock(w http.ResponseWriter, r *http.Request) {
	if !s.ready(w, r) {
		return
	}
	service, ok := s.pathService(r)
	if !ok {
		s.writeError(w, r, http.StatusBadRequest, "invalid_input", "invalid service name")
		return
	}
	result, err := s.options.Coordinator.Unlock(r.Context(), service)
	if err != nil {
		s.writeMappedError(w, r, err)
		return
	}
	s.writeJSON(w, http.StatusOK, serviceResponse(result))
}

func (s *Server) report(w http.ResponseWriter, r *http.Request) {
	deployID := r.PathValue("deploy_id")
	if !deploymentIDPattern.MatchString(deployID) {
		s.writeError(w, r, http.StatusBadRequest, "invalid_input", "invalid deployment ID")
		return
	}
	report, err := s.options.ReportLookup.Latest(r.Context(), deployID)
	if err != nil {
		s.writeMappedError(w, r, err)
		return
	}
	if strings.Contains(r.Header.Get("Accept"), "text/markdown") {
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(report.Markdown)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(report.JSON)
}

func (s *Server) gitWebhook(w http.ResponseWriter, r *http.Request) {
	if !s.verifyGitSignature(w, r) {
		return
	}
	eventName := r.Header.Get("X-GitHub-Event")
	if eventName == "" {
		s.writeError(w, r, http.StatusBadRequest, "invalid_input", "missing GitHub event header")
		return
	}
	if eventName != "push" {
		s.writeJSON(w, http.StatusAccepted, wire.GitResponse{Outcome: string(domain.Ignored), Reason: "unsupported_event"})
		return
	}
	body, err := s.readBody(r)
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "invalid_input", err.Error())
		return
	}
	var push wire.GitPush
	if err := decodeProviderJSON(body, &push); err != nil {
		s.writeError(w, r, http.StatusBadRequest, "invalid_input", err.Error())
		return
	}
	if push.Ref == "" || push.After == "" || push.Repository.FullName == "" {
		s.writeError(w, r, http.StatusBadRequest, "invalid_input", "GitHub push payload is missing required fields")
		return
	}
	delivery := r.Header.Get("X-GitHub-Delivery")
	if !gitDeliveryPattern.MatchString(delivery) {
		s.writeError(w, r, http.StatusBadRequest, "invalid_input", "missing GitHub delivery ID")
		return
	}
	if push.Deleted != nil && *push.Deleted {
		s.writeJSON(w, http.StatusAccepted, wire.GitResponse{Outcome: string(domain.Ignored), Reason: "deleted_ref"})
		return
	}
	if !shaPattern.MatchString(push.After) {
		s.writeError(w, r, http.StatusBadRequest, "invalid_input", "GitHub commit SHA is invalid")
		return
	}
	if strings.Trim(push.After, "0") == "" {
		s.writeJSON(w, http.StatusAccepted, wire.GitResponse{Outcome: string(domain.Ignored), Reason: "invalid_or_zero_commit"})
		return
	}
	service, ok := s.matchRepository(push.Repository.FullName)
	if !ok {
		s.writeJSON(w, http.StatusAccepted, wire.GitResponse{Outcome: string(domain.Ignored), Reason: "unknown_repository"})
		return
	}
	if !s.allowedBranch(service, push.Ref) {
		s.writeJSON(w, http.StatusAccepted, wire.GitResponse{Outcome: string(domain.Ignored), Reason: "ref_not_allowed"})
		return
	}
	if !s.ready(w, r) {
		return
	}
	deliveryID := deterministicDeliveryID(service.Name, delivery)
	deployment, disposition, err := s.options.Coordinator.Submit(r.Context(), domain.Intent{
		Service: service.Name, Version: push.After, Trigger: domain.Webhook, DeliveryID: deliveryID,
		SourceRepository: push.Repository.FullName, SourceRef: push.Ref,
	})
	if err != nil {
		s.writeMappedError(w, r, err)
		return
	}
	s.writeJSON(w, http.StatusAccepted, wire.GitResponse{
		Deployment: ptrDeployment(deployment),
		Outcome:    string(disposition),
		Reason:     string(disposition),
	})
}

func (s *Server) alertmanagerWebhook(w http.ResponseWriter, r *http.Request) {
	if !s.allowedSource(r) {
		s.writeError(w, r, http.StatusForbidden, "forbidden", "source address is not allowed")
		return
	}
	body, err := s.readBody(r)
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "invalid_input", err.Error())
		return
	}
	var batch wire.AlertBatch
	if err := decodeProviderJSON(body, &batch); err != nil {
		s.writeError(w, r, http.StatusBadRequest, "invalid_input", err.Error())
		return
	}
	if len(batch.Alerts) > 1000 {
		s.writeError(w, r, http.StatusBadRequest, "invalid_input", "too many alerts")
		return
	}
	results := make([]wire.AlertResult, 0, len(batch.Alerts))
	var firstErr error
	for index, alert := range batch.Alerts {
		result, err := s.handleAlert(r, index, alert)
		if err != nil && firstErr == nil {
			firstErr = err
		}
		results = append(results, result)
	}
	if firstErr != nil {
		s.writeMappedError(w, r, firstErr)
		return
	}
	s.writeJSON(w, http.StatusOK, wire.AlertResponse{Results: results})
}

func (s *Server) handleAlert(r *http.Request, index int, alert wire.Alert) (wire.AlertResult, error) {
	result := wire.AlertResult{Index: int64(index)}
	if alert.Status == "resolved" {
		result.Outcome, result.Reason = string(domain.Ignored), "resolved"
		return result, nil
	}
	if alert.Status != "firing" {
		result.Outcome, result.Reason = string(domain.Ignored), "unsupported_status"
		return result, nil
	}
	if err := validateAlert(alert); err != nil {
		result.Outcome, result.Reason = string(domain.Ignored), "invalid_alert"
		return result, nil
	}
	started, err := time.Parse(time.RFC3339Nano, alert.StartsAt)
	if err != nil {
		result.Outcome, result.Reason = string(domain.Ignored), "invalid_alert"
		return result, nil
	}
	if !s.readyForEvent(r) {
		return result, domain.ErrReconciliationRequired
	}
	eventResult, err := s.options.Coordinator.HandleEvent(r.Context(), domain.Event{
		Identity: domain.Identity{
			Service: string(alert.Labels.Service), DeployID: string(alert.Labels.DeployID),
			Version: string(alert.Labels.Version), Slot: domain.Slot(alert.Labels.Slot),
		},
		Source: domain.Alertmanager, StartsAt: started.UTC(), ReceivedAt: s.options.Now(), ProviderKey: alert.Fingerprint, Firing: true,
	})
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			result.Outcome, result.Reason = string(domain.Ignored), "unknown_deployment"
			return result, nil
		}
		if errors.Is(err, domain.ErrInvalidInput) {
			result.Outcome, result.Reason = string(domain.Ignored), "identity_mismatch"
			return result, nil
		}
		return result, err
	}
	result.Outcome, result.Reason = string(eventResult.Disposition), eventResult.Reason
	if eventResult.IncidentID != "" {
		id := wire.ReportID(eventResult.IncidentID)
		result.IncidentID = &id
	}
	return result, nil
}

func (s *Server) metrics(w http.ResponseWriter, r *http.Request) {
	if !s.allowedSource(r) {
		s.writeError(w, r, http.StatusForbidden, "forbidden", "source address is not allowed")
		return
	}
	metrics := ""
	if s.options.MetricsFunc != nil {
		metrics = s.options.MetricsFunc(r.Context())
	} else {
		metrics = s.options.Metrics
	}
	if metrics == "" {
		metrics = "# HELP deploypulse_up DeployPulse control plane availability\n# TYPE deploypulse_up gauge\ndeploypulse_up 1\n"
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, metrics)
}

func (s *Server) verifyGitSignature(w http.ResponseWriter, r *http.Request) bool {
	if s.options.GitSecret == "" {
		s.writeError(w, r, http.StatusForbidden, "forbidden", "Git webhook secret is not configured")
		return false
	}
	body, err := s.readBody(r)
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "invalid_input", err.Error())
		return false
	}
	signature := r.Header.Get("X-Hub-Signature-256")
	const prefix = "sha256="
	if !strings.HasPrefix(signature, prefix) {
		s.writeError(w, r, http.StatusUnauthorized, "unauthorized", "missing GitHub signature")
		return false
	}
	expected := hmac.New(sha256.New, []byte(s.options.GitSecret))
	_, _ = expected.Write(body)
	actual, err := hex.DecodeString(strings.TrimPrefix(signature, prefix))
	if err != nil || !hmac.Equal(actual, expected.Sum(nil)) {
		s.writeError(w, r, http.StatusForbidden, "forbidden", "GitHub signature mismatch")
		return false
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	return true
}

func (s *Server) allowedSource(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	address, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	for _, prefix := range s.allowedCIDRs {
		if prefix.Contains(address) {
			return true
		}
	}
	return false
}

func (s *Server) ready(w http.ResponseWriter, r *http.Request) bool {
	if s.readyForEvent(r) {
		return true
	}
	s.writeError(w, r, http.StatusServiceUnavailable, "not_ready", "startup reconciliation is incomplete")
	return false
}

func (s *Server) readyForEvent(r *http.Request) bool {
	return s.options.Ready == nil || s.options.Ready()
}

func (s *Server) pathService(r *http.Request) (string, bool) {
	service := r.PathValue("service")
	return service, serviceNamePattern.MatchString(service)
}

func (s *Server) matchRepository(repository string) (config.Service, bool) {
	for _, service := range s.services {
		if service.Repository == repository {
			return service, true
		}
	}
	return config.Service{}, false
}

func (s *Server) allowedBranch(service config.Service, ref string) bool {
	for _, branch := range service.Branches {
		if branch == ref {
			return true
		}
	}
	return false
}

func (s *Server) readBody(r *http.Request) ([]byte, error) {
	reader := io.LimitReader(r.Body, s.options.MaxBodyBytes+1)
	body, err := io.ReadAll(reader)
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > s.options.MaxBodyBytes {
		return nil, errors.New("request body exceeds configured limit")
	}
	return body, nil
}

func (s *Server) decodeStrictJSON(w http.ResponseWriter, r *http.Request, target any) error {
	body, err := s.readBody(r)
	if err != nil {
		s.writeError(w, r, http.StatusBadRequest, "invalid_input", err.Error())
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		s.writeError(w, r, http.StatusBadRequest, "invalid_input", "invalid JSON request")
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		s.writeError(w, r, http.StatusBadRequest, "invalid_input", "request must contain one JSON value")
		return errors.New("multiple JSON values")
	}
	return nil
}

func decodeProviderJSON(body []byte, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(body))
	if err := decoder.Decode(target); err != nil {
		return errors.New("invalid JSON request")
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return errors.New("request must contain one JSON value")
	}
	return nil
}

func (s *Server) writeMappedError(w http.ResponseWriter, r *http.Request, err error) {
	status, code := mapError(err)
	s.writeError(w, r, status, code, publicError(err))
}

func mapError(err error) (int, string) {
	switch {
	case errors.Is(err, domain.ErrInvalidInput):
		return http.StatusBadRequest, "invalid_input"
	case errors.Is(err, domain.ErrNotFound):
		return http.StatusNotFound, "not_found"
	case errors.Is(err, domain.ErrCircuitOpen):
		return http.StatusLocked, "circuit_open"
	case errors.Is(err, domain.ErrNoRollbackTarget):
		return http.StatusConflict, "no_rollback_target"
	case errors.Is(err, domain.ErrEvidenceUnavailable):
		return http.StatusServiceUnavailable, "evidence_unavailable"
	case errors.Is(err, domain.ErrReconciliationRequired):
		return http.StatusServiceUnavailable, "not_ready"
	case errors.Is(err, domain.ErrConflict):
		if strings.Contains(strings.ToLower(err.Error()), "slot") {
			return http.StatusConflict, "slot_occupied"
		}
		return http.StatusConflict, "service_busy"
	default:
		return http.StatusInternalServerError, "internal_error"
	}
}

func publicError(err error) string {
	if err == nil {
		return "internal error"
	}
	switch {
	case errors.Is(err, domain.ErrInvalidInput):
		return err.Error()
	case errors.Is(err, domain.ErrNotFound):
		return "resource not found"
	case errors.Is(err, domain.ErrCircuitOpen):
		return "service circuit is open"
	case errors.Is(err, domain.ErrNoRollbackTarget):
		return "no rollback target is available"
	case errors.Is(err, domain.ErrEvidenceUnavailable):
		return "evidence is unavailable"
	case errors.Is(err, domain.ErrReconciliationRequired):
		return "startup reconciliation is incomplete"
	case errors.Is(err, domain.ErrConflict):
		return "request conflicts with current service state"
	default:
		return "internal error"
	}
}

func (s *Server) writeError(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	if s.options.OnRejection != nil && status >= 400 && status < 500 {
		svc := ""
		if r != nil {
			svc = r.PathValue("service")
		}
		if !serviceNamePattern.MatchString(svc) {
			svc = "unknown"
		}
		s.options.OnRejection(svc, code)
	}
	s.writeJSON(w, status, wire.ErrorResponse{Error: wire.ErrorDetail{Code: code, Message: message, RequestID: requestID(r)}})
}

func (s *Server) writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func requestID(r *http.Request) string {
	if value := strings.TrimSpace(r.Header.Get("X-Request-ID")); value != "" && len(value) <= 128 {
		return value
	}
	var random [16]byte
	if _, err := rand.Read(random[:]); err == nil {
		return "req_" + hex.EncodeToString(random[:])
	}
	return "req_" + strconv.FormatInt(time.Now().UnixNano(), 10)
}

func validateDeployRequest(request wire.DeployRequest) error {
	if !versionPattern.MatchString(string(request.Version)) {
		return errors.New("version is invalid")
	}
	if request.FaultMode != nil {
		switch *request.FaultMode {
		case "none", "probe_fail", "slow", "error_5xx", "oom":
		default:
			return errors.New("fault_mode is invalid")
		}
	}
	return nil
}

func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func validateAlert(alert wire.Alert) error {
	if !fingerprintPattern.MatchString(alert.Fingerprint) {
		return errors.New("fingerprint is invalid")
	}
	if !serviceNamePattern.MatchString(string(alert.Labels.Service)) ||
		!deploymentIDPattern.MatchString(string(alert.Labels.DeployID)) ||
		!versionPattern.MatchString(string(alert.Labels.Version)) ||
		(alert.Labels.Slot != "blue" && alert.Labels.Slot != "green") {
		return errors.New("alert identity labels are invalid")
	}
	return nil
}

func queryLimit(raw string) (int, error) {
	if raw == "" {
		return 0, nil
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < 1 || value > 100 {
		return 0, errors.New("limit must be between 1 and 100")
	}
	return value, nil
}

func deterministicDeliveryID(service, delivery string) string {
	value, _ := json.Marshal([]string{service, delivery})
	sum := sha256.Sum256(value)
	return "d_" + hex.EncodeToString(sum[:])[:32]
}

func ptrDeployment(value domain.Deployment) *wire.Deployment {
	response := deploymentResponse(value)
	return &response
}

func deploymentResponse(value domain.Deployment) wire.Deployment {
	return wire.Deployment{
		ID: wire.DeploymentID(value.ID), Service: wire.ServiceName(value.Service), TriggerType: string(value.Trigger),
		Version: wire.Version(value.Artifact.Version), ImageTag: stringPointer(value.Artifact.ImageTag),
		ImageSHA256: imagePointer(value.Artifact.ImageSHA256), TargetSlot: wire.Slot(value.TargetSlot),
		Status: wire.State(value.State), ErrorReason: stringPointer(value.ErrorReason),
		RollbackOf: deploymentIDPointer(value.RollbackOf), ContainerID: value.ContainerID,
		CreatedAt: value.CreatedAt.UTC().Format(time.RFC3339Nano), UpdatedAt: value.UpdatedAt.UTC().Format(time.RFC3339Nano),
		FinishedAt: timePointer(value.FinishedAt), SwitchedAt: timePointer(value.SwitchedAt),
		ObservationDeadline: timePointer(value.ObservationDeadline),
	}
}

func statusResponse(value domain.ServiceStatus) wire.StatusResponse {
	result := wire.StatusResponse{Service: serviceResponse(value.Service), Warnings: value.Warnings}
	if value.Current != nil {
		current := deploymentResponse(*value.Current)
		result.Current = &current
	}
	if value.Lock != nil {
		result.Lock = &wire.ServiceLock{
			DeployID: wire.DeploymentID(value.Lock.DeployID), HolderInstanceID: value.Lock.HolderInstanceID,
			AcquiredAt: value.Lock.AcquiredAt.UTC().Format(time.RFC3339Nano), ExpiresAt: value.Lock.ExpiresAt.UTC().Format(time.RFC3339Nano),
		}
	}
	return result
}

func serviceResponse(value domain.Service) wire.Service {
	result := wire.Service{Name: wire.ServiceName(value.Name), CircuitState: string(value.Circuit), ConsecutiveFailures: value.ConsecutiveFailures, UpdatedAt: value.UpdatedAt.UTC().Format(time.RFC3339Nano)}
	if value.ActiveSlot != nil {
		slot := wire.Slot(*value.ActiveSlot)
		result.ActiveSlot = &slot
	}
	if value.LastRollbackAt != nil {
		result.LastRollbackAt = timePointer(value.LastRollbackAt)
	}
	if value.CircuitOpenedAt != nil {
		result.CircuitOpenedAt = timePointer(value.CircuitOpenedAt)
	}
	if value.Stable != nil {
		result.Stable = &wire.Stable{DeployID: wire.DeploymentID(value.Stable.DeployID), Artifact: wire.Artifact{Version: wire.Version(value.Stable.Artifact.Version), ImageTag: value.Stable.Artifact.ImageTag, ImageSHA256: wire.ImageSHA256(value.Stable.Artifact.ImageSHA256)}}
	}
	return result
}

func stringPointer(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

func imagePointer(value string) *wire.ImageSHA256 {
	if value == "" {
		return nil
	}
	result := wire.ImageSHA256(value)
	return &result
}

func deploymentIDPointer(value *string) *wire.DeploymentID {
	if value == nil {
		return nil
	}
	result := wire.DeploymentID(*value)
	return &result
}

func timePointer(value *time.Time) *string {
	if value == nil {
		return nil
	}
	result := value.UTC().Format(time.RFC3339Nano)
	return &result
}

type incidentLookup interface {
	LatestIncident(context.Context, string) (domain.Incident, error)
}

type durableReportLookup struct {
	incidents incidentLookup
	root      string
}

type unconfiguredReportLookup struct{}

func (unconfiguredReportLookup) Latest(context.Context, string) (Report, error) {
	return Report{}, fmt.Errorf("%w: report lookup is not configured", domain.ErrEvidenceUnavailable)
}

func NewDurableReportLookup(incidents incidentLookup, root string) ReportLookup {
	return durableReportLookup{incidents: incidents, root: root}
}

func (lookup durableReportLookup) Latest(ctx context.Context, deploymentID string) (Report, error) {
	if err := ctx.Err(); err != nil {
		return Report{}, err
	}
	if !deploymentIDPattern.MatchString(deploymentID) {
		return Report{}, fmt.Errorf("%w: invalid deployment ID", domain.ErrInvalidInput)
	}
	if lookup.incidents == nil || lookup.root == "" {
		return Report{}, fmt.Errorf("%w: report lookup is not configured", domain.ErrEvidenceUnavailable)
	}
	incident, err := lookup.incidents.LatestIncident(ctx, deploymentID)
	if err != nil {
		return Report{}, err
	}
	if incident.Identity.DeployID != deploymentID || !validReportPath(incident.ReportBasePath) {
		return Report{}, fmt.Errorf("%w: incident report path is invalid", domain.ErrEvidenceUnavailable)
	}
	jsonPath, markdownPath, err := resolveContainedReportFiles(lookup.root, incident.ReportBasePath)
	if err != nil {
		return Report{}, err
	}
	jsonBody, err := readReportFile(ctx, jsonPath)
	if err != nil {
		return Report{}, err
	}
	markdown, err := readReportFile(ctx, markdownPath)
	if err != nil {
		return Report{}, err
	}
	return Report{Incident: incident, JSON: jsonBody, Markdown: markdown}, nil
}

func validReportPath(path string) bool {
	return reportPathPattern.MatchString(path)
}

func resolveContainedReportFiles(root, reportPath string) (string, string, error) {
	rootPath, err := filepath.Abs(root)
	if err != nil {
		return "", "", fmt.Errorf("%w: resolve report root: %v", domain.ErrEvidenceUnavailable, err)
	}
	rootInfo, err := os.Stat(rootPath)
	if err != nil {
		return "", "", fmt.Errorf("%w: stat report root: %v", domain.ErrEvidenceUnavailable, err)
	}
	if !rootInfo.IsDir() {
		return "", "", fmt.Errorf("%w: report root is not a directory", domain.ErrEvidenceUnavailable)
	}
	realRoot, err := filepath.EvalSymlinks(rootPath)
	if err != nil {
		return "", "", fmt.Errorf("%w: resolve report root symlinks: %v", domain.ErrEvidenceUnavailable, err)
	}
	base := filepath.Join(rootPath, filepath.FromSlash(reportPath))
	resolved := make([]string, 2)
	for index, suffix := range []string{".json", ".md"} {
		path, pathErr := filepath.EvalSymlinks(base + suffix)
		if pathErr != nil {
			return "", "", fmt.Errorf("%w: resolve report file: %v", domain.ErrEvidenceUnavailable, pathErr)
		}
		relative, relativeErr := filepath.Rel(realRoot, path)
		if relativeErr != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			return "", "", fmt.Errorf("%w: report path escapes root", domain.ErrEvidenceUnavailable)
		}
		info, statErr := os.Stat(path)
		if statErr != nil {
			return "", "", fmt.Errorf("%w: stat report file: %v", domain.ErrEvidenceUnavailable, statErr)
		}
		if !info.Mode().IsRegular() {
			return "", "", fmt.Errorf("%w: report file is not regular", domain.ErrEvidenceUnavailable)
		}
		resolved[index] = path
	}
	return resolved[0], resolved[1], nil
}

func readReportFile(ctx context.Context, path string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	body, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("%w: read report file: %v", domain.ErrEvidenceUnavailable, err)
	}
	return body, nil
}
