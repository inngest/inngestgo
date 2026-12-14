package inngestgo

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gowebpki/jcs"
	"github.com/inngest/inngest/pkg/enums"
	ifn "github.com/inngest/inngestgo/internal/fn"
	"github.com/inngest/inngestgo/internal/logger"
	"github.com/inngest/inngestgo/internal/sdkrequest"
	"github.com/inngest/inngestgo/middleware"
	"github.com/inngest/inngestgo/pkg/checkpoint"
	"github.com/inngest/inngestgo/pkg/env"
	"github.com/inngest/inngestgo/step"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setEnvVars(t *testing.T) {
	t.Setenv("INNGEST_EVENT_KEY", "abc123")
	t.Setenv("INNGEST_SIGNING_KEY", string(testKey))
	t.Setenv("INNGEST_SIGNING_KEY_FALLBACK", string(testKeyFallback))
}

func TestHandlerSetOptionsAnnotatesServeMode(t *testing.T) {
	t.Setenv("LOG_HANDLER", "txt")

	var buf bytes.Buffer
	h := &handler{}

	h.SetOptions(handlerOpts{
		Logger: logger.New(&buf),
	})
	h.Logger.Info("test log")

	assert.Contains(t, buf.String(), "mode=serve")
}

func TestInvokeRequestIDsAccessibleInInput(t *testing.T) {
	r := require.New(t)
	dev := true
	requestID := "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	jobID := "job-123"

	c, err := NewClient(ClientOpts{
		AppID: "request-ids",
		Dev:   &dev,
	})
	r.NoError(err)

	var gotCtx InputCtx
	_, err = CreateFunction(
		c,
		FunctionOpts{ID: "fn"},
		EventTrigger("test/request.ids", nil),
		func(ctx context.Context, input Input[map[string]any]) (any, error) {
			gotCtx = input.InputCtx
			return map[string]bool{"ok": true}, nil
		},
	)
	r.NoError(err)

	body, err := json.Marshal(sdkrequest.Request{
		Event: []byte(`{"name":"test/request.ids","data":{}}`),
		Steps: map[string]json.RawMessage{},
		CallCtx: sdkrequest.CallCtx{
			FunctionID: uuid.New(),
			RunID:      "01ARZ3NDEKTSV4RRFFQ69G5FAV",
			RequestID:  "body-request-id",
			JobID:      "body-job-id",
		},
	})
	r.NoError(err)

	req := httptest.NewRequest(http.MethodPost, "/?fnId=fn", bytes.NewReader(body))
	req.Header.Set(HeaderKeyRequestID, requestID)
	req.Header.Set(HeaderKeyJobID, jobID)
	rr := httptest.NewRecorder()
	c.Serve().ServeHTTP(rr, req)

	r.Equal(http.StatusOK, rr.Code)
	r.Equal(requestID, gotCtx.RequestID)
	r.Equal(jobID, gotCtx.JobID)
}

func TestInvokeRejectsEmptySigningKeyInCloudMode(t *testing.T) {
	r := require.New(t)
	ctx := context.Background()

	c, err := NewClient(ClientOpts{
		AppID: "empty-signing-key",
		Dev:   Ptr(false),
	})
	r.NoError(err)

	entered := false
	_, err = CreateFunction(
		c,
		FunctionOpts{ID: "fn"},
		EventTrigger("test/empty.signing.key", nil),
		func(ctx context.Context, input Input[map[string]any]) (any, error) {
			entered = true
			return map[string]bool{"ok": true}, nil
		},
	)
	r.NoError(err)

	body, err := json.Marshal(sdkrequest.Request{
		Event: []byte(`{"name":"test/empty.signing.key","data":{}}`),
		Steps: map[string]json.RawMessage{},
		CallCtx: sdkrequest.CallCtx{
			FunctionID: uuid.New(),
			RunID:      "01ARZ3NDEKTSV4RRFFQ69G5FAV",
		},
	})
	r.NoError(err)

	sig, err := Sign(ctx, time.Now(), nil, body)
	r.NoError(err)

	req := httptest.NewRequest(http.MethodPost, "/?fnId=fn", bytes.NewReader(body))
	req.Header.Set(HeaderKeySignature, sig)
	rr := httptest.NewRecorder()

	c.Serve().ServeHTTP(rr, req)

	r.Equal(http.StatusUnauthorized, rr.Code)
	resp := rr.Result()
	defer func() {
		_ = resp.Body.Close()
	}()
	assertOnlySDKHandledInngestHeader(t, resp)

	// Sleep long enough to allow the SDK to enter the Inngest function (it
	// won't).
	time.Sleep(10 * time.Millisecond)
	r.False(entered)
}

func TestServeHydratesUseAPIRequest(t *testing.T) {
	r := require.New(t)
	event := EventA{
		Name: "test/use-api",
		Data: EventAData{Foo: "first"},
	}
	secondEvent := EventA{
		Name: "test/use-api",
		Data: EventAData{Foo: "second"},
	}

	expectedAuth, err := hashSigningKeyForAuth(testKey)
	r.NoError(err)

	var (
		actionMu   sync.RWMutex
		actionID   string
		actionData json.RawMessage
		apiCalls   atomic.Int32
	)
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		assert.Equal(t, "Bearer "+expectedAuth, req.Header.Get(HeaderKeyAuthorization))
		apiCalls.Add(1)

		switch req.URL.Path {
		case "/v0/runs/run-id/batch":
			r.NoError(json.NewEncoder(w).Encode([]EventA{event, secondEvent}))
		case "/v0/runs/run-id/actions":
			actionMu.RLock()
			defer actionMu.RUnlock()
			r.NotEmpty(actionID)
			r.NoError(json.NewEncoder(w).Encode(map[string]json.RawMessage{actionID: actionData}))
		default:
			http.NotFound(w, req)
		}
	}))
	defer apiServer.Close()

	dev := false
	c, err := NewClient(ClientOpts{
		AppID:              "use-api",
		APIBaseURL:         &apiServer.URL,
		HTTPClient:         apiServer.Client(),
		SigningKey:         Ptr(testKey),
		SigningKeyFallback: Ptr(testKeyFallback),
		Dev:                &dev,
	})
	r.NoError(err)

	var functionCalls, stepCalls atomic.Int32
	// the second request loads the first step record through the API, so this function yields that record.
	fn, err := CreateFunction(
		c,
		FunctionOpts{ID: "fn", Checkpoint: &checkpoint.Config{Disable: true}},
		EventTrigger(event.Name, nil),
		func(ctx context.Context, input Input[EventAData]) (any, error) {
			call := functionCalls.Add(1)
			if call == 2 {
				r.Len(input.Events, 2)
				r.Equal("second", input.Events[1].Data.Foo)
			}

			return step.Run(ctx, "memoized", func(ctx context.Context) (map[string]bool, error) {
				stepCalls.Add(1)
				return map[string]bool{"ok": true}, nil
			})
		},
	)
	r.NoError(err)

	sdkServer := httptest.NewServer(c.Serve())
	defer sdkServer.Close()
	invokeURL := sdkServer.URL + "?fnId=" + url.QueryEscape(fn.FullyQualifiedID())

	firstResp := handlerPost(t, invokeURL, createRequest(t, event))
	defer func() { _ = firstResp.Body.Close() }()
	r.Equal(http.StatusPartialContent, firstResp.StatusCode)
	var ops []sdkrequest.GeneratorOpcode
	r.NoError(json.NewDecoder(firstResp.Body).Decode(&ops))
	r.Len(ops, 1)

	actionMu.Lock()
	actionID = ops[0].ID
	actionData = ops[0].Data
	actionMu.Unlock()

	request := createRequest(t, event)
	request.CallCtx.UseAPI = true
	secondResp := handlerPost(t, invokeURL, request)
	defer func() { _ = secondResp.Body.Close() }()
	r.Equal(http.StatusOK, secondResp.StatusCode)

	var result map[string]bool
	r.NoError(json.NewDecoder(secondResp.Body).Decode(&result))
	r.Equal(map[string]bool{"ok": true}, result)
	r.EqualValues(2, functionCalls.Load())
	r.EqualValues(1, stepCalls.Load())
	r.EqualValues(2, apiCalls.Load())
}

func TestUnsupportedMethodResponse(t *testing.T) {
	setEnvVars(t)

	r := require.New(t)
	c, err := NewClient(ClientOpts{
		AppID: "unsupported-method",
		Dev:   BoolPtr(false),
	})
	r.NoError(err)

	server := httptest.NewServer(c.Serve())
	defer server.Close()

	req, err := http.NewRequest(http.MethodPatch, server.URL, nil)
	r.NoError(err)
	resp, err := http.DefaultClient.Do(req)
	r.NoError(err)
	r.Equal(http.StatusMethodNotAllowed, resp.StatusCode)
	assertOnlySDKHandledInngestHeader(t, resp)

	body, err := io.ReadAll(resp.Body)
	r.NoError(err)
	r.Empty(body)
}

type EventA = GenericEvent[EventAData]

type EventAData struct {
	Foo string `json:"foo"`
	Bar string `json:"bar"`
}

type (
	EventB = GenericEvent[map[string]any]
	EventC = GenericEvent[map[string]any]
)

func TestRegister(t *testing.T) {
	r := require.New(t)
	setEnvVars(t)
	c, err := NewClient(ClientOpts{AppID: "inspection"})
	r.NoError(err)

	_, err = CreateFunction(
		c,
		FunctionOpts{
			ID: "my-func-name",
		},
		EventTrigger("test/event.a", nil),
		func(ctx context.Context, input Input[map[string]any]) (any, error) {
			return nil, nil
		},
	)
	r.NoError(err)

	_, err = CreateFunction(
		c,
		FunctionOpts{ID: "another-func"},
		EventTrigger("test/event.b", nil),
		func(ctx context.Context, input Input[map[string]any]) (any, error) {
			return nil, nil
		},
	)
	r.NoError(err)

	_, err = CreateFunction(
		c,
		FunctionOpts{ID: "batch-func", BatchEvents: &ifn.EventBatchConfig{MaxSize: 20, Timeout: 10 * time.Second}},
		EventTrigger("test/batch.a", nil),
		func(ctx context.Context, input Input[map[string]any]) (any, error) {
			return nil, nil
		},
	)
	r.NoError(err)

	_, err = CreateFunction(
		c,
		FunctionOpts{ID: "conditional-batch-func", BatchEvents: &ifn.EventBatchConfig{MaxSize: 20, Timeout: 10 * time.Second, If: toPtr("has(event.data.somefield)")}},
		EventTrigger("test/batch.a", nil),
		func(ctx context.Context, input Input[map[string]any]) (any, error) {
			return nil, nil
		},
	)
	r.NoError(err)
}

// TestInvoke asserts that invoking a function with both the correct and incorrect type
// works as expected.
func TestInvoke(t *testing.T) {
	mw := middleware.New()

	t.Run("With a struct value event type", func(t *testing.T) {
		ctx := context.Background()
		r := require.New(t)
		c, err := NewClient(ClientOpts{AppID: "inspection"})
		r.NoError(err)

		input := EventA{
			Name: "test/event.a",
			Data: EventAData{
				Foo: "potato",
				Bar: "squished",
			},
		}
		resp := map[string]any{
			"test": true,
		}
		a, err := CreateFunction(
			c,
			FunctionOpts{ID: "my-func-name"},
			EventTrigger("test/event.a", nil),
			func(ctx context.Context, event Input[EventAData]) (any, error) {
				require.EqualValues(t, input, event.Event)
				return resp, nil
			},
		)
		r.NoError(err)

		t.Run("it invokes the function with correct types", func(t *testing.T) {
			actual, op, err := invoke(ctx, c, defaultAPIOrigin, mw, a, testKey, testKeyFallback, createRequest(t, input), nil)
			require.NoError(t, err)
			require.Nil(t, op)
			require.Equal(t, resp, actual)
		})
	})

	t.Run("With a struct value event type batch", func(t *testing.T) {
		ctx := context.Background()
		r := require.New(t)
		c, err := NewClient(ClientOpts{AppID: "inspection"})
		r.NoError(err)
		input := EventA{
			Name: "test/event.a",
			Data: EventAData{
				Foo: "potato",
				Bar: "squished",
			},
		}
		resp := map[string]any{
			"test": true,
		}
		a, err := CreateFunction(
			c,
			FunctionOpts{ID: "my-func-name", BatchEvents: &ifn.EventBatchConfig{MaxSize: 5, Timeout: 10 * time.Second}},
			EventTrigger("test/event.a", nil),
			func(ctx context.Context, event Input[EventAData]) (any, error) {
				require.EqualValues(t, event.Event, input)
				require.EqualValues(t, len(event.Events), 5)
				return resp, nil
			},
		)
		r.NoError(err)

		t.Run("it invokes the function with correct types", func(t *testing.T) {
			actual, op, err := invoke(ctx, c, defaultAPIOrigin, mw, a, testKey, testKeyFallback, createBatchRequest(t, input, 5), nil)
			require.NoError(t, err)
			require.Nil(t, op)
			require.Equal(t, resp, actual)
		})
	})

	t.Run("With a struct ptr event type", func(t *testing.T) {
		r := require.New(t)
		c, err := NewClient(ClientOpts{AppID: "inspection"})
		r.NoError(err)
		input := EventA{
			Name: "test/event.a",
			Data: EventAData{
				Foo: "potato",
				Bar: "squished",
			},
		}
		resp := map[string]any{
			"test": true,
		}
		a, err := CreateFunction(
			c,
			FunctionOpts{ID: "my-func-name"},
			EventTrigger("test/event.a", nil),
			func(ctx context.Context, event Input[EventAData]) (any, error) {
				require.NotNil(t, event.Event)
				require.EqualValues(t, event.Event, input)
				return resp, nil
			},
		)
		r.NoError(err)

		ctx := context.Background()

		t.Run("it invokes the function with correct types", func(t *testing.T) {
			actual, op, err := invoke(ctx, c, defaultAPIOrigin, mw, a, testKey, testKeyFallback, createRequest(t, input), nil)
			require.NoError(t, err)
			require.Nil(t, op)
			require.Equal(t, resp, actual)
		})
	})

	t.Run("With Input[any] as a function type", func(t *testing.T) {
		r := require.New(t)
		c, err := NewClient(ClientOpts{AppID: "inspection"})
		r.NoError(err)
		resp := map[string]any{"test": true}
		input := EventA{
			Name: "test/event.a",
			Data: EventAData{
				Foo: "potato",
				Bar: "squished",
			},
		}
		a, err := CreateFunction(
			c,
			FunctionOpts{ID: "my-func-name"},
			EventTrigger("test/event.a", nil),
			func(ctx context.Context, event Input[map[string]any]) (any, error) {
				require.NotNil(t, event.Event)
				require.EqualValues(t, input.Name, event.Event.Name)
				require.EqualValues(t, input.Data.Foo, event.Event.Data["foo"])
				require.EqualValues(t, input.Data.Bar, event.Event.Data["bar"])
				return resp, nil
			},
		)
		r.NoError(err)

		ctx := context.Background()
		t.Run("it invokes the function with correct types", func(t *testing.T) {
			actual, op, err := invoke(ctx, c, defaultAPIOrigin, mw, a, testKey, testKeyFallback, createRequest(t, input), nil)
			require.NoError(t, err)
			require.Nil(t, op)
			require.Equal(t, resp, actual)
		})
	})

	t.Run("With Input[map[string]any] as a function type", func(t *testing.T) {
		r := require.New(t)
		c, err := NewClient(ClientOpts{AppID: "inspection"})
		r.NoError(err)
		resp := map[string]any{"test": true}
		input := EventA{
			Name: "test/event.a",
			Data: struct {
				Foo string `json:"foo"`
				Bar string `json:"bar"`
			}{
				Foo: "potato",
				Bar: "squished",
			},
		}
		a, err := CreateFunction(
			c,
			FunctionOpts{ID: "my-func-name"},
			EventTrigger("test/event.a", nil),
			func(ctx context.Context, event Input[map[string]any]) (any, error) {
				require.NotNil(t, event.Event)
				require.EqualValues(t, input.Name, event.Event.Name)
				require.EqualValues(t, input.Data.Foo, event.Event.Data["foo"])
				require.EqualValues(t, input.Data.Bar, event.Event.Data["bar"])
				return resp, nil
			},
		)
		r.NoError(err)

		ctx := context.Background()
		t.Run("it invokes the function with correct types", func(t *testing.T) {
			actual, op, err := invoke(ctx, c, defaultAPIOrigin, mw, a, testKey, testKeyFallback, createRequest(t, input), nil)
			require.NoError(t, err)
			require.Nil(t, op)
			require.Equal(t, resp, actual)
		})
	})

	// This is silly and no one should ever do this.  The tests are here
	// so that we ensure the code panics on creation.
	t.Run("With an int as the event data type", func(t *testing.T) {
		// Creating a function with an interface is impossible.  This can
		// never go into production, and you should always be testing this
		// before deploying to Inngest.

		r := require.New(t)
		c, err := NewClient(ClientOpts{AppID: "inspection"})
		r.NoError(err)
		_, err = CreateFunction(
			c,
			FunctionOpts{ID: "my-func-name"},
			EventTrigger("test/event.a", nil),
			func(ctx context.Context, event Input[int]) (any, error) {
				return nil, nil
			},
		)
		r.Error(err)
		r.Equal("event data must be a map or struct", err.Error())
	})

	t.Run("captures panic stack", func(t *testing.T) {
		ctx := context.Background()
		r := require.New(t)
		c, err := NewClient(ClientOpts{AppID: "inspection"})
		r.NoError(err)

		a, err := CreateFunction(
			c,
			FunctionOpts{ID: "my-fn"},
			EventTrigger("my-event", nil),
			func(ctx context.Context, event Input[map[string]any]) (any, error) {
				panic("oh no!")
			},
		)
		r.NoError(err)

		actual, op, err := invoke(
			ctx, c, defaultAPIOrigin, mw, a, testKey, testKeyFallback,
			createRequest(t, EventA{Name: "my-event"}),
			nil,
		)
		r.Nil(actual)
		r.Nil(op)

		// Contains the panic message
		r.Contains(err.Error(), "oh no!")
		r.Contains(err.Error(), "stack:")

		// Hacky checks to ensure the stack trace is present
		r.Contains(err.Error(), "handler.go")
		r.Contains(err.Error(), "handler_test.go")
	})
}

func TestCheckpointUsesHandlerAPIBaseURL(t *testing.T) {
	for _, tc := range []struct {
		name       string
		clientURL  bool
		apiBaseEnv bool
	}{
		{name: "client option", clientURL: true},
		{name: "api base environment", apiBaseEnv: true},
		{name: "base environment"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			paths := make(chan string, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				paths <- r.URL.Path
				w.WriteHeader(http.StatusOK)
			}))
			defer server.Close()

			t.Setenv("INNGEST_DEV", "")
			t.Setenv("INNGEST_API_BASE_URL", "")
			t.Setenv("INNGEST_BASE_URL", "")
			opts := ClientOpts{AppID: "checkpoint-url"}
			switch {
			case tc.clientURL:
				opts.APIBaseURL = &server.URL
			case tc.apiBaseEnv:
				t.Setenv("INNGEST_API_BASE_URL", server.URL)
			default:
				t.Setenv("INNGEST_BASE_URL", server.URL)
			}

			client, err := NewClient(opts)
			require.NoError(t, err)
			fn, err := CreateFunction(
				client,
				FunctionOpts{ID: "checkpoint"},
				EventTrigger("checkpoint/event", nil),
				func(ctx context.Context, input Input[any]) (any, error) {
					return step.Run(ctx, "step", func(ctx context.Context) (string, error) {
						return "ok", nil
					})
				},
			)
			require.NoError(t, err)

			result, ops, err := client.(*apiClient).h.InvokeFunction(
				context.Background(), fn.FullyQualifiedID(), nil,
				*createRequest(t, Event{Name: "checkpoint/event"}),
			)
			require.NoError(t, err)
			require.Empty(t, ops)
			require.Equal(t, "ok", result)
			select {
			case path := <-paths:
				require.Equal(t, "/v1/checkpoint/run-id/async", path)
			default:
				t.Fatal("checkpoint request was not sent")
			}
		})
	}
}

func TestCheckpointInstanceIDHeader(t *testing.T) {
	tests := []struct {
		name       string
		instanceID string
		env        string
		expected   []string
	}{
		{
			name:       "connect instance ID wins over env var",
			instanceID: "from-connect",
			env:        "from-env",
			expected:   []string{"from-connect"},
		},
		{
			name:     "env var outside connect",
			env:      "from-env",
			expected: []string{"from-env"},
		},
		{
			name: "no header when both are unset",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			headers := make(chan []string, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				headers <- r.Header.Values(HeaderKeyInstanceID)
				w.WriteHeader(http.StatusOK)
			}))
			defer server.Close()

			t.Setenv("INNGEST_DEV", "")
			t.Setenv("INNGEST_CONNECT_INSTANCE_ID", tt.env)
			client, err := NewClient(ClientOpts{
				AppID:      "checkpoint-instance-id",
				APIBaseURL: &server.URL,
			})
			require.NoError(t, err)
			fn, err := CreateFunction(
				client,
				FunctionOpts{ID: "checkpoint"},
				EventTrigger("checkpoint/event", nil),
				func(ctx context.Context, input Input[any]) (any, error) {
					return step.Run(ctx, "step", func(ctx context.Context) (string, error) {
						return "ok", nil
					})
				},
			)
			require.NoError(t, err)

			request := createRequest(t, Event{Name: "checkpoint/event"})
			request.CallCtx.InstanceID = tt.instanceID
			_, _, err = client.(*apiClient).h.InvokeFunction(
				context.Background(), fn.FullyQualifiedID(), nil, *request,
			)
			require.NoError(t, err)
			select {
			case got := <-headers:
				require.Equal(t, tt.expected, got)
			default:
				t.Fatal("checkpoint request was not sent")
			}
		})
	}
}

func TestHandlerAPIBaseURLUsesClientDev(t *testing.T) {
	t.Setenv("INNGEST_DEV", "")
	client, err := NewClient(ClientOpts{AppID: "dev-url", Dev: BoolPtr(true)})
	require.NoError(t, err)
	require.Equal(t, env.DevServerOrigin, client.(*apiClient).h.GetAPIBaseURL())
}

func TestInvokeCheckpointFailureReturnsPendingStep(t *testing.T) {
	checkpointCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		checkpointCalls++
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	c, err := NewClient(ClientOpts{AppID: "checkpoint-failure", APIBaseURL: &server.URL})
	require.NoError(t, err)

	secondStepRan := false
	f, err := CreateFunction(
		c,
		FunctionOpts{ID: "checkpoint-failure"},
		EventTrigger("test/checkpoint.failure", nil),
		func(ctx context.Context, input Input[map[string]any]) (any, error) {
			_, err := step.Run(ctx, "first", func(context.Context) (string, error) {
				return "saved result", nil
			})
			if err != nil {
				return nil, err
			}
			secondStepRan = true
			_, err = step.Run(ctx, "second", func(context.Context) (string, error) {
				return "second result", nil
			})
			return nil, err
		},
	)
	require.NoError(t, err)

	result, ops, err := invoke(
		context.Background(), c, server.URL, middleware.New(), f, testKey, testKeyFallback,
		createRequest(t, map[string]any{"name": "test/checkpoint.failure", "data": map[string]any{}}), nil,
	)
	require.NoError(t, err)
	require.Nil(t, result)
	require.False(t, secondStepRan)
	require.Equal(t, 1, checkpointCalls)
	require.Len(t, ops, 1)
	require.Equal(t, enums.OpcodeStepRun, ops[0].Op)
	require.JSONEq(t, `"saved result"`, string(ops[0].Data))
}

type checkpointObjectState struct {
	marshal func() ([]byte, error)
}

func (s *checkpointObjectState) MarshalJSON() ([]byte, error) {
	if s.marshal != nil {
		return s.marshal()
	}
	return []byte(`{}`), nil
}

func TestInvokeObjectCheckpointFailureDuringMarshalReturnsPendingStep(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	checkpointStarted := make(chan struct{})
	finishCheckpoint := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(checkpointStarted)
		select {
		case <-finishCheckpoint:
		case <-ctx.Done():
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)

	c, err := NewClient(ClientOpts{AppID: "object-checkpoint-failure", APIBaseURL: &server.URL})
	require.NoError(t, err)
	f, err := CreateObject(
		c,
		ObjectOpts[checkpointObjectState]{
			FunctionOpts: FunctionOpts{
				ID:         "object-checkpoint-failure",
				Checkpoint: &checkpoint.Config{BatchSteps: 2, BatchInterval: time.Millisecond},
			},
			Key: "event.data.key",
		},
		EventTrigger("test/checkpoint.failure", nil),
		func(ctx context.Context, _ ObjectInput[map[string]any], state *checkpointObjectState) error {
			_, err := step.Run(ctx, "first", func(context.Context) (string, error) {
				return "saved result", nil
			})
			if err != nil {
				return err
			}
			mgr, _ := sdkrequest.Manager(ctx)
			state.marshal = func() ([]byte, error) {
				select {
				case <-checkpointStarted:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				close(finishCheckpoint)
				// wait for the checkpoint callback so the failure occurs before marshaling ends.
				mgr.CloseCheckpointer()
				return []byte(`{}`), nil
			}
			return nil
		},
	)
	require.NoError(t, err)

	request := createRequest(t, Event{Name: "test/checkpoint.failure"})
	request.Object = &sdkrequest.ObjectRequest{Key: "test", Input: sdkrequest.ObjectInput{Kind: "event"}}
	result, ops, err := invoke(ctx, c, server.URL, middleware.New(), f, testKey, testKeyFallback, request, nil)
	require.NoError(t, err)
	require.Nil(t, result)
	require.Len(t, ops, 1)
	require.Equal(t, enums.OpcodeStepRun, ops[0].Op)
	require.JSONEq(t, `"saved result"`, string(ops[0].Data))
}

func TestServe(t *testing.T) {
	setEnvVars(t)
	r := require.New(t)
	c, err := NewClient(ClientOpts{AppID: "my-app"})
	r.NoError(err)

	event := EventA{
		Name: "test/event.a",
		Data: EventAData{
			Foo: "potato",
			Bar: "squished",
		},
	}

	result := map[string]any{"result": true}

	var called int32
	a, err := CreateFunction(
		c,
		FunctionOpts{ID: "my-servable-function"},
		EventTrigger("test/event.a", nil),
		func(ctx context.Context, input Input[EventAData]) (any, error) {
			atomic.AddInt32(&called, 1)
			require.EqualValues(t, event, input.Event)
			return result, nil
		},
	)
	r.NoError(err)
	server := httptest.NewServer(c.Serve())
	byt, err := json.Marshal(map[string]any{
		"event": event,
		"ctx": map[string]any{
			"fn_id":  "fn-id",
			"run_id": "run-id",
		},
	})
	require.NoError(t, err)

	t.Run("It calls the correct function with the correct data", func(t *testing.T) {
		queryParams := url.Values{}

		queryParams.Add("fnId", a.FullyQualifiedID())

		url := fmt.Sprintf("%s?%s", server.URL, queryParams.Encode())
		resp := handlerPost(t, url, createRequest(t, event))

		defer func() {
			_ = resp.Body.Close()
		}()
		require.Equal(t, int32(1), atomic.LoadInt32(&called), "http function was not called")

		// Assert that the output is correct.
		byt, _ = io.ReadAll(resp.Body)
		actual := map[string]any{}
		err := json.Unmarshal(byt, &actual)
		require.NoError(t, err)
		require.Equal(t, result, actual)
	})

	t.Run("It doesn't call the function with an incorrect function ID", func(t *testing.T) {
		queryParams := url.Values{}
		queryParams.Add("fnId", "lol")

		url := fmt.Sprintf("%s?%s", server.URL, queryParams.Encode())
		resp := handlerPost(t, url, createRequest(t, event))

		require.NoError(t, err)
		defer func() {
			_ = resp.Body.Close()
		}()
		require.Equal(t, 410, resp.StatusCode)
	})

	t.Run("It marks event payload parsing errors as no retry", func(t *testing.T) {
		type TimeData struct {
			Date time.Time `json:"date"`
		}

		c, err := NewClient(ClientOpts{AppID: "parse-errors"})
		r.NoError(err)

		var called int32
		fn, err := CreateFunction(
			c,
			FunctionOpts{ID: "time-func"},
			EventTrigger("test/time", nil),
			func(ctx context.Context, input Input[TimeData]) (any, error) {
				atomic.AddInt32(&called, 1)
				return nil, nil
			},
		)
		r.NoError(err)

		server := httptest.NewServer(c.Serve())
		defer server.Close()

		queryParams := url.Values{}
		queryParams.Add("fnId", fn.FullyQualifiedID())

		event := GenericEvent[map[string]any]{
			Name: "test/time",
			Data: map[string]any{
				"date": "2024-07-01",
			},
		}
		resp := handlerPost(t, fmt.Sprintf("%s?%s", server.URL, queryParams.Encode()), createRequest(t, event))
		defer func() {
			_ = resp.Body.Close()
		}()

		r.Equal(http.StatusInternalServerError, resp.StatusCode)
		r.Equal("true", resp.Header.Get(HeaderKeyNoRetry))
		r.Equal(int32(0), atomic.LoadInt32(&called))

		body, err := io.ReadAll(resp.Body)
		r.NoError(err)
		r.Contains(string(body), "error unmarshalling event for function")
	})
}

func TestSteps(t *testing.T) {
	setEnvVars(t)
	r := require.New(t)
	c, err := NewClient(ClientOpts{AppID: "my-app"})
	r.NoError(err)

	event := EventA{
		Name: "test/event.a",
		Data: struct {
			Foo string `json:"foo"`
			Bar string `json:"bar"`
		}{
			Foo: "potato",
			Bar: "squished",
		},
	}

	var fnCt, aCt, bCt int32

	a, err := CreateFunction(
		c,
		FunctionOpts{ID: "step-function"},
		EventTrigger("test/event.a", nil),
		func(ctx context.Context, input Input[EventAData]) (any, error) {
			atomic.AddInt32(&fnCt, 1)
			stepA, _ := step.Run(ctx, "First step", func(ctx context.Context) (map[string]any, error) {
				atomic.AddInt32(&aCt, 1)
				return map[string]any{
					"test": true,
					"foo":  input.Event.Data.Foo,
				}, nil
			})
			stepB, _ := step.Run(ctx, "Second step", func(ctx context.Context) (map[string]any, error) {
				atomic.AddInt32(&bCt, 1)
				return map[string]any{
					"b": "lol",
					"a": stepA,
				}, nil
			})
			return stepB, nil
		},
	)
	r.NoError(err)

	server := httptest.NewServer(c.Serve())

	queryParams := url.Values{}
	queryParams.Add("fnId", a.FullyQualifiedID())
	url := fmt.Sprintf("%s?%s", server.URL, queryParams.Encode())

	t.Run("It invokes the first step and returns an opcode", func(t *testing.T) {
		resp := handlerPost(t, url, createRequest(t, event))
		defer func() {
			_ = resp.Body.Close()
		}()

		// This should return an opcode indicating that the first step ran as expected.
		byt, _ := io.ReadAll(resp.Body)

		var (
			opcode sdkrequest.GeneratorOpcode
			stepA  map[string]any
		)

		t.Run("The first step.Run opcodes are correct", func(t *testing.T) {
			opcodes := []sdkrequest.GeneratorOpcode{}
			err := json.Unmarshal(byt, &opcodes)
			require.NoError(t, err, string(byt))

			require.Len(t, opcodes, 1)
			opcode = opcodes[0]

			require.Equal(t, enums.OpcodeStepRun, opcode.Op, "tools.Run didn't return the correct opcode")
			require.Equal(t, "First step", opcode.Name, "tools.Run didn't return the correct opcode")

			require.EqualValues(t, 1, fnCt)
			require.EqualValues(t, 1, aCt)
			require.EqualValues(t, 0, bCt)

			// Assert the opcode data is as expected
			stepA = map[string]any{}
			err = json.Unmarshal(opcode.Data, &stepA)
			require.NoError(t, err)
			require.EqualValues(t, map[string]any{
				"test": true, "foo": "potato",
			}, stepA)
		})

		t.Run("It invokes the second step if the first step's data is passed in", func(t *testing.T) {
			req := createRequest(t, event)
			req.Steps = map[string]json.RawMessage{
				opcode.ID: opcode.Data,
			}
			resp := handlerPost(t, url, req)
			defer func() {
				_ = resp.Body.Close()
			}()

			// The response should be a new opcode.
			opcodes := []sdkrequest.GeneratorOpcode{}
			err := json.NewDecoder(resp.Body).Decode(&opcodes)
			require.NoError(t, err)

			require.Len(t, opcodes, 1)
			opcode = opcodes[0]

			require.Equal(t, enums.OpcodeStepRun, opcode.Op, "tools.Run didn't return the correct opcode")
			require.Equal(t, "Second step", opcode.Name, "tools.Run didn't return the correct opcode")

			require.EqualValues(t, 2, fnCt)
			require.EqualValues(t, 1, aCt)
			require.EqualValues(t, 1, bCt)

			// Assert the opcode data is as expected
			stepB := map[string]any{}
			err = json.Unmarshal(opcode.Data, &stepB)
			require.NoError(t, err)
			require.EqualValues(t, map[string]any{
				// data is wrapped in an object to conform to the spec.
				"b": "lol",
				"a": stepA,
			}, stepB)
		})
	})
}

func TestStreamingRetryMetadata(t *testing.T) {
	type streamEnvelope struct {
		StatusCode int               `json:"status"`
		Body       json.RawMessage   `json:"body"`
		RetryAt    *time.Time        `json:"retryAt"`
		NoRetry    bool              `json:"noRetry"`
		Headers    map[string]string `json:"headers"`
	}

	retryAt := time.Date(2026, 12, 8, 20, 30, 0, 0, time.UTC)

	invokeHandler := func(
		t *testing.T,
		useStreaming bool,
		fnOpts FunctionOpts,
		fnHandler func(ctx context.Context, input Input[map[string]any]) (any, error),
		mutateReq func(req *sdkrequest.Request),
	) *httptest.ResponseRecorder {
		t.Helper()
		r := require.New(t)

		c, err := NewClient(ClientOpts{
			AppID:        "streaming-retry",
			Dev:          Ptr(true),
			UseStreaming: useStreaming,
		})
		r.NoError(err)

		fn, err := CreateFunction(
			c,
			fnOpts,
			EventTrigger("test/streaming.retry", nil),
			fnHandler,
		)
		r.NoError(err)

		sdkReq := createRequest(t, Event{Name: "test/streaming.retry"})
		if mutateReq != nil {
			mutateReq(sdkReq)
		}
		body, err := json.Marshal(sdkReq)
		r.NoError(err)

		req := httptest.NewRequest(
			http.MethodPost,
			"/?fnId="+url.QueryEscape(fn.FullyQualifiedID()),
			bytes.NewReader(body),
		)
		rr := httptest.NewRecorder()
		c.Serve().ServeHTTP(rr, req)
		return rr
	}

	t.Run("step RetryAtError with UseStreaming", func(t *testing.T) {
		r := require.New(t)
		rr := invokeHandler(t, true, FunctionOpts{ID: "step-retry-at"}, func(ctx context.Context, input Input[map[string]any]) (any, error) {
			return step.Run(ctx, "failing-step", func(ctx context.Context) (string, error) {
				return "", RetryAtError(fmt.Errorf("rate limited"), retryAt)
			})
		}, nil)

		r.Equal(http.StatusCreated, rr.Code)
		var env streamEnvelope
		r.NoError(json.Unmarshal(rr.Body.Bytes(), &env))
		r.Equal(http.StatusPartialContent, env.StatusCode)
		r.False(env.NoRetry)
		r.NotNil(env.RetryAt)
		r.True(retryAt.Equal(*env.RetryAt))
		r.Equal(map[string]string{
			HeaderKeyRetryAfter: retryAt.Format(time.RFC3339),
		}, env.Headers)

		var ops []sdkrequest.GeneratorOpcode
		r.NoError(json.Unmarshal(env.Body, &ops))
		r.Len(ops, 1)
		r.Equal(enums.OpcodeStepError, ops[0].Op)
	})

	t.Run("step RetryAtError without UseStreaming", func(t *testing.T) {
		r := require.New(t)
		rr := invokeHandler(t, false, FunctionOpts{ID: "step-retry-at-plain"}, func(ctx context.Context, input Input[map[string]any]) (any, error) {
			return step.Run(ctx, "failing-step", func(ctx context.Context) (string, error) {
				return "", RetryAtError(fmt.Errorf("rate limited"), retryAt)
			})
		}, nil)

		r.Equal(http.StatusPartialContent, rr.Code)
		r.Equal(retryAt.Format(time.RFC3339), rr.Header().Get(HeaderKeyRetryAfter))
		r.Empty(rr.Header().Get(HeaderKeyNoRetry))

		var ops []sdkrequest.GeneratorOpcode
		r.NoError(json.Unmarshal(rr.Body.Bytes(), &ops))
		r.Len(ops, 1)
		r.Equal(enums.OpcodeStepError, ops[0].Op)
	})

	t.Run("step NoRetryError with UseStreaming", func(t *testing.T) {
		r := require.New(t)
		rr := invokeHandler(t, true, FunctionOpts{ID: "step-no-retry"}, func(ctx context.Context, input Input[map[string]any]) (any, error) {
			return step.Run(ctx, "no-retry-step", func(ctx context.Context) (string, error) {
				return "", NoRetryError(fmt.Errorf("fatal"))
			})
		}, nil)

		r.Equal(http.StatusCreated, rr.Code)
		var env streamEnvelope
		r.NoError(json.Unmarshal(rr.Body.Bytes(), &env))
		r.Equal(http.StatusPartialContent, env.StatusCode)
		r.True(env.NoRetry)
		r.Nil(env.RetryAt)
		r.Equal(map[string]string{
			HeaderKeyNoRetry: "true",
		}, env.Headers)

		var ops []sdkrequest.GeneratorOpcode
		r.NoError(json.Unmarshal(env.Body, &ops))
		r.Len(ops, 1)
		r.Equal(enums.OpcodeStepFailed, ops[0].Op)
	})

	t.Run("step max attempts reached with UseStreaming", func(t *testing.T) {
		r := require.New(t)
		rr := invokeHandler(t, true, FunctionOpts{ID: "step-max-attempts"}, func(ctx context.Context, input Input[map[string]any]) (any, error) {
			return step.Run(ctx, "final-attempt", func(ctx context.Context) (string, error) {
				return "", fmt.Errorf("boom")
			})
		}, func(req *sdkrequest.Request) {
			req.CallCtx.MaxAttempts = Ptr(1)
		})

		r.Equal(http.StatusCreated, rr.Code)
		var env streamEnvelope
		r.NoError(json.Unmarshal(rr.Body.Bytes(), &env))
		r.Equal(http.StatusPartialContent, env.StatusCode)
		r.True(env.NoRetry)
		r.Nil(env.RetryAt)
		r.Equal(map[string]string{
			HeaderKeyNoRetry: "true",
		}, env.Headers)

		var ops []sdkrequest.GeneratorOpcode
		r.NoError(json.Unmarshal(env.Body, &ops))
		r.Len(ops, 1)
		r.Equal(enums.OpcodeStepFailed, ops[0].Op)
	})

	t.Run("function RetryAtError with UseStreaming", func(t *testing.T) {
		r := require.New(t)
		rr := invokeHandler(t, true, FunctionOpts{ID: "fn-retry-at"}, func(ctx context.Context, input Input[map[string]any]) (any, error) {
			return nil, RetryAtError(fmt.Errorf("try later"), retryAt)
		}, nil)

		r.Equal(http.StatusCreated, rr.Code)
		var env streamEnvelope
		r.NoError(json.Unmarshal(rr.Body.Bytes(), &env))
		r.Equal(http.StatusInternalServerError, env.StatusCode)
		r.False(env.NoRetry)
		r.NotNil(env.RetryAt)
		r.True(retryAt.Equal(*env.RetryAt))
		r.Equal(map[string]string{
			HeaderKeyRetryAfter: retryAt.Format(time.RFC3339),
		}, env.Headers)
	})

	t.Run("function NoRetryError with UseStreaming", func(t *testing.T) {
		r := require.New(t)
		rr := invokeHandler(t, true, FunctionOpts{ID: "fn-no-retry"}, func(ctx context.Context, input Input[map[string]any]) (any, error) {
			return nil, NoRetryError(fmt.Errorf("permanent"))
		}, nil)

		r.Equal(http.StatusCreated, rr.Code)
		var env streamEnvelope
		r.NoError(json.Unmarshal(rr.Body.Bytes(), &env))
		r.Equal(http.StatusInternalServerError, env.StatusCode)
		r.True(env.NoRetry)
		r.Nil(env.RetryAt)
		r.Equal(map[string]string{
			HeaderKeyNoRetry: "true",
		}, env.Headers)
	})

	t.Run("successful step opcode with UseStreaming omits retry metadata", func(t *testing.T) {
		r := require.New(t)
		rr := invokeHandler(t, true, FunctionOpts{ID: "step-ok", Checkpoint: &checkpoint.Config{Disable: true}}, func(ctx context.Context, input Input[map[string]any]) (any, error) {
			return step.Run(ctx, "ok-step", func(ctx context.Context) (string, error) {
				return "done", nil
			})
		}, nil)

		r.Equal(http.StatusCreated, rr.Code)
		var env streamEnvelope
		r.NoError(json.Unmarshal(rr.Body.Bytes(), &env))
		r.Equal(http.StatusPartialContent, env.StatusCode)
		r.False(env.NoRetry)
		r.Nil(env.RetryAt)
		r.Nil(env.Headers)

		var ops []sdkrequest.GeneratorOpcode
		r.NoError(json.Unmarshal(env.Body, &ops))
		r.Len(ops, 1)
		r.Equal(enums.OpcodeStepRun, ops[0].Op)
	})
}

func TestInspection(t *testing.T) {
	setEnvVars(t)

	t.Run("dev mode", func(t *testing.T) {
		r := require.New(t)
		c, err := NewClient(ClientOpts{
			AppID: "inspection",
			Dev:   BoolPtr(true),
		})
		r.NoError(err)
		_, err = CreateFunction(
			c,
			FunctionOpts{ID: "my-servable-function"},
			EventTrigger("test/event.a", nil),
			func(ctx context.Context, input Input[any]) (any, error) {
				return nil, nil
			},
		)
		r.NoError(err)

		server := httptest.NewServer(c.Serve())
		defer server.Close()

		t.Run("no signature", func(t *testing.T) {
			// When the request has no signature, respond with the insecure
			// inspection body

			r := require.New(t)

			reqBody := []byte("")
			req, err := http.NewRequest(http.MethodGet, server.URL, bytes.NewReader(reqBody))
			r.NoError(err)
			resp, err := http.DefaultClient.Do(req)
			r.Equal(http.StatusOK, resp.StatusCode)
			r.NoError(err)

			var respBody map[string]any
			err = json.NewDecoder(resp.Body).Decode(&respBody)
			r.NoError(err)

			r.Equal(map[string]any{
				"authentication_succeeded": nil,
				"function_count":           float64(1),
				"has_event_key":            true,
				"has_signing_key":          true,
				"has_signing_key_fallback": true,
				"mode":                     "dev",
				"schema_version":           "2024-05-24",
			}, respBody)
		})

		t.Run("valid signature", func(t *testing.T) {
			// When the request has a valid signature, respond with the secure
			// inspection body

			r := require.New(t)

			reqBody := []byte("")
			sig, _ := Sign(context.Background(), time.Now(), []byte(testKey), reqBody)
			req, err := http.NewRequest(http.MethodGet, server.URL, bytes.NewReader(reqBody))
			r.NoError(err)
			req.Header.Set("X-Inngest-Signature", sig)
			resp, err := http.DefaultClient.Do(req)
			r.Equal(http.StatusOK, resp.StatusCode)
			r.NoError(err)

			var respBody map[string]any
			err = json.NewDecoder(resp.Body).Decode(&respBody)
			r.NoError(err)

			signingKeyHash, err := hashedSigningKey([]byte(testKey))
			r.NoError(err)
			signingKeyFallbackHash, err := hashedSigningKey([]byte(testKeyFallback))
			r.NoError(err)
			r.Equal(map[string]any{
				"api_origin":               "http://127.0.0.1:8288",
				"app_id":                   "inspection",
				"authentication_succeeded": true,
				"capabilities": map[string]any{
					"in_band_sync": "v1",
					"object":       "v1",
					"trust_probe":  "v1",
					"connect":      "v1",
				},
				"env":                       nil,
				"event_api_origin":          "http://127.0.0.1:8288",
				"event_key_hash":            "6ca13d52ca70c883e0f0bb101e425a89e8624de51db2d2392593af6a84118090",
				"framework":                 "",
				"function_count":            float64(1),
				"has_event_key":             true,
				"has_signing_key":           true,
				"has_signing_key_fallback":  true,
				"mode":                      "dev",
				"schema_version":            "2024-05-24",
				"sdk_language":              "go",
				"sdk_version":               SDKVersion,
				"serve_origin":              nil,
				"serve_path":                nil,
				"signing_key_fallback_hash": string(signingKeyFallbackHash),
				"signing_key_hash":          string(signingKeyHash),
			}, respBody)
		})

		t.Run("invalid signature", func(t *testing.T) {
			// Dev mode skips signature validation, so any signature returns the
			// authenticated inspection body.

			r := require.New(t)

			reqBody := []byte("")
			invalidKey := "deadbeef"
			sig, _ := Sign(context.Background(), time.Now(), []byte(invalidKey), reqBody)
			req, err := http.NewRequest(http.MethodGet, server.URL, bytes.NewReader(reqBody))
			r.NoError(err)
			req.Header.Set("X-Inngest-Signature", sig)
			resp, err := http.DefaultClient.Do(req)
			r.Equal(http.StatusOK, resp.StatusCode)
			r.NoError(err)

			var respBody map[string]any
			err = json.NewDecoder(resp.Body).Decode(&respBody)
			r.NoError(err)

			r.Equal(true, respBody["authentication_succeeded"])
			r.Equal("http://127.0.0.1:8288", respBody["api_origin"])
			r.Equal("http://127.0.0.1:8288", respBody["event_api_origin"])
			r.Equal("dev", respBody["mode"])
			r.Contains(respBody, "signing_key_hash")
		})
	})

	t.Run("cloud mode", func(t *testing.T) {
		r := require.New(t)
		c, err := NewClient(ClientOpts{
			AppID: "inspection",
			Dev:   BoolPtr(false),
		})
		r.NoError(err)
		_, err = CreateFunction(
			c,
			FunctionOpts{ID: "my-servable-function"},
			EventTrigger("test/event.a", nil),
			func(ctx context.Context, input Input[any]) (any, error) {
				return nil, nil
			},
		)
		r.NoError(err)
		server := httptest.NewServer(c.Serve())
		defer server.Close()

		t.Run("no signature", func(t *testing.T) {
			// When a cloud request has no signature, respond with a minimal
			// unauthorized body.

			r := require.New(t)

			reqBody := []byte("")
			req, err := http.NewRequest(http.MethodGet, server.URL, bytes.NewReader(reqBody))
			r.NoError(err)
			resp, err := http.DefaultClient.Do(req)
			r.NoError(err)
			r.Equal(http.StatusUnauthorized, resp.StatusCode)

			var respBody map[string]any
			err = json.NewDecoder(resp.Body).Decode(&respBody)
			r.NoError(err)

			r.Equal(map[string]any{
				"message": "Unauthorized",
			}, respBody)
			assertNoAuthDetails(t, resp, respBody)
		})

		t.Run("valid signature", func(t *testing.T) {
			// When the request has a valid signature, respond with the secure
			// inspection body

			r := require.New(t)

			reqBody := []byte("")
			sig, _ := Sign(context.Background(), time.Now(), []byte(testKey), reqBody)
			req, err := http.NewRequest(http.MethodGet, server.URL, bytes.NewReader(reqBody))
			r.NoError(err)
			req.Header.Set("X-Inngest-Signature", sig)
			resp, err := http.DefaultClient.Do(req)
			r.Equal(http.StatusOK, resp.StatusCode)
			r.NoError(err)

			var respBody map[string]any
			err = json.NewDecoder(resp.Body).Decode(&respBody)
			r.NoError(err)

			signingKeyHash, err := hashedSigningKey([]byte(testKey))
			r.NoError(err)
			signingKeyFallbackHash, err := hashedSigningKey([]byte(testKeyFallback))
			r.NoError(err)
			r.Equal(map[string]any{
				"api_origin":               "https://api.inngest.com",
				"app_id":                   "inspection",
				"authentication_succeeded": true,
				"capabilities": map[string]any{
					"in_band_sync": "v1",
					"object":       "v1",
					"trust_probe":  "v1",
					"connect":      "v1",
				},
				"env":                       nil,
				"event_api_origin":          "https://inn.gs",
				"event_key_hash":            "6ca13d52ca70c883e0f0bb101e425a89e8624de51db2d2392593af6a84118090",
				"framework":                 "",
				"function_count":            float64(1),
				"has_event_key":             true,
				"has_signing_key":           true,
				"has_signing_key_fallback":  true,
				"mode":                      "cloud",
				"schema_version":            "2024-05-24",
				"sdk_language":              "go",
				"sdk_version":               SDKVersion,
				"serve_origin":              nil,
				"serve_path":                nil,
				"signing_key_fallback_hash": string(signingKeyFallbackHash),
				"signing_key_hash":          string(signingKeyHash),
			}, respBody)
		})

		t.Run("invalid signature", func(t *testing.T) {
			// When a cloud request has an invalid signature, respond with a
			// minimal unauthorized body.

			r := require.New(t)

			reqBody := []byte("")
			invalidKey := "deadbeef"
			sig, _ := Sign(context.Background(), time.Now(), []byte(invalidKey), reqBody)
			req, err := http.NewRequest(http.MethodGet, server.URL, bytes.NewReader(reqBody))
			r.NoError(err)
			req.Header.Set("X-Inngest-Signature", sig)
			resp, err := http.DefaultClient.Do(req)
			r.NoError(err)
			r.Equal(http.StatusUnauthorized, resp.StatusCode)

			var respBody map[string]any
			err = json.NewDecoder(resp.Body).Decode(&respBody)
			r.NoError(err)

			r.Equal(map[string]any{
				"message": "Unauthorized",
			}, respBody)
			assertNoAuthDetails(t, resp, respBody)
		})
	})
}

func TestCloudInvokeUnauthorizedResponse(t *testing.T) {
	setEnvVars(t)

	r := require.New(t)
	c, err := NewClient(ClientOpts{
		AppID: "invoke-unauthorized",
		Dev:   BoolPtr(false),
	})
	r.NoError(err)
	fn, err := CreateFunction(
		c,
		FunctionOpts{ID: "my-fn"},
		EventTrigger("test/event.a", nil),
		func(ctx context.Context, input Input[any]) (any, error) {
			return nil, nil
		},
	)
	r.NoError(err)

	server := httptest.NewServer(c.Serve())
	defer server.Close()

	body := marshalRequest(t, createRequest(t, Event{Name: "test/event.a"}))
	req, err := http.NewRequest(
		http.MethodPost,
		fmt.Sprintf("%s?fnId=%s", server.URL, fn.FullyQualifiedID()),
		bytes.NewReader(body),
	)
	r.NoError(err)

	resp, err := http.DefaultClient.Do(req)
	r.NoError(err)
	r.Equal(http.StatusUnauthorized, resp.StatusCode)

	var respBody map[string]any
	err = json.NewDecoder(resp.Body).Decode(&respBody)
	r.NoError(err)
	r.Equal(map[string]any{
		"message": "Unauthorized",
	}, respBody)
	assertNoAuthDetails(t, resp, respBody)
}

func assertNoAuthDetails(t *testing.T, resp *http.Response, body map[string]any) {
	t.Helper()

	assertOnlySDKHandledInngestHeader(t, resp)

	r := require.New(t)
	for _, key := range []string{
		"api_origin",
		"app_id",
		"authentication_succeeded",
		"capabilities",
		"env",
		"event_api_origin",
		"event_key_hash",
		"framework",
		"function_count",
		"has_event_key",
		"has_signing_key",
		"has_signing_key_fallback",
		"mode",
		"schema_version",
		"sdk_language",
		"sdk_version",
		"serve_origin",
		"serve_path",
		"signing_key_fallback_hash",
		"signing_key_hash",
	} {
		r.NotContains(body, key)
	}
}

func assertOnlySDKHandledInngestHeader(t *testing.T, resp *http.Response) {
	t.Helper()

	r := require.New(t)
	r.Empty(resp.Header.Get(HeaderKeyReqVersion))
	r.Empty(resp.Header.Get(HeaderKeySDK))
	r.Empty(resp.Header.Get(HeaderKeyUserAgent))
	r.Equal("true", resp.Header.Get(HeaderKeySDKHandled))
	var inngestHeaders []string
	for key := range resp.Header {
		key = strings.ToLower(key)
		if strings.HasPrefix(key, "x-inngest-") {
			inngestHeaders = append(inngestHeaders, key)
		}
	}
	r.ElementsMatch([]string{strings.ToLower(HeaderKeySDKHandled)}, inngestHeaders)
}

func TestInBandSync(t *testing.T) {
	setEnvVars(t)
	r := require.New(t)
	c, err := NewClient(ClientOpts{AppID: "test-in-band-sync"})
	r.NoError(err)

	fn, err := CreateFunction(
		c,
		FunctionOpts{ID: "my-fn"},
		EventTrigger("my-event", nil),
		func(ctx context.Context, input Input[any]) (any, error) {
			return nil, nil
		},
	)
	r.NoError(err)
	h := newHandler(c, handlerOpts{
		Env: toPtr("my-env"),
	})
	h.Register(fn)
	server := httptest.NewServer(h)
	defer server.Close()

	reqBodyByt, _ := json.Marshal(inBandSynchronizeRequest{
		URL: "http://test.local",
	})

	t.Run("success", func(t *testing.T) {
		// SDK responds with sync data when receiving a signed sync request.

		r := require.New(t)
		ctx := context.Background()

		sig, _ := Sign(ctx, time.Now(), []byte(testKey), reqBodyByt)
		req, err := http.NewRequest(
			http.MethodPut,
			server.URL,
			bytes.NewReader(reqBodyByt),
		)
		r.NoError(err)
		req.Header.Set("x-inngest-signature", sig)
		resp, err := http.DefaultClient.Do(req)
		r.NoError(err)
		r.Equal(http.StatusOK, resp.StatusCode)
		r.Equal(resp.Header.Get("x-inngest-sync-kind"), "in_band")

		var respBody inBandSynchronizeResponse
		err = json.NewDecoder(resp.Body).Decode(&respBody)
		r.NoError(err)

		r.Equal(
			inBandSynchronizeResponse{
				AppID: c.AppID(),
				Env:   toPtr("my-env"),
				Functions: []ifn.SyncConfig{{
					Name:       "my-fn",
					Slug:       fmt.Sprintf("%s-my-fn", c.AppID()),
					Checkpoint: &checkpoint.Config{},
					Steps: map[string]ifn.SDKStep{
						"step": {
							ID:   "step",
							Name: "my-fn",
							Runtime: map[string]any{
								"url": fmt.Sprintf("http://test.local?fnId=%s-my-fn&step=step", c.AppID()),
							},
						},
					},
					Triggers: []ifn.Trigger{EventTrigger("my-event", nil)},
				}},
				Inspection: map[string]any{
					"api_origin":               "https://api.inngest.com",
					"app_id":                   "test-in-band-sync",
					"authentication_succeeded": true,
					"capabilities": map[string]any{
						"in_band_sync": "v1",
						"object":       "v1",
						"trust_probe":  "v1",
						"connect":      "v1",
					},
					"env":                       "my-env",
					"event_api_origin":          "https://inn.gs",
					"event_key_hash":            "6ca13d52ca70c883e0f0bb101e425a89e8624de51db2d2392593af6a84118090",
					"framework":                 "",
					"function_count":            float64(1),
					"has_event_key":             true,
					"has_signing_key":           true,
					"has_signing_key_fallback":  true,
					"mode":                      "cloud",
					"schema_version":            "2024-05-24",
					"sdk_language":              "go",
					"sdk_version":               SDKVersion,
					"serve_origin":              nil,
					"serve_path":                nil,
					"signing_key_fallback_hash": "signkey-test-df3f619804a92fdb4057192dc43dd748ea778adc52bc498ce80524c014b81119",
					"signing_key_hash":          "signkey-test-b2ed992186a5cb19f6668aade821f502c1d00970dfd0e35128d51bac4649916c",
				},
				SDKAuthor:   "inngest",
				SDKLanguage: "go",
				SDKVersion:  SDKVersion,
				URL:         "http://test.local",
			},
			respBody,
		)
	})

	t.Run("invalid signature", func(t *testing.T) {
		// SDK responds with a minimal unauthorized body when receiving an
		// in-band sync request with an invalid signature.

		r := require.New(t)
		ctx := context.Background()

		invalidKey := "deadbeef"
		sig, _ := Sign(ctx, time.Now(), []byte(invalidKey), reqBodyByt)
		req, err := http.NewRequest(
			http.MethodPut,
			server.URL,
			bytes.NewReader(reqBodyByt),
		)
		r.NoError(err)
		req.Header.Set("x-inngest-signature", sig)
		resp, err := http.DefaultClient.Do(req)
		r.NoError(err)
		r.Equal(http.StatusUnauthorized, resp.StatusCode)
		r.Equal(resp.Header.Get("x-inngest-sync-kind"), "")

		var respBody map[string]any
		err = json.NewDecoder(resp.Body).Decode(&respBody)
		r.NoError(err)

		r.Equal(map[string]any{
			"message": "Unauthorized",
		}, respBody)
		assertNoAuthDetails(t, resp, respBody)
	})

	t.Run("unsigned request denied by default", func(t *testing.T) {
		// SDK rejects unsigned out-of-band syncs in cloud mode by default.

		r := require.New(t)

		var called int32
		mockCloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			atomic.AddInt32(&called, 1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true,"modified":true}`))
		}))
		defer mockCloud.Close()

		h := newHandler(c, handlerOpts{
			Env:         toPtr("my-env"),
			RegisterURL: &mockCloud.URL,
		})
		h.Register(fn)
		server := httptest.NewServer(h)
		defer server.Close()

		req, err := http.NewRequest(
			http.MethodPut,
			server.URL,
			bytes.NewReader(reqBodyByt),
		)
		r.NoError(err)
		resp, err := http.DefaultClient.Do(req)
		r.NoError(err)
		r.Equal(http.StatusUnauthorized, resp.StatusCode)
		r.Equal("", resp.Header.Get("x-inngest-sync-kind"))
		r.EqualValues(0, atomic.LoadInt32(&called))

		var respBody map[string]any
		err = json.NewDecoder(resp.Body).Decode(&respBody)
		r.NoError(err)
		r.Equal(map[string]any{
			"message": "Unauthorized",
		}, respBody)
		assertNoAuthDetails(t, resp, respBody)
	})

	t.Run("unsigned request with option", func(t *testing.T) {
		// SDK attempts an out-of-band sync when unsigned syncs are enabled.

		r := require.New(t)

		var called int32
		mockCloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			atomic.AddInt32(&called, 1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true,"modified":true}`))
		}))
		defer mockCloud.Close()

		client, err := NewClient(ClientOpts{
			AppID:       "test-in-band-sync-opt-in",
			Env:         toPtr("my-env"),
			RegisterURL: &mockCloud.URL,
		})
		r.NoError(err)
		_, err = CreateFunction(
			client,
			FunctionOpts{ID: "my-fn"},
			EventTrigger("my-event", nil),
			func(ctx context.Context, input Input[any]) (any, error) {
				return nil, nil
			},
		)
		r.NoError(err)
		server := httptest.NewServer(client.ServeWithOpts(ServeOpts{
			EnableUnauthedSync: toPtr(true),
		}))
		defer server.Close()

		req, err := http.NewRequest(
			http.MethodPut,
			server.URL,
			bytes.NewReader(reqBodyByt),
		)
		r.NoError(err)
		resp, err := http.DefaultClient.Do(req)
		r.NoError(err)
		r.Equal(http.StatusOK, resp.StatusCode)
		r.Equal("out_of_band", resp.Header.Get("x-inngest-sync-kind"))
		r.EqualValues(1, atomic.LoadInt32(&called))

		respByt, err := io.ReadAll(resp.Body)
		r.NoError(err)
		r.Equal("", string(respByt))
	})

	t.Run("unsigned request with env opt-in", func(t *testing.T) {
		// SDK attempts an out-of-band sync when the environment opts in.

		t.Setenv("INNGEST_ENABLE_UNAUTHED_SYNC", "true")
		r := require.New(t)

		var called int32
		mockCloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			atomic.AddInt32(&called, 1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true,"modified":true}`))
		}))
		defer mockCloud.Close()

		fn, err := CreateFunction(
			c,
			FunctionOpts{ID: "my-fn"},
			EventTrigger("my-event", nil),
			func(ctx context.Context, input Input[any]) (any, error) {
				return nil, nil
			},
		)
		r.NoError(err)
		h := newHandler(c, handlerOpts{
			Env:         toPtr("my-env"),
			RegisterURL: &mockCloud.URL,
		})
		h.Register(fn)
		server := httptest.NewServer(h)
		defer server.Close()

		req, err := http.NewRequest(
			http.MethodPut,
			server.URL,
			bytes.NewReader(reqBodyByt),
		)
		r.NoError(err)
		resp, err := http.DefaultClient.Do(req)
		r.NoError(err)
		r.Equal(http.StatusOK, resp.StatusCode)
		r.Equal("out_of_band", resp.Header.Get("x-inngest-sync-kind"))
		r.EqualValues(1, atomic.LoadInt32(&called))
	})

	t.Run("override URL with env vars", func(t *testing.T) {
		t.Setenv("INNGEST_SERVE_HOST", "https://override.com")
		t.Setenv("INNGEST_SERVE_PATH", "/override/path")

		r := require.New(t)
		ctx := context.Background()

		sig, _ := Sign(ctx, time.Now(), []byte(testKey), reqBodyByt)
		req, err := http.NewRequest(
			http.MethodPut,
			server.URL,
			bytes.NewReader(reqBodyByt),
		)
		r.NoError(err)
		req.Header.Set("x-inngest-signature", sig)
		resp, err := http.DefaultClient.Do(req)
		r.NoError(err)
		r.Equal(http.StatusOK, resp.StatusCode)
		r.Equal(resp.Header.Get("x-inngest-sync-kind"), "in_band")

		var respBody inBandSynchronizeResponse
		err = json.NewDecoder(resp.Body).Decode(&respBody)
		r.NoError(err)

		r.Equal(
			inBandSynchronizeResponse{
				AppID: c.AppID(),
				Env:   toPtr("my-env"),
				Functions: []ifn.SyncConfig{{
					Name:       "my-fn",
					Slug:       fmt.Sprintf("%s-my-fn", c.AppID()),
					Checkpoint: &checkpoint.Config{},
					Steps: map[string]ifn.SDKStep{
						"step": {
							ID:   "step",
							Name: "my-fn",
							Runtime: map[string]any{
								"url": fmt.Sprintf("https://override.com/override/path?fnId=%s-my-fn&step=step", c.AppID()),
							},
						},
					},
					Triggers: []ifn.Trigger{EventTrigger("my-event", nil)},
				}},
				Inspection: map[string]any{
					"api_origin":               "https://api.inngest.com",
					"app_id":                   "test-in-band-sync",
					"authentication_succeeded": true,
					"capabilities": map[string]any{
						"in_band_sync": "v1",
						"object":       "v1",
						"trust_probe":  "v1",
						"connect":      "v1",
					},
					"env":                       "my-env",
					"event_api_origin":          "https://inn.gs",
					"event_key_hash":            "6ca13d52ca70c883e0f0bb101e425a89e8624de51db2d2392593af6a84118090",
					"framework":                 "",
					"function_count":            float64(1),
					"has_event_key":             true,
					"has_signing_key":           true,
					"has_signing_key_fallback":  true,
					"mode":                      "cloud",
					"schema_version":            "2024-05-24",
					"sdk_language":              "go",
					"sdk_version":               SDKVersion,
					"serve_origin":              "https://override.com",
					"serve_path":                "/override/path",
					"signing_key_fallback_hash": "signkey-test-df3f619804a92fdb4057192dc43dd748ea778adc52bc498ce80524c014b81119",
					"signing_key_hash":          "signkey-test-b2ed992186a5cb19f6668aade821f502c1d00970dfd0e35128d51bac4649916c",
				},
				SDKAuthor:   "inngest",
				SDKLanguage: "go",
				SDKVersion:  SDKVersion,
				URL:         "https://override.com/override/path",
			},
			respBody,
		)
	})
}

func TestConnectSync(t *testing.T) {
	t.Run("cloud", func(t *testing.T) {
		// SDK sends an Authorization header when in cloud mode.

		r := require.New(t)

		// We need a cancellable context to stop the Connect worker.
		connectCtx, cancelConnectCtx := context.WithCancel(context.Background())
		defer cancelConnectCtx()

		headers := sync.Map{}
		server := httptest.NewServer(http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v0/connect/start" {
					for k, v := range r.Header {
						headers.Store(k, v[0])
					}
					cancelConnectCtx()
					w.WriteHeader(http.StatusOK)
					return
				}

				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{}`))
			},
		))
		defer server.Close()

		c, err := NewClient(ClientOpts{
			APIBaseURL: toPtr(server.URL),
			AppID:      "app",
			SigningKey: toPtr(testKey),
		})
		r.NoError(err)

		_, err = CreateFunction(
			c,
			FunctionOpts{ID: "fn"},
			EventTrigger("event", nil),
			func(ctx context.Context, input Input[any]) (any, error) {
				return nil, nil
			},
		)
		r.NoError(err)

		_, _ = Connect(connectCtx, ConnectOpts{
			Apps:       []Client{c},
			InstanceID: toPtr("instance"),
		})

		r.EventuallyWithT(func(t *assert.CollectT) {
			a := assert.New(t)
			a.NotEmpty(headers.Load("Authorization"))
		}, 5*time.Second, 10*time.Millisecond)
	})

	t.Run("dev", func(t *testing.T) {
		// SDK doesn't send an Authorization header when in dev mode.

		r := require.New(t)

		// We need a cancellable context to stop the Connect worker.
		connectCtx, cancelConnectCtx := context.WithCancel(context.Background())
		defer cancelConnectCtx()

		var called int32
		headers := sync.Map{}
		server := httptest.NewServer(http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v0/connect/start" {
					for k, v := range r.Header {
						headers.Store(k, v[0])
					}
					atomic.StoreInt32(&called, 1)
					cancelConnectCtx()
					w.WriteHeader(http.StatusOK)
					return
				}

				w.WriteHeader(http.StatusNotFound)
			},
		))
		defer server.Close()

		c, err := NewClient(ClientOpts{
			APIBaseURL: toPtr(server.URL),
			AppID:      "app",
			Dev:        toPtr(true),
		})
		r.NoError(err)

		_, err = CreateFunction(
			c,
			FunctionOpts{ID: "fn"},
			EventTrigger("event", nil),
			func(ctx context.Context, input Input[any]) (any, error) {
				return nil, nil
			},
		)
		r.NoError(err)

		_, _ = Connect(connectCtx, ConnectOpts{
			Apps:       []Client{c},
			InstanceID: toPtr("instance"),
		})

		r.EventuallyWithT(func(t *assert.CollectT) {
			a := assert.New(t)
			a.Empty(headers.Load("Authorization"))
			a.True(atomic.LoadInt32(&called) == 1)
		}, 5*time.Second, 10*time.Millisecond)
	})
}

func createRequest(t *testing.T, evt any) *sdkrequest.Request {
	t.Helper()

	byt, err := json.Marshal(evt)
	require.NoError(t, err)

	return &sdkrequest.Request{
		Event: byt,
		CallCtx: sdkrequest.CallCtx{
			FunctionID: uuid.New(),
			RunID:      "run-id",
		},
	}
}

func createBatchRequest(t *testing.T, evt any, num int) *sdkrequest.Request {
	t.Helper()

	events := make([]json.RawMessage, num)
	for i := 0; i < num; i++ {
		byt, err := json.Marshal(evt)
		require.NoError(t, err)
		events[i] = byt
	}

	return &sdkrequest.Request{
		Event:  events[0],
		Events: events,
		CallCtx: sdkrequest.CallCtx{
			FunctionID: uuid.New(),
			RunID:      "run-id",
		},
	}
}

func handlerPost(t *testing.T, url string, r *sdkrequest.Request) *http.Response {
	t.Helper()

	body := marshalRequest(t, r)
	sig, _ := Sign(context.Background(), time.Now(), []byte(testKey), body)

	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("X-Inngest-Signature", sig)

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	return resp
}

func marshalRequest(t *testing.T, r *sdkrequest.Request) []byte {
	t.Helper()

	byt, err := json.Marshal(r)
	require.NoError(t, err)
	byt, err = jcs.Transform(byt)
	require.NoError(t, err)
	return byt
}

func toPtr[T any](v T) *T {
	return &v
}
