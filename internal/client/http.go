package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/moshe-233/DeployPulse/internal/wire"
)

type Options struct {
	Endpoint   string
	Token      string
	Timeout    time.Duration
	HTTPClient *http.Client
}

type HTTPClient struct {
	endpoint   *url.URL
	token      string
	timeout    time.Duration
	httpClient *http.Client
}

type ServerError struct {
	StatusCode int
	Code       string
	Message    string
	RequestID  string
}

func (e *ServerError) Error() string {
	if e.Code == "" {
		return fmt.Sprintf("server returned HTTP %d", e.StatusCode)
	}
	return fmt.Sprintf("server returned HTTP %d %s: %s", e.StatusCode, e.Code, e.Message)
}

func NewHTTP(options Options) (*HTTPClient, error) {
	if options.Endpoint == "" {
		options.Endpoint = "http://127.0.0.1:9080"
	}
	endpoint, err := url.Parse(options.Endpoint)
	if err != nil || (endpoint.Scheme != "http" && endpoint.Scheme != "https") || endpoint.Host == "" || endpoint.User != nil {
		return nil, errors.New("client: endpoint must be an http(s) URL without user info")
	}
	if options.Timeout <= 0 {
		options.Timeout = 10 * time.Second
	}
	if options.HTTPClient == nil {
		options.HTTPClient = &http.Client{}
	}
	return &HTTPClient{endpoint: endpoint, token: options.Token, timeout: options.Timeout, httpClient: options.HTTPClient}, nil
}

func (c *HTTPClient) Deploy(ctx context.Context, service wire.ServiceName, request wire.DeployRequest) (wire.AdmissionResponse, error) {
	var response wire.AdmissionResponse
	err := c.doJSON(ctx, http.MethodPost, "/v1/services/"+url.PathEscape(string(service))+"/deployments", "", request, &response)
	return response, err
}

func (c *HTTPClient) Status(ctx context.Context, service wire.ServiceName) (wire.StatusResponse, error) {
	var response wire.StatusResponse
	err := c.doJSON(ctx, http.MethodGet, "/v1/services/"+url.PathEscape(string(service)), "", nil, &response)
	return response, err
}

func (c *HTTPClient) History(ctx context.Context, service wire.ServiceName, limit int, before *wire.DeploymentID) (wire.HistoryResponse, error) {
	query := url.Values{}
	if limit != 0 {
		query.Set("limit", strconv.Itoa(limit))
	}
	if before != nil && *before != "" {
		query.Set("before", string(*before))
	}
	var response wire.HistoryResponse
	err := c.doJSON(ctx, http.MethodGet, "/v1/services/"+url.PathEscape(string(service))+"/deployments", query.Encode(), nil, &response)
	return response, err
}

func (c *HTTPClient) Rollback(ctx context.Context, service wire.ServiceName) (wire.AdmissionResponse, error) {
	var response wire.AdmissionResponse
	err := c.doJSON(ctx, http.MethodPost, "/v1/services/"+url.PathEscape(string(service))+"/rollback", "", nil, &response)
	return response, err
}

func (c *HTTPClient) Unlock(ctx context.Context, service wire.ServiceName) (wire.Service, error) {
	var response wire.Service
	err := c.doJSON(ctx, http.MethodPost, "/v1/services/"+url.PathEscape(string(service))+"/unlock", "", nil, &response)
	return response, err
}

func (c *HTTPClient) Report(ctx context.Context, deploymentID wire.DeploymentID, markdown bool) (io.ReadCloser, error) {
	accept := "application/json"
	if markdown {
		accept = "text/markdown"
	}
	response, err := c.do(ctx, http.MethodGet, "/v1/deployments/"+url.PathEscape(string(deploymentID))+"/report", "", accept, nil)
	if err != nil {
		return nil, err
	}
	return response.Body, nil
}

func (c *HTTPClient) doJSON(ctx context.Context, method, path, query string, request any, response any) error {
	result, err := c.do(ctx, method, path, query, "application/json", request)
	if err != nil {
		return err
	}
	defer result.Body.Close()
	decoder := json.NewDecoder(result.Body)
	if err := decoder.Decode(response); err != nil {
		return fmt.Errorf("decode server response: %w", err)
	}
	return nil
}

func (c *HTTPClient) do(ctx context.Context, method, path, query, accept string, request any) (*http.Response, error) {
	if ctx == nil {
		return nil, errors.New("client: context must not be nil")
	}
	requestCtx, cancel := context.WithTimeout(ctx, c.timeout)
	var body io.Reader
	if request != nil {
		data, err := json.Marshal(request)
		if err != nil {
			cancel()
			return nil, fmt.Errorf("encode request: %w", err)
		}
		body = bytes.NewReader(data)
	}
	target := *c.endpoint
	target.Path = strings.TrimRight(target.Path, "/") + path
	target.RawQuery = query
	httpRequest, err := http.NewRequestWithContext(requestCtx, method, target.String(), body)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("create request: %w", err)
	}
	httpRequest.Header.Set("Accept", accept)
	if request != nil {
		httpRequest.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		httpRequest.Header.Set("Authorization", "Bearer "+c.token)
	}
	response, err := c.httpClient.Do(httpRequest)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("HTTP request: %w", err)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		cancel()
		defer response.Body.Close()
		var payload wire.ErrorResponse
		_ = json.NewDecoder(io.LimitReader(response.Body, 64<<10)).Decode(&payload)
		return nil, &ServerError{StatusCode: response.StatusCode, Code: payload.Error.Code, Message: payload.Error.Message, RequestID: payload.Error.RequestID}
	}
	response.Body = &cancelOnClose{ReadCloser: response.Body, cancel: cancel}
	return response, nil
}

type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (body *cancelOnClose) Close() error {
	err := body.ReadCloser.Close()
	body.cancel()
	return err
}

var _ Client = (*HTTPClient)(nil)
