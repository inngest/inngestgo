package sdkrequest

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReadObjectInbox(t *testing.T) {
	t.Run("fetches once, reads in order, and records read ids", func(t *testing.T) {
		var hits atomic.Int32
		var gotPath, gotAuth string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			gotPath = r.URL.Path
			gotAuth = r.Header.Get("Authorization")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []ObjectInboxEvent{
					{ID: "01J00000000000000000000001", Event: json.RawMessage(`{"name":"order","data":{"n":1}}`)},
					{ID: "01J00000000000000000000002", Event: json.RawMessage(`{"name":"order","data":{"n":2}}`)},
					{ID: "01J00000000000000000000003", Event: json.RawMessage(`{"name":"order","data":{"n":3}}`)},
				},
			})
		}))
		defer srv.Close()

		signingKey := "signkey-test-0123456789abcdef0123456789abcdef"
		wantAuth, err := hashSigningKey(signingKey)
		require.NoError(t, err)

		mgr := NewManager(Opts{
			APIBaseURL: srv.URL,
			SigningKey: signingKey,
			HTTPClient: srv.Client(),
			Request: &Request{
				CallCtx: CallCtx{RunID: "01JRUN00000000000000000001"},
				Object: &ObjectRequest{
					Version: 4,
					Inboxes: map[string]ObjectInbox{
						"orders": {Count: 3},
					},
				},
			},
		})

		var seen []string
		collect := func(raw json.RawMessage) error {
			seen = append(seen, string(raw))
			return nil
		}

		require.NoError(t, ReadObjectInbox(context.Background(), mgr, "orders", 1, collect))
		require.Len(t, seen, 1)

		require.NoError(t, ReadObjectInbox(context.Background(), mgr, "orders", -1, collect))
		require.Len(t, seen, 3)

		require.Equal(t, int32(1), hits.Load())
		require.Equal(t, "/v2/execution/runs/01JRUN00000000000000000001/object/inboxes/orders", gotPath)
		require.Equal(t, "Bearer "+wantAuth, gotAuth)

		ret := mgr.Object().Result(json.RawMessage(`{}`), 4)
		require.Equal(t, map[string][]string{
			"orders": {
				"01J00000000000000000000001",
				"01J00000000000000000000002",
				"01J00000000000000000000003",
			},
		}, ret.Read)
	})

	t.Run("skips API when inbox count is zero or missing", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
		}))
		defer srv.Close()

		mgr := NewManager(Opts{
			APIBaseURL: srv.URL,
			HTTPClient: srv.Client(),
			Request: &Request{
				CallCtx: CallCtx{RunID: "01JRUN00000000000000000001"},
				Object: &ObjectRequest{
					Inboxes: map[string]ObjectInbox{
						"empty": {Count: 0},
					},
				},
			},
		})

		called := false
		err := ReadObjectInbox(context.Background(), mgr, "empty", -1, func(json.RawMessage) error {
			called = true
			return nil
		})
		require.NoError(t, err)
		require.False(t, called)
		require.Equal(t, int32(0), hits.Load())
		require.Empty(t, mgr.Object().Result(json.RawMessage(`{}`), 0).Read)
	})

	t.Run("decode error marks bad event read and leaves remaining unread", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []ObjectInboxEvent{
					{ID: "ev-1", Event: json.RawMessage(`{"n":1}`)},
					{ID: "ev-2", Event: json.RawMessage(`{"n":"bad"}`)},
					{ID: "ev-3", Event: json.RawMessage(`{"n":3}`)},
				},
			})
		}))
		defer srv.Close()

		mgr := NewManager(Opts{
			APIBaseURL: srv.URL,
			HTTPClient: srv.Client(),
			Request: &Request{
				CallCtx: CallCtx{RunID: "run-1"},
				Object: &ObjectRequest{
					Inboxes: map[string]ObjectInbox{
						"orders": {Count: 3},
					},
				},
			},
		})

		decodeErr := errors.New("bad payload")
		calls := 0
		err := ReadObjectInbox(context.Background(), mgr, "orders", -1, func(raw json.RawMessage) error {
			calls++
			if calls == 2 {
				return decodeErr
			}
			return nil
		})
		require.ErrorIs(t, err, decodeErr)
		require.ErrorContains(t, err, "ev-2")

		// ev-1 and ev-2 are recorded as read; ev-3 remains unread.
		require.Equal(t, map[string][]string{
			"orders": {"ev-1", "ev-2"},
		}, mgr.Object().Result(json.RawMessage(`{}`), 0).Read)

		var rest []string
		require.NoError(t, ReadObjectInbox(context.Background(), mgr, "orders", -1, func(raw json.RawMessage) error {
			rest = append(rest, string(raw))
			return nil
		}))
		require.Equal(t, []string{`{"n":3}`}, rest)
	})

	t.Run("returns API error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "boom", http.StatusInternalServerError)
		}))
		defer srv.Close()

		mgr := NewManager(Opts{
			APIBaseURL: srv.URL,
			HTTPClient: srv.Client(),
			Request: &Request{
				CallCtx: CallCtx{RunID: "run-1"},
				Object: &ObjectRequest{
					Inboxes: map[string]ObjectInbox{
						"orders": {Count: 1},
					},
				},
			},
		})

		err := ReadObjectInbox(context.Background(), mgr, "orders", 1, func(json.RawMessage) error {
			return nil
		})
		require.ErrorContains(t, err, `failed to read object inbox "orders"`)
	})
}
