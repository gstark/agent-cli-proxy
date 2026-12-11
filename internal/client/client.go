package client

import (
	"bufio"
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

	"github.com/gstark/agent-cli-proxy/internal/config"
	"github.com/gstark/agent-cli-proxy/internal/lease"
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

// LogOptions configures fetching or live-tailing broker request logs.
type LogOptions struct {
	Tail     int
	Follow   bool
	Provider string
}

// FetchLogs retrieves recent request events once (follow=false).
func (c *Client) FetchLogs(ctx context.Context, opts LogOptions) ([]lease.RequestEvent, error) {
	endpoint := c.logsURL(opts, false)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.cfg.AuthToken)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request logs from %s: %w", c.cfg.ServerURL, err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("read logs response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("server returned HTTP %d: %s", resp.StatusCode, extractAPIError(respBody))
	}

	var events []lease.RequestEvent
	if err := json.Unmarshal(respBody, &events); err != nil {
		return nil, fmt.Errorf("decode logs response: %w", err)
	}
	return events, nil
}

// StreamLogs live-tails request events from GET /v1/logs via SSE until ctx is canceled.
func (c *Client) StreamLogs(ctx context.Context, opts LogOptions, onEvent func(lease.RequestEvent) error) error {
	endpoint := c.logsURL(opts, true)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.cfg.AuthToken)
	req.Header.Set("Accept", "text/event-stream")

	streamClient := &http.Client{
		Transport: c.http.Transport,
		Timeout:   0,
	}
	resp, err := streamClient.Do(req)
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return nil
		}
		return fmt.Errorf("stream logs from %s: %w", c.cfg.ServerURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return fmt.Errorf("server returned HTTP %d: %s", resp.StatusCode, extractAPIError(respBody))
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" {
			continue
		}
		var ev lease.RequestEvent
		if err := json.Unmarshal([]byte(payload), &ev); err != nil {
			return fmt.Errorf("decode log event: %w", err)
		}
		if err := onEvent(ev); err != nil {
			return err
		}
	}
	if err := scanner.Err(); err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return nil
		}
		return fmt.Errorf("read log stream: %w", err)
	}
	return nil
}

func (c *Client) logsURL(opts LogOptions, follow bool) string {
	q := url.Values{}
	if opts.Tail >= 0 {
		q.Set("tail", strconv.Itoa(opts.Tail))
	}
	q.Set("follow", strconv.FormatBool(follow))
	if opts.Provider != "" {
		q.Set("provider", opts.Provider)
	}
	return c.cfg.ServerURL + "/v1/logs?" + q.Encode()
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
