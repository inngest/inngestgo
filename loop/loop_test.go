package loop_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/inngest/inngestgo/internal/fn"
	"github.com/inngest/inngestgo/internal/opcode"
	"github.com/inngest/inngestgo/internal/sdkrequest"
	"github.com/inngest/inngestgo/loop"
	"github.com/stretchr/testify/require"
)

type stubLoopFn struct {
	kind string
}

func (s stubLoopFn) FullyQualifiedID() string { return "app-fn" }
func (s stubLoopFn) ID() string               { return "fn" }
func (s stubLoopFn) Name() string             { return "fn" }
func (s stubLoopFn) Trigger() fn.Triggerable  { return nil }
func (s stubLoopFn) ZeroEvent() any           { return nil }
func (s stubLoopFn) Func() any                { return nil }
func (s stubLoopFn) Config() fn.FunctionOpts {
	if s.kind == "" {
		return fn.FunctionOpts{ID: "fn"}
	}
	return fn.FunctionOpts{
		ID: "fn",
		Loop: &fn.Loop{
			Kind: s.kind,
			Key:  "event.data.id",
		},
	}
}

func loopCtx(t *testing.T, opts sdkrequest.Opts) (context.Context, sdkrequest.InvocationManager) {
	t.Helper()
	if opts.Fn == nil {
		opts.Fn = stubLoopFn{kind: fn.LoopKindLoop}
	}
	mgr := sdkrequest.NewManager(opts)
	return sdkrequest.SetManager(context.Background(), mgr), mgr
}

func catchHijack(t *testing.T, fn func()) {
	t.Helper()
	defer func() {
		r := recover()
		require.NotNil(t, r, "expected ControlHijack panic")
		_, ok := r.(sdkrequest.ControlHijack)
		require.True(t, ok, "expected ControlHijack, got %T", r)
	}()
	fn()
}

func TestSubscribeAndInbox(t *testing.T) {
	type orderData struct {
		Order int `json:"order"`
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []sdkrequest.LoopInboxEvent{
				{ID: "id-1", Event: json.RawMessage(`{"name":"app/order","data":{"order":1}}`)},
				{ID: "id-2", Event: json.RawMessage(`{"name":"app/order","data":{"order":2}}`)},
				{ID: "id-3", Event: json.RawMessage(`{"name":"app/order","data":{"order":3}}`)},
			},
		})
	}))
	defer srv.Close()

	ctx, mgr := loopCtx(t, sdkrequest.Opts{
		APIBaseURL: srv.URL,
		HTTPClient: srv.Client(),
		Request: &sdkrequest.Request{
			CallCtx: sdkrequest.CallCtx{RunID: "run-1"},
			Loop: &sdkrequest.LoopRequest{
				Version: 2,
				Inboxes: map[string]sdkrequest.LoopInbox{
					"orders": {Count: 3},
				},
			},
		},
	})

	inbox, err := loop.Subscribe[orderData](ctx, "orders", loop.SubscribeOpts{
		Event: "app/order",
		If:    "async.data.order > 0",
		TTL:   5 * time.Minute,
	})
	require.NoError(t, err)

	first, err := inbox.Next(ctx)
	require.NoError(t, err)
	require.NotNil(t, first)
	require.Equal(t, 1, first.Data.Order)

	rest, err := inbox.Batch(ctx, 2)
	require.NoError(t, err)
	require.Len(t, rest, 2)
	require.Equal(t, 2, rest[0].Data.Order)
	require.Equal(t, 3, rest[1].Data.Order)

	empty, err := inbox.Next(ctx)
	require.NoError(t, err)
	require.Nil(t, empty)

	ret := mgr.Loop().Result(json.RawMessage(`{}`), 2)
	require.Equal(t, []opcode.LoopSubscribe{
		{
			ID:    "orders",
			Event: "app/order",
			If:    "async.data.order > 0",
			TTL:   "5m",
		},
	}, ret.Subscribe)
	require.Equal(t, map[string][]string{
		"orders": {"id-1", "id-2", "id-3"},
	}, ret.Read)

	// Inbox.End records an unsubscribe and removes the subscribe from this return.
	require.NoError(t, inbox.End(ctx))
	ret = mgr.Loop().Result(json.RawMessage(`{}`), 2)
	require.Empty(t, ret.Subscribe)
	require.Equal(t, []string{"orders"}, ret.Unsubscribe)
}

func TestInboxBatchInvalidLimit(t *testing.T) {
	cases := []struct {
		name  string
		limit []int
	}{
		{name: "zero", limit: []int{0}},
		{name: "negative", limit: []int{-1}},
		{name: "multiple", limit: []int{1, 2}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, mgr := loopCtx(t, sdkrequest.Opts{})
			inbox, err := loop.Subscribe[any](ctx, "orders", loop.SubscribeOpts{Event: "app/order"})
			require.NoError(t, err)

			catchHijack(t, func() {
				_, _ = inbox.Batch(ctx, tc.limit...)
			})
			require.ErrorContains(t, mgr.Err(), "inbox.Batch requires one limit above zero, or no limit")
		})
	}
}

func TestSubscribeRejectedInFSM(t *testing.T) {
	ctx, mgr := loopCtx(t, sdkrequest.Opts{
		Fn: stubLoopFn{kind: fn.LoopKindFSM},
	})
	catchHijack(t, func() {
		_, _ = loop.Subscribe[any](ctx, "orders", loop.SubscribeOpts{Event: "app/order"})
	})
	require.ErrorContains(t, mgr.Err(), "fsm")
}
