// Copyright (c) Microsoft. All rights reserved.

package anthropicprovider_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/microsoft/agent-framework-go/agent"
	"github.com/microsoft/agent-framework-go/agent/harness/toolautocall"
	"github.com/microsoft/agent-framework-go/message"
	"github.com/microsoft/agent-framework-go/provider/anthropicprovider"
	"github.com/microsoft/agent-framework-go/tool"
	"github.com/microsoft/agent-framework-go/tool/functool"
	"github.com/microsoft/agent-framework-go/tool/hostedtool"
)

func TestDeclarationOnlyToolsAreAdvertised(t *testing.T) {
	requests := make(chan []string, 1)
	var requestCount atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requestCount.Add(1) != 1 {
			t.Error("declaration-only call caused another provider request")
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		var body struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		var names []string
		for _, declaration := range body.Tools {
			names = append(names, declaration.Name)
		}
		requests <- names
		w.Header().Set("Content-Type", "application/json")
		if _, err := io.WriteString(w, `{"id":"msg-test","type":"message","role":"assistant","model":"test-model","content":[{"type":"tool_use","id":"frontend-call","name":"frontend","input":{}}],"stop_reason":"tool_use","usage":{"input_tokens":1,"output_tokens":1}}`); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	a := anthropicprovider.NewAgent(anthropic.NewClient(option.WithAPIKey("test"), option.WithBaseURL(server.URL)), anthropicprovider.AgentConfig{Model: "test-model"})
	fn := functool.MustNew(functool.Config{Name: "frontend"}, func(context.Context, struct{}) (string, error) {
		t.Error("declaration-only tool was invoked")
		return "", nil
	})
	response, err := a.RunText(t.Context(), "hello", agent.WithTool(struct{ tool.SchemaTool }{fn})).Collect()
	if err != nil {
		t.Fatal(err)
	}
	if names := <-requests; !slices.Equal(names, []string{"frontend"}) {
		t.Fatalf("wire tools=%v, want frontend", names)
	}
	var call *message.FunctionCallContent
	for content := range response.Contents() {
		if functionCall, ok := content.(*message.FunctionCallContent); ok {
			call = functionCall
		}
	}
	if call == nil || call.Name != "frontend" || call.CallID != "frontend-call" || call.InformationalOnly {
		t.Fatalf("returned call=%+v, want an unexecuted frontend call", call)
	}
}

// testOutput is the structured type used across structured output tests.
type testOutput struct {
	Name string `json:"name"`
	Age  int    `json:"age"`
}

func TestToolCallsWithServiceIDDoNotClaimStoredHistory(t *testing.T) {
	requests := make(chan []byte, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		requests <- body
		w.Header().Set("Content-Type", "application/json")
		if len(requests) == 1 {
			_, _ = io.WriteString(w, `{"id":"msg_call","type":"message","role":"assistant","model":"test-model","content":[{"type":"tool_use","id":"call_1","name":"lookup","input":{}}],"stop_reason":"tool_use","usage":{"input_tokens":1,"output_tokens":1}}`)
		} else {
			_, _ = io.WriteString(w, minimalMessageResponse("done"))
		}
	}))
	defer server.Close()
	a := anthropicprovider.NewAgent(anthropic.NewClient(option.WithAPIKey("test"), option.WithBaseURL(server.URL)), anthropicprovider.AgentConfig{Model: "test-model"})
	fn := functool.MustNew(functool.Config{Name: "lookup"}, func(context.Context, struct{}) (string, error) { return "found", nil })
	session, err := a.CreateSession(t.Context(), agent.WithServiceID("thread-1"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = a.RunText(t.Context(), "lookup order", agent.WithSession(session), agent.WithTool(fn)).Collect()
	if err == nil || !strings.Contains(err.Error(), "did not return a valid conversation ID") {
		t.Fatalf("error = %v, want missing conversation ID", err)
	}
	if len(requests) != 2 {
		t.Fatalf("requests = %d, want 2", len(requests))
	}
	<-requests
	var followup struct {
		Messages []struct {
			Role    string `json:"role"`
			Content []struct {
				Type      string `json:"type"`
				ID        string `json:"id"`
				ToolUseID string `json:"tool_use_id"`
			} `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(<-requests, &followup); err != nil {
		t.Fatal(err)
	}
	roles := make([]string, len(followup.Messages))
	for i, m := range followup.Messages {
		roles[i] = m.Role
	}
	if !slices.Equal(roles, []string{"user", "assistant", "user"}) ||
		len(followup.Messages[1].Content) != 1 || followup.Messages[1].Content[0].ID != "call_1" ||
		len(followup.Messages[2].Content) != 1 || followup.Messages[2].Content[0].ToolUseID != "call_1" {
		t.Fatalf("stateless follow-up omitted the user/call/result exchange: %+v", followup.Messages)
	}
	if session.ServiceID() != "thread-1" {
		t.Errorf("failed run changed session ID to %q", session.ServiceID())
	}
}

func TestAgent_UnsupportedMessageRoleReturnsError(t *testing.T) {
	a := anthropicprovider.NewAgent(
		anthropic.NewClient(option.WithAPIKey("test")),
		anthropicprovider.AgentConfig{
			Model: "test-model",
		},
	)
	_, err := a.Run(t.Context(), []*message.Message{{Role: message.Role("custom")}}).Collect()
	if err == nil || !strings.Contains(err.Error(), "unsupported message role") {
		t.Fatalf("Run() error = %v, want unsupported message role", err)
	}
}

func newTestClient(t *testing.T, server *httptest.Server) *agent.Agent {
	t.Helper()
	return anthropicprovider.NewAgent(
		anthropic.NewClient(
			option.WithBaseURL(server.URL),
			option.WithAPIKey("test"),
		),
		anthropicprovider.AgentConfig{
			Model: "claude-3-5-sonnet-20241022",
			ToolAutoCall: &toolautocall.Config{
				MaximumIterationsPerRequest: new(0),
			},
		},
	)
}

// nestedKey traverses a decoded JSON map following the given path of keys and
// returns the terminal value and whether it was found.
func nestedKey(m map[string]any, keys ...string) (any, bool) {
	var cur any = m
	for _, k := range keys {
		mm, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		cur, ok = mm[k]
		if !ok {
			return nil, false
		}
	}
	return cur, true
}

// assertOutputConfigFormat checks that the captured request body has an
// output_config.format block of type "json_schema" and, when wantSchema is
// true, that a "schema" field is also present and non-nil.
func assertOutputConfigFormat(t *testing.T, body []byte, wantSchema bool) {
	t.Helper()
	var req map[string]any
	if err := json.Unmarshal(body, &req); err != nil {
		t.Fatalf("unmarshal request body: %v", err)
	}

	fmtType, ok := nestedKey(req, "output_config", "format", "type")
	if !ok {
		t.Error("request missing output_config.format.type")
	} else if fmtType != "json_schema" {
		t.Errorf("output_config.format.type = %q, want %q", fmtType, "json_schema")
	}

	if wantSchema {
		schema, ok := nestedKey(req, "output_config", "format", "schema")
		if !ok {
			t.Error("request missing output_config.format.schema")
		} else if schema == nil {
			t.Error("output_config.format.schema is nil, want non-nil schema")
		}
	}
}

// minimalMessageResponse returns a non-streaming Anthropic messages JSON
// response whose single text block contains the given JSON payload.
func minimalMessageResponse(payload string) string {
	resp := map[string]any{
		"id":            "msg_01XFDUDYJgAACzvnptvVoYEL",
		"type":          "message",
		"role":          "assistant",
		"model":         "claude-3-5-sonnet-20241022",
		"stop_reason":   "end_turn",
		"stop_sequence": nil,
		"content": []any{
			map[string]any{"type": "text", "text": payload},
		},
		"usage": map[string]any{
			"input_tokens":  10,
			"output_tokens": 5,
		},
	}
	b, _ := json.Marshal(resp)
	return string(b)
}

// TestStreamingUsage_DoesNotDoubleCountOutputTokens verifies that streaming
// usage reports the final cumulative output token count from message_delta,
// rather than summing it with the placeholder output count from message_start.
func TestStreamingUsage_DoesNotDoubleCountOutputTokens(t *testing.T) {
	output := "" +
		"event: message_start\n" +
		`data: {"type":"message_start","message":{"id":"m1","type":"message","role":"assistant","content":[],"model":"claude-3-5-sonnet-20241022","stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":10,"output_tokens":1,"cache_creation_input_tokens":3,"cache_read_input_tokens":7,"output_tokens_details":{"thinking_tokens":1}}}}` + "\n\n" +
		"event: content_block_start\n" +
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n" +
		"event: content_block_delta\n" +
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}` + "\n\n" +
		"event: content_block_stop\n" +
		`data: {"type":"content_block_stop","index":0}` + "\n\n" +
		"event: message_delta\n" +
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":5,"output_tokens_details":{"thinking_tokens":3}}}` + "\n\n" +
		"event: message_stop\n" +
		`data: {"type":"message_stop"}` + "\n\n"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, output)
	}))
	defer server.Close()

	resp, err := newTestClient(t, server).RunText(t.Context(), "hi", agent.Stream(true)).Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var usage *message.UsageContent
	for _, msg := range resp.Messages {
		for _, c := range msg.Contents {
			if uc, ok := c.(*message.UsageContent); ok {
				usage = uc
			}
		}
	}
	if usage == nil {
		t.Fatal("expected UsageContent, got none")
	}
	if usage.Details.OutputTokenCount != 5 {
		t.Errorf("OutputTokenCount = %d, want 5 (message_delta final count, not 1+5)", usage.Details.OutputTokenCount)
	}
	if usage.Details.ReasoningTokenCount != 3 {
		t.Errorf("ReasoningTokenCount = %d, want 3", usage.Details.ReasoningTokenCount)
	}
	if usage.Details.InputTokenCount != 20 {
		t.Errorf("InputTokenCount = %d, want 20 (uncached + cache creation + cache read)", usage.Details.InputTokenCount)
	}
	if usage.Details.TotalTokenCount != 25 {
		t.Errorf("TotalTokenCount = %d, want 25", usage.Details.TotalTokenCount)
	}
	if usage.Details.CachedInputTokenCount != 7 {
		t.Errorf("CachedInputTokenCount = %d, want 7", usage.Details.CachedInputTokenCount)
	}
	if got := usage.Details.AdditionalCounts["cache_creation_input_tokens"]; got != 3 {
		t.Errorf("cache_creation_input_tokens = %d, want 3", got)
	}
}

func TestStreamingUsage_UsesAccumulatedCounters(t *testing.T) {
	for _, tc := range []struct {
		name   string
		deltas []string
		want   message.UsageDetails
	}{
		{
			name:   "omitted fields",
			deltas: []string{`{"output_tokens":5}`},
			want: message.UsageDetails{
				InputTokenCount: 20, OutputTokenCount: 5, TotalTokenCount: 25, CachedInputTokenCount: 7, ReasoningTokenCount: 1,
				AdditionalCounts: map[string]int64{"cache_creation_input_tokens": 3, "web_fetch_requests": 2, "web_search_requests": 3},
			},
		},
		{
			name:   "updated fields",
			deltas: []string{`{"input_tokens":20,"cache_creation_input_tokens":4,"cache_read_input_tokens":8,"output_tokens":5,"output_tokens_details":{"thinking_tokens":2},"server_tool_use":{"web_fetch_requests":5,"web_search_requests":6}}`},
			want: message.UsageDetails{
				InputTokenCount: 32, OutputTokenCount: 5, TotalTokenCount: 37, CachedInputTokenCount: 8, ReasoningTokenCount: 2,
				AdditionalCounts: map[string]int64{"cache_creation_input_tokens": 4, "web_fetch_requests": 5, "web_search_requests": 6},
			},
		},
		{
			name:   "explicit zero",
			deltas: []string{`{"input_tokens":0,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":0,"output_tokens_details":{"thinking_tokens":0},"server_tool_use":{"web_fetch_requests":0,"web_search_requests":0}}`},
			want:   message.UsageDetails{},
		},
		{
			name: "multiple cumulative deltas",
			deltas: []string{
				`{"input_tokens":12,"cache_creation_input_tokens":2,"cache_read_input_tokens":4,"output_tokens":2,"output_tokens_details":{"thinking_tokens":0},"server_tool_use":{"web_fetch_requests":5,"web_search_requests":6}}`,
				`{"output_tokens":5}`,
			},
			want: message.UsageDetails{
				InputTokenCount: 18, OutputTokenCount: 5, TotalTokenCount: 23, CachedInputTokenCount: 4,
				AdditionalCounts: map[string]int64{"cache_creation_input_tokens": 2, "web_fetch_requests": 5, "web_search_requests": 6},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var output strings.Builder
			output.WriteString("event: message_start\n")
			output.WriteString(`data: {"type":"message_start","message":{"id":"msg-test","type":"message","role":"assistant","content":[],"model":"test-model","usage":{"input_tokens":10,"output_tokens":1,"cache_creation_input_tokens":3,"cache_read_input_tokens":7,"output_tokens_details":{"thinking_tokens":1},"server_tool_use":{"web_fetch_requests":2,"web_search_requests":3}}}}` + "\n\n")
			for _, delta := range tc.deltas {
				fmt.Fprintf(&output, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\",\"stop_sequence\":null},\"usage\":%s}\n\n", delta)
			}
			output.WriteString("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				if _, err := io.WriteString(w, output.String()); err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()
			response, err := newTestClient(t, server).RunText(t.Context(), "hello", agent.Stream(true)).Collect()
			if err != nil {
				t.Fatal(err)
			}
			if got := response.Usage(); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("usage=%+v, want %+v", got, tc.want)
			}
		})
	}
}

// minimalStreamingResponse returns an SSE stream that delivers payload as a
// single text delta.
func minimalStreamingResponse(payload string) string {
	payloadJSON, _ := json.Marshal(payload)
	return "" +
		"event: message_start\n" +
		`data: {"type":"message_start","message":{"id":"msg_stream01","type":"message","role":"assistant","content":[],"model":"claude-3-5-sonnet-20241022","stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":10,"output_tokens":1}}}` + "\n\n" +
		"event: content_block_start\n" +
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n" +
		"event: content_block_delta\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":" + string(payloadJSON) + "}}\n\n" +
		"event: content_block_stop\n" +
		`data: {"type":"content_block_stop","index":0}` + "\n\n" +
		"event: message_delta\n" +
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":5}}` + "\n\n" +
		"event: message_stop\n" +
		`data: {"type":"message_stop"}` + "\n\n"
}

func streamingToolCallResponse(events string) string {
	return "" +
		"event: message_start\n" +
		`data: {"type":"message_start","message":{"id":"msg_tool01","type":"message","role":"assistant","content":[],"model":"claude-3-5-sonnet-20241022","stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":10,"output_tokens":1}}}` + "\n\n" +
		events +
		"event: message_delta\n" +
		`data: {"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":5}}` + "\n\n" +
		"event: message_stop\n" +
		`data: {"type":"message_stop"}` + "\n\n"
}

func streamingToolStart(index int, callID, name string) string {
	return "event: content_block_start\n" +
		fmt.Sprintf(`data: {"type":"content_block_start","index":%d,"content_block":{"type":"tool_use","id":%q,"name":%q,"input":{}}}`, index, callID, name) + "\n\n"
}

func streamingToolDelta(index int, partialJSON string) string {
	partial, _ := json.Marshal(partialJSON)
	return "event: content_block_delta\n" +
		fmt.Sprintf(`data: {"type":"content_block_delta","index":%d,"delta":{"type":"input_json_delta","partial_json":%s}}`, index, partial) + "\n\n"
}

func streamingToolStop(index int) string {
	return "event: content_block_stop\n" +
		fmt.Sprintf(`data: {"type":"content_block_stop","index":%d}`, index) + "\n\n"
}

func collectStreamingToolCalls(t *testing.T, events string) []*message.FunctionCallContent {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, streamingToolCallResponse(events))
	}))
	defer server.Close()

	resp, err := newTestClient(t, server).RunText(t.Context(), "call tools", agent.Stream(true)).Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var calls []*message.FunctionCallContent
	for content := range resp.Contents() {
		if call, ok := content.(*message.FunctionCallContent); ok {
			calls = append(calls, call)
		}
	}
	return calls
}

// finishReasonCases enumerates every Anthropic stop_reason the provider maps to
// a canonical FinishReason, exercising the unexported mapStopReason helper end
// to end through the public API.
var finishReasonCases = []struct {
	stopReason string
	want       string
}{
	{"end_turn", "stop"},
	{"stop_sequence", "stop"},
	{"pause_turn", "stop"},
	{"max_tokens", "length"},
	{"tool_use", "tool_calls"},
	{"refusal", "content_filter"},
	// Unmapped stop reasons pass through unchanged so newer Anthropic values
	// still reach the caller.
	{"model_context_window_exceeded", "model_context_window_exceeded"},
}

// TestNonStreamingFinishReason verifies the provider maps the Anthropic
// stop_reason on a non-streaming response to the canonical FinishReason.
func TestNonStreamingFinishReason(t *testing.T) {
	for _, tc := range finishReasonCases {
		t.Run(tc.stopReason, func(t *testing.T) {
			body := fmt.Sprintf(`{
				"id":"msg_finish",
				"type":"message",
				"role":"assistant",
				"model":"claude-3-5-sonnet-20241022",
				"stop_reason":%q,
				"stop_sequence":null,
				"content":[{"type":"text","text":"hello"}],
				"usage":{"input_tokens":10,"output_tokens":5}
			}`, tc.stopReason)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, body)
			}))
			defer server.Close()

			resp, err := newTestClient(t, server).RunText(t.Context(), "hi").Collect()
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if resp.FinishReason != tc.want {
				t.Errorf("FinishReason = %q, want %q", resp.FinishReason, tc.want)
			}
		})
	}
}

// TestStreamingFinishReason verifies the provider captures the stop_reason from
// the streaming message_delta event and reports it as the canonical
// FinishReason on the collected response.
func TestStreamingFinishReason(t *testing.T) {
	for _, tc := range finishReasonCases {
		t.Run(tc.stopReason, func(t *testing.T) {
			stream := "" +
				"event: message_start\n" +
				`data: {"type":"message_start","message":{"id":"msg_stream_finish","type":"message","role":"assistant","content":[],"model":"claude-3-5-sonnet-20241022","stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":10,"output_tokens":1}}}` + "\n\n" +
				"event: content_block_start\n" +
				`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n" +
				"event: content_block_delta\n" +
				`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"partial"}}` + "\n\n" +
				"event: content_block_stop\n" +
				`data: {"type":"content_block_stop","index":0}` + "\n\n" +
				"event: message_delta\n" +
				fmt.Sprintf(`data: {"type":"message_delta","delta":{"stop_reason":%q,"stop_sequence":null},"usage":{"output_tokens":5}}`, tc.stopReason) + "\n\n" +
				"event: message_stop\n" +
				`data: {"type":"message_stop"}` + "\n\n"

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, stream)
			}))
			defer server.Close()

			resp, err := newTestClient(t, server).RunText(t.Context(), "hi", agent.Stream(true)).Collect()
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if resp.FinishReason != tc.want {
				t.Errorf("FinishReason = %q, want %q", resp.FinishReason, tc.want)
			}
		})
	}
}

// TestStreamingFinishReasonNotClobbered verifies that once a non-empty
// stop_reason has been captured from a message_delta, a later message_delta
// carrying an empty stop_reason does not overwrite it. This exercises the guard
// in the streaming path that skips empty stop_reason chunks.
func TestStreamingFinishReasonNotClobbered(t *testing.T) {
	stream := "" +
		"event: message_start\n" +
		`data: {"type":"message_start","message":{"id":"msg_stream_finish","type":"message","role":"assistant","content":[],"model":"claude-3-5-sonnet-20241022","stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":10,"output_tokens":1}}}` + "\n\n" +
		"event: content_block_start\n" +
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n" +
		"event: content_block_delta\n" +
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"partial"}}` + "\n\n" +
		"event: content_block_stop\n" +
		`data: {"type":"content_block_stop","index":0}` + "\n\n" +
		"event: message_delta\n" +
		`data: {"type":"message_delta","delta":{"stop_reason":"max_tokens","stop_sequence":null},"usage":{"output_tokens":5}}` + "\n\n" +
		"event: message_delta\n" +
		`data: {"type":"message_delta","delta":{"stop_reason":null,"stop_sequence":null},"usage":{"output_tokens":1}}` + "\n\n" +
		"event: message_stop\n" +
		`data: {"type":"message_stop"}` + "\n\n"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, stream)
	}))
	defer server.Close()

	resp, err := newTestClient(t, server).RunText(t.Context(), "hi", agent.Stream(true)).Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.FinishReason != "length" {
		t.Errorf("FinishReason = %q, want %q", resp.FinishReason, "length")
	}
}

func TestConfigInstructions(t *testing.T) {
	bodyCh := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		bodyCh <- body
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, minimalMessageResponse("ok"))
	}))
	defer server.Close()

	a := anthropicprovider.NewAgent(
		anthropic.NewClient(
			option.WithBaseURL(server.URL),
			option.WithAPIKey("test"),
		),
		anthropicprovider.AgentConfig{
			Model:        "claude-3-5-sonnet-20241022",
			Instructions: "You are helpful.",
		},
	)

	if _, err := a.RunText(t.Context(), "hi").Collect(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var req map[string]any
	if err := json.Unmarshal(<-bodyCh, &req); err != nil {
		t.Fatalf("unmarshal request body: %v", err)
	}
	system, ok := req["system"].([]any)
	if !ok || len(system) != 1 {
		t.Fatalf("system = %#v, want one text block", req["system"])
	}
	block, _ := system[0].(map[string]any)
	if block["text"] != "You are helpful." {
		t.Fatalf("system text = %q, want %q", block["text"], "You are helpful.")
	}
	messages, _ := req["messages"].([]any)
	if len(messages) != 1 {
		t.Fatalf("messages length = %d, want 1", len(messages))
	}
}

func TestAgentConfigWithToolsAssignsTools(t *testing.T) {
	fn := functool.MustNew(functool.Config{Name: "TestFunction", Description: "A test function"},
		func(context.Context, struct{}) (string, error) { return "test result", nil })
	a, request := captureAgentConfigRequest(t, anthropicprovider.AgentConfig{
		Model:  "test-model",
		Config: agent.Config{Name: "Test Agent", Tools: []tool.Tool{fn}},
	})
	if a.Name() != "Test Agent" {
		t.Fatalf("Name = %q, want Test Agent", a.Name())
	}
	if _, ok := request["system"]; ok {
		t.Fatalf("unexpected instructions: %#v", request["system"])
	}
	tools, ok := request["tools"].([]any)
	if !ok || len(tools) != 1 || tools[0].(map[string]any)["name"] != "TestFunction" {
		t.Fatalf("tools = %#v, want TestFunction", request["tools"])
	}
}

func TestAgentConfigWithToolsAndInstructionsAssignsBoth(t *testing.T) {
	fn := functool.MustNew(functool.Config{Name: "TestFunction", Description: "A test function"},
		func(context.Context, struct{}) (string, error) { return "test result", nil })
	a, request := captureAgentConfigRequest(t, anthropicprovider.AgentConfig{
		Model:        "test-model",
		Instructions: "Test instructions",
		Config:       agent.Config{Name: "Test Agent", Tools: []tool.Tool{fn}},
	})
	if a.Name() != "Test Agent" {
		t.Fatalf("Name = %q, want Test Agent", a.Name())
	}
	system, ok := request["system"].([]any)
	if !ok || len(system) != 1 || system[0].(map[string]any)["text"] != "Test instructions" {
		t.Fatalf("system = %#v, want Test instructions", request["system"])
	}
	tools, ok := request["tools"].([]any)
	if !ok || len(tools) != 1 || tools[0].(map[string]any)["name"] != "TestFunction" {
		t.Fatalf("tools = %#v, want TestFunction", request["tools"])
	}
}

func TestAgentConfigWithoutInstructionsDoesNotSetSystem(t *testing.T) {
	a, request := captureAgentConfigRequest(t, anthropicprovider.AgentConfig{
		Model:  "test-model",
		Config: agent.Config{Name: "Test Agent"},
	})
	if a.Name() != "Test Agent" {
		t.Fatalf("Name = %q, want Test Agent", a.Name())
	}
	if _, ok := request["system"]; ok {
		t.Fatalf("unexpected instructions: %#v", request["system"])
	}
}

func TestAgentConfigWithWhitespaceInstructionsDoesNotSetSystem(t *testing.T) {
	a, request := captureAgentConfigRequest(t, anthropicprovider.AgentConfig{
		Model:        "test-model",
		Instructions: "   ",
		Config:       agent.Config{Name: "Test Agent"},
	})
	if a.Name() != "Test Agent" {
		t.Fatalf("Name = %q, want Test Agent", a.Name())
	}
	if _, ok := request["system"]; ok {
		t.Fatalf("unexpected instructions: %#v", request["system"])
	}
}

func TestAgentConfigExplicitMaxTokensUsesProvidedValue(t *testing.T) {
	requests := make(chan map[string]any, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request map[string]any
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		requests <- request
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"type":"error","error":{"type":"invalid_request_error","message":"test"}}`)
	}))
	defer server.Close()
	a := anthropicprovider.NewAgent(anthropic.NewClient(
		option.WithBaseURL(server.URL), option.WithAPIKey("test-key"), option.WithMaxRetries(0),
	), anthropicprovider.AgentConfig{
		Model: "claude-haiku-4-5",
		Config: agent.Config{Name: "Test Agent", RunOptions: []agent.Option{
			anthropicprovider.MessageNewParams(anthropic.MessageNewParams{MaxTokens: 8192}),
		}},
	})
	session, err := a.CreateSession(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	_, err = a.RunText(t.Context(), "Test message", agent.WithSession(session)).Collect()
	var apiError *anthropic.Error
	if !errors.As(err, &apiError) || apiError.StatusCode != http.StatusBadRequest {
		t.Fatalf("error = %v, want HTTP 400", err)
	}
	select {
	case request := <-requests:
		if request["max_tokens"] != float64(8192) {
			t.Fatalf("max_tokens = %#v, want 8192", request["max_tokens"])
		}
	default:
		t.Fatal("no request captured")
	}
}

func TestMessageNewParamsToolsAreKeptAlongsideAgentTools(t *testing.T) {
	fn := functool.MustNew(functool.Config{Name: "TestFunction", Description: "A test function"},
		func(context.Context, struct{}) (string, error) { return "test result", nil })
	_, request := captureAgentConfigRequest(t, anthropicprovider.AgentConfig{
		Model: "test-model",
		Config: agent.Config{Tools: []tool.Tool{fn}, RunOptions: []agent.Option{
			anthropicprovider.MessageNewParams(anthropic.MessageNewParams{Tools: []anthropic.ToolUnionParam{
				{OfBashTool20250124: &anthropic.ToolBash20250124Param{}},
			}}),
		}},
	})
	tools, ok := request["tools"].([]any)
	if !ok || len(tools) != 2 {
		t.Fatalf("tools = %#v, want bash and TestFunction", request["tools"])
	}
	for i, want := range []string{"bash", "TestFunction"} {
		if got := tools[i].(map[string]any)["name"]; got != want {
			t.Errorf("tools[%d].name = %#v, want %q", i, got, want)
		}
	}
}

func captureAgentConfigRequest(t *testing.T, config anthropicprovider.AgentConfig) (*agent.Agent, map[string]any) {
	t.Helper()
	requests := make(chan map[string]any, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request map[string]any
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		requests <- request
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, minimalMessageResponse("test result"))
	}))
	defer server.Close()
	a := anthropicprovider.NewAgent(anthropic.NewClient(
		option.WithBaseURL(server.URL), option.WithAPIKey("test"), option.WithMaxRetries(0),
	), config)
	if _, err := a.RunText(t.Context(), "Test message").Collect(); err != nil {
		t.Fatal(err)
	}
	select {
	case request := <-requests:
		return a, request
	default:
		t.Fatal("no request captured")
		return nil, nil
	}
}

func TestTextCitationsBecomeAnnotations(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"id":"msg_citations",
			"type":"message",
			"role":"assistant",
			"model":"claude-3-5-sonnet-20241022",
			"stop_reason":"end_turn",
			"stop_sequence":null,
			"content":[{
				"type":"text",
				"text":"The answer cites the docs.",
				"citations":[{
					"type":"web_search_result_location",
					"cited_text":"source excerpt",
					"encrypted_index":"enc_123",
					"title":"Example Source",
					"url":"https://example.com/source"
				}]
			}],
			"usage":{"input_tokens":10,"output_tokens":5}
		}`)
	}))
	defer server.Close()

	a := newTestClient(t, server)
	resp, err := a.RunText(t.Context(), "cite something").Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var text *message.TextContent
	for content := range resp.Contents() {
		if tc, ok := content.(*message.TextContent); ok {
			text = tc
			break
		}
	}
	if text == nil {
		t.Fatal("expected text content")
	}
	if len(text.Annotations) != 1 {
		t.Fatalf("annotations length = %d, want 1", len(text.Annotations))
	}
	citation, ok := text.Annotations[0].(*message.CitationAnnotation)
	if !ok {
		t.Fatalf("annotation type = %T, want *message.CitationAnnotation", text.Annotations[0])
	}
	if citation.URL != "https://example.com/source" {
		t.Errorf("citation URL = %q, want %q", citation.URL, "https://example.com/source")
	}
	if citation.Title != "Example Source" {
		t.Errorf("citation Title = %q, want %q", citation.Title, "Example Source")
	}
	if citation.Snippet != "source excerpt" {
		t.Errorf("citation Snippet = %q, want %q", citation.Snippet, "source excerpt")
	}
	if citation.RawRepresentation == nil {
		t.Error("citation RawRepresentation is nil")
	}
}

func TestCharacterLocationCitationsBecomeAnnotatedRegions(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"id":"msg_char_citation",
			"type":"message",
			"role":"assistant",
			"model":"claude-3-5-sonnet-20241022",
			"stop_reason":"end_turn",
			"content":[{
				"type":"text",
				"text":"The answer cites a document.",
				"citations":[{
					"type":"char_location",
					"cited_text":"document excerpt",
					"document_index":0,
					"document_title":"Document",
					"start_char_index":4,
					"end_char_index":12
				}]
			}],
			"usage":{"input_tokens":10,"output_tokens":5}
		}`)
	}))
	defer server.Close()

	resp, err := newTestClient(t, server).RunText(t.Context(), "cite something").Collect()
	if err != nil {
		t.Fatal(err)
	}

	var citation *message.CitationAnnotation
	for content := range resp.Contents() {
		if text, ok := content.(*message.TextContent); ok && len(text.Annotations) > 0 {
			citation, _ = text.Annotations[0].(*message.CitationAnnotation)
		}
	}
	if citation == nil || len(citation.AnnotatedRegions) != 1 {
		t.Fatalf("citation = %#v", citation)
	}
	span, ok := citation.AnnotatedRegions[0].(*message.TextSpanAnnotatedRegion)
	if !ok || span.StartIndex == nil || *span.StartIndex != 4 || span.EndIndex == nil || *span.EndIndex != 12 {
		t.Fatalf("annotated region = %#v, want [4, 12)", citation.AnnotatedRegions[0])
	}
}

// citationRegionFromResponse runs the agent against a server returning a single
// text block whose citation is the given JSON object, then returns the decoded
// text-span region of that citation.
func citationRegionFromResponse(t *testing.T, citationJSON string) *message.TextSpanAnnotatedRegion {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"id":"msg_region_citation",
			"type":"message",
			"role":"assistant",
			"model":"claude-3-5-sonnet-20241022",
			"stop_reason":"end_turn",
			"content":[{
				"type":"text",
				"text":"The answer cites a document.",
				"citations":[`+citationJSON+`]
			}],
			"usage":{"input_tokens":10,"output_tokens":5}
		}`)
	}))
	defer server.Close()

	resp, err := newTestClient(t, server).RunText(t.Context(), "cite something").Collect()
	if err != nil {
		t.Fatal(err)
	}

	var citation *message.CitationAnnotation
	for content := range resp.Contents() {
		if text, ok := content.(*message.TextContent); ok && len(text.Annotations) > 0 {
			citation, _ = text.Annotations[0].(*message.CitationAnnotation)
		}
	}
	if citation == nil || len(citation.AnnotatedRegions) != 1 {
		t.Fatalf("citation = %#v", citation)
	}
	span, ok := citation.AnnotatedRegions[0].(*message.TextSpanAnnotatedRegion)
	if !ok {
		t.Fatalf("annotated region = %#v, want a text span", citation.AnnotatedRegions[0])
	}
	return span
}

// Page-location citations carry PDF page numbers rather than character offsets;
// they must still surface as a text-span region, matching the Python client.
func TestPageLocationCitationsBecomeAnnotatedRegions(t *testing.T) {
	span := citationRegionFromResponse(t, `{
		"type":"page_location",
		"cited_text":"page excerpt",
		"document_index":0,
		"document_title":"Document",
		"start_page_number":3,
		"end_page_number":5
	}`)
	if span.StartIndex == nil || *span.StartIndex != 3 || span.EndIndex == nil || *span.EndIndex != 5 {
		t.Fatalf("annotated region = %#v, want [3, 5)", span)
	}
}

// Content-block-location citations carry block indices; they must also surface
// as a text-span region.
func TestContentBlockLocationCitationsBecomeAnnotatedRegions(t *testing.T) {
	span := citationRegionFromResponse(t, `{
		"type":"content_block_location",
		"cited_text":"block excerpt",
		"document_index":0,
		"document_title":"Document",
		"start_block_index":1,
		"end_block_index":4
	}`)
	if span.StartIndex == nil || *span.StartIndex != 1 || span.EndIndex == nil || *span.EndIndex != 4 {
		t.Fatalf("annotated region = %#v, want [1, 4)", span)
	}
}

// search_result_location citations carry a block-index region and put their
// link in the source field (not url); both must be surfaced, matching Python.
func TestSearchResultLocationCitationsSurfaceRegionAndSource(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"id":"msg_search_citation",
			"type":"message",
			"role":"assistant",
			"model":"claude-3-5-sonnet-20241022",
			"stop_reason":"end_turn",
			"content":[{
				"type":"text",
				"text":"The answer cites a search result.",
				"citations":[{
					"type":"search_result_location",
					"cited_text":"search excerpt",
					"title":"Result",
					"source":"https://example.com/result",
					"start_block_index":1,
					"end_block_index":3
				}]
			}],
			"usage":{"input_tokens":10,"output_tokens":5}
		}`)
	}))
	defer server.Close()

	resp, err := newTestClient(t, server).RunText(t.Context(), "cite something").Collect()
	if err != nil {
		t.Fatal(err)
	}

	var citation *message.CitationAnnotation
	for content := range resp.Contents() {
		if text, ok := content.(*message.TextContent); ok && len(text.Annotations) > 0 {
			citation, _ = text.Annotations[0].(*message.CitationAnnotation)
		}
	}
	if citation == nil {
		t.Fatal("no citation annotation surfaced")
	}
	if citation.URL != "https://example.com/result" {
		t.Errorf("URL = %q, want the source link", citation.URL)
	}
	if len(citation.AnnotatedRegions) != 1 {
		t.Fatalf("regions = %#v, want one text-span region", citation.AnnotatedRegions)
	}
	span, ok := citation.AnnotatedRegions[0].(*message.TextSpanAnnotatedRegion)
	if !ok || span.StartIndex == nil || *span.StartIndex != 1 || span.EndIndex == nil || *span.EndIndex != 3 {
		t.Fatalf("annotated region = %#v, want [1, 3)", citation.AnnotatedRegions[0])
	}
}

func TestHostedServerToolContents(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"id":"msg_server_tools",
			"type":"message",
			"role":"assistant",
			"model":"claude-sonnet-4-5",
			"stop_reason":"end_turn",
			"content":[
				{"type":"server_tool_use","id":"srv_web","name":"web_search","input":{"query":"go sdk"}},
				{"type":"web_search_tool_result","tool_use_id":"srv_web","content":[{"type":"web_search_result","url":"https://example.com/doc.pdf","title":"Docs","encrypted_content":"encrypted","page_age":"today"}]},
				{"type":"server_tool_use","id":"srv_code","name":"code_execution","input":{"code":"print(1)"}},
				{"type":"code_execution_tool_result","tool_use_id":"srv_code","content":{"type":"code_execution_result","stdout":"1\n","stderr":"warning\n","return_code":0,"content":[{"type":"code_execution_output","file_id":"file_1"}]}},
				{"type":"container_upload","file_id":"file_2"}
			],
			"usage":{"input_tokens":10,"output_tokens":5,"server_tool_use":{"web_search_requests":1,"web_fetch_requests":2}}
		}`)
	}))
	defer server.Close()

	resp, err := newTestClient(t, server).RunText(t.Context(), "use hosted tools").Collect()
	if err != nil {
		t.Fatal(err)
	}

	var webCall *message.WebSearchToolCallContent
	var webResult *message.WebSearchToolResultContent
	var codeCall *message.CodeInterpreterToolCallContent
	var codeResult *message.CodeInterpreterToolResultContent
	var uploadedFile *message.HostedFileContent
	var usage *message.UsageContent
	for content := range resp.Contents() {
		switch content := content.(type) {
		case *message.WebSearchToolCallContent:
			webCall = content
		case *message.WebSearchToolResultContent:
			webResult = content
		case *message.CodeInterpreterToolCallContent:
			codeCall = content
		case *message.CodeInterpreterToolResultContent:
			codeResult = content
		case *message.HostedFileContent:
			uploadedFile = content
		case *message.UsageContent:
			usage = content
		}
	}

	if webCall == nil || webCall.CallID != "srv_web" || len(webCall.Queries) != 1 || webCall.Queries[0] != "go sdk" {
		t.Fatalf("web call = %#v", webCall)
	}
	if webResult == nil || webResult.CallID != webCall.CallID || len(webResult.Outputs) != 1 {
		t.Fatalf("web result = %#v", webResult)
	}
	webURI, ok := webResult.Outputs[0].(*message.URIContent)
	if !ok || webURI.URI != "https://example.com/doc.pdf" || webURI.MediaType != "application/pdf" {
		t.Fatalf("web output = %#v", webResult.Outputs[0])
	}
	if codeCall == nil || codeCall.CallID != "srv_code" || len(codeCall.Inputs) != 1 {
		t.Fatalf("code call = %#v", codeCall)
	}
	codeInput, ok := codeCall.Inputs[0].(*message.DataContent)
	if !ok || codeInput.MediaType != "text/x-python" {
		t.Fatalf("code input = %#v", codeCall.Inputs[0])
	}
	code, err := codeInput.Bytes()
	if err != nil || string(code) != "print(1)" {
		t.Fatalf("decoded code = %q, error = %v", code, err)
	}
	if codeResult == nil || codeResult.CallID != codeCall.CallID || len(codeResult.Outputs) != 3 {
		t.Fatalf("code result = %#v", codeResult)
	}
	if text, ok := codeResult.Outputs[0].(*message.TextContent); !ok || text.Text != "1\n" {
		t.Fatalf("stdout = %#v", codeResult.Outputs[0])
	}
	if codeError, ok := codeResult.Outputs[1].(*message.ErrorContent); !ok || codeError.Message != "warning\n" || codeError.ErrorCode != "0" {
		t.Fatalf("stderr = %#v", codeResult.Outputs[1])
	}
	if file, ok := codeResult.Outputs[2].(*message.HostedFileContent); !ok || file.FileID != "file_1" {
		t.Fatalf("code file = %#v", codeResult.Outputs[2])
	}
	if uploadedFile == nil || uploadedFile.FileID != "file_2" {
		t.Fatalf("uploaded file = %#v", uploadedFile)
	}
	if usage == nil || usage.Details.AdditionalCounts["web_search_requests"] != 1 || usage.Details.AdditionalCounts["web_fetch_requests"] != 2 {
		t.Fatalf("usage = %#v", usage)
	}
}

// TestStreamingTextCitationsBecomeAnnotations mirrors
// TestTextCitationsBecomeAnnotations for the streaming path: citations are only
// present on the accumulated text block, so the content_block_stop handler must
// surface them as annotations. The streamed text arrives via text_delta and the
// citation via a citations_delta.
func TestStreamingTextCitationsBecomeAnnotations(t *testing.T) {
	stream := "" +
		"event: message_start\n" +
		`data: {"type":"message_start","message":{"id":"msg_stream_cite","type":"message","role":"assistant","content":[],"model":"claude-3-5-sonnet-20241022","stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":10,"output_tokens":1}}}` + "\n\n" +
		"event: content_block_start\n" +
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n" +
		"event: content_block_delta\n" +
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"The answer cites the docs."}}` + "\n\n" +
		"event: content_block_delta\n" +
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"citations_delta","citation":{"type":"web_search_result_location","cited_text":"source excerpt","encrypted_index":"enc_123","title":"Example Source","url":"https://example.com/source"}}}` + "\n\n" +
		"event: content_block_stop\n" +
		`data: {"type":"content_block_stop","index":0}` + "\n\n" +
		"event: message_delta\n" +
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":5}}` + "\n\n" +
		"event: message_stop\n" +
		`data: {"type":"message_stop"}` + "\n\n"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, stream)
	}))
	defer server.Close()

	resp, err := newTestClient(t, server).RunText(t.Context(), "cite something", agent.Stream(true)).Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var citation *message.CitationAnnotation
	var streamedText string
	for content := range resp.Contents() {
		tc, ok := content.(*message.TextContent)
		if !ok {
			continue
		}
		streamedText += tc.Text
		for _, ann := range tc.Annotations {
			if c, ok := ann.(*message.CitationAnnotation); ok {
				citation = c
			}
		}
	}
	if streamedText != "The answer cites the docs." {
		t.Errorf("streamed text = %q, want %q", streamedText, "The answer cites the docs.")
	}
	if citation == nil {
		t.Fatal("expected a citation annotation on the streamed text")
	}
	if citation.URL != "https://example.com/source" {
		t.Errorf("citation URL = %q, want %q", citation.URL, "https://example.com/source")
	}
	if citation.Title != "Example Source" {
		t.Errorf("citation Title = %q, want %q", citation.Title, "Example Source")
	}
	if citation.Snippet != "source excerpt" {
		t.Errorf("citation Snippet = %q, want %q", citation.Snippet, "source excerpt")
	}
}

// TestStructuredOutput_NonStreaming verifies that passing agent.WithStructuredOutput
// with a typed struct causes the provider to:
//  1. Send output_config.format with type "json_schema" and a schema derived
//     from the Go type.
//  2. Unmarshal the returned JSON text into the provided struct.
func TestStructuredOutput_NonStreaming(t *testing.T) {
	const payload = `{"name":"Alice","age":30}`

	bodyCh := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		bodyCh <- body
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, minimalMessageResponse(payload))
	}))
	defer server.Close()

	a := newTestClient(t, server)

	var out testOutput
	for _, err := range a.RunText(t.Context(), "get user", agent.WithStructuredOutput(&out)) {
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}

	capturedBody := <-bodyCh
	assertOutputConfigFormat(t, capturedBody, true /* wantSchema */)

	if out.Name != "Alice" {
		t.Errorf("out.Name = %q, want %q", out.Name, "Alice")
	}
	if out.Age != 30 {
		t.Errorf("out.Age = %d, want %d", out.Age, 30)
	}
}

func TestStructuredOutput_NonObject(t *testing.T) {
	type species string
	for _, tc := range []struct {
		name, payload, wantJSON, schemaType string
		newTarget                           func() any
	}{
		{name: "integer", payload: `{"data":42}`, wantJSON: `42`, schemaType: "integer", newTarget: func() any { return new(int) }},
		{name: "array", payload: `{"data":["a","b"]}`, wantJSON: `["a","b"]`, schemaType: "array", newTarget: func() any { return new([]string) }},
		{name: "enum", payload: `{"data":"Tiger"}`, wantJSON: `"Tiger"`, schemaType: "string", newTarget: func() any { return new(species) }},
	} {
		for _, streaming := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/streaming=%v", tc.name, streaming), func(t *testing.T) {
				bodyCh := make(chan []byte, 1)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					body, err := io.ReadAll(r.Body)
					if err != nil {
						t.Errorf("read request body: %v", err)
						http.Error(w, "internal error", http.StatusInternalServerError)
						return
					}
					bodyCh <- body
					if streaming {
						w.Header().Set("Content-Type", "text/event-stream")
						_, _ = io.WriteString(w, minimalStreamingResponse(tc.payload))
					} else {
						w.Header().Set("Content-Type", "application/json")
						_, _ = io.WriteString(w, minimalMessageResponse(tc.payload))
					}
				}))
				defer server.Close()

				out := tc.newTarget()
				response, err := newTestClient(t, server).RunText(t.Context(), "get result", agent.WithStructuredOutput(out), agent.Stream(streaming)).Collect()
				if err != nil {
					t.Fatal(err)
				}
				if response.String() != tc.payload {
					t.Errorf("response text = %q, want %q", response.String(), tc.payload)
				}
				data, err := json.Marshal(out)
				if err != nil || string(data) != tc.wantJSON {
					t.Errorf("decoded output = %s, err = %v; want %s", data, err, tc.wantJSON)
				}
				var request struct {
					OutputConfig struct {
						Format struct {
							Schema struct {
								Type                 string                     `json:"type"`
								Properties           map[string]json.RawMessage `json:"properties"`
								Required             []string                   `json:"required"`
								AdditionalProperties *bool                      `json:"additionalProperties"`
							} `json:"schema"`
						} `json:"format"`
					} `json:"output_config"`
				}
				body := <-bodyCh
				if err := json.Unmarshal(body, &request); err != nil {
					t.Fatal(err)
				}
				schema := request.OutputConfig.Format.Schema
				if schema.Type != "object" || schema.AdditionalProperties == nil || *schema.AdditionalProperties ||
					!slices.Equal(schema.Required, []string{"data"}) {
					t.Fatalf("wire schema = %+v, want closed object with required data; request = %s", schema, body)
				}
				var property struct{ Type any }
				if err := json.Unmarshal(schema.Properties["data"], &property); err != nil {
					t.Fatal(err)
				}
				if types, ok := property.Type.([]any); ok {
					if !slices.Contains(types, any(tc.schemaType)) {
						t.Errorf("data type = %v, want %s", types, tc.schemaType)
					}
				} else if property.Type != tc.schemaType {
					t.Errorf("data type = %v, want %s", property.Type, tc.schemaType)
				}
			})
		}
	}
}

// TestStructuredOutput_Streaming verifies the same guarantees as
// TestStructuredOutput_NonStreaming but with agent.Stream(true).
func TestStructuredOutput_Streaming(t *testing.T) {
	const payload = `{"name":"Bob","age":25}`

	bodyCh := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		bodyCh <- body
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, minimalStreamingResponse(payload))
	}))
	defer server.Close()

	a := newTestClient(t, server)

	var out testOutput
	for _, err := range a.RunText(t.Context(), "get user", agent.WithStructuredOutput(&out), agent.Stream(true)) {
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}

	capturedBody := <-bodyCh
	assertOutputConfigFormat(t, capturedBody, true /* wantSchema */)

	// Streaming requests must include stream:true.
	var req map[string]any
	if err := json.Unmarshal(capturedBody, &req); err != nil {
		t.Fatalf("unmarshal request body: %v", err)
	}
	if stream, _ := req["stream"].(bool); !stream {
		t.Error("request missing stream:true")
	}

	if out.Name != "Bob" {
		t.Errorf("out.Name = %q, want %q", out.Name, "Bob")
	}
	if out.Age != 25 {
		t.Errorf("out.Age = %d, want %d", out.Age, 25)
	}
}

func TestStreamingToolCallArgumentsExcludeStartPlaceholder(t *testing.T) {
	events := streamingToolStart(0, "toolu_01", "get_weather") +
		streamingToolDelta(0, `{"city":`) +
		streamingToolDelta(0, `"Seattle"}`) +
		streamingToolStop(0)
	calls := collectStreamingToolCalls(t, events)
	if len(calls) != 1 {
		t.Fatalf("function call count = %d, want 1", len(calls))
	}
	if calls[0].Arguments != `{"city":"Seattle"}` {
		t.Errorf("arguments = %q, want %q", calls[0].Arguments, `{"city":"Seattle"}`)
	}
}

func TestStreamingToolCallAccumulatesFragmentedArguments(t *testing.T) {
	want := `{"name":"tool_value","count":1,"description":"fragmented arguments"}`
	var events strings.Builder
	events.WriteString(streamingToolStart(0, "toolu_fragmented", "fragmented_tool"))
	for i := 0; i < len(want); i += 3 {
		end := min(i+3, len(want))
		events.WriteString(streamingToolDelta(0, want[i:end]))
	}
	events.WriteString(streamingToolStop(0))

	calls := collectStreamingToolCalls(t, events.String())
	if len(calls) != 1 {
		t.Fatalf("function call count = %d, want 1", len(calls))
	}
	if calls[0].Arguments != want {
		t.Errorf("arguments = %q, want %q", calls[0].Arguments, want)
	}
}

func TestStreamingMultipleToolCallsAreNotDuplicated(t *testing.T) {
	var events strings.Builder
	for i, arg := range []string{"a", "b", "c"} {
		events.WriteString(streamingToolStart(i, fmt.Sprintf("toolu_%d", i), fmt.Sprintf("tool_%s", arg)))
		events.WriteString(streamingToolDelta(i, fmt.Sprintf(`{"arg":%q}`, arg)))
		events.WriteString(streamingToolStop(i))
	}

	calls := collectStreamingToolCalls(t, events.String())
	if len(calls) != 3 {
		t.Fatalf("function call count = %d, want 3", len(calls))
	}
	for i, call := range calls {
		want := fmt.Sprintf(`{"arg":%q}`, string(rune('a'+i)))
		if call.Arguments != want {
			t.Errorf("call %d arguments = %q, want %q", i, call.Arguments, want)
		}
	}
}

func TestStreamingToolCallsSupportInterleavedDeltas(t *testing.T) {
	events := streamingToolStart(0, "toolu_alpha", "tool_alpha") +
		streamingToolStart(1, "toolu_beta", "tool_beta") +
		streamingToolStart(2, "toolu_gamma", "tool_gamma") +
		streamingToolDelta(0, `{"city":`) +
		streamingToolDelta(1, `{"query":`) +
		streamingToolDelta(2, `{"id":`) +
		streamingToolDelta(0, `"San Francisco"}`) +
		streamingToolDelta(1, `"weather forecast"}`) +
		streamingToolDelta(2, `123,"active":true}`) +
		streamingToolStop(0) +
		streamingToolStop(1) +
		streamingToolStop(2)

	calls := collectStreamingToolCalls(t, events)
	if len(calls) != 3 {
		t.Fatalf("function call count = %d, want 3", len(calls))
	}
	want := map[string]string{
		"toolu_alpha": `{"city":"San Francisco"}`,
		"toolu_beta":  `{"query":"weather forecast"}`,
		"toolu_gamma": `{"id":123,"active":true}`,
	}
	for _, call := range calls {
		if call.Arguments != want[call.CallID] {
			t.Errorf("call %q arguments = %q, want %q", call.CallID, call.Arguments, want[call.CallID])
		}
	}
}

func TestStreamingServerToolCallAccumulatesInput(t *testing.T) {
	events := "event: content_block_start\n" +
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"server_tool_use","id":"srvtoolu_code","name":"code_execution","input":{}}}` + "\n\n" +
		streamingToolDelta(0, `{"code":`) +
		streamingToolDelta(0, `"print(2)"}`) +
		streamingToolStop(0)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, streamingToolCallResponse(events))
	}))
	defer server.Close()

	resp, err := newTestClient(t, server).RunText(t.Context(), "run code", agent.Stream(true)).Collect()
	if err != nil {
		t.Fatal(err)
	}

	var calls []*message.CodeInterpreterToolCallContent
	for content := range resp.Contents() {
		if call, ok := content.(*message.CodeInterpreterToolCallContent); ok {
			calls = append(calls, call)
		}
	}
	if len(calls) != 1 || calls[0].CallID != "srvtoolu_code" || len(calls[0].Inputs) != 1 {
		t.Fatalf("code calls = %#v", calls)
	}
	input, ok := calls[0].Inputs[0].(*message.DataContent)
	if !ok || input.MediaType != "text/x-python" {
		t.Fatalf("code input = %#v", calls[0].Inputs[0])
	}
	code, err := input.Bytes()
	if err != nil || string(code) != "print(2)" {
		t.Fatalf("decoded code = %q, error = %v", code, err)
	}
}

// When the streaming request faults (here, an immediate HTTP 500 before any
// SSE event) the provider must surface only the error and emit no trailing
// UsageContent update. This matches openaiprovider chat streaming, which yields
// stream.Err() alone on failure; an aggregator/otel middleware counting
// UsageContent would otherwise record phantom usage for a call that never ran.
func TestStreamingFaultEmitsNoUsage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer server.Close()

	var gotErr error
	var updates int
	for update, err := range newTestClient(t, server).RunText(t.Context(), "hi", agent.Stream(true)) {
		if err != nil {
			gotErr = err
			continue
		}
		updates++
		for _, c := range update.Contents {
			if _, ok := c.(*message.UsageContent); ok {
				t.Error("streaming fault emitted a UsageContent update; want none")
			}
		}
	}
	if gotErr == nil {
		t.Fatal("expected a terminal error from the faulted stream, got nil")
	}
	if updates != 0 {
		t.Errorf("got %d non-error updates, want 0 before the fault", updates)
	}
}

// Building the request must not mutate the caller's MessageNewParams slices.
// The provider appends system instructions to params.System; if it shares the
// caller's backing array (spare capacity), the append corrupts the caller's data.
func TestBuildMessageParams_DoesNotMutateCallerSystemSlice(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"m","type":"message","role":"assistant","model":"claude","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
	}))
	defer server.Close()
	a := newTestClient(t, server)

	// Caller-supplied System slice with spare capacity.
	system := make([]anthropic.TextBlockParam, 1, 4)
	system[0] = anthropic.TextBlockParam{Text: "s0"}
	opt := anthropicprovider.MessageNewParams(anthropic.MessageNewParams{System: system})

	if _, err := a.RunText(t.Context(), "hi", agent.WithInstructions("added"), opt).Collect(); err != nil {
		t.Fatalf("run: %v", err)
	}
	if full := system[:cap(system)]; full[1].Text != "" {
		t.Errorf("provider mutated the caller's System backing array: spare slot = %q", full[1].Text)
	}
}

func TestBuildMessageParams_DoesNotMutateCallerMessagesSlice(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"m","type":"message","role":"assistant","model":"claude","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
	}))
	defer server.Close()
	a := newTestClient(t, server)

	// Caller-supplied Messages slice with spare capacity. The provider appends
	// the run's messages to params.Messages; with aliasing that append lands in
	// the caller's spare slot instead of a cloned slice.
	messages := make([]anthropic.MessageParam, 1, 4)
	messages[0] = anthropic.NewUserMessage(anthropic.NewTextBlock("seeded"))
	opt := anthropicprovider.MessageNewParams(anthropic.MessageNewParams{Messages: messages})

	if _, err := a.RunText(t.Context(), "hi", opt).Collect(); err != nil {
		t.Fatalf("run: %v", err)
	}
	if full := messages[:cap(messages)]; len(full[1].Content) != 0 {
		t.Errorf("provider mutated the caller's Messages backing array: spare slot has %d content block(s)", len(full[1].Content))
	}
}

// A tool call with empty Arguments must serialize to an object input ({}), not
// null: Anthropic rejects a tool_use block whose input is null.
func TestToolUseEmptyArgumentsSerializeAsObject(t *testing.T) {
	bodyCh := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		bodyCh <- body
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, minimalMessageResponse("ok"))
	}))
	defer server.Close()

	a := anthropicprovider.NewAgent(
		anthropic.NewClient(option.WithBaseURL(server.URL), option.WithAPIKey("test")),
		anthropicprovider.AgentConfig{
			Model: "claude-3-5-sonnet-20241022",
		},
	)

	msgs := []*message.Message{
		{Role: message.RoleUser, Contents: message.Contents{&message.TextContent{Text: "what time is it?"}}},
		{Role: message.RoleAssistant, Contents: message.Contents{&message.FunctionCallContent{CallID: "toolu_1", Name: "get_time", Arguments: ""}}},
		{Role: message.RoleTool, Contents: message.Contents{&message.FunctionResultContent{CallID: "toolu_1", Result: "12:00"}}},
	}
	if _, err := a.Run(t.Context(), msgs).Collect(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var req map[string]any
	if err := json.Unmarshal(<-bodyCh, &req); err != nil {
		t.Fatalf("unmarshal request body: %v", err)
	}
	messages, ok := req["messages"].([]any)
	if !ok {
		t.Fatalf("request messages = %#v, want a JSON array", req["messages"])
	}
	found := false
	for _, m := range messages {
		msg, ok := m.(map[string]any)
		if !ok {
			continue
		}
		blocks, ok := msg["content"].([]any)
		if !ok {
			continue
		}
		for _, b := range blocks {
			block, ok := b.(map[string]any)
			if !ok {
				continue
			}
			if block["type"] != "tool_use" || block["id"] != "toolu_1" {
				continue
			}
			found = true
			if _, isObject := block["input"].(map[string]any); !isObject {
				t.Errorf("tool_use input = %#v (%T), want an object", block["input"], block["input"])
			}
		}
	}
	if !found {
		t.Fatal("tool_use block for toolu_1 not found in request")
	}
}

// assistantBlocksFromRequest runs the agent against a server that records the
// outbound request body, then returns the decoded content blocks of the first
// assistant message so tests can assert on how prior contents were replayed.
func assistantBlocksFromRequest(t *testing.T, msgs []*message.Message) []map[string]any {
	t.Helper()
	bodyCh := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		bodyCh <- body
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, minimalMessageResponse("ok"))
	}))
	defer server.Close()

	a := newTestClient(t, server)
	if _, err := a.Run(t.Context(), msgs).Collect(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var req map[string]any
	if err := json.Unmarshal(<-bodyCh, &req); err != nil {
		t.Fatalf("unmarshal request body: %v", err)
	}
	messages, ok := req["messages"].([]any)
	if !ok {
		t.Fatalf("request messages = %#v, want a JSON array", req["messages"])
	}
	for _, m := range messages {
		msg, ok := m.(map[string]any)
		if !ok || msg["role"] != "assistant" {
			continue
		}
		rawBlocks, ok := msg["content"].([]any)
		if !ok {
			t.Fatalf("assistant content = %#v, want a JSON array", msg["content"])
		}
		blocks := make([]map[string]any, 0, len(rawBlocks))
		for _, b := range rawBlocks {
			block, ok := b.(map[string]any)
			if !ok {
				t.Fatalf("content block = %#v, want an object", b)
			}
			blocks = append(blocks, block)
		}
		return blocks
	}
	t.Fatal("no assistant message found in request")
	return nil
}

func TestAssistantReasoningReplayedAsThinkingBlock(t *testing.T) {
	msgs := []*message.Message{
		{Role: message.RoleUser, Contents: message.Contents{&message.TextContent{Text: "what time is it?"}}},
		{Role: message.RoleAssistant, Contents: message.Contents{
			&message.TextReasoningContent{Text: "let me check the clock", ProtectedData: "sig123"},
			&message.FunctionCallContent{CallID: "toolu_1", Name: "get_time", Arguments: "{}"},
		}},
		{Role: message.RoleTool, Contents: message.Contents{&message.FunctionResultContent{CallID: "toolu_1", Result: "12:00"}}},
	}

	blocks := assistantBlocksFromRequest(t, msgs)
	if len(blocks) != 2 {
		t.Fatalf("assistant content blocks = %d, want 2 (%#v)", len(blocks), blocks)
	}

	// Reasoning must come first, carrying its signature, so Anthropic accepts
	// the replayed turn.
	if blocks[0]["type"] != "thinking" {
		t.Errorf("first block type = %v, want %q", blocks[0]["type"], "thinking")
	}
	if blocks[0]["thinking"] != "let me check the clock" {
		t.Errorf("thinking = %v, want %q", blocks[0]["thinking"], "let me check the clock")
	}
	if blocks[0]["signature"] != "sig123" {
		t.Errorf("signature = %v, want %q", blocks[0]["signature"], "sig123")
	}
	if blocks[1]["type"] != "tool_use" {
		t.Errorf("second block type = %v, want %q", blocks[1]["type"], "tool_use")
	}
}

func TestAssistantRedactedReasoningReplayedAsRedactedThinkingBlock(t *testing.T) {
	msgs := []*message.Message{
		{Role: message.RoleUser, Contents: message.Contents{&message.TextContent{Text: "hi"}}},
		{Role: message.RoleAssistant, Contents: message.Contents{
			&message.TextReasoningContent{ProtectedData: "redacted-data"},
			&message.TextContent{Text: "hello"},
		}},
	}

	blocks := assistantBlocksFromRequest(t, msgs)
	if len(blocks) != 2 {
		t.Fatalf("assistant content blocks = %d, want 2 (%#v)", len(blocks), blocks)
	}
	if blocks[0]["type"] != "redacted_thinking" {
		t.Errorf("first block type = %v, want %q", blocks[0]["type"], "redacted_thinking")
	}
	if blocks[0]["data"] != "redacted-data" {
		t.Errorf("data = %v, want %q", blocks[0]["data"], "redacted-data")
	}
}

// Models that omit thinking text by default return a signature with an empty
// thinking field. It must be replayed as a thinking block, not as redacted data.
func TestOmittedThinkingReplayedAsThinkingBlock(t *testing.T) {
	const response = `{"id":"m1","type":"message","role":"assistant","content":[{"type":"thinking","thinking":"","signature":"sig123"},{"type":"text","text":"hello"}],"model":"test-model","stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`
	const stream = "event: message_start\n" + `data: {"type":"message_start","message":{"id":"m1","type":"message","role":"assistant","content":[],"model":"test-model","usage":{"input_tokens":1,"output_tokens":1}}}` + "\n\n" +
		"event: content_block_start\n" + `data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}` + "\n\n" +
		"event: content_block_delta\n" + `data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig123"}}` + "\n\n" +
		"event: content_block_stop\n" + `data: {"type":"content_block_stop","index":0}` + "\n\n" +
		"event: content_block_start\n" + `data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}` + "\n\n" +
		"event: content_block_delta\n" + `data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"hello"}}` + "\n\n" +
		"event: content_block_stop\n" + `data: {"type":"content_block_stop","index":1}` + "\n\n" +
		"event: message_delta\n" + `data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}` + "\n\n" +
		"event: message_stop\n" + `data: {"type":"message_stop"}` + "\n\n"

	for _, streaming := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", streaming), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if streaming {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, stream)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, response)
			}))
			defer server.Close()

			resp, err := newTestClient(t, server).RunText(t.Context(), "hi", agent.Stream(streaming)).Collect()
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			// Round-trip through JSON, as a persisted session does.
			data, err := json.Marshal(resp.Messages)
			if err != nil {
				t.Fatalf("marshal messages: %v", err)
			}
			var msgs []*message.Message
			if err := json.Unmarshal(data, &msgs); err != nil {
				t.Fatalf("unmarshal messages: %v", err)
			}

			blocks := assistantBlocksFromRequest(t, msgs)
			if len(blocks) != 2 {
				t.Fatalf("assistant content blocks = %d, want 2 (%#v)", len(blocks), blocks)
			}
			if blocks[0]["type"] != "thinking" || blocks[0]["thinking"] != "" || blocks[0]["signature"] != "sig123" {
				t.Errorf("first block = %#v, want a thinking block with empty text and signature %q", blocks[0], "sig123")
			}
		})
	}
}

func TestAssistantUnsignedReasoningIsSkipped(t *testing.T) {
	msgs := []*message.Message{
		{Role: message.RoleUser, Contents: message.Contents{&message.TextContent{Text: "hi"}}},
		{Role: message.RoleAssistant, Contents: message.Contents{
			&message.TextReasoningContent{Text: "partial with no signature"},
			&message.TextContent{Text: "hello"},
		}},
	}

	blocks := assistantBlocksFromRequest(t, msgs)
	if len(blocks) != 1 {
		t.Fatalf("assistant content blocks = %d, want 1 (%#v)", len(blocks), blocks)
	}
	if blocks[0]["type"] != "text" {
		t.Errorf("block type = %v, want %q", blocks[0]["type"], "text")
	}
}

// Anthropic rejects empty text blocks, so a TextContent with no text must not be
// forwarded. The system path already guards this; the message path must too,
// matching the Python client which skips empty text blocks.
func TestEmptyTextContentIsSkipped(t *testing.T) {
	msgs := []*message.Message{
		{Role: message.RoleUser, Contents: message.Contents{&message.TextContent{Text: "hi"}}},
		{Role: message.RoleAssistant, Contents: message.Contents{
			&message.TextContent{Text: ""},
			&message.TextContent{Text: "hello"},
		}},
	}

	blocks := assistantBlocksFromRequest(t, msgs)
	if len(blocks) != 1 {
		t.Fatalf("assistant content blocks = %d, want 1 (empty text block should be skipped) (%#v)", len(blocks), blocks)
	}
	if blocks[0]["type"] != "text" || blocks[0]["text"] != "hello" {
		t.Errorf("block = %#v, want a text block %q", blocks[0], "hello")
	}
}

// The tool's input_schema sent to Anthropic must carry the additionalProperties
// keyword emitted by functool's strict schema. functool.Call validates decoded
// arguments against the resolved schema (additionalProperties:false), so if the
// model-facing schema omits it the model can hallucinate an extra argument that
// passes the model but is rejected Go-side. OpenAI and Gemini forward the full
// schema; this keeps the Anthropic path in parity.
func TestToolInputSchemaCarriesAdditionalProperties(t *testing.T) {
	type getWeatherInput struct {
		City string `json:"city"`
	}
	weatherTool := functool.MustNew(functool.Config{
		Name:        "get_weather",
		Description: "Gets the weather for a city.",
	}, func(_ context.Context, in getWeatherInput) (string, error) {
		return "sunny", nil
	})

	bodyCh := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		bodyCh <- body
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, minimalMessageResponse("ok"))
	}))
	defer server.Close()

	if _, err := newTestClient(t, server).RunText(
		t.Context(), "what's the weather?",
		agent.WithTool(weatherTool),
		agent.WithToolMode(tool.RequireTool("get_weather")),
	).Collect(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var req map[string]any
	if err := json.Unmarshal(<-bodyCh, &req); err != nil {
		t.Fatalf("unmarshal request body: %v", err)
	}
	tools, ok := req["tools"].([]any)
	if !ok || len(tools) == 0 {
		t.Fatalf("request tools = %#v, want a non-empty JSON array", req["tools"])
	}
	toolObj, ok := tools[0].(map[string]any)
	if !ok {
		t.Fatalf("tools[0] = %#v, want a JSON object", tools[0])
	}
	addl, ok := nestedKey(toolObj, "input_schema", "additionalProperties")
	if !ok {
		t.Fatal("tool input_schema is missing additionalProperties")
	}
	if addl != false {
		t.Errorf("input_schema.additionalProperties = %#v, want false", addl)
	}
	toolChoice, ok := req["tool_choice"].(map[string]any)
	if !ok {
		t.Fatalf("tool_choice = %#v, want a JSON object", req["tool_choice"])
	}
	if toolChoice["type"] != "tool" || toolChoice["name"] != "get_weather" {
		t.Errorf("tool_choice = %#v, want specific get_weather tool", toolChoice)
	}
}

// A URIContent image URL and a DataContent application/pdf must be forwarded to
// Anthropic as an image block with a URL source and a document block. Before the
// fix these inputs fell through the content switch and were silently dropped,
// diverging from the OpenAI chat provider which maps all three multimodal inputs.
func TestBuildMessageParam_ImageURLAndPDFAreForwarded(t *testing.T) {
	bodyCh := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		bodyCh <- body
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, minimalMessageResponse("ok"))
	}))
	defer server.Close()

	a := newTestClient(t, server)

	msgs := []*message.Message{
		{Role: message.RoleUser, Contents: message.Contents{
			&message.URIContent{URI: "https://example.com/cat.png", MediaType: "image/png"},
			&message.DataContent{Data: "JVBERi0xLjQK", MediaType: "application/pdf"},
		}},
	}
	if _, err := a.Run(t.Context(), msgs).Collect(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var req map[string]any
	if err := json.Unmarshal(<-bodyCh, &req); err != nil {
		t.Fatalf("unmarshal request body: %v", err)
	}
	messages, ok := req["messages"].([]any)
	if !ok {
		t.Fatalf("request messages = %#v, want a JSON array", req["messages"])
	}

	var imageURL, documentBase64 bool
	for _, m := range messages {
		msg, ok := m.(map[string]any)
		if !ok {
			continue
		}
		blocks, ok := msg["content"].([]any)
		if !ok {
			continue
		}
		for _, b := range blocks {
			block, ok := b.(map[string]any)
			if !ok {
				continue
			}
			source, _ := block["source"].(map[string]any)
			switch block["type"] {
			case "image":
				if source["type"] == "url" && source["url"] == "https://example.com/cat.png" {
					imageURL = true
				}
			case "document":
				if source["type"] == "base64" && source["media_type"] == "application/pdf" && source["data"] == "JVBERi0xLjQK" {
					documentBase64 = true
				}
			}
		}
	}
	if !imageURL {
		t.Error("image block with a URL source not found in request")
	}
	if !documentBase64 {
		t.Error("document block with a base64 application/pdf source not found in request")
	}
}

// A PDF media type that carries parameters or non-canonical casing (e.g.
// "application/PDF; charset=binary") must still be recognized and forwarded as a
// document block, not dropped.
func TestBuildMessageParam_PDFMediaTypeWithParametersIsForwarded(t *testing.T) {
	bodyCh := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		bodyCh <- body
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, minimalMessageResponse("ok"))
	}))
	defer server.Close()

	a := newTestClient(t, server)

	msgs := []*message.Message{
		{Role: message.RoleUser, Contents: message.Contents{
			&message.DataContent{Data: "JVBERi0xLjQK", MediaType: "application/PDF; charset=binary"},
		}},
	}
	if _, err := a.Run(t.Context(), msgs).Collect(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var req map[string]any
	if err := json.Unmarshal(<-bodyCh, &req); err != nil {
		t.Fatalf("unmarshal request body: %v", err)
	}
	messages, ok := req["messages"].([]any)
	if !ok {
		t.Fatalf("request messages = %#v, want a JSON array", req["messages"])
	}

	var documentBase64 bool
	for _, m := range messages {
		msg, ok := m.(map[string]any)
		if !ok {
			continue
		}
		blocks, ok := msg["content"].([]any)
		if !ok {
			continue
		}
		for _, b := range blocks {
			block, ok := b.(map[string]any)
			if !ok {
				continue
			}
			source, _ := block["source"].(map[string]any)
			if block["type"] == "document" && source["type"] == "base64" && source["data"] == "JVBERi0xLjQK" {
				documentBase64 = true
			}
		}
	}
	if !documentBase64 {
		t.Error("document block for a PDF media type with parameters not found in request")
	}
}

// A HostedFileContent cannot be represented by the stable Messages API, so the
// request must fail with an explicit error rather than silently dropping it.
func TestBuildMessageParam_HostedFileContentReturnsError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("request should not be sent when a hosted file reference is present")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, minimalMessageResponse("ok"))
	}))
	defer server.Close()

	a := newTestClient(t, server)

	msgs := []*message.Message{
		{Role: message.RoleUser, Contents: message.Contents{
			&message.HostedFileContent{FileID: "file_123"},
		}},
	}
	_, err := a.Run(t.Context(), msgs).Collect()
	if err == nil {
		t.Fatal("expected an error for a hosted file reference, got nil")
	}
	if !strings.Contains(err.Error(), "file_123") {
		t.Errorf("error = %v, want it to mention the offending file id", err)
	}
}

// A hosted WebSearch tool must be mapped to the Anthropic web_search_20250305
// tool request, with MaxUses/AllowedDomains/UserLocation carried across from
// AdditionalProperties. This mirrors the OpenAI providers and the Python
// agent_framework_anthropic client (get_web_search_tool -> web_search_20250305).
func TestWebSearchHostedToolMapping(t *testing.T) {
	bodyCh := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		bodyCh <- body
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, minimalMessageResponse("ok"))
	}))
	defer server.Close()

	ws := &hostedtool.WebSearch{
		AdditionalProperties: map[string]any{
			"max_uses":        5,
			"allowed_domains": []string{"example.com", "docs.example.com"},
			"user_location": map[string]string{
				"city":    "Seattle",
				"country": "US",
			},
		},
	}

	if _, err := newTestClient(t, server).RunText(t.Context(), "search the web", agent.WithTool(ws)).Collect(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var req map[string]any
	if err := json.Unmarshal(<-bodyCh, &req); err != nil {
		t.Fatalf("unmarshal request body: %v", err)
	}
	tools, ok := req["tools"].([]any)
	if !ok || len(tools) != 1 {
		t.Fatalf("tools = %#v, want one tool", req["tools"])
	}
	tl, _ := tools[0].(map[string]any)
	if tl["type"] != "web_search_20250305" {
		t.Fatalf("tool type = %v, want web_search_20250305", tl["type"])
	}
	if got := tl["max_uses"]; got != float64(5) {
		t.Errorf("max_uses = %#v, want 5", got)
	}
	domains, _ := tl["allowed_domains"].([]any)
	if len(domains) != 2 || domains[0] != "example.com" || domains[1] != "docs.example.com" {
		t.Errorf("allowed_domains = %#v, want [example.com docs.example.com]", tl["allowed_domains"])
	}
	if _, present := tl["blocked_domains"]; present {
		t.Errorf("blocked_domains should be omitted, got %#v", tl["blocked_domains"])
	}
	loc, ok := tl["user_location"].(map[string]any)
	if !ok {
		t.Fatalf("user_location = %#v, want an object", tl["user_location"])
	}
	if loc["city"] != "Seattle" {
		t.Errorf("user_location.city = %v, want Seattle", loc["city"])
	}
	if loc["country"] != "US" {
		t.Errorf("user_location.country = %v, want US", loc["country"])
	}
	if _, present := loc["region"]; present {
		t.Errorf("user_location.region should be omitted, got %#v", loc["region"])
	}
}

// A hosted WebSearch tool with no AdditionalProperties must still map to the
// web_search_20250305 request, with all optional fields omitted.
func TestWebSearchHostedToolMappingWithoutProperties(t *testing.T) {
	bodyCh := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		bodyCh <- body
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, minimalMessageResponse("ok"))
	}))
	defer server.Close()

	if _, err := newTestClient(t, server).RunText(t.Context(), "search the web", agent.WithTool(&hostedtool.WebSearch{})).Collect(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var req map[string]any
	if err := json.Unmarshal(<-bodyCh, &req); err != nil {
		t.Fatalf("unmarshal request body: %v", err)
	}
	tools, ok := req["tools"].([]any)
	if !ok || len(tools) != 1 {
		t.Fatalf("tools = %#v, want one tool", req["tools"])
	}
	tl, _ := tools[0].(map[string]any)
	if tl["type"] != "web_search_20250305" {
		t.Fatalf("tool type = %v, want web_search_20250305", tl["type"])
	}
	for _, k := range []string{"max_uses", "allowed_domains", "blocked_domains", "user_location"} {
		if _, present := tl[k]; present {
			t.Errorf("%s should be omitted, got %#v", k, tl[k])
		}
	}
}

func TestCodeInterpreterHostedToolMapping(t *testing.T) {
	bodyCh := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		bodyCh <- body
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, minimalMessageResponse("ok"))
	}))
	defer server.Close()

	if _, err := newTestClient(t, server).RunText(t.Context(), "run code", agent.WithTool(&hostedtool.CodeInterpreter{})).Collect(); err != nil {
		t.Fatal(err)
	}

	var req map[string]any
	if err := json.Unmarshal(<-bodyCh, &req); err != nil {
		t.Fatalf("unmarshal request body: %v", err)
	}
	tools, ok := req["tools"].([]any)
	if !ok || len(tools) != 1 {
		t.Fatalf("tools = %#v, want one tool", req["tools"])
	}
	codeTool, _ := tools[0].(map[string]any)
	if codeTool["type"] != "code_execution_20250825" || codeTool["name"] != "code_execution" {
		t.Fatalf("code tool = %#v", codeTool)
	}
}

// findToolResultBlock returns the tool_result block for the given call ID from
// an Anthropic messages request body, or nil if not present.
func findToolResultBlock(t *testing.T, body []byte, callID string) map[string]any {
	t.Helper()
	var req map[string]any
	if err := json.Unmarshal(body, &req); err != nil {
		t.Fatalf("unmarshal request body: %v", err)
	}
	messages, ok := req["messages"].([]any)
	if !ok {
		t.Fatalf("request messages = %#v, want a JSON array", req["messages"])
	}
	for _, m := range messages {
		msg, ok := m.(map[string]any)
		if !ok {
			continue
		}
		blocks, ok := msg["content"].([]any)
		if !ok {
			continue
		}
		for _, b := range blocks {
			block, ok := b.(map[string]any)
			if !ok {
				continue
			}
			if block["type"] == "tool_result" && block["tool_use_id"] == callID {
				return block
			}
		}
	}
	return nil
}

func runWithToolResult(t *testing.T, result *message.FunctionResultContent) []byte {
	t.Helper()
	bodyCh := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		bodyCh <- body
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, minimalMessageResponse("ok"))
	}))
	defer server.Close()

	a := anthropicprovider.NewAgent(
		anthropic.NewClient(option.WithBaseURL(server.URL), option.WithAPIKey("test")),
		anthropicprovider.AgentConfig{
			Model: "claude-3-5-sonnet-20241022",
		},
	)

	msgs := []*message.Message{
		{Role: message.RoleUser, Contents: message.Contents{&message.TextContent{Text: "what time is it?"}}},
		{Role: message.RoleAssistant, Contents: message.Contents{&message.FunctionCallContent{CallID: result.CallID, Name: "get_time", Arguments: ""}}},
		{Role: message.RoleTool, Contents: message.Contents{result}},
	}
	if _, err := a.Run(t.Context(), msgs).Collect(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	return <-bodyCh
}

func TestToolResultErrorSendsErrorText(t *testing.T) {
	body := runWithToolResult(t, &message.FunctionResultContent{
		CallID: "toolu_err",
		Error:  errors.New("boom"),
	})

	block := findToolResultBlock(t, body, "toolu_err")
	if block == nil {
		t.Fatal("tool_result block for toolu_err not found in request")
	}
	if isErr, _ := block["is_error"].(bool); !isErr {
		t.Errorf("tool_result is_error = %#v, want true", block["is_error"])
	}
	content, _ := json.Marshal(block["content"])
	if !strings.Contains(string(content), "boom") {
		t.Errorf("tool_result content = %s, want it to contain the error text %q", content, "boom")
	}
	if string(content) == "null" {
		t.Errorf("tool_result content = %s, want the error text and not the literal null", content)
	}
}

func TestToolResultSuccessSendsResult(t *testing.T) {
	body := runWithToolResult(t, &message.FunctionResultContent{
		CallID: "toolu_ok",
		Result: "12:00",
	})

	block := findToolResultBlock(t, body, "toolu_ok")
	if block == nil {
		t.Fatal("tool_result block for toolu_ok not found in request")
	}
	if isErr, _ := block["is_error"].(bool); isErr {
		t.Errorf("tool_result is_error = %#v, want false", block["is_error"])
	}
	content, _ := json.Marshal(block["content"])
	if !strings.Contains(string(content), "12:00") {
		t.Errorf("tool_result content = %s, want it to contain the result %q", content, "12:00")
	}
}

// countingReadCloser counts Close calls on an HTTP response body.
type countingReadCloser struct {
	io.ReadCloser
	closes *atomic.Int64
}

func (c *countingReadCloser) Close() error {
	c.closes.Add(1)
	return c.ReadCloser.Close()
}

// closeCountingTransport wraps each response body so tests can assert the
// streaming HTTP body is released once the run completes.
type closeCountingTransport struct {
	base   http.RoundTripper
	closes *atomic.Int64
}

func (t *closeCountingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil || resp == nil {
		return resp, err
	}
	resp.Body = &countingReadCloser{ReadCloser: resp.Body, closes: t.closes}
	return resp, nil
}

// TestStreamingClosesResponseBody verifies the streaming path releases the HTTP
// response body when the consumer stops iterating early. Without an explicit
// stream.Close(), the body is never returned to the pool, leaking the
// underlying connection. This mirrors the defer-close already present on the
// Chat Completions streaming path and matches the .NET/Python SDKs, which
// dispose the streaming response on early enumeration.
func TestStreamingClosesResponseBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, minimalStreamingResponse("hello world"))
	}))
	defer server.Close()

	var closes atomic.Int64
	httpClient := &http.Client{Transport: &closeCountingTransport{base: http.DefaultTransport, closes: &closes}}
	a := anthropicprovider.NewAgent(
		anthropic.NewClient(
			option.WithBaseURL(server.URL),
			option.WithAPIKey("test"),
			option.WithHTTPClient(httpClient),
		),
		anthropicprovider.AgentConfig{
			Model: "claude-3-5-sonnet-20241022",
		},
	)

	// Stop iterating after the first streamed update. The provider's run
	// closure then returns via yield=false, which must close the body.
	for _, err := range a.RunText(t.Context(), "hi", agent.Stream(true)) {
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		break
	}

	if got := closes.Load(); got == 0 {
		t.Fatal("streaming response body was not closed after early consumer exit")
	}
}

// A URIContent carrying a data: URI must be decoded and forwarded to Anthropic
// as an inline base64 block, not passed through as a URL source (which the API
// rejects). Mirrors the DataContent branch and the Gemini/OpenAI data: handling.
func TestBuildMessageParam_DataURIImageForwardedAsBase64(t *testing.T) {
	bodyCh := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		bodyCh <- body
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, minimalMessageResponse("ok"))
	}))
	defer server.Close()

	a := newTestClient(t, server)
	msgs := []*message.Message{
		{Role: message.RoleUser, Contents: message.Contents{
			&message.URIContent{URI: "data:image/png;base64,aGVsbG8=", MediaType: "image/png"},
		}},
	}
	if _, err := a.Run(t.Context(), msgs).Collect(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	body := <-bodyCh
	var req map[string]any
	if err := json.Unmarshal(body, &req); err != nil {
		t.Fatalf("unmarshal request body: %v", err)
	}
	messages, _ := req["messages"].([]any)
	var base64Image bool
	for _, m := range messages {
		msg, _ := m.(map[string]any)
		blocks, _ := msg["content"].([]any)
		for _, b := range blocks {
			block, _ := b.(map[string]any)
			source, _ := block["source"].(map[string]any)
			if block["type"] == "image" && source["type"] == "base64" && source["media_type"] == "image/png" && source["data"] == "aGVsbG8=" {
				base64Image = true
			}
		}
	}
	if !base64Image {
		t.Fatalf("expected data: URIContent image forwarded as a base64 image source, got: %s", body)
	}
}
