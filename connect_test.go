package inngestgo

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	connecttypes "github.com/inngest/inngest/pkg/connect/types"
	"github.com/inngest/inngest/pkg/connect/wsproto"
	connectproto "github.com/inngest/inngest/proto/gen/connect/v1"
	"github.com/inngest/inngestgo/internal/sdkrequest"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// pathRecorder is a RoundTripper that records the path of each request it
// sends.
type pathRecorder struct {
	mu    sync.Mutex
	paths []string
}

func (p *pathRecorder) RoundTrip(r *http.Request) (*http.Response, error) {
	p.mu.Lock()
	p.paths = append(p.paths, r.URL.Path)
	p.mu.Unlock()
	return http.DefaultTransport.RoundTrip(r)
}

func (p *pathRecorder) seen() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.paths...)
}

// fakeConnectGateway serves /v0/connect/start and a gateway websocket.  once
// the worker connects, the gateway sends request and returns the worker's
// reply on replies.  other paths go to the api handler.
type fakeConnectGateway struct {
	server  *httptest.Server
	request atomic.Pointer[connectproto.GatewayExecutorRequestData]
	replies chan *connectproto.SDKResponse
}

func newFakeConnectGateway(t *testing.T, api http.Handler) *fakeConnectGateway {
	t.Helper()

	g := &fakeConnectGateway{replies: make(chan *connectproto.SDKResponse, 1)}
	g.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v0/connect/start":
			byt, err := proto.Marshal(&connectproto.StartResponse{
				ConnectionId:    ulid.Make().String(),
				GatewayEndpoint: "ws" + strings.TrimPrefix(g.server.URL, "http") + "/gateway",
				GatewayGroup:    "test-gateway",
			})
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			_, _ = w.Write(byt)
		case "/gateway":
			ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
				Subprotocols: []string{connecttypes.GatewaySubProtocol},
			})
			if err != nil {
				return
			}
			defer func() { _ = ws.CloseNow() }()
			serveFakeGateway(r.Context(), ws, g.request.Load(), g.replies)
		default:
			api.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(g.server.Close)
	return g
}

// serveFakeGateway runs the gateway side of the handshake, sends request, and
// ACKs the reply.  it reads until the worker closes the websocket.
func serveFakeGateway(ctx context.Context, ws *websocket.Conn, request *connectproto.GatewayExecutorRequestData, replies chan<- *connectproto.SDKResponse) {
	if wsproto.Write(ctx, ws, &connectproto.ConnectMessage{Kind: connectproto.GatewayMessageType_GATEWAY_HELLO}) != nil {
		return
	}
	var msg connectproto.ConnectMessage
	if wsproto.Read(ctx, ws, &msg) != nil || msg.Kind != connectproto.GatewayMessageType_WORKER_CONNECT {
		return
	}
	ready, _ := proto.Marshal(&connectproto.GatewayConnectionReadyData{
		HeartbeatInterval:   "10s",
		ExtendLeaseInterval: "10s",
	})
	if wsproto.Write(ctx, ws, &connectproto.ConnectMessage{
		Kind:    connectproto.GatewayMessageType_GATEWAY_CONNECTION_READY,
		Payload: ready,
	}) != nil {
		return
	}
	payload, _ := proto.Marshal(request)
	if wsproto.Write(ctx, ws, &connectproto.ConnectMessage{
		Kind:    connectproto.GatewayMessageType_GATEWAY_EXECUTOR_REQUEST,
		Payload: payload,
	}) != nil {
		return
	}

	for {
		var msg connectproto.ConnectMessage
		if wsproto.Read(ctx, ws, &msg) != nil {
			return
		}
		if msg.Kind != connectproto.GatewayMessageType_WORKER_REPLY {
			continue
		}
		var reply connectproto.SDKResponse
		if proto.Unmarshal(msg.Payload, &reply) != nil {
			return
		}
		ack, _ := proto.Marshal(&connectproto.WorkerReplyAckData{RequestId: reply.RequestId})
		_ = wsproto.Write(ctx, ws, &connectproto.ConnectMessage{
			Kind:    connectproto.GatewayMessageType_WORKER_REPLY_ACK,
			Payload: ack,
		})
		replies <- &reply
	}
}

// TestConnectLoadsStateWithClientHTTPClient checks that a Connect worker
// loads use_api function state with ClientOpts.HTTPClient, as Serve does, so
// that the client's timeout and transport apply.
func TestConnectLoadsStateWithClientHTTPClient(t *testing.T) {
	r := require.New(t)

	api := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/v0/runs/run-id/batch":
			_, _ = w.Write([]byte(`[{"name":"test/connect.use-api","data":{}},{"name":"test/connect.use-api","data":{}}]`))
		case "/v0/runs/run-id/actions":
			_, _ = w.Write([]byte(`{}`))
		default:
			http.NotFound(w, req)
		}
	})

	gateway := newFakeConnectGateway(t, api)
	recorder := &pathRecorder{}
	c, err := NewClient(ClientOpts{
		AppID:      "connect-use-api",
		APIBaseURL: &gateway.server.URL,
		HTTPClient: &http.Client{Transport: recorder},
		SigningKey: toPtr(testKey),
		Dev:        toPtr(false),
	})
	r.NoError(err)

	fn, err := CreateFunction(
		c,
		FunctionOpts{ID: "fn"},
		EventTrigger("test/connect.use-api", nil),
		func(ctx context.Context, input Input[any]) (any, error) {
			return len(input.Events), nil
		},
	)
	r.NoError(err)

	payload, err := json.Marshal(sdkrequest.Request{
		Event: []byte(`{"name":"test/connect.use-api","data":{}}`),
		CallCtx: sdkrequest.CallCtx{
			RunID:  "run-id",
			UseAPI: true,
		},
	})
	r.NoError(err)
	gateway.request.Store(&connectproto.GatewayExecutorRequestData{
		RequestId:      "request-id",
		AppName:        c.AppID(),
		FunctionSlug:   fn.FullyQualifiedID(),
		RunId:          "run-id",
		LeaseId:        "lease-id",
		RequestPayload: payload,
	})

	ctx, cancel := context.WithCancel(context.Background())
	conn, err := Connect(ctx, ConnectOpts{
		Apps:       []Client{c},
		InstanceID: toPtr("instance"),
	})
	r.NoError(err)
	defer func() {
		cancel()
		_ = conn.Close()
	}()

	select {
	case reply := <-gateway.replies:
		r.Equal(connectproto.SDKResponseStatus_DONE, reply.Status, string(reply.Body))
		r.JSONEq(`2`, string(reply.Body))
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for the worker reply")
	}

	r.ElementsMatch(
		[]string{"/v0/runs/run-id/batch", "/v0/runs/run-id/actions"},
		recorder.seen(),
		"state loads must use ClientOpts.HTTPClient",
	)
}
