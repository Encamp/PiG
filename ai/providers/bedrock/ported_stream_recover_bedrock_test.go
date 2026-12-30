//go:build !pig_strip_bedrock_converse_stream

package bedrock

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Pi-in-Go/PiG/ai"
	"github.com/Pi-in-Go/PiG/third_party/awssdk/service/bedrockruntime"
	"github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream"
)

func bedrockStreamPanicTranscript() ai.TranscriptContext {
	return ai.NormalizeContext(ai.Context{Messages: []ai.Message{ai.UserMessage{Content: ai.UserText("hi"), Timestamp: 1}}})
}

func drainBedrockPanicStream(t *testing.T, stream *ai.AssistantMessageEventStream) ([]ai.ErrorEvent, *ai.AssistantMessage) {
	t.Helper()
	type drained struct {
		errors []ai.ErrorEvent
		result *ai.AssistantMessage
	}
	done := make(chan drained, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	go func() {
		var seen []ai.ErrorEvent
		for event := range stream.Events(ctx) {
			if failure, ok := event.(ai.ErrorEvent); ok {
				seen = append(seen, failure)
			}
		}
		done <- drained{errors: seen, result: stream.Result()}
	}()
	select {
	case out := <-done:
		return out.errors, out.result
	case <-ctx.Done():
		t.Fatal("stream did not end after the panic")
		return nil, nil
	}
}

// TestBedrockStreamDecoderPanicEndsStream panics inside Bedrock's stream goroutine, at its second event, and requires the stream to end with one error event that names the provider and the panic.
func TestBedrockStreamDecoderPanicEndsStream(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		encoder := eventstream.NewEncoder()
		for _, event := range []struct {
			name string
			body any
		}{
			{"messageStart", map[string]any{"role": "assistant"}},
			{"contentBlockDelta", map[string]any{"contentBlockIndex": 0, "delta": map[string]any{"text": "hello"}}},
			{"contentBlockStop", map[string]any{"contentBlockIndex": 0}},
			{"messageStop", map[string]any{"stopReason": "end_turn"}},
			{"metadata", map[string]any{"usage": map[string]any{"inputTokens": 1, "outputTokens": 1, "totalTokens": 2}, "metrics": map[string]any{"latencyMs": 1}}},
		} {
			raw, err := json.Marshal(event.body)
			if err != nil {
				t.Error(err)
				return
			}
			headers := eventstream.Headers{}
			headers.Set(":message-type", eventstream.StringValue("event"))
			headers.Set(":event-type", eventstream.StringValue(event.name))
			headers.Set(":content-type", eventstream.StringValue("application/json"))
			if err := encoder.Encode(w, eventstream.Message{Headers: headers, Payload: raw}); err != nil {
				t.Error(err)
				return
			}
		}
	}))
	t.Cleanup(server.Close)
	var events atomic.Int32
	hook := func(context.Context, any, *ai.Model) error {
		if events.Add(1) == 2 {
			panic("synthetic decoder fault")
		}
		return nil
	}
	provider := NewBedrockProvider("anthropic.claude-test", server.URL)
	stream, err := provider.Stream(t.Context(), bedrockStreamPanicTranscript(), ai.StreamOptions{OnProviderStreamEvent: hook, Env: ai.ProviderEnv{"AWS_BEDROCK_SKIP_AUTH": "1", "AWS_REGION": "us-east-1"}})
	if err != nil {
		t.Fatal(err)
	}
	failures, result := drainBedrockPanicStream(t, stream)
	const want = "provider amazon-bedrock goroutine panicked: synthetic decoder fault"
	if len(failures) != 1 || failures[0].Reason != ai.StopReasonError || failures[0].Error.ErrorMessage != want {
		t.Fatalf("error events = %#v, want one with %q", failures, want)
	}
	if failures[0].Error.API != ai.APIBedrockConverseStream || failures[0].Error.Provider != "amazon-bedrock" {
		t.Fatalf("error identity = %q/%q", failures[0].Error.API, failures[0].Error.Provider)
	}
	if result == nil || result.StopReason != ai.StopReasonError || result.ErrorMessage != want {
		t.Fatalf("result = %#v, want the panic error", result)
	}
}

func TestBedrockRequestPanicEndsStream(t *testing.T) {
	isolateBedrockConfig(t)
	provider := NewBedrockProvider("custom-model", "https://example.invalid")
	provider.converseStream = func(context.Context, *bedrockruntime.ConverseStreamInput, ...func(*bedrockruntime.Options)) (*bedrockruntime.ConverseStreamOutput, error) {
		panic("request fault")
	}
	stream, err := provider.Stream(t.Context(), bedrockStreamPanicTranscript(), ai.StreamOptions{Env: ai.ProviderEnv{"AWS_BEDROCK_SKIP_AUTH": "1", "AWS_REGION": "us-east-1"}})
	if err != nil {
		t.Fatal(err)
	}
	failures, result := drainBedrockPanicStream(t, stream)
	if len(failures) != 1 || result.ErrorMessage != "provider amazon-bedrock goroutine panicked: request fault" {
		t.Fatalf("terminal = %#v, errors = %#v", result, failures)
	}
}

type panickingRequestBody struct{ io.Reader }

func (panickingRequestBody) Close() error { panic("async close fault") }

// The SDK can return and the parser can publish deltas before the transport
// finishes writing the request. Its Close goroutine cannot read the partial.
func TestBedrockAsyncClosePanicDuringDeltas(t *testing.T) {
	builder := ai.NewObservedProviderBuilder(t.Context(), ai.APIBedrockConverseStream, "amazon-bedrock", "model")
	tap := newBedrockBodyTap(builder, func() {})
	wrote := make(chan struct{})
	body := &bedrockRequestBody{ReadCloser: panickingRequestBody{}, wrote: wrote, done: t.Context().Done(), failStream: tap.failStream}
	if err := body.Close(); err != nil {
		t.Fatal(err)
	}
	index := builder.TextBlockStart()
	close(wrote)
	for range 12 {
		builder.TextBlockDelta(index, "synthetic")
	}
	failures, result := drainBedrockPanicStream(t, builder.Stream())
	if len(failures) != 1 || result.StopReason != ai.StopReasonError || result.ErrorMessage != "provider amazon-bedrock goroutine panicked: async close fault" {
		t.Fatalf("terminal = %#v, errors = %#v", result, failures)
	}
	if result.API != ai.APIBedrockConverseStream || result.Provider != "amazon-bedrock" || result.Model != "model" || len(result.Content) != 0 {
		t.Fatalf("expected stream identity without the producer's partial, got %#v", result)
	}
}

func TestBedrockAsyncClosePanicCancelsBlockedRequest(t *testing.T) {
	isolateBedrockConfig(t)
	provider := NewBedrockProvider("custom-model", "https://example.invalid")
	returned := make(chan struct{})
	provider.converseStream = func(ctx context.Context, _ *bedrockruntime.ConverseStreamInput, opts ...func(*bedrockruntime.Options)) (*bedrockruntime.ConverseStreamOutput, error) {
		cfg := bedrockruntime.Options{}
		opts[0](&cfg)
		tap := cfg.HTTPClient.(*bedrockBodyTap)
		wrote := make(chan struct{})
		body := &bedrockRequestBody{ReadCloser: panickingRequestBody{}, wrote: wrote, done: ctx.Done(), failStream: tap.failStream}
		_ = body.Close()
		close(wrote)
		<-ctx.Done()
		close(returned)
		return nil, ctx.Err()
	}
	stream, err := provider.Stream(t.Context(), bedrockStreamPanicTranscript(), ai.StreamOptions{Env: ai.ProviderEnv{"AWS_BEDROCK_SKIP_AUTH": "1", "AWS_REGION": "us-east-1"}})
	if err != nil {
		t.Fatal(err)
	}
	failures, result := drainBedrockPanicStream(t, stream)
	if len(failures) != 1 || result.ErrorMessage != "provider amazon-bedrock goroutine panicked: async close fault" {
		t.Fatalf("terminal=%#v errors=%#v", result, failures)
	}
	select {
	case <-returned:
	case <-time.After(3 * time.Second):
		t.Fatal("request still waiting after Close panic")
	}
}
