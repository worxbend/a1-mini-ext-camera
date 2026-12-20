package mediamtx

import (
	"bytes"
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

const maxDrainBytes = 64 << 10

// Client talks to MediaMTX's internal-only v3 Control API (:9997) to toggle per-camera recording.
type Client struct {
	baseURL       string
	internalToken string
	httpClient    *http.Client
}

// NewClient constructs a MediaMTX internal Control API client.
func NewClient(baseURL, internalToken string) *Client {
	var transport http.RoundTripper
	if dt, ok := http.DefaultTransport.(*http.Transport); ok {
		transport = dt.Clone()
	}
	return &Client{
		baseURL:       strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		internalToken: internalToken,
		httpClient: &http.Client{
			Timeout:   8 * time.Second,
			Transport: transport,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return errors.New("mediamtx api redirects are not allowed")
			},
		},
	}
}

func validateStreamPath(streamPath string) error {
	if streamPath == "" {
		return errors.New("mediamtx stream path must not be empty")
	}
	if streamPath == "." || streamPath == ".." || strings.Contains(streamPath, "..") {
		return fmt.Errorf("invalid mediamtx stream path %q", streamPath)
	}
	for i := 0; i < len(streamPath); i++ {
		c := streamPath[i]
		isAlpha := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
		isDigit := c >= '0' && c <= '9'
		if !isAlpha && !isDigit && c != '_' && c != '.' && c != '-' {
			return fmt.Errorf("invalid character in mediamtx stream path %q", streamPath)
		}
	}
	return nil
}

// SetRecording enables or disables MediaMTX fMP4 segment recording for streamPath.
func (c *Client) SetRecording(ctx context.Context, streamPath string, enabled bool) error {
	if c.baseURL == "" {
		return errors.New("mediamtx api base URL is not configured")
	}
	if err := validateStreamPath(streamPath); err != nil {
		return err
	}
	body, err := json.Marshal(map[string]any{"record": enabled})
	if err != nil {
		return err
	}

	escaped := url.PathEscape(streamPath)
	patchURL := fmt.Sprintf("%s/v3/config/paths/patch/%s", c.baseURL, escaped)
	status, respBody, err := c.do(ctx, http.MethodPatch, patchURL, body)
	if err != nil {
		return err
	}
	if status == http.StatusNotFound {
		if !enabled {
			return nil
		}
		addURL := fmt.Sprintf("%s/v3/config/paths/add/%s", c.baseURL, escaped)
		status, respBody, err = c.do(ctx, http.MethodPost, addURL, body)
		if err != nil {
			return err
		}
		if status == http.StatusBadRequest || status == http.StatusConflict {
			origStatus, origBody := status, respBody
			retryStatus, retryBody, retryErr := c.do(ctx, http.MethodPatch, patchURL, body)
			if retryErr != nil {
				return retryErr
			}
			if retryStatus == http.StatusNotFound {
				status, respBody = origStatus, origBody
			} else {
				status, respBody = retryStatus, retryBody
			}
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
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainBytes))
		_ = resp.Body.Close()
	}()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return resp.StatusCode, respBody, nil
}
