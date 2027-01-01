// Package localapi provides the daemon's localhost HTTP API server and client.
// The server exposes daemon state, link info, logs, and control endpoints (shutdown, restart).
// The client is used by the tray app to poll daemon state.
package localapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const clientTimeout = 30 * time.Second
const pluginUpdateTimeout = 2 * time.Minute

// Allow about 4 KiB per entry in a full default ring. Legacy daemons
// included entire save summaries in multiple entries per parse.
const maxLogsResponseBytes = 4 << 20

// Client is an HTTP client for the daemon's local API.
type Client struct {
	baseURL string
	http    *http.Client
}

// NewClient creates a client targeting the given base URL (e.g. "http://localhost:9182").
func NewClient(baseURL string) *Client {
	return &Client{
		baseURL: baseURL,
		http: &http.Client{
			Timeout:       clientTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// Boot returns the daemon's current boot state.
func (c *Client) Boot(ctx context.Context) (*BootResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/boot", nil)
	if err != nil {
		return nil, fmt.Errorf("build boot request: %w", err)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("boot request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("boot HTTP %d", resp.StatusCode)
	}
	var result BootResponse
	if decErr := json.NewDecoder(resp.Body).Decode(&result); decErr != nil {
		return nil, fmt.Errorf("decode boot response: %w", decErr)
	}

	return &result, nil
}

// Link returns the source link code and URL. The HTTP status code is
// returned alongside the response to distinguish 200/404/503.
func (c *Client) Link(ctx context.Context) (*LinkResponse, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/link", nil)
	if err != nil {
		return nil, 0, fmt.Errorf("build link request: %w", err)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("link request: %w", err)
	}
	defer resp.Body.Close()

	var result LinkResponse
	if decErr := json.NewDecoder(resp.Body).Decode(&result); decErr != nil {
		return nil, resp.StatusCode, fmt.Errorf("decode link response: %w", decErr)
	}

	return &result, resp.StatusCode, nil
}

// Logs returns the daemon's captured log entries.
func (c *Client) Logs(ctx context.Context) ([]LogEntry, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/logs", nil)
	if err != nil {
		return nil, fmt.Errorf("build logs request: %w", err)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("logs request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("logs unavailable (HTTP %d)", resp.StatusCode)
	}
	// Check the actual body before allocating attribute maps, even when
	// the response is streamed or transparently decompressed.
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxLogsResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read logs response: %w", err)
	}
	if len(body) > maxLogsResponseBytes {
		return nil, fmt.Errorf("logs response too large")
	}

	var result LogsResponse
	if decErr := json.Unmarshal(body, &result); decErr != nil {
		return nil, fmt.Errorf("decode logs response: %w", decErr)
	}

	return result.Entries, nil
}

// Shutdown requests a graceful daemon shutdown via POST /shutdown.
func (c *Client) Shutdown(ctx context.Context) error {
	return c.shutdown(ctx, "/shutdown")
}

// ErrRegistrationChanged reports that the receiver no longer matches the boot sample.
var ErrRegistrationChanged = errors.New("daemon registration changed")

// Retire stops only the registration observed by setup. Use a distinct path
// so an older daemon cannot mistake this for an unconditional shutdown.
func (c *Client) Retire(ctx context.Context, generation string) error {
	return c.shutdown(ctx, retirePath+"?registrationId="+url.QueryEscape(generation))
}

func (c *Client) shutdown(ctx context.Context, path string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, nil)
	if err != nil {
		return fmt.Errorf("build shutdown request: %w", err)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("shutdown request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusPreconditionFailed {
		return ErrRegistrationChanged
	}
	var result OKResponse
	if decErr := json.NewDecoder(resp.Body).Decode(&result); decErr != nil {
		return fmt.Errorf("decode shutdown response: %w", decErr)
	}

	if !result.OK {
		return fmt.Errorf("shutdown: %s", result.Error)
	}

	return nil
}

// Repair triggers re-pairing via POST /repair.
// Returns the new link code, URL, and expiry for the re-linking flow.
func (c *Client) Repair(ctx context.Context) (*LinkResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+repairPath, nil)
	if err != nil {
		return nil, fmt.Errorf("build repair request: %w", err)
	}

	req.Header.Set("X-Savecraft-Action", "change-account")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("repair request: %w", err)
	}
	defer resp.Body.Close()

	var result LinkResponse
	if decErr := json.NewDecoder(resp.Body).Decode(&result); decErr != nil {
		return nil, fmt.Errorf("decode repair response: %w", decErr)
	}

	if result.Error != "" {
		return nil, fmt.Errorf("repair: %s", result.Error)
	}

	return &result, nil
}

// UpdatePlugins triggers an immediate plugin update check via POST /update-plugins.
// On partial failure the response contains both successful and failed game IDs.
func (c *Client) UpdatePlugins(ctx context.Context) (*UpdatePluginsResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/update-plugins", nil)
	if err != nil {
		return nil, fmt.Errorf("build update-plugins request: %w", err)
	}

	// The daemon reports per-game results only after the entire batch.
	// Match the tray and CLI deadlines without changing concurrent polls.
	client := *c.http
	client.Timeout = pluginUpdateTimeout
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("update-plugins request: %w", err)
	}
	defer resp.Body.Close()

	var result UpdatePluginsResponse
	if decErr := json.NewDecoder(resp.Body).Decode(&result); decErr != nil {
		return nil, fmt.Errorf("decode update-plugins response: %w", decErr)
	}

	if len(result.Failed) > 0 {
		return &result, fmt.Errorf("plugin update failed for %s", strings.Join(result.Failed, ", "))
	}
	if result.Error != "" {
		return &result, fmt.Errorf("update-plugins: %s", result.Error)
	}
	if resp.StatusCode != http.StatusOK || result.Updated == nil {
		return nil, fmt.Errorf("invalid update-plugins response (HTTP %d)", resp.StatusCode)
	}

	return &result, nil
}

// Restart requests a daemon restart via POST /restart.
func (c *Client) Restart(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/restart", nil)
	if err != nil {
		return fmt.Errorf("build restart request: %w", err)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("restart request: %w", err)
	}
	defer resp.Body.Close()

	var result OKResponse
	if decErr := json.NewDecoder(resp.Body).Decode(&result); decErr != nil {
		return fmt.Errorf("decode restart response: %w", decErr)
	}

	if !result.OK {
		return fmt.Errorf("restart: %s", result.Error)
	}

	return nil
}
