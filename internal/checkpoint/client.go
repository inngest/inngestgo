package checkpoint

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/inngest/inngestgo/pkg/env"
	"github.com/inngest/inngestgo/pkg/version"
)

// headerKeyInstanceID matches inngestgo.HeaderKeyInstanceID.  this package
// cannot import the root package.
const headerKeyInstanceID = "x-inngest-instance-id"

// defaultTimeout bounds a checkpoint request when the HTTP client sets no
// timeout of its own.
const defaultTimeout = 30 * time.Second

type Client struct {
	primaryKey  string
	fallbackKey string
	apiBaseURL  string
	environment string
	// instanceID is the connect worker's instance ID, or the
	// INNGEST_CONNECT_INSTANCE_ID env var outside connect.  when it is empty,
	// requests do not send the x-inngest-instance-id header.
	instanceID  string
	httpClient  *http.Client
	useFallback *atomic.Bool
}

func NewClient(apiURL, primaryKey, fallbackKey string) *Client {
	return &Client{
		primaryKey:  primaryKey,
		fallbackKey: fallbackKey,
		apiBaseURL:  apiURL,
		instanceID:  env.ConnectInstanceID(),
		httpClient:  httpClientWithTimeout(nil),
		useFallback: &atomic.Bool{},
	}
}

// httpClientWithTimeout returns the client for checkpoint requests.  they use
// hc's transport and timeout.  when hc is nil or sets no timeout, a request
// times out after defaultTimeout, so a slow API cannot block a checkpoint
// forever.
func httpClientWithTimeout(hc *http.Client) *http.Client {
	if hc == nil {
		return &http.Client{Timeout: defaultTimeout}
	}
	if hc.Timeout > 0 {
		return hc
	}
	c := *hc
	c.Timeout = defaultTimeout
	return &c
}

func (c *Client) checkpointURL(runID string) string {
	return fmt.Sprintf("%s/v1/checkpoint/%s/async", c.apiBaseURL, runID)
}

func (c *Client) Checkpoint(ctx context.Context, req AsyncRequest) error {
	return c.do(ctx, req)
}

func (c *Client) do(ctx context.Context, req AsyncRequest) error {
	byt, err := json.Marshal(req)
	if err != nil {
		return err
	}

	hr, err := http.NewRequest(
		http.MethodPost,
		c.checkpointURL(req.RunID),
		bytes.NewBuffer(byt),
	)
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}

	hr.Header.Set("Content-Type", "application/json")
	hr.Header.Set("Authorization", fmt.Sprintf("Bearer %s", c.getCurrentSigningKey()))
	hr.Header.Set("X-Inngest-SDK", fmt.Sprintf("go:v%s", version.SDKVersion))
	if c.environment != "" {
		hr.Header.Set("X-Inngest-Env", c.environment)
	}
	if c.instanceID != "" {
		hr.Header.Set(headerKeyInstanceID, c.instanceID)
	}

	resp, err := c.httpClient.Do(hr)
	if err != nil {
		return fmt.Errorf("request failed: %w", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	byt, err = io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("error reading response: %w", err)
	}

	if resp.StatusCode >= 400 {
		// If we get a 401 and have a fallback key, try switching to it
		if resp.StatusCode == 401 && c.fallbackKey != "" && !c.useFallback.Load() {
			c.useFallback.Store(true)
			// Retry the request with the fallback key
			return c.do(ctx, req)
		}
		return fmt.Errorf("error checkpointing (%d): %s", resp.StatusCode, byt)
	}

	return nil
}

func (c *Client) getCurrentSigningKey() string {
	if c.useFallback.Load() {
		return c.fallbackKey
	}
	return c.primaryKey
}
