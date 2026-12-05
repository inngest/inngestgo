package connectworker

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/inngest/inngest/pkg/connect/types"
	"github.com/inngest/inngest/pkg/connect/wsproto"
	connectproto "github.com/inngest/inngest/proto/gen/connect/v1"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// TestPrepareConnectionDialTimeoutStartsAfterStart checks that a slow
// /v0/connect/start does not use up the gateway dial timeout.  start takes
// longer than the dial timeout here, and the connection must still open.
func TestPrepareConnectionDialTimeoutStartsAfterStart(t *testing.T) {
	r := require.New(t)

	originalTimeout := gatewayDialTimeout
	gatewayDialTimeout = 200 * time.Millisecond
	t.Cleanup(func() {
		gatewayDialTimeout = originalTimeout
	})

	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/v0/connect/start":
			// a slow API: start answers after the dial timeout.
			time.Sleep(2 * gatewayDialTimeout)
			byt, err := proto.Marshal(&connectproto.StartResponse{
				ConnectionId:    ulid.Make().String(),
				GatewayEndpoint: "ws" + strings.TrimPrefix(server.URL, "http") + "/gateway",
				GatewayGroup:    "test-gateway",
			})
			r.NoError(err)
			_, _ = w.Write(byt)
		case "/gateway":
			conn, err := websocket.Accept(w, req, &websocket.AcceptOptions{
				Subprotocols: []string{types.GatewaySubProtocol},
			})
			if err != nil {
				return
			}
			defer func() { _ = conn.CloseNow() }()

			ctx := req.Context()
			if wsproto.Write(ctx, conn, &connectproto.ConnectMessage{
				Kind: connectproto.GatewayMessageType_GATEWAY_HELLO,
			}) != nil {
				return
			}
			var msg connectproto.ConnectMessage
			if wsproto.Read(ctx, conn, &msg) != nil {
				return
			}
			ready, _ := proto.Marshal(&connectproto.GatewayConnectionReadyData{
				HeartbeatInterval:   "10s",
				ExtendLeaseInterval: "5s",
			})
			if wsproto.Write(ctx, conn, &connectproto.ConnectMessage{
				Kind:    connectproto.GatewayMessageType_GATEWAY_CONNECTION_READY,
				Payload: ready,
			}) != nil {
				return
			}
			// keep the socket open until the worker closes it.
			_ = wsproto.Read(ctx, conn, &msg)
		default:
			http.NotFound(w, req)
		}
	}))
	defer server.Close()

	h := &connectHandler{
		opts:      Opts{IsDev: true},
		logger:    slog.New(slog.DiscardHandler),
		apiClient: newWorkerApiClient(server.URL, nil),
	}

	conn, err := h.prepareConnection(context.Background(), connectionEstablishData{
		marshaledCapabilities: []byte(`{"connect":"v1"}`),
	}, nil)
	r.NoError(err, "a slow start must not fail the gateway dial")
	defer conn.closeNow("test done")
	r.Equal("test-gateway", conn.gatewayGroupName)
}
