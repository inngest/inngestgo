package checkpoint

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngestgo/internal/opcode"
	"github.com/inngest/inngestgo/pkg/version"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClient_Checkpoint_Success(t *testing.T) {
	var receivedAuthHeader string
	var receivedEnvHeader string
	var receivedSDKHeader string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedAuthHeader = r.Header.Get("Authorization")
		receivedEnvHeader = r.Header.Get("X-Inngest-Env")
		receivedSDKHeader = r.Header.Get("X-Inngest-SDK")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"success":true}`))
	}))
	defer server.Close()

	// Set INNGEST_DEV to use our test server
	t.Setenv("INNGEST_DEV", server.URL)

	client := NewClient(server.URL, "primary-key", "fallback-key")
	client.environment = "preview"
	client.httpClient = server.Client()

	req := AsyncRequest{
		RunID:        "run-123",
		FnID:         uuid.New(),
		QueueItemRef: "qi-456",
		Steps: []opcode.Step{
			{
				Op: enums.OpcodeStepRun,
				ID: "step-1",
			},
		},
	}

	err := client.Checkpoint(context.Background(), req)

	require.NoError(t, err)
	assert.Equal(t, "Bearer primary-key", receivedAuthHeader)
	assert.Equal(t, "preview", receivedEnvHeader)
	assert.Equal(t, "go:v"+version.SDKVersion, receivedSDKHeader)
	assert.False(t, client.useFallback.Load())
}

func TestClient_Checkpoint_FallbackOnAuth(t *testing.T) {
	var callCount atomic.Int32
	var receivedAuthHeaders []string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader := r.Header.Get("Authorization")
		receivedAuthHeaders = append(receivedAuthHeaders, authHeader)
		count := callCount.Add(1)

		if count == 1 {
			// First call with primary key - fail with 401
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
			return
		}

		// Second call with fallback key - succeed
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"success":true}`))
	}))
	defer server.Close()

	// Set INNGEST_DEV to use our test server
	t.Setenv("INNGEST_DEV", server.URL)

	client := NewClient(server.URL, "primary-key", "fallback-key")
	client.httpClient = server.Client()

	req := AsyncRequest{
		RunID:        "run-123",
		FnID:         uuid.New(),
		QueueItemRef: "qi-456",
		Steps: []opcode.Step{
			{
				Op: enums.OpcodeStepRun,
				ID: "step-1",
			},
		},
	}

	err := client.Checkpoint(context.Background(), req)

	require.NoError(t, err)
	assert.Equal(t, int32(2), callCount.Load(), "should have made exactly 2 calls")
	assert.Len(t, receivedAuthHeaders, 2, "should have received 2 auth headers")
	assert.Equal(t, "Bearer primary-key", receivedAuthHeaders[0])
	assert.Equal(t, "Bearer fallback-key", receivedAuthHeaders[1])
	assert.True(t, client.useFallback.Load(), "should have switched to fallback")
}

func TestClient_Checkpoint_BothKeysFail(t *testing.T) {
	var callCount atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callCount.Add(1)
		// Always fail with 401
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
	}))
	defer server.Close()

	// Set INNGEST_DEV to use our test server
	t.Setenv("INNGEST_DEV", server.URL)

	client := NewClient(server.URL, "primary-key", "fallback-key")
	client.httpClient = server.Client()

	req := AsyncRequest{
		RunID:        "run-123",
		FnID:         uuid.New(),
		QueueItemRef: "qi-456",
		Steps:        []opcode.Step{},
	}

	err := client.Checkpoint(context.Background(), req)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "401")
	assert.Equal(t, int32(2), callCount.Load(), "should have tried both keys")
	assert.True(t, client.useFallback.Load(), "should have switched to fallback")
}

func TestClient_Checkpoint_NoFallbackKey(t *testing.T) {
	var callCount atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callCount.Add(1)
		// Fail with 401
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
	}))
	defer server.Close()

	// Set INNGEST_DEV to use our test server
	t.Setenv("INNGEST_DEV", server.URL)

	// Create client with no fallback key
	client := NewClient(server.URL, "primary-key", "")
	client.httpClient = server.Client()

	req := AsyncRequest{
		RunID:        "run-123",
		FnID:         uuid.New(),
		QueueItemRef: "qi-456",
		Steps:        []opcode.Step{},
	}

	err := client.Checkpoint(context.Background(), req)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "401")
	assert.Equal(t, int32(1), callCount.Load(), "should have tried only once")
	assert.False(t, client.useFallback.Load(), "should not have switched to fallback")
}

func TestClient_Checkpoint_Non401Error(t *testing.T) {
	var callCount atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callCount.Add(1)
		// Fail with 500 (not 401)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"internal server error"}`))
	}))
	defer server.Close()

	// Set INNGEST_DEV to use our test server
	t.Setenv("INNGEST_DEV", server.URL)

	client := NewClient(server.URL, "primary-key", "fallback-key")
	client.httpClient = server.Client()

	req := AsyncRequest{
		RunID:        "run-123",
		FnID:         uuid.New(),
		QueueItemRef: "qi-456",
		Steps:        []opcode.Step{},
	}

	err := client.Checkpoint(context.Background(), req)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "500")
	assert.Equal(t, int32(1), callCount.Load(), "should not retry on non-401 errors")
	assert.False(t, client.useFallback.Load(), "should not have switched to fallback")
}

func TestClient_Checkpoint_FallbackAlreadyActive(t *testing.T) {
	var callCount atomic.Int32
	var receivedAuthHeaders []string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader := r.Header.Get("Authorization")
		receivedAuthHeaders = append(receivedAuthHeaders, authHeader)
		callCount.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"success":true}`))
	}))
	defer server.Close()

	// Set INNGEST_DEV to use our test server
	t.Setenv("INNGEST_DEV", server.URL)

	client := NewClient(server.URL, "primary-key", "fallback-key")
	client.httpClient = server.Client()

	// Manually activate fallback mode
	client.useFallback.Store(true)

	req := AsyncRequest{
		RunID:        "run-123",
		FnID:         uuid.New(),
		QueueItemRef: "qi-456",
		Steps:        []opcode.Step{},
	}

	err := client.Checkpoint(context.Background(), req)

	require.NoError(t, err)
	assert.Equal(t, int32(1), callCount.Load(), "should make only one call")
	assert.Len(t, receivedAuthHeaders, 1)
	assert.Equal(t, "Bearer fallback-key", receivedAuthHeaders[0], "should use fallback key from the start")
}

func TestClient_Checkpoint_ValidRequestBody(t *testing.T) {
	var receivedBody AsyncRequest

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		err := json.NewDecoder(r.Body).Decode(&receivedBody)
		require.NoError(t, err)

		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))

		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"success":true}`))
	}))
	defer server.Close()

	// Set INNGEST_DEV to use our test server
	t.Setenv("INNGEST_DEV", server.URL)

	client := NewClient(server.URL, "primary-key", "fallback-key")
	client.httpClient = server.Client()

	fnID := uuid.New()
	req := AsyncRequest{
		RunID:        "run-123",
		FnID:         fnID,
		QueueItemRef: "qi-456",
		Steps: []opcode.Step{
			{
				Op: enums.OpcodeStepRun,
				ID: "step-1",
			},
			{
				Op: enums.OpcodeStepRun,
				ID: "step-2",
			},
		},
	}

	err := client.Checkpoint(context.Background(), req)

	require.NoError(t, err)
	assert.Equal(t, "run-123", receivedBody.RunID)
	assert.Equal(t, fnID, receivedBody.FnID)
	assert.Equal(t, "qi-456", receivedBody.QueueItemRef)
	assert.Len(t, receivedBody.Steps, 2)
	assert.Equal(t, "step-1", receivedBody.Steps[0].ID)
	assert.Equal(t, "step-2", receivedBody.Steps[1].ID)
}

func TestClient_Checkpoint_InstanceIDHeader(t *testing.T) {
	tests := []struct {
		name       string
		env        string
		expected   string
		expectSent bool
	}{
		{
			name:       "sends header when env var is set",
			env:        "worker-1",
			expected:   "worker-1",
			expectSent: true,
		},
		{
			name: "omits header when env var is unset",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var received []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				received = r.Header.Values("x-inngest-instance-id")
				w.WriteHeader(http.StatusOK)
			}))
			defer server.Close()

			t.Setenv("INNGEST_CONNECT_INSTANCE_ID", tt.env)
			client := NewClient(server.URL, "primary-key", "")
			client.httpClient = server.Client()

			err := client.Checkpoint(context.Background(), AsyncRequest{
				RunID: "run-123",
				FnID:  uuid.New(),
			})
			require.NoError(t, err)

			if tt.expectSent {
				assert.Equal(t, []string{tt.expected}, received)
			} else {
				assert.Empty(t, received)
			}
		})
	}
}

// TestNewUsesHTTPClient checks that checkpoint requests use the given HTTP
// client, and keep the 30 second timeout when the client sets none.
func TestNewUsesHTTPClient(t *testing.T) {
	transport := &http.Transport{}
	tests := []struct {
		name          string
		client        *http.Client
		wantTimeout   time.Duration
		wantTransport http.RoundTripper
		wantSame      bool
	}{
		{
			name:        "nil client times out after 30s",
			wantTimeout: 30 * time.Second,
		},
		{
			name:        "default client times out after 30s",
			client:      http.DefaultClient,
			wantTimeout: 30 * time.Second,
		},
		{
			name:          "client timeout and transport apply",
			client:        &http.Client{Transport: transport, Timeout: 5 * time.Minute},
			wantTimeout:   5 * time.Minute,
			wantTransport: transport,
			wantSame:      true,
		},
		{
			name:          "client without timeout keeps transport and times out after 30s",
			client:        &http.Client{Transport: transport},
			wantTimeout:   30 * time.Second,
			wantTransport: transport,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			var before http.Client
			if tt.client != nil {
				before = *tt.client
			}

			cp := New(Opts{HTTPClient: tt.client}).(*checkpointer)
			got := cp.client.httpClient

			r.Equal(tt.wantTimeout, got.Timeout)
			r.Equal(tt.wantTransport, got.Transport)
			if tt.wantSame {
				r.Same(tt.client, got)
			}
			if tt.client != nil {
				// the caller's client must not change.
				r.Equal(before.Timeout, tt.client.Timeout)
			}
		})
	}
}
