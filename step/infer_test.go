package step

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/inngest/inngest/pkg/enums"
	sdkerrors "github.com/inngest/inngestgo/errors"
	"github.com/inngest/inngestgo/internal/sdkrequest"
	"github.com/inngest/inngestgo/middleware"
	openai "github.com/sashabaranov/go-openai"
	"github.com/stretchr/testify/require"
)

type inferTestResponse struct {
	Text  string `json:"text"`
	Count int    `json:"count"`
}

func TestInferTypes(t *testing.T) {
	t.Run("It handles OpenAI requests using a 3rd party provider", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		req := &sdkrequest.Request{
			Steps: map[string]json.RawMessage{
				"7d3bbb5cbbc497d78ad547d8d39cbea2b3b8b69e": []byte("{}"),
			},
		}

		mw := middleware.New()
		mgr := sdkrequest.NewManager(sdkrequest.Opts{
			Middleware: mw,
			Cancel:     cancel,
			Request:    req,
			Mode:       sdkrequest.StepModeYield,
		})
		ctx = sdkrequest.SetManager(ctx, mgr)

		resp, err := Infer[openai.ChatCompletionRequest, openai.ChatCompletionResponse](
			ctx,
			"openai",
			InferOpts[openai.ChatCompletionRequest]{
				Opts: InferRequestOpts{
					URL:     "https://api.openai.com/v1/chat/completions",
					AuthKey: "foo",
					Format:  InferFormatOpenAIChat,
				},
				Body: openai.ChatCompletionRequest{
					Model: "gpt-4o",
					Messages: []openai.ChatCompletionMessage{
						{Role: "system", Content: "Write a story in 20 words or less"},
					},
				},
			},
		)
		if err != nil {
			panic(err.Error())
		}
		// Resp is fully typed.
		_ = resp
	})

	t.Run("unmarshals replayed responses into struct values", func(t *testing.T) {
		expected := inferTestResponse{Text: "hello", Count: 2}
		ctx := newInferReplayContext(t, "value-output", expected)

		resp, err := Infer[map[string]any, inferTestResponse](
			ctx,
			"value-output",
			InferOpts[map[string]any]{
				Opts: InferRequestOpts{
					URL:     "https://example.com/infer",
					AuthKey: "foo",
					Format:  InferFormatOpenAIChat,
				},
				Body: map[string]any{"prompt": "hello"},
			},
		)

		require.NoError(t, err)
		require.Equal(t, expected, resp)
	})

	t.Run("unmarshals replayed responses into struct pointers", func(t *testing.T) {
		expected := inferTestResponse{Text: "hello", Count: 2}
		ctx := newInferReplayContext(t, "pointer-output", expected)

		resp, err := Infer[map[string]any, *inferTestResponse](
			ctx,
			"pointer-output",
			InferOpts[map[string]any]{
				Opts: InferRequestOpts{
					URL:     "https://example.com/infer",
					AuthKey: "foo",
					Format:  InferFormatOpenAIChat,
				},
				Body: map[string]any{"prompt": "hello"},
			},
		)

		require.NoError(t, err)
		require.Equal(t, &expected, resp)
	})

	t.Run("unmarshals replayed responses into any", func(t *testing.T) {
		ctx := newInferReplayContext(t, "any-output", inferTestResponse{Text: "hello", Count: 2})

		resp, err := Infer[map[string]any, any](
			ctx,
			"any-output",
			InferOpts[map[string]any]{
				Opts: InferRequestOpts{
					URL:     "https://example.com/infer",
					AuthKey: "foo",
					Format:  InferFormatOpenAIChat,
				},
				Body: map[string]any{"prompt": "hello"},
			},
		)

		require.NoError(t, err)
		require.Equal(t, map[string]any{"text": "hello", "count": float64(2)}, resp)
	})

	t.Run("preserves JSON decoding for string, []byte, json.RawMessage, and null", func(t *testing.T) {
		opts := InferOpts[map[string]any]{
			Opts: InferRequestOpts{
				URL:     "https://example.com/infer",
				AuthKey: "foo",
				Format:  InferFormatOpenAIChat,
			},
			Body: map[string]any{"prompt": "hello"},
		}

		t.Run("string", func(t *testing.T) {
			ctx := newInferRawReplayContext(t, "json-string", []byte(`{"data":"hello"}`))
			resp, err := Infer[map[string]any, string](ctx, "json-string", opts)
			require.NoError(t, err)
			require.Equal(t, "hello", resp)
		})

		t.Run("bytes", func(t *testing.T) {
			ctx := newInferRawReplayContext(t, "json-bytes", []byte(`{"data":"aGVsbG8="}`))
			resp, err := Infer[map[string]any, []byte](ctx, "json-bytes", opts)
			require.NoError(t, err)
			require.Equal(t, []byte("hello"), resp)
		})

		t.Run("raw_message", func(t *testing.T) {
			raw := []byte(`{"text":"hello","count":2}`)
			ctx := newInferRawReplayContext(t, "json-raw", []byte(`{"data":{"text":"hello","count":2}}`))
			resp, err := Infer[map[string]any, json.RawMessage](ctx, "json-raw", opts)
			require.NoError(t, err)
			require.Equal(t, json.RawMessage(raw), resp)
		})

		t.Run("null_string", func(t *testing.T) {
			ctx := newInferRawReplayContext(t, "null-string", []byte(`{"data":null}`))
			resp, err := Infer[map[string]any, string](ctx, "null-string", opts)
			require.NoError(t, err)
			require.Empty(t, resp)
		})

		t.Run("null_bytes", func(t *testing.T) {
			ctx := newInferRawReplayContext(t, "null-bytes", []byte(`{"data":null}`))
			resp, err := Infer[map[string]any, []byte](ctx, "null-bytes", opts)
			require.NoError(t, err)
			require.Nil(t, resp)
		})

		t.Run("null_struct_pointer", func(t *testing.T) {
			ctx := newInferRawReplayContext(t, "null-pointer", []byte(`{"data":null}`))
			resp, err := Infer[map[string]any, *inferTestResponse](ctx, "null-pointer", opts)
			require.NoError(t, err)
			require.Equal(t, &inferTestResponse{}, resp)
		})
	})

	t.Run("unmarshals step error data on replay", func(t *testing.T) {
		raw := []byte(`{"error":{"name":"InferenceError","message":"rate limited","data":{"text":"partial","count":1}}}`)
		opts := InferOpts[map[string]any]{
			Opts: InferRequestOpts{
				URL:     "https://example.com/infer",
				AuthKey: "foo",
				Format:  InferFormatOpenAIChat,
			},
			Body: map[string]any{"prompt": "hello"},
		}

		t.Run("struct_value", func(t *testing.T) {
			ctx := newInferRawReplayContext(t, "error-struct", raw)
			resp, err := Infer[map[string]any, inferTestResponse](ctx, "error-struct", opts)

			var stepErr sdkerrors.StepError
			require.ErrorAs(t, err, &stepErr)
			require.Equal(t, "InferenceError", stepErr.Name)
			require.Equal(t, "rate limited", stepErr.Message)
			require.Equal(t, inferTestResponse{Text: "partial", Count: 1}, resp)
		})

		t.Run("raw_message", func(t *testing.T) {
			ctx := newInferRawReplayContext(t, "error-raw", raw)
			resp, err := Infer[map[string]any, json.RawMessage](ctx, "error-raw", opts)

			var stepErr sdkerrors.StepError
			require.ErrorAs(t, err, &stepErr)
			require.Equal(t, json.RawMessage(`{"text":"partial","count":1}`), resp)
		})
	})
}

func newInferReplayContext(t *testing.T, stepID string, data any) context.Context {
	t.Helper()

	wrapped, err := json.Marshal(map[string]any{"data": data})
	require.NoError(t, err)

	return newInferRawReplayContext(t, stepID, wrapped)
}

func newInferRawReplayContext(t *testing.T, stepID string, raw []byte) context.Context {
	t.Helper()

	op := sdkrequest.UnhashedOp{
		Op: enums.OpcodeAIGateway,
		ID: stepID,
	}
	req := &sdkrequest.Request{
		Steps: map[string]json.RawMessage{
			op.MustHash(): raw,
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	mw := middleware.New()
	mgr := sdkrequest.NewManager(sdkrequest.Opts{
		Middleware: mw,
		Cancel:     cancel,
		Request:    req,
		Mode:       sdkrequest.StepModeYield,
	})

	return sdkrequest.SetManager(ctx, mgr)
}
