package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/agent-cli-proxy/agent-cli-proxy/internal/config"
	"github.com/agent-cli-proxy/agent-cli-proxy/internal/lease"
)

// Client fetches leases and provider status from the central agent-cli-proxy server.
type Client struct {
	cfg  config.ClientConfig
	http *http.Client
}

func New(cfg config.ClientConfig) *Client {
	return &Client{
		cfg: cfg,
		http: &http.Client{
			Timeout: cfg.Timeout.Duration,
		},
	}
}

func (c *Client) FetchLease(ctx context.Context, providerName string, forceRefresh bool) (lease.Lease, error) {
	endpoint := fmt.Sprintf("%s/v1/lease/%s", c.cfg.ServerURL, url.PathEscape(providerName))
	bodyBytes, err := json.Marshal(lease.LeaseRequest{ForceRefresh: forceRefresh})
	if err != nil {
		return lease.Lease{}, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return lease.Lease{}, err
	}
	req.Header.Set("Authorization", "Bearer "+c.cfg.AuthToken)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return lease.Lease{}, fmt.Errorf("request lease from %s: %w", c.cfg.ServerURL, err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return lease.Lease{}, fmt.Errorf("read lease response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return lease.Lease{}, fmt.Errorf("server returned HTTP %d: %s", resp.StatusCode, extractAPIError(respBody))
	}

	var l lease.Lease
	if err := json.Unmarshal(respBody, &l); err != nil {
		return lease.Lease{}, fmt.Errorf("decode lease response: %w", err)
	}
	if err := l.Validate(); err != nil {
		return lease.Lease{}, fmt.Errorf("invalid lease from server: %w", err)
	}
	return l, nil
}

func (c *Client) Status(ctx context.Context) (lease.StatusResponse, error) {
	endpoint := c.cfg.ServerURL + "/v1/status"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return lease.StatusResponse{}, err
	}
	req.Header.Set("Authorization", "Bearer "+c.cfg.AuthToken)

	resp, err := c.http.Do(req)
	if err != nil {
		return lease.StatusResponse{}, fmt.Errorf("request status from %s: %w", c.cfg.ServerURL, err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return lease.StatusResponse{}, fmt.Errorf("read status response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return lease.StatusResponse{}, fmt.Errorf("server returned HTTP %d: %s", resp.StatusCode, extractAPIError(respBody))
	}

	var st lease.StatusResponse
	if err := json.Unmarshal(respBody, &st); err != nil {
		return lease.StatusResponse{}, fmt.Errorf("decode status response: %w", err)
	}
	return st, nil
}

func extractAPIError(body []byte) string {
	var parsed struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &parsed); err == nil && parsed.Error != "" {
		return parsed.Error
	}
	s := strings.TrimSpace(string(body))
	if len(s) > 256 {
		return s[:256] + "..."
	}
	return s
}
