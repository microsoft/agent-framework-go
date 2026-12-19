// Copyright (c) Microsoft. All rights reserved.

package openaiprovider_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/microsoft/agent-framework-go/agent"
	"github.com/microsoft/agent-framework-go/agent/harness/toolautocall"
	"github.com/microsoft/agent-framework-go/format"
	"github.com/microsoft/agent-framework-go/format/jsonformat"
	"github.com/microsoft/agent-framework-go/internal/messagetest"
	"github.com/microsoft/agent-framework-go/message"
	"github.com/microsoft/agent-framework-go/provider/openaiprovider"
	"github.com/microsoft/agent-framework-go/tool"
	"github.com/microsoft/agent-framework-go/tool/functool"
	"github.com/microsoft/agent-framework-go/tool/hostedtool"
	openai "github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/responses"
)

func TestResponsesToolModeNoneWithoutFrameworkToolsAndRawInputRemainsUnchanged(t *testing.T) {
	bodyCh := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bodyCh <- body
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp-test","object":"response","created_at":1727888631,"status":"completed","model":"gpt-4o-mini","output":[]}`)
	}))
	defer server.Close()

	backing := make([]responses.ResponseInputItemUnionParam, 0, 2)
	var raw responses.ResponseNewParams
	raw.Input.OfInputItemList = backing
	_, err := newTestResponsesClient(server, "gpt-4o-mini").RunText(
		t.Context(),
		"hello",
		openaiprovider.ResponsesNewParams(raw),
		agent.WithToolMode(tool.ToolModeNone),
	).Collect()
	if err != nil {
		t.Fatal(err)
	}
	var request map[string]any
	if err := json.Unmarshal(<-bodyCh, &request); err != nil {
		t.Fatal(err)
	}
	if request["tool_choice"] != "none" {
		t.Fatalf("tool_choice = %#v, want none", request["tool_choice"])
	}
	var zero responses.ResponseInputItemUnionParam
	if !reflect.DeepEqual(backing[:cap(backing)][0], zero) {
		t.Fatal("request construction mutated caller's Input backing array")
	}
}

func TestResponsesAgent_UnsupportedMessageRoleReturnsError(t *testing.T) {
	a := openaiprovider.NewResponsesAgent(openai.NewClient(option.WithAPIKey("test")), openaiprovider.AgentConfig{
		Model: "test-model",
	})
	_, err := a.Run(t.Context(), []*message.Message{{Role: message.Role("custom")}}).Collect()
	if err == nil || !strings.Contains(err.Error(), "unsupported message role") {
		t.Fatalf("Run() error = %v, want unsupported message role", err)
	}
}

// Helper functions for responses tests
func newTestResponsesServer(t *testing.T, input string, output string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("failed reading request body: %v", err)
		}
		responsesBodyEqual(t, string(body), input)
		w.Header().Set("Content-Type", "application/json")
		if _, err := io.WriteString(w, output); err != nil {
			t.Fatalf("failed writing response: %v", err)
		}
	}))
}

func newTestResponsesServerStreaming(t *testing.T, input string, output string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("failed reading request body: %v", err)
		}
		responsesBodyEqual(t, string(body), input)
		w.Header().Set("Content-Type", "text/event-stream")
		if _, err := io.WriteString(w, output); err != nil {
			t.Fatalf("failed writing response: %v", err)
		}
	}))
}

func newTestResponsesClient(server *httptest.Server, model string) *agent.Agent {
	return openaiprovider.NewResponsesAgent(
		openai.NewClient(option.WithBaseURL(server.URL)),
		openaiprovider.AgentConfig{
			Model: model,
			ToolAutoCall: &toolautocall.Config{
				MaximumIterationsPerRequest: new(0),
			},
		},
	)
}

func TestResponsesRequestIncludesAgentFrameworkUserAgent(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		userAgent := r.Header.Get("User-Agent")
		if !strings.HasPrefix(userAgent, "agent-framework-go/") {
			t.Fatalf("User-Agent = %q, want agent-framework-go prefix", userAgent)
		}
		if !strings.Contains(userAgent, "OpenAI/Go") {
			t.Fatalf("User-Agent = %q, want OpenAI SDK token", userAgent)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"id":"resp_test",
			"object":"response",
			"created_at":1741891428,
			"status":"completed",
			"error":null,
			"incomplete_details":null,
			"model":"gpt-4o-mini",
			"output":[{"type":"message","id":"msg_test","status":"completed","role":"assistant","content":[{"type":"output_text","text":"hello","annotations":[]}]}]
		}`)
	}))
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")
	if _, err := a.RunText(t.Context(), "hello").Collect(); err != nil {
		t.Fatalf("error = %v", err)
	}
}

func TestNewAgentCurrentlyUsesResponsesAPI(t *testing.T) {
	const input = `
			{
				"model":"gpt-4o-mini",
				"input": [{
					"type":"message",
					"role":"user",
					"content":[{"type":"input_text","text":"hello"}]
				}]
			}
			`
	const output = `
			{
				"id": "resp_test",
				"object": "response",
				"created_at": 1741891428,
				"status": "completed",
				"error": null,
				"incomplete_details": null,
				"model": "gpt-4o-mini",
				"output": [{
					"type": "message",
					"id": "msg_test",
					"status": "completed",
					"role": "assistant",
					"content": [{"type": "output_text", "text": "Hello", "annotations": []}]
				}]
			}
			`
	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := openaiprovider.NewAgent(
		openai.NewClient(option.WithBaseURL(server.URL)),
		openaiprovider.AgentConfig{Model: "gpt-4o-mini"},
	)

	if _, err := a.RunText(t.Context(), "hello").Collect(); err != nil {
		t.Fatalf("error = %v", err)
	}
}

func TestResponsesConfigInstructions_NonStreaming(t *testing.T) {
	const input = `
						{
								"instructions":"Be concise.",
								"model":"gpt-4o-mini",
								"input": [{
										"type":"message",
										"role":"user",
										"content":[{"type":"input_text","text":"hello"}]
								}]
						}
						`
	const output = `
						{
							"id": "resp_test",
							"object": "response",
							"created_at": 1741891428,
							"status": "completed",
							"error": null,
							"incomplete_details": null,
							"instructions": "Be concise.",
							"model": "gpt-4o-mini",
							"output": [{
								"type": "message",
								"id": "msg_test",
								"status": "completed",
								"role": "assistant",
								"content": [{"type": "output_text", "text": "Hello", "annotations": []}]
							}]
						}
						`
	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := openaiprovider.NewResponsesAgent(
		openai.NewClient(option.WithBaseURL(server.URL)),
		openaiprovider.AgentConfig{
			Model:        "gpt-4o-mini",
			Instructions: "Be concise.",
		},
	)

	if _, err := a.RunText(t.Context(), "hello").Collect(); err != nil {
		t.Fatalf("error = %v", err)
	}
}

func TestResponsesRawInstructionsArePreserved(t *testing.T) {
	for _, tc := range []struct {
		name       string
		raw        string
		configured string
		runtime    string
		want       string
	}{
		{name: "raw only", raw: "raw", want: "raw"},
		{name: "empty raw", configured: "configured", runtime: "runtime", want: "configured\nruntime"},
		{name: "additive", raw: "raw", configured: "configured", runtime: "runtime", want: "raw\nconfigured\nruntime"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests := make(chan string, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					Instructions string `json:"instructions"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
					http.Error(w, "invalid request", http.StatusBadRequest)
					return
				}
				requests <- body.Instructions
				w.Header().Set("Content-Type", "application/json")
				if _, err := io.WriteString(w, `{"id":"resp-test","object":"response","status":"completed","model":"test-model","output":[]}`); err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()
			a := openaiprovider.NewResponsesAgent(openai.NewClient(option.WithAPIKey("test"), option.WithBaseURL(server.URL)), openaiprovider.AgentConfig{
				Model: "test-model", Instructions: tc.configured,
			})
			params := responses.ResponseNewParams{Instructions: openai.String(tc.raw)}
			opts := []agent.Option{openaiprovider.ResponsesNewParams(params)}
			if tc.runtime != "" {
				opts = append(opts, agent.WithInstructions(tc.runtime))
			}
			for range 2 {
				if _, err := a.RunText(t.Context(), "hello", opts...).Collect(); err != nil {
					t.Fatal(err)
				}
				if got := <-requests; got != tc.want {
					t.Fatalf("instructions=%q, want %q", got, tc.want)
				}
			}
			if params.Instructions.Or("") != tc.raw {
				t.Fatal("request construction changed caller-owned raw instructions")
			}
		})
	}
}

func TestResponsesBasicRequestResponse_NonStreaming(t *testing.T) {
	const input = `
            {
                "temperature":0.5,
                "model":"gpt-4o-mini",
                "input": [{
                    "type":"message",
                    "role":"user",
                    "content":[{"type":"input_text","text":"hello"}]
                }],
                "max_output_tokens":20
            }
            `

	const output = `
            {
              "id": "resp_67d327649b288191aeb46a824e49dc40058a5e08c46a181d",
              "object": "response",
              "created_at": 1741891428,
              "status": "completed",
              "error": null,
              "incomplete_details": null,
              "instructions": null,
              "max_output_tokens": 20,
              "model": "gpt-4o-mini-2024-07-18",
              "output": [
                {
                  "type": "message",
                  "id": "msg_67d32764fcdc8191bcf2e444d4088804058a5e08c46a181d",
                  "status": "completed",
                  "role": "assistant",
                  "content": [
                    {
                      "type": "output_text",
                      "text": "Hello! How can I assist you today?",
                      "annotations": []
                    }
                  ]
                }
              ],
              "parallel_tool_calls": true,
              "previous_response_id": null,
              "reasoning": {
                "effort": null,
                "generate_summary": null
              },
              "store": true,
              "temperature": 0.5,
              "text": {
                "format": {
                  "type": "text"
                }
              },
              "tool_choice": "auto",
              "tools": [],
              "top_p": 1.0,
              "usage": {
                "input_tokens": 26,
                "input_tokens_details": {
                  "cached_tokens": 0
                },
                "output_tokens": 10,
                "output_tokens_details": {
                  "reasoning_tokens": 0
                },
                "total_tokens": 36
              },
              "user": null,
              "metadata": {}
            }
            `

	want := []*message.Message{
		{
			ID:        "msg_67d32764fcdc8191bcf2e444d4088804058a5e08c46a181d",
			Role:      message.RoleAssistant,
			CreatedAt: time.Unix(1741891428, 0),
			Contents: []message.Content{
				&message.TextContent{
					Text: "Hello! How can I assist you today?",
				},
				&message.UsageContent{
					Details: message.UsageDetails{
						InputTokenCount:  26,
						OutputTokenCount: 10,
						TotalTokenCount:  36,
					},
				},
			},
		},
	}

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")

	resp, err := a.RunText(
		t.Context(), "hello",
		openaiprovider.ResponsesNewParams(responses.ResponseNewParams{
			MaxOutputTokens: openai.Int(20),
			Temperature:     openai.Float(0.5),
		}),
	).Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}
	if err := messagetest.MessagesEqual(resp.Messages, want); err != nil {
		t.Error(err)
	}

	// Verify the response is complete (removed ID check as Message.ID is now set to message ID from output, not response ID)
}

func TestResponsesBasicRequestResponse_Streaming(t *testing.T) {
	const input = `
            {
                "temperature":0.5,
                "model":"gpt-4o-mini",
                "input":[
                    {
                        "type":"message",
                        "role":"user",
                        "content":[{"type":"input_text","text":"hello"}]
                    }
                ],
                "stream":true,
                "max_output_tokens":20
            }
            `

	const output = `event: response.created
data: {"type":"response.created","response":{"id":"resp_67d329fbc87c81919f8952fe71dafc96029dabe3ee19bb77","object":"response","created_at":1741892091,"status":"in_progress","error":null,"incomplete_details":null,"instructions":null,"max_output_tokens":20,"model":"gpt-4o-mini-2024-07-18","output":[],"parallel_tool_calls":true,"previous_response_id":null,"reasoning":{"effort":null,"generate_summary":null},"store":true,"temperature":0.5,"text":{"format":{"type":"text"}},"tool_choice":"auto","tools":[],"top_p":1.0,"usage":null,"user":null,"metadata":{}}}

event: response.in_progress
data: {"type":"response.in_progress","response":{"id":"resp_67d329fbc87c81919f8952fe71dafc96029dabe3ee19bb77","object":"response","created_at":1741892091,"status":"in_progress","error":null,"incomplete_details":null,"instructions":null,"max_output_tokens":20,"model":"gpt-4o-mini-2024-07-18","output":[],"parallel_tool_calls":true,"previous_response_id":null,"reasoning":{"effort":null,"generate_summary":null},"store":true,"temperature":0.5,"text":{"format":{"type":"text"}},"tool_choice":"auto","tools":[],"top_p":1.0,"usage":null,"user":null,"metadata":{}}}

event: response.output_item.added
data: {"type":"response.output_item.added","output_index":0,"item":{"type":"message","id":"msg_67d329fc0c0081919696b8ab36713a41029dabe3ee19bb77","status":"in_progress","role":"assistant","content":[]}}

event: response.content_part.added
data: {"type":"response.content_part.added","item_id":"msg_67d329fc0c0081919696b8ab36713a41029dabe3ee19bb77","output_index":0,"content_index":0,"part":{"type":"output_text","text":"","annotations":[]}}

event: response.output_text.delta
data: {"type":"response.output_text.delta","item_id":"msg_67d329fc0c0081919696b8ab36713a41029dabe3ee19bb77","output_index":0,"content_index":0,"delta":"Hello"}

event: response.output_text.delta
data: {"type":"response.output_text.delta","item_id":"msg_67d329fc0c0081919696b8ab36713a41029dabe3ee19bb77","output_index":0,"content_index":0,"delta":"!"}

event: response.output_text.delta
data: {"type":"response.output_text.delta","item_id":"msg_67d329fc0c0081919696b8ab36713a41029dabe3ee19bb77","output_index":0,"content_index":0,"delta":" How"}

event: response.output_text.delta
data: {"type":"response.output_text.delta","item_id":"msg_67d329fc0c0081919696b8ab36713a41029dabe3ee19bb77","output_index":0,"content_index":0,"delta":" can"}

event: response.output_text.delta
data: {"type":"response.output_text.delta","item_id":"msg_67d329fc0c0081919696b8ab36713a41029dabe3ee19bb77","output_index":0,"content_index":0,"delta":" I"}

event: response.output_text.delta
data: {"type":"response.output_text.delta","item_id":"msg_67d329fc0c0081919696b8ab36713a41029dabe3ee19bb77","output_index":0,"content_index":0,"delta":" assist"}

event: response.output_text.delta
data: {"type":"response.output_text.delta","item_id":"msg_67d329fc0c0081919696b8ab36713a41029dabe3ee19bb77","output_index":0,"content_index":0,"delta":" you"}

event: response.output_text.delta
data: {"type":"response.output_text.delta","item_id":"msg_67d329fc0c0081919696b8ab36713a41029dabe3ee19bb77","output_index":0,"content_index":0,"delta":" today"}

event: response.output_text.delta
data: {"type":"response.output_text.delta","item_id":"msg_67d329fc0c0081919696b8ab36713a41029dabe3ee19bb77","output_index":0,"content_index":0,"delta":"?"}

event: response.output_text.done
data: {"type":"response.output_text.done","item_id":"msg_67d329fc0c0081919696b8ab36713a41029dabe3ee19bb77","output_index":0,"content_index":0,"text":"Hello! How can I assist you today?"}

event: response.content_part.done
data: {"type":"response.content_part.done","item_id":"msg_67d329fc0c0081919696b8ab36713a41029dabe3ee19bb77","output_index":0,"content_index":0,"part":{"type":"output_text","text":"Hello! How can I assist you today?","annotations":[]}}

event: response.output_item.done
data: {"type":"response.output_item.done","output_index":0,"item":{"type":"message","id":"msg_67d329fc0c0081919696b8ab36713a41029dabe3ee19bb77","status":"completed","role":"assistant","content":[{"type":"output_text","text":"Hello! How can I assist you today?","annotations":[]}]}}

event: response.completed
data: {"type":"response.completed","response":{"id":"resp_67d329fbc87c81919f8952fe71dafc96029dabe3ee19bb77","object":"response","created_at":1741892091,"status":"completed","error":null,"incomplete_details":null,"instructions":null,"max_output_tokens":20,"model":"gpt-4o-mini-2024-07-18","output":[{"type":"message","id":"msg_67d329fc0c0081919696b8ab36713a41029dabe3ee19bb77","status":"completed","role":"assistant","content":[{"type":"output_text","text":"Hello! How can I assist you today?","annotations":[]}]}],"parallel_tool_calls":true,"previous_response_id":null,"reasoning":{"effort":null,"generate_summary":null},"store":true,"temperature":0.5,"text":{"format":{"type":"text"}},"tool_choice":"auto","tools":[],"top_p":1.0,"usage":{"input_tokens":26,"input_tokens_details":{"cached_tokens":0},"output_tokens":10,"output_tokens_details":{"reasoning_tokens":0},"total_tokens":36},"user":null,"metadata":{}}}

`

	server := newTestResponsesServerStreaming(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")

	var updates []*agent.ResponseUpdate
	for update, err := range a.RunText(
		t.Context(), "hello", agent.Stream(true),
		openaiprovider.ResponsesNewParams(responses.ResponseNewParams{
			MaxOutputTokens: openai.Int(20),
			Temperature:     openai.Float(0.5),
		}),
	) {
		if err != nil {
			t.Fatalf("error = %v", err)
		}
		updates = append(updates, update)
	}

	// Verify we got expected number of updates (17 based on C# test)
	if len(updates) != 17 {
		t.Errorf("expected 17 updates, got %d", len(updates))
	}

	// Concatenate all text from updates
	var fullText strings.Builder
	for _, update := range updates {
		for _, content := range update.Contents {
			if tc, ok := content.(*message.TextContent); ok {
				fullText.WriteString(tc.Text)
			}
		}
	}

	if fullText.String() != "Hello! How can I assist you today?" {
		t.Errorf("expected text 'Hello! How can I assist you today?', got %q", fullText.String())
	}

	// Verify all updates have correct metadata
	responseID := "resp_67d329fbc87c81919f8952fe71dafc96029dabe3ee19bb77"
	createdAt := time.Unix(1741892091, 0)
	for i, update := range updates {
		if update.ResponseID != responseID {
			t.Errorf("update %d: expected ResponseId %s, got %s", i, responseID, update.ResponseID)
		}
		if !update.CreatedAt.Equal(createdAt) {
			t.Errorf("update %d: expected CreatedAt %v, got %v", i, createdAt, update.CreatedAt)
		}
	}

	// Verify usage content in last update
	var usageFound bool
	for _, content := range updates[len(updates)-1].Contents {
		if uc, ok := content.(*message.UsageContent); ok {
			usageFound = true
			if uc.Details.InputTokenCount != 26 {
				t.Errorf("expected InputTokenCount 26, got %d", uc.Details.InputTokenCount)
			}
			if uc.Details.OutputTokenCount != 10 {
				t.Errorf("expected OutputTokenCount 10, got %d", uc.Details.OutputTokenCount)
			}
			if uc.Details.TotalTokenCount != 36 {
				t.Errorf("expected TotalTokenCount 36, got %d", uc.Details.TotalTokenCount)
			}
		}
	}
	if !usageFound {
		t.Error("expected usage content in last update")
	}
}

func TestResponsesBasicReasoningResponse_Streaming(t *testing.T) {
	const input = `
            {
              "input":[{
                "type":"message",
                "role":"user",
                "content":[{
                  "type":"input_text",
                  "text":"Calculate the sum of the first 5 positive integers."
                }]
              }],
              "model": "o4-mini",
              "stream": true
            }
            `

	// Compressed down for testing purposes
	const output = `event: response.created
data: {"type":"response.created","sequence_number":0,"response":{"id":"resp_68b5ebab461881969ed94149372c2a530698ecbf1b9f2704","object":"response","created_at":1756752811,"status":"in_progress","background":false,"error":null,"incomplete_details":null,"instructions":null,"max_output_tokens":null,"max_tool_calls":null,"model":"o4-mini-2025-04-16","output":[],"parallel_tool_calls":true,"previous_response_id":null,"prompt_cache_key":null,"reasoning":{"effort":"low","summary":"detailed"},"safety_identifier":null,"service_tier":"auto","store":true,"temperature":1.0,"text":{"format":{"type":"text"},"verbosity":"medium"},"tool_choice":"auto","tools":[],"top_logprobs":0,"top_p":1.0,"truncation":"disabled","usage":null,"user":null,"metadata":{}}}

event: response.in_progress
data: {"type":"response.in_progress","sequence_number":1,"response":{"id":"resp_68b5ebab461881969ed94149372c2a530698ecbf1b9f2704","object":"response","created_at":1756752811,"status":"in_progress","background":false,"error":null,"incomplete_details":null,"instructions":null,"max_output_tokens":null,"max_tool_calls":null,"model":"o4-mini-2025-04-16","output":[],"parallel_tool_calls":true,"previous_response_id":null,"prompt_cache_key":null,"reasoning":{"effort":"low","summary":"detailed"},"safety_identifier":null,"service_tier":"auto","store":true,"temperature":1.0,"text":{"format":{"type":"text"},"verbosity":"medium"},"tool_choice":"auto","tools":[],"top_logprobs":0,"top_p":1.0,"truncation":"disabled","usage":null,"user":null,"metadata":{}}}

event: response.output_item.added
data: {"type":"response.output_item.added","sequence_number":2,"output_index":0,"item":{"id":"rs_68b5ebabc0088196afb9fa86b487732d0698ecbf1b9f2704","type":"reasoning","summary":[]}}

event: response.reasoning_summary_part.added
data: {"type":"response.reasoning_summary_part.added","sequence_number":3,"item_id":"rs_68b5ebabc0088196afb9fa86b487732d0698ecbf1b9f2704","output_index":0,"summary_index":0,"part":{"type":"summary_text","text":""}}

event: response.reasoning_summary_text.delta
data: {"type":"response.reasoning_summary_text.delta","sequence_number":4,"item_id":"rs_68b5ebabc0088196afb9fa86b487732d0698ecbf1b9f2704","output_index":0,"summary_index":0,"delta":"**Calcul","obfuscation":"sLkbFySM"}

event: response.reasoning_summary_text.delta
data: {"type":"response.reasoning_summary_text.delta","sequence_number":5,"item_id":"rs_68b5ebabc0088196afb9fa86b487732d0698ecbf1b9f2704","output_index":0,"summary_index":0,"delta":"ating","obfuscation":"dkm1f6DKqUj"}

event: response.reasoning_summary_text.delta
data: {"type":"response.reasoning_summary_text.delta","sequence_number":6,"item_id":"rs_68b5ebabc0088196afb9fa86b487732d0698ecbf1b9f2704","output_index":0,"summary_index":0,"delta":" a","obfuscation":"X8ahc2lfCf9eA1"}

event: response.reasoning_summary_text.delta
data: {"type":"response.reasoning_summary_text.delta","sequence_number":7,"item_id":"rs_68b5ebabc0088196afb9fa86b487732d0698ecbf1b9f2704","output_index":0,"summary_index":0,"delta":" simple","obfuscation":"1rLVyIaNl"}

event: response.reasoning_summary_text.delta
data: {"type":"response.reasoning_summary_text.delta","sequence_number":8,"item_id":"rs_68b5ebabc0088196afb9fa86b487732d0698ecbf1b9f2704","output_index":0,"summary_index":0,"delta":" sum","obfuscation":"jCK7mgNR80Re"}

event: response.reasoning_summary_text.done
data: {"type":"response.reasoning_summary_text.done","sequence_number":9,"item_id":"rs_68b5ebabc0088196afb9fa86b487732d0698ecbf1b9f2704","output_index":0,"summary_index":0,"text":"**Calculating a simple sum**"}

event: response.reasoning_summary_part.done
data: {"type":"response.reasoning_summary_part.done","sequence_number":10,"item_id":"rs_68b5ebabc0088196afb9fa86b487732d0698ecbf1b9f2704","output_index":0,"summary_index":0,"part":{"type":"summary_text","text":"**Calculating a simple sum**"}}

event: response.output_item.done
data: {"type":"response.output_item.done","sequence_number":11,"output_index":0,"item":{"id":"rs_68b5ebabc0088196afb9fa86b487732d0698ecbf1b9f2704","type":"reasoning","summary":[{"type":"summary_text","text":"**Calculating a simple sum**"}]}}

event: response.output_item.added
data: {"type":"response.output_item.added","sequence_number":12,"output_index":1,"item":{"id":"msg_68b5ebae5a708196b74b94f22ca8995e0698ecbf1b9f2704","type":"message","status":"in_progress","content":[],"role":"assistant"}}

event: response.content_part.added
data: {"type":"response.content_part.added","sequence_number":13,"item_id":"msg_68b5ebae5a708196b74b94f22ca8995e0698ecbf1b9f2704","output_index":1,"content_index":0,"part":{"type":"output_text","annotations":[],"logprobs":[],"text":""}}

event: response.output_text.delta
data: {"type":"response.output_text.delta","sequence_number":14,"item_id":"msg_68b5ebae5a708196b74b94f22ca8995e0698ecbf1b9f2704","output_index":1,"content_index":0,"delta":"The","logprobs":[],"obfuscation":"japg2KaCkjNsp"}

event: response.output_text.delta
data: {"type":"response.output_text.delta","sequence_number":15,"item_id":"msg_68b5ebae5a708196b74b94f22ca8995e0698ecbf1b9f2704","output_index":1,"content_index":0,"delta":" sum","logprobs":[],"obfuscation":"1BEqjKQ0KU41"}

event: response.output_text.delta
data: {"type":"response.output_text.delta","sequence_number":16,"item_id":"msg_68b5ebae5a708196b74b94f22ca8995e0698ecbf1b9f2704","output_index":1,"content_index":0,"delta":" of","logprobs":[],"obfuscation":"GUqom1rsdZsnT"}

event: response.output_text.delta
data: {"type":"response.output_text.delta","sequence_number":17,"item_id":"msg_68b5ebae5a708196b74b94f22ca8995e0698ecbf1b9f2704","output_index":1,"content_index":0,"delta":" the","logprobs":[],"obfuscation":"UmCms91yrTlg"}

event: response.output_text.delta
data: {"type":"response.output_text.delta","sequence_number":18,"item_id":"msg_68b5ebae5a708196b74b94f22ca8995e0698ecbf1b9f2704","output_index":1,"content_index":0,"delta":" first","logprobs":[],"obfuscation":"AyNbZpfTXo"}

event: response.output_text.delta
data: {"type":"response.output_text.delta","sequence_number":19,"item_id":"msg_68b5ebae5a708196b74b94f22ca8995e0698ecbf1b9f2704","output_index":1,"content_index":0,"delta":" ","logprobs":[],"obfuscation":"tuyz4HkKODFQRtk"}

event: response.output_text.delta
data: {"type":"response.output_text.delta","sequence_number":20,"item_id":"msg_68b5ebae5a708196b74b94f22ca8995e0698ecbf1b9f2704","output_index":1,"content_index":0,"delta":"5","logprobs":[],"obfuscation":"QAwyISolmjXfTlc"}

event: response.output_text.delta
data: {"type":"response.output_text.delta","sequence_number":21,"item_id":"msg_68b5ebae5a708196b74b94f22ca8995e0698ecbf1b9f2704","output_index":1,"content_index":0,"delta":" positive","obfuscation":"2Euge1H"}

event: response.output_text.delta
data: {"type":"response.output_text.delta","sequence_number":22,"item_id":"msg_68b5ebae5a708196b74b94f22ca8995e0698ecbf1b9f2704","output_index":1,"content_index":0,"delta":" integers","obfuscation":"ih0Znt8"}

event: response.output_text.delta
data: {"type":"response.output_text.delta","sequence_number":23,"item_id":"msg_68b5ebae5a708196b74b94f22ca8995e0698ecbf1b9f2704","output_index":1,"content_index":0,"delta":" is","obfuscation":"oQihR5Pw8jRz5"}

event: response.output_text.delta
data: {"type":"response.output_text.delta","sequence_number":24,"item_id":"msg_68b5ebae5a708196b74b94f22ca8995e0698ecbf1b9f2704","output_index":1,"content_index":0,"delta":" 15","obfuscation":"7TdJ1FWlZF8lTd"}

event: response.output_text.delta
data: {"type":"response.output_text.delta","sequence_number":25,"item_id":"msg_68b5ebae5a708196b74b94f22ca8995e0698ecbf1b9f2704","output_index":1,"content_index":0,"delta":".","obfuscation":"x2VAJKlWI8qjgYq"}

event: response.output_text.done
data: {"type":"response.output_text.done","sequence_number":26,"item_id":"msg_68b5ebae5a708196b74b94f22ca8995e0698ecbf1b9f2704","output_index":1,"content_index":0,"text":"The sum of the first 5 positive integers is 15.","logprobs":[]}

event: response.content_part.done
data: {"type":"response.content_part.done","sequence_number":27,"item_id":"msg_68b5ebae5a708196b74b94f22ca8995e0698ecbf1b9f2704","output_index":1,"content_index":0,"part":{"type":"output_text","annotations":[],"logprobs":[],"text":"The sum of the first 5 positive integers is 15."}}

event: response.output_item.done
data: {"type":"response.output_item.done","sequence_number":28,"output_index":1,"item":{"id":"msg_68b5ebae5a708196b74b94f22ca8995e0698ecbf1b9f2704","type":"message","status":"completed","content":[{"type":"output_text","annotations":[],"logprobs":[],"text":"The sum of the first 5 positive integers is 15."}],"role":"assistant"}}

event: response.completed
data: {"type":"response.completed","sequence_number":29,"response":{"id":"resp_68b5ebab461881969ed94149372c2a530698ecbf1b9f2704","object":"response","created_at":1756752811,"status":"completed","background":false,"error":null,"incomplete_details":null,"instructions":null,"max_output_tokens":null,"max_tool_calls":null,"model":"o4-mini-2025-04-16","output":[{"id":"rs_68b5ebabc0088196afb9fa86b487732d0698ecbf1b9f2704","type":"reasoning","summary":[{"type":"summary_text","text":"**Calculating a simple sum**"}]},{"id":"msg_68b5ebae5a708196b74b94f22ca8995e0698ecbf1b9f2704","type":"message","status":"completed","content":[{"type":"output_text","annotations":[],"logprobs":[],"text":"The sum of the first 5 positive integers is 15."}],"role":"assistant"}],"parallel_tool_calls":true,"previous_response_id":null,"prompt_cache_key":null,"reasoning":{"effort":"low","summary":"detailed"},"safety_identifier":null,"service_tier":"default","store":true,"temperature":1.0,"text":{"format":{"type":"text"},"verbosity":"medium"},"tool_choice":"auto","tools":[],"top_logprobs":0,"top_p":1.0,"truncation":"disabled","usage":{"input_tokens":17,"input_tokens_details":{"cached_tokens":0},"output_tokens":122,"output_tokens_details":{"reasoning_tokens":64},"total_tokens":139},"user":null,"metadata":{}}}

`

	server := newTestResponsesServerStreaming(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "o4-mini")

	var updates []*agent.ResponseUpdate
	for update, err := range a.RunText(t.Context(), "Calculate the sum of the first 5 positive integers.", agent.Stream(true)) {
		if err != nil {
			t.Fatalf("error = %v", err)
		}
		updates = append(updates, update)
	}

	// Verify we got expected number of updates (30 based on C# test)
	if len(updates) != 30 {
		t.Errorf("expected 30 updates, got %d", len(updates))
	}

	// Concatenate all assistant text from updates
	var fullText strings.Builder
	for _, update := range updates {
		if update.Role == message.RoleAssistant {
			for _, content := range update.Contents {
				if tc, ok := content.(*message.TextContent); ok {
					fullText.WriteString(tc.Text)
				}
			}
		}
	}

	expected := "The sum of the first 5 positive integers is 15."
	if fullText.String() != expected {
		t.Errorf("expected text %q, got %q", expected, fullText.String())
	}

	// Verify reasoning content exists in the stream
	var reasoningFound bool
	for _, update := range updates {
		for _, content := range update.Contents {
			if _, ok := content.(*message.TextReasoningContent); ok {
				reasoningFound = true
				break
			}
		}
		if reasoningFound {
			break
		}
	}
	if !reasoningFound {
		t.Error("expected reasoning content in updates")
	}

	// Verify usage content
	var usageFound bool
	for _, content := range updates[len(updates)-1].Contents {
		if uc, ok := content.(*message.UsageContent); ok {
			usageFound = true
			if uc.Details.InputTokenCount != 17 {
				t.Errorf("expected InputTokenCount 17, got %d", uc.Details.InputTokenCount)
			}
			if uc.Details.OutputTokenCount != 122 {
				t.Errorf("expected OutputTokenCount 122, got %d", uc.Details.OutputTokenCount)
			}
			if uc.Details.TotalTokenCount != 139 {
				t.Errorf("expected TotalTokenCount 139, got %d", uc.Details.TotalTokenCount)
			}
		}
	}
	if !usageFound {
		t.Error("expected usage content in last update")
	}
}

func TestResponsesReasoningSummary_NonStreaming(t *testing.T) {
	const input = `
            {
                "model":"o4-mini",
                "input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]}]
            }
            `
	const output = `
            {
                "id":"resp_reasoningsummary",
                "object":"response",
                "created_at":1741891428,
                "status":"completed",
                "error":null,
                "incomplete_details":null,
                "model":"o4-mini-2025-04-16",
                "output":[
                    {
                        "id":"rs_reasoningsummary",
                        "type":"reasoning",
                        "summary":[{"type":"summary_text","text":"**Calculating a simple sum**"}],
                        "content":[]
                    },
                    {
                        "type":"message",
                        "id":"msg_reasoningsummary",
                        "status":"completed",
                        "role":"assistant",
                        "content":[{"type":"output_text","text":"The sum is 15.","annotations":[]}]
                    }
                ]
            }
            `

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "o4-mini")

	resp, err := a.RunText(t.Context(), "hello").Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}

	var summaryText string
	for _, msg := range resp.Messages {
		for _, content := range msg.Contents {
			if rc, ok := content.(*message.TextReasoningContent); ok && rc.Text != "" {
				summaryText = rc.Text
			}
		}
	}
	if summaryText != "**Calculating a simple sum**" {
		t.Errorf("expected reasoning summary text %q, got %q", "**Calculating a simple sum**", summaryText)
	}
}

func TestResponsesChatOptions_Model_OverridesClientModel_NonStreaming(t *testing.T) {
	const input = `
            {
                "temperature":0.5,
                "input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]}],
                "model":"gpt-4o",
                "max_output_tokens":10
            }
            `
	const output = `
            {
              "id": "resp_67d327649b288191aeb46a824e49dc40058a5e08c46a181d",
              "object": "response",
              "created_at": 1727888631,
              "status": "completed",
              "model": "gpt-4o-2024-08-06",
              "output": [
                {
                  "type": "message",
                  "id": "msg_67d32764fcdc8191bcf2e444d4088804058a5e08c46a181d",
                  "status": "completed",
                  "role": "assistant",
                  "content": [
                    {
                      "type": "output_text",
                      "text": "Hello! How can I assist you today?",
                      "annotations": []
                    }
                  ]
                }
              ],
              "usage": {
                "input_tokens": 8,
                "output_tokens": 9,
                "total_tokens": 17
              }
            }
            `

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	// Create client with gpt-4o-mini model
	a := newTestResponsesClient(server, "gpt-4o-mini")

	// Override with gpt-4o in options
	resp, err := a.RunText(
		t.Context(), "hello",
		openaiprovider.ResponsesNewParams(responses.ResponseNewParams{
			Model:           "gpt-4o",
			MaxOutputTokens: openai.Int(10),
			Temperature:     openai.Float(0.5),
		}),
	).Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}

	// Verify the response contains the expected content
	if len(resp.Messages) != 1 {
		t.Fatalf("expected 1 message, got %d", len(resp.Messages))
	}
	// (removed ID check as Message.ID is now set to message ID from output, not response ID)
}

func TestResponsesMultipleMessages_NonStreaming(t *testing.T) {
	const input = `
            {
                "temperature": 0.25,
                "input": [
                    {
                        "type": "message",
                        "role": "user",
                        "content": [{"type": "input_text", "text": "hello!"}]
                    },
                    {
                        "type": "message",
                        "role": "assistant",
						"content": [{"type": "output_text", "text": "hi, how are you?", "annotations": []}],
						"id": "msg_local_1",
						"status": "completed"
                    },
                    {
                        "type": "message",
                        "role": "user",
                        "content": [{"type": "input_text", "text": "i'm good. how are you?"}]
                    }
                ],
                "model": "gpt-4o-mini"
            }
            `
	const output = `
            {
              "id": "resp_ADyV17bXeSm5rzUx3n46O7m3M0o3P",
              "object": "response",
              "created_at": 1727894187,
              "status": "completed",
              "model": "gpt-4o-mini-2024-07-18",
              "output": [
                {
                  "type": "message",
                  "id": "msg_ADyV17bXeSm5rzUx3n46O7m3M0o3P",
                  "status": "completed",
                  "role": "assistant",
                  "content": [
                    {
                      "type": "output_text",
                      "text": "I'm doing well, thank you! What's on your mind today?",
                      "annotations": []
                    }
                  ]
                }
              ],
              "usage": {
                "input_tokens": 42,
                "output_tokens": 15,
                "total_tokens": 57
              }
            }
            `
	want := []*message.Message{
		{
			ID:        "msg_ADyV17bXeSm5rzUx3n46O7m3M0o3P",
			Role:      message.RoleAssistant,
			CreatedAt: time.Unix(1727894187, 0),
			Contents: []message.Content{
				&message.TextContent{
					Text: "I'm doing well, thank you! What's on your mind today?",
				},
				&message.UsageContent{
					Details: message.UsageDetails{
						InputTokenCount:  42,
						OutputTokenCount: 15,
						TotalTokenCount:  57,
					},
				},
			},
		},
	}

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")

	messages := []*message.Message{
		{Role: message.RoleUser, Contents: []message.Content{&message.TextContent{Text: "hello!"}}},
		{Role: message.RoleAssistant, Contents: []message.Content{&message.TextContent{Text: "hi, how are you?"}}},
		{Role: message.RoleUser, Contents: []message.Content{&message.TextContent{Text: "i'm good. how are you?"}}},
	}

	resp, err := a.Run(
		t.Context(), messages,
		openaiprovider.ResponsesNewParams(responses.ResponseNewParams{
			Temperature: openai.Float(0.25),
		}),
	).Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}
	if err := messagetest.MessagesEqual(resp.Messages, want); err != nil {
		t.Error(err)
	}
}

func TestResponsesAssistantReplayPreservesContentOrder(t *testing.T) {
	const input = `
			{
				"input": [
					{
						"type": "message",
						"role": "assistant",
						"content": [{"type": "output_text", "text": "Before tool.", "annotations": []}],
						"id": "msg_local_0",
						"status": "completed"
					},
					{
						"type": "function_call",
						"call_id": "call_abc123",
						"name": "get_weather",
						"arguments": "{\"location\":\"Seattle\"}"
					},
					{
						"type": "message",
						"role": "assistant",
						"content": [{"type": "output_text", "text": "After tool.", "annotations": []}],
						"id": "msg_local_2",
						"status": "completed"
					}
				],
				"model": "gpt-4o-mini"
			}
			`
	const output = `
			{
			  "id": "resp_test",
			  "object": "response",
			  "created_at": 1727894187,
			  "status": "completed",
			  "model": "gpt-4o-mini-2024-07-18",
			  "output": [{
				  "type": "message",
				  "id": "msg_test",
				  "status": "completed",
				  "role": "assistant",
				  "content": [{"type": "output_text", "text": "done", "annotations": []}]
			  }]
			}
			`

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")
	messages := []*message.Message{
		{Role: message.RoleAssistant, Contents: []message.Content{
			&message.TextContent{Text: "Before tool."},
			&message.FunctionCallContent{CallID: "call_abc123", Name: "get_weather", Arguments: `{"location":"Seattle"}`},
			&message.TextContent{Text: "After tool."},
		}},
	}

	if _, err := a.Run(t.Context(), messages).Collect(); err != nil {
		t.Fatalf("error = %v", err)
	}
}

func TestResponsesAssistantReplayPreservesHostedToolItems(t *testing.T) {
	rawItems := []struct {
		content message.Content
		rawJSON string
	}{
		{
			content: &message.CodeInterpreterToolResultContent{CallID: "ci_1"},
			rawJSON: `{"type":"code_interpreter_call","id":"ci_1","container_id":"container","status":"completed","code":"print(1)","outputs":[]}`,
		},
		{
			content: &message.ImageGenerationToolResultContent{CallID: "ig_1"},
			rawJSON: `{"type":"image_generation_call","id":"ig_1","status":"completed","result":"aW1hZ2U="}`,
		},
		{
			content: &message.WebSearchToolResultContent{CallID: "ws_1"},
			rawJSON: `{"type":"web_search_call","id":"ws_1","status":"completed","action":{"type":"search","queries":["query"]}}`,
		},
		{
			content: &message.MCPServerToolResultContent{CallID: "mcp_1"},
			rawJSON: `{"type":"mcp_call","id":"mcp_1","server_label":"server","name":"tool","arguments":"{}","output":"ok","error":null}`,
		},
	}

	for i := range rawItems {
		var raw any
		switch i {
		case 0:
			raw = new(responses.ResponseCodeInterpreterToolCall)
		case 1:
			raw = new(responses.ResponseOutputItemImageGenerationCall)
		case 2:
			raw = new(responses.ResponseFunctionWebSearch)
		case 3:
			raw = new(responses.ResponseOutputItemMcpCall)
		}
		if err := json.Unmarshal([]byte(rawItems[i].rawJSON), raw); err != nil {
			t.Fatal(err)
		}
		rawItems[i].content.Header().RawRepresentation = reflect.ValueOf(raw).Elem().Interface()
	}

	var captured map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
			t.Fatal(err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp","object":"response","created_at":1,"status":"completed","model":"gpt-4o-mini","output":[]}`)
	}))
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")
	contents := make(message.Contents, len(rawItems))
	for i := range rawItems {
		contents[i] = rawItems[i].content
	}
	if _, err := a.Run(t.Context(), []*message.Message{{Role: message.RoleAssistant, Contents: contents}}).Collect(); err != nil {
		t.Fatal(err)
	}

	input, ok := captured["input"].([]any)
	if !ok || len(input) != len(rawItems) {
		t.Fatalf("input = %#v", captured["input"])
	}
	wantTypes := []string{"code_interpreter_call", "image_generation_call", "web_search_call", "mcp_call"}
	for i, wantType := range wantTypes {
		item, ok := input[i].(map[string]any)
		if !ok || item["type"] != wantType {
			t.Fatalf("input[%d] = %#v, want type %q", i, input[i], wantType)
		}
	}
}

// A replayed assistant turn from client-side history must carry back the
// citations its text originally arrived with, so the Responses API sees the
// same annotations on round-trip. This is the inverse of populateAnnotations.
func TestResponsesAssistantReplayRoundTripsCitationAnnotations(t *testing.T) {
	start, end := 0, 5
	contents := message.Contents{
		&message.TextContent{
			Text: "hello world",
			ContentHeader: message.ContentHeader{
				Annotations: []message.Annotation{
					&message.CitationAnnotation{
						Title:            "Example",
						URL:              "https://example.com",
						AnnotatedRegions: message.AnnotatedRegions{&message.TextSpanAnnotatedRegion{StartIndex: &start, EndIndex: &end}},
					},
					&message.CitationAnnotation{
						FileID: "file_123",
						Title:  "doc.pdf",
					},
				},
			},
		},
	}

	var captured map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
			t.Fatal(err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp","object":"response","created_at":1,"status":"completed","model":"gpt-4o-mini","output":[]}`)
	}))
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")
	if _, err := a.Run(t.Context(), []*message.Message{{Role: message.RoleAssistant, Contents: contents}}).Collect(); err != nil {
		t.Fatal(err)
	}

	input, ok := captured["input"].([]any)
	if !ok || len(input) != 1 {
		t.Fatalf("input = %#v", captured["input"])
	}
	item, _ := input[0].(map[string]any)
	textContents, _ := item["content"].([]any)
	if len(textContents) != 1 {
		t.Fatalf("assistant content = %#v, want one output_text", item["content"])
	}
	outputText, _ := textContents[0].(map[string]any)
	anns, _ := outputText["annotations"].([]any)
	if len(anns) != 2 {
		t.Fatalf("annotations = %#v, want url_citation and file_citation", outputText["annotations"])
	}
	url, _ := anns[0].(map[string]any)
	if url["type"] != "url_citation" || url["url"] != "https://example.com" || url["title"] != "Example" {
		t.Errorf("url citation = %#v", url)
	}
	if url["start_index"] != float64(0) || url["end_index"] != float64(5) {
		t.Errorf("url citation span = [%v, %v), want [0, 5)", url["start_index"], url["end_index"])
	}
	file, _ := anns[1].(map[string]any)
	if file["type"] != "file_citation" || file["file_id"] != "file_123" || file["filename"] != "doc.pdf" {
		t.Errorf("file citation = %#v", file)
	}
}

func TestResponsesAssistantReplayReconstructsPersistedMCPContents(t *testing.T) {
	original := message.Contents{
		&message.ToolApprovalRequestContent{
			RequestID: "approval_1",
			ToolCall: &message.MCPServerToolCallContent{
				CallID:     "approval_1",
				Name:       "review_issue",
				ServerName: "github",
				Arguments:  `{"number":42}`,
			},
		},
		&message.MCPServerToolCallContent{
			CallID:     "mcp_1",
			Name:       "get_issue",
			ServerName: "github",
			Arguments:  `{"number":42}`,
		},
		&message.MCPServerToolResultContent{
			CallID:  "mcp_1",
			Outputs: message.Contents{&message.TextContent{Text: "issue 42"}},
		},
	}
	data, err := json.Marshal(original)
	if err != nil {
		t.Fatal(err)
	}
	var persisted message.Contents
	if err := json.Unmarshal(data, &persisted); err != nil {
		t.Fatal(err)
	}

	var captured map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
			t.Fatal(err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp","object":"response","created_at":1,"status":"completed","model":"gpt-4o-mini","output":[]}`)
	}))
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")
	if _, err := a.Run(t.Context(), []*message.Message{{Role: message.RoleAssistant, Contents: persisted}}).Collect(); err != nil {
		t.Fatal(err)
	}

	input, ok := captured["input"].([]any)
	if !ok || len(input) != 2 {
		t.Fatalf("input = %#v", captured["input"])
	}
	approval, _ := input[0].(map[string]any)
	if approval["type"] != "mcp_approval_request" || approval["id"] != "approval_1" || approval["server_label"] != "github" {
		t.Fatalf("approval item = %#v", approval)
	}
	mcpCall, _ := input[1].(map[string]any)
	if mcpCall["type"] != "mcp_call" || mcpCall["id"] != "mcp_1" || mcpCall["output"] != "issue 42" {
		t.Fatalf("MCP item = %#v", mcpCall)
	}
}

func TestResponsesAssistantReplayDeduplicatesFileSearchItem(t *testing.T) {
	var item responses.ResponseFileSearchToolCall
	if err := json.Unmarshal([]byte(`{"type":"file_search_call","id":"fs_1","status":"completed","queries":["query"],"results":[]}`), &item); err != nil {
		t.Fatal(err)
	}
	contents := message.Contents{
		&message.TextContent{ContentHeader: message.ContentHeader{RawRepresentation: item}, Text: "first"},
		&message.TextContent{ContentHeader: message.ContentHeader{RawRepresentation: item}, Text: "second"},
	}

	var captured map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
			t.Fatal(err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp","object":"response","created_at":1,"status":"completed","model":"gpt-4o-mini","output":[]}`)
	}))
	defer server.Close()

	if _, err := newTestResponsesClient(server, "gpt-4o-mini").Run(t.Context(), []*message.Message{{Role: message.RoleAssistant, Contents: contents}}).Collect(); err != nil {
		t.Fatal(err)
	}
	input, ok := captured["input"].([]any)
	if !ok || len(input) != 1 {
		t.Fatalf("input = %#v", captured["input"])
	}
	fileSearch, _ := input[0].(map[string]any)
	if fileSearch["type"] != "file_search_call" || fileSearch["id"] != "fs_1" {
		t.Fatalf("file search item = %#v", fileSearch)
	}
}

func TestResponsesMCPApprovalResponsePreservesUserContentOrder(t *testing.T) {
	const input = `
            {
              "input":[
                {"type":"message","role":"user","content":[{"type":"input_text","text":"before"}]},
                {"type":"mcp_approval_response","approval_request_id":"approval_1","approve":true,"reason":"trusted"},
                {"type":"message","role":"user","content":[{"type":"input_text","text":"after"}]}
              ],
              "model":"gpt-4o-mini"
            }
            `
	const output = `
            {
              "id":"resp_test",
              "object":"response",
              "created_at":1727894187,
              "status":"completed",
              "model":"gpt-4o-mini",
              "output":[]
            }
            `

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")
	approval := &message.ToolApprovalResponseContent{
		RequestID: "approval_1",
		Approved:  true,
		Reason:    "trusted",
		ToolCall: &message.MCPServerToolCallContent{
			CallID:     "call_1",
			Name:       "lookup",
			ServerName: "server",
		},
	}
	messages := []*message.Message{{
		Role: message.RoleUser,
		Contents: message.Contents{
			&message.TextContent{Text: "before"},
			approval,
			&message.TextContent{Text: "after"},
		},
	}}
	if _, err := a.Run(t.Context(), messages).Collect(); err != nil {
		t.Fatal(err)
	}
}

func TestResponsesDataContentMessage_Image_NonStreaming(t *testing.T) {
	// A minimal 1x1 PNG image as a data URI (red pixel)
	_ = "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8DwHwAFBQIAX8jx0gAAAABJRU5ErkJggg=="

	input := `
            {
              "input": [
                {
                  "type": "message",
                  "role": "user",
                  "content": [
                    {
                      "type": "input_text",
                      "text": "What does this logo say?"
                    },
                    {
                      "type": "input_image",
                      "image_url": "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8DwHwAFBQIAX8jx0gAAAABJRU5ErkJggg==",
                      "detail": "high"
                    }
                  ]
                }
              ],
              "model": "gpt-4o-mini"
            }
            `
	const output = `
            {
              "id": "resp_BHaQ3nkeSDGhLzLya3mGbB1EXSqve",
              "object": "response",
              "created_at": 1743531271,
              "status": "completed",
              "model": "gpt-4o-mini-2024-07-18",
              "output": [
                {
                  "type": "message",
                  "id": "msg_BHaQ3nkeSDGhLzLya3mGbB1EXSqve",
                  "status": "completed",
                  "role": "assistant",
                  "content": [
                    {
                      "type": "output_text",
                      "text": "The logo says \".NET\", which is a software development framework created by Microsoft.",
                      "annotations": []
                    }
                  ]
                }
              ],
              "usage": {
                "input_tokens": 8513,
                "output_tokens": 56,
                "total_tokens": 8569
              }
            }
            `

	want := []*message.Message{
		{
			ID:        "msg_BHaQ3nkeSDGhLzLya3mGbB1EXSqve",
			Role:      message.RoleAssistant,
			CreatedAt: time.Unix(1743531271, 0),
			Contents: []message.Content{
				&message.TextContent{
					Text: "The logo says \".NET\", which is a software development framework created by Microsoft.",
				},
				&message.UsageContent{
					Details: message.UsageDetails{
						InputTokenCount:  8513,
						OutputTokenCount: 56,
						TotalTokenCount:  8569,
					},
				},
			},
		},
	}

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")

	// Create DataContent from the data URI
	dataContent := &message.DataContent{
		Data:      "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8DwHwAFBQIAX8jx0gAAAABJRU5ErkJggg==",
		MediaType: "image/png",
	}
	// Add "detail" to AdditionalProperties
	dataContent.AdditionalProperties = map[string]any{
		"detail": "high",
	}

	messages := []*message.Message{
		{
			Role: message.RoleUser,
			Contents: []message.Content{
				&message.TextContent{Text: "What does this logo say?"},
				dataContent,
			},
		},
	}

	resp, err := a.Run(t.Context(), messages).Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}
	if err := messagetest.MessagesEqual(resp.Messages, want); err != nil {
		t.Error(err)
	}
}

func TestResponsesUriContentMessage_Image_ForwardsFileID(t *testing.T) {
	// An image referenced by an already-uploaded file_id must be forwarded
	// alongside image_url and detail, matching the Python reference.
	const input = `
            {
              "input": [
                {
                  "type": "message",
                  "role": "user",
                  "content": [
                    {
                      "type": "input_image",
                      "image_url": "https://x/img.png",
                      "detail": "high",
                      "file_id": "file-abc"
                    }
                  ]
                }
              ],
              "model": "gpt-4o-mini"
            }
            `
	const output = `
            {
              "id": "resp_img_fileid",
              "object": "response",
              "created_at": 1743531271,
              "status": "completed",
              "model": "gpt-4o-mini-2024-07-18",
              "output": [
                {
                  "type": "message",
                  "id": "msg_img_fileid",
                  "status": "completed",
                  "role": "assistant",
                  "content": [
                    {"type": "output_text", "text": "ok", "annotations": []}
                  ]
                }
              ]
            }
            `

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")

	uriContent := &message.URIContent{
		URI:       "https://x/img.png",
		MediaType: "image/png",
	}
	uriContent.AdditionalProperties = map[string]any{
		"detail":  "high",
		"file_id": "file-abc",
	}

	messages := []*message.Message{
		{
			Role:     message.RoleUser,
			Contents: []message.Content{uriContent},
		},
	}

	if _, err := a.Run(t.Context(), messages).Collect(); err != nil {
		t.Fatalf("error = %v", err)
	}
}

func TestResponsesDataContentMessage_Image_ForwardsFileID(t *testing.T) {
	const input = `
            {
              "input": [
                {
                  "type": "message",
                  "role": "user",
                  "content": [
                    {
                      "type": "input_image",
                      "image_url": "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8DwHwAFBQIAX8jx0gAAAABJRU5ErkJggg==",
                      "detail": "high",
                      "file_id": "file-abc"
                    }
                  ]
                }
              ],
              "model": "gpt-4o-mini"
            }
            `
	const output = `
            {
              "id": "resp_img_fileid",
              "object": "response",
              "created_at": 1743531271,
              "status": "completed",
              "model": "gpt-4o-mini-2024-07-18",
              "output": [
                {
                  "type": "message",
                  "id": "msg_img_fileid",
                  "status": "completed",
                  "role": "assistant",
                  "content": [
                    {"type": "output_text", "text": "ok", "annotations": []}
                  ]
                }
              ]
            }
            `

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")

	dataContent := &message.DataContent{
		Data:      "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8DwHwAFBQIAX8jx0gAAAABJRU5ErkJggg==",
		MediaType: "image/png",
	}
	dataContent.AdditionalProperties = map[string]any{
		"detail":  "high",
		"file_id": "file-abc",
	}

	messages := []*message.Message{
		{
			Role:     message.RoleUser,
			Contents: []message.Content{dataContent},
		},
	}

	if _, err := a.Run(t.Context(), messages).Collect(); err != nil {
		t.Fatalf("error = %v", err)
	}
}

func TestResponsesUriContentMessage_Image_NoFileID_OmitsField(t *testing.T) {
	// Without a file_id in AdditionalProperties, no file_id field is emitted.
	const input = `
            {
              "input": [
                {
                  "type": "message",
                  "role": "user",
                  "content": [
                    {
                      "type": "input_image",
                      "image_url": "https://x/img.png",
                      "detail": "high"
                    }
                  ]
                }
              ],
              "model": "gpt-4o-mini"
            }
            `
	const output = `
            {
              "id": "resp_img_nofileid",
              "object": "response",
              "created_at": 1743531271,
              "status": "completed",
              "model": "gpt-4o-mini-2024-07-18",
              "output": [
                {
                  "type": "message",
                  "id": "msg_img_nofileid",
                  "status": "completed",
                  "role": "assistant",
                  "content": [
                    {"type": "output_text", "text": "ok", "annotations": []}
                  ]
                }
              ]
            }
            `

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")

	uriContent := &message.URIContent{
		URI:       "https://x/img.png",
		MediaType: "image/png",
	}
	uriContent.AdditionalProperties = map[string]any{"detail": "high"}

	messages := []*message.Message{
		{
			Role:     message.RoleUser,
			Contents: []message.Content{uriContent},
		},
	}

	if _, err := a.Run(t.Context(), messages).Collect(); err != nil {
		t.Fatalf("error = %v", err)
	}
}

func TestResponsesReasoningTextDelta_Streaming(t *testing.T) {
	const input = `
            {
              "input":[{
                "type":"message",
                "role":"user",
                "content":[{
                  "type":"input_text",
                  "text":"Solve this problem step by step."
                }]
              }],
              "model": "o4-mini",
              "stream": true
            }
            `

	const output = `event: response.created
data: {"type":"response.created","sequence_number":0,"response":{"id":"resp_reasoning123","object":"response","created_at":1756752900,"status":"in_progress","model":"o4-mini-2025-04-16","output":[],"reasoning":{"effort":"medium"}}}

event: response.in_progress
data: {"type":"response.in_progress","sequence_number":1,"response":{"id":"resp_reasoning123","object":"response","created_at":1756752900,"status":"in_progress","model":"o4-mini-2025-04-16","output":[]}}

event: response.output_item.added
data: {"type":"response.output_item.added","sequence_number":2,"output_index":0,"item":{"id":"rs_reasoning123","type":"reasoning","text":""}}

event: response.reasoning_text.delta
data: {"type":"response.reasoning_text.delta","sequence_number":3,"item_id":"rs_reasoning123","output_index":0,"delta":"First, "}

event: response.reasoning_text.delta
data: {"type":"response.reasoning_text.delta","sequence_number":4,"item_id":"rs_reasoning123","output_index":0,"delta":"let's analyze "}

event: response.reasoning_text.delta
data: {"type":"response.reasoning_text.delta","sequence_number":5,"item_id":"rs_reasoning123","output_index":0,"delta":"the problem."}

event: response.reasoning_text.done
data: {"type":"response.reasoning_text.done","sequence_number":6,"item_id":"rs_reasoning123","output_index":0,"text":"First, let's analyze the problem."}

event: response.output_item.done
data: {"type":"response.output_item.done","sequence_number":7,"output_index":0,"item":{"id":"rs_reasoning123","type":"reasoning","text":"First, let's analyze the problem."}}

event: response.output_item.added
data: {"type":"response.output_item.added","sequence_number":8,"output_index":1,"item":{"id":"msg_reasoning123","type":"message","status":"in_progress","content":[],"role":"assistant"}}

event: response.content_part.added
data: {"type":"response.content_part.added","sequence_number":9,"item_id":"msg_reasoning123","output_index":1,"content_index":0,"part":{"type":"output_text","annotations":[],"text":""}}

event: response.output_text.delta
data: {"type":"response.output_text.delta","sequence_number":10,"item_id":"msg_reasoning123","output_index":1,"content_index":0,"delta":"The solution is 42."}

event: response.output_text.done
data: {"type":"response.output_text.done","sequence_number":11,"item_id":"msg_reasoning123","output_index":1,"content_index":0,"text":"The solution is 42."}

event: response.content_part.done
data: {"type":"response.content_part.done","sequence_number":12,"item_id":"msg_reasoning123","output_index":1,"content_index":0,"part":{"type":"output_text","annotations":[],"text":"The solution is 42."}}

event: response.output_item.done
data: {"type":"response.output_item.done","sequence_number":13,"output_index":1,"item":{"id":"msg_reasoning123","type":"message","status":"completed","content":[{"type":"output_text","annotations":[],"text":"The solution is 42."}],"role":"assistant"}}

event: response.completed
data: {"type":"response.completed","sequence_number":14,"response":{"id":"resp_reasoning123","object":"response","created_at":1756752900,"status":"completed","model":"o4-mini-2025-04-16","output":[{"id":"rs_reasoning123","type":"reasoning","text":"First, let's analyze the problem."},{"id":"msg_reasoning123","type":"message","status":"completed","content":[{"type":"output_text","annotations":[],"text":"The solution is 42."}],"role":"assistant"}],"usage":{"input_tokens":10,"output_tokens":25,"total_tokens":35}}}

`

	server := newTestResponsesServerStreaming(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "o4-mini")

	var updates []*agent.ResponseUpdate
	for update, err := range a.RunText(t.Context(), "Solve this problem step by step.", agent.Stream(true)) {
		if err != nil {
			t.Fatalf("error = %v", err)
		}
		updates = append(updates, update)
	}

	// Verify we got expected number of updates (15 based on C# test)
	if len(updates) != 15 {
		t.Errorf("expected 15 updates, got %d", len(updates))
	}

	// Concatenate all assistant text from updates
	var assistantText strings.Builder
	for _, update := range updates {
		if update.Role == message.RoleAssistant {
			for _, content := range update.Contents {
				if tc, ok := content.(*message.TextContent); ok {
					assistantText.WriteString(tc.Text)
				}
			}
		}
	}

	if assistantText.String() != "The solution is 42." {
		t.Errorf("expected assistant text 'The solution is 42.', got %q", assistantText.String())
	}

	// Verify all updates have correct metadata
	responseID := "resp_reasoning123"
	createdAt := time.Unix(1756752900, 0)
	for i, update := range updates {
		if update.ResponseID != responseID {
			t.Errorf("update %d: expected ResponseId %s, got %s", i, responseID, update.ResponseID)
		}
		if !update.CreatedAt.Equal(createdAt) {
			t.Errorf("update %d: expected CreatedAt %v, got %v", i, createdAt, update.CreatedAt)
		}
	}

	// Verify reasoning text delta updates (indices 3-5)
	var reasoningText strings.Builder
	for i := 3; i <= 5; i++ {
		found := false
		for _, content := range updates[i].Contents {
			if tc, ok := content.(*message.TextReasoningContent); ok {
				reasoningText.WriteString(tc.Text)
				found = true
			}
		}
		if !found {
			t.Errorf("update %d: expected TextReasoningContent", i)
		}
	}

	if reasoningText.String() != "First, let's analyze the problem." {
		t.Errorf("expected reasoning text 'First, let's analyze the problem.', got %q", reasoningText.String())
	}

	// Verify usage content in last update
	var usageFound bool
	for _, content := range updates[len(updates)-1].Contents {
		if uc, ok := content.(*message.UsageContent); ok {
			usageFound = true
			if uc.Details.InputTokenCount != 10 {
				t.Errorf("expected InputTokenCount 10, got %d", uc.Details.InputTokenCount)
			}
			if uc.Details.OutputTokenCount != 25 {
				t.Errorf("expected OutputTokenCount 25, got %d", uc.Details.OutputTokenCount)
			}
			if uc.Details.TotalTokenCount != 35 {
				t.Errorf("expected TotalTokenCount 35, got %d", uc.Details.TotalTokenCount)
			}
		}
	}
	if !usageFound {
		t.Error("expected usage content in last update")
	}
}

// TestResponsesReasoningEncryptedContent_Streaming verifies that a completed
// reasoning item's encrypted content is carried through the streaming path so it
// can be replayed on the next turn when store=false (Include always adds reasoning
// encrypted content in that mode). Before the fix the reasoning
// response.output_item.done event fell through to the default case and its
// EncryptedContent was discarded.
func TestResponsesReasoningEncryptedContent_Streaming(t *testing.T) {
	const encrypted = "gAAAAABencrypted_reasoning_blob"

	const input = `
            {
              "store":false,
              "include":["reasoning.encrypted_content"],
              "input":[{
                "type":"message",
                "role":"user",
                "content":[{
                  "type":"input_text",
                  "text":"Solve this problem step by step."
                }]
              }],
              "model": "o4-mini",
              "stream": true
            }
            `

	const output = `event: response.created
data: {"type":"response.created","sequence_number":0,"response":{"id":"resp_enc123","object":"response","created_at":1756752900,"status":"in_progress","model":"o4-mini-2025-04-16","output":[],"reasoning":{"effort":"medium"}}}

event: response.in_progress
data: {"type":"response.in_progress","sequence_number":1,"response":{"id":"resp_enc123","object":"response","created_at":1756752900,"status":"in_progress","model":"o4-mini-2025-04-16","output":[]}}

event: response.output_item.added
data: {"type":"response.output_item.added","sequence_number":2,"output_index":0,"item":{"id":"rs_enc123","type":"reasoning","text":""}}

event: response.reasoning_text.delta
data: {"type":"response.reasoning_text.delta","sequence_number":3,"item_id":"rs_enc123","output_index":0,"delta":"Analyzing."}

event: response.reasoning_text.done
data: {"type":"response.reasoning_text.done","sequence_number":4,"item_id":"rs_enc123","output_index":0,"text":"Analyzing."}

event: response.output_item.done
data: {"type":"response.output_item.done","sequence_number":5,"output_index":0,"item":{"id":"rs_enc123","type":"reasoning","content":[{"type":"reasoning_text","text":"Analyzing."}],"encrypted_content":"gAAAAABencrypted_reasoning_blob"}}

event: response.output_item.added
data: {"type":"response.output_item.added","sequence_number":6,"output_index":1,"item":{"id":"msg_enc123","type":"message","status":"in_progress","content":[],"role":"assistant"}}

event: response.output_text.delta
data: {"type":"response.output_text.delta","sequence_number":7,"item_id":"msg_enc123","output_index":1,"content_index":0,"delta":"The solution is 42."}

event: response.output_text.done
data: {"type":"response.output_text.done","sequence_number":8,"item_id":"msg_enc123","output_index":1,"content_index":0,"text":"The solution is 42."}

event: response.output_item.done
data: {"type":"response.output_item.done","sequence_number":9,"output_index":1,"item":{"id":"msg_enc123","type":"message","status":"completed","content":[{"type":"output_text","annotations":[],"text":"The solution is 42."}],"role":"assistant"}}

event: response.completed
data: {"type":"response.completed","sequence_number":10,"response":{"id":"resp_enc123","object":"response","created_at":1756752900,"status":"completed","model":"o4-mini-2025-04-16","output":[{"id":"rs_enc123","type":"reasoning","content":[{"type":"reasoning_text","text":"Analyzing."}],"encrypted_content":"gAAAAABencrypted_reasoning_blob"},{"id":"msg_enc123","type":"message","status":"completed","content":[{"type":"output_text","annotations":[],"text":"The solution is 42."}],"role":"assistant"}],"usage":{"input_tokens":10,"output_tokens":25,"total_tokens":35}}}

`

	server := newTestResponsesServerStreaming(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "o4-mini")

	var updates []*agent.ResponseUpdate
	for update, err := range a.RunText(t.Context(), "Solve this problem step by step.", agent.Stream(true),
		openaiprovider.ResponsesNewParams(responses.ResponseNewParams{Store: openai.Bool(false)})) {
		if err != nil {
			t.Fatalf("error = %v", err)
		}
		updates = append(updates, update)
	}

	// The completed reasoning item must surface as a TextReasoningContent that
	// carries the encrypted content forward.
	var protectedData string
	var reasoningProperties map[string]any
	var reasoningText strings.Builder
	for _, update := range updates {
		for _, content := range update.Contents {
			if rc, ok := content.(*message.TextReasoningContent); ok {
				reasoningText.WriteString(rc.Text)
				if rc.ProtectedData != "" {
					protectedData = rc.ProtectedData
					reasoningProperties = rc.AdditionalProperties
				}
			}
		}
	}
	if protectedData != encrypted {
		t.Fatalf("expected reasoning ProtectedData %q, got %q", encrypted, protectedData)
	}
	if reasoningText.String() != "Analyzing." {
		t.Fatalf("expected streamed reasoning once, got %q", reasoningText.String())
	}
	if reasoningProperties["reasoningItemId"] != "rs_enc123" {
		t.Fatalf("reasoning item metadata = %#v", reasoningProperties)
	}

	var collected agent.Response
	for _, update := range updates {
		collected.Update(update)
	}
	collected.Coalesce()
	var collectedReasoning *message.TextReasoningContent
	for content := range collected.Contents() {
		if reasoning, ok := content.(*message.TextReasoningContent); ok {
			collectedReasoning = reasoning
			break
		}
	}
	if collectedReasoning == nil || collectedReasoning.AdditionalProperties["reasoningItemId"] != "rs_enc123" {
		t.Fatalf("collected reasoning = %#v", collectedReasoning)
	}

	// Round-trip: replaying the collected reasoning content on the next turn must
	// echo the encrypted content back as reasoning encrypted_content in the request.
	var capturedBody string
	replayServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("failed reading request body: %v", err)
		}
		capturedBody = string(body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp_enc456","object":"response","created_at":1756752901,"status":"completed","model":"o4-mini-2025-04-16","output":[{"type":"message","id":"msg_enc456","status":"completed","role":"assistant","content":[{"type":"output_text","text":"ok","annotations":[]}]}]}`)
	}))
	defer replayServer.Close()

	a2 := newTestResponsesClient(replayServer, "o4-mini")
	messages := []*message.Message{
		{Role: message.RoleUser, Contents: []message.Content{&message.TextContent{Text: "Solve this problem step by step."}}},
		{Role: message.RoleAssistant, Contents: []message.Content{
			&message.TextReasoningContent{
				ContentHeader: message.ContentHeader{AdditionalProperties: reasoningProperties},
				Text:          "Analyzing.",
				ProtectedData: protectedData,
			},
			&message.TextContent{Text: "The solution is 42."},
		}},
	}
	if _, err := a2.Run(t.Context(), messages).Collect(); err != nil {
		t.Fatalf("replay error = %v", err)
	}
	if !strings.Contains(capturedBody, `"encrypted_content":"`+encrypted+`"`) {
		t.Fatalf("expected replay request to carry encrypted_content %q, body = %s", encrypted, capturedBody)
	}
	if !strings.Contains(capturedBody, `"id":"rs_enc123"`) {
		t.Fatalf("expected replay request to carry reasoning item id, body = %s", capturedBody)
	}
	// summary is required by the Responses API even when empty.
	if !strings.Contains(capturedBody, `"summary":[]`) {
		t.Fatalf("expected replay request to include an (empty) reasoning summary, body = %s", capturedBody)
	}
	// Plaintext reasoning content must not be replayed on input.
	if strings.Contains(capturedBody, `"reasoning_text"`) {
		t.Fatalf("expected replay request to omit plaintext reasoning content, body = %s", capturedBody)
	}
}

// TestResponsesReasoningReplay_StoreTrue_SkipsReasoningItem verifies that when a
// reasoning item has no encrypted content (store=true), it is not replayed in the
// request. Under store=true the server retains the reasoning item by id, so
// re-sending it would fail with a duplicate-item error.
func TestResponsesReasoningReplay_StoreTrue_SkipsReasoningItem(t *testing.T) {
	var capturedBody string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("failed reading request body: %v", err)
		}
		capturedBody = string(body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp_store1","object":"response","created_at":1756752901,"status":"completed","model":"o4-mini-2025-04-16","output":[{"type":"message","id":"msg_store1","status":"completed","role":"assistant","content":[{"type":"output_text","text":"ok","annotations":[]}]}]}`)
	}))
	defer server.Close()

	a := newTestResponsesClient(server, "o4-mini")
	messages := []*message.Message{
		{Role: message.RoleUser, Contents: []message.Content{&message.TextContent{Text: "Solve this problem step by step."}}},
		{Role: message.RoleAssistant, Contents: []message.Content{
			// No ProtectedData: reasoning was stored server-side (store=true).
			&message.TextReasoningContent{Text: "Analyzing."},
			&message.TextContent{Text: "The solution is 42."},
		}},
	}
	if _, err := a.Run(t.Context(), messages).Collect(); err != nil {
		t.Fatalf("replay error = %v", err)
	}
	if strings.Contains(capturedBody, `"type":"reasoning"`) {
		t.Fatalf("expected reasoning item to be skipped under store=true, body = %s", capturedBody)
	}
}

func TestResponsesChatOptions_Model_OverridesClientModel_Streaming(t *testing.T) {
	const input = `
            {
                "temperature":0.5,
                "model":"gpt-4o",
                "input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]}],
                "stream":true,
                "max_output_tokens":20
            }
            `

	const output = `event: response.created
data: {"type":"response.created","response":{"id":"resp_streaming123","object":"response","created_at":1741891428,"status":"in_progress","model":"gpt-4o-2024-08-06","output":[]}}

event: response.in_progress
data: {"type":"response.in_progress","response":{"id":"resp_streaming123","object":"response","created_at":1741891428,"status":"in_progress","model":"gpt-4o-2024-08-06","output":[]}}

event: response.output_item.added
data: {"type":"response.output_item.added","output_index":0,"item":{"type":"message","id":"msg_streaming123","status":"in_progress","role":"assistant","content":[]}}

event: response.content_part.added
data: {"type":"response.content_part.added","item_id":"msg_streaming123","output_index":0,"content_index":0,"part":{"type":"output_text","text":"","annotations":[]}}

event: response.output_text.delta
data: {"type":"response.output_text.delta","item_id":"msg_streaming123","output_index":0,"content_index":0,"delta":"Hello!"}

event: response.output_text.done
data: {"type":"response.output_text.done","item_id":"msg_streaming123","output_index":0,"content_index":0,"text":"Hello!"}

event: response.content_part.done
data: {"type":"response.content_part.done","item_id":"msg_streaming123","output_index":0,"content_index":0,"part":{"type":"output_text","text":"Hello!","annotations":[]}}

event: response.output_item.done
data: {"type":"response.output_item.done","output_index":0,"item":{"type":"message","id":"msg_streaming123","status":"completed","role":"assistant","content":[{"type":"output_text","text":"Hello!","annotations":[]}]}}

event: response.completed
data: {"type":"response.completed","response":{"id":"resp_streaming123","object":"response","created_at":1741891428,"status":"completed","model":"gpt-4o-2024-08-06","output":[{"type":"message","id":"msg_streaming123","status":"completed","role":"assistant","content":[{"type":"output_text","text":"Hello!","annotations":[]}]}]}}

`

	server := newTestResponsesServerStreaming(t, input, output)
	defer server.Close()

	// Create client with gpt-4o-mini model
	a := newTestResponsesClient(server, "gpt-4o-mini")

	var updates []*agent.ResponseUpdate
	// Override with gpt-4o in options
	for update, err := range a.RunText(
		t.Context(), "hello", agent.Stream(true),
		openaiprovider.ResponsesNewParams(responses.ResponseNewParams{
			Model:           "gpt-4o",
			MaxOutputTokens: openai.Int(20),
			Temperature:     openai.Float(0.5),
		}),
	) {
		if err != nil {
			t.Fatalf("error = %v", err)
		}
		updates = append(updates, update)
	}

	// Verify we got some updates
	if len(updates) == 0 {
		t.Fatal("expected updates, got none")
	}

	// Verify the response ID
	if updates[0].ResponseID != "resp_streaming123" {
		t.Errorf("expected ResponseId resp_streaming123, got %s", updates[0].ResponseID)
	}

	// Concatenate all text
	var fullText strings.Builder
	for _, update := range updates {
		for _, content := range update.Contents {
			if tc, ok := content.(*message.TextContent); ok {
				fullText.WriteString(tc.Text)
			}
		}
	}

	if fullText.String() != "Hello!" {
		t.Errorf("expected text 'Hello!', got %q", fullText.String())
	}
}

func TestResponsesMultipleOutputItems_NonStreaming(t *testing.T) {
	const input = `
            {
                "temperature":0.5,
                "model":"gpt-4o-mini",
                "input": [{
                    "type":"message",
                    "role":"user",
                    "content":[{"type":"input_text","text":"hello"}]
                }],
                "max_output_tokens":20
            }
            `

	const output = `
            {
              "id": "resp_67d327649b288191aeb46a824e49dc40058a5e08c46a181d",
              "object": "response",
              "created_at": 1741891428,
              "status": "completed",
              "error": null,
              "incomplete_details": null,
              "instructions": null,
              "max_output_tokens": 20,
              "model": "gpt-4o-mini-2024-07-18",
              "output": [
                {
                  "type": "message",
                  "id": "msg_67d32764fcdc8191bcf2e444d4088804058a5e08c46a181d",
                  "status": "completed",
                  "role": "assistant",
                  "content": [
                    {
                      "type": "output_text",
                      "text": "Hello!",
                      "annotations": []
                    }
                  ]
                },
                {
                  "type": "message",
                  "id": "msg_67d32764fcdc8191bcf2e444d4088804058a5e08c46a182e",
                  "status": "completed",
                  "role": "assistant",
                  "content": [
                    {
                      "type": "output_text",
                      "text": " How can I assist you today?",
                      "annotations": []
                    }
                  ]
                }
              ],
              "parallel_tool_calls": true,
              "previous_response_id": null,
              "reasoning": {
                "effort": null,
                "generate_summary": null
              },
              "store": true,
              "temperature": 0.5,
              "text": {
                "format": {
                  "type": "text"
                }
              },
              "tool_choice": "auto",
              "tools": [],
              "top_p": 1.0,
              "usage": {
                "input_tokens": 26,
                "input_tokens_details": {
                  "cached_tokens": 0
                },
                "output_tokens": 10,
                "output_tokens_details": {
                  "reasoning_tokens": 0
                },
                "total_tokens": 36
              },
              "user": null,
              "metadata": {}
            }
            `

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")

	resp, err := a.RunText(
		t.Context(), "hello",
		openaiprovider.ResponsesNewParams(responses.ResponseNewParams{
			MaxOutputTokens: openai.Int(20),
			Temperature:     openai.Float(0.5),
		}),
	).Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}

	// Verify we got 2 messages (multiple output items)
	if len(resp.Messages) != 2 {
		t.Fatalf("expected 2 messages, got %d", len(resp.Messages))
	}

	// Verify first message
	if resp.Messages[0].ID != "msg_67d32764fcdc8191bcf2e444d4088804058a5e08c46a181d" {
		t.Errorf("expected first message ID msg_67d32764fcdc8191bcf2e444d4088804058a5e08c46a181d, got %s", resp.Messages[0].ID)
	}
	if resp.Messages[0].Role != message.RoleAssistant {
		t.Errorf("expected first message role assistant, got %s", resp.Messages[0].Role)
	}
	var text1 string
	for _, content := range resp.Messages[0].Contents {
		if tc, ok := content.(*message.TextContent); ok {
			text1 = tc.Text
		}
	}
	if text1 != "Hello!" {
		t.Errorf("expected first message text 'Hello!', got %q", text1)
	}

	// Verify second message
	if resp.Messages[1].Role != message.RoleAssistant {
		t.Errorf("expected second message role assistant, got %s", resp.Messages[1].Role)
	}
	var text2 string
	for _, content := range resp.Messages[1].Contents {
		if tc, ok := content.(*message.TextContent); ok {
			text2 = tc.Text
		}
	}
	if text2 != " How can I assist you today?" {
		t.Errorf("expected second message text ' How can I assist you today?', got %q", text2)
	}

	// Verify usage (should be in last message)
	var usageFound bool
	for _, content := range resp.Messages[len(resp.Messages)-1].Contents {
		if uc, ok := content.(*message.UsageContent); ok {
			usageFound = true
			if uc.Details.InputTokenCount != 26 {
				t.Errorf("expected InputTokenCount 26, got %d", uc.Details.InputTokenCount)
			}
			if uc.Details.OutputTokenCount != 10 {
				t.Errorf("expected OutputTokenCount 10, got %d", uc.Details.OutputTokenCount)
			}
			if uc.Details.TotalTokenCount != 36 {
				t.Errorf("expected TotalTokenCount 36, got %d", uc.Details.TotalTokenCount)
			}
		}
	}
	if !usageFound {
		t.Error("expected usage content in last message")
	}
}

func TestResponsesStreamingPreservesMultipleMessageItems(t *testing.T) {
	const input = `{
		"model":"gpt-4o-mini",
		"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"test"}]}],
		"stream":true
	}`
	const output = `event: response.created
data: {"type":"response.created","sequence_number":0,"response":{"id":"resp_multi","object":"response","created_at":1741892091,"status":"in_progress","model":"gpt-4o-mini","output":[]}}

event: response.output_item.added
data: {"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"type":"message","id":"msg_1","status":"in_progress","role":"assistant","content":[]}}

event: response.output_text.delta
data: {"type":"response.output_text.delta","sequence_number":2,"item_id":"msg_1","output_index":0,"content_index":0,"delta":"first"}

event: response.output_item.done
data: {"type":"response.output_item.done","sequence_number":3,"output_index":0,"item":{"type":"message","id":"msg_1","status":"completed","role":"assistant","content":[{"type":"output_text","text":"first","annotations":[]}]}}

event: response.output_item.added
data: {"type":"response.output_item.added","sequence_number":4,"output_index":1,"item":{"type":"message","id":"msg_2","status":"in_progress","role":"assistant","content":[]}}

event: response.output_text.delta
data: {"type":"response.output_text.delta","sequence_number":5,"item_id":"msg_2","output_index":1,"content_index":0,"delta":"second"}

event: response.output_item.done
data: {"type":"response.output_item.done","sequence_number":6,"output_index":1,"item":{"type":"message","id":"msg_2","status":"completed","role":"assistant","content":[{"type":"output_text","text":"second","annotations":[]}]}}

event: response.completed
data: {"type":"response.completed","sequence_number":7,"response":{"id":"resp_multi","object":"response","created_at":1741892091,"status":"completed","model":"gpt-4o-mini","output":[]}}

`

	server := newTestResponsesServerStreaming(t, input, output)
	defer server.Close()
	resp, err := newTestResponsesClient(server, "gpt-4o-mini").RunText(t.Context(), "test", agent.Stream(true)).Collect()
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Messages) != 2 {
		t.Fatalf("messages = %#v", resp.Messages)
	}
	if resp.Messages[0].ID != "msg_1" || resp.Messages[0].String() != "first" || resp.Messages[1].ID != "msg_2" || resp.Messages[1].String() != "second" {
		t.Fatalf("messages = %#v", resp.Messages)
	}
}

func TestResponsesStreamingFunctionCallUsesToolCallsFinishReason(t *testing.T) {
	const input = `{
		"model":"gpt-4o-mini",
		"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"test"}]}],
		"stream":true
	}`
	const output = `event: response.created
data: {"type":"response.created","sequence_number":0,"response":{"id":"resp_tool","object":"response","created_at":1741892091,"status":"in_progress","model":"gpt-4o-mini","output":[]}}

event: response.output_item.added
data: {"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"lookup","arguments":"{}"}}

event: response.output_item.done
data: {"type":"response.output_item.done","sequence_number":2,"output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"lookup","arguments":"{}"}}

event: response.completed
data: {"type":"response.completed","sequence_number":3,"response":{"id":"resp_tool","object":"response","created_at":1741892091,"status":"completed","model":"gpt-4o-mini","output":[]}}

`

	server := newTestResponsesServerStreaming(t, input, output)
	defer server.Close()
	resp, err := newTestResponsesClient(server, "gpt-4o-mini").RunText(t.Context(), "test", agent.Stream(true)).Collect()
	if err != nil {
		t.Fatal(err)
	}
	if resp.FinishReason != "tool_calls" {
		t.Fatalf("FinishReason = %q, want tool_calls", resp.FinishReason)
	}
}

func TestResponsesFunctionCallWithResult_NonStreaming(t *testing.T) {
	// First request - function call
	const input1 = `
            {
                "input": [{
                    "type": "message",
                    "role": "user",
                    "content": [{"type": "input_text", "text": "What's the weather in Seattle?"}]
                }],
                "model": "gpt-4o-mini",
                "tools": [{
                    "type": "function",
                    "name": "get_weather",
                    "description": "Get the current weather",
                    "parameters": {
                        "type": "object",
                        "required": ["location"],
                        "properties": {
                            "location": {
                                "description": "The city and state",
                                "type": "string"
                            }
                        },
                        "additionalProperties": false
                    }
                }]
            }
            `

	const output1 = `
            {
              "id": "resp_call123",
              "object": "response",
              "created_at": 1727894702,
              "status": "completed",
              "model": "gpt-4o-mini-2024-07-18",
              "output": [{
                  "type": "function_call",
                  "id": "call_abc123",
                  "name": "get_weather",
                  "arguments": "{\"location\":\"Seattle, WA\"}"
              }],
              "usage": {
                "input_tokens": 50,
                "output_tokens": 15,
                "total_tokens": 65
              }
            }
            `

	// Second request - with function result
	const input2 = `
            {
                "input": [
                    {
                        "type": "message",
                        "role": "user",
                        "content": [{"type": "input_text", "text": "What's the weather in Seattle?"}]
                    },
                    {
						"type": "function_call",
						"call_id": "call_abc123",
						"name": "get_weather",
						"arguments": "{\"location\":\"Seattle, WA\"}"
					},
					{
                        "type": "function_call_output",
                        "call_id": "call_abc123",
                        "output": "{\"temperature\":72,\"condition\":\"sunny\"}"
                    }
                ],
                "model": "gpt-4o-mini",
                "tools": [{
                    "type": "function",
                    "name": "get_weather",
                    "description": "Get the current weather",
                    "parameters": {
                        "type": "object",
                        "required": ["location"],
                        "properties": {
                            "location": {
                                "description": "The city and state",
                                "type": "string"
                            }
                        },
                        "additionalProperties": false
                    }
                }]
            }
            `

	const output2 = `
            {
              "id": "resp_result123",
              "object": "response",
              "created_at": 1727894750,
              "status": "completed",
              "model": "gpt-4o-mini-2024-07-18",
              "output": [{
                  "type": "message",
                  "id": "msg_result123",
                  "status": "completed",
                  "role": "assistant",
                  "content": [{
                      "type": "output_text",
                      "text": "The weather in Seattle is sunny with a temperature of 72°F.",
                      "annotations": []
                  }]
              }],
              "usage": {
                "input_tokens": 80,
                "output_tokens": 20,
                "total_tokens": 100
              }
            }
            `

	// Test first call - get function call
	server1 := newTestResponsesServer(t, input1, output1)
	defer server1.Close()

	a1 := newTestResponsesClient(server1, "gpt-4o-mini")

	type GetWeatherInput struct {
		Location string `json:"location" jsonschema:"The city and state"`
	}
	getWeather := func(ctx context.Context, input GetWeatherInput) (map[string]any, error) {
		return map[string]any{"temperature": 72, "condition": "sunny"}, nil
	}
	tool := functool.MustNew(functool.Config{
		Name:        "get_weather",
		Description: "Get the current weather",
	}, getWeather)

	resp1, err := a1.RunText(
		t.Context(), "What's the weather in Seattle?",
		agent.WithTool(tool),
	).Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}

	// Verify function call
	if len(resp1.Messages) != 1 {
		t.Fatalf("expected 1 message, got %d", len(resp1.Messages))
	}
	var funcCall *message.FunctionCallContent
	for _, content := range resp1.Messages[0].Contents {
		if fc, ok := content.(*message.FunctionCallContent); ok {
			funcCall = fc
			break
		}
	}
	if funcCall == nil {
		t.Fatal("expected function call content")
	}
	if funcCall.CallID != "call_abc123" {
		t.Errorf("expected call ID call_abc123, got %s", funcCall.CallID)
	}
	if funcCall.Name != "get_weather" {
		t.Errorf("expected function name get_weather, got %s", funcCall.Name)
	}

	// Test second call - with function result
	server2 := newTestResponsesServer(t, input2, output2)
	defer server2.Close()

	a2 := newTestResponsesClient(server2, "gpt-4o-mini")

	messages := []*message.Message{
		{Role: message.RoleUser, Contents: []message.Content{&message.TextContent{Text: "What's the weather in Seattle?"}}},
		{Role: message.RoleAssistant, Contents: []message.Content{
			&message.FunctionCallContent{
				CallID:    "call_abc123",
				Name:      "get_weather",
				Arguments: `{"location":"Seattle, WA"}`,
			},
		}},
		{Role: message.RoleTool, Contents: []message.Content{
			&message.FunctionResultContent{
				CallID: "call_abc123",
				Result: `{"temperature":72,"condition":"sunny"}`,
			},
		}},
	}

	resp2, err := a2.Run(
		t.Context(), messages,
		agent.WithTool(tool),
	).Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}

	// Verify response
	if len(resp2.Messages) != 1 {
		t.Fatalf("expected 1 message, got %d", len(resp2.Messages))
	}
	var responseText string
	for _, content := range resp2.Messages[0].Contents {
		if tc, ok := content.(*message.TextContent); ok {
			responseText = tc.Text
		}
	}
	if responseText != "The weather in Seattle is sunny with a temperature of 72°F." {
		t.Errorf("expected weather response, got %q", responseText)
	}
}

func TestResponsesFunctionCallOutputItem_MapsToFunctionResultContent(t *testing.T) {
	const input = `{
		"model":"gpt-4o-mini",
		"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"test"}]}]
	}`
	const output = `{
		"id":"resp_output",
		"object":"response",
		"created_at":1741892091,
		"status":"completed",
		"model":"gpt-4o-mini",
		"output":[{
			"type":"function_call_output",
			"id":"out_1",
			"call_id":"call_1",
			"status":"completed",
			"output":[
				{"type":"input_text","text":"result text"},
				{"type":"input_image","image_url":"https://example.com/chart.png","detail":"auto"},
				{"type":"input_file","file_id":"file_1","filename":"report.pdf"}
			]
		}]
	}`

	server := newTestResponsesServer(t, input, output)
	defer server.Close()
	resp, err := newTestResponsesClient(server, "gpt-4o-mini").RunText(t.Context(), "test").Collect()
	if err != nil {
		t.Fatal(err)
	}

	var functionResult *message.FunctionResultContent
	for content := range resp.Contents() {
		if result, ok := content.(*message.FunctionResultContent); ok {
			functionResult = result
			break
		}
	}
	if functionResult == nil || functionResult.CallID != "call_1" || functionResult.RawRepresentation == nil {
		t.Fatalf("function result = %#v", functionResult)
	}
	contents, ok := functionResult.Result.(message.Contents)
	if !ok || len(contents) != 3 {
		t.Fatalf("result contents = %#v", functionResult.Result)
	}
	if text, ok := contents[0].(*message.TextContent); !ok || text.Text != "result text" {
		t.Fatalf("text output = %#v", contents[0])
	}
	if image, ok := contents[1].(*message.URIContent); !ok || image.URI != "https://example.com/chart.png" || image.MediaType != "image/png" {
		t.Fatalf("image output = %#v", contents[1])
	}
	if file, ok := contents[2].(*message.HostedFileContent); !ok || file.FileID != "file_1" || file.Name != "report.pdf" {
		t.Fatalf("file output = %#v", contents[2])
	}
}

func TestResponsesFunctionCall_UsesCallIDWhenDifferentFromID(t *testing.T) {
	const input1 = `
			{
				"input": [{
					"type": "message",
					"role": "user",
					"content": [{"type": "input_text", "text": "What's the weather in Amsterdam?"}]
				}],
				"model": "gpt-4o-mini",
				"tools": [{
					"type": "function",
					"name": "get_weather",
					"description": "Get the current weather",
					"parameters": {
						"type": "object",
						"required": ["location"],
						"properties": {
							"location": {
								"description": "The city and country",
								"type": "string"
							}
						},
						"additionalProperties": false
					}
				}]
			}
			`

	const output1 = `
			{
			  "id": "resp_fc_001",
			  "object": "response",
			  "created_at": 1727894702,
			  "status": "completed",
			  "model": "gpt-4o-mini-2024-07-18",
			  "output": [{
				  "type": "function_call",
				  "id": "fc_001",
				  "call_id": "call_weather_001",
				  "name": "get_weather",
				  "arguments": "{\"location\":\"Amsterdam\"}"
			  }]
			}
			`

	const input2 = `
			{
				"input": [
					{
						"type": "message",
						"role": "user",
						"content": [{"type": "input_text", "text": "What's the weather in Amsterdam?"}]
					},
					{
						"type": "function_call",
						"call_id": "call_weather_001",
						"name": "get_weather",
						"arguments": "{\"location\":\"Amsterdam\"}"
					},
					{
						"type": "function_call_output",
						"call_id": "call_weather_001",
						"output": "Cloudy, 15°C"
					}
				],
				"model": "gpt-4o-mini",
				"tools": [{
					"type": "function",
					"name": "get_weather",
					"description": "Get the current weather",
					"parameters": {
						"type": "object",
						"required": ["location"],
						"properties": {
							"location": {
								"description": "The city and country",
								"type": "string"
							}
						},
						"additionalProperties": false
					}
				}]
			}
			`

	const output2 = `
			{
			  "id": "resp_fc_002",
			  "object": "response",
			  "created_at": 1727894750,
			  "status": "completed",
			  "model": "gpt-4o-mini-2024-07-18",
			  "output": [{
				  "type": "message",
				  "id": "msg_fc_002",
				  "status": "completed",
				  "role": "assistant",
				  "content": [{
					  "type": "output_text",
					  "text": "It is cloudy in Amsterdam with a high of 15°C.",
					  "annotations": []
				  }]
			  }]
			}
			`

	server1 := newTestResponsesServer(t, input1, output1)
	defer server1.Close()

	a1 := newTestResponsesClient(server1, "gpt-4o-mini")

	type GetWeatherInput struct {
		Location string `json:"location" jsonschema:"The city and country"`
	}
	getWeather := func(ctx context.Context, input GetWeatherInput) (string, error) {
		return "Cloudy, 15°C", nil
	}
	weatherTool := functool.MustNew(functool.Config{
		Name:        "get_weather",
		Description: "Get the current weather",
	}, getWeather)

	resp1, err := a1.RunText(
		t.Context(), "What's the weather in Amsterdam?",
		agent.WithTool(weatherTool),
	).Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}

	if len(resp1.Messages) != 1 {
		t.Fatalf("expected 1 message, got %d", len(resp1.Messages))
	}

	var funcCall *message.FunctionCallContent
	for _, content := range resp1.Messages[0].Contents {
		if fc, ok := content.(*message.FunctionCallContent); ok {
			funcCall = fc
			break
		}
	}
	if funcCall == nil {
		t.Fatal("expected function call content")
	}
	if funcCall.CallID != "call_weather_001" {
		t.Fatalf("expected CallID to use call_id (call_weather_001), got %q", funcCall.CallID)
	}

	server2 := newTestResponsesServer(t, input2, output2)
	defer server2.Close()

	a2 := newTestResponsesClient(server2, "gpt-4o-mini")

	messages := []*message.Message{
		{Role: message.RoleUser, Contents: []message.Content{&message.TextContent{Text: "What's the weather in Amsterdam?"}}},
		{Role: message.RoleAssistant, Contents: []message.Content{
			&message.FunctionCallContent{
				CallID:    funcCall.CallID,
				Name:      funcCall.Name,
				Arguments: funcCall.Arguments,
			},
		}},
		{Role: message.RoleTool, Contents: []message.Content{
			&message.FunctionResultContent{
				CallID: funcCall.CallID,
				Result: "Cloudy, 15°C",
			},
		}},
	}

	resp2, err := a2.Run(
		t.Context(), messages,
		agent.WithTool(weatherTool),
	).Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}

	if len(resp2.Messages) != 1 {
		t.Fatalf("expected 1 message, got %d", len(resp2.Messages))
	}
}

func TestResponsesToolCallResult_SingleTextContent_SerializesCorrectly(t *testing.T) {
	const input = `
            {
                "model":"gpt-4o-mini",
                "input":[
                    {
                        "type":"message",
                        "role":"user",
                        "content":[{"type":"input_text","text":"test"}]
                    },
                    {
                        "type":"function_call_output",
                        "call_id":"call_123",
                        "output":"Result text"
                    }
                ]
            }
            `

	const output = `
            {
              "id":"resp_001",
              "object":"response",
              "created_at":1741892091,
              "status":"completed",
              "model":"gpt-4o-mini",
              "output":[
                {
                  "type":"message",
                  "id":"msg_001",
                  "status":"completed",
                  "role":"assistant",
                  "content":[{"type":"output_text","text":"Done","annotations":[]}]
                }
              ]
            }
            `

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")

	messages := []*message.Message{
		{Role: message.RoleUser, Contents: []message.Content{&message.TextContent{Text: "test"}}},
		{Role: message.RoleTool, Contents: []message.Content{
			&message.FunctionResultContent{
				CallID: "call_123",
				Result: "Result text",
			},
		}},
	}

	resp, err := a.Run(t.Context(), messages).Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}

	if len(resp.Messages) != 1 {
		t.Fatalf("expected 1 message, got %d", len(resp.Messages))
	}

	var responseText string
	for _, content := range resp.Messages[0].Contents {
		if tc, ok := content.(*message.TextContent); ok {
			responseText = tc.Text
		}
	}
	if responseText != "Done" {
		t.Errorf("expected response text 'Done', got %q", responseText)
	}
}

func TestResponsesToolCallResult_MultipleTextContents_SerializesCorrectly(t *testing.T) {
	const input = `
            {
                "model":"gpt-4o-mini",
                "input":[
                    {
                        "type":"message",
                        "role":"user",
                        "content":[{"type":"input_text","text":"test"}]
                    },
                    {
                        "type":"function_call_output",
                        "call_id":"call_456",
                        "output":"First part. Second part."
                    }
                ]
            }
            `

	const output = `
            {
              "id":"resp_002",
              "object":"response",
              "created_at":1741892091,
              "status":"completed",
              "model":"gpt-4o-mini",
              "output":[
                {
                  "type":"message",
                  "id":"msg_002",
                  "status":"completed",
                  "role":"assistant",
                  "content":[{"type":"output_text","text":"Processed","annotations":[]}]
                }
              ]
            }
            `

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")

	// Note: Currently, the Go implementation serializes all content as a single concatenated text
	// This differs from the C# test which uses a list of AIContent with separate items
	messages := []*message.Message{
		{Role: message.RoleUser, Contents: []message.Content{&message.TextContent{Text: "test"}}},
		{Role: message.RoleTool, Contents: []message.Content{
			&message.FunctionResultContent{
				CallID: "call_456",
				Result: "First part. Second part.",
			},
		}},
	}

	resp, err := a.Run(t.Context(), messages).Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}

	if len(resp.Messages) != 1 {
		t.Fatalf("expected 1 message, got %d", len(resp.Messages))
	}

	var responseText string
	for _, content := range resp.Messages[0].Contents {
		if tc, ok := content.(*message.TextContent); ok {
			responseText = tc.Text
		}
	}
	if responseText != "Processed" {
		t.Errorf("expected response text 'Processed', got %q", responseText)
	}
}

func TestResponsesNonStreamingResponseWithIncompleteReason_MapsFinishReason(t *testing.T) {
	const input = `
            {
                "model":"gpt-4o-mini",
                "input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"test"}]}]
            }
            `

	const output = `
            {
              "id":"resp_001",
              "object":"response",
              "created_at":1741892091,
              "status":"incomplete",
              "model":"gpt-4o-mini",
              "output":[{"type":"message","id":"msg_001","status":"completed","role":"assistant","content":[{"type":"output_text","text":"Partial","annotations":[]}]}],
              "incomplete_details":{"reason":"max_output_tokens"}
            }
            `

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")

	resp, err := a.RunText(t.Context(), "test").Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}

	if len(resp.Messages) != 1 {
		t.Fatalf("expected 1 message, got %d", len(resp.Messages))
	}

	var responseText string
	for _, content := range resp.Messages[0].Contents {
		if tc, ok := content.(*message.TextContent); ok {
			responseText = tc.Text
		}
	}
	if responseText != "Partial" {
		t.Errorf("expected response text 'Partial', got %q", responseText)
	}
	if resp.FinishReason != "length" {
		t.Errorf("expected FinishReason length, got %q", resp.FinishReason)
	}
}

func TestResponsesNonStreamingMCPApprovalRequest_MapsApprovalContent(t *testing.T) {
	const input = `
            {
                "model":"gpt-4o-mini",
                "input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"test"}]}]
            }
            `

	const output = `
            {
              "id":"resp_001",
              "object":"response",
              "created_at":1741892091,
              "status":"completed",
              "model":"gpt-4o-mini",
							"output":[
								{
									"type":"mcp_approval_request",
									"id":"approval_123",
									"server_label":"github",
									"name":"create_issue",
									"arguments":"{\"title\":\"Bug\"}"
								},
								{
									"type":"mcp_approval_response",
									"id":"approval_response_123",
									"approval_request_id":"approval_123",
									"approve":true,
									"reason":"approved"
								}
							]
            }
            `

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")
	resp, err := a.RunText(t.Context(), "test").Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}

	approval := firstToolApprovalRequest(t, resp)
	if approval.RequestID != "approval_123" {
		t.Errorf("RequestID = %q, want %q", approval.RequestID, "approval_123")
	}
	mcpCall, ok := approval.ToolCall.(*message.MCPServerToolCallContent)
	if !ok {
		t.Fatalf("ToolCall = %T, want *message.MCPServerToolCallContent", approval.ToolCall)
	}
	if mcpCall.ServerName != "github" {
		t.Errorf("ServerName = %q, want %q", mcpCall.ServerName, "github")
	}
	if mcpCall.Name != "create_issue" {
		t.Errorf("Name = %q, want %q", mcpCall.Name, "create_issue")
	}
	if mcpCall.Arguments != `{"title":"Bug"}` {
		t.Errorf("Arguments = %q, want title JSON", mcpCall.Arguments)
	}
	if approval.RawRepresentation == nil || mcpCall.RawRepresentation == nil {
		t.Error("RawRepresentation is nil")
	}
	var approvalResponse *message.ToolApprovalResponseContent
	for content := range resp.Contents() {
		if response, ok := content.(*message.ToolApprovalResponseContent); ok {
			approvalResponse = response
		}
	}
	if approvalResponse == nil || approvalResponse.RequestID != approval.RequestID || !approvalResponse.Approved || approvalResponse.Reason != "approved" {
		t.Fatalf("approval response = %#v", approvalResponse)
	}
	if approvalResponse.ToolCall != approval.ToolCall {
		t.Fatal("approval response did not reuse request ToolCall")
	}
}

func TestResponsesStreamingMCPApprovalRequest_MapsApprovalContent(t *testing.T) {
	const input = `
            {
                "model":"gpt-4o-mini",
                "input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"test"}]}],
                "stream":true
            }
            `

	const output = `event: response.created
data: {"type":"response.created","sequence_number":0,"response":{"id":"resp_001","object":"response","created_at":1741892091,"status":"in_progress","model":"gpt-4o-mini","output":[]}}

event: response.output_item.done
data: {"type":"response.output_item.done","sequence_number":1,"output_index":0,"item":{"type":"mcp_approval_request","id":"approval_123","server_label":"github","name":"create_issue","arguments":"{\"title\":\"Bug\"}"}}

event: response.output_item.done
data: {"type":"response.output_item.done","sequence_number":2,"output_index":1,"item":{"type":"mcp_approval_response","id":"approval_response_123","approval_request_id":"approval_123","approve":false,"reason":"denied"}}

event: response.completed
data: {"type":"response.completed","sequence_number":3,"response":{"id":"resp_001","object":"response","created_at":1741892091,"status":"completed","model":"gpt-4o-mini","output":[]}}

`

	server := newTestResponsesServerStreaming(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")
	var approval *message.ToolApprovalRequestContent
	var approvalResponse *message.ToolApprovalResponseContent
	for update, err := range a.RunText(t.Context(), "test", agent.Stream(true)) {
		if err != nil {
			t.Fatalf("error = %v", err)
		}
		for _, content := range update.Contents {
			switch content := content.(type) {
			case *message.ToolApprovalRequestContent:
				approval = content
			case *message.ToolApprovalResponseContent:
				approvalResponse = content
			}
		}
	}

	if approval == nil {
		t.Fatal("expected ToolApprovalRequestContent")
	}
	mcpCall, ok := approval.ToolCall.(*message.MCPServerToolCallContent)
	if !ok {
		t.Fatalf("ToolCall = %T, want *message.MCPServerToolCallContent", approval.ToolCall)
	}
	if approval.RequestID != "approval_123" || mcpCall.ServerName != "github" || mcpCall.Name != "create_issue" {
		t.Fatalf("approval = %#v, tool call = %#v", approval, mcpCall)
	}
	if approvalResponse == nil || approvalResponse.RequestID != approval.RequestID || approvalResponse.Approved || approvalResponse.Reason != "denied" {
		t.Fatalf("approval response = %#v", approvalResponse)
	}
	if approvalResponse.ToolCall != approval.ToolCall {
		t.Fatal("approval response did not reuse request ToolCall")
	}
}

func firstToolApprovalRequest(t *testing.T, resp *agent.Response) *message.ToolApprovalRequestContent {
	t.Helper()
	for content := range resp.Contents() {
		if req, ok := content.(*message.ToolApprovalRequestContent); ok {
			return req
		}
	}
	t.Fatal("expected ToolApprovalRequestContent")
	return nil
}

func TestResponsesNonStreamingMCPCall_MapsResultContent(t *testing.T) {
	const input = `
            {
                "model":"gpt-4o-mini",
                "input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"test"}]}]
            }
            `

	const output = `
            {
              "id":"resp_001",
              "object":"response",
              "created_at":1741892091,
              "status":"completed",
              "model":"gpt-4o-mini",
              "output":[{
                "type":"mcp_call",
                "id":"mcp_123",
                "server_label":"github",
                "name":"create_issue",
                "arguments":"{\"title\":\"Bug\"}",
                "output":"issue #7 created",
				"error":{"type":"mcp_tool_execution_error","message":"rate limited"}
              }]
            }
            `

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")
	resp, err := a.RunText(t.Context(), "test").Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}

	var call *message.MCPServerToolCallContent
	var result *message.MCPServerToolResultContent
	for content := range resp.Contents() {
		switch c := content.(type) {
		case *message.MCPServerToolCallContent:
			call = c
		case *message.MCPServerToolResultContent:
			result = c
		}
	}

	if call == nil {
		t.Fatal("expected MCPServerToolCallContent")
	}
	if call.CallID != "mcp_123" || call.Name != "create_issue" || call.ServerName != "github" || call.Arguments != `{"title":"Bug"}` {
		t.Fatalf("call = %#v", call)
	}
	if call.RawRepresentation != nil {
		t.Error("call RawRepresentation is non-nil")
	}
	if result == nil {
		t.Fatal("expected MCPServerToolResultContent")
	}
	if result.CallID != "mcp_123" {
		t.Fatalf("result = %#v", result)
	}
	if len(result.Outputs) != 1 {
		t.Fatalf("Outputs len = %d, want 1", len(result.Outputs))
	}
	errContent, ok := result.Outputs[0].(*message.ErrorContent)
	if !ok || errContent.Message != "rate limited" {
		t.Fatalf("Outputs[0] = %#v", result.Outputs[0])
	}
	if result.RawRepresentation == nil {
		t.Error("result RawRepresentation is nil")
	}
}

func TestResponsesStreamingMCPCall_MapsResultContent(t *testing.T) {
	const input = `
            {
                "model":"gpt-4o-mini",
                "input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"test"}]}],
                "stream":true
            }
            `

	const output = `event: response.created
data: {"type":"response.created","sequence_number":0,"response":{"id":"resp_001","object":"response","created_at":1741892091,"status":"in_progress","model":"gpt-4o-mini","output":[]}}

event: response.output_item.done
data: {"type":"response.output_item.done","sequence_number":1,"output_index":0,"item":{"type":"mcp_call","id":"mcp_123","server_label":"github","name":"create_issue","arguments":"{\"title\":\"Bug\"}","output":"issue #7 created","error":{"type":"mcp_tool_execution_error","message":"rate limited"}}}

event: response.completed
data: {"type":"response.completed","sequence_number":2,"response":{"id":"resp_001","object":"response","created_at":1741892091,"status":"completed","model":"gpt-4o-mini","output":[]}}

`

	server := newTestResponsesServerStreaming(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")
	var call *message.MCPServerToolCallContent
	var result *message.MCPServerToolResultContent
	for update, err := range a.RunText(t.Context(), "test", agent.Stream(true)) {
		if err != nil {
			t.Fatalf("error = %v", err)
		}
		for _, content := range update.Contents {
			switch c := content.(type) {
			case *message.MCPServerToolCallContent:
				call = c
			case *message.MCPServerToolResultContent:
				result = c
			}
		}
	}

	if call == nil {
		t.Fatal("expected MCPServerToolCallContent")
	}
	if call.CallID != "mcp_123" || call.ServerName != "github" || call.Name != "create_issue" || call.Arguments != `{"title":"Bug"}` {
		t.Fatalf("call = %#v", call)
	}
	if call.RawRepresentation != nil {
		t.Error("call RawRepresentation is non-nil")
	}
	if result == nil {
		t.Fatal("expected MCPServerToolResultContent")
	}
	if result.CallID != "mcp_123" {
		t.Fatalf("result = %#v", result)
	}
	if len(result.Outputs) != 1 {
		t.Fatalf("Outputs len = %d, want 1", len(result.Outputs))
	}
	errContent, ok := result.Outputs[0].(*message.ErrorContent)
	if !ok || errContent.Message != "rate limited" {
		t.Fatalf("Outputs[0] = %#v", result.Outputs[0])
	}
	if result.RawRepresentation == nil {
		t.Error("result RawRepresentation is nil")
	}
}

func TestResponsesResponseFormatSchemaConvertsJSONSchema(t *testing.T) {
	type payload struct {
		Name     string `json:"name"`
		Nickname string `json:"nickname,omitempty"`
	}
	format, err := jsonformat.For[payload]()
	if err != nil {
		t.Fatal(err)
	}

	const input = `
            {
                "model":"gpt-4o-mini",
                "input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]}],
				"text":{"format":{"type":"json_schema","name":"payload","schema":{"properties":{"name":{"type":"string"},"nickname":{"type":"string"}},"type":"object","required":["name","nickname"],"additionalProperties":false},"strict":true}}
            }
            `

	const output = `
            {
              "id":"resp_001",
              "object":"response",
              "created_at":1741892091,
              "status":"completed",
              "model":"gpt-4o-mini",
              "output":[{"type":"message","id":"msg_001","status":"completed","role":"assistant","content":[{"type":"output_text","text":"{\"name\":\"Ada\"}","annotations":[]}]}]
            }
            `

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")
	if _, err := a.RunText(t.Context(), "hello", agent.WithResponseFormat(format)).Collect(); err != nil {
		t.Fatalf("error = %v", err)
	}

	localFormat, err := jsonformat.FromResponseFormat(format)
	if err != nil {
		t.Fatal(err)
	}
	data, err := localFormat.Marshal(payload{Name: "Ada"})
	if err != nil {
		t.Fatalf("local Marshal() rejected omitted optional property: %v", err)
	}
	if got, want := string(data), `{"name":"Ada"}`; got != want {
		t.Fatalf("local Marshal() = %s, want %s", got, want)
	}
}

func TestResponsesStreamingResponseWithQueuedUpdate_HandlesCorrectly(t *testing.T) {
	const input = `
            {
                "model":"gpt-4o-mini",
                "input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"test"}]}],
                "stream":true
            }
            `

	const output = `event: response.created
data: {"type":"response.created","response":{"id":"resp_001","object":"response","created_at":1741892091,"status":"in_progress","model":"gpt-4o-mini","output":[]}}

event: response.queued
data: {"type":"response.queued","response":{"id":"resp_001","object":"response","created_at":1741892091,"status":"queued","model":"gpt-4o-mini","output":[]}}

event: response.completed
data: {"type":"response.completed","response":{"id":"resp_001","object":"response","created_at":1741892091,"status":"completed","model":"gpt-4o-mini","output":[{"type":"message","id":"msg_001","status":"completed","role":"assistant","content":[{"type":"output_text","text":"Done","annotations":[]}]}]}}

`

	server := newTestResponsesServerStreaming(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")

	var updates []*agent.ResponseUpdate
	for update, err := range a.RunText(t.Context(), "test", agent.Stream(true)) {
		if err != nil {
			t.Fatalf("error = %v", err)
		}
		updates = append(updates, update)
	}

	if len(updates) < 3 {
		t.Errorf("expected at least 3 updates, got %d", len(updates))
	}

	// Verify all updates have the same response ID
	for i, update := range updates {
		if update.ResponseID != "resp_001" {
			t.Errorf("update %d: expected ResponseID resp_001, got %s", i, update.ResponseID)
		}
	}
}

func TestResponsesStreamingResponseWithFailedUpdate_HandlesCorrectly(t *testing.T) {
	const input = `
            {
                "model":"gpt-4o-mini",
                "input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"test"}]}],
                "stream":true
            }
            `

	const output = `event: response.created
data: {"type":"response.created","response":{"id":"resp_001","object":"response","created_at":1741892091,"status":"in_progress","model":"gpt-4o-mini","output":[]}}

event: response.failed
data: {"type":"response.failed","response":{"id":"resp_001","object":"response","created_at":1741892091,"status":"failed","model":"gpt-4o-mini","output":[],"error":{"code":"internal_error","message":"Internal error"}}}

`

	server := newTestResponsesServerStreaming(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")

	var updates []*agent.ResponseUpdate
	for update, err := range a.RunText(t.Context(), "test", agent.Stream(true)) {
		if err != nil {
			t.Fatalf("error = %v", err)
		}
		updates = append(updates, update)
	}

	if len(updates) < 2 {
		t.Errorf("expected at least 2 updates, got %d", len(updates))
	}

	var errorContent *message.ErrorContent
	for _, update := range updates {
		for _, content := range update.Contents {
			if ec, ok := content.(*message.ErrorContent); ok {
				errorContent = ec
				break
			}
		}
		if errorContent != nil {
			break
		}
	}
	if errorContent == nil {
		t.Fatal("expected response.failed update to surface ErrorContent")
	}
	if errorContent.Message != "Internal error" {
		t.Errorf("expected error message %q, got %q", "Internal error", errorContent.Message)
	}
	if errorContent.ErrorCode != "internal_error" {
		t.Errorf("expected error code %q, got %q", "internal_error", errorContent.ErrorCode)
	}

	// Verify all updates have the same response ID
	for i, update := range updates {
		if update.ResponseID != "resp_001" {
			t.Errorf("update %d: expected ResponseID resp_001, got %s", i, update.ResponseID)
		}
	}
}

func TestResponsesStreamingResponseWithInProgressUpdate_HandlesCorrectly(t *testing.T) {
	const input = `
            {
                "model":"gpt-4o-mini",
                "input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"test"}]}],
                "stream":true
            }
            `

	const output = `event: response.created
data: {"type":"response.created","response":{"id":"resp_001","object":"response","created_at":1741892091,"status":"in_progress","model":"gpt-4o-mini","output":[]}}

event: response.in_progress
data: {"type":"response.in_progress","response":{"id":"resp_001","object":"response","created_at":1741892091,"status":"in_progress","model":"gpt-4o-mini","output":[]}}

event: response.completed
data: {"type":"response.completed","response":{"id":"resp_001","object":"response","created_at":1741892091,"status":"completed","model":"gpt-4o-mini","output":[{"type":"message","id":"msg_001","status":"completed","role":"assistant","content":[{"type":"output_text","text":"Done","annotations":[]}]}]}}

`

	server := newTestResponsesServerStreaming(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")

	var updates []*agent.ResponseUpdate
	for update, err := range a.RunText(t.Context(), "test", agent.Stream(true)) {
		if err != nil {
			t.Fatalf("error = %v", err)
		}
		updates = append(updates, update)
	}

	if len(updates) < 3 {
		t.Errorf("expected at least 3 updates, got %d", len(updates))
	}

	// Verify all updates have the same response ID
	for i, update := range updates {
		if update.ResponseID != "resp_001" {
			t.Errorf("update %d: expected ResponseID resp_001, got %s", i, update.ResponseID)
		}
	}
}

func TestResponsesStreamingResponseWithRefusalUpdate_HandlesCorrectly(t *testing.T) {
	const input = `
            {
                "model":"gpt-4o-mini",
                "input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"harmful request"}]}],
                "stream":true
            }
            `

	const output = `event: response.created
data: {"type":"response.created","response":{"id":"resp_001","object":"response","created_at":1741892091,"status":"in_progress","model":"gpt-4o-mini","output":[]}}

event: response.output_item.added
data: {"type":"response.output_item.added","item":{"type":"message","id":"msg_001","role":"assistant","status":"in_progress","content":[]}}

event: response.content_part.added
data: {"type":"response.content_part.added","content_part":{"type":"refusal","refusal":"I cannot provide that information"},"item_id":"msg_001"}

event: response.refusal.done
data: {"type":"response.refusal.done","refusal":"I cannot provide that information","item_id":"msg_001"}

event: response.completed
data: {"type":"response.completed","response":{"id":"resp_001","object":"response","created_at":1741892091,"status":"completed","model":"gpt-4o-mini","output":[{"type":"message","id":"msg_001","status":"completed","role":"assistant","content":[{"type":"refusal","refusal":"I cannot provide that information"}]}]}}

`

	server := newTestResponsesServerStreaming(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")

	var updates []*agent.ResponseUpdate
	var errorMessages []string
	for update, err := range a.RunText(t.Context(), "harmful request", agent.Stream(true)) {
		if err != nil {
			t.Fatalf("error = %v", err)
		}
		updates = append(updates, update)
		// Collect error content
		for _, content := range update.Contents {
			if ec, ok := content.(*message.ErrorContent); ok {
				errorMessages = append(errorMessages, ec.Message)
			}
		}
	}

	if len(updates) < 2 {
		t.Errorf("expected at least 2 updates, got %d", len(updates))
	}

	// Verify we got a refusal message
	found := false
	for _, msg := range errorMessages {
		if strings.Contains(msg, "I cannot provide that information") {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("expected refusal message containing 'I cannot provide that information', got messages: %v", errorMessages)
	}
}

func TestResponsesMCPServerToolAddressRouting(t *testing.T) {
	const output = `
            {
                "id": "resp_test",
                "object": "response",
                "created_at": 1741891428,
                "status": "completed",
                "error": null,
                "incomplete_details": null,
                "model": "gpt-4o-mini",
                "output": [{
                    "type": "message",
                    "id": "msg_test",
                    "status": "completed",
                    "role": "assistant",
                    "content": [{"type": "output_text", "text": "Hello", "annotations": []}]
                }]
            }
            `

	tests := []struct {
		name          string
		serverAddress string
		wantTool      string
	}{
		{
			name:          "bare connector id is not serialized",
			serverAddress: "connector_googledrive",
			wantTool:      `{"type":"mcp","server_label":"drive"}`,
		},
		{
			name:          "https url routes to server_url",
			serverAddress: "https://example.com/mcp",
			wantTool:      `{"type":"mcp","server_label":"drive","server_url":"https://example.com/mcp"}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := `
                {
                    "model":"gpt-4o-mini",
                    "input":[{
                        "type":"message",
                        "role":"user",
                        "content":[{"type":"input_text","text":"hello"}]
                    }],
                    "tools":[` + tt.wantTool + `]
                }
                `

			server := newTestResponsesServer(t, input, output)
			defer server.Close()

			a := newTestResponsesClient(server, "gpt-4o-mini")

			_, err := a.RunText(t.Context(), "hello",
				agent.WithTool(&hostedtool.MCPServer{
					ServerName:    "drive",
					ServerAddress: tt.serverAddress,
				}),
			).Collect()
			if err != nil {
				t.Fatalf("error = %v", err)
			}
		})
	}
}

// An MCPServer ApprovalMode is forwarded as the Responses require_approval
// setting; unset leaves it off (provider default).
func TestResponsesMCPServerApprovalMode(t *testing.T) {
	const output = `{"id":"resp","object":"response","created_at":1,"status":"completed","model":"gpt-4o-mini","output":[]}`
	tests := []struct {
		name     string
		mode     hostedtool.MCPApprovalMode
		wantTool string
	}{
		{"never", hostedtool.MCPApprovalNever, `{"type":"mcp","server_label":"drive","server_url":"https://example.com/mcp","require_approval":"never"}`},
		{"always", hostedtool.MCPApprovalAlways, `{"type":"mcp","server_label":"drive","server_url":"https://example.com/mcp","require_approval":"always"}`},
		{"unset", "", `{"type":"mcp","server_label":"drive","server_url":"https://example.com/mcp"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := `{"model":"gpt-4o-mini","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]}],"tools":[` + tt.wantTool + `]}`
			server := newTestResponsesServer(t, input, output)
			defer server.Close()
			_, err := newTestResponsesClient(server, "gpt-4o-mini").RunText(t.Context(), "hello",
				agent.WithTool(&hostedtool.MCPServer{
					ServerName:    "drive",
					ServerAddress: "https://example.com/mcp",
					ApprovalMode:  tt.mode,
				}),
			).Collect()
			if err != nil {
				t.Fatalf("error = %v", err)
			}
		})
	}
}

func TestResponsesCodeInterpreterTool_SingleHostedFile(t *testing.T) {
	const input = `{
		"model":"gpt-4o-mini",
		"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"Analyze the file"}]}],
		"tools":[{"type":"code_interpreter","container":{"type":"auto","file_ids":["file-123"]}}],
		"include":["code_interpreter_call.outputs"]
	}`
	const output = `{"id":"resp_test","object":"response","created_at":1,"status":"completed","model":"gpt-4o-mini","output":[]}`
	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	_, err := newTestResponsesClient(server, "gpt-4o-mini").RunText(t.Context(), "Analyze the file",
		agent.WithTool(&hostedtool.CodeInterpreter{Inputs: []message.Content{
			&message.HostedFileContent{FileID: "file-123"},
		}}),
	).Collect()
	if err != nil {
		t.Fatal(err)
	}
}

func TestResponsesCodeInterpreterTool_NonStreaming(t *testing.T) {
	const input = `
            {
                "model":"gpt-4o-mini",
                "input":[{
                    "type":"message",
                    "role":"user",
                    "content":[{"type":"input_text","text":"Calculate the sum of numbers from 1 to 5"}]
                }],
                "tools":[{
                    "type":"code_interpreter",
                    "container":{"type":"auto"}
                }],
                "include":["code_interpreter_call.outputs"]
            }
            `

	const output = `
            {
              "id":"resp_0e599e83cc6642210068fb7475165481a08efc750483c7048f",
              "object":"response",
              "created_at":1761309813,
              "status":"completed",
              "model":"gpt-4o-mini",
              "output":[
                {
                  "id":"ci_0e599e83cc6642210068fb7477fb9881a0811e8b0dc054b2fa",
                  "type":"code_interpreter_call",
                  "status":"completed",
                  "code":"# Calculating the sum of numbers from 1 to 5\nresult = sum(range(1, 6))\nresult",
                  "container_id":"cntr_68fb7476c384819186524b78cdc3180000a9a0fdd06b3cd4",
                  "outputs":[
                    {"type":"logs","logs":"15\n"},
										{"type":"image","url":"https://example.com/plot.png?download=1"},
										{"type":"files","files":[{"file_id":"file_123","mime_type":"text/csv"}]}
                  ]
                },
                {
                  "id":"msg_0e599e83cc6642210068fb747e118081a08c3ed46daa9d9dcb",
                  "type":"message",
                  "status":"completed",
                  "content":[{
                    "type":"output_text",
                    "annotations":[],
                    "text":"15"
                  }],
                  "role":"assistant"
                }
              ],
              "usage":{
                "input_tokens":225,
                "output_tokens":34,
                "total_tokens":259
              }
            }
            `

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")

	resp, err := a.RunText(
		t.Context(), "Calculate the sum of numbers from 1 to 5",
		agent.WithTool(&hostedtool.CodeInterpreter{}),
	).Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}

	// Expected: 1 message with 3 contents (like C#)
	if len(resp.Messages) != 1 {
		t.Fatalf("expected 1 message, got %d", len(resp.Messages))
	}

	msg := resp.Messages[0]
	if msg.Role != message.RoleAssistant {
		t.Errorf("expected role assistant, got %s", msg.Role)
	}
	if len(msg.Contents) != 4 {
		t.Fatalf("expected 4 contents (CodeInterpreterToolCallContent, CodeInterpreterToolResultContent, TextContent, UsageContent), got %d", len(msg.Contents))
	}

	// Check for CodeInterpreterToolCallContent
	codeCall, ok := msg.Contents[0].(*message.CodeInterpreterToolCallContent)
	if !ok {
		t.Fatalf("expected first content to be CodeInterpreterToolCallContent, got %T", msg.Contents[0])
	}
	if codeCall.CallID == "" {
		t.Error("expected CallID to be set")
	}
	if len(codeCall.Inputs) != 1 {
		t.Errorf("expected 1 input in code call, got %d", len(codeCall.Inputs))
	}
	if dataContent, ok := codeCall.Inputs[0].(*message.DataContent); ok {
		if dataContent.MediaType != "text/x-python" {
			t.Errorf("expected MediaType text/x-python, got %s", dataContent.MediaType)
		}
	}

	// Check for CodeInterpreterToolResultContent
	codeResult, ok := msg.Contents[1].(*message.CodeInterpreterToolResultContent)
	if !ok {
		t.Fatalf("expected second content to be CodeInterpreterToolResultContent, got %T", msg.Contents[1])
	}
	if codeResult.CallID != codeCall.CallID {
		t.Errorf("expected result CallID to match call CallID, got %s vs %s", codeResult.CallID, codeCall.CallID)
	}
	// The include=code_interpreter_call.outputs must surface the tool outputs
	// (logs + image + hosted file) into CodeInterpreterToolResultContent.Outputs.
	if len(codeResult.Outputs) != 3 {
		t.Fatalf("expected 3 code interpreter outputs (logs, image, file), got %d", len(codeResult.Outputs))
	}
	logsOutput, ok := codeResult.Outputs[0].(*message.TextContent)
	if !ok {
		t.Fatalf("expected first output to be TextContent (logs), got %T", codeResult.Outputs[0])
	}
	if logsOutput.Text != "15\n" {
		t.Errorf("expected logs output '15\\n', got %q", logsOutput.Text)
	}
	imageOutput, ok := codeResult.Outputs[1].(*message.URIContent)
	if !ok {
		t.Fatalf("expected second output to be URIContent (image), got %T", codeResult.Outputs[1])
	}
	if imageOutput.URI != "https://example.com/plot.png?download=1" {
		t.Errorf("expected image URI with query, got %q", imageOutput.URI)
	}
	if imageOutput.MediaType != "image/png" {
		t.Errorf("expected image media type 'image/png', got %q", imageOutput.MediaType)
	}
	hostedFile, ok := codeResult.Outputs[2].(*message.HostedFileContent)
	if !ok {
		t.Fatalf("expected third output to be HostedFileContent, got %T", codeResult.Outputs[2])
	}
	if hostedFile.FileID != "file_123" || hostedFile.MediaType != "text/csv" || hostedFile.Scope != "cntr_68fb7476c384819186524b78cdc3180000a9a0fdd06b3cd4" {
		t.Fatalf("hosted file = %#v", hostedFile)
	}

	// Check for TextContent
	textContent, ok := msg.Contents[2].(*message.TextContent)
	if !ok {
		t.Fatalf("expected third content to be TextContent, got %T", msg.Contents[2])
	}
	if textContent.Text != "15" {
		t.Errorf("expected text '15', got %q", textContent.Text)
	}

	// Check for UsageContent
	usageContent, ok := msg.Contents[3].(*message.UsageContent)
	if !ok {
		t.Fatalf("expected fourth content to be UsageContent, got %T", msg.Contents[3])
	}
	if usageContent.Details.InputTokenCount != 225 {
		t.Errorf("expected input tokens 225, got %d", usageContent.Details.InputTokenCount)
	}
	if usageContent.Details.OutputTokenCount != 34 {
		t.Errorf("expected output tokens 34, got %d", usageContent.Details.OutputTokenCount)
	}
}

func TestResponsesCodeInterpreterTool_Streaming(t *testing.T) {
	const input = `
            {
                "model":"gpt-4o-mini",
                "input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"Calculate 3+3"}]}],
                "tools":[{"type":"code_interpreter","container":{"type":"auto"}}],
                "include":["code_interpreter_call.outputs"],
                "stream":true
            }
            `

	const output = `event: response.created
data: {"type":"response.created","response":{"id":"resp_002","object":"response","created_at":1741892091,"status":"in_progress","model":"gpt-4o-mini","output":[]}}

event: response.output_item.added
data: {"type":"response.output_item.added","item":{"type":"code_interpreter_call","id":"call_code_002","code":"","container_id":"container_002","status":"in_progress","outputs":[]}}

event: response.code_interpreter_call_code.delta
data: {"type":"response.code_interpreter_call_code.delta","sequence_number":1,"output_index":0,"item_id":"call_code_002","delta":"print(3+3)"}

event: response.output_item.done
data: {"type":"response.output_item.done","item":{"type":"code_interpreter_call","id":"call_code_002","code":"print(3+3)","container_id":"container_002","status":"completed","outputs":[{"type":"logs","logs":"6\n"},{"type":"image","url":"https://example.com/plot.png"}]}}

event: response.output_item.added
data: {"type":"response.output_item.added","item":{"type":"message","id":"msg_002","role":"assistant","status":"in_progress","content":[]}}

event: response.output_text.delta
data: {"type":"response.output_text.delta","item_id":"msg_002","content_index":0,"delta":"6"}

event: response.output_item.done
data: {"type":"response.output_item.done","item":{"type":"message","id":"msg_002","status":"completed","role":"assistant","content":[{"type":"output_text","text":"6","annotations":[]}]}}

event: response.completed
data: {"type":"response.completed","response":{"id":"resp_002","object":"response","created_at":1741892091,"status":"completed","model":"gpt-4o-mini","output":[{"type":"code_interpreter_call","id":"call_code_002","code":"print(3+3)","container_id":"container_002","status":"completed","outputs":[{"type":"logs","logs":"6\n"},{"type":"image","url":"https://example.com/plot.png"}]},{"type":"message","id":"msg_002","status":"completed","role":"assistant","content":[{"type":"output_text","text":"6","annotations":[]}]}]}}

`

	server := newTestResponsesServerStreaming(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")

	var updates []*agent.ResponseUpdate
	var codeCall *message.CodeInterpreterToolCallContent
	var codeResult *message.CodeInterpreterToolResultContent
	for update, err := range a.RunText(t.Context(), "Calculate 3+3", agent.Stream(true),
		agent.WithTool(&hostedtool.CodeInterpreter{}),
	) {
		if err != nil {
			t.Fatalf("error = %v", err)
		}
		updates = append(updates, update)
		for _, content := range update.Contents {
			switch c := content.(type) {
			case *message.CodeInterpreterToolCallContent:
				codeCall = c
			case *message.CodeInterpreterToolResultContent:
				codeResult = c
			}
		}
	}

	if len(updates) < 3 {
		t.Errorf("expected at least 3 updates, got %d", len(updates))
	}

	// Streaming must emit structured code-interpreter content, matching the
	// non-streaming path and the .NET/Python SDKs, rather than a text blob.
	if codeCall == nil {
		t.Fatalf("expected a CodeInterpreterToolCallContent in the streamed updates")
	}
	if codeCall.CallID != "call_code_002" {
		t.Errorf("expected call CallID 'call_code_002', got %q", codeCall.CallID)
	}
	if len(codeCall.Inputs) != 1 {
		t.Fatalf("expected 1 input in code call, got %d", len(codeCall.Inputs))
	}
	dataContent, ok := codeCall.Inputs[0].(*message.DataContent)
	if !ok {
		t.Fatalf("expected input to be DataContent, got %T", codeCall.Inputs[0])
	}
	if dataContent.MediaType != "text/x-python" {
		t.Errorf("expected MediaType text/x-python, got %s", dataContent.MediaType)
	}
	if decoded, err := base64.StdEncoding.DecodeString(dataContent.Data); err != nil {
		t.Errorf("expected base64-encoded code, decode error: %v", err)
	} else if string(decoded) != "print(3+3)" {
		t.Errorf("expected decoded code 'print(3+3)', got %q", string(decoded))
	}

	if codeResult == nil {
		t.Fatalf("expected a CodeInterpreterToolResultContent in the streamed updates")
	}
	if codeResult.CallID != codeCall.CallID {
		t.Errorf("expected result CallID to match call CallID, got %s vs %s", codeResult.CallID, codeCall.CallID)
	}
	if len(codeResult.Outputs) != 2 {
		t.Fatalf("expected 2 outputs (logs + image), got %d", len(codeResult.Outputs))
	}
	logs, ok := codeResult.Outputs[0].(*message.TextContent)
	if !ok {
		t.Fatalf("expected first output to be TextContent, got %T", codeResult.Outputs[0])
	}
	if logs.Text != "6\n" {
		t.Errorf("expected logs '6\\n', got %q", logs.Text)
	}
	img, ok := codeResult.Outputs[1].(*message.URIContent)
	if !ok {
		t.Fatalf("expected second output to be URIContent, got %T", codeResult.Outputs[1])
	}
	if img.URI != "https://example.com/plot.png" {
		t.Errorf("expected image URI 'https://example.com/plot.png', got %q", img.URI)
	}
}

func TestResponsesCodeInterpreterTool_IncludeNotDuplicatedWhenCallerSupplied(t *testing.T) {
	// The caller already requested code_interpreter_call.outputs; the builder must not
	// append a second copy of the same include value.
	const input = `
            {
                "model":"gpt-4o-mini",
                "input":[{
                    "type":"message",
                    "role":"user",
                    "content":[{"type":"input_text","text":"Calculate the sum of numbers from 1 to 5"}]
                }],
                "tools":[{
                    "type":"code_interpreter",
                    "container":{"type":"auto"}
                }],
                "include":["code_interpreter_call.outputs"]
            }
            `

	const output = `
            {
              "id":"resp_dedup",
              "object":"response",
              "created_at":1761309813,
              "status":"completed",
              "model":"gpt-4o-mini",
              "output":[{
                "id":"msg_dedup",
                "type":"message",
                "status":"completed",
                "content":[{"type":"output_text","annotations":[],"text":"15"}],
                "role":"assistant"
              }],
              "usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}
            }
            `

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")

	_, err := a.RunText(t.Context(), "Calculate the sum of numbers from 1 to 5",
		agent.WithTool(&hostedtool.CodeInterpreter{}),
		openaiprovider.ResponsesNewParams(responses.ResponseNewParams{
			Include: []responses.ResponseIncludable{responses.ResponseIncludableCodeInterpreterCallOutputs},
		}),
	).Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}
}

func TestResponsesFileSearchTool_NonStreaming(t *testing.T) {
	const input = `
            {
                "model":"gpt-4o-mini",
                "input":[{
                    "type":"message",
                    "role":"user",
                    "content":[{"type":"input_text","text":"What does the doc say?"}]
                }],
                "include":["file_search_call.results"],
                "tools":[{
                    "type":"file_search",
                    "vector_store_ids":["vs_abc"]
                }]
            }
            `

	const output = `
            {
              "id":"resp_fs_001",
              "object":"response",
              "created_at":1761309813,
              "status":"completed",
              "model":"gpt-4o-mini",
              "output":[
                {
                  "id":"fs_001",
                  "type":"file_search_call",
                  "status":"completed",
                  "queries":["what does the doc say"],
                  "results":[
                    {
                      "file_id":"file_abc",
                      "filename":"doc.txt",
                      "score":0.87,
                      "text":"The doc says hello."
                    }
                  ]
                },
                {
                  "id":"msg_fs_001",
                  "type":"message",
                  "status":"completed",
                  "content":[{"type":"output_text","annotations":[],"text":"It says hello."}],
                  "role":"assistant"
                }
              ],
              "usage":{"input_tokens":20,"output_tokens":5,"total_tokens":25}
            }
            `

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")

	resp, err := a.RunText(t.Context(), "What does the doc say?",
		agent.WithTool(&hostedtool.FileSearch{
			Inputs: []message.Content{&message.HostedVectorStoreContent{VectorStoreID: "vs_abc"}},
		}),
	).Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}

	if len(resp.Messages) != 1 {
		t.Fatalf("expected 1 message, got %d", len(resp.Messages))
	}

	// Locate the TextContent surfaced from the file_search_call results.
	var found *message.TextContent
	for _, c := range resp.Messages[0].Contents {
		tc, ok := c.(*message.TextContent)
		if !ok {
			continue
		}
		for _, ann := range tc.Annotations {
			if ca, ok := ann.(*message.CitationAnnotation); ok && ca.FileID == "file_abc" {
				found = tc
				break
			}
		}
		if found != nil {
			break
		}
	}
	if found == nil {
		t.Fatalf("expected a TextContent surfacing the file_search_call result, got contents %+v", resp.Messages[0].Contents)
	}
	if found.Text != "The doc says hello." {
		t.Errorf("expected retrieved text to be surfaced, got %q", found.Text)
	}

	citation, ok := found.Annotations[0].(*message.CitationAnnotation)
	if !ok {
		t.Fatalf("expected CitationAnnotation, got %T", found.Annotations[0])
	}
	if citation.FileID != "file_abc" {
		t.Errorf("expected FileID file_abc, got %q", citation.FileID)
	}
	if citation.Title != "doc.txt" {
		t.Errorf("expected Title doc.txt, got %q", citation.Title)
	}
}

func TestResponsesFileSearchTool_Streaming(t *testing.T) {
	const input = `
            {
                "model":"gpt-4o-mini",
                "input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"search"}]}],
                "include":["file_search_call.results"],
                "tools":[{"type":"file_search","vector_store_ids":["vs_abc"]}],
                "stream":true
            }
            `

	const output = `event: response.created
data: {"type":"response.created","response":{"id":"resp_fs_str","object":"response","created_at":1741892091,"status":"in_progress","model":"gpt-4o-mini","output":[]}}

event: response.output_item.done
data: {"type":"response.output_item.done","response_id":"resp_fs_str","output_index":0,"item":{"type":"file_search_call","id":"fs_str","status":"completed","queries":["search"],"results":[{"file_id":"file_str","filename":"notes.md","score":0.9,"text":"streamed chunk"}]}}

event: response.completed
data: {"type":"response.completed","response":{"id":"resp_fs_str","object":"response","created_at":1741892091,"status":"completed","model":"gpt-4o-mini","output":[{"type":"file_search_call","id":"fs_str","status":"completed","queries":["search"],"results":[{"file_id":"file_str","filename":"notes.md","score":0.9,"text":"streamed chunk"}]}]}}

`

	server := newTestResponsesServerStreaming(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")

	var found *message.TextContent
	for update, err := range a.RunText(t.Context(), "search",
		agent.Stream(true),
		agent.WithTool(&hostedtool.FileSearch{
			Inputs: []message.Content{&message.HostedVectorStoreContent{VectorStoreID: "vs_abc"}},
		}),
	) {
		if err != nil {
			t.Fatalf("error = %v", err)
		}
		for _, c := range update.Contents {
			tc, ok := c.(*message.TextContent)
			if !ok {
				continue
			}
			for _, ann := range tc.Annotations {
				if ca, ok := ann.(*message.CitationAnnotation); ok && ca.FileID == "file_str" {
					found = tc
				}
			}
		}
	}
	if found == nil {
		t.Fatal("expected the streamed file_search_call result to be surfaced")
	}
	if found.Text != "streamed chunk" {
		t.Errorf("expected retrieved text 'streamed chunk', got %q", found.Text)
	}
}

func TestResponsesFileSearchTool_DoesNotDuplicateInclude(t *testing.T) {
	// The include is requested by the FileSearch tool; if the caller already set it
	// via ResponsesNewParams, it must not be appended twice.
	const input = `
            {
                "model":"gpt-4o-mini",
                "input":[{
                    "type":"message",
                    "role":"user",
                    "content":[{"type":"input_text","text":"hi"}]
                }],
                "include":["file_search_call.results"],
                "tools":[{
                    "type":"file_search",
                    "vector_store_ids":["vs_abc"]
                }]
            }
            `

	const output = `
            {
              "id":"resp_fs_002",
              "object":"response",
              "created_at":1761309813,
              "status":"completed",
              "model":"gpt-4o-mini",
              "output":[{
                "type":"message",
                "id":"msg_fs_002",
                "status":"completed",
                "role":"assistant",
                "content":[{"type":"output_text","annotations":[],"text":"hi"}]
              }]
            }
            `

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")

	_, err := a.RunText(t.Context(), "hi",
		openaiprovider.ResponsesNewParams(responses.ResponseNewParams{
			Include: []responses.ResponseIncludable{responses.ResponseIncludableFileSearchCallResults},
		}),
		agent.WithTool(&hostedtool.FileSearch{
			Inputs: []message.Content{&message.HostedVectorStoreContent{VectorStoreID: "vs_abc"}},
		}),
	).Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}
}

func TestResponsesFileSearchTool_NoResultsStillSurfaced(t *testing.T) {
	// A file_search_call with zero results must still be surfaced as an annotated
	// TextContent so the call (queries + status on RawRepresentation) is not dropped
	// and, being annotated, is not coalesced away.
	const input = `
            {
                "model":"gpt-4o-mini",
                "input":[{
                    "type":"message",
                    "role":"user",
                    "content":[{"type":"input_text","text":"anything?"}]
                }],
                "include":["file_search_call.results"],
                "tools":[{
                    "type":"file_search",
                    "vector_store_ids":["vs_abc"]
                }]
            }
            `

	const output = `
            {
              "id":"resp_fs_003",
              "object":"response",
              "created_at":1761309813,
              "status":"completed",
              "model":"gpt-4o-mini",
              "output":[
                {
                  "id":"fs_003",
                  "type":"file_search_call",
                  "status":"completed",
                  "queries":["anything"],
                  "results":[]
                },
                {
                  "id":"msg_fs_003",
                  "type":"message",
                  "status":"completed",
                  "content":[{"type":"output_text","annotations":[],"text":"Nothing found."}],
                  "role":"assistant"
                }
              ],
              "usage":{"input_tokens":20,"output_tokens":5,"total_tokens":25}
            }
            `

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")

	resp, err := a.RunText(t.Context(), "anything?",
		agent.WithTool(&hostedtool.FileSearch{
			Inputs: []message.Content{&message.HostedVectorStoreContent{VectorStoreID: "vs_abc"}},
		}),
	).Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}

	if len(resp.Messages) != 1 {
		t.Fatalf("expected 1 message, got %d", len(resp.Messages))
	}

	// Find the annotated TextContent surfacing the (empty) file_search_call.
	var found *message.TextContent
	for _, c := range resp.Messages[0].Contents {
		tc, ok := c.(*message.TextContent)
		if !ok {
			continue
		}
		for _, ann := range tc.Annotations {
			if ca, ok := ann.(*message.CitationAnnotation); ok && ca.ToolName == "file_search" {
				found = tc
				break
			}
		}
		if found != nil {
			break
		}
	}
	if found == nil {
		t.Fatalf("expected an annotated TextContent surfacing the empty file_search_call, got contents %+v", resp.Messages[0].Contents)
	}
	if found.RawRepresentation == nil {
		t.Error("expected the empty file_search_call to retain its RawRepresentation")
	}
}

func TestResponsesStreamingResponseWithIncompleteUpdate_HandlesCorrectly(t *testing.T) {
	const input = `
            {
                "model":"gpt-4o-mini",
                "input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"test"}]}],
                "stream":true
            }
            `

	const output = `event: response.created
data: {"type":"response.created","response":{"id":"resp_001","object":"response","created_at":1741892091,"status":"in_progress","model":"gpt-4o-mini","output":[]}}

event: response.incomplete
data: {"type":"response.incomplete","response":{"id":"resp_001","object":"response","created_at":1741892091,"status":"incomplete","model":"gpt-4o-mini","output":[],"incomplete_details":{"reason":"max_output_tokens"}}}

`

	server := newTestResponsesServerStreaming(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")

	var updates []*agent.ResponseUpdate
	for update, err := range a.RunText(t.Context(), "test", agent.Stream(true)) {
		if err != nil {
			t.Fatalf("error = %v", err)
		}
		updates = append(updates, update)
	}

	if len(updates) < 2 {
		t.Errorf("expected at least 2 updates, got %d", len(updates))
	}

	// Verify all updates have the same response ID
	for i, update := range updates {
		if update.ResponseID != "resp_001" {
			t.Errorf("update %d: expected ResponseID resp_001, got %s", i, update.ResponseID)
		}
	}
	if got := updates[len(updates)-1].FinishReason; got != "length" {
		t.Errorf("expected final FinishReason length, got %q", got)
	}
}

func TestResponsesResponseWithUsageDetails_ParsesTokenCounts(t *testing.T) {
	const input = `
            {
                "model":"gpt-4o-mini",
                "input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"test"}]}]
            }
            `

	const output = `
            {
              "id":"resp_001",
              "object":"response",
              "created_at":1741892091,
              "status":"completed",
              "model":"gpt-4o-mini",
              "output":[
                {
                  "type":"message",
                  "id":"msg_001",
                  "status":"completed",
                  "role":"assistant",
                  "content":[{"type":"output_text","text":"Done","annotations":[]}]
                }
              ],
              "usage":{
                "input_tokens":50,
                "output_tokens":25,
                "total_tokens":75,
                "input_tokens_details":{"cached_tokens":10,"cache_write_tokens":7},
                "output_tokens_details":{"reasoning_tokens":5}
              }
            }
            `

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")

	resp, err := a.RunText(t.Context(), "test").Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}

	// Find usage content
	usage := resp.Usage()
	if got := usage.AdditionalCounts["InputTokensDetails.CacheWriteTokens"]; got != 7 {
		t.Errorf("expected cache_write_tokens 7, got %v", got)
	}
	if usage.InputTokenCount != 50 {
		t.Errorf("expected input tokens 50, got %d", usage.InputTokenCount)
	}
	if usage.OutputTokenCount != 25 {
		t.Errorf("expected output tokens 25, got %d", usage.OutputTokenCount)
	}
	if usage.TotalTokenCount != 75 {
		t.Errorf("expected total tokens 75, got %d", usage.TotalTokenCount)
	}
	if usage.CachedInputTokenCount != 10 {
		t.Errorf("expected cached_input_tokens 10, got %v", usage.CachedInputTokenCount)
	}
	if usage.ReasoningTokenCount != 5 {
		t.Errorf("expected reasoning_tokens 5, got %v", usage.ReasoningTokenCount)
	}
}

func TestResponsesStreamingErrorUpdate_DocumentedFormat_ParsesCorrectly(t *testing.T) {
	const input = `
            {
                "model":"gpt-4o-mini",
                "input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"test"}]}],
                "stream":true
            }
            `

	const output = `event: response.created
data: {"type":"response.created","sequence_number":0,"response":{"id":"resp_001","object":"response","created_at":1741892091,"status":"in_progress","model":"gpt-4o-mini","output":[]}}

event: error
data: {"type":"error","sequence_number":1,"message":"Rate limit exceeded","code":"rate_limit_exceeded","param":"requests"}

event: response.failed
data: {"type":"response.failed","sequence_number":2,"response":{"id":"resp_001","object":"response","created_at":1741892091,"status":"failed","model":"gpt-4o-mini","output":[],"error":{"code":"rate_limit_exceeded","message":"Rate limit exceeded"}}}

`

	server := newTestResponsesServerStreaming(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")

	var updates []*agent.ResponseUpdate
	for update, err := range a.RunText(t.Context(), "test", agent.Stream(true)) {
		if err != nil {
			t.Fatalf("error = %v", err)
		}
		updates = append(updates, update)
	}

	// Find error update
	var errorUpdate *agent.ResponseUpdate
	for _, update := range updates {
		for _, content := range update.Contents {
			if _, ok := content.(*message.ErrorContent); ok {
				errorUpdate = update
				break
			}
		}
		if errorUpdate != nil {
			break
		}
	}

	if errorUpdate == nil {
		t.Fatal("expected to find an update with ErrorContent")
	}

	// Extract and verify error content
	var errorContent *message.ErrorContent
	for _, content := range errorUpdate.Contents {
		if ec, ok := content.(*message.ErrorContent); ok {
			errorContent = ec
			break
		}
	}

	if errorContent.Message != "Rate limit exceeded" {
		t.Errorf("expected error message 'Rate limit exceeded', got %q", errorContent.Message)
	}
	if errorContent.ErrorCode != "rate_limit_exceeded" {
		t.Errorf("expected error code 'rate_limit_exceeded', got %q", errorContent.ErrorCode)
	}
	if errorContent.Details != "requests" {
		t.Errorf("expected error details 'requests', got %q", errorContent.Details)
	}
}

func TestResponsesUserMessageWithEmptyText_CreatesEmptyInputPart(t *testing.T) {
	const input = `
            {
                "model":"gpt-4o-mini",
                "input":[
                    {
                        "type":"message",
                        "role":"user",
                        "content":[{"type":"input_text","text":""}]
                    }
                ]
            }
            `

	const output = `
            {
              "id":"resp_001",
              "object":"response",
              "created_at":1741892091,
              "status":"completed",
              "model":"gpt-4o-mini",
              "output":[
                {
                  "type":"message",
                  "id":"msg_001",
                  "status":"completed",
                  "role":"assistant",
                  "content":[{"type":"output_text","text":"Done","annotations":[]}]
                }
              ]
            }
            `

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")

	messages := []*message.Message{
		{Role: message.RoleUser, Contents: []message.Content{&message.TextContent{Text: ""}}},
	}

	resp, err := a.Run(t.Context(), messages).Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}

	if len(resp.Messages) != 1 {
		t.Logf("Messages received: %d", len(resp.Messages))
		for i, msg := range resp.Messages {
			t.Logf("  Message %d: ID=%s, Role=%s, Contents=%d", i, msg.ID, msg.Role, len(msg.Contents))
			for j, c := range msg.Contents {
				t.Logf("    Content %d: %T", j, c)
			}
		}
		t.Fatalf("expected 1 message, got %d", len(resp.Messages))
	}

	var responseText string
	for _, content := range resp.Messages[0].Contents {
		if tc, ok := content.(*message.TextContent); ok {
			responseText = tc.Text
		}
	}
	if responseText != "Done" {
		t.Errorf("expected response text 'Done', got %q", responseText)
	}
}

func TestResponsesResponseWithRefusalContent_ParsesCorrectly(t *testing.T) {
	const input = `
            {
                "model":"gpt-4o-mini",
                "input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"harmful request"}]}]
            }
            `

	const output = `
            {
              "id":"resp_001",
              "object":"response",
              "created_at":1741892091,
              "status":"completed",
              "model":"gpt-4o-mini",
              "output":[
                {
                  "type":"message",
                  "id":"msg_001",
                  "status":"completed",
                  "role":"assistant",
                  "content":[{"type":"refusal","refusal":"I cannot provide that information"}]
                }
              ]
            }
            `

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")

	resp, err := a.RunText(t.Context(), "harmful request").Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}

	if len(resp.Messages) != 1 {
		t.Fatalf("expected 1 message, got %d", len(resp.Messages))
	}

	// Find error content (refusal is mapped to ErrorContent)
	var errorContent *message.ErrorContent
	for _, content := range resp.Messages[0].Contents {
		if ec, ok := content.(*message.ErrorContent); ok {
			errorContent = ec
			break
		}
	}

	if errorContent == nil {
		t.Fatal("expected ErrorContent in message")
	}

	if errorContent.Message != "I cannot provide that information" {
		t.Errorf("expected error message 'I cannot provide that information', got %q", errorContent.Message)
	}
	if errorContent.ErrorCode != "Refusal" {
		t.Errorf("expected error code 'Refusal', got %q", errorContent.ErrorCode)
	}
}

func TestResponsesStreamingResponseWithAnnotations_HandlesCorrectly(t *testing.T) {
	const input = `
            {
                "model":"gpt-4o-mini",
                "input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"test"}]}],
                "stream":true
            }
            `

	const output = `event: response.created
data: {"type":"response.created","response":{"id":"resp_001","object":"response","created_at":1741892091,"status":"in_progress","model":"gpt-4o-mini","output":[]}}

event: response.output_text.delta
data: {"type":"response.output_text.delta","response_id":"resp_001","item_id":"msg_001","output_index":0,"content_index":0,"delta":"Annotated text"}

event: response.output_item.done
data: {"type":"response.output_item.done","response_id":"resp_001","output_index":0,"item":{"type":"message","id":"msg_001","status":"completed","role":"assistant","content":[{"type":"output_text","text":"Annotated text","annotations":[{"type":"file_citation","file_id":"file_123","start_index":0,"end_index":14}]}]}}

event: response.completed
data: {"type":"response.completed","response":{"id":"resp_001","object":"response","created_at":1741892091,"status":"completed","model":"gpt-4o-mini","output":[{"type":"message","id":"msg_001","status":"completed","role":"assistant","content":[{"type":"output_text","text":"Annotated text","annotations":[{"type":"file_citation","file_id":"file_123","start_index":0,"end_index":14}]}]}]}}

`

	server := newTestResponsesServerStreaming(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")

	var updates []*agent.ResponseUpdate
	for update, err := range a.RunText(t.Context(), "test", agent.Stream(true)) {
		if err != nil {
			t.Fatalf("error = %v", err)
		}
		updates = append(updates, update)
	}

	// Find an update with annotations
	var annotatedUpdate *agent.ResponseUpdate
	for _, update := range updates {
		for _, content := range update.Contents {
			if tc, ok := content.(*message.TextContent); ok {
				if len(tc.Annotations) > 0 {
					annotatedUpdate = update
					break
				}
			}
		}
		if annotatedUpdate != nil {
			break
		}
	}

	if annotatedUpdate == nil {
		t.Fatal("expected to find an update with annotations")
	}

	// Verify first content has annotations
	if len(annotatedUpdate.Contents) == 0 {
		t.Fatal("expected annotated update to have contents")
	}

	var firstAnnotations []message.Annotation
	if tc, ok := annotatedUpdate.Contents[0].(*message.TextContent); ok {
		firstAnnotations = tc.Annotations
	}

	if len(firstAnnotations) == 0 {
		t.Error("expected first content to have annotations")
	}

	var streamedText strings.Builder
	for _, update := range updates {
		for _, content := range update.Contents {
			if tc, ok := content.(*message.TextContent); ok {
				streamedText.WriteString(tc.Text)
			}
		}
	}
	if streamedText.String() != "Annotated text" {
		t.Fatalf("expected annotated output text once, got %q", streamedText.String())
	}
}

func TestResponsesAnnotations_NonStreaming_PreservesFidelity(t *testing.T) {
	const input = `
            {
                "model":"gpt-4o-mini",
                "input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]}]
            }
            `

	const output = `
            {
                "id":"resp_001",
                "object":"response",
                "created_at":1741892091,
                "status":"completed",
                "error":null,
                "incomplete_details":null,
                "model":"gpt-4o-mini",
                "output":[{
                    "type":"message",
                    "id":"msg_001",
                    "status":"completed",
                    "role":"assistant",
                    "content":[{"type":"output_text","text":"Annotated text","annotations":[
                        {"type":"url_citation","title":"Example","url":"https://example.com","start_index":0,"end_index":9},
                        {"type":"file_citation","file_id":"file_123","filename":"doc.pdf","index":0},
                        {"type":"container_file_citation","container_id":"cntr_1","file_id":"file_456","filename":"out.txt","start_index":2,"end_index":8}
                    ]}]
                }]
            }
            `

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")

	resp, err := a.RunText(t.Context(), "hello").Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}
	if len(resp.Messages) != 1 {
		t.Fatalf("expected 1 message, got %d", len(resp.Messages))
	}

	var annotations []message.Annotation
	for _, content := range resp.Messages[0].Contents {
		if tc, ok := content.(*message.TextContent); ok {
			annotations = tc.Annotations
		}
	}
	if len(annotations) != 3 {
		t.Fatalf("expected 3 annotations, got %d", len(annotations))
	}

	url, ok := annotations[0].(*message.CitationAnnotation)
	if !ok {
		t.Fatalf("annotation[0] type = %T, want *CitationAnnotation", annotations[0])
	}
	if url.Title != "Example" || url.URL != "https://example.com" {
		t.Errorf("url citation = %+v, want Title=Example URL=https://example.com", url)
	}
	if len(url.AnnotatedRegions) != 1 {
		t.Fatalf("url citation regions = %d, want 1", len(url.AnnotatedRegions))
	}
	if span, ok := url.AnnotatedRegions[0].(*message.TextSpanAnnotatedRegion); !ok {
		t.Errorf("url region type = %T, want *TextSpanAnnotatedRegion", url.AnnotatedRegions[0])
	} else if span.StartIndex == nil || *span.StartIndex != 0 || span.EndIndex == nil || *span.EndIndex != 9 {
		t.Errorf("url span = {%v,%v}, want {0,9}", span.StartIndex, span.EndIndex)
	}

	file, ok := annotations[1].(*message.CitationAnnotation)
	if !ok {
		t.Fatalf("annotation[1] type = %T, want *CitationAnnotation", annotations[1])
	}
	if file.FileID != "file_123" || file.Title != "doc.pdf" {
		t.Errorf("file citation = %+v, want FileID=file_123 Title=doc.pdf", file)
	}

	container, ok := annotations[2].(*message.CitationAnnotation)
	if !ok {
		t.Fatalf("annotation[2] type = %T, want *CitationAnnotation", annotations[2])
	}
	if container.FileID != "file_456" || container.Title != "out.txt" {
		t.Errorf("container citation = %+v, want FileID=file_456 Title=out.txt", container)
	}
	if container.AdditionalProperties["ContainerId"] != "cntr_1" {
		t.Errorf("container id = %v, want cntr_1", container.AdditionalProperties["ContainerId"])
	}
	if len(container.AnnotatedRegions) != 1 {
		t.Fatalf("container regions = %d, want 1", len(container.AnnotatedRegions))
	}
	if span, ok := container.AnnotatedRegions[0].(*message.TextSpanAnnotatedRegion); !ok {
		t.Errorf("container region type = %T, want *TextSpanAnnotatedRegion", container.AnnotatedRegions[0])
	} else if span.StartIndex == nil || *span.StartIndex != 2 || span.EndIndex == nil || *span.EndIndex != 8 {
		t.Errorf("container span = {%v,%v}, want {2,8}", span.StartIndex, span.EndIndex)
	}
}

func TestResponsesResponseWithInputImageHttpUrl_ParsesAsUriContent(t *testing.T) {
	t.Skip("Skipping: input_image in output messages not yet supported by SDK")
	const input = `
            {
                "model":"gpt-4o-mini",
                "input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"What is in this image?"}]}]
            }
            `

	// The output includes a message with input_image content that has an image_url property with HTTP URL.
	const output = `
            {
              "id":"resp_001",
              "object":"response",
              "created_at":1741892091,
              "status":"completed",
              "model":"gpt-4o-mini",
              "output":[
                {
                  "type":"message",
                  "id":"msg_001",
                  "status":"completed",
                  "role":"user",
                  "content":[
                    {"type":"input_image","image_url":"https://example.com/image.png"}
                  ]
                },
                {
                  "type":"message",
                  "id":"msg_002",
                  "status":"completed",
                  "role":"assistant",
                  "content":[
                    {"type":"output_text","text":"This is a cat.","annotations":[]}
                  ]
                }
              ]
            }
            `

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")

	resp, err := a.RunText(t.Context(), "What is in this image?").Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}

	if len(resp.Messages) != 2 {
		t.Fatalf("expected 2 messages, got %d", len(resp.Messages))
	}

	// First message should be user with URI content
	userMsg := resp.Messages[0]
	if userMsg.Role != message.RoleUser {
		t.Errorf("expected first message to be user, got %s", userMsg.Role)
	}

	// HTTP URL should be returned as URIContent
	var imageContent *message.URIContent
	for _, content := range userMsg.Contents {
		if uc, ok := content.(*message.URIContent); ok {
			imageContent = uc
			break
		}
	}
	if imageContent == nil {
		t.Fatal("expected URIContent in user message")
	}
	if imageContent.URI != "https://example.com/image.png" {
		t.Errorf("expected URI https://example.com/image.png, got %s", imageContent.URI)
	}
	if imageContent.MediaType != "image/*" {
		t.Errorf("expected MediaType image/*, got %s", imageContent.MediaType)
	}

	// Second message should be assistant with text
	assistantMsg := resp.Messages[1]
	if assistantMsg.Role != message.RoleAssistant {
		t.Errorf("expected second message to be assistant, got %s", assistantMsg.Role)
	}

	var responseText string
	for _, content := range assistantMsg.Contents {
		if tc, ok := content.(*message.TextContent); ok {
			responseText = tc.Text
		}
	}
	if responseText != "This is a cat." {
		t.Errorf("expected response text 'This is a cat.', got %q", responseText)
	}
}

func TestResponsesResponseWithInputImageDataUri_ParsesAsDataContent(t *testing.T) {
	t.Skip("Skipping: input_image in output messages not yet supported by SDK")
	const input = `
            {
                "model":"gpt-4o-mini",
                "input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"What is in this image?"}]}]
            }
            `

	// The output includes a message with input_image content that has an image_url property with a data URI.
	const output = `
            {
              "id":"resp_001",
              "object":"response",
              "created_at":1741892091,
              "status":"completed",
              "model":"gpt-4o-mini",
              "output":[
                {
                  "type":"message",
                  "id":"msg_001",
                  "status":"completed",
                  "role":"user",
                  "content":[
                    {"type":"input_image","image_url":"data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=="}
                  ]
                },
                {
                  "type":"message",
                  "id":"msg_002",
                  "status":"completed",
                  "role":"assistant",
                  "content":[
                    {"type":"output_text","text":"This is a red pixel.","annotations":[]}
                  ]
                }
              ]
            }
            `

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")

	resp, err := a.RunText(t.Context(), "What is in this image?").Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}

	if len(resp.Messages) != 2 {
		t.Fatalf("expected 2 messages, got %d", len(resp.Messages))
	}

	// First message should be user with Data content
	userMsg := resp.Messages[0]
	if userMsg.Role != message.RoleUser {
		t.Errorf("expected first message to be user, got %s", userMsg.Role)
	}

	// Data URI should be returned as DataContent
	var imageContent *message.DataContent
	for _, content := range userMsg.Contents {
		if dc, ok := content.(*message.DataContent); ok {
			imageContent = dc
			break
		}
	}
	if imageContent == nil {
		t.Fatal("expected DataContent in user message")
	}
	if imageContent.MediaType != "image/png" {
		t.Errorf("expected MediaType image/png, got %s", imageContent.MediaType)
	}
	if len(imageContent.Data) == 0 {
		t.Error("expected Data to have content")
	}

	// Second message should be assistant with text
	assistantMsg := resp.Messages[1]
	if assistantMsg.Role != message.RoleAssistant {
		t.Errorf("expected second message to be assistant, got %s", assistantMsg.Role)
	}

	var responseText string
	for _, content := range assistantMsg.Contents {
		if tc, ok := content.(*message.TextContent); ok {
			responseText = tc.Text
		}
	}
	if responseText != "This is a red pixel." {
		t.Errorf("expected response text 'This is a red pixel.', got %q", responseText)
	}
}

func TestResponsesResponseWithEndUserId_IncludesInAdditionalProperties(t *testing.T) {
	const input = `
            {
                "model":"gpt-4o-mini",
                "input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"test"}]}]
            }
            `

	const output = `
            {
              "id":"resp_001",
              "object":"response",
              "created_at":1741892091,
              "status":"completed",
              "model":"gpt-4o-mini",
              "output":[{"type":"message","id":"msg_001","status":"completed","role":"assistant","content":[{"type":"output_text","text":"Done","annotations":[]}]}],
			  "user":"user_123",
			  "safety_identifier":"safety_123"
            }
            `

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")

	resp, err := a.RunText(t.Context(), "test").Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}

	// Verify response has EndUserId in AdditionalProperties
	if resp.AdditionalProperties == nil {
		t.Fatal("expected AdditionalProperties to be set")
	}
	if endUserID, ok := resp.AdditionalProperties["EndUserId"]; !ok {
		t.Error("expected EndUserId in AdditionalProperties")
	} else if endUserID != "user_123" {
		t.Errorf("expected EndUserId 'user_123', got %v", endUserID)
	}
	if safetyIdentifier := resp.AdditionalProperties["SafetyIdentifier"]; safetyIdentifier != "safety_123" {
		t.Errorf("expected SafetyIdentifier 'safety_123', got %v", safetyIdentifier)
	}
}

func TestResponsesResponseWithError_IncludesInAdditionalPropertiesAndMessage(t *testing.T) {
	const input = `
            {
                "model":"gpt-4o-mini",
                "input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"test"}]}]
            }
            `

	const output = `
            {
              "id":"resp_001",
              "object":"response",
              "created_at":1741892091,
              "status":"failed",
              "model":"gpt-4o-mini",
              "output":[{"type":"message","id":"msg_001","status":"completed","role":"assistant","content":[{"type":"output_text","text":"Processing","annotations":[]}]}],
              "error":{"code":"rate_limit_exceeded","message":"Rate limit exceeded"}
            }
            `

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")

	resp, err := a.RunText(t.Context(), "test").Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}

	// Verify response has Error in AdditionalProperties
	if resp.AdditionalProperties == nil {
		t.Fatal("expected AdditionalProperties to be set")
	}
	if responseError, ok := resp.AdditionalProperties["Error"].(responses.ResponseError); !ok {
		t.Fatalf("Error metadata = %T, want responses.ResponseError", resp.AdditionalProperties["Error"])
	} else if responseError.Message != "Rate limit exceeded" {
		t.Errorf("Error metadata message = %q", responseError.Message)
	}

	// Verify last message contains error content
	if len(resp.Messages) == 0 {
		t.Fatal("expected at least one message")
	}
	lastMessage := resp.Messages[len(resp.Messages)-1]
	var errorContent *message.ErrorContent
	for _, content := range lastMessage.Contents {
		if ec, ok := content.(*message.ErrorContent); ok {
			errorContent = ec
			break
		}
	}
	if errorContent == nil {
		t.Fatal("expected ErrorContent in last message")
	}
	if errorContent.Message != "Rate limit exceeded" {
		t.Errorf("expected error message 'Rate limit exceeded', got %q", errorContent.Message)
	}
	if errorContent.ErrorCode != "rate_limit_exceeded" {
		t.Errorf("expected error code 'rate_limit_exceeded', got %q", errorContent.ErrorCode)
	}
}

func TestResponsesResponseWithFailedStatusWithoutErrorDetails_UsesDefaultErrorContent(t *testing.T) {
	const input = `
            {
                "model":"gpt-4o-mini",
                "input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"test"}]}]
            }
            `

	const output = `
            {
              "id":"resp_004",
              "object":"response",
              "created_at":1741892091,
              "status":"failed",
              "model":"gpt-4o-mini",
              "output":[]
            }
            `

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")

	resp, err := a.RunText(t.Context(), "test").Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}
	if len(resp.Messages) == 0 {
		t.Fatal("expected at least one message")
	}

	lastMessage := resp.Messages[len(resp.Messages)-1]
	var errorContent *message.ErrorContent
	for _, content := range lastMessage.Contents {
		if ec, ok := content.(*message.ErrorContent); ok {
			errorContent = ec
			break
		}
	}
	if errorContent == nil {
		t.Fatal("expected ErrorContent in last message")
	}
	if errorContent.Message != "The agent run failed." {
		t.Errorf("expected default error message, got %q", errorContent.Message)
	}
	if errorContent.ErrorCode != "failed" {
		t.Errorf("expected default error code, got %q", errorContent.ErrorCode)
	}
}

func TestResponsesStreamingErrorUpdate_ActualErroneousFormat_ParsesCorrectly(t *testing.T) {
	const input = `
            {
                "model":"gpt-4o-mini",
                "input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"test"}]}],
                "stream":true
            }
            `

	const output = `event: response.created
data: {"type":"response.created","sequence_number":0,"response":{"id":"resp_002","object":"response","created_at":1741892091,"status":"in_progress","model":"gpt-4o-mini","output":[]}}

event: error
data: {"type":"error","sequence_number":1,"error":{"message":"Content filter triggered","code":"content_filter","param":"safety"}}

event: response.failed
data: {"type":"response.failed","sequence_number":2,"response":{"id":"resp_002","object":"response","created_at":1741892091,"status":"failed","model":"gpt-4o-mini","output":[],"error":{"code":"content_filter","message":"Content filter triggered"}}}

`

	server := newTestResponsesServerStreaming(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")

	var updates []*agent.ResponseUpdate
	var streamErr error
	for update, err := range a.RunText(t.Context(), "test", agent.Stream(true)) {
		if err != nil {
			// When there's an error event in the stream, the SDK returns it as a Go error
			streamErr = err
			break
		}
		updates = append(updates, update)
	}

	// The SDK returns error events as Go errors, not as ErrorContent in updates
	// Verify we got an error
	if streamErr == nil {
		t.Fatal("expected error from stream")
	}

	// Verify the error message contains the expected information
	errMsg := streamErr.Error()
	if !strings.Contains(errMsg, "Content filter triggered") {
		t.Errorf("expected error message to contain 'Content filter triggered', got %q", errMsg)
	}
	if !strings.Contains(errMsg, "content_filter") {
		t.Errorf("expected error message to contain 'content_filter', got %q", errMsg)
	}
}

func TestResponsesStreamingErrorUpdate_NoErrorInformation_HandlesGracefully(t *testing.T) {
	const input = `
            {
                "model":"gpt-4o-mini",
                "input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"test"}]}],
                "stream":true
            }
            `

	const output = `event: response.created
data: {"type":"response.created","sequence_number":0,"response":{"id":"resp_003","object":"response","created_at":1741892091,"status":"in_progress","model":"gpt-4o-mini","output":[]}}

event: error
data: {"type":"error","sequence_number":1}

event: response.failed
data: {"type":"response.failed","sequence_number":2,"response":{"id":"resp_003","object":"response","created_at":1741892091,"status":"failed","model":"gpt-4o-mini","output":[]}}

`

	server := newTestResponsesServerStreaming(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")

	var updates []*agent.ResponseUpdate
	for update, err := range a.RunText(t.Context(), "test", agent.Stream(true)) {
		if err != nil {
			t.Fatalf("error = %v", err)
		}
		updates = append(updates, update)
	}

	// Find synthesized failure content from the response.failed event.
	var errorUpdate *agent.ResponseUpdate
	for _, update := range updates {
		for _, content := range update.Contents {
			if ec, ok := content.(*message.ErrorContent); ok && ec.Message == "The agent run failed." {
				errorUpdate = update
				break
			}
		}
		if errorUpdate != nil {
			break
		}
	}

	if errorUpdate == nil {
		t.Fatal("expected to find an update with ErrorContent")
	}

	var errorContent *message.ErrorContent
	for _, content := range errorUpdate.Contents {
		if ec, ok := content.(*message.ErrorContent); ok {
			errorContent = ec
			break
		}
	}

	if errorContent == nil {
		t.Fatal("expected ErrorContent in error update")
	}
	if errorContent.Message != "The agent run failed." {
		t.Errorf("expected default Message, got %q", errorContent.Message)
	}
	if errorContent.ErrorCode != "failed" {
		t.Errorf("expected default ErrorCode, got %q", errorContent.ErrorCode)
	}
	if errorContent.Details != "" {
		t.Errorf("expected empty Details, got %q", errorContent.Details)
	}
}

func TestResponsesUserMessageWithVariousContentTypes_ConvertsCorrectly(t *testing.T) {
	const input = `
            {
                "model":"gpt-4o-mini",
                "input":[
                    {
                        "type":"message",
                        "role":"user",
                        "content":[
                            {"type":"input_text","text":"Here is some text"},
							{"type":"input_image","image_url":"https://example.com/image.jpg","detail":"high"},
							{"type":"input_file","file_url":"https://example.com/document.pdf"},
							{"type":"input_file","file_data":"data:application/pdf;base64,cGRmZGF0YQ==","filename":"report.pdf"},
							{"type":"input_file","file_id":"file_123","filename":"hosted.pdf"}
                        ]
                    }
                ]
            }
            `

	const output = `
            {
              "id":"resp_001",
              "object":"response",
              "created_at":1741892091,
              "status":"completed",
              "model":"gpt-4o-mini",
              "output":[
                {
                  "type":"message",
                  "id":"msg_001",
                  "status":"completed",
                  "role":"assistant",
                  "content":[{"type":"output_text","text":"Processed","annotations":[]}]
                }
              ]
            }
            `

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")

	// Create a message with text and image
	messages := []*message.Message{
		{
			Role: message.RoleUser,
			Contents: []message.Content{
				&message.TextContent{Text: "Here is some text"},
				&message.URIContent{
					URI:       "https://example.com/image.jpg",
					MediaType: "image/jpeg",
					ContentHeader: message.ContentHeader{
						AdditionalProperties: map[string]any{"detail": "high"},
					},
				},
				&message.URIContent{
					URI:       "https://example.com/document.pdf",
					MediaType: "application/pdf",
				},
				&message.DataContent{
					Data:      "cGRmZGF0YQ==",
					MediaType: "application/pdf",
					Name:      "report.pdf",
				},
				&message.HostedFileContent{
					FileID:    "file_123",
					Name:      "hosted.pdf",
					MediaType: "application/pdf",
				},
			},
		},
	}

	resp, err := a.Run(t.Context(), messages).Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}

	if len(resp.Messages) != 1 {
		t.Fatalf("expected 1 message, got %d", len(resp.Messages))
	}

	var responseText string
	for _, content := range resp.Messages[0].Contents {
		if tc, ok := content.(*message.TextContent); ok {
			responseText = tc.Text
		}
	}
	if responseText != "Processed" {
		t.Errorf("expected response text 'Processed', got %q", responseText)
	}
}

// The generated image's media type must follow the call's output_format rather
// than always being image/png, matching the Python client (and the streaming
// partial path).
func TestResponsesImageGenerationCall_UsesOutputFormat(t *testing.T) {
	const imageBase64 = "iVBORw0KGgo="
	const input = `{"model":"gpt-4o-mini","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"draw"}]}]}`
	const output = `{
		"id":"resp_fmt","object":"response","created_at":1741892091,"status":"completed","model":"gpt-4o-mini",
		"output":[{"type":"image_generation_call","id":"ig_fmt","status":"completed","output_format":"webp","result":"` + imageBase64 + `"}]
	}`

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	resp, err := newTestResponsesClient(server, "gpt-4o-mini").RunText(t.Context(), "draw").Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}
	var image *message.DataContent
	for content := range resp.Contents() {
		if r, ok := content.(*message.ImageGenerationToolResultContent); ok && len(r.Outputs) == 1 {
			image, _ = r.Outputs[0].(*message.DataContent)
		}
	}
	if image == nil {
		t.Fatal("no image data content surfaced")
	}
	if image.MediaType != "image/webp" {
		t.Errorf("MediaType = %q, want %q", image.MediaType, "image/webp")
	}
}

func TestResponsesNonStreamingImageGenerationCall_MapsToToolContents(t *testing.T) {
	const imageBase64 = "iVBORw0KGgo="
	const input = `
            {
                "model":"gpt-4o-mini",
                "input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"draw"}]}]
            }
            `

	const output = `
            {
              "id":"resp_001",
              "object":"response",
              "created_at":1741892091,
              "status":"completed",
              "model":"gpt-4o-mini",
              "output":[{
                "type":"image_generation_call",
                "id":"ig_123",
                "status":"completed",
                "result":"` + imageBase64 + `"
              }]
            }
            `

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")
	resp, err := a.RunText(t.Context(), "draw").Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}

	var call *message.ImageGenerationToolCallContent
	var result *message.ImageGenerationToolResultContent
	for content := range resp.Contents() {
		switch content := content.(type) {
		case *message.ImageGenerationToolCallContent:
			call = content
		case *message.ImageGenerationToolResultContent:
			result = content
		}
	}
	if call == nil || call.CallID != "ig_123" {
		t.Fatalf("call = %#v, want CallID ig_123", call)
	}
	if result == nil || result.CallID != "ig_123" || len(result.Outputs) != 1 {
		t.Fatalf("result = %#v, want one output for CallID ig_123", result)
	}
	image, ok := result.Outputs[0].(*message.DataContent)
	if !ok {
		t.Fatalf("output = %T, want *message.DataContent", result.Outputs[0])
	}
	if image.Data != imageBase64 {
		t.Errorf("Data = %q, want %q", image.Data, imageBase64)
	}
	if image.MediaType != "image/png" {
		t.Errorf("MediaType = %q, want %q", image.MediaType, "image/png")
	}
	if result.RawRepresentation == nil {
		t.Error("RawRepresentation is nil")
	}
}

func TestResponsesStreamingImageGenerationCall_MapsToToolContents(t *testing.T) {
	const imageBase64 = "iVBORw0KGgo="
	const input = `
            {
                "model":"gpt-4o-mini",
                "input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"draw"}]}],
                "stream":true
            }
            `

	const output = `event: response.created
data: {"type":"response.created","sequence_number":0,"response":{"id":"resp_001","object":"response","created_at":1741892091,"status":"in_progress","model":"gpt-4o-mini","output":[]}}

event: response.image_generation_call.in_progress
data: {"type":"response.image_generation_call.in_progress","sequence_number":1,"output_index":0,"item_id":"ig_123"}

event: response.image_generation_call.partial_image
data: {"type":"response.image_generation_call.partial_image","sequence_number":2,"output_index":0,"item_id":"ig_123","partial_image_index":0,"partial_image_b64":"` + imageBase64 + `","output_format":"webp"}

event: response.output_item.done
data: {"type":"response.output_item.done","sequence_number":3,"output_index":0,"item":{"type":"image_generation_call","id":"ig_123","status":"completed","result":"` + imageBase64 + `"}}

event: response.completed
data: {"type":"response.completed","sequence_number":4,"response":{"id":"resp_001","object":"response","created_at":1741892091,"status":"completed","model":"gpt-4o-mini","output":[]}}

`

	server := newTestResponsesServerStreaming(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")
	var call *message.ImageGenerationToolCallContent
	var result *message.ImageGenerationToolResultContent
	for update, err := range a.RunText(t.Context(), "draw", agent.Stream(true)) {
		if err != nil {
			t.Fatalf("error = %v", err)
		}
		for _, content := range update.Contents {
			switch content := content.(type) {
			case *message.ImageGenerationToolCallContent:
				call = content
			case *message.ImageGenerationToolResultContent:
				result = content
			}
		}
	}

	if call == nil || call.CallID != "ig_123" {
		t.Fatalf("call = %#v, want CallID ig_123", call)
	}
	if result == nil || result.CallID != "ig_123" || len(result.Outputs) != 1 {
		t.Fatalf("result = %#v, want one output for CallID ig_123", result)
	}
	image, ok := result.Outputs[0].(*message.DataContent)
	if !ok {
		t.Fatalf("output = %T, want *message.DataContent", result.Outputs[0])
	}
	if image.Data != imageBase64 || image.MediaType != "image/webp" {
		t.Fatalf("image content = %#v", image)
	}
	if image.AdditionalProperties["ItemId"] != "ig_123" || image.AdditionalProperties["OutputIndex"] != int64(0) || image.AdditionalProperties["PartialImageIndex"] != int64(0) {
		t.Fatalf("image metadata = %#v", image.AdditionalProperties)
	}
	if result.RawRepresentation == nil {
		t.Error("RawRepresentation is nil")
	}
}

// With no partial_image event, the finished image is emitted from
// output_item.done and its media type must follow the call's output_format.
func TestResponsesStreamingImageGenerationCall_NoPartial_UsesOutputFormat(t *testing.T) {
	const imageBase64 = "iVBORw0KGgo="
	const input = `{"model":"gpt-4o-mini","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"draw"}]}],"stream":true}`
	const output = `event: response.created
data: {"type":"response.created","sequence_number":0,"response":{"id":"resp_002","object":"response","created_at":1741892091,"status":"in_progress","model":"gpt-4o-mini","output":[]}}

event: response.image_generation_call.in_progress
data: {"type":"response.image_generation_call.in_progress","sequence_number":1,"output_index":0,"item_id":"ig_np"}

event: response.output_item.done
data: {"type":"response.output_item.done","sequence_number":2,"output_index":0,"item":{"type":"image_generation_call","id":"ig_np","status":"completed","output_format":"webp","result":"` + imageBase64 + `"}}

event: response.completed
data: {"type":"response.completed","sequence_number":3,"response":{"id":"resp_002","object":"response","created_at":1741892091,"status":"completed","model":"gpt-4o-mini","output":[]}}

`

	server := newTestResponsesServerStreaming(t, input, output)
	defer server.Close()

	var image *message.DataContent
	for update, err := range newTestResponsesClient(server, "gpt-4o-mini").RunText(t.Context(), "draw", agent.Stream(true)) {
		if err != nil {
			t.Fatalf("error = %v", err)
		}
		for _, content := range update.Contents {
			if r, ok := content.(*message.ImageGenerationToolResultContent); ok && len(r.Outputs) == 1 {
				image, _ = r.Outputs[0].(*message.DataContent)
			}
		}
	}
	if image == nil {
		t.Fatal("no image data content surfaced from output_item.done")
	}
	if image.MediaType != "image/webp" {
		t.Errorf("MediaType = %q, want image/webp", image.MediaType)
	}
}

func TestResponsesNonStreamingWebSearchCall_MapsToToolContents(t *testing.T) {
	const input = `
            {
                "model":"gpt-4o-mini",
                "input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"search"}]}]
            }
            `

	const output = `
            {
              "id":"resp_001",
              "object":"response",
              "created_at":1741892091,
              "status":"completed",
              "model":"gpt-4o-mini",
              "output":[{
                "type":"web_search_call",
                "id":"ws_123",
                "status":"completed",
                "action":{
                  "type":"search",
                  "queries":["first query","second query"],
                  "query":"legacy query",
                  "sources":[{"type":"url","url":"https://example.com/source"}]
                }
              }]
            }
            `

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")
	resp, err := a.RunText(t.Context(), "search").Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}

	var call *message.WebSearchToolCallContent
	var result *message.WebSearchToolResultContent
	for content := range resp.Contents() {
		switch content := content.(type) {
		case *message.WebSearchToolCallContent:
			call = content
		case *message.WebSearchToolResultContent:
			result = content
		}
	}
	if call == nil || call.CallID != "ws_123" || !reflect.DeepEqual(call.Queries, []string{"first query", "second query"}) {
		t.Fatalf("call = %#v", call)
	}
	if call.RawRepresentation != nil {
		t.Error("call RawRepresentation is non-nil")
	}
	if result == nil || result.CallID != "ws_123" || len(result.Outputs) != 1 {
		t.Fatalf("result = %#v", result)
	}
	source, ok := result.Outputs[0].(*message.URIContent)
	if !ok || source.URI != "https://example.com/source" || source.MediaType != "text/html" || source.RawRepresentation == nil {
		t.Fatalf("source = %#v", result.Outputs[0])
	}
	if result.RawRepresentation == nil {
		t.Error("result RawRepresentation is nil")
	}
}

func TestResponsesStreamingWebSearchCall_MapsToToolContents(t *testing.T) {
	const input = `
            {
                "model":"gpt-4o-mini",
                "input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"search"}]}],
                "stream":true
            }
            `

	const output = `event: response.created
data: {"type":"response.created","sequence_number":0,"response":{"id":"resp_001","object":"response","created_at":1741892091,"status":"in_progress","model":"gpt-4o-mini","output":[]}}

event: response.web_search_call.in_progress
data: {"type":"response.web_search_call.in_progress","sequence_number":1,"output_index":0,"item_id":"ws_123"}

event: response.output_item.done
data: {"type":"response.output_item.done","sequence_number":2,"output_index":0,"item":{"type":"web_search_call","id":"ws_123","status":"completed","action":{"type":"search","query":"fallback query","sources":[{"type":"url","url":"https://example.com/source"}]}}}

event: response.completed
data: {"type":"response.completed","sequence_number":3,"response":{"id":"resp_001","object":"response","created_at":1741892091,"status":"completed","model":"gpt-4o-mini","output":[]}}

`

	server := newTestResponsesServerStreaming(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")
	var calls []*message.WebSearchToolCallContent
	var result *message.WebSearchToolResultContent
	for update, err := range a.RunText(t.Context(), "search", agent.Stream(true)) {
		if err != nil {
			t.Fatalf("error = %v", err)
		}
		for _, content := range update.Contents {
			switch content := content.(type) {
			case *message.WebSearchToolCallContent:
				calls = append(calls, content)
			case *message.WebSearchToolResultContent:
				result = content
			}
		}
	}

	if len(calls) != 2 || calls[0].CallID != "ws_123" || calls[0].RawRepresentation == nil {
		t.Fatalf("calls = %#v", calls)
	}
	if !reflect.DeepEqual(calls[1].Queries, []string{"fallback query"}) || calls[1].RawRepresentation != nil {
		t.Fatalf("completed call = %#v", calls[1])
	}
	if result == nil || result.CallID != "ws_123" || len(result.Outputs) != 1 || result.RawRepresentation == nil {
		t.Fatalf("result = %#v", result)
	}
}

func TestResponsesToolCallResult_DataContent_SerializesAsInputImage(t *testing.T) {
	// A minimal 1x1 PNG image as base64
	const imageBase64 = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=="

	const input = `
            {
                "model":"gpt-4o-mini",
                "input":[
                    {
                        "type":"message",
                        "role":"user",
                        "content":[{"type":"input_text","text":"test"}]
                    },
                    {
                        "type":"function_call_output",
                        "call_id":"call_123",
                        "output":[{"type":"input_image","image_url":"data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=="}]
                    }
                ]
            }
            `

	const output = `
            {
              "id":"resp_001",
              "object":"response",
              "created_at":1741892091,
              "status":"completed",
              "model":"gpt-4o-mini",
              "output":[
                {
                  "type":"message",
                  "id":"msg_001",
                  "status":"completed",
                  "role":"assistant",
                  "content":[{"type":"output_text","text":"Image received","annotations":[]}]
                }
              ]
            }
            `

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")

	messages := []*message.Message{
		{Role: message.RoleUser, Contents: []message.Content{&message.TextContent{Text: "test"}}},
		{Role: message.RoleTool, Contents: []message.Content{
			&message.FunctionResultContent{
				CallID: "call_123",
				Result: []message.Content{
					&message.DataContent{
						Data:      imageBase64,
						MediaType: "image/png",
					},
				},
			},
		}},
	}

	resp, err := a.Run(t.Context(), messages).Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}

	if len(resp.Messages) != 1 {
		t.Fatalf("expected 1 message, got %d", len(resp.Messages))
	}

	var responseText string
	for _, content := range resp.Messages[0].Contents {
		if tc, ok := content.(*message.TextContent); ok {
			responseText = tc.Text
		}
	}
	if responseText != "Image received" {
		t.Errorf("expected response text 'Image received', got %q", responseText)
	}
}

func TestResponsesToolCallResult_UriContent_SerializesAsInputImage(t *testing.T) {
	const input = `
            {
                "model":"gpt-4o-mini",
                "input":[
                    {
                        "type":"message",
                        "role":"user",
                        "content":[{"type":"input_text","text":"test"}]
                    },
                    {
                        "type":"function_call_output",
                        "call_id":"call_456",
                        "output":[{"type":"input_image","image_url":"https://example.com/photo.jpg"}]
                    }
                ]
            }
            `

	const output = `
            {
              "id":"resp_002",
              "object":"response",
              "created_at":1741892091,
              "status":"completed",
              "model":"gpt-4o-mini",
              "output":[
                {
                  "type":"message",
                  "id":"msg_002",
                  "status":"completed",
                  "role":"assistant",
                  "content":[{"type":"output_text","text":"Image URL received","annotations":[]}]
                }
              ]
            }
            `

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")

	messages := []*message.Message{
		{Role: message.RoleUser, Contents: []message.Content{&message.TextContent{Text: "test"}}},
		{Role: message.RoleTool, Contents: []message.Content{
			&message.FunctionResultContent{
				CallID: "call_456",
				Result: []message.Content{
					&message.URIContent{
						URI:       "https://example.com/photo.jpg",
						MediaType: "image/jpeg",
					},
				},
			},
		}},
	}

	resp, err := a.Run(t.Context(), messages).Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}

	if len(resp.Messages) != 1 {
		t.Fatalf("expected 1 message, got %d", len(resp.Messages))
	}

	var responseText string
	for _, content := range resp.Messages[0].Contents {
		if tc, ok := content.(*message.TextContent); ok {
			responseText = tc.Text
		}
	}
	if responseText != "Image URL received" {
		t.Errorf("expected response text 'Image URL received', got %q", responseText)
	}
}

func TestResponsesToolCallResult_MixedContent_SerializesCorrectly(t *testing.T) {
	const input = `
            {
                "model":"gpt-4o-mini",
                "input":[
                    {
                        "type":"message",
                        "role":"user",
                        "content":[{"type":"input_text","text":"test"}]
                    },
                    {
                        "type":"function_call_output",
                        "call_id":"call_789",
                        "output":[
                            {"type":"input_text","text":"Here is the result"},
                            {"type":"input_image","image_url":"https://example.com/chart.png"}
                        ]
                    }
                ]
            }
            `

	const output = `
            {
              "id":"resp_003",
              "object":"response",
              "created_at":1741892091,
              "status":"completed",
              "model":"gpt-4o-mini",
              "output":[
                {
                  "type":"message",
                  "id":"msg_003",
                  "status":"completed",
                  "role":"assistant",
                  "content":[{"type":"output_text","text":"Mixed content received","annotations":[]}]
                }
              ]
            }
            `

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")

	messages := []*message.Message{
		{Role: message.RoleUser, Contents: []message.Content{&message.TextContent{Text: "test"}}},
		{Role: message.RoleTool, Contents: []message.Content{
			&message.FunctionResultContent{
				CallID: "call_789",
				Result: []message.Content{
					&message.TextContent{Text: "Here is the result"},
					&message.URIContent{
						URI:       "https://example.com/chart.png",
						MediaType: "image/png",
					},
				},
			},
		}},
	}

	resp, err := a.Run(t.Context(), messages).Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}

	if len(resp.Messages) != 1 {
		t.Fatalf("expected 1 message, got %d", len(resp.Messages))
	}

	var responseText string
	for _, content := range resp.Messages[0].Contents {
		if tc, ok := content.(*message.TextContent); ok {
			responseText = tc.Text
		}
	}
	if responseText != "Mixed content received" {
		t.Errorf("expected response text 'Mixed content received', got %q", responseText)
	}
}

func TestResponsesToolCallResult_HostedFileContent_SerializesCorrectly(t *testing.T) {
	const input = `{
		"model":"gpt-4o-mini",
		"input":[
			{
				"type":"message",
				"role":"user",
				"content":[{"type":"input_text","text":"test"}]
			},
			{
				"type":"function_call_output",
				"call_id":"call_file",
				"output":[
					{"type":"input_image","file_id":"file-abc123"}
				]
			}
		]
	}`

	const output = `{
		"id":"resp_005",
		"object":"response",
		"created_at":1741892091,
		"status":"completed",
		"model":"gpt-4o-mini",
		"output":[
			{
				"type":"message",
				"id":"msg_005",
				"status":"completed",
				"role":"assistant",
				"content":[{"type":"output_text","text":"File processed","annotations":[]}]
			}
		]
	}`

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")

	messages := []*message.Message{
		{
			Role: message.RoleUser,
			Contents: []message.Content{
				&message.TextContent{Text: "test"},
			},
		},
		{
			Role: message.RoleTool,
			Contents: []message.Content{
				&message.FunctionResultContent{
					CallID: "call_file",
					Result: &message.HostedFileContent{
						FileID:    "file-abc123",
						Name:      "result.png",
						MediaType: "image/png",
					},
				},
			},
		},
	}

	resp, err := a.Run(t.Context(), messages).Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}

	if len(resp.Messages) != 1 {
		t.Fatalf("expected 1 message, got %d", len(resp.Messages))
	}

	var responseText string
	for _, content := range resp.Messages[0].Contents {
		if tc, ok := content.(*message.TextContent); ok {
			responseText = tc.Text
		}
	}
	if responseText != "File processed" {
		t.Errorf("expected response text 'File processed', got %q", responseText)
	}
}

func TestResponsesToolCallResult_DataContentPDF_SerializesAsInputFile(t *testing.T) {
	const input = `{
		"model":"gpt-4o-mini",
		"input":[
			{
				"type":"message",
				"role":"user",
				"content":[{"type":"input_text","text":"test"}]
			},
			{
				"type":"function_call_output",
				"call_id":"call_pdf",
				"output":[
					{"type":"input_file","file_data":"data:application/pdf;base64,cGRmZGF0YQ==","filename":"report.pdf"}
				]
			}
		]
	}`

	const output = `{
		"id":"resp_007",
		"object":"response",
		"created_at":1741892091,
		"status":"completed",
		"model":"gpt-4o-mini",
		"output":[
			{
				"type":"message",
				"id":"msg_007",
				"status":"completed",
				"role":"assistant",
				"content":[{"type":"output_text","text":"PDF processed","annotations":[]}]
			}
		]
	}`

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")

	messages := []*message.Message{
		{
			Role: message.RoleUser,
			Contents: []message.Content{
				&message.TextContent{Text: "test"},
			},
		},
		{
			Role: message.RoleTool,
			Contents: []message.Content{
				&message.FunctionResultContent{
					CallID: "call_pdf",
					Result: &message.DataContent{
						Data:      "cGRmZGF0YQ==",
						MediaType: "application/pdf",
						Name:      "report.pdf",
					},
				},
			},
		},
	}

	resp, err := a.Run(t.Context(), messages).Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}

	if len(resp.Messages) != 1 {
		t.Fatalf("expected 1 message, got %d", len(resp.Messages))
	}

	var responseText string
	for _, content := range resp.Messages[0].Contents {
		if tc, ok := content.(*message.TextContent); ok {
			responseText = tc.Text
		}
	}
	if responseText != "PDF processed" {
		t.Errorf("expected response text 'PDF processed', got %q", responseText)
	}
}

func TestResponsesUnnamedDataContent_GeneratesRequiredFilenames(t *testing.T) {
	var captured map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
			t.Fatal(err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp","object":"response","created_at":1,"status":"completed","model":"gpt-4o-mini","output":[]}`)
	}))
	defer server.Close()

	messages := []*message.Message{
		{Role: message.RoleUser, Contents: message.Contents{&message.DataContent{Data: "cGRm", MediaType: "application/pdf"}}},
		{Role: message.RoleTool, Contents: message.Contents{&message.FunctionResultContent{
			CallID: "call_file",
			Result: &message.DataContent{Data: "ZmlsZQ==", MediaType: "application/octet-stream"},
		}}},
	}
	if _, err := newTestResponsesClient(server, "gpt-4o-mini").Run(t.Context(), messages).Collect(); err != nil {
		t.Fatal(err)
	}

	input, ok := captured["input"].([]any)
	if !ok || len(input) != 2 {
		t.Fatalf("input = %#v", captured["input"])
	}
	userMessage, _ := input[0].(map[string]any)
	userContents, _ := userMessage["content"].([]any)
	userFile, _ := userContents[0].(map[string]any)
	if filename, _ := userFile["filename"].(string); filename == "" {
		t.Fatalf("user file = %#v", userFile)
	}
	toolOutput, _ := input[1].(map[string]any)
	toolContents, _ := toolOutput["output"].([]any)
	toolFile, _ := toolContents[0].(map[string]any)
	if filename, _ := toolFile["filename"].(string); filename == "" {
		t.Fatalf("tool file = %#v", toolFile)
	}
}

func TestResponsesToolCallResult_UriContentNonImage_SerializesAsInputFile(t *testing.T) {
	const input = `{
		"model":"gpt-4o-mini",
		"input":[
			{
				"type":"message",
				"role":"user",
				"content":[{"type":"input_text","text":"test"}]
			},
			{
				"type":"function_call_output",
				"call_id":"call_file_uri",
				"output":[
					{"type":"input_file","file_url":"https://example.com/document.pdf"}
				]
			}
		]
	}`

	const output = `{
		"id":"resp_009",
		"object":"response",
		"created_at":1741892091,
		"status":"completed",
		"model":"gpt-4o-mini",
		"output":[
			{
				"type":"message",
				"id":"msg_009",
				"status":"completed",
				"role":"assistant",
				"content":[{"type":"output_text","text":"File URI processed","annotations":[]}]
			}
		]
	}`

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")

	messages := []*message.Message{
		{
			Role: message.RoleUser,
			Contents: []message.Content{
				&message.TextContent{Text: "test"},
			},
		},
		{
			Role: message.RoleTool,
			Contents: []message.Content{
				&message.FunctionResultContent{
					CallID: "call_file_uri",
					Result: &message.URIContent{
						URI:       "https://example.com/document.pdf",
						MediaType: "application/pdf",
					},
				},
			},
		},
	}

	resp, err := a.Run(t.Context(), messages).Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}

	if len(resp.Messages) != 1 {
		t.Fatalf("expected 1 message, got %d", len(resp.Messages))
	}

	var responseText string
	for _, content := range resp.Messages[0].Contents {
		if tc, ok := content.(*message.TextContent); ok {
			responseText = tc.Text
		}
	}
	if responseText != "File URI processed" {
		t.Errorf("expected response text 'File URI processed', got %q", responseText)
	}
}

func TestResponsesToolCallResult_HostedFileContentNonImage_SerializesAsInputFile(t *testing.T) {
	const input = `{
		"model":"gpt-4o-mini",
		"input":[
			{
				"type":"message",
				"role":"user",
				"content":[{"type":"input_text","text":"test"}]
			},
			{
				"type":"function_call_output",
				"call_id":"call_hosted_file",
				"output":[
					{"type":"input_file","file_id":"file-xyz789","filename":"document.txt"}
				]
			}
		]
	}`

	const output = `{
		"id":"resp_010",
		"object":"response",
		"created_at":1741892091,
		"status":"completed",
		"model":"gpt-4o-mini",
		"output":[
			{
				"type":"message",
				"id":"msg_010",
				"status":"completed",
				"role":"assistant",
				"content":[{"type":"output_text","text":"Hosted file processed","annotations":[]}]
			}
		]
	}`

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")

	messages := []*message.Message{
		{
			Role: message.RoleUser,
			Contents: []message.Content{
				&message.TextContent{Text: "test"},
			},
		},
		{
			Role: message.RoleTool,
			Contents: []message.Content{
				&message.FunctionResultContent{
					CallID: "call_hosted_file",
					Result: &message.HostedFileContent{
						FileID:    "file-xyz789",
						Name:      "document.txt",
						MediaType: "text/plain",
					},
				},
			},
		},
	}

	resp, err := a.Run(t.Context(), messages).Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}

	if len(resp.Messages) != 1 {
		t.Fatalf("expected 1 message, got %d", len(resp.Messages))
	}

	var responseText string
	for _, content := range resp.Messages[0].Contents {
		if tc, ok := content.(*message.TextContent); ok {
			responseText = tc.Text
		}
	}
	if responseText != "Hosted file processed" {
		t.Errorf("expected response text 'Hosted file processed', got %q", responseText)
	}
}

func TestResponsesToolCallResult_ObjectSerialization_SerializesCorrectly(t *testing.T) {
	const input = `
            {
                "model":"gpt-4o-mini",
                "input":[
                    {
                        "type":"message",
                        "role":"user",
                        "content":[{"type":"input_text","text":"test"}]
                    },
                    {
                        "type":"function_call_output",
                        "call_id":"call_obj",
                        "output":"{\"name\":\"John\",\"age\":30}"
                    }
                ]
            }
            `

	const output = `
            {
              "id":"resp_obj",
              "object":"response",
              "created_at":1741892091,
              "status":"completed",
              "model":"gpt-4o-mini",
              "output":[
                {
                  "type":"message",
                  "id":"msg_obj",
                  "status":"completed",
                  "role":"assistant",
                  "content":[{"type":"output_text","text":"Object processed","annotations":[]}]
                }
              ]
            }
            `

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")

	messages := []*message.Message{
		{Role: message.RoleUser, Contents: []message.Content{&message.TextContent{Text: "test"}}},
		{Role: message.RoleTool, Contents: []message.Content{
			&message.FunctionResultContent{
				CallID: "call_obj",
				Result: json.RawMessage(`{"name":"John","age":30}`),
			},
		}},
	}

	resp, err := a.Run(t.Context(), messages).Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}

	if len(resp.Messages) != 1 {
		t.Fatalf("expected 1 message, got %d", len(resp.Messages))
	}

	var responseText string
	for _, content := range resp.Messages[0].Contents {
		if tc, ok := content.(*message.TextContent); ok {
			responseText = tc.Text
		}
	}
	if responseText != "Object processed" {
		t.Errorf("expected response text 'Object processed', got %q", responseText)
	}
}

func TestResponsesToolCallResult_StringFallback_SerializesCorrectly(t *testing.T) {
	const input = `
            {
                "model":"gpt-4o-mini",
                "input":[
                    {
                        "type":"message",
                        "role":"user",
                        "content":[{"type":"input_text","text":"test"}]
                    },
                    {
                        "type":"function_call_output",
                        "call_id":"call_string",
                        "output":"Simple string result"
                    }
                ]
            }
            `

	const output = `
            {
              "id":"resp_008",
              "object":"response",
              "created_at":1741892091,
              "status":"completed",
              "model":"gpt-4o-mini",
              "output":[
                {
                  "type":"message",
                  "id":"msg_008",
                  "status":"completed",
                  "role":"assistant",
                  "content":[{"type":"output_text","text":"String processed","annotations":[]}]
                }
              ]
            }
            `

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")

	messages := []*message.Message{
		{Role: message.RoleUser, Contents: []message.Content{&message.TextContent{Text: "test"}}},
		{Role: message.RoleTool, Contents: []message.Content{
			&message.FunctionResultContent{
				CallID: "call_string",
				Result: "Simple string result",
			},
		}},
	}

	resp, err := a.Run(t.Context(), messages).Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}

	if len(resp.Messages) != 1 {
		t.Fatalf("expected 1 message, got %d", len(resp.Messages))
	}

	var responseText string
	for _, content := range resp.Messages[0].Contents {
		if tc, ok := content.(*message.TextContent); ok {
			responseText = tc.Text
		}
	}
	if responseText != "String processed" {
		t.Errorf("expected response text 'String processed', got %q", responseText)
	}
}

func TestResponsesToolCallResult_TextContentObject_SerializesCorrectly(t *testing.T) {
	const input = `
            {
                "model":"gpt-4o-mini",
                "input":[
                    {
                        "type":"message",
                        "role":"user",
                        "content":[{"type":"input_text","text":"test"}]
                    },
                    {
                        "type":"function_call_output",
                        "call_id":"call_content",
                        "output":[{"type":"input_text","text":"Content object result"}]
                    }
                ]
            }
            `

	const output = `
            {
              "id":"resp_content",
              "object":"response",
              "created_at":1741892091,
              "status":"completed",
              "model":"gpt-4o-mini",
              "output":[
                {
                  "type":"message",
                  "id":"msg_content",
                  "status":"completed",
                  "role":"assistant",
                  "content":[{"type":"output_text","text":"Content processed","annotations":[]}]
                }
              ]
            }
            `

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")

	messages := []*message.Message{
		{Role: message.RoleUser, Contents: []message.Content{&message.TextContent{Text: "test"}}},
		{Role: message.RoleTool, Contents: []message.Content{
			&message.FunctionResultContent{
				CallID: "call_content",
				Result: &message.TextContent{Text: "Content object result"},
			},
		}},
	}

	resp, err := a.Run(t.Context(), messages).Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}

	if len(resp.Messages) != 1 {
		t.Fatalf("expected 1 message, got %d", len(resp.Messages))
	}

	var responseText string
	for _, content := range resp.Messages[0].Contents {
		if tc, ok := content.(*message.TextContent); ok {
			responseText = tc.Text
		}
	}
	if responseText != "Content processed" {
		t.Errorf("expected response text 'Content processed', got %q", responseText)
	}
}

func TestResponsesToolCallResult_MultipleContentObjects_SerializesCorrectly(t *testing.T) {
	const input = `
            {
                "model":"gpt-4o-mini",
                "input":[
                    {
                        "type":"message",
                        "role":"user",
                        "content":[{"type":"input_text","text":"test"}]
                    },
                    {
                        "type":"function_call_output",
                        "call_id":"call_multi",
                        "output":[
                            {"type":"input_text","text":"First part"},
                            {"type":"input_text","text":"Second part"}
                        ]
                    }
                ]
            }
            `

	const output = `
            {
              "id":"resp_multi_content",
              "object":"response",
              "created_at":1741892091,
              "status":"completed",
              "model":"gpt-4o-mini",
              "output":[
                {
                  "type":"message",
                  "id":"msg_multi_content",
                  "status":"completed",
                  "role":"assistant",
                  "content":[{"type":"output_text","text":"Multiple contents processed","annotations":[]}]
                }
              ]
            }
            `

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")

	messages := []*message.Message{
		{Role: message.RoleUser, Contents: []message.Content{&message.TextContent{Text: "test"}}},
		{Role: message.RoleTool, Contents: []message.Content{
			&message.FunctionResultContent{
				CallID: "call_multi",
				Result: message.Contents{
					&message.TextContent{Text: "First part"},
					&message.TextContent{Text: "Second part"},
				},
			},
		}},
	}

	resp, err := a.Run(t.Context(), messages).Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}

	if len(resp.Messages) != 1 {
		t.Fatalf("expected 1 message, got %d", len(resp.Messages))
	}

	responseText := resp.String()
	if responseText != "Multiple contents processed" {
		t.Errorf("expected response text 'Multiple contents processed', got %q", responseText)
	}
}

// A resume fixture first obtains its token from the same Responses agent. The
// stream stops at the supplied sequence number rather than completing the run.
func startResponseContinuation(t *testing.T, a *agent.Agent, session *agent.Session, stream bool, opts ...agent.Option) string {
	t.Helper()
	opts = append(opts, agent.WithSession(session), agent.Stream(stream), agent.AllowBackgroundResponses(true))
	for update, err := range a.RunText(t.Context(), "start", opts...) {
		if err != nil {
			t.Fatal(err)
		}
		if update.ContinuationToken != "" {
			return update.ContinuationToken
		}
	}
	t.Fatal("expected a continuation")
	return ""
}

func writePendingResponse(w http.ResponseWriter, id string, seq int) {
	if seq == 0 {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"id":%q,"object":"response","status":"queued","background":true,"output":[]}`, id)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = fmt.Fprintf(w, "event: response.in_progress\ndata: {\"type\":\"response.in_progress\",\"sequence_number\":%d,\"response\":{\"id\":%q,\"object\":\"response\",\"status\":\"in_progress\",\"background\":true}}\n\n", seq, id)
}

func TestResponsesConversationId_AsResponseId_NonStreaming(t *testing.T) {
	const input = `
            {
                "temperature":0.5,
                "model":"gpt-4o-mini",
                "previous_response_id":"resp_12345",
                "input":[{
                    "type":"message",
                    "role":"user",
                    "content":[{"type":"input_text","text":"hello"}]
                }],
                "max_output_tokens":20
            }
            `

	const output = `
            {
              "id": "resp_67890",
              "object": "response",
              "created_at": 1741891428,
              "status": "completed",
              "model": "gpt-4o-mini-2024-07-18",
              "output": [
                {
                  "type": "message",
                  "id": "msg_67d32764fcdc8191bcf2e444d4088804058a5e08c46a181d",
                  "status": "completed",
                  "role": "assistant",
                  "content": [
                    {
                      "type": "output_text",
                      "text": "Hello! How can I assist you today?",
                      "annotations": []
                    }
                  ]
                }
              ]
            }
            `

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")
	session, err := a.CreateSession(t.Context(), agent.WithServiceID("resp_12345"))
	if err != nil {
		t.Fatal(err)
	}

	_, err = a.RunText(
		t.Context(), "hello",
		openaiprovider.ResponsesNewParams(responses.ResponseNewParams{
			MaxOutputTokens: openai.Int(20),
			Temperature:     openai.Float(0.5),
		}),
		agent.WithSession(session),
	).Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}

	// After the call, session conversation id should be updated to the new response ID
	if got := session.ServiceID(); got != "resp_67890" {
		t.Errorf("expected ConversationId resp_67890, got %s", got)
	}
}

func TestResponsesRawConversationObjectReturnsConversationID(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Conversation struct {
				ID string `json:"id"`
			} `json:"conversation"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		if request.Conversation.ID != "conv_raw" {
			t.Errorf("request conversation ID = %q, want conv_raw", request.Conversation.ID)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp_new","object":"response","status":"completed","output":[]}`)
	}))
	defer server.Close()
	a := openaiprovider.NewResponsesAgent(openai.NewClient(option.WithBaseURL(server.URL)), openaiprovider.AgentConfig{Model: "test-model"})
	session, err := a.CreateSession(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	response, err := a.RunText(t.Context(), "hello", agent.WithSession(session),
		openaiprovider.ResponsesNewParams(responses.ResponseNewParams{Conversation: responses.ResponseNewParamsConversationUnion{
			OfConversationObject: &responses.ResponseConversationParam{ID: "conv_raw"},
		}})).Collect()
	if err != nil {
		t.Fatal(err)
	}
	if response.ConversationID == nil || *response.ConversationID != "conv_raw" || session.ServiceID() != "conv_raw" {
		t.Fatalf("response conversation ID = %v, session ID = %q; want conv_raw", response.ConversationID, session.ServiceID())
	}
}

func TestResponsesToolCallsUseReturnedConversationID(t *testing.T) {
	for _, tc := range []struct {
		name          string
		initialID     string
		disableStore  bool
		requestStore  *bool
		responseStore *bool
		wantStored    bool
		wantError     bool
	}{
		{name: "stored by default", wantStored: true},
		{name: "stored conversation", initialID: "conv_old", wantStored: true},
		{name: "provider declines storage", responseStore: new(false)},
		{name: "per-run stateless", requestStore: new(false)},
		{name: "configured stateless", disableStore: true},
		{name: "stored override", initialID: "resp_old", disableStore: true, requestStore: new(true), wantStored: true},
		{name: "stale response ID and per-run stateless", initialID: "resp_old", requestStore: new(false), wantError: true},
		{name: "stale response ID and provider declines storage", initialID: "resp_old", responseStore: new(false), wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			requests := make(chan []byte, 2)
			storeField := ""
			if tc.responseStore != nil {
				if *tc.responseStore {
					storeField = `,"store":true`
				} else {
					storeField = `,"store":false`
				}
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					return
				}
				requests <- body
				w.Header().Set("Content-Type", "application/json")
				if calls.Add(1) == 1 {
					_, _ = io.WriteString(w, `{"id":"resp_call","object":"response","status":"completed","output":[{"type":"function_call","id":"fc_1","call_id":"call_1","name":"lookup","arguments":"{}"}]`+storeField+`}`)
				} else {
					_, _ = io.WriteString(w, `{"id":"resp_done","object":"response","status":"completed","output":[{"type":"message","id":"msg_1","role":"assistant","content":[{"type":"output_text","text":"done"}]}]`+storeField+`}`)
				}
			}))
			defer server.Close()
			a := openaiprovider.NewResponsesAgent(openai.NewClient(option.WithBaseURL(server.URL)), openaiprovider.AgentConfig{
				Model: "test-model", DisableStoreOutput: tc.disableStore,
				Config: agent.Config{Tools: []tool.Tool{functool.MustNew(functool.Config{Name: "lookup"},
					func(context.Context, struct{}) (string, error) { return "found", nil })}},
			})
			session, err := a.CreateSession(t.Context(), agent.WithServiceID(tc.initialID))
			if err != nil {
				t.Fatal(err)
			}
			opts := []agent.Option{agent.WithSession(session)}
			if tc.requestStore != nil {
				opts = append(opts, openaiprovider.ResponsesNewParams(responses.ResponseNewParams{Store: openai.Bool(*tc.requestStore)}))
			}
			response, err := a.RunText(t.Context(), "lookup order", opts...).Collect()
			if tc.wantError {
				if err == nil || !strings.Contains(err.Error(), "did not return a valid conversation ID") {
					t.Fatalf("error = %v, want missing conversation ID error", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if got := calls.Load(); got != 2 {
				t.Fatalf("provider requests = %d, want 2", got)
			}
			<-requests
			var followup struct {
				Input              json.RawMessage `json:"input"`
				PreviousResponseID *string         `json:"previous_response_id"`
				Conversation       string          `json:"conversation"`
			}
			if err := json.Unmarshal(<-requests, &followup); err != nil {
				t.Fatal(err)
			}
			wantInput := `[ {"type":"message","role":"user","content":[{"type":"input_text","text":"lookup order"}]}, {"type":"function_call","call_id":"call_1","name":"lookup","arguments":"{}"}, {"type":"function_call_output","call_id":"call_1","output":"found"} ]`
			wantPrevious, wantConversation, wantSession := "", "", tc.initialID
			if tc.wantStored {
				wantInput = `[{"type":"function_call_output","call_id":"call_1","output":"found"}]`
				wantPrevious, wantSession = "resp_call", "resp_done"
				if tc.initialID == "conv_old" {
					wantPrevious, wantConversation, wantSession = "", "conv_old", "conv_old"
				}
			}
			responsesBodyEqual(t, string(followup.Input), wantInput)
			if got := followup.PreviousResponseID; got != nil && *got != wantPrevious || got == nil && wantPrevious != "" {
				t.Errorf("follow-up previous_response_id = %v, want %q", got, wantPrevious)
			}
			if followup.Conversation != wantConversation {
				t.Errorf("follow-up conversation = %q, want %q", followup.Conversation, wantConversation)
			}
			if got := session.ServiceID(); got != wantSession {
				t.Errorf("session ID = %q, want %q", got, wantSession)
			}
			if !tc.wantError {
				if response.String() != "done" {
					t.Errorf("response = %q, want done", response.String())
				}
				if tc.wantStored && (response.ConversationID == nil || *response.ConversationID != wantSession) {
					t.Errorf("response conversation ID = %v, want %q", response.ConversationID, wantSession)
				}
				if !tc.wantStored && response.ConversationID != nil {
					t.Errorf("stateless response carried conversation ID %q", *response.ConversationID)
				}
			}
		})
	}
}

func TestResponsesStreamingToolCallsReportStorageState(t *testing.T) {
	for _, tc := range []struct {
		name       string
		finalStore string
		wantID     string
		wantInput  string
	}{
		{name: "stored", finalStore: "true", wantID: "resp_done", wantInput: `[{"type":"function_call_output","call_id":"call_1","output":"found"}]`},
		{name: "provider disables storage", finalStore: "false", wantInput: `[{"type":"message","role":"user","content":[{"type":"input_text","text":"lookup order"}]},{"type":"function_call","call_id":"call_1","name":"lookup","arguments":"{}"},{"type":"function_call_output","call_id":"call_1","output":"found"}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			requests := make(chan []byte, 2)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					return
				}
				requests <- body
				w.Header().Set("Content-Type", "text/event-stream")
				if calls.Add(1) == 1 {
					_, _ = io.WriteString(w, `event: response.created
data: {"type":"response.created","response":{"id":"resp_call","object":"response","status":"in_progress","store":`+tc.finalStore+`,"output":[]}}

event: response.output_item.added
data: {"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"lookup","arguments":"{}"}}

event: response.output_item.done
data: {"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"lookup","arguments":"{}"}}

event: response.completed
data: {"type":"response.completed","response":{"id":"resp_call","object":"response","status":"completed","store":`+tc.finalStore+`,"output":[]}}

`)
				} else {
					_, _ = io.WriteString(w, `event: response.created
data: {"type":"response.created","response":{"id":"resp_done","object":"response","status":"in_progress","store":`+tc.finalStore+`,"output":[]}}

event: response.output_item.added
data: {"type":"response.output_item.added","output_index":0,"item":{"type":"message","id":"msg_1","role":"assistant","status":"in_progress","content":[]}}

event: response.output_text.delta
data: {"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"done"}

event: response.completed
data: {"type":"response.completed","response":{"id":"resp_done","object":"response","status":"completed","store":`+tc.finalStore+`,"output":[]}}

`)
				}
			}))
			defer server.Close()
			a := openaiprovider.NewResponsesAgent(openai.NewClient(option.WithBaseURL(server.URL)), openaiprovider.AgentConfig{
				Model: "test-model", Config: agent.Config{Tools: []tool.Tool{functool.MustNew(functool.Config{Name: "lookup"},
					func(context.Context, struct{}) (string, error) { return "found", nil })}},
			})
			session, err := a.CreateSession(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			var response agent.Response
			for update, err := range a.RunText(t.Context(), "lookup order", agent.WithSession(session), agent.Stream(true)) {
				if err != nil {
					t.Fatal(err)
				}
				if tc.wantID != "" && update.ConversationID == nil {
					t.Error("stored response omitted its conversation ID on a streaming update")
				}
				if tc.wantID == "" && update.ConversationID != nil {
					t.Errorf("stateless response carried conversation ID %q", *update.ConversationID)
				}
				response.Update(update)
			}
			if calls.Load() != 2 || response.String() != "done" {
				t.Fatalf("provider calls = %d, response = %q", calls.Load(), response.String())
			}
			<-requests
			var followup struct {
				Input              json.RawMessage `json:"input"`
				PreviousResponseID *string         `json:"previous_response_id"`
			}
			if err := json.Unmarshal(<-requests, &followup); err != nil {
				t.Fatal(err)
			}
			responsesBodyEqual(t, string(followup.Input), tc.wantInput)
			if tc.wantID == "" {
				if followup.PreviousResponseID != nil || response.ConversationID != nil || session.ServiceID() != "" {
					t.Fatalf("stateless follow-up reused prior response: previous=%v, conversation=%v, session=%q", followup.PreviousResponseID, response.ConversationID, session.ServiceID())
				}
			} else {
				if followup.PreviousResponseID == nil || *followup.PreviousResponseID != "resp_call" || response.ConversationID == nil || *response.ConversationID != tc.wantID || session.ServiceID() != tc.wantID {
					t.Fatalf("stored follow-up lost response ID: previous=%v, conversation=%v, session=%q", followup.PreviousResponseID, response.ConversationID, session.ServiceID())
				}
			}
		})
	}
}

func TestDisableStoreOutputDoesNotUseOrUpdateResponseID(t *testing.T) {
	const input = `
						{
								"store":false,
								"include":["reasoning.encrypted_content"],
								"model":"gpt-4o-mini",
								"input":[{
										"type":"message",
										"role":"user",
										"content":[{"type":"input_text","text":"hello"}]
								}]
						}
						`

	const output = `
						{
							"id": "resp_67890",
							"object": "response",
							"created_at": 1741891428,
							"status": "completed",
							"model": "gpt-4o-mini-2024-07-18",
							"output": [
								{
									"type": "message",
									"id": "msg_67d32764fcdc8191bcf2e444d4088804058a5e08c46a181d",
									"status": "completed",
									"role": "assistant",
									"content": [
										{
											"type": "output_text",
											"text": "Hello!",
											"annotations": []
										}
									]
								}
							]
						}
						`

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := openaiprovider.NewResponsesAgent(
		openai.NewClient(option.WithBaseURL(server.URL)),
		openaiprovider.AgentConfig{
			Model:              "gpt-4o-mini",
			DisableStoreOutput: true,
		},
	)
	session, err := a.CreateSession(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	result, err := a.RunText(
		t.Context(), "hello",
		agent.WithSession(session),
	).Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}
	if result == nil {
		t.Fatal("response is nil")
	}
	if result.ID != "resp_67890" {
		t.Errorf("response ID = %q, want resp_67890", result.ID)
	}
	if got := result.String(); got != "Hello!" {
		t.Errorf("response text = %q, want Hello!", got)
	}

	if got := session.ServiceID(); got != "" {
		t.Errorf("session ServiceID = %q, want empty", got)
	}
}

func TestResponsesNewParamsStoreOverridesDisableStoreOutput(t *testing.T) {
	const input = `
		{
			"store":true,
			"model":"gpt-4o-mini",
			"input":[{
				"type":"message",
				"role":"user",
				"content":[{"type":"input_text","text":"hello"}]
			}]
		}
		`

	const output = `
		{
			"id": "resp_67890",
			"object": "response",
			"created_at": 1741891428,
			"status": "completed",
			"model": "gpt-4o-mini-2024-07-18",
			"output": [
				{
					"type": "message",
					"id": "msg_67d32764fcdc8191bcf2e444d4088804058a5e08c46a181d",
					"status": "completed",
					"role": "assistant",
					"content": [
						{
							"type": "output_text",
							"text": "Hello!",
							"annotations": []
						}
					]
				}
			]
		}
		`

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := openaiprovider.NewResponsesAgent(
		openai.NewClient(option.WithBaseURL(server.URL)),
		openaiprovider.AgentConfig{
			Model:              "gpt-4o-mini",
			DisableStoreOutput: true,
		},
	)
	session, err := a.CreateSession(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	_, err = a.RunText(
		t.Context(), "hello",
		agent.WithSession(session),
		openaiprovider.ResponsesNewParams(responses.ResponseNewParams{Store: openai.Bool(true)}),
	).Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}

	if got := session.ServiceID(); got != "resp_67890" {
		t.Errorf("session ServiceID = %q, want resp_67890", got)
	}
}

func TestResponsesNewParamsStoreFalseDoesNotUpdateResponseID(t *testing.T) {
	const input = `
		{
			"store":false,
			"include":["reasoning.encrypted_content"],
			"model":"gpt-4o-mini",
			"input":[{
				"type":"message",
				"role":"user",
				"content":[{"type":"input_text","text":"hello"}]
			}]
		}
		`

	const output = `
		{
			"id": "resp_67890",
			"object": "response",
			"created_at": 1741891428,
			"status": "completed",
			"model": "gpt-4o-mini-2024-07-18",
			"output": [
				{
					"type": "message",
					"id": "msg_67d32764fcdc8191bcf2e444d4088804058a5e08c46a181d",
					"status": "completed",
					"role": "assistant",
					"content": [
						{
							"type": "output_text",
							"text": "Hello!",
							"annotations": []
						}
					]
				}
			]
		}
		`

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := openaiprovider.NewResponsesAgent(
		openai.NewClient(option.WithBaseURL(server.URL)),
		openaiprovider.AgentConfig{
			Model: "gpt-4o-mini",
		},
	)
	session, err := a.CreateSession(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	result, err := a.RunText(
		t.Context(), "hello",
		agent.WithSession(session),
		openaiprovider.ResponsesNewParams(responses.ResponseNewParams{Store: openai.Bool(false)}),
	).Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}
	if result == nil {
		t.Fatal("response is nil")
	}
	if result.ID != "resp_67890" {
		t.Errorf("response ID = %q, want resp_67890", result.ID)
	}
	if got := result.String(); got != "Hello!" {
		t.Errorf("response text = %q, want Hello!", got)
	}

	if got := session.ServiceID(); got != "" {
		t.Errorf("session ServiceID = %q, want empty", got)
	}
}

func TestResponsesNewParamsStoreFalseDoesNotDuplicateReasoningInclude(t *testing.T) {
	const input = `
		{
			"store":false,
			"include":["reasoning.encrypted_content"],
			"model":"gpt-4o-mini",
			"input":[{
				"type":"message",
				"role":"user",
				"content":[{"type":"input_text","text":"hello"}]
			}]
		}
		`

	const output = `
		{
			"id": "resp_67890",
			"object": "response",
			"created_at": 1741891428,
			"status": "completed",
			"model": "gpt-4o-mini-2024-07-18",
			"output": [{
				"type": "message",
				"id": "msg_67d32764fcdc8191bcf2e444d4088804058a5e08c46a181d",
				"status": "completed",
				"role": "assistant",
				"content": [{"type": "output_text", "text": "Hello!", "annotations": []}]
			}]
		}
		`

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := openaiprovider.NewResponsesAgent(
		openai.NewClient(option.WithBaseURL(server.URL)),
		openaiprovider.AgentConfig{
			Model: "gpt-4o-mini",
		},
	)

	result, err := a.RunText(
		t.Context(), "hello",
		openaiprovider.ResponsesNewParams(responses.ResponseNewParams{
			Store:   openai.Bool(false),
			Include: []responses.ResponseIncludable{responses.ResponseIncludableReasoningEncryptedContent},
		}),
	).Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}
	if result == nil {
		t.Fatal("response is nil")
	}
	if result.ID != "resp_67890" {
		t.Errorf("response ID = %q, want resp_67890", result.ID)
	}
	if got := result.String(); got != "Hello!" {
		t.Errorf("response text = %q, want Hello!", got)
	}
}

func TestResponsesIncludeReasoningEncryptedContentFalseSkipsAutomaticInclude(t *testing.T) {
	const input = `
		{
			"store":false,
			"model":"gpt-4o-mini",
			"input":[{
				"type":"message",
				"role":"user",
				"content":[{"type":"input_text","text":"hello"}]
			}]
		}
		`

	const output = `
		{
			"id": "resp_67890",
			"object": "response",
			"created_at": 1741891428,
			"status": "completed",
			"model": "gpt-4o-mini-2024-07-18",
			"output": [{
				"type": "message",
				"id": "msg_67d32764fcdc8191bcf2e444d4088804058a5e08c46a181d",
				"status": "completed",
				"role": "assistant",
				"content": [{"type": "output_text", "text": "Hello!", "annotations": []}]
			}]
		}
		`

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := openaiprovider.NewResponsesAgent(
		openai.NewClient(option.WithBaseURL(server.URL)),
		openaiprovider.AgentConfig{
			Model: "gpt-4o-mini",
		},
	)

	result, err := a.RunText(t.Context(), "hello",
		openaiprovider.ResponsesNewParams(responses.ResponseNewParams{Store: openai.Bool(false)}),
		openaiprovider.ResponsesIncludeReasoningEncryptedContent(false),
	).Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}
	if result.ID != "resp_67890" || result.String() != "Hello!" || len(result.Messages) != 1 || result.Messages[0].Role != message.RoleAssistant {
		t.Errorf("unexpected response: %+v", result)
	}
	if result.ConversationID != nil {
		t.Errorf("conversation ID = %v, want nil with storage disabled", result.ConversationID)
	}
}

func TestResponsesConversationId_AsConversationId_NonStreaming(t *testing.T) {
	const input = `
            {
                "temperature":0.5,
                "model":"gpt-4o-mini",
                "conversation":"conv_12345",
                "input":[{
                    "type":"message",
                    "role":"user",
                    "content":[{"type":"input_text","text":"hello"}]
                }],
                "max_output_tokens":20
            }
            `

	const output = `
            {
              "id": "resp_67890",
              "object": "response",
              "created_at": 1741891428,
              "status": "completed",
              "model": "gpt-4o-mini-2024-07-18",
              "output": [
                {
                  "type": "message",
                  "id": "msg_67d32764fcdc8191bcf2e444d4088804058a5e08c46a181d",
                  "status": "completed",
                  "role": "assistant",
                  "content": [
                    {
                      "type": "output_text",
                      "text": "Hello! How can I assist you today?",
                      "annotations": []
                    }
                  ]
                }
              ]
            }
            `

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")
	session, err := a.CreateSession(t.Context(), agent.WithServiceID("conv_12345"))
	if err != nil {
		t.Fatal(err)
	}

	_, err = a.RunText(
		t.Context(), "hello",
		openaiprovider.ResponsesNewParams(responses.ResponseNewParams{
			MaxOutputTokens: openai.Int(20),
			Temperature:     openai.Float(0.5),
		}),
		agent.WithSession(session),
	).Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}

	// When using a conversation ID, it should remain unchanged
	if got := session.ServiceID(); got != "conv_12345" {
		t.Errorf("expected ConversationId conv_12345, got %s", got)
	}
}

func TestResponsesConversationId_AsResponseId_Streaming(t *testing.T) {
	const input = `
            {
                "temperature":0.5,
                "model":"gpt-4o-mini",
                "previous_response_id":"resp_12345",
                "input":[{
                    "type":"message",
                    "role":"user",
                    "content":[{"type":"input_text","text":"hello"}]
                }],
                "stream":true,
                "max_output_tokens":20
            }
            `

	const output = `event: response.created
data: {"type":"response.created","response":{"id":"resp_67890","object":"response","created_at":1741892091,"status":"in_progress","max_output_tokens":20,"model":"gpt-4o-mini-2024-07-18","output":[],"store":true,"temperature":0.5}}

event: response.in_progress
data: {"type":"response.in_progress","response":{"id":"resp_67890","object":"response","created_at":1741892091,"status":"in_progress","max_output_tokens":20,"model":"gpt-4o-mini-2024-07-18","output":[],"store":true,"temperature":0.5}}

event: response.output_item.added
data: {"type":"response.output_item.added","output_index":0,"item":{"type":"message","id":"msg_67d329fc0c0081919696b8ab36713a41029dabe3ee19bb77","status":"in_progress","role":"assistant","content":[]}}

event: response.content_part.added
data: {"type":"response.content_part.added","item_id":"msg_67d329fc0c0081919696b8ab36713a41029dabe3ee19bb77","output_index":0,"content_index":0,"part":{"type":"output_text","text":"","annotations":[]}}

event: response.output_text.delta
data: {"type":"response.output_text.delta","item_id":"msg_67d329fc0c0081919696b8ab36713a41029dabe3ee19bb77","output_index":0,"content_index":0,"delta":"Hello!"}

event: response.output_text.done
data: {"type":"response.output_text.done","item_id":"msg_67d329fc0c0081919696b8ab36713a41029dabe3ee19bb77","output_index":0,"content_index":0,"text":"Hello!"}

event: response.content_part.done
data: {"type":"response.content_part.done","item_id":"msg_67d329fc0c0081919696b8ab36713a41029dabe3ee19bb77","output_index":0,"content_index":0,"part":{"type":"output_text","text":"Hello!","annotations":[]}}

event: response.output_item.done
data: {"type":"response.output_item.done","output_index":0,"item":{"type":"message","id":"msg_67d329fc0c0081919696b8ab36713a41029dabe3ee19bb77","status":"completed","role":"assistant","content":[{"type":"output_text","text":"Hello!","annotations":[]}]}}

event: response.completed
data: {"type":"response.completed","response":{"id":"resp_67890","object":"response","created_at":1741892091,"status":"completed","max_output_tokens":20,"model":"gpt-4o-mini-2024-07-18","output":[{"type":"message","id":"msg_67d329fc0c0081919696b8ab36713a41029dabe3ee19bb77","status":"completed","role":"assistant","content":[{"type":"output_text","text":"Hello!","annotations":[]}]}],"store":true,"temperature":0.5,"usage":{"input_tokens":26,"output_tokens":10,"total_tokens":36}}}

`

	server := newTestResponsesServerStreaming(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")
	session, err := a.CreateSession(t.Context(), agent.WithServiceID("resp_12345"))
	if err != nil {
		t.Fatal(err)
	}

	var updates []*agent.ResponseUpdate
	for update, err := range a.RunText(
		t.Context(), "hello", agent.Stream(true),
		openaiprovider.ResponsesNewParams(responses.ResponseNewParams{
			MaxOutputTokens: openai.Int(20),
			Temperature:     openai.Float(0.5),
		}),
		agent.WithSession(session),
	) {
		if err != nil {
			t.Fatalf("error = %v", err)
		}
		updates = append(updates, update)
	}

	for i, update := range updates {
		if update.ResponseID != "resp_67890" {
			t.Errorf("update %d: expected ResponseID resp_67890, got %s", i, update.ResponseID)
		}
	}

	if got := session.ServiceID(); got != "resp_67890" {
		t.Errorf("expected ConversationId resp_67890, got %s", got)
	}
}

func TestResponsesConversationId_AsConversationId_Streaming(t *testing.T) {
	const input = `
            {
                "temperature":0.5,
                "model":"gpt-4o-mini",
                "conversation":"conv_12345",
                "input":[{
                    "type":"message",
                    "role":"user",
                    "content":[{"type":"input_text","text":"hello"}]
                }],
                "stream":true,
                "max_output_tokens":20
            }
            `

	const output = `event: response.created
data: {"type":"response.created","response":{"id":"resp_67890","object":"response","created_at":1741892091,"status":"in_progress","max_output_tokens":20,"model":"gpt-4o-mini-2024-07-18","output":[],"store":true,"temperature":0.5}}

event: response.in_progress
data: {"type":"response.in_progress","response":{"id":"resp_67890","object":"response","created_at":1741892091,"status":"in_progress","max_output_tokens":20,"model":"gpt-4o-mini-2024-07-18","output":[],"store":true,"temperature":0.5}}

event: response.output_item.added
data: {"type":"response.output_item.added","output_index":0,"item":{"type":"message","id":"msg_67d329fc0c0081919696b8ab36713a41029dabe3ee19bb77","status":"in_progress","role":"assistant","content":[]}}

event: response.content_part.added
data: {"type":"response.content_part.added","item_id":"msg_67d329fc0c0081919696b8ab36713a41029dabe3ee19bb77","output_index":0,"content_index":0,"part":{"type":"output_text","text":"","annotations":[]}}

event: response.output_text.delta
data: {"type":"response.output_text.delta","item_id":"msg_67d329fc0c0081919696b8ab36713a41029dabe3ee19bb77","output_index":0,"content_index":0,"delta":"Hello!"}

event: response.output_text.done
data: {"type":"response.output_text.done","item_id":"msg_67d329fc0c0081919696b8ab36713a41029dabe3ee19bb77","output_index":0,"content_index":0,"text":"Hello!"}

event: response.content_part.done
data: {"type":"response.content_part.done","item_id":"msg_67d329fc0c0081919696b8ab36713a41029dabe3ee19bb77","output_index":0,"content_index":0,"part":{"type":"output_text","text":"Hello!","annotations":[]}}

event: response.output_item.done
data: {"type":"response.output_item.done","output_index":0,"item":{"type":"message","id":"msg_67d329fc0c0081919696b8ab36713a41029dabe3ee19bb77","status":"completed","role":"assistant","content":[{"type":"output_text","text":"Hello!","annotations":[]}]}}

event: response.completed
data: {"type":"response.completed","response":{"id":"resp_67890","object":"response","created_at":1741892091,"status":"completed","max_output_tokens":20,"model":"gpt-4o-mini-2024-07-18","output":[{"type":"message","id":"msg_67d329fc0c0081919696b8ab36713a41029dabe3ee19bb77","status":"completed","role":"assistant","content":[{"type":"output_text","text":"Hello!","annotations":[]}]}],"store":true,"temperature":0.5,"usage":{"input_tokens":26,"output_tokens":10,"total_tokens":36}}}

`

	server := newTestResponsesServerStreaming(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")
	session, err := a.CreateSession(t.Context(), agent.WithServiceID("conv_12345"))
	if err != nil {
		t.Fatal(err)
	}

	var updates []*agent.ResponseUpdate
	for update, err := range a.RunText(
		t.Context(), "hello", agent.Stream(true),
		openaiprovider.ResponsesNewParams(responses.ResponseNewParams{
			MaxOutputTokens: openai.Int(20),
			Temperature:     openai.Float(0.5),
		}),
		agent.WithSession(session),
	) {
		if err != nil {
			t.Fatalf("error = %v", err)
		}
		updates = append(updates, update)
	}

	for i, update := range updates {
		if update.ResponseID != "resp_67890" {
			t.Errorf("update %d: expected ResponseID resp_67890, got %s", i, update.ResponseID)
		}
	}

	if got := session.ServiceID(); got != "conv_12345" {
		t.Errorf("expected ConversationId conv_12345, got %s", got)
	}
}

func TestResponsesBackgroundResponses_FirstCall(t *testing.T) {
	const input = `
            {
                "temperature":0.5,
                "model":"gpt-4o-mini",
                "background":true,
                "input":[{
                    "type":"message",
                    "role":"user",
                    "content":[{"type":"input_text","text":"hello"}]
                }],
                "max_output_tokens":20
            }
            `

	const output = `
            {
              "id":"resp_68d3d2c9ef7c8195863e4e2b2ec226a205007262ecbbfed7",
              "object":"response",
              "created_at":1758712522,
              "status":"queued",
              "background":true,
              "model":"gpt-4o-mini-2024-07-18",
              "output":[]
            }
            `

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")
	session, err := a.CreateSession(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	resp, err := a.RunText(
		t.Context(), "hello",
		openaiprovider.ResponsesNewParams(responses.ResponseNewParams{
			MaxOutputTokens: openai.Int(20),
			Temperature:     openai.Float(0.5),
		}),
		agent.AllowBackgroundResponses(true),
		agent.WithSession(session),
	).Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}

	if len(resp.Messages) != 1 {
		t.Errorf("expected 1 message (for continuation token), got %d", len(resp.Messages))
	}

	var cursor map[string]string
	if err := json.Unmarshal([]byte(resp.ContinuationToken), &cursor); err != nil || len(cursor) != 1 || cursor["response_id"] != resp.ID {
		t.Fatalf("expected a polling cursor containing only the response ID, got %q", resp.ContinuationToken)
	}
	if got := session.ServiceID(); got != "resp_68d3d2c9ef7c8195863e4e2b2ec226a205007262ecbbfed7" {
		t.Errorf("expected session ServiceID resp_68d3d2c9ef7c8195863e4e2b2ec226a205007262ecbbfed7, got %s", got)
	}
}

func TestResponsesBackgroundResponses_PollingCall_Queued(t *testing.T) {
	testResponsesBackgroundPolling(t, "queued")
}

func TestResponsesBackgroundResponses_PollingCall_InProgress(t *testing.T) {
	testResponsesBackgroundPolling(t, "in_progress")
}

func TestResponsesBackgroundResponses_PollingCall_Completed(t *testing.T) {
	testResponsesBackgroundPolling(t, "completed")
}

func TestResponsesRejectsInvalidCursorBeforeRetrieval(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("invalid cursor reached the service")
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer server.Close()
	a := newTestResponsesClient(server, "test-model")
	for _, cursor := range []string{
		`not-json`,
		`{"sequence_number":0}`,
		`{"response_id":" ","sequence_number":0}`,
		`{"response_id":"resp_pending","sequence_number":"bad"}`,
		`{"response_id":"resp_pending","history_id":7}`,
	} {
		for _, stream := range []bool{false, true} {
			_, err := a.Run(t.Context(), nil, agent.Stream(stream), agent.WithContinuationToken(cursor)).Collect()
			if err == nil || !strings.Contains(err.Error(), "invalid Responses continuation token") {
				t.Fatalf("stream=%t: unexpected error: %v", stream, err)
			}
		}
	}
}

func TestResponsesRetrievalIgnoresCreateOptions(t *testing.T) {
	for _, tc := range []struct {
		name               string
		getFields          string
		sessionID          string
		createConversation string
		createLocal        bool
		disableStore       bool
		startPolling       bool
		wantID             string
	}{
		{name: "local", getFields: `,"store":false`},
		{name: "original store false without retrieval metadata", createLocal: true},
		{name: "configured local without streaming checkpoint", disableStore: true, startPolling: true},
		{name: "returned store overrides local", createLocal: true, getFields: `,"store":true`, wantID: "resp_pending"},
		{name: "returned conversation", getFields: `,"store":true,"conversation":{"id":"conv_returned"}`, sessionID: "conv_existing", disableStore: true, wantID: "conv_returned"},
		{name: "returned null conversation", createConversation: "conv_original", getFields: `,"conversation":null`, wantID: "resp_pending"},
		{name: "existing conversation", sessionID: "conv_existing", wantID: "conv_existing"},
		{name: "conversation on interrupted create", createConversation: "conv_create", wantID: "conv_create"},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				var gets atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodPost {
						if tc.startPolling {
							writePendingResponse(w, "resp_pending", 0)
							return
						}
						writePendingResponse(w, "resp_pending", -1)
						return
					}
					gets.Add(1)
					if r.Method != http.MethodGet || r.URL.Path != "/responses/resp_pending" {
						t.Errorf("unexpected retrieval: %s %s", r.Method, r.URL)
					}
					response := `{"id":"resp_pending","object":"response","status":"completed","output":[{"type":"message","id":"msg_done","role":"assistant","content":[{"type":"output_text","text":"done"}]}]` + tc.getFields + `}`
					if stream {
						if tc.startPolling {
							if r.URL.Query().Has("starting_after") {
								t.Error("streaming from a polling token sent a stream position")
							}
						} else if got := r.URL.Query().Get("starting_after"); got != "-1" {
							t.Errorf("starting_after = %q, want -1", got)
						}
						w.Header().Set("Content-Type", "text/event-stream")
						_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":2,\"item_id\":\"msg_done\",\"delta\":\"done\"}\n\n")
						_, _ = fmt.Fprintf(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":3,\"response\":%s}\n\n", response)
					} else {
						if r.URL.Query().Has("starting_after") {
							t.Error("polling sent a stream position")
						}
						w.Header().Set("Content-Type", "application/json")
						_, _ = io.WriteString(w, response)
					}
				}))
				defer server.Close()
				a := openaiprovider.NewResponsesAgent(openai.NewClient(option.WithBaseURL(server.URL)), openaiprovider.AgentConfig{
					Model: "test-model", DisableStoreOutput: tc.disableStore,
				})
				session := &agent.Session{}
				session.SetServiceID(tc.sessionID)
				var token string
				if tc.startPolling {
					pending, err := a.RunText(t.Context(), "start", agent.WithSession(session), agent.AllowBackgroundResponses(true)).Collect()
					if err != nil {
						t.Fatal(err)
					}
					token = pending.ContinuationToken
				} else {
					params := responses.ResponseNewParams{Store: openai.Bool(!tc.createLocal)}
					if tc.createConversation != "" {
						params.Conversation.OfString = openai.String(tc.createConversation)
					}
					token = startResponseContinuation(t, a, session, true, openaiprovider.ResponsesNewParams(params))
					session = new(agent.Session)
				}
				response, err := a.Run(t.Context(), nil, agent.WithSession(session), agent.WithContinuationToken(token), agent.Stream(stream),
					// Invalid for a POST, but irrelevant to a GET.
					agent.WithResponseFormat(format.ResponseFormat{Kind: "json", Schema: "not an object"}),
					openaiprovider.ResponsesNewParams(responses.ResponseNewParams{
						Conversation: responses.ResponseNewParamsConversationUnion{OfString: openai.String("conv_unrelated")},
						Store:        openai.Bool(tc.wantID == ""),
					})).Collect()
				if err != nil {
					t.Fatal(err)
				}
				if gets.Load() != 1 || response.ID != "resp_pending" || response.String() != "done" || session.ServiceID() != tc.wantID {
					t.Fatalf("GETs=%d, response=%q, text=%q, session=%q; want 1, resp_pending, done, %q", gets.Load(), response.ID, response.String(), session.ServiceID(), tc.wantID)
				}
				history, err := session.InMemoryHistory("")
				if err != nil {
					t.Fatal(err)
				}
				if tc.wantID == "" {
					if (response.ConversationID != nil && *response.ConversationID != "") || len(history) == 0 || history[len(history)-1].String() != "done" {
						t.Fatal("local resume did not retain the retrieved output")
					}
					if tc.startPolling {
						if history[0].String() != "start" {
							t.Fatal("completed initial poll did not retain its input")
						}
					} else if len(history) != 1 {
						t.Fatalf("interrupted stream replayed its input into local history: %v", history)
					}
				} else if response.ConversationID == nil || *response.ConversationID != tc.wantID || len(history) != 0 {
					t.Fatal("service-managed resume lost its history ID or wrote local history")
				}
			})
		}
	}
}

func TestResponsesContinuationCarriesHistoryAcrossSessions(t *testing.T) {
	const id = "resp_pending"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			writePendingResponse(w, id, 0)
			return
		}
		if r.Method != http.MethodGet || r.URL.Path != "/responses/"+id {
			t.Errorf("unexpected retrieval: %s %s", r.Method, r.URL)
		}
		if r.URL.Query().Get("stream") != "true" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"id":%q,"status":"queued"}`, id)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		switch after := r.URL.Query().Get("starting_after"); after {
		case "":
			_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"sequence_number\":2,\"item_id\":\"msg_1\",\"delta\":\"part\"}\n\n")
		case "2":
			_, _ = fmt.Fprintf(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":%q,\"status\":\"completed\"}}\n\n", id)
		default:
			t.Errorf("unexpected starting_after: %q", after)
		}
	}))
	defer server.Close()

	a := newTestResponsesClient(server, "test-model")
	for _, tc := range []struct{ name, owner string }{{"response", id}, {"conversation", "conv_original"}, {"local", ""}} {
		t.Run(tc.name, func(t *testing.T) {
			params := responses.ResponseNewParams{Store: openai.Bool(tc.owner != "")}
			if tc.owner != "" && tc.owner != id {
				params.Conversation.OfString = openai.String(tc.owner)
			}
			start := new(agent.Session)
			start.SetServiceID("resp_previous")
			token := startResponseContinuation(t, a, start, false, openaiprovider.ResponsesNewParams(params))
			if start.Count() != 0 {
				t.Error("issuing a token left pending state in the session")
			}
			var cursor map[string]any
			if err := json.Unmarshal([]byte(token), &cursor); err != nil {
				t.Fatal(err)
			}
			if hint, ok := cursor["history_id"]; ok != (tc.owner != id) || ok && hint != tc.owner {
				t.Errorf("unexpected history hint for %q: %s", tc.owner, token)
			}
			for i, stream := range []bool{false, true, true} {
				session := new(agent.Session)
				resp, err := a.Run(t.Context(), nil, agent.WithSession(session), agent.WithContinuationToken(token), agent.Stream(stream)).Collect()
				if err != nil {
					t.Fatal(err)
				}
				if got := session.ServiceID(); got != tc.owner {
					t.Fatalf("resume %d: history owner = %q, want %q", i, got, tc.owner)
				}
				token = resp.ContinuationToken
				if (token != "") != (i < 2) {
					t.Fatalf("resume %d: unexpected continuation token %q", i, token)
				}
			}
		})
	}
}

func testResponsesBackgroundPolling(t *testing.T, status string) {
	outputContent := `[]`
	if status == "completed" {
		outputContent = `[{
			"type":"message",
			"id":"msg_67d32764fcdc8191bcf2e444d4088804058a5e08c46a181d",
			"status":"completed",
			"role":"assistant",
			"content":[
				{
					"type":"output_text",
					"text":"The background response result.",
					"annotations":[]
				}
			]
		}]`
	}

	output := `
            {
              "id":"resp_68d3d2c9ef7c8195863e4e2b2ec226a205007262ecbbfed8",
              "object":"response",
              "created_at":1758712522,
              "status":"` + status + `",
              "background":true,
              "model":"gpt-4o-mini-2024-07-18",
              "output":` + outputContent + `
            }
            `

	const responseID = "resp_68d3d2c9ef7c8195863e4e2b2ec226a205007262ecbbfed8"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			writePendingResponse(w, responseID, 0)
			return
		}
		if r.Method != http.MethodGet || r.URL.Path != "/responses/"+responseID {
			t.Errorf("unexpected poll: %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, output)
	}))
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")
	session := &agent.Session{}
	token := startResponseContinuation(t, a, session, false)

	resp, err := a.Run(
		t.Context(), nil,
		agent.WithContinuationToken(token),
		agent.AllowBackgroundResponses(true),
		agent.WithSession(session),
	).Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}

	switch status {
	case "queued", "in_progress":
		if resp.ContinuationToken == "" {
			t.Error("expected ContinuationToken to be set for queued/in_progress status")
		}

		if len(resp.Messages) != 1 {
			t.Errorf("expected 1 message for %s status, got %d", status, len(resp.Messages))
		}

	case "completed":
		if resp.ContinuationToken != "" {
			t.Error("expected ContinuationToken to be empty for completed status")
		}

		responseText := resp.String()
		if responseText != "The background response result." {
			t.Errorf("expected response text 'The background response result.', got %q", responseText)
		}
		if len(resp.Messages) != 1 {
			t.Fatalf("expected 1 message, got %d", len(resp.Messages))
		}
	}
	if got := session.ServiceID(); got != "resp_68d3d2c9ef7c8195863e4e2b2ec226a205007262ecbbfed8" {
		t.Errorf("expected session ServiceID resp_68d3d2c9ef7c8195863e4e2b2ec226a205007262ecbbfed8, got %s", got)
	}
}

func TestResponsesBackgroundResponses_OptionalStreamPosition(t *testing.T) {
	for _, tc := range []struct {
		name, sequence, wantAfter string
		poll                      bool
	}{
		{name: "event without a position"},
		{name: "event zero", sequence: `,"sequence_number":0`, wantAfter: "0"},
		{name: "poll after a positioned event", sequence: `,"sequence_number":9`, poll: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const id = "resp_pending"
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = fmt.Fprintf(w, "data: {\"type\":\"response.in_progress\"%s,\"response\":{\"id\":%q,\"status\":\"in_progress\"}}\n\n", tc.sequence, id)
					return
				}
				if r.Method != http.MethodGet || r.URL.Path != "/responses/"+id {
					t.Errorf("unexpected retrieval: %s %s", r.Method, r.URL)
				}
				q := r.URL.Query()
				if q.Get("stream") != "true" {
					if !tc.poll || q.Has("starting_after") {
						t.Errorf("unexpected poll: %s", r.URL)
					}
					writePendingResponse(w, id, 0)
					return
				}
				if q.Has("starting_after") != (tc.wantAfter != "") || q.Get("starting_after") != tc.wantAfter {
					t.Errorf("stream query = %s, want starting_after %q (empty means omitted)", r.URL.RawQuery, tc.wantAfter)
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprintf(w, "data: {\"type\":\"response.completed\",\"sequence_number\":10,\"response\":{\"id\":%q,\"status\":\"completed\"}}\n\n", id)
			}))
			defer server.Close()

			a, session := newTestResponsesClient(server, "test-model"), &agent.Session{}
			token := startResponseContinuation(t, a, session, true)
			if tc.poll {
				response, err := a.Run(t.Context(), nil, agent.WithSession(session), agent.WithContinuationToken(token)).Collect()
				if err != nil || response.ContinuationToken == "" {
					t.Fatalf("expected a pending polling response, err = %v", err)
				}
				token = response.ContinuationToken
			}
			response, err := a.Run(t.Context(), nil, agent.WithSession(session), agent.WithContinuationToken(token), agent.Stream(true)).Collect()
			if err != nil || response.ID != id || response.ContinuationToken != "" {
				t.Fatalf("expected completed response %s, err = %v", id, err)
			}
		})
	}
}

func TestResponsesBackgroundResponses_ContinuationFollowsStreamStatus(t *testing.T) {
	const output = `data: {"type":"response.output_text.delta","sequence_number":0,"item_id":"msg_1","delta":"early "}

data: {"type":"response.created","sequence_number":1,"response":{"id":"resp_done","status":"completed"}}

data: {"type":"response.output_text.delta","sequence_number":2,"item_id":"msg_1","delta":"text"}

data: {"type":"response.completed","sequence_number":3,"response":{"id":"resp_done","status":"completed"}}

`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, output)
	}))
	defer server.Close()
	a := newTestResponsesClient(server, "test-model")
	var text strings.Builder
	for update, err := range a.RunText(t.Context(), "start", agent.WithSession(&agent.Session{}), agent.AllowBackgroundResponses(true), agent.Stream(true)) {
		if err != nil {
			t.Fatal(err)
		}
		if update.ContinuationToken != "" {
			t.Errorf("got a continuation without a pending response (response ID %q)", update.ResponseID)
		}
		text.WriteString(update.String())
	}
	if got := text.String(); got != "early text" {
		t.Errorf("streamed text = %q, want %q", got, "early text")
	}
}

func TestResponsesBackgroundResponses_Streaming(t *testing.T) {
	const input = `
            {
              "model":"gpt-4o-2024-08-06",
              "background":true,
              "input":[{
                "type":"message",
                "role":"user",
                "content":[{
                  "type":"input_text",
                  "text":"hello"
                }]
              }],
              "stream":true
            }
            `

	const output = `event: response.created
data: {"type":"response.created","sequence_number":0,"response":{"id":"resp_68d401a7b36c81a288600e95a5a119d4073420ed59d5f559","object":"response","created_at":1758724519,"status":"queued","background":true,"model":"gpt-4o-2024-08-06","output":[]}}

event: response.queued
data: {"type":"response.queued","sequence_number":1,"response":{"id":"resp_68d401a7b36c81a288600e95a5a119d4073420ed59d5f559","object":"response","created_at":1758724519,"status":"queued","background":true,"model":"gpt-4o-2024-08-06","output":[]}}

event: response.in_progress
data: {"type":"response.in_progress","sequence_number":2,"response":{"id":"resp_68d401a7b36c81a288600e95a5a119d4073420ed59d5f559","object":"response","created_at":1758724519,"status":"in_progress","background":true,"model":"gpt-4o-2024-08-06","output":[]}}

event: response.output_item.added
data: {"type":"response.output_item.added","sequence_number":3,"item":{"id":"msg_68d401aa78d481a2ab30776a79c691a6073420ed59d5f559","content":[],"role":"assistant","status":"in_progress","type":"message"},"output_index":0}

event: response.content_part.added
data: {"type":"response.content_part.added","sequence_number":4,"item_id":"msg_68d401aa78d481a2ab30776a79c691a6073420ed59d5f559","content_index":0,"part":{"text":"","type":"output_text","annotations":[]},"output_index":0}

event: response.output_text.delta
data: {"type":"response.output_text.delta","sequence_number":5,"delta":"Hello","item_id":"msg_68d401aa78d481a2ab30776a79c691a6073420ed59d5f559","content_index":0,"output_index":0}

event: response.output_text.delta
data: {"type":"response.output_text.delta","sequence_number":6,"delta":"!","item_id":"msg_68d401aa78d481a2ab30776a79c691a6073420ed59d5f559","content_index":0,"output_index":0}

event: response.output_text.delta
data: {"type":"response.output_text.delta","sequence_number":7,"delta":" How","item_id":"msg_68d401aa78d481a2ab30776a79c691a6073420ed59d5f559","content_index":0,"output_index":0}

event: response.output_text.delta
data: {"type":"response.output_text.delta","sequence_number":8,"delta":" can","item_id":"msg_68d401aa78d481a2ab30776a79c691a6073420ed59d5f559","content_index":0,"output_index":0}

event: response.output_text.delta
data: {"type":"response.output_text.delta","sequence_number":9,"delta":" I","item_id":"msg_68d401aa78d481a2ab30776a79c691a6073420ed59d5f559","content_index":0,"output_index":0}

event: response.output_text.delta
data: {"type":"response.output_text.delta","sequence_number":10,"delta":" assist","item_id":"msg_68d401aa78d481a2ab30776a79c691a6073420ed59d5f559","content_index":0,"output_index":0}

event: response.output_text.delta
data: {"type":"response.output_text.delta","sequence_number":11,"delta":" you","item_id":"msg_68d401aa78d481a2ab30776a79c691a6073420ed59d5f559","content_index":0,"output_index":0}

event: response.output_text.delta
data: {"type":"response.output_text.delta","sequence_number":12,"delta":" today","item_id":"msg_68d401aa78d481a2ab30776a79c691a6073420ed59d5f559","content_index":0,"output_index":0}

event: response.output_text.delta
data: {"type":"response.output_text.delta","sequence_number":13,"delta":"?","item_id":"msg_68d401aa78d481a2ab30776a79c691a6073420ed59d5f559","content_index":0,"output_index":0}

event: response.output_text.done
data: {"type":"response.output_text.done","sequence_number":14,"text":"Hello! How can I assist you today?","item_id":"msg_68d401aa78d481a2ab30776a79c691a6073420ed59d5f559","content_index":0,"output_index":0}

event: response.content_part.done
data: {"type":"response.content_part.done","sequence_number":15,"item_id":"msg_68d401aa78d481a2ab30776a79c691a6073420ed59d5f559","content_index":0,"part":{"text":"Hello! How can I assist you today?","type":"output_text","annotations":[]},"output_index":0}

event: response.output_item.done
data: {"type":"response.output_item.done","sequence_number":16,"item":{"id":"msg_68d401aa78d481a2ab30776a79c691a6073420ed59d5f559","content":[{"text":"Hello! How can I assist you today?","type":"output_text","annotations":[]}],"role":"assistant","status":"completed","type":"message"},"output_index":0}

event: response.completed
data: {"type":"response.completed","sequence_number":17,"response":{"id":"resp_68d401a7b36c81a288600e95a5a119d4073420ed59d5f559","object":"response","created_at":1758724519,"status":"completed","background":true,"model":"gpt-4o-2024-08-06","output":[{"id":"msg_68d401aa78d481a2ab30776a79c691a6073420ed59d5f559","content":[{"text":"Hello! How can I assist you today?","type":"output_text","annotations":[]}],"role":"assistant","status":"completed","type":"message"}],"usage":{"total_tokens":18,"input_tokens":8,"output_tokens":10}}}

`

	server := newTestResponsesServerStreaming(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-2024-08-06")
	session, err := a.CreateSession(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	var updates []*agent.ResponseUpdate
	var allText strings.Builder
	for update, err := range a.RunText(
		t.Context(), "hello", agent.Stream(true),
		agent.AllowBackgroundResponses(true),
		agent.WithSession(session),
	) {
		if err != nil {
			t.Fatalf("error = %v", err)
		}
		updates = append(updates, update)
		for _, content := range update.Contents {
			if tc, ok := content.(*message.TextContent); ok {
				allText.WriteString(tc.Text)
			}
		}
	}

	if allText.String() != "Hello! How can I assist you today?" {
		t.Errorf("expected text 'Hello! How can I assist you today?', got %q", allText.String())
	}

	if len(updates) != 18 {
		t.Errorf("expected 18 updates, got %d", len(updates))
	}
	if got := session.ServiceID(); got != "resp_68d401a7b36c81a288600e95a5a119d4073420ed59d5f559" {
		t.Errorf("expected session ServiceID resp_68d401a7b36c81a288600e95a5a119d4073420ed59d5f559, got %s", got)
	}

	// Verify continuation tokens
	for i := 0; i < len(updates); i++ {
		if updates[i].ResponseID != "resp_68d401a7b36c81a288600e95a5a119d4073420ed59d5f559" {
			t.Errorf("update %d: expected ResponseID resp_68d401a7b36c81a288600e95a5a119d4073420ed59d5f559, got %s", i, updates[i].ResponseID)
		}

		if i < len(updates)-1 {
			// All updates except the last should have continuation token
			if updates[i].ContinuationToken == "" {
				t.Errorf("update %d: expected ContinuationToken to be set", i)
			}
		} else {
			// Last update should not have continuation token
			if updates[i].ContinuationToken != "" {
				t.Errorf("update %d: expected ContinuationToken to be empty for last update", i)
			}
		}
	}
}

func TestResponsesBackgroundResponses_StreamResumption(t *testing.T) {
	const output = `event: response.output_text.delta
data: {"type":"response.output_text.delta","sequence_number":10,"delta":" assist","logprobs":[],"item_id":"msg_68d40dcb2d34819c88f5d6a8ca7b0308029e611c3cc4a34b","content_index":0,"output_index":0}

event: response.output_text.delta
data: {"type":"response.output_text.delta","sequence_number":11,"delta":" you","logprobs":[],"item_id":"msg_68d40dcb2d34819c88f5d6a8ca7b0308029e611c3cc4a34b","content_index":0,"output_index":0}

event: response.output_text.delta
data: {"type":"response.output_text.delta","sequence_number":12,"delta":" today","logprobs":[],"item_id":"msg_68d40dcb2d34819c88f5d6a8ca7b0308029e611c3cc4a34b","content_index":0,"output_index":0}

event: response.output_text.delta
data: {"type":"response.output_text.delta","sequence_number":13,"delta":"?","logprobs":[],"item_id":"msg_68d40dcb2d34819c88f5d6a8ca7b0308029e611c3cc4a34b","content_index":0,"output_index":0}

event: response.output_text.done
data: {"type":"response.output_text.done","sequence_number":14,"text":"Hello! How can I assist you today?","logprobs":[],"item_id":"msg_68d40dcb2d34819c88f5d6a8ca7b0308029e611c3cc4a34b","content_index":0,"output_index":0}

event: response.content_part.done
data: {"type":"response.content_part.done","sequence_number":15,"item_id":"msg_68d40dcb2d34819c88f5d6a8ca7b0308029e611c3cc4a34b","content_index":0,"part":{"text":"Hello! How can I assist you today?","logprobs":[],"type":"output_text","annotations":[]},"output_index":0}

event: response.output_item.done
data: {"type":"response.output_item.done","sequence_number":16,"item":{"id":"msg_68d40dcb2d34819c88f5d6a8ca7b0308029e611c3cc4a34b","content":[{"text":"Hello! How can I assist you today?","logprobs":[],"type":"output_text","annotations":[]}],"role":"assistant","status":"completed","type":"message"},"output_index":0}

event: response.completed
data: {"type":"response.completed","sequence_number":17,"response":{"truncation":"disabled","id":"resp_68d40dc671a0819cb0ee920078333451029e611c3cc4a34b","tool_choice":"auto","temperature":1.0,"top_p":1.0,"status":"completed","top_logprobs":0,"usage":{"total_tokens":18,"input_tokens_details":{"cached_tokens":0},"output_tokens_details":{"reasoning_tokens":0},"output_tokens":10,"input_tokens":8},"object":"response","created_at":1758727622,"prompt_cache_key":null,"text":{"format":{"type":"text"},"verbosity":"medium"},"incomplete_details":null,"model":"gpt-4o-2024-08-06","previous_response_id":null,"safety_identifier":null,"metadata":{},"store":true,"output":[{"id":"msg_68d40dcb2d34819c88f5d6a8ca7b0308029e611c3cc4a34b","content":[{"text":"Hello! How can I assist you today?","logprobs":[],"type":"output_text","annotations":[]}],"role":"assistant","status":"completed","type":"message"}],"parallel_tool_calls":true,"error":null,"background":true,"instructions":null,"service_tier":"default","max_tool_calls":null,"max_output_tokens":null,"tools":[],"user":null,"reasoning":{"effort":null,"summary":null}}}

`

	// Create server that expects GET request to resume stream
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			writePendingResponse(w, "resp_68d40dc671a0819cb0ee920078333451029e611c3cc4a34b", 9)
			return
		}
		if r.Method != http.MethodGet {
			t.Errorf("expected GET request, got %s", r.Method)
		}
		if !strings.Contains(r.URL.Path, "resp_68d40dc671a0819cb0ee920078333451029e611c3cc4a34b") {
			t.Errorf("expected response ID in path, got %s", r.URL.Path)
		}
		if r.URL.Query().Get("starting_after") != "9" {
			t.Errorf("expected starting_after=9, got %s", r.URL.Query().Get("starting_after"))
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if _, err := io.WriteString(w, output); err != nil {
			t.Fatalf("failed writing response: %v", err)
		}
	}))
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-2024-08-06")

	session := &agent.Session{}
	token := startResponseContinuation(t, a, session, true)
	data, err := json.Marshal(session)
	if err != nil {
		t.Fatal(err)
	}
	session = &agent.Session{}
	if err := json.Unmarshal(data, session); err != nil {
		t.Fatal(err)
	}

	var updates []*agent.ResponseUpdate
	for update, err := range a.Run(
		t.Context(), []*message.Message{}, agent.Stream(true),
		agent.AllowBackgroundResponses(true),
		agent.WithContinuationToken(token),
		agent.WithSession(session),
	) {
		if err != nil {
			t.Fatalf("error = %v", err)
		}
		updates = append(updates, update)
	}

	// Verify we received 8 updates (remaining updates to complete the response)
	if len(updates) != 8 {
		t.Errorf("expected 8 updates, got %d", len(updates))
	}

	// Concatenate text from updates to verify we got " assist you today?"
	var fullText strings.Builder
	for _, update := range updates {
		for _, content := range update.Contents {
			if tc, ok := content.(*message.TextContent); ok {
				fullText.WriteString(tc.Text)
			}
		}
	}

	if fullText.String() != " assist you today?" {
		t.Errorf("expected text ' assist you today?', got %q", fullText.String())
	}
	if got := session.ServiceID(); got != "resp_68d40dc671a0819cb0ee920078333451029e611c3cc4a34b" {
		t.Errorf("expected session ServiceID resp_68d40dc671a0819cb0ee920078333451029e611c3cc4a34b, got %s", got)
	}

	// Verify all updates have correct ResponseID
	for i, update := range updates {
		if update.ResponseID != "resp_68d40dc671a0819cb0ee920078333451029e611c3cc4a34b" {
			t.Errorf("update %d: expected ResponseID resp_68d40dc671a0819cb0ee920078333451029e611c3cc4a34b, got %s", i, update.ResponseID)
		}
		if update.ConversationID == nil || *update.ConversationID != update.ResponseID {
			t.Errorf("update %d: resumed conversation ID = %v, want %s", i, update.ConversationID, update.ResponseID)
		}

		// Verify continuation tokens for all but last update
		if i < len(updates)-1 {
			if update.ContinuationToken == "" {
				t.Errorf("update %d: expected ContinuationToken to be set", i)
			}
		} else {
			// Last update should not have continuation token
			if update.ContinuationToken != "" {
				t.Errorf("update %d: expected ContinuationToken to be empty for last update", i)
			}
		}
	}
}

func TestResponsesGetContinuationToken_WithMessages_ThrowsException(t *testing.T) {
	server := newTestResponsesServer(t, "", "")
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")
	token := `{"response_id":"resp_123","sequence_number":0}`

	// Attempt to use continuation token with messages should error
	_, err := a.RunText(
		t.Context(), "test",
		agent.WithContinuationToken(token),
	).Collect()

	if err == nil {
		t.Fatal("expected error when using continuation token with messages")
	}

	if err.Error() != "messages are not allowed when continuing a background response using a continuation token" {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestResponsesBackgroundResponses_PollingCall_WithMessages(t *testing.T) {
	server := newTestResponsesServer(t, "", "")
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")
	session, err := a.CreateSession(t.Context())
	if err != nil {
		t.Fatalf("CreateSession failed: %v", err)
	}
	token := `{"response_id":"resp_68d3d2c9ef7c8195863e4e2b2ec226a205007262ecbbfed8","sequence_number":0}`

	// A try to update a background response with new messages should fail
	_, err = a.RunText(
		t.Context(), "Please book hotel as well",
		agent.WithSession(session),
		agent.WithContinuationToken(token),
		agent.AllowBackgroundResponses(true),
	).Collect()

	if err == nil {
		t.Fatal("expected error when using continuation token with messages")
	}

	if err.Error() != "messages are not allowed when continuing a background response using a continuation token" {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestResponsesBackgroundResponses_StreamResumption_WithMessages(t *testing.T) {
	server := newTestResponsesServer(t, "", "")
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")
	session, err := a.CreateSession(t.Context())
	if err != nil {
		t.Fatalf("CreateSession failed: %v", err)
	}
	token := `{"response_id":"resp_68d40dc671a0819cb0ee920078333451029e611c3cc4a34b","sequence_number":9}`

	// Attempt to resume stream with messages should fail
	for _, err := range a.RunText(t.Context(), "Please book a hotel for me",
		agent.WithSession(session),
		agent.AllowBackgroundResponses(true),
		agent.WithContinuationToken(token),
		agent.Stream(true)) {
		if err == nil {
			t.Fatal("expected error when using continuation token with messages in streaming")
		}
		if err.Error() != "messages are not allowed when continuing a background response using a continuation token" {
			t.Errorf("unexpected error: %v", err)
		}
		return
	}
	t.Fatal("expected error but iteration completed without error")
}

func TestResponsesMultipleRequiredFunctions(t *testing.T) {
	const input = `
            {
                "tools": [
                    {
                        "name": "GetWeather",
                        "description": "Get the current weather for a location",
                        "type": "function",
                        "parameters": {
                            "type": "object",
                            "required": [
                                "location"
                            ],
                            "properties": {
                                "location": {
                                    "description": "The city and state, e.g. San Francisco, CA",
                                    "type": "string"
                                }
                            },
                            "additionalProperties": false
                        }
                    },
                    {
                        "name": "GetTime",
                        "description": "Get the current time for a location",
                        "type": "function",
                        "parameters": {
                            "type": "object",
                            "required": [
                                "location"
                            ],
                            "properties": {
                                "location": {
                                    "description": "The city and state, e.g. San Francisco, CA",
                                    "type": "string"
                                }
                            },
                            "additionalProperties": false
                        }
                    }
                ],
				"tool_choice": {
					"type": "function",
					"name": "GetWeather"
                },
                "model": "gpt-4o-mini",
                "input": [{
                    "type": "message",
                    "role": "user",
                    "content": [{"type": "input_text", "text": "What's the weather and time in Seattle?"}]
                }]
            }
            `
	const output = `
            {
              "id": "resp_TestMultiRequired123",
              "object": "response",
              "created_at": 1727900000,
              "status": "completed",
              "model": "gpt-4o-mini-2024-07-18",
              "output": [
                {
                  "type": "function_call",
                  "id": "call_weather_123",
                  "name": "GetWeather",
                  "arguments": "{\"location\":\"Seattle, WA\"}"
                },
                {
                  "type": "function_call",
                  "id": "call_time_456",
                  "name": "GetTime",
                  "arguments": "{\"location\":\"Seattle, WA\"}"
                }
              ]
            }
            `

	want := []*message.Message{
		{
			Role:      message.RoleAssistant,
			CreatedAt: time.Unix(1727900000, 0),
			Contents: []message.Content{
				&message.FunctionCallContent{
					CallID:    "call_weather_123",
					Name:      "GetWeather",
					Arguments: `{"location":"Seattle, WA"}`,
				},
				&message.FunctionCallContent{
					CallID:    "call_time_456",
					Name:      "GetTime",
					Arguments: `{"location":"Seattle, WA"}`,
				},
			},
		},
	}

	server := newTestResponsesServer(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")

	type LocationInput struct {
		Location string `json:"location" jsonschema:"The city and state, e.g. San Francisco, CA"`
	}

	getWeather := func(ctx context.Context, input LocationInput) (string, error) {
		return "Sunny, 72°F", nil
	}

	getTime := func(ctx context.Context, input LocationInput) (string, error) {
		return "3:45 PM", nil
	}

	weatherTool := functool.MustNew(functool.Config{
		Name:        "GetWeather",
		Description: "Get the current weather for a location",
	}, getWeather)

	timeTool := functool.MustNew(functool.Config{
		Name:        "GetTime",
		Description: "Get the current time for a location",
	}, getTime)

	resp, err := a.RunText(
		t.Context(), "What's the weather and time in Seattle?",
		agent.WithTool(weatherTool),
		agent.WithTool(timeTool),
		agent.WithToolMode(tool.RequireTool("GetWeather")),
	).Collect()
	if err != nil {
		t.Fatalf("error = %v", err)
	}
	if err := messagetest.MessagesEqual(resp.Messages, want); err != nil {
		t.Error(err)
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

// TestResponsesStreamingClosesResponseBody verifies the Responses streaming path
// releases the HTTP response body when the consumer stops iterating early.
// Without an explicit streamResp.Close(), the body is never returned to the
// pool, leaking the underlying connection. This mirrors the defer-close already
// present on the Chat Completions streaming path and matches the .NET/Python
// SDKs, which dispose the streaming response on early enumeration.
func TestResponsesStreamingClosesResponseBody(t *testing.T) {
	const output = `event: response.created
data: {"type":"response.created","response":{"id":"resp_close_test","object":"response","created_at":1741892091,"status":"in_progress","error":null,"incomplete_details":null,"instructions":null,"max_output_tokens":null,"model":"gpt-4o-mini-2024-07-18","output":[],"parallel_tool_calls":true,"previous_response_id":null,"reasoning":{"effort":null,"generate_summary":null},"store":true,"temperature":1.0,"text":{"format":{"type":"text"}},"tool_choice":"auto","tools":[],"top_p":1.0,"usage":null,"user":null,"metadata":{}}}

event: response.output_text.delta
data: {"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"Hello"}

event: response.output_text.delta
data: {"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":" world"}

`

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, output)
	}))
	defer server.Close()

	var closes atomic.Int64
	httpClient := &http.Client{Transport: &closeCountingTransport{base: http.DefaultTransport, closes: &closes}}
	a := openaiprovider.NewResponsesAgent(
		openai.NewClient(option.WithBaseURL(server.URL), option.WithHTTPClient(httpClient)),
		openaiprovider.AgentConfig{
			Model: "gpt-4o-mini",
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

func responsesBodyEqual(t *testing.T, got string, want string) {
	t.Helper()
	var gotObj any
	if err := json.Unmarshal([]byte(got), &gotObj); err != nil {
		t.Fatalf("failed decoding got JSON: %v\n%s", err, got)
	}
	var wantObj any
	if err := json.Unmarshal([]byte(want), &wantObj); err != nil {
		t.Fatalf("failed decoding want JSON: %v\n%s", err, want)
	}
	if !reflect.DeepEqual(gotObj, wantObj) {
		gotOut, err := json.MarshalIndent(gotObj, "", "    ")
		if err != nil {
			t.Fatalf("failed marshaling gotObj: %v", err)
		}
		wantOut, err := json.MarshalIndent(wantObj, "", "    ")
		if err != nil {
			t.Fatalf("failed marshaling wantObj: %v", err)
		}
		t.Errorf("body\ngot %s\nwant %s", gotOut, wantOut)
	}
}

func TestResponses_NonStreaming_PreservesResponsePropertyScope(t *testing.T) {
	const input = `
		{
			"model":"gpt-4o-mini",
			"input": [{
				"type":"message",
				"role":"user",
				"content":[{"type":"input_text","text":"hello"}]
			}]
		}`
	const output = `
		{
			"id":"resp_multi",
			"object":"response",
			"created_at":1741891428,
			"status":"completed",
			"error":null,
			"incomplete_details":null,
			"model":"gpt-4o-mini",
			"user":"end-user-42",
			"output":[
				{"type":"message","id":"msg_1","status":"completed","role":"assistant","content":[{"type":"output_text","text":"first","annotations":[]}]},
				{"type":"message","id":"msg_2","status":"completed","role":"assistant","content":[{"type":"output_text","text":"second","annotations":[]}]}
			]
		}`

	server := newTestResponsesServer(t, input, output)
	defer server.Close()
	a := newTestResponsesClient(server, "gpt-4o-mini")

	var msgUpdates, metadataUpdates int
	var response agent.Response
	for u, err := range a.RunText(t.Context(), "hello") {
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		response.Update(u)
		if u.MessageID == "" {
			if got, _ := u.AdditionalProperties["EndUserId"].(string); got == "end-user-42" {
				metadataUpdates++
			}
			continue
		}
		msgUpdates++
		if _, ok := u.AdditionalProperties["EndUserId"]; ok {
			t.Errorf("message %q includes response-level EndUserId", u.MessageID)
		}
	}
	if msgUpdates != 2 || metadataUpdates != 1 {
		t.Fatalf("message updates=%d metadata updates=%d, want 2 and 1", msgUpdates, metadataUpdates)
	}
	if response.AdditionalProperties["EndUserId"] != "end-user-42" {
		t.Fatalf("collected response lost EndUserId: %v", response.AdditionalProperties)
	}
}

func TestResponses_Streaming_PreservesResponsePropertyScope(t *testing.T) {
	for _, tc := range []struct {
		status       string
		properties   string
		finishReason string
	}{
		{status: "completed", properties: `,"usage":{"input_tokens":2,"output_tokens":3,"total_tokens":5}`, finishReason: "stop"},
		{status: "incomplete", properties: `,"incomplete_details":{"reason":"max_output_tokens"}`, finishReason: "length"},
		{status: "failed", properties: `,"error":{"code":"server_error","message":"Failed after producing text"}`},
	} {
		for _, request := range []struct {
			name               string
			previousProperties string
			resume             bool
		}{
			{name: "late metadata"},
			{name: "updated metadata", previousProperties: `,"user":"early-user","safety_identifier":"early-safety"`},
			{name: "resumed stream", resume: true},
		} {
			t.Run(tc.status+"/"+request.name, func(t *testing.T) {
				const input = `{
					"model":"gpt-4o-mini", "stream":true, "background":true,
					"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]}]
				}`
				var output strings.Builder
				if !request.resume {
					output.WriteString(`event: response.created
data: {"type":"response.created","sequence_number":0,"response":{"id":"resp_metadata","object":"response","created_at":1741891428,"status":"in_progress","model":"gpt-4o-mini","store":true,"output":[]` + request.previousProperties + `}}

event: response.output_item.added
data: {"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"type":"message","id":"msg_metadata","role":"assistant","status":"in_progress","content":[]}}

`)
				}
				output.WriteString(`event: response.output_text.delta
data: {"type":"response.output_text.delta","sequence_number":2,"item_id":"msg_metadata","output_index":0,"content_index":0,"delta":"Done","logprobs":[]}

event: response.` + tc.status + `
data: {"type":"response.` + tc.status + `","sequence_number":3,"response":{"id":"resp_metadata","object":"response","created_at":1741891428,"status":"` + tc.status + `","model":"gpt-4o-mini","store":true,"user":"final-user","safety_identifier":"final-safety","output":[{"type":"message","id":"msg_metadata","role":"assistant","status":"completed","content":[{"type":"output_text","text":"Done","annotations":[]}]}]` + tc.properties + `}}

`)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if request.resume {
						if r.Method == http.MethodPost {
							writePendingResponse(w, "resp_metadata", 1)
							return
						}
						if r.Method != http.MethodGet || r.URL.Path != "/responses/resp_metadata" || r.URL.Query().Get("starting_after") != "1" {
							t.Errorf("unexpected resumption request: %s %s", r.Method, r.URL)
						}
					} else {
						if r.Method != http.MethodPost {
							t.Errorf("request method = %s, want POST", r.Method)
						}
						body, err := io.ReadAll(r.Body)
						if err != nil {
							t.Error(err)
							return
						}
						responsesBodyEqual(t, string(body), input)
					}
					w.Header().Set("Content-Type", "text/event-stream")
					if _, err := io.WriteString(w, output.String()); err != nil {
						t.Error(err)
					}
				}))
				defer server.Close()

				a := newTestResponsesClient(server, "gpt-4o-mini")
				session := &agent.Session{}
				opts := []agent.Option{agent.Stream(true), agent.AllowBackgroundResponses(true), agent.WithSession(session)}
				messages := []*message.Message{message.NewText("hello")}
				if request.resume {
					opts = append(opts, agent.WithContinuationToken(startResponseContinuation(t, a, session, true)))
					messages = nil
				}
				var response agent.Response
				var terminal *agent.ResponseUpdate
				for update, err := range a.Run(t.Context(), messages, opts...) {
					if err != nil {
						t.Fatal(err)
					}
					response.Update(update)
					if raw, ok := update.RawRepresentation.(responses.ResponseStreamEventUnion); ok && raw.Type == "response."+tc.status {
						terminal = update
					}
				}
				response.Coalesce()
				if terminal == nil {
					t.Fatal("terminal response event was not emitted")
				}
				if terminal.MessageID != "" {
					t.Errorf("terminal metadata update inherited message ID %q", terminal.MessageID)
				}
				if response.AdditionalProperties["EndUserId"] != "final-user" || response.AdditionalProperties["SafetyIdentifier"] != "final-safety" {
					t.Errorf("response properties = %v, want final response metadata", response.AdditionalProperties)
				}
				if len(response.Messages) != 1 || response.Messages[0].ID != "msg_metadata" || response.String() != "Done" {
					t.Fatalf("response messages lost their ID or text: %+v", response.Messages)
				}
				for _, key := range []string{"EndUserId", "SafetyIdentifier", "Error"} {
					if _, ok := response.Messages[0].AdditionalProperties[key]; ok {
						t.Errorf("response property %s leaked into message metadata", key)
					}
				}
				if response.ID != "resp_metadata" || response.ConversationID == nil || *response.ConversationID != "resp_metadata" || session.ServiceID() != "resp_metadata" {
					t.Error("response or session lost its conversation ID")
				}
				if response.FinishReason != tc.finishReason || !terminal.CreatedAt.Equal(time.Unix(1741891428, 0)) {
					t.Errorf("finish reason=%q created at=%v, want %q and the provider timestamp", response.FinishReason, terminal.CreatedAt, tc.finishReason)
				}
				switch tc.status {
				case "completed":
					if usage := response.Usage(); usage.InputTokenCount != 2 || usage.OutputTokenCount != 3 || usage.TotalTokenCount != 5 {
						t.Errorf("usage = %+v, want the completed response's token counts", usage)
					}
				case "failed":
					failure, ok := response.AdditionalProperties["Error"].(responses.ResponseError)
					if !ok || failure.Code != "server_error" || failure.Message != "Failed after producing text" {
						t.Errorf("response error metadata = %+v, want the provider's failure", response.AdditionalProperties["Error"])
					}
					var errorContent *message.ErrorContent
					for content := range response.Contents() {
						if failure, ok := content.(*message.ErrorContent); ok {
							errorContent = failure
						}
					}
					if errorContent == nil || errorContent.ErrorCode != "server_error" || errorContent.Message != "Failed after producing text" {
						t.Errorf("error content = %+v, want the provider's failure", errorContent)
					}
				}
				if terminal.ContinuationToken != "" || response.ContinuationToken != "" {
					t.Error("terminal response did not clear its continuation token")
				}
			})
		}
	}
}

// TestResponsesStreamingFailedResponseSurfacesError verifies that a streamed
// response.failed event surfaces its error as ErrorContent rather than an
// empty update.
func TestResponsesStreamingFailedResponseSurfacesError(t *testing.T) {
	const input = `
            {
                "model":"gpt-4o-mini",
                "input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"test"}]}],
                "stream":true
            }
            `
	const output = `event: response.created
data: {"type":"response.created","response":{"id":"resp_001","object":"response","created_at":1741892091,"status":"in_progress","model":"gpt-4o-mini","output":[]}}

event: response.failed
data: {"type":"response.failed","response":{"id":"resp_001","object":"response","created_at":1741892091,"status":"failed","model":"gpt-4o-mini","output":[],"error":{"code":"server_error","message":"Internal error"}}}

`
	server := newTestResponsesServerStreaming(t, input, output)
	defer server.Close()
	a := newTestResponsesClient(server, "gpt-4o-mini")

	var errContent *message.ErrorContent
	for update, err := range a.RunText(t.Context(), "test", agent.Stream(true)) {
		if err != nil {
			t.Fatalf("error = %v", err)
		}
		for _, c := range update.Contents {
			if ec, ok := c.(*message.ErrorContent); ok {
				errContent = ec
			}
		}
	}
	if errContent == nil {
		t.Fatal("expected an ErrorContent for the failed response, got none")
	}
	if errContent.Message != "Internal error" {
		t.Errorf("error message = %q, want %q", errContent.Message, "Internal error")
	}
	if errContent.ErrorCode != "server_error" {
		t.Errorf("error code = %q, want %q", errContent.ErrorCode, "server_error")
	}
}

// TestResponsesStreamingFailedResponseSurfacesCodeOnlyError guards the case where a
// failed response carries an error code but no message. The failure must still be
// surfaced as ErrorContent rather than collapsing into an empty update.
func TestResponsesStreamingFailedResponseSurfacesCodeOnlyError(t *testing.T) {
	const input = `
            {
                "model":"gpt-4o-mini",
                "input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"test"}]}],
                "stream":true
            }
            `
	const output = `event: response.created
data: {"type":"response.created","response":{"id":"resp_001","object":"response","created_at":1741892091,"status":"in_progress","model":"gpt-4o-mini","output":[]}}

event: response.failed
data: {"type":"response.failed","response":{"id":"resp_001","object":"response","created_at":1741892091,"status":"failed","model":"gpt-4o-mini","output":[],"error":{"code":"server_error"}}}

`
	server := newTestResponsesServerStreaming(t, input, output)
	defer server.Close()
	a := newTestResponsesClient(server, "gpt-4o-mini")

	var errContent *message.ErrorContent
	for update, err := range a.RunText(t.Context(), "test", agent.Stream(true)) {
		if err != nil {
			t.Fatalf("error = %v", err)
		}
		for _, c := range update.Contents {
			if ec, ok := c.(*message.ErrorContent); ok {
				errContent = ec
			}
		}
	}
	if errContent == nil {
		t.Fatal("expected an ErrorContent for the code-only failed response, got none")
	}
	if errContent.ErrorCode != "server_error" {
		t.Errorf("error code = %q, want %q", errContent.ErrorCode, "server_error")
	}
}

// TestResponsesToolResult_StructSerializedAsJSON verifies that a structured
// FunctionResultContent.Result is JSON-encoded in the Responses API request
// rather than rendered with Go's %v (matching the chat path).
func TestResponsesToolResult_StructSerializedAsJSON(t *testing.T) {
	capturedCh := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		capturedCh <- string(b)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp_test","object":"response","created_at":1741891428,"status":"completed","error":null,"incomplete_details":null,"model":"gpt-4o-mini","output":[{"type":"message","id":"msg_test","status":"completed","role":"assistant","content":[{"type":"output_text","text":"ok","annotations":[]}]}]}`)
	}))
	defer server.Close()
	a := newTestResponsesClient(server, "gpt-4o-mini")

	type weather struct {
		City  string `json:"city"`
		TempC int    `json:"temp_c"`
	}
	messages := []*message.Message{
		{Role: message.RoleUser, Contents: []message.Content{&message.TextContent{Text: "weather?"}}},
		{Role: message.RoleAssistant, Contents: []message.Content{
			&message.FunctionCallContent{CallID: "c1", Name: "GetWeather", Arguments: "{}"},
		}},
		{Role: message.RoleTool, Contents: []message.Content{
			&message.FunctionResultContent{CallID: "c1", Result: weather{City: "Paris", TempC: 20}},
		}},
	}
	if _, err := a.Run(t.Context(), messages).Collect(); err != nil {
		t.Fatalf("run: %v", err)
	}
	captured := <-capturedCh
	if strings.Contains(captured, "{Paris 20}") {
		t.Errorf("tool result rendered with Go %%v instead of JSON:\n%s", captured)
	}
	if !strings.Contains(captured, "temp_c") {
		t.Errorf("tool result was not JSON-encoded (missing field temp_c):\n%s", captured)
	}
}

// A failed call's Result is built by toolautocall and already honors
// IncludeDetailedErrors, so it must be sent instead of the raw error.
func TestResponsesToolResult_ErrorWithResultSendsResult(t *testing.T) {
	capturedCh := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		capturedCh <- string(b)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"resp_test","object":"response","created_at":1741891428,"status":"completed","error":null,"incomplete_details":null,"model":"gpt-4o-mini","output":[{"type":"message","id":"msg_test","status":"completed","role":"assistant","content":[{"type":"output_text","text":"ok","annotations":[]}]}]}`)
	}))
	defer server.Close()
	a := newTestResponsesClient(server, "gpt-4o-mini")

	messages := []*message.Message{
		{Role: message.RoleUser, Contents: []message.Content{&message.TextContent{Text: "weather?"}}},
		{Role: message.RoleAssistant, Contents: []message.Content{
			&message.FunctionCallContent{CallID: "c1", Name: "GetWeather", Arguments: "{}"},
		}},
		{Role: message.RoleTool, Contents: []message.Content{
			&message.FunctionResultContent{CallID: "c1", Result: "Error: Function failed.", Error: fmt.Errorf("db password=hunter2 rejected")},
		}},
	}
	if _, err := a.Run(t.Context(), messages).Collect(); err != nil {
		t.Fatalf("run: %v", err)
	}
	captured := <-capturedCh
	if !strings.Contains(captured, "Error: Function failed.") {
		t.Errorf("function_call_output does not carry the function result:\n%s", captured)
	}
	if strings.Contains(captured, "hunter2") {
		t.Errorf("function_call_output leaked the raw error:\n%s", captured)
	}
}

func TestResponsesStreamingImageGenerationCall_NoPartial_EmitsResultOnDone(t *testing.T) {
	// The partial_image events are only sent when partial_images > 0. In the
	// default case the finished image arrives only on output_item.done, so the
	// result must still be surfaced from there.
	const imageBase64 = "iVBORw0KGgo="
	const input = `
            {
                "model":"gpt-4o-mini",
                "input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"draw"}]}],
                "stream":true
            }
            `
	const output = `event: response.created
data: {"type":"response.created","sequence_number":0,"response":{"id":"resp_001","object":"response","created_at":1741892091,"status":"in_progress","model":"gpt-4o-mini","output":[]}}

event: response.image_generation_call.in_progress
data: {"type":"response.image_generation_call.in_progress","sequence_number":1,"output_index":0,"item_id":"ig_123"}

event: response.output_item.done
data: {"type":"response.output_item.done","sequence_number":2,"output_index":0,"item":{"type":"image_generation_call","id":"ig_123","status":"completed","result":"` + imageBase64 + `"}}

event: response.completed
data: {"type":"response.completed","sequence_number":3,"response":{"id":"resp_001","object":"response","created_at":1741892091,"status":"completed","model":"gpt-4o-mini","output":[]}}

`
	server := newTestResponsesServerStreaming(t, input, output)
	defer server.Close()

	a := newTestResponsesClient(server, "gpt-4o-mini")
	var result *message.ImageGenerationToolResultContent
	var calls int
	for update, err := range a.RunText(t.Context(), "draw", agent.Stream(true)) {
		if err != nil {
			t.Fatalf("error = %v", err)
		}
		for _, content := range update.Contents {
			switch c := content.(type) {
			case *message.ImageGenerationToolCallContent:
				calls++
			case *message.ImageGenerationToolResultContent:
				result = c
			}
		}
	}
	// The call is emitted once (from the in-progress event); the done event must
	// add the result without re-emitting the call.
	if calls != 1 {
		t.Fatalf("ImageGenerationToolCallContent count = %d, want 1", calls)
	}
	if result == nil || result.CallID != "ig_123" || len(result.Outputs) != 1 {
		t.Fatalf("result = %#v, want one output for CallID ig_123", result)
	}
	image, ok := result.Outputs[0].(*message.DataContent)
	if !ok || image.Data != imageBase64 {
		t.Fatalf("output = %#v, want DataContent with the image", result.Outputs[0])
	}
}

func TestResponsesFunctionCallUsesToolCallsFinishReason_NonStreaming(t *testing.T) {
	const input = `{
		"model":"gpt-4o-mini",
		"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"test"}]}]
	}`
	const output = `{"id":"resp_tool","object":"response","created_at":1741892091,"status":"completed","model":"gpt-4o-mini","output":[{"type":"function_call","id":"fc_1","call_id":"call_1","name":"lookup","arguments":"{}"}]}`

	server := newTestResponsesServer(t, input, output)
	defer server.Close()
	resp, err := newTestResponsesClient(server, "gpt-4o-mini").RunText(t.Context(), "test").Collect()
	if err != nil {
		t.Fatal(err)
	}
	if resp.FinishReason != "tool_calls" {
		t.Fatalf("FinishReason = %q, want tool_calls", resp.FinishReason)
	}
}

// responsesPhaseOutput supplies fake Responses output through either public wire path.
// Message deltas deliberately split identical text; done must not duplicate it.
func responsesPhaseOutput(w http.ResponseWriter, stream bool, items []string, addedPhases map[string]string) {
	output := `{"id":"resp_phase","object":"response","created_at":1,"status":"completed","model":"test-model","store":false,"output":[` + strings.Join(items, ",") + `]}`
	if !stream {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, output)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	emit := func(event string, fields map[string]any) {
		fields["type"] = event
		data, _ := json.Marshal(fields)
		_, _ = io.WriteString(w, "event: "+event+"\ndata: "+string(data)+"\n\n")
	}
	emit("response.created", map[string]any{"response": map[string]any{"id": "resp_phase", "status": "in_progress", "store": false}})
	for i, raw := range items {
		var item map[string]any
		_ = json.Unmarshal([]byte(raw), &item)
		var added map[string]any
		_ = json.Unmarshal([]byte(raw), &added)
		if item["type"] == "message" {
			added["content"] = []any{}
			delete(added, "phase")
			if phase := addedPhases[item["id"].(string)]; phase != "" {
				added["phase"] = phase
			}
		}
		emit("response.output_item.added", map[string]any{"output_index": i, "item": added})
		if item["type"] == "message" {
			for _, delta := range []string{"sa", "me"} {
				emit("response.output_text.delta", map[string]any{"item_id": item["id"], "output_index": i, "content_index": 0, "delta": delta})
			}
		}
		emit("response.output_item.done", map[string]any{"output_index": i, "item": item})
	}
	emit("response.completed", map[string]any{"response": json.RawMessage(output)})
}

func TestResponsesAssistantPhaseReplay(t *testing.T) {
	for _, stream := range []bool{false, true} {
		name := "nonstreaming"
		if stream {
			name = "streaming"
		}
		t.Run(name, func(t *testing.T) {
			items := []string{
				`{"type":"message","id":"msg_comment","role":"assistant","status":"completed","phase":"commentary","content":[{"type":"output_text","text":"same","annotations":[]}]}`,
				`{"type":"message","id":"msg_final","role":"assistant","status":"completed","phase":"final_answer","content":[{"type":"output_text","text":"same","annotations":[]}]}`,
				`{"type":"message","id":"msg_absent","role":"assistant","status":"completed","content":[{"type":"output_text","text":"same","annotations":[]}]}`,
				`{"type":"message","id":"msg_null","role":"assistant","status":"completed","phase":null,"content":[{"type":"output_text","text":"same","annotations":[]}]}`,
				`{"type":"message","id":"msg_empty","role":"assistant","status":"completed","phase":"","content":[{"type":"output_text","text":"same","annotations":[]}]}`,
				`{"type":"message","id":"msg_future","role":"assistant","status":"completed","phase":"future_phase","content":[{"type":"output_text","text":"same","annotations":[]}]}`,
				`{"type":"message","id":"msg_added","role":"assistant","status":"completed","content":[{"type":"output_text","text":"same","annotations":[]}]}`,
			}
			requests := make(chan []byte, 2)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				requests <- body
				responsesPhaseOutput(w, stream, items, map[string]string{"msg_final": "commentary", "msg_added": "commentary"})
			}))
			defer server.Close()
			a := newTestResponsesClient(server, "test-model")
			opts := []agent.Option{agent.Stream(stream), openaiprovider.ResponsesNewParams(responses.ResponseNewParams{Store: openai.Bool(false)})}
			resp, err := a.RunText(t.Context(), "hello", opts...).Collect()
			if err != nil {
				t.Fatal(err)
			}
			<-requests
			want := map[string]string{"msg_comment": "commentary", "msg_final": "final_answer", "msg_future": "future_phase"}
			if stream {
				want["msg_added"] = "commentary"
			}
			if len(resp.Messages) != len(items) {
				t.Fatalf("messages = %d, want %d", len(resp.Messages), len(items))
			}
			if _, ok := resp.AdditionalProperties["phase"]; ok {
				t.Error("phase leaked to response metadata")
			}
			assertMessagePhase := func(msg *message.Message) {
				t.Helper()
				phase, present := msg.AdditionalProperties["phase"]
				expected, expectedPresent := want[msg.ID]
				if !expectedPresent {
					if present {
						t.Errorf("message %s unexpectedly has phase metadata %#v", msg.ID, phase)
					}
					return
				}
				if !present {
					t.Errorf("message %s is missing phase metadata", msg.ID)
					return
				}
				actual, ok := phase.(string)
				if !ok {
					t.Errorf("message %s phase has type %T, want string", msg.ID, phase)
					return
				}
				if actual != expected {
					t.Errorf("message %s phase = %q, want %q", msg.ID, actual, expected)
				}
			}
			for _, msg := range resp.Messages {
				assertMessagePhase(msg)
			}
			var assembled agent.Response
			for _, update := range resp.ToUpdates() {
				assembled.Update(update)
			}
			data, err := json.Marshal(assembled.Messages)
			if err != nil {
				t.Fatal(err)
			}
			var history []*message.Message
			if err := json.Unmarshal(data, &history); err != nil {
				t.Fatal(err)
			}
			for _, msg := range history {
				if msg.RawRepresentation != nil {
					t.Fatal("serialized history retained raw representation")
				}
				assertMessagePhase(msg)
			}
			history = append(history, message.NewText("later"))
			before, _ := json.Marshal(history)
			if _, err := a.Run(t.Context(), history, opts...).Collect(); err != nil {
				t.Fatal(err)
			}
			after, _ := json.Marshal(history)
			if string(before) != string(after) {
				t.Error("replay mutated caller history")
			}
			var request struct {
				Input []map[string]any `json:"input"`
			}
			if err := json.Unmarshal(<-requests, &request); err != nil {
				t.Fatal(err)
			}
			if len(request.Input) != len(items)+1 {
				t.Fatalf("input = %#v", request.Input)
			}
			for i, item := range request.Input {
				id, _ := item["id"].(string)
				phase, present := item["phase"]
				if expected := want[id]; expected != "" {
					if phase != expected {
						t.Errorf("input %s phase = %#v, want %q", id, phase, expected)
					}
				} else if present {
					t.Errorf("unexpected phase on input %d: %#v", i, item)
				}
				if i < len(items) {
					content, _ := json.Marshal(item["content"])
					responsesBodyEqual(t, string(content), `[{"type":"output_text","text":"same","annotations":[]}]`)
				}
			}
		})
	}
}

func TestResponsesAssistantPhaseNativeToolContinuation(t *testing.T) {
	for _, stream := range []bool{false, true} {
		name := "nonstreaming"
		if stream {
			name = "streaming"
		}
		t.Run(name, func(t *testing.T) {
			const commentary = `{"type":"message","id":"msg_comment","role":"assistant","status":"completed","phase":"commentary","content":[{"type":"output_text","text":"same","annotations":[]}]}`
			const reasoning = `{"type":"reasoning","id":"rs_phase","encrypted_content":"opaque+/=","summary":[]}`
			const call = `{"type":"function_call","id":"fc_phase","call_id":"call_phase","name":"lookup","arguments":"{}"}`
			const final = `{"type":"message","id":"msg_final","role":"assistant","status":"completed","phase":"final_answer","content":[{"type":"output_text","text":"same","annotations":[]}]}`
			var calls, toolCalls atomic.Int32
			requests := make(chan []byte, 3)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				requests <- body
				if calls.Add(1) == 1 {
					responsesPhaseOutput(w, stream, []string{commentary, reasoning, call}, nil)
				} else {
					responsesPhaseOutput(w, stream, []string{final}, nil)
				}
			}))
			defer server.Close()
			a := openaiprovider.NewResponsesAgent(openai.NewClient(option.WithBaseURL(server.URL), option.WithAPIKey("test")), openaiprovider.AgentConfig{
				Model: "test-model", Config: agent.Config{Tools: []tool.Tool{functool.MustNew(functool.Config{Name: "lookup"},
					func(context.Context, struct{}) (string, error) { toolCalls.Add(1); return "found", nil })}},
			})
			session, err := a.CreateSession(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			opts := []agent.Option{agent.Stream(stream), agent.WithSession(session), openaiprovider.ResponsesNewParams(responses.ResponseNewParams{Store: openai.Bool(false)})}
			if _, err := a.RunText(t.Context(), "lookup", opts...).Collect(); err != nil {
				t.Fatal(err)
			}
			if calls.Load() != 2 || toolCalls.Load() != 1 {
				t.Fatalf("requests = %d, tool calls = %d", calls.Load(), toolCalls.Load())
			}
			<-requests
			assertInput := func(body []byte, later bool) {
				t.Helper()
				var request struct {
					Input              json.RawMessage `json:"input"`
					Store              bool            `json:"store"`
					PreviousResponseID string          `json:"previous_response_id"`
				}
				if err := json.Unmarshal(body, &request); err != nil {
					t.Fatal(err)
				}
				if request.Store || request.PreviousResponseID != "" {
					t.Error("stateless request unexpectedly uses server history")
				}
				want := `[{"type":"message","role":"user","content":[{"type":"input_text","text":"lookup"}]},` + commentary + `,` + reasoning + `,{"type":"function_call","call_id":"call_phase","name":"lookup","arguments":"{}"},{"type":"function_call_output","call_id":"call_phase","output":"found"}`
				if later {
					want += `,` + final + `,{"type":"message","role":"user","content":[{"type":"input_text","text":"later"}]}`
				}
				responsesBodyEqual(t, string(request.Input), want+`]`)
			}
			assertInput(<-requests, false)
			if _, err := a.RunText(t.Context(), "later", opts...).Collect(); err != nil {
				t.Fatal(err)
			}
			assertInput(<-requests, true)
		})
	}
}
