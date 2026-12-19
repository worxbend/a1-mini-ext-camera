package mediamtx

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Client talks to MediaMTX's internal-only v3 Control API (:9997) to toggle per-camera recording.
type Client struct {
	baseURL       string
	internalToken string
	httpClient    *http.Client
}

// NewClient constructs a MediaMTX internal Control API client.
func NewClient(baseURL, internalToken string) *Client {
	return &Client{
		baseURL:       strings.TrimRight(baseURL, "/"),
		internalToken: internalToken,
		httpClient:    &http.Client{Timeout: 8 * time.Second},
	}
}

// SetRecording enables or disables MediaMTX fMP4 segment recording for streamPath.
func (c *Client) SetRecording(ctx context.Context, streamPath string, enabled bool) error {
	if c.baseURL == "" {
		return nil
	}
	body, err := json.Marshal(map[string]any{"record": enabled})
	if err != nil {
		return err
	}

	escaped := url.PathEscape(streamPath)
	// Try patching an existing dynamic path config first; if 404, add it.
	patchURL := fmt.Sprintf("%s/v3/config/paths/patch/%s", c.baseURL, escaped)
	status, respBody, err := c.do(ctx, http.MethodPatch, patchURL, body)
	if err != nil {
		return err
	}
	if status == http.StatusNotFound {
		addURL := fmt.Sprintf("%s/v3/config/paths/add/%s", c.baseURL, escaped)
		status, respBody, err = c.do(ctx, http.MethodPost, addURL, body)
		if err != nil {
			return err
		}
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("mediamtx api status %d: %s", status, strings.TrimSpace(string(respBody)))
	}
	return nil
}

func (c *Client) do(ctx context.Context, method, endpoint string, body []byte) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.internalToken != "" {
		req.SetBasicAuth("internal", c.internalToken)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("call mediamtx api %s: %w", method, err)
	}
	defer func() { _ = resp.Body.Close() }()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return resp.StatusCode, respBody, nil
}
