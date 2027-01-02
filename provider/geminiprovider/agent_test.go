// Copyright (c) Microsoft. All rights reserved.

package geminiprovider_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/microsoft/agent-framework-go/agent"
	"github.com/microsoft/agent-framework-go/agent/harness/toolautocall"
	"github.com/microsoft/agent-framework-go/message"
	"github.com/microsoft/agent-framework-go/provider/geminiprovider"
	"github.com/microsoft/agent-framework-go/tool"
	"github.com/microsoft/agent-framework-go/tool/functool"
	"github.com/microsoft/agent-framework-go/tool/hostedtool"
	"google.golang.org/genai"
)

const testModel = "gemini-test"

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
				FunctionDeclarations []struct {
					Name string `json:"name"`
				} `json:"functionDeclarations"`
			} `json:"tools"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		var names []string
		for _, wireTool := range body.Tools {
			for _, declaration := range wireTool.FunctionDeclarations {
				names = append(names, declaration.Name)
			}
		}
		requests <- names
		w.Header().Set("Content-Type", "application/json")
		if _, err := io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"frontend-call","name":"frontend","args":{}}}]},"finishReason":"STOP"}]}`); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	client, err := genai.NewClient(t.Context(), &genai.ClientConfig{
		Backend:     genai.BackendGeminiAPI,
		APIKey:      "test",
		HTTPOptions: genai.HTTPOptions{BaseURL: server.URL},
	})
	if err != nil {
		t.Fatal(err)
	}
	a := geminiprovider.NewAgent(client, geminiprovider.AgentConfig{Model: testModel})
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
			_, _ = io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"call_1","name":"lookup","args":{}}}]},"finishReason":"STOP"}]}`)
		} else {
			_, _ = io.WriteString(w, minimalTextResponse("done"))
		}
	}))
	defer server.Close()
	client, err := genai.NewClient(t.Context(), &genai.ClientConfig{
		Backend:     genai.BackendGeminiAPI,
		APIKey:      "test",
		HTTPOptions: genai.HTTPOptions{BaseURL: server.URL},
	})
	if err != nil {
		t.Fatal(err)
	}
	a := geminiprovider.NewAgent(client, geminiprovider.AgentConfig{Model: testModel})
	session, err := a.CreateSession(t.Context(), agent.WithServiceID("thread-1"))
	if err != nil {
		t.Fatal(err)
	}
	fn := functool.MustNew(functool.Config{Name: "lookup"}, func(context.Context, struct{}) (string, error) { return "found", nil })
	_, err = a.RunText(t.Context(), "lookup order", agent.WithSession(session), agent.WithTool(fn)).Collect()
	if err == nil || !strings.Contains(err.Error(), "did not return a valid conversation ID") {
		t.Fatalf("error = %v, want missing conversation ID", err)
	}
	if len(requests) != 2 {
		t.Fatalf("requests = %d, want 2", len(requests))
	}
	<-requests
	var followup struct {
		Contents []struct {
			Role  string `json:"role"`
			Parts []struct {
				FunctionCall *struct {
					ID string `json:"id"`
				} `json:"functionCall"`
				FunctionResponse *struct {
					ID string `json:"id"`
				} `json:"functionResponse"`
			} `json:"parts"`
		} `json:"contents"`
	}
	if err := json.Unmarshal(<-requests, &followup); err != nil {
		t.Fatal(err)
	}
	roles := make([]string, len(followup.Contents))
	for i, content := range followup.Contents {
		roles[i] = content.Role
	}
	if !slices.Equal(roles, []string{"user", "model", "user"}) ||
		len(followup.Contents[1].Parts) != 1 || followup.Contents[1].Parts[0].FunctionCall == nil || followup.Contents[1].Parts[0].FunctionCall.ID != "call_1" ||
		len(followup.Contents[2].Parts) != 1 || followup.Contents[2].Parts[0].FunctionResponse == nil || followup.Contents[2].Parts[0].FunctionResponse.ID != "call_1" {
		t.Fatalf("stateless follow-up omitted the user/call/result exchange: %+v", followup.Contents)
	}
	if session.ServiceID() != "thread-1" {
		t.Errorf("failed run changed session ID to %q", session.ServiceID())
	}
}

func TestNewAgent_PanicsWithNilClient(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("expected panic")
		}
	}()
	geminiprovider.NewAgent(nil, geminiprovider.AgentConfig{})
}

func TestNewAgent_UsesCanonicalProviderName(t *testing.T) {
	client, err := genai.NewClient(t.Context(), &genai.ClientConfig{
		Backend: genai.BackendGeminiAPI,
		APIKey:  "test",
	})
	if err != nil {
		t.Fatalf("genai.NewClient: %v", err)
	}
	a := geminiprovider.NewAgent(client, geminiprovider.AgentConfig{})

	if got := a.ProviderName(); got != "gcp.gemini" {
		t.Errorf("ProviderName() = %q, want %q", got, "gcp.gemini")
	}
}

func TestAgent_UnsupportedMessageRoleReturnsError(t *testing.T) {
	client, err := genai.NewClient(t.Context(), &genai.ClientConfig{
		Backend: genai.BackendGeminiAPI,
		APIKey:  "test",
	})
	if err != nil {
		t.Fatalf("genai.NewClient: %v", err)
	}
	a := geminiprovider.NewAgent(client, geminiprovider.AgentConfig{
		Model: testModel,
	})
	_, err = a.Run(t.Context(), []*message.Message{{Role: message.Role("custom")}}).Collect()
	if err == nil || !strings.Contains(err.Error(), "unsupported message role") {
		t.Fatalf("Run() error = %v, want unsupported message role", err)
	}
}

func newTestClient(t *testing.T, server *httptest.Server) *agent.Agent {
	t.Helper()
	client, err := genai.NewClient(t.Context(), &genai.ClientConfig{
		Backend: genai.BackendGeminiAPI,
		APIKey:  "test",
		HTTPOptions: genai.HTTPOptions{
			BaseURL: server.URL,
		},
	})
	if err != nil {
		t.Fatalf("genai.NewClient: %v", err)
	}
	return geminiprovider.NewAgent(client, geminiprovider.AgentConfig{
		Model: testModel,
		ToolAutoCall: &toolautocall.Config{
			MaximumIterationsPerRequest: new(0),
		},
	})
}

// captureAndRespond returns a handler that saves the request body to bodyCh and
// writes responseBody as the HTTP response.
func captureAndRespond(t *testing.T, bodyCh chan<- []byte, contentType, responseBody string) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		bodyCh <- body
		w.Header().Set("Content-Type", contentType)
		_, _ = io.WriteString(w, responseBody)
	}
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

// minimalTextResponse returns a non-streaming Gemini generateContent JSON
// response whose single text part contains text.
func minimalTextResponse(text string) string {
	resp := map[string]any{
		"candidates": []any{
			map[string]any{
				"content": map[string]any{
					"role":  "model",
					"parts": []any{map[string]any{"text": text}},
				},
				"finishReason": "STOP",
			},
		},
		"usageMetadata": map[string]any{
			"promptTokenCount":     10,
			"candidatesTokenCount": 5,
			"totalTokenCount":      15,
		},
	}
	b, _ := json.Marshal(resp)
	return string(b)
}

// minimalStreamingResponse returns an SSE stream that delivers text across two
// chunks, with usage metadata in the final chunk.
func minimalStreamingResponse(text string) string {
	chunk := func(m map[string]any) string {
		b, _ := json.Marshal(m)
		return "data:" + string(b) + "\n\n"
	}
	return chunk(map[string]any{
		"candidates": []any{
			map[string]any{
				"content": map[string]any{
					"role":  "model",
					"parts": []any{map[string]any{"text": text}},
				},
			},
		},
	}) + chunk(map[string]any{
		"usageMetadata": map[string]any{
			"promptTokenCount":     10,
			"candidatesTokenCount": 5,
			"totalTokenCount":      15,
		},
	})
}

// TestBasicText_NonStreaming verifies that a simple user message results in the
// assistant's text content being returned.
func TestBasicText_NonStreaming(t *testing.T) {
	const wantText = "Hello, world!"
	server := httptest.NewServer(captureAndRespond(t, make(chan []byte, 1), "application/json", minimalTextResponse(wantText)))
	defer server.Close()

	a := newTestClient(t, server)

	resp, err := a.RunText(t.Context(), "hi").Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := resp.String(); got != wantText {
		t.Errorf("response text = %q, want %q", got, wantText)
	}
}

// TestBasicText_Streaming verifies that streaming reassembles text chunks into
// the final response text.
func TestBasicText_Streaming(t *testing.T) {
	const wantText = "Hello!"
	server := httptest.NewServer(captureAndRespond(t, make(chan []byte, 1), "text/event-stream", minimalStreamingResponse(wantText)))
	defer server.Close()

	a := newTestClient(t, server)

	resp, err := a.RunText(t.Context(), "hi", agent.Stream(true)).Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := resp.String(); got != wantText {
		t.Errorf("response text = %q, want %q", got, wantText)
	}
}

func TestGoogleSearchGrounding_NonStreaming(t *testing.T) {
	response := map[string]any{
		"candidates": []any{map[string]any{
			"content":      map[string]any{"role": "model", "parts": []any{map[string]any{"text": "grounded"}}},
			"finishReason": "STOP",
			"groundingMetadata": map[string]any{
				"webSearchQueries": []string{"first query", "second query"},
				"groundingChunks": []any{
					map[string]any{"web": map[string]any{"uri": "https://example.com/source", "title": "Example"}},
				},
			},
		}},
	}
	body, _ := json.Marshal(response)
	server := httptest.NewServer(captureAndRespond(t, make(chan []byte, 1), "application/json", string(body)))
	defer server.Close()

	resp, err := newTestClient(t, server).RunText(t.Context(), "search", agent.WithTool(&hostedtool.WebSearch{})).Collect()
	if err != nil {
		t.Fatal(err)
	}

	call, result := webSearchContents(resp)
	if call == nil || call.CallID == "" || !slices.Equal(call.Queries, []string{"first query", "second query"}) || call.RawRepresentation == nil {
		t.Fatalf("call = %#v", call)
	}
	if result == nil || result.CallID != call.CallID || len(result.Outputs) != 1 || result.RawRepresentation != nil {
		t.Fatalf("result = %#v", result)
	}
	source, ok := result.Outputs[0].(*message.URIContent)
	if !ok || source.URI != "https://example.com/source" || source.MediaType != "application/octet-stream" || source.AdditionalProperties["title"] != "Example" {
		t.Fatalf("source = %#v", result.Outputs[0])
	}
}

func TestCitationMetadataAnnotatesFirstTextContent(t *testing.T) {
	response := map[string]any{
		"candidates": []any{map[string]any{
			"content": map[string]any{"role": "model", "parts": []any{map[string]any{"text": "A cited response"}}},
			"citationMetadata": map[string]any{
				"citationSources": []any{map[string]any{
					"startIndex": 2,
					"endIndex":   7,
					"title":      "Example",
					"uri":        "https://example.com/article",
				}},
			},
		}},
	}
	body, _ := json.Marshal(response)
	server := httptest.NewServer(captureAndRespond(t, make(chan []byte, 1), "application/json", string(body)))
	defer server.Close()

	resp, err := newTestClient(t, server).RunText(t.Context(), "cite").Collect()
	if err != nil {
		t.Fatal(err)
	}

	var text *message.TextContent
	for content := range resp.Contents() {
		if candidate, ok := content.(*message.TextContent); ok {
			text = candidate
			break
		}
	}
	if text == nil || len(text.Annotations) != 1 {
		t.Fatalf("text content = %#v", text)
	}
	citation, ok := text.Annotations[0].(*message.CitationAnnotation)
	if !ok || citation.Title != "Example" || citation.URL != "https://example.com/article" || len(citation.AnnotatedRegions) != 1 {
		t.Fatalf("citation = %#v", text.Annotations[0])
	}
	span, ok := citation.AnnotatedRegions[0].(*message.TextSpanAnnotatedRegion)
	if !ok || span.StartIndex == nil || *span.StartIndex != 2 || span.EndIndex == nil || *span.EndIndex != 7 {
		t.Fatalf("annotated region = %#v", citation.AnnotatedRegions[0])
	}
}

func TestGoogleSearchGrounding_StreamingProcessesEachMetadataChunk(t *testing.T) {
	chunk := func(queries []string, sources ...string) string {
		chunks := make([]any, len(sources))
		for i, source := range sources {
			chunks[i] = map[string]any{"web": map[string]any{"uri": source}}
		}
		body, _ := json.Marshal(map[string]any{
			"candidates": []any{map[string]any{
				"content": map[string]any{"role": "model", "parts": []any{map[string]any{"text": "grounded"}}},
				"groundingMetadata": map[string]any{
					"webSearchQueries": queries,
					"groundingChunks":  chunks,
				},
			}},
		})
		return "data:" + string(body) + "\n\n"
	}
	stream := chunk([]string{"first"}, "https://example.com/first") +
		chunk([]string{"first", "second"}, "https://example.com/first", "https://example.com/second")
	server := httptest.NewServer(captureAndRespond(t, make(chan []byte, 1), "text/event-stream", stream))
	defer server.Close()

	resp, err := newTestClient(t, server).RunText(t.Context(), "search", agent.Stream(true), agent.WithTool(&hostedtool.WebSearch{})).Collect()
	if err != nil {
		t.Fatal(err)
	}

	call, result := webSearchContents(resp)
	if call == nil || !slices.Equal(call.Queries, []string{"first", "second"}) {
		t.Fatalf("call = %#v", call)
	}
	if result == nil || result.CallID != call.CallID || len(result.Outputs) != 2 {
		t.Fatalf("result = %#v", result)
	}
	var callCount, resultCount int
	for content := range resp.Contents() {
		switch content.(type) {
		case *message.WebSearchToolCallContent:
			callCount++
		case *message.WebSearchToolResultContent:
			resultCount++
		}
	}
	if callCount != 2 || resultCount != 2 {
		t.Fatalf("web search content counts = call:%d result:%d", callCount, resultCount)
	}
}

func webSearchContents(resp *agent.Response) (*message.WebSearchToolCallContent, *message.WebSearchToolResultContent) {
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
	return call, result
}

// TestStructuredOutput_NonStreaming verifies that passing agent.WithStructuredOutput
// causes the provider to:
//  1. Send generationConfig with responseMimeType "application/json" and a
//     responseJsonSchema derived from the Go type.
//  2. Unmarshal the returned JSON text into the provided struct.
func TestStructuredOutput_NonStreaming(t *testing.T) {
	const payload = `{"name":"Alice","age":30}`

	bodyCh := make(chan []byte, 1)
	server := httptest.NewServer(captureAndRespond(t, bodyCh, "application/json", minimalTextResponse(payload)))
	defer server.Close()

	a := newTestClient(t, server)

	var out testOutput
	for _, err := range a.RunText(t.Context(), "get user", agent.WithStructuredOutput(&out)) {
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}

	assertStructuredOutputRequest(t, <-bodyCh)

	if out.Name != "Alice" {
		t.Errorf("out.Name = %q, want %q", out.Name, "Alice")
	}
	if out.Age != 30 {
		t.Errorf("out.Age = %d, want 30", out.Age)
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
				contentType := "application/json"
				responseBody := minimalTextResponse(tc.payload)
				if streaming {
					contentType = "text/event-stream"
					responseBody = minimalStreamingResponse(tc.payload)
				}
				server := httptest.NewServer(captureAndRespond(t, bodyCh, contentType, responseBody))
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
					GenerationConfig struct {
						ResponseJsonSchema struct {
							Type                 string                     `json:"type"`
							Properties           map[string]json.RawMessage `json:"properties"`
							Required             []string                   `json:"required"`
							AdditionalProperties *bool                      `json:"additionalProperties"`
						} `json:"responseJsonSchema"`
					} `json:"generationConfig"`
				}
				if err := json.Unmarshal(<-bodyCh, &request); err != nil {
					t.Fatal(err)
				}
				schema := request.GenerationConfig.ResponseJsonSchema
				if schema.Type != "object" || schema.AdditionalProperties == nil || *schema.AdditionalProperties ||
					!slices.Equal(schema.Required, []string{"data"}) {
					t.Fatalf("wire schema = %+v, want closed object with required data", schema)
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
	server := httptest.NewServer(captureAndRespond(t, bodyCh, "text/event-stream", minimalStreamingResponse(payload)))
	defer server.Close()

	a := newTestClient(t, server)

	var out testOutput
	for _, err := range a.RunText(t.Context(), "get user", agent.WithStructuredOutput(&out), agent.Stream(true)) {
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}

	assertStructuredOutputRequest(t, <-bodyCh)

	if out.Name != "Bob" {
		t.Errorf("out.Name = %q, want %q", out.Name, "Bob")
	}
	if out.Age != 25 {
		t.Errorf("out.Age = %d, want 25", out.Age)
	}
}

// assertStructuredOutputRequest checks that the captured request body has a
// generationConfig with responseMimeType "application/json" and a non-nil
// responseJsonSchema.
func assertStructuredOutputRequest(t *testing.T, body []byte) {
	t.Helper()
	var req map[string]any
	if err := json.Unmarshal(body, &req); err != nil {
		t.Fatalf("unmarshal request body: %v", err)
	}

	mime, ok := nestedKey(req, "generationConfig", "responseMimeType")
	if !ok {
		t.Error("request missing generationConfig.responseMimeType")
	} else if mime != "application/json" {
		t.Errorf("generationConfig.responseMimeType = %q, want \"application/json\"", mime)
	}

	schema, ok := nestedKey(req, "generationConfig", "responseJsonSchema")
	if !ok {
		t.Error("request missing generationConfig.responseJsonSchema")
	} else if schema == nil {
		t.Error("generationConfig.responseJsonSchema is nil, want non-nil schema")
	}
}

// TestSystemInstruction verifies that a system-role message is sent as the
// systemInstruction field rather than in the contents array.
func TestSystemInstruction(t *testing.T) {
	bodyCh := make(chan []byte, 1)
	server := httptest.NewServer(captureAndRespond(t, bodyCh, "application/json", minimalTextResponse("ok")))
	defer server.Close()

	a := newTestClient(t, server)

	messages := []*message.Message{
		{Role: message.RoleSystem, Contents: []message.Content{&message.TextContent{Text: "You are helpful."}}},
		{Role: message.RoleUser, Contents: []message.Content{&message.TextContent{Text: "hi"}}},
	}
	_, err := a.Run(t.Context(), messages).Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var req map[string]any
	if err := json.Unmarshal(<-bodyCh, &req); err != nil {
		t.Fatalf("unmarshal request body: %v", err)
	}
	// System message must appear as systemInstruction, not in contents.
	si, hasSI := nestedKey(req, "systemInstruction", "parts")
	if !hasSI {
		t.Error("request missing systemInstruction.parts")
	} else {
		parts, _ := si.([]any)
		if len(parts) == 0 {
			t.Error("systemInstruction.parts is empty")
		} else if firstPart, ok := parts[0].(map[string]any); !ok {
			t.Errorf("systemInstruction.parts[0] is not a JSON object, got %T", parts[0])
		} else if text, _ := nestedKey(firstPart, "text"); text != "You are helpful." {
			t.Errorf("systemInstruction.parts[0].text = %q, want %q", text, "You are helpful.")
		}
	}
	contents, _ := req["contents"].([]any)
	for _, c := range contents {
		cm, _ := c.(map[string]any)
		if role, _ := cm["role"].(string); role == "system" {
			t.Error("system message must not appear in contents array")
		}
	}
}

func TestConfigInstructions(t *testing.T) {
	bodyCh := make(chan []byte, 1)
	server := httptest.NewServer(captureAndRespond(t, bodyCh, "application/json", minimalTextResponse("ok")))
	defer server.Close()

	client, err := genai.NewClient(t.Context(), &genai.ClientConfig{
		Backend: genai.BackendGeminiAPI,
		APIKey:  "test",
		HTTPOptions: genai.HTTPOptions{
			BaseURL: server.URL,
		},
	})
	if err != nil {
		t.Fatalf("genai.NewClient: %v", err)
	}
	a := geminiprovider.NewAgent(client, geminiprovider.AgentConfig{
		Model:        testModel,
		Instructions: "You are helpful.",
	})

	_, err = a.RunText(t.Context(), "hi").Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var req map[string]any
	if err := json.Unmarshal(<-bodyCh, &req); err != nil {
		t.Fatalf("unmarshal request body: %v", err)
	}
	si, hasSI := nestedKey(req, "systemInstruction", "parts")
	if !hasSI {
		t.Fatal("request missing systemInstruction.parts")
	}
	parts, _ := si.([]any)
	if len(parts) != 1 {
		t.Fatalf("systemInstruction.parts length = %d, want 1", len(parts))
	}
	firstPart, _ := parts[0].(map[string]any)
	if text, _ := nestedKey(firstPart, "text"); text != "You are helpful." {
		t.Fatalf("systemInstruction text = %q, want %q", text, "You are helpful.")
	}
	contents, _ := req["contents"].([]any)
	if len(contents) != 1 {
		t.Fatalf("contents length = %d, want 1", len(contents))
	}
}

// TestToolCall_NonStreaming verifies that tool definitions are sent in the
// request and that a functionCall part in the response is translated into a
// FunctionCallContent.
func TestToolCall_NonStreaming(t *testing.T) {
	weatherTool := functool.MustNew(functool.Config{
		Name:        "get_weather",
		Description: "Get the weather for a city.",
	}, func(_ context.Context, args struct{ City string }) (string, error) {
		return "sunny", nil
	})

	funcCallResp := map[string]any{
		"candidates": []any{
			map[string]any{
				"content": map[string]any{
					"role": "model",
					"parts": []any{
						map[string]any{
							"functionCall": map[string]any{
								"id":   "call_abc123",
								"name": "get_weather",
								"args": map[string]any{"City": "Seattle"},
							},
						},
					},
				},
				"finishReason": "STOP",
			},
		},
	}
	respBody, _ := json.Marshal(funcCallResp)

	bodyCh := make(chan []byte, 1)
	server := httptest.NewServer(captureAndRespond(t, bodyCh, "application/json", string(respBody)))
	defer server.Close()

	a := newTestClient(t, server)

	resp, err := a.RunText(t.Context(), "what's the weather?", agent.WithTool(weatherTool)).Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Verify tools were included in the request with the correct declaration.
	var req map[string]any
	if err := json.Unmarshal(<-bodyCh, &req); err != nil {
		t.Fatalf("unmarshal request body: %v", err)
	}
	// Gemini API key is "tools" → array of Tool objects
	toolsAny, ok := req["tools"].([]any)
	if !ok || len(toolsAny) == 0 {
		t.Fatal("request missing tools or tools is not an array")
	}
	firstTool, ok := toolsAny[0].(map[string]any)
	if !ok {
		t.Fatal("tools[0] is not an object")
	}
	decls, ok := firstTool["functionDeclarations"].([]any)
	if !ok || len(decls) == 0 {
		t.Fatal("tools[0].functionDeclarations is missing, not an array, or empty")
	}
	decl, ok := decls[0].(map[string]any)
	if !ok {
		t.Fatal("tools[0].functionDeclarations[0] is not an object")
	}
	if name, _ := decl["name"].(string); name != "get_weather" {
		t.Errorf("tools[0].functionDeclarations[0].name = %q, want %q", name, "get_weather")
	}
	responseSchema, ok := decl["responseJsonSchema"].(map[string]any)
	if !ok {
		t.Fatalf("tools[0].functionDeclarations[0].responseJsonSchema = %T, want object", decl["responseJsonSchema"])
	}
	if responseType, _ := responseSchema["type"].(string); responseType != "string" {
		t.Errorf("responseJsonSchema.type = %q, want %q", responseType, "string")
	}

	// Verify the response contains a FunctionCallContent.
	var gotFuncCall *message.FunctionCallContent
	for _, msg := range resp.Messages {
		for _, c := range msg.Contents {
			if fc, ok := c.(*message.FunctionCallContent); ok {
				gotFuncCall = fc
			}
		}
	}
	if gotFuncCall == nil {
		t.Fatal("expected FunctionCallContent in response, got none")
	}
	if gotFuncCall.Name != "get_weather" {
		t.Errorf("FunctionCallContent.Name = %q, want %q", gotFuncCall.Name, "get_weather")
	}
	if gotFuncCall.CallID != "call_abc123" {
		t.Errorf("FunctionCallContent.CallID = %q, want %q", gotFuncCall.CallID, "call_abc123")
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(gotFuncCall.Arguments), &args); err != nil {
		t.Fatalf("unmarshal arguments: %v", err)
	}
	if args["City"] != "Seattle" {
		t.Errorf("arguments[\"City\"] = %v, want \"Seattle\"", args["City"])
	}
}

// TestUsageContent verifies that usageMetadata from the response is translated
// into a UsageContent with the correct token counts.
func TestUsageContent(t *testing.T) {
	server := httptest.NewServer(captureAndRespond(t, make(chan []byte, 1), "application/json", minimalTextResponse("hi")))
	defer server.Close()

	a := newTestClient(t, server)

	resp, err := a.RunText(t.Context(), "hello").Collect()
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
		t.Fatal("expected UsageContent in response, got none")
	}
	if usage.Details.InputTokenCount != 10 {
		t.Errorf("InputTokenCount = %d, want 10", usage.Details.InputTokenCount)
	}
	if usage.Details.OutputTokenCount != 5 {
		t.Errorf("OutputTokenCount = %d, want 5", usage.Details.OutputTokenCount)
	}
	if usage.Details.TotalTokenCount != 15 {
		t.Errorf("TotalTokenCount = %d, want 15", usage.Details.TotalTokenCount)
	}
}

// TestUsageContent_ReasoningTokens verifies that Gemini's thoughtsTokenCount is
// surfaced as ReasoningTokenCount, mirroring the OpenAI providers, instead of
// being dropped from usage accounting. thoughtsTokenCount is a separate bucket
// from candidatesTokenCount within totalTokenCount, so omitting it leaves the
// usage record internally inconsistent for thinking models.
func TestUsageContent_ReasoningTokens(t *testing.T) {
	resp := map[string]any{
		"candidates": []any{
			map[string]any{
				"content": map[string]any{
					"role":  "model",
					"parts": []any{map[string]any{"text": "hi"}},
				},
				"finishReason": "STOP",
			},
		},
		"usageMetadata": map[string]any{
			"promptTokenCount":        10,
			"candidatesTokenCount":    5,
			"thoughtsTokenCount":      8,
			"toolUsePromptTokenCount": 3,
			"totalTokenCount":         26,
		},
	}
	body, _ := json.Marshal(resp)

	server := httptest.NewServer(captureAndRespond(t, make(chan []byte, 1), "application/json", string(body)))
	defer server.Close()

	a := newTestClient(t, server)

	out, err := a.RunText(t.Context(), "hello").Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var usage *message.UsageContent
	for _, msg := range out.Messages {
		for _, c := range msg.Contents {
			if uc, ok := c.(*message.UsageContent); ok {
				usage = uc
			}
		}
	}
	if usage == nil {
		t.Fatal("expected UsageContent in response, got none")
	}
	if usage.Details.ReasoningTokenCount != 8 {
		t.Errorf("ReasoningTokenCount = %d, want 8", usage.Details.ReasoningTokenCount)
	}
	if usage.Details.OutputTokenCount != 5 {
		t.Errorf("OutputTokenCount = %d, want 5", usage.Details.OutputTokenCount)
	}
	if usage.Details.TotalTokenCount != 26 {
		t.Errorf("TotalTokenCount = %d, want 26", usage.Details.TotalTokenCount)
	}
	if got := usage.Details.AdditionalCounts["ToolUsePromptTokenCount"]; got != 3 {
		t.Errorf("ToolUsePromptTokenCount = %d, want 3", got)
	}
}

// TestMultiTurnConversation verifies that multi-turn messages are sent to the
// API in the correct order with the correct roles.
func TestMultiTurnConversation(t *testing.T) {
	bodyCh := make(chan []byte, 1)
	server := httptest.NewServer(captureAndRespond(t, bodyCh, "application/json", minimalTextResponse("6")))
	defer server.Close()

	a := newTestClient(t, server)

	messages := []*message.Message{
		{Role: message.RoleUser, Contents: []message.Content{&message.TextContent{Text: "What is 2+2?"}}},
		{Role: message.RoleAssistant, Contents: []message.Content{&message.TextContent{Text: "4"}}},
		{Role: message.RoleUser, Contents: []message.Content{&message.TextContent{Text: "And what is 3+3?"}}},
	}
	resp, err := a.Run(t.Context(), messages).Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := resp.String(); got != "6" {
		t.Errorf("response text = %q, want %q", got, "6")
	}

	var req map[string]any
	if err := json.Unmarshal(<-bodyCh, &req); err != nil {
		t.Fatalf("unmarshal request body: %v", err)
	}
	contents, _ := req["contents"].([]any)
	if len(contents) != 3 {
		t.Fatalf("expected 3 contents, got %d", len(contents))
	}
	roles := make([]string, len(contents))
	for i, c := range contents {
		cm, _ := c.(map[string]any)
		roles[i], _ = cm["role"].(string)
	}
	wantRoles := []string{"user", "model", "user"}
	for i, want := range wantRoles {
		if roles[i] != want {
			t.Errorf("contents[%d].role = %q, want %q", i, roles[i], want)
		}
	}
}

// TestMultipleSystemMessages verifies that multiple system text parts are sent
// in systemInstruction.
func TestMultipleSystemMessages(t *testing.T) {
	bodyCh := make(chan []byte, 1)
	server := httptest.NewServer(captureAndRespond(t, bodyCh, "application/json", minimalTextResponse("ok")))
	defer server.Close()

	a := newTestClient(t, server)

	messages := []*message.Message{
		{Role: message.RoleSystem, Contents: []message.Content{
			&message.TextContent{Text: "You are helpful."},
			&message.TextContent{Text: "You are concise."},
		}},
		{Role: message.RoleUser, Contents: []message.Content{&message.TextContent{Text: "Tell me something"}}},
	}
	_, err := a.Run(t.Context(), messages).Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var req map[string]any
	if err := json.Unmarshal(<-bodyCh, &req); err != nil {
		t.Fatalf("unmarshal request body: %v", err)
	}
	si, ok := nestedKey(req, "systemInstruction", "parts")
	if !ok {
		t.Fatal("request missing systemInstruction.parts")
	}
	parts, _ := si.([]any)
	if len(parts) != 2 {
		t.Fatalf("systemInstruction.parts length = %d, want 2", len(parts))
	}
	for i, want := range []string{"You are helpful.", "You are concise."} {
		p, _ := parts[i].(map[string]any)
		if text, _ := p["text"].(string); text != want {
			t.Errorf("systemInstruction.parts[%d].text = %q, want %q", i, text, want)
		}
	}
}

// TestMultipleContentParts verifies that a user message with multiple text
// parts sends all parts in the request.
func TestMultipleContentParts(t *testing.T) {
	bodyCh := make(chan []byte, 1)
	server := httptest.NewServer(captureAndRespond(t, bodyCh, "application/json", minimalTextResponse("ok")))
	defer server.Close()

	a := newTestClient(t, server)

	messages := []*message.Message{
		{Role: message.RoleUser, Contents: []message.Content{
			&message.TextContent{Text: "First part."},
			&message.TextContent{Text: "Second part."},
		}},
	}
	_, err := a.Run(t.Context(), messages).Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var req map[string]any
	if err := json.Unmarshal(<-bodyCh, &req); err != nil {
		t.Fatalf("unmarshal request body: %v", err)
	}
	contents, _ := req["contents"].([]any)
	if len(contents) != 1 {
		t.Fatalf("expected 1 content, got %d", len(contents))
	}
	c0, _ := contents[0].(map[string]any)
	parts, _ := c0["parts"].([]any)
	if len(parts) != 2 {
		t.Fatalf("expected 2 parts, got %d", len(parts))
	}
	for i, want := range []string{"First part.", "Second part."} {
		p, _ := parts[i].(map[string]any)
		if text, _ := p["text"].(string); text != want {
			t.Errorf("parts[%d].text = %q, want %q", i, text, want)
		}
	}
}

// TestResponseWithMultipleTextParts verifies that multiple text parts in a
// response are all included in the output.
func TestResponseWithMultipleTextParts(t *testing.T) {
	resp := map[string]any{
		"candidates": []any{
			map[string]any{
				"content": map[string]any{
					"role": "model",
					"parts": []any{
						map[string]any{"text": "AI, or Artificial Intelligence, "},
						map[string]any{"text": "refers to machines that think."},
					},
				},
				"finishReason": "STOP",
			},
		},
		"usageMetadata": map[string]any{
			"promptTokenCount":     6,
			"candidatesTokenCount": 10,
			"totalTokenCount":      16,
		},
	}
	respBody, _ := json.Marshal(resp)

	server := httptest.NewServer(captureAndRespond(t, make(chan []byte, 1), "application/json", string(respBody)))
	defer server.Close()

	a := newTestClient(t, server)

	result, err := a.RunText(t.Context(), "Tell me about AI").Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	got := result.String()
	if got != "AI, or Artificial Intelligence, refers to machines that think." {
		t.Errorf("response text = %q, want combined text", got)
	}
}

// TestResponseWithMultipleCandidates_NonStreaming verifies that only the first
// candidate is used in non-streaming responses.
func TestResponseWithMultipleCandidates_NonStreaming(t *testing.T) {
	resp := map[string]any{
		"candidates": []any{
			map[string]any{
				"content": map[string]any{
					"role":  "model",
					"parts": []any{map[string]any{"text": "first candidate"}},
				},
				"finishReason": "STOP",
			},
			map[string]any{
				"content": map[string]any{
					"role":  "model",
					"parts": []any{map[string]any{"text": "second candidate"}},
				},
				"finishReason": "STOP",
			},
		},
	}
	respBody, _ := json.Marshal(resp)

	server := httptest.NewServer(captureAndRespond(t, make(chan []byte, 1), "application/json", string(respBody)))
	defer server.Close()

	a := newTestClient(t, server)

	result, err := a.RunText(t.Context(), "Pick one candidate").Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := result.String(); got != "first candidate" {
		t.Errorf("response text = %q, want %q", got, "first candidate")
	}
}

// TestFunctionResultMapping verifies that FunctionResultContent is correctly
// mapped back to the API with the function name resolved from the call ID.
func TestFunctionResultMapping(t *testing.T) {
	bodyCh := make(chan []byte, 1)
	server := httptest.NewServer(captureAndRespond(t, bodyCh, "application/json", minimalTextResponse("It's sunny!")))
	defer server.Close()

	a := newTestClient(t, server)

	messages := []*message.Message{
		{Role: message.RoleAssistant, Contents: []message.Content{
			&message.FunctionCallContent{
				CallID:    "call_123",
				Name:      "get_weather",
				Arguments: `{"location":"Seattle"}`,
			},
		}},
		{Role: message.RoleTool, Contents: []message.Content{
			&message.FunctionResultContent{
				CallID: "call_123",
				Result: "sunny",
			},
		}},
	}
	resp, err := a.Run(t.Context(), messages).Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := resp.String(); got != "It's sunny!" {
		t.Errorf("response text = %q, want %q", got, "It's sunny!")
	}

	var req map[string]any
	if err := json.Unmarshal(<-bodyCh, &req); err != nil {
		t.Fatalf("unmarshal request body: %v", err)
	}
	contents, _ := req["contents"].([]any)
	if len(contents) != 2 {
		t.Fatalf("expected 2 contents, got %d", len(contents))
	}

	// Second content should have a functionResponse with name resolved.
	c1, _ := contents[1].(map[string]any)
	parts, _ := c1["parts"].([]any)
	if len(parts) == 0 {
		t.Fatal("expected parts in function result content")
	}
	p0, _ := parts[0].(map[string]any)
	fr, _ := p0["functionResponse"].(map[string]any)
	if fr == nil {
		t.Fatal("expected functionResponse in part")
	}
	if name, _ := fr["name"].(string); name != "get_weather" {
		t.Errorf("functionResponse.name = %q, want %q", name, "get_weather")
	}
	if id, _ := fr["id"].(string); id != "call_123" {
		t.Errorf("functionResponse.id = %q, want %q", id, "call_123")
	}
}

// TestFunctionResultMissingCallID verifies that a FunctionResultContent with no
// matching function call returns an error.
func TestFunctionResultMissingCallID(t *testing.T) {
	server := httptest.NewServer(captureAndRespond(t, make(chan []byte, 1), "application/json", minimalTextResponse("ok")))
	defer server.Close()

	a := newTestClient(t, server)

	messages := []*message.Message{
		{Role: message.RoleTool, Contents: []message.Content{
			&message.FunctionResultContent{
				CallID: "unknown_call",
				Result: "value",
			},
		}},
	}
	_, err := a.Run(t.Context(), messages).Collect()
	if err == nil {
		t.Fatal("expected error for missing function name, got nil")
	}
}

// TestResponseWithEmptyThoughtPartOmitted verifies that a thought part carrying
// neither text nor a signature does not produce an empty TextReasoningContent.
func TestResponseWithEmptyThoughtPartOmitted(t *testing.T) {
	resp := map[string]any{
		"candidates": []any{
			map[string]any{
				"content": map[string]any{
					"role": "model",
					"parts": []any{
						map[string]any{"thought": true}, // empty thought: no text, no signature
						map[string]any{"text": "The answer is 42."},
					},
				},
				"finishReason": "STOP",
			},
		},
		"usageMetadata": map[string]any{"promptTokenCount": 10, "candidatesTokenCount": 15, "totalTokenCount": 25},
	}
	respBody, _ := json.Marshal(resp)

	server := httptest.NewServer(captureAndRespond(t, make(chan []byte, 1), "application/json", string(respBody)))
	defer server.Close()

	a := newTestClient(t, server)

	result, err := a.RunText(t.Context(), "hi").Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var foundText string
	for _, msg := range result.Messages {
		for _, c := range msg.Contents {
			switch content := c.(type) {
			case *message.TextReasoningContent:
				t.Errorf("expected no reasoning content for an empty thought part, got Text=%q ProtectedData=%q", content.Text, content.ProtectedData)
			case *message.TextContent:
				foundText += content.Text
			}
		}
	}
	// The normal (non-thought) text part must still be emitted; asserting it
	// guards against a regression that drops all parts rather than just the
	// empty thought.
	if foundText != "The answer is 42." {
		t.Errorf("text content = %q, want %q", foundText, "The answer is 42.")
	}
}

// TestResponseWithThinkingContent verifies that response parts with thought=true
// are translated into TextReasoningContent.
func TestResponseWithThinkingContent(t *testing.T) {
	resp := map[string]any{
		"candidates": []any{
			map[string]any{
				"content": map[string]any{
					"role": "model",
					"parts": []any{
						map[string]any{"thought": true, "text": "Let me think about this..."},
						map[string]any{"text": "The answer is 42."},
					},
				},
				"finishReason": "STOP",
			},
		},
		"usageMetadata": map[string]any{
			"promptTokenCount":     10,
			"candidatesTokenCount": 15,
			"totalTokenCount":      25,
		},
	}
	respBody, _ := json.Marshal(resp)

	server := httptest.NewServer(captureAndRespond(t, make(chan []byte, 1), "application/json", string(respBody)))
	defer server.Close()

	a := newTestClient(t, server)

	result, err := a.RunText(t.Context(), "What is the meaning of life?").Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var foundReasoning *message.TextReasoningContent
	var foundText *message.TextContent
	for _, msg := range result.Messages {
		for _, c := range msg.Contents {
			switch c := c.(type) {
			case *message.TextReasoningContent:
				foundReasoning = c
			case *message.TextContent:
				foundText = c
			}
		}
	}
	if foundReasoning == nil {
		t.Fatal("expected TextReasoningContent in response")
	}
	if foundReasoning.Text != "Let me think about this..." {
		t.Errorf("reasoning text = %q, want %q", foundReasoning.Text, "Let me think about this...")
	}
	if foundText == nil {
		t.Fatal("expected TextContent in response")
	}
	if foundText.Text != "The answer is 42." {
		t.Errorf("text = %q, want %q", foundText.Text, "The answer is 42.")
	}
}

// TestResponseWithThoughtSignature verifies that thought signatures in response
// parts are encoded as base64 in TextReasoningContent.ProtectedData.
func TestResponseWithThoughtSignature(t *testing.T) {
	const wantProtectedData = "dGhpbmtpbmcgc2lnbmF0dXJlIGRhdGE="
	resp := map[string]any{
		"candidates": []any{
			map[string]any{
				"content": map[string]any{
					"role": "model",
					"parts": []any{
						map[string]any{"thought": true, "thoughtSignature": "dGhpbmtpbmcgc2lnbmF0dXJlIGRhdGE="},
						map[string]any{"text": "7^3 = 343"},
					},
				},
				"finishReason": "STOP",
			},
		},
		"usageMetadata": map[string]any{
			"promptTokenCount":     8,
			"candidatesTokenCount": 15,
			"totalTokenCount":      23,
		},
	}
	respBody, _ := json.Marshal(resp)

	server := httptest.NewServer(captureAndRespond(t, make(chan []byte, 1), "application/json", string(respBody)))
	defer server.Close()

	a := newTestClient(t, server)

	result, err := a.RunText(t.Context(), "Solve 7^3").Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var foundReasoning *message.TextReasoningContent
	for _, msg := range result.Messages {
		for _, c := range msg.Contents {
			if rc, ok := c.(*message.TextReasoningContent); ok {
				foundReasoning = rc
			}
		}
	}
	if foundReasoning == nil {
		t.Fatal("expected TextReasoningContent in response")
	}
	if foundReasoning.ProtectedData != wantProtectedData {
		t.Errorf("reasoning ProtectedData = %q, want %q", foundReasoning.ProtectedData, wantProtectedData)
	}
}

// TestResponseWithFunctionCallThoughtSignature verifies that a thought signature
// carried on the same part as a function call (Gemini 3 behavior) is captured as
// a TextReasoningContent emitted immediately before the FunctionCallContent, so
// it can be replayed on the next turn.
func TestResponseWithFunctionCallThoughtSignature(t *testing.T) {
	const wantProtectedData = "dGhpbmtpbmcgc2lnbmF0dXJlIGRhdGE="
	resp := map[string]any{
		"candidates": []any{
			map[string]any{
				"content": map[string]any{
					"role": "model",
					"parts": []any{
						map[string]any{
							"thoughtSignature": wantProtectedData,
							"functionCall": map[string]any{
								"id":   "call-1",
								"name": "get_weather",
								"args": map[string]any{"city": "Paris"},
							},
						},
					},
				},
				"finishReason": "STOP",
			},
		},
		"usageMetadata": map[string]any{
			"promptTokenCount":     8,
			"candidatesTokenCount": 15,
			"totalTokenCount":      23,
		},
	}
	respBody, _ := json.Marshal(resp)

	server := httptest.NewServer(captureAndRespond(t, make(chan []byte, 1), "application/json", string(respBody)))
	defer server.Close()

	a := newTestClient(t, server)

	result, err := a.RunText(t.Context(), "What's the weather in Paris?").Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var contents []message.Content
	for _, msg := range result.Messages {
		contents = append(contents, msg.Contents...)
	}

	reasoningIdx, callIdx := -1, -1
	for i, c := range contents {
		switch cc := c.(type) {
		case *message.TextReasoningContent:
			reasoningIdx = i
			if cc.ProtectedData != wantProtectedData {
				t.Errorf("reasoning ProtectedData = %q, want %q", cc.ProtectedData, wantProtectedData)
			}
		case *message.FunctionCallContent:
			callIdx = i
		}
	}
	if reasoningIdx == -1 {
		t.Fatal("expected TextReasoningContent capturing the function-call thought signature")
	}
	if callIdx == -1 {
		t.Fatal("expected FunctionCallContent in response")
	}
	if reasoningIdx >= callIdx {
		t.Errorf("TextReasoningContent (index %d) must precede FunctionCallContent (index %d)", reasoningIdx, callIdx)
	}
}

// TestFunctionCallThoughtSignatureRoundTrip verifies that the model turn goes
// back with each thought signature on the part that carried it. Gemini 3 rejects
// a functionCall part that lost its signature.
func TestFunctionCallThoughtSignatureRoundTrip(t *testing.T) {
	const (
		thought       = `{"thought":true,"text":"I need the weather."}`
		signedThought = `{"thought":true,"text":"I need the weather.","thoughtSignature":"c2lnbmF0dXJlLUM="}`
		text          = `{"text":"Let me check."}`
		paris         = `{"functionCall":{"id":"call-1","name":"get_weather","args":{"city":"Paris"}}}`
		signedParis   = `{"thoughtSignature":"c2lnbmF0dXJlLUE=","functionCall":{"id":"call-1","name":"get_weather","args":{"city":"Paris"}}}`
		rome          = `{"functionCall":{"id":"call-2","name":"get_weather","args":{"city":"Rome"}}}`
		signedRome    = `{"thoughtSignature":"c2lnbmF0dXJlLUI=","functionCall":{"id":"call-2","name":"get_weather","args":{"city":"Rome"}}}`
	)
	for _, tt := range []struct {
		name  string
		parts []string
	}{
		{"single call", []string{signedParis}},
		{"parallel calls with one signature", []string{signedParis, rome}},
		{"parallel calls with two signatures", []string{signedParis, signedRome}},
		{"after thought summary", []string{thought, signedParis}},
		{"after signed thought", []string{signedThought, signedParis}},
		{"after text", []string{text, signedParis}},
		{"signature not on the call", []string{signedThought, text, paris}},
	} {
		for _, streaming := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/streaming=%t", tt.name, streaming), func(t *testing.T) {
				response := func(parts string) string {
					return fmt.Sprintf(`{"candidates":[{"content":{"role":"model","parts":[%s]}}]}`, parts)
				}
				contentType, body := "application/json", response(strings.Join(tt.parts, ","))
				if streaming {
					contentType, body = "text/event-stream", ""
					for _, part := range tt.parts {
						body += "data: " + response(part) + "\n\n"
					}
				}
				bodyCh := make(chan []byte, 2)
				server := httptest.NewServer(captureAndRespond(t, bodyCh, contentType, body))
				defer server.Close()

				a := newTestClient(t, server)
				session, err := a.CreateSession(t.Context())
				if err != nil {
					t.Fatalf("CreateSession: %v", err)
				}
				// The second run replays the model turn of the first one.
				for range 2 {
					if _, err := a.RunText(t.Context(), "Weather?", agent.WithSession(session), agent.Stream(streaming)).Collect(); err != nil {
						t.Fatalf("unexpected error: %v", err)
					}
				}

				<-bodyCh
				var got struct {
					Contents []struct{ Parts []any }
				}
				if err := json.Unmarshal(<-bodyCh, &got); err != nil {
					t.Fatalf("unmarshal request body: %v", err)
				}
				var want []any
				if err := json.Unmarshal([]byte("["+strings.Join(tt.parts, ",")+"]"), &want); err != nil {
					t.Fatalf("unmarshal response parts: %v", err)
				}
				if len(got.Contents) < 2 || !reflect.DeepEqual(got.Contents[1].Parts, want) {
					t.Errorf("contents = %v, want model parts %v", got.Contents, want)
				}
			})
		}
	}
}

// TestInvalidReasoningProtectedData verifies that invalid base64 in
// TextReasoningContent.ProtectedData returns a clear error.
func TestInvalidReasoningProtectedData(t *testing.T) {
	server := httptest.NewServer(captureAndRespond(t, make(chan []byte, 1), "application/json", minimalTextResponse("ok")))
	defer server.Close()

	a := newTestClient(t, server)

	messages := []*message.Message{
		{Role: message.RoleUser, Contents: []message.Content{
			&message.TextReasoningContent{
				Text:          "thinking",
				ProtectedData: "not-base64!!",
			},
		}},
	}

	_, err := a.Run(t.Context(), messages).Collect()
	if err == nil {
		t.Fatal("expected error for invalid reasoning protected data, got nil")
	}
	if got := err.Error(); got == "" || !strings.Contains(got, "failed to decode reasoning protected data") {
		t.Fatalf("unexpected error: %v", err)
	}
}

// TestDataInRequest verifies that DataContent is sent as inlineData in the
// request.
func TestDataInRequest(t *testing.T) {
	bodyCh := make(chan []byte, 1)
	server := httptest.NewServer(captureAndRespond(t, bodyCh, "application/json", minimalTextResponse("I see an image.")))
	defer server.Close()

	a := newTestClient(t, server)

	for _, tc := range []struct {
		name      string
		mediaType string
		wantText  string
	}{
		{name: "image", mediaType: "image/png", wantText: "I see an image."},
		{name: "json", mediaType: "application/json", wantText: "I see an image."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			messages := []*message.Message{
				{Role: message.RoleUser, Contents: []message.Content{
					&message.TextContent{Text: "What's in this data?"},
					&message.DataContent{
						Data:      "eyJrZXkiOiAidmFsdWUifQ==",
						MediaType: tc.mediaType,
					},
				}},
			}
			resp, err := a.Run(t.Context(), messages).Collect()
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got := resp.String(); got != tc.wantText {
				t.Errorf("response text = %q, want %q", got, tc.wantText)
			}

			var req map[string]any
			if err := json.Unmarshal(<-bodyCh, &req); err != nil {
				t.Fatalf("unmarshal request body: %v", err)
			}
			contents, _ := req["contents"].([]any)
			if len(contents) != 1 {
				t.Fatalf("expected 1 content, got %d", len(contents))
			}
			c0, _ := contents[0].(map[string]any)
			parts, _ := c0["parts"].([]any)
			if len(parts) != 2 {
				t.Fatalf("expected 2 parts, got %d", len(parts))
			}
			p1, _ := parts[1].(map[string]any)
			inlineData, _ := p1["inlineData"].(map[string]any)
			if inlineData == nil {
				t.Fatal("expected inlineData in second part")
			}
			if mime, _ := inlineData["mimeType"].(string); mime != tc.mediaType {
				t.Errorf("inlineData.mimeType = %q, want %q", mime, tc.mediaType)
			}
		})
	}
}

func TestURIAndHostedFileInRequest(t *testing.T) {
	bodyCh := make(chan []byte, 1)
	server := httptest.NewServer(captureAndRespond(t, bodyCh, "application/json", minimalTextResponse("ok")))
	defer server.Close()

	a := newTestClient(t, server)
	messages := []*message.Message{{
		Role: message.RoleUser,
		Contents: []message.Content{
			&message.URIContent{URI: "gs://bucket/image.png", MediaType: "image/png"},
			&message.HostedFileContent{FileID: "gs://bucket/doc.pdf", Name: "doc.pdf", MediaType: "application/pdf"},
		},
	}}
	if _, err := a.Run(t.Context(), messages).Collect(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var req map[string]any
	if err := json.Unmarshal(<-bodyCh, &req); err != nil {
		t.Fatalf("unmarshal request body: %v", err)
	}
	contents, _ := req["contents"].([]any)
	if len(contents) != 1 {
		t.Fatalf("contents length = %d, want 1", len(contents))
	}
	content0, _ := contents[0].(map[string]any)
	parts, _ := content0["parts"].([]any)
	if len(parts) != 2 {
		t.Fatalf("parts length = %d, want 2", len(parts))
	}
	for i, wantURI := range []string{"gs://bucket/image.png", "gs://bucket/doc.pdf"} {
		part, _ := parts[i].(map[string]any)
		fileData, _ := part["fileData"].(map[string]any)
		if fileData == nil {
			t.Fatalf("parts[%d].fileData missing", i)
		}
		if fileURI, _ := fileData["fileUri"].(string); fileURI != wantURI {
			t.Errorf("parts[%d].fileData.fileUri = %q, want %q", i, fileURI, wantURI)
		}
	}
}

// TestDataURIContentInRequest verifies that a URIContent whose URI is a data:
// URI is decoded into inlineData (Gemini's fileData.fileUri only accepts
// external references), while a true external URI still maps to fileData.
func TestDataURIContentInRequest(t *testing.T) {
	const b64 = "iVBORw0KGgo="

	t.Run("data uri decodes to inlineData", func(t *testing.T) {
		bodyCh := make(chan []byte, 1)
		server := httptest.NewServer(captureAndRespond(t, bodyCh, "application/json", minimalTextResponse("ok")))
		defer server.Close()

		a := newTestClient(t, server)
		messages := []*message.Message{{
			Role: message.RoleUser,
			Contents: []message.Content{
				&message.URIContent{URI: "data:image/png;base64," + b64, MediaType: "image/png"},
			},
		}}
		if _, err := a.Run(t.Context(), messages).Collect(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		part := firstPart(t, <-bodyCh)
		if _, ok := part["fileData"]; ok {
			t.Errorf("expected no fileData for data URI, got %v", part["fileData"])
		}
		inlineData, _ := part["inlineData"].(map[string]any)
		if inlineData == nil {
			t.Fatal("expected inlineData for data URI")
		}
		if mime, _ := inlineData["mimeType"].(string); mime != "image/png" {
			t.Errorf("inlineData.mimeType = %q, want %q", mime, "image/png")
		}
		// genai marshals the decoded bytes back to base64, so the payload
		// round-trips to the original data URI base64.
		if data, _ := inlineData["data"].(string); data != b64 {
			t.Errorf("inlineData.data = %q, want %q", data, b64)
		}
	})

	t.Run("external uri maps to fileData", func(t *testing.T) {
		bodyCh := make(chan []byte, 1)
		server := httptest.NewServer(captureAndRespond(t, bodyCh, "application/json", minimalTextResponse("ok")))
		defer server.Close()

		a := newTestClient(t, server)
		messages := []*message.Message{{
			Role: message.RoleUser,
			Contents: []message.Content{
				&message.URIContent{URI: "https://example.com/x.png", MediaType: "image/png"},
			},
		}}
		if _, err := a.Run(t.Context(), messages).Collect(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		part := firstPart(t, <-bodyCh)
		if _, ok := part["inlineData"]; ok {
			t.Errorf("expected no inlineData for external URI, got %v", part["inlineData"])
		}
		fileData, _ := part["fileData"].(map[string]any)
		if fileData == nil {
			t.Fatal("expected fileData for external URI")
		}
		if fileURI, _ := fileData["fileUri"].(string); fileURI != "https://example.com/x.png" {
			t.Errorf("fileData.fileUri = %q, want %q", fileURI, "https://example.com/x.png")
		}
	})
}

// firstPart unmarshals a captured Gemini request body and returns the first
// part of its single content.
func firstPart(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var req map[string]any
	if err := json.Unmarshal(body, &req); err != nil {
		t.Fatalf("unmarshal request body: %v", err)
	}
	contents, _ := req["contents"].([]any)
	if len(contents) != 1 {
		t.Fatalf("contents length = %d, want 1", len(contents))
	}
	content0, _ := contents[0].(map[string]any)
	parts, _ := content0["parts"].([]any)
	if len(parts) != 1 {
		t.Fatalf("parts length = %d, want 1", len(parts))
	}
	part, _ := parts[0].(map[string]any)
	return part
}

func TestResponseWithFileAndInlineData(t *testing.T) {
	resp := map[string]any{
		"candidates": []any{
			map[string]any{
				"content": map[string]any{
					"role": "model",
					"parts": []any{
						map[string]any{"inlineData": map[string]any{"mimeType": "image/png", "data": "aW1hZ2U="}},
						map[string]any{"fileData": map[string]any{"displayName": "doc.pdf", "mimeType": "application/pdf", "fileUri": "gs://bucket/doc.pdf"}},
					},
				},
				"finishReason": "STOP",
			},
		},
	}
	respBody, _ := json.Marshal(resp)

	server := httptest.NewServer(captureAndRespond(t, make(chan []byte, 1), "application/json", string(respBody)))
	defer server.Close()

	a := newTestClient(t, server)
	result, err := a.RunText(t.Context(), "return media").Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var data *message.DataContent
	var uri *message.URIContent
	for content := range result.Contents() {
		switch c := content.(type) {
		case *message.DataContent:
			data = c
		case *message.URIContent:
			uri = c
		}
	}
	if data == nil || data.Data != "aW1hZ2U=" || data.MediaType != "image/png" {
		t.Fatalf("data content = %#v", data)
	}
	if uri == nil || uri.URI != "gs://bucket/doc.pdf" || uri.MediaType != "application/pdf" {
		t.Fatalf("uri content = %#v", uri)
	}
	if uri.AdditionalProperties["displayName"] != "doc.pdf" {
		t.Fatalf("uri displayName = %#v, want doc.pdf", uri.AdditionalProperties["displayName"])
	}
}

func TestResponseWithCodeExecutionParts(t *testing.T) {
	resp := map[string]any{
		"candidates": []any{
			map[string]any{
				"content": map[string]any{
					"role": "model",
					"parts": []any{
						map[string]any{"executableCode": map[string]any{"id": "code_1", "language": "PYTHON", "code": "print(1)"}},
						map[string]any{"codeExecutionResult": map[string]any{"id": "code_1", "outcome": "OUTCOME_OK", "output": "1\n"}},
					},
				},
				"finishReason": "STOP",
			},
		},
	}
	respBody, _ := json.Marshal(resp)

	server := httptest.NewServer(captureAndRespond(t, make(chan []byte, 1), "application/json", string(respBody)))
	defer server.Close()

	a := newTestClient(t, server)
	result, err := a.RunText(t.Context(), "run code").Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var call *message.CodeInterpreterToolCallContent
	var codeResult *message.CodeInterpreterToolResultContent
	for content := range result.Contents() {
		switch c := content.(type) {
		case *message.CodeInterpreterToolCallContent:
			call = c
		case *message.CodeInterpreterToolResultContent:
			codeResult = c
		}
	}
	if call == nil || call.CallID != "code_1" || len(call.Inputs) != 1 {
		t.Fatalf("code call = %#v", call)
	}
	input, ok := call.Inputs[0].(*message.DataContent)
	if !ok || input.MediaType != "text/x-python" {
		t.Fatalf("code input = %#v", call.Inputs[0])
	}
	if codeResult == nil || codeResult.CallID != "code_1" || len(codeResult.Outputs) != 1 {
		t.Fatalf("code result = %#v", codeResult)
	}
	output, ok := codeResult.Outputs[0].(*message.TextContent)
	if !ok || output.Text != "1\n" {
		t.Fatalf("code output = %#v", codeResult.Outputs[0])
	}
}

func TestResponseWithCodeExecutionPartsWithoutIDs(t *testing.T) {
	resp := map[string]any{
		"candidates": []any{map[string]any{
			"content": map[string]any{
				"role": "model",
				"parts": []any{
					map[string]any{"executableCode": map[string]any{"language": "PYTHON", "code": "print(1)"}},
					map[string]any{"codeExecutionResult": map[string]any{"outcome": "OUTCOME_OK", "output": "1\n"}},
				},
			},
		}},
	}
	body, _ := json.Marshal(resp)
	server := httptest.NewServer(captureAndRespond(t, make(chan []byte, 1), "application/json", string(body)))
	defer server.Close()

	result, err := newTestClient(t, server).RunText(t.Context(), "run code").Collect()
	if err != nil {
		t.Fatal(err)
	}

	var call *message.CodeInterpreterToolCallContent
	var codeResult *message.CodeInterpreterToolResultContent
	for content := range result.Contents() {
		switch content := content.(type) {
		case *message.CodeInterpreterToolCallContent:
			call = content
		case *message.CodeInterpreterToolResultContent:
			codeResult = content
		}
	}
	if call == nil || call.CallID == "" {
		t.Fatalf("code call = %#v", call)
	}
	if codeResult == nil || codeResult.CallID != call.CallID {
		t.Fatalf("code result = %#v, want CallID %q", codeResult, call.CallID)
	}
}

// TestStreamingWithFunctionCall verifies that a function call in a streaming
// response is correctly translated.
func TestStreamingWithFunctionCall(t *testing.T) {
	funcCallResp := map[string]any{
		"candidates": []any{
			map[string]any{
				"content": map[string]any{
					"role": "model",
					"parts": []any{
						map[string]any{
							"functionCall": map[string]any{
								"name": "get_weather",
								"args": map[string]any{"city": "Paris"},
							},
						},
					},
				},
				"finishReason": "STOP",
			},
		},
		"usageMetadata": map[string]any{
			"promptTokenCount":     15,
			"candidatesTokenCount": 8,
			"totalTokenCount":      23,
		},
	}
	respBody, _ := json.Marshal(funcCallResp)
	streamResp := "data:" + string(respBody) + "\n\n"

	weatherTool := functool.MustNew(functool.Config{
		Name:        "get_weather",
		Description: "Gets weather",
	}, func(_ context.Context, args struct{ City string }) (string, error) {
		return "sunny", nil
	})

	server := httptest.NewServer(captureAndRespond(t, make(chan []byte, 1), "text/event-stream", streamResp))
	defer server.Close()

	a := newTestClient(t, server)

	resp, err := a.RunText(t.Context(), "Weather in Paris?", agent.Stream(true), agent.WithTool(weatherTool)).Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var gotFuncCall *message.FunctionCallContent
	for _, msg := range resp.Messages {
		for _, c := range msg.Contents {
			if fc, ok := c.(*message.FunctionCallContent); ok {
				gotFuncCall = fc
			}
		}
	}
	if gotFuncCall == nil {
		t.Fatal("expected FunctionCallContent in streaming response")
	}
	if gotFuncCall.Name != "get_weather" {
		t.Errorf("FunctionCallContent.Name = %q, want %q", gotFuncCall.Name, "get_weather")
	}
}

// TestMultiTurnWithFunctionCalls verifies a multi-turn conversation that
// includes function call and result round-trips.
func TestMultiTurnWithFunctionCalls(t *testing.T) {
	bodyCh := make(chan []byte, 1)
	server := httptest.NewServer(captureAndRespond(t, bodyCh, "application/json", minimalTextResponse("MSFT is at $378.91.")))
	defer server.Close()

	a := newTestClient(t, server)

	messages := []*message.Message{
		{Role: message.RoleUser, Contents: []message.Content{
			&message.TextContent{Text: "Check the stock price for GOOGL"},
		}},
		{Role: message.RoleAssistant, Contents: []message.Content{
			&message.FunctionCallContent{
				CallID:    "call_stock_1",
				Name:      "get_stock_price",
				Arguments: `{"symbol":"GOOGL"}`,
			},
		}},
		{Role: message.RoleTool, Contents: []message.Content{
			&message.FunctionResultContent{
				CallID: "call_stock_1",
				Result: map[string]any{"symbol": "GOOGL", "price": 142.50},
			},
		}},
		{Role: message.RoleAssistant, Contents: []message.Content{
			&message.TextContent{Text: "GOOGL is at $142.50."},
		}},
		{Role: message.RoleUser, Contents: []message.Content{
			&message.TextContent{Text: "Now check MSFT"},
		}},
		{Role: message.RoleAssistant, Contents: []message.Content{
			&message.FunctionCallContent{
				CallID:    "call_stock_2",
				Name:      "get_stock_price",
				Arguments: `{"symbol":"MSFT"}`,
			},
		}},
		{Role: message.RoleTool, Contents: []message.Content{
			&message.FunctionResultContent{
				CallID: "call_stock_2",
				Result: map[string]any{"symbol": "MSFT", "price": 378.91},
			},
		}},
	}

	stockTool := functool.MustNew(functool.Config{
		Name:        "get_stock_price",
		Description: "Gets current stock price",
	}, func(_ context.Context, args struct{ Symbol string }) (string, error) {
		return `{"price": 378.91}`, nil
	})

	resp, err := a.Run(t.Context(), messages, agent.WithTool(stockTool)).Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := resp.String(); got != "MSFT is at $378.91." {
		t.Errorf("response text = %q, want %q", got, "MSFT is at $378.91.")
	}

	var req map[string]any
	if err := json.Unmarshal(<-bodyCh, &req); err != nil {
		t.Fatalf("unmarshal request body: %v", err)
	}
	contents, _ := req["contents"].([]any)
	if len(contents) != 7 {
		t.Fatalf("expected 7 contents, got %d", len(contents))
	}

	// Verify roles alternate correctly.
	wantRoles := []string{"user", "model", "user", "model", "user", "model", "user"}
	for i, c := range contents {
		cm, _ := c.(map[string]any)
		role, _ := cm["role"].(string)
		if role != wantRoles[i] {
			t.Errorf("contents[%d].role = %q, want %q", i, role, wantRoles[i])
		}
	}
}

// TestParallelFunctionCalls verifies that multiple function calls and results
// can be sent in a single turn.
func TestParallelFunctionCalls(t *testing.T) {
	resp := map[string]any{
		"candidates": []any{
			map[string]any{
				"content": map[string]any{
					"role": "model",
					"parts": []any{
						map[string]any{"text": "Weather comparison complete."},
					},
				},
				"finishReason": "STOP",
			},
		},
		"usageMetadata": map[string]any{
			"promptTokenCount":     75,
			"candidatesTokenCount": 10,
			"totalTokenCount":      85,
		},
	}
	respBody, _ := json.Marshal(resp)

	bodyCh := make(chan []byte, 1)
	server := httptest.NewServer(captureAndRespond(t, bodyCh, "application/json", string(respBody)))
	defer server.Close()

	a := newTestClient(t, server)

	messages := []*message.Message{
		{Role: message.RoleUser, Contents: []message.Content{
			&message.TextContent{Text: "Compare weather in NYC, London, and Tokyo"},
		}},
		{Role: message.RoleAssistant, Contents: []message.Content{
			&message.FunctionCallContent{CallID: "call_w1", Name: "get_weather", Arguments: `{"city":"New York"}`},
			&message.FunctionCallContent{CallID: "call_w2", Name: "get_weather", Arguments: `{"city":"London"}`},
			&message.FunctionCallContent{CallID: "call_w3", Name: "get_weather", Arguments: `{"city":"Tokyo"}`},
		}},
		{Role: message.RoleTool, Contents: []message.Content{
			&message.FunctionResultContent{CallID: "call_w1", Result: map[string]any{"city": "New York", "temp": 45}},
			&message.FunctionResultContent{CallID: "call_w2", Result: map[string]any{"city": "London", "temp": 50}},
			&message.FunctionResultContent{CallID: "call_w3", Result: map[string]any{"city": "Tokyo", "temp": 65}},
		}},
	}

	weatherTool := functool.MustNew(functool.Config{
		Name:        "get_weather",
		Description: "Gets weather for a city",
	}, func(_ context.Context, args struct{ City string }) (string, error) {
		return "sunny", nil
	})

	result, err := a.Run(t.Context(), messages, agent.WithTool(weatherTool)).Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := result.String(); got != "Weather comparison complete." {
		t.Errorf("response text = %q, want %q", got, "Weather comparison complete.")
	}

	var req map[string]any
	if err := json.Unmarshal(<-bodyCh, &req); err != nil {
		t.Fatalf("unmarshal request body: %v", err)
	}

	// The tool message should have 3 function results as parts.
	contents, _ := req["contents"].([]any)
	if len(contents) != 3 {
		t.Fatalf("expected 3 contents, got %d", len(contents))
	}
	toolContent, _ := contents[2].(map[string]any)
	toolParts, _ := toolContent["parts"].([]any)
	if len(toolParts) != 3 {
		t.Errorf("expected 3 tool parts, got %d", len(toolParts))
	}
}

// TestThinkingContentRoundTrip verifies that TextReasoningContent sent back to
// the model includes thought=true and the thought signature.
func TestThinkingContentRoundTrip(t *testing.T) {
	bodyCh := make(chan []byte, 1)
	server := httptest.NewServer(captureAndRespond(t, bodyCh, "application/json", minimalTextResponse("done")))
	defer server.Close()

	a := newTestClient(t, server)

	messages := []*message.Message{
		{Role: message.RoleUser, Contents: []message.Content{
			&message.TextContent{Text: "Think about this"},
		}},
		{Role: message.RoleAssistant, Contents: []message.Content{
			&message.TextReasoningContent{
				Text:          "Thinking deeply...",
				ProtectedData: "dGhpbmtpbmcgc2lnbmF0dXJlIGRhdGE=",
			},
			&message.TextContent{Text: "Here's my answer."},
		}},
		{Role: message.RoleUser, Contents: []message.Content{
			&message.TextContent{Text: "Continue"},
		}},
	}
	_, err := a.Run(t.Context(), messages).Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var req map[string]any
	if err := json.Unmarshal(<-bodyCh, &req); err != nil {
		t.Fatalf("unmarshal request body: %v", err)
	}
	contents, _ := req["contents"].([]any)
	if len(contents) != 3 {
		t.Fatalf("expected 3 contents, got %d", len(contents))
	}

	// The assistant message should have thought=true part with signature.
	assistantContent, _ := contents[1].(map[string]any)
	parts, _ := assistantContent["parts"].([]any)
	if len(parts) < 2 {
		t.Fatalf("expected at least 2 parts in assistant message, got %d", len(parts))
	}
	thoughtPart, _ := parts[0].(map[string]any)
	if thought, _ := thoughtPart["thought"].(bool); !thought {
		t.Error("expected thought=true in first part")
	}
	if sig, _ := thoughtPart["thoughtSignature"].(string); sig == "" {
		t.Error("expected non-empty thoughtSignature in thought part")
	}
}

// TestStreamingBasicResponse verifies that streaming reassembles multiple
// chunks into the final response and individual updates are received.
func TestStreamingBasicResponse(t *testing.T) {
	chunk := func(m map[string]any) string {
		b, _ := json.Marshal(m)
		return "data:" + string(b) + "\n\n"
	}
	streamResp := chunk(map[string]any{
		"candidates": []any{map[string]any{
			"content": map[string]any{
				"role":  "model",
				"parts": []any{map[string]any{"text": "Hello"}},
			},
		}},
	}) + chunk(map[string]any{
		"candidates": []any{map[string]any{
			"content": map[string]any{
				"role":  "model",
				"parts": []any{map[string]any{"text": " there"}},
			},
		}},
	}) + chunk(map[string]any{
		"candidates": []any{map[string]any{
			"content": map[string]any{
				"role":  "model",
				"parts": []any{map[string]any{"text": "!"}},
			},
			"finishReason": "STOP",
		}},
		"usageMetadata": map[string]any{
			"promptTokenCount":     4,
			"candidatesTokenCount": 3,
			"totalTokenCount":      7,
		},
	})

	server := httptest.NewServer(captureAndRespond(t, make(chan []byte, 2), "text/event-stream", streamResp))
	defer server.Close()

	a := newTestClient(t, server)

	// Iterate streaming updates and count text chunks.
	var updateCount int
	for update, err := range a.RunText(t.Context(), "Say hello", agent.Stream(true)) {
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		for _, c := range update.Contents {
			if _, ok := c.(*message.TextContent); ok {
				updateCount++
			}
		}
	}
	if updateCount < 3 {
		t.Fatalf("expected at least 3 text updates, got %d", updateCount)
	}

	// Verify Collect assembles the text correctly.
	resp, err := a.RunText(t.Context(), "Say hello", agent.Stream(true)).Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := resp.String(); got != "Hello there!" {
		t.Errorf("collected text = %q, want %q", got, "Hello there!")
	}
}

// TestStreamingMultipleChunks verifies that streaming with many chunks
// reassembles correctly.
func TestStreamingMultipleChunks(t *testing.T) {
	chunk := func(m map[string]any) string {
		b, _ := json.Marshal(m)
		return "data:" + string(b) + "\n\n"
	}

	var streamResp string
	texts := []string{"1", ", 2", ", 3", ", 4", ", 5"}
	for i, text := range texts {
		c := map[string]any{
			"candidates": []any{map[string]any{
				"content": map[string]any{
					"role":  "model",
					"parts": []any{map[string]any{"text": text}},
				},
			}},
		}
		if i == len(texts)-1 {
			c["candidates"].([]any)[0].(map[string]any)["finishReason"] = "STOP"
			c["usageMetadata"] = map[string]any{
				"promptTokenCount":     5,
				"candidatesTokenCount": 9,
				"totalTokenCount":      14,
			}
		}
		streamResp += chunk(c)
	}

	server := httptest.NewServer(captureAndRespond(t, make(chan []byte, 1), "text/event-stream", streamResp))
	defer server.Close()

	a := newTestClient(t, server)

	resp, err := a.RunText(t.Context(), "Count to five", agent.Stream(true)).Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := resp.String(); got != "1, 2, 3, 4, 5" {
		t.Errorf("collected text = %q, want %q", got, "1, 2, 3, 4, 5")
	}
}

// TestStreamingMultipleCandidatesPerChunk verifies that only the first
// candidate is used from each streamed chunk.
func TestStreamingMultipleCandidatesPerChunk(t *testing.T) {
	chunk := func(m map[string]any) string {
		b, _ := json.Marshal(m)
		return "data:" + string(b) + "\n\n"
	}
	streamResp := chunk(map[string]any{
		"candidates": []any{
			map[string]any{
				"content": map[string]any{
					"role":  "model",
					"parts": []any{map[string]any{"text": "first"}},
				},
			},
			map[string]any{
				"content": map[string]any{
					"role":  "model",
					"parts": []any{map[string]any{"text": "second"}},
				},
			},
		},
	}) + chunk(map[string]any{
		"usageMetadata": map[string]any{
			"promptTokenCount":     4,
			"candidatesTokenCount": 2,
			"totalTokenCount":      6,
		},
	})

	server := httptest.NewServer(captureAndRespond(t, make(chan []byte, 1), "text/event-stream", streamResp))
	defer server.Close()

	a := newTestClient(t, server)

	resp, err := a.RunText(t.Context(), "Pick one stream candidate", agent.Stream(true)).Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := resp.String(); got != "first" {
		t.Errorf("collected text = %q, want %q", got, "first")
	}
}

// TestLongConversationHistory verifies that a long conversation history is
// correctly sent to the API.
func TestLongConversationHistory(t *testing.T) {
	bodyCh := make(chan []byte, 1)
	server := httptest.NewServer(captureAndRespond(t, bodyCh, "application/json", minimalTextResponse("Glad to hear it!")))
	defer server.Close()

	a := newTestClient(t, server)

	messages := []*message.Message{
		{Role: message.RoleUser, Contents: []message.Content{&message.TextContent{Text: "Hi"}}},
		{Role: message.RoleAssistant, Contents: []message.Content{&message.TextContent{Text: "Hello"}}},
		{Role: message.RoleUser, Contents: []message.Content{&message.TextContent{Text: "How are you?"}}},
		{Role: message.RoleAssistant, Contents: []message.Content{&message.TextContent{Text: "I'm good"}}},
		{Role: message.RoleUser, Contents: []message.Content{&message.TextContent{Text: "Great"}}},
	}
	resp, err := a.Run(t.Context(), messages).Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := resp.String(); got != "Glad to hear it!" {
		t.Errorf("response text = %q, want %q", got, "Glad to hear it!")
	}

	var req map[string]any
	if err := json.Unmarshal(<-bodyCh, &req); err != nil {
		t.Fatalf("unmarshal request body: %v", err)
	}
	contents, _ := req["contents"].([]any)
	if len(contents) != 5 {
		t.Fatalf("expected 5 contents, got %d", len(contents))
	}
}

func TestEmptyMessageRejected(t *testing.T) {
	server := httptest.NewServer(captureAndRespond(t, make(chan []byte, 1), "application/json", minimalTextResponse("Hello!")))
	defer server.Close()

	a := newTestClient(t, server)

	if _, err := a.RunText(t.Context(), "").Collect(); err == nil {
		t.Fatal("RunText(\"\") error = nil, want error")
	}
}

// TestGenerateContentConfigOption verifies that the GenerateContentConfig option
// is applied to the request.
func TestGenerateContentConfigOption(t *testing.T) {
	bodyCh := make(chan []byte, 1)
	server := httptest.NewServer(captureAndRespond(t, bodyCh, "application/json", minimalTextResponse("ok")))
	defer server.Close()

	a := newTestClient(t, server)

	temp := float32(0.5)
	topP := float32(0.9)
	topK := float32(20)
	_, err := a.RunText(
		t.Context(), "Test",
		geminiprovider.GenerateContentConfig(genai.GenerateContentConfig{
			Temperature:     &temp,
			TopP:            &topP,
			TopK:            &topK,
			MaxOutputTokens: 100,
			StopSequences:   []string{"END"},
		}),
	).Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var req map[string]any
	if err := json.Unmarshal(<-bodyCh, &req); err != nil {
		t.Fatalf("unmarshal request body: %v", err)
	}
	gc, ok := req["generationConfig"].(map[string]any)
	if !ok {
		t.Fatal("request missing generationConfig")
	}
	if temp, _ := gc["temperature"].(float64); temp != 0.5 {
		t.Errorf("temperature = %v, want 0.5", temp)
	}
	if topP, _ := gc["topP"].(float64); topP != 0.9 {
		t.Errorf("topP = %v, want 0.9", topP)
	}
	if maxTokens, _ := gc["maxOutputTokens"].(float64); maxTokens != 100 {
		t.Errorf("maxOutputTokens = %v, want 100", maxTokens)
	}
	stops, _ := gc["stopSequences"].([]any)
	if len(stops) != 1 || stops[0] != "END" {
		t.Errorf("stopSequences = %v, want [END]", stops)
	}
}

// TestToolModeMergesCallerToolConfig verifies that applying a tool mode only
// overrides the FunctionCallingConfig and preserves other fields a caller set on
// ToolConfig via the GenerateContentConfig escape hatch (e.g. a RetrievalConfig
// used for Vertex grounding).
func TestToolModeMergesCallerToolConfig(t *testing.T) {
	weatherTool := functool.MustNew(functool.Config{
		Name:        "get_weather",
		Description: "Get the weather for a city.",
	}, func(_ context.Context, args struct{ City string }) (string, error) {
		return "sunny", nil
	})

	bodyCh := make(chan []byte, 1)
	server := httptest.NewServer(captureAndRespond(t, bodyCh, "application/json", minimalTextResponse("ok")))
	defer server.Close()

	a := newTestClient(t, server)

	_, err := a.RunText(t.Context(), "what's the weather?",
		geminiprovider.GenerateContentConfig(genai.GenerateContentConfig{
			ToolConfig: &genai.ToolConfig{
				RetrievalConfig: &genai.RetrievalConfig{LanguageCode: "en-US"},
			},
		}),
		agent.WithTool(weatherTool),
		agent.WithToolMode(tool.RequireTool("get_weather")),
	).Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var req map[string]any
	if err := json.Unmarshal(<-bodyCh, &req); err != nil {
		t.Fatalf("unmarshal request body: %v", err)
	}
	toolConfig, ok := req["toolConfig"].(map[string]any)
	if !ok {
		t.Fatalf("request missing toolConfig, got %T", req["toolConfig"])
	}
	// The requested tool mode must be applied.
	fcc, ok := toolConfig["functionCallingConfig"].(map[string]any)
	if !ok {
		t.Fatalf("toolConfig missing functionCallingConfig, got %T", toolConfig["functionCallingConfig"])
	}
	if mode, _ := fcc["mode"].(string); mode != string(genai.FunctionCallingConfigModeAny) {
		t.Errorf("functionCallingConfig.mode = %q, want %q", mode, genai.FunctionCallingConfigModeAny)
	}
	allowedNames, ok := fcc["allowedFunctionNames"].([]any)
	if !ok || len(allowedNames) != 1 || allowedNames[0] != "get_weather" {
		t.Errorf("functionCallingConfig.allowedFunctionNames = %#v, want [get_weather]", fcc["allowedFunctionNames"])
	}
	// The caller-supplied RetrievalConfig must be preserved, not dropped.
	retrieval, ok := toolConfig["retrievalConfig"].(map[string]any)
	if !ok {
		t.Fatalf("toolConfig dropped caller retrievalConfig, got %T", toolConfig["retrievalConfig"])
	}
	if lang, _ := retrieval["languageCode"].(string); lang != "en-US" {
		t.Errorf("retrievalConfig.languageCode = %q, want %q", lang, "en-US")
	}
}

func TestToolModeNoneAppliesToProviderNativeFunctions(t *testing.T) {
	bodyCh := make(chan []byte, 1)
	server := httptest.NewServer(captureAndRespond(t, bodyCh, "application/json", minimalTextResponse("ok")))
	defer server.Close()

	a := newTestClient(t, server)
	_, err := a.RunText(t.Context(), "hello",
		geminiprovider.GenerateContentConfig(genai.GenerateContentConfig{
			Tools: []*genai.Tool{{FunctionDeclarations: []*genai.FunctionDeclaration{{Name: "native_tool"}}}},
		}),
		agent.WithToolMode(tool.ToolModeNone),
	).Collect()
	if err != nil {
		t.Fatal(err)
	}

	var request map[string]any
	if err := json.Unmarshal(<-bodyCh, &request); err != nil {
		t.Fatal(err)
	}
	toolConfig, ok := request["toolConfig"].(map[string]any)
	if !ok {
		t.Fatalf("toolConfig = %T, want object", request["toolConfig"])
	}
	functionConfig, ok := toolConfig["functionCallingConfig"].(map[string]any)
	if !ok || functionConfig["mode"] != string(genai.FunctionCallingConfigModeNone) {
		t.Fatalf("functionCallingConfig = %#v, want mode NONE", functionConfig)
	}
}

// findErrorContent returns the first *message.ErrorContent across all messages
// of a response, or nil if none is present.
func findErrorContent(resp *agent.Response) *message.ErrorContent {
	for _, msg := range resp.Messages {
		for _, c := range msg.Contents {
			if ec, ok := c.(*message.ErrorContent); ok {
				return ec
			}
		}
	}
	return nil
}

// TestPromptBlocked_NonStreaming verifies that a prompt blocked by Gemini's
// content filter (zero candidates + promptFeedback.blockReason) surfaces as an
// ErrorContent rather than an empty successful response.
func TestPromptBlocked_NonStreaming(t *testing.T) {
	resp := map[string]any{
		"promptFeedback": map[string]any{
			"blockReason":        "SAFETY",
			"blockReasonMessage": "blocked",
		},
	}
	respBody, _ := json.Marshal(resp)

	server := httptest.NewServer(captureAndRespond(t, make(chan []byte, 1), "application/json", string(respBody)))
	defer server.Close()

	a := newTestClient(t, server)

	result, err := a.RunText(t.Context(), "something disallowed").Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	ec := findErrorContent(result)
	if ec == nil {
		t.Fatal("expected ErrorContent for blocked prompt, got none")
	}
	if ec.ErrorCode != "SAFETY" {
		t.Errorf("ErrorContent.ErrorCode = %q, want %q", ec.ErrorCode, "SAFETY")
	}
	if ec.Message != "blocked" {
		t.Errorf("ErrorContent.Message = %q, want %q", ec.Message, "blocked")
	}
}

// TestPromptBlocked_Streaming verifies that a streamed chunk carrying only
// promptFeedback.blockReason (no candidates) surfaces an ErrorContent.
func TestPromptBlocked_Streaming(t *testing.T) {
	resp := map[string]any{
		"promptFeedback": map[string]any{
			"blockReason":        "SAFETY",
			"blockReasonMessage": "blocked",
		},
	}
	respBody, _ := json.Marshal(resp)
	streamResp := "data:" + string(respBody) + "\n\n"

	server := httptest.NewServer(captureAndRespond(t, make(chan []byte, 1), "text/event-stream", streamResp))
	defer server.Close()

	a := newTestClient(t, server)

	result, err := a.RunText(t.Context(), "something disallowed", agent.Stream(true)).Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	ec := findErrorContent(result)
	if ec == nil {
		t.Fatal("expected ErrorContent for blocked prompt, got none")
	}
	if ec.ErrorCode != "SAFETY" {
		t.Errorf("ErrorContent.ErrorCode = %q, want %q", ec.ErrorCode, "SAFETY")
	}
	if ec.Message != "blocked" {
		t.Errorf("ErrorContent.Message = %q, want %q", ec.Message, "blocked")
	}
}

// Gemini streams usageMetadata cumulatively across chunks, with the final
// chunk's totals authoritative. The provider must report that final total once,
// not sum the running totals from every chunk.
func TestUsageContent_Streaming_CumulativeUsageNotSummed(t *testing.T) {
	chunk := func(m map[string]any) string {
		b, _ := json.Marshal(m)
		return "data:" + string(b) + "\n\n"
	}
	stream := chunk(map[string]any{
		"candidates": []any{map[string]any{
			"content": map[string]any{"role": "model", "parts": []any{map[string]any{"text": "Hi"}}},
		}},
		"usageMetadata": map[string]any{"promptTokenCount": 10, "candidatesTokenCount": 2, "totalTokenCount": 12},
	}) + chunk(map[string]any{
		"candidates": []any{map[string]any{
			"content": map[string]any{"role": "model", "parts": []any{map[string]any{"text": " there"}}},
		}},
		"usageMetadata": map[string]any{"promptTokenCount": 10, "candidatesTokenCount": 5, "totalTokenCount": 15},
	})

	server := httptest.NewServer(captureAndRespond(t, make(chan []byte, 1), "text/event-stream", stream))
	defer server.Close()

	a := newTestClient(t, server)

	resp, err := a.RunText(t.Context(), "hello", agent.Stream(true)).Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	usage := resp.Usage()
	if usage.TotalTokenCount != 15 {
		t.Errorf("TotalTokenCount = %d, want 15 (final cumulative total, not the sum of per-chunk usage)", usage.TotalTokenCount)
	}
	if usage.InputTokenCount != 10 {
		t.Errorf("InputTokenCount = %d, want 10", usage.InputTokenCount)
	}
	if usage.OutputTokenCount != 5 {
		t.Errorf("OutputTokenCount = %d, want 5", usage.OutputTokenCount)
	}
}

// TestFunctionCallWithoutID verifies that when Gemini returns a functionCall part
// without an ID (the standard generateContent behavior, since genai marks the ID
// omitempty), the provider synthesizes a fallback CallID. Without an ID the
// framework tool loop cannot correlate the call with its result, and the follow-up
// turn errors on the empty-CallID function response. This test auto-invokes a tool
// and continues to a second turn to prove the round-trip succeeds.
func TestFunctionCallWithoutID(t *testing.T) {
	funcCallResp := map[string]any{
		"candidates": []any{
			map[string]any{
				"content": map[string]any{
					"role": "model",
					"parts": []any{
						map[string]any{
							// Note: no "id" field, mirroring real Gemini responses.
							"functionCall": map[string]any{
								"name": "get_weather",
								"args": map[string]any{"City": "Seattle"},
							},
						},
					},
				},
				"finishReason": "STOP",
			},
		},
	}
	funcCallBody, _ := json.Marshal(funcCallResp)

	var calls atomic.Int32
	bodyCh := make(chan []byte, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		bodyCh <- body
		w.Header().Set("Content-Type", "application/json")
		if calls.Add(1) == 1 {
			// First turn: the model requests a tool call with no ID.
			_, _ = w.Write(funcCallBody)
			return
		}
		// Second turn: the model produces the final answer.
		_, _ = io.WriteString(w, minimalTextResponse("It's sunny in Seattle."))
	}))
	defer server.Close()

	client, err := genai.NewClient(t.Context(), &genai.ClientConfig{
		Backend: genai.BackendGeminiAPI,
		APIKey:  "test",
		HTTPOptions: genai.HTTPOptions{
			BaseURL: server.URL,
		},
	})
	if err != nil {
		t.Fatalf("genai.NewClient: %v", err)
	}
	// Auto function calling enabled (the default) so the tool loop runs a second turn.
	a := geminiprovider.NewAgent(client, geminiprovider.AgentConfig{Model: testModel})

	weatherTool := functool.MustNew(functool.Config{
		Name:        "get_weather",
		Description: "Get the weather for a city.",
	}, func(_ context.Context, args struct{ City string }) (string, error) {
		return "sunny", nil
	})

	resp, err := a.RunText(t.Context(), "what's the weather in Seattle?", agent.WithTool(weatherTool)).Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 model calls (tool round-trip), got %d", calls.Load())
	}
	if got := resp.String(); got != "It's sunny in Seattle." {
		t.Errorf("response text = %q, want %q", got, "It's sunny in Seattle.")
	}

	// The synthesized FunctionCallContent must carry a non-empty CallID.
	var gotFuncCall *message.FunctionCallContent
	for _, msg := range resp.Messages {
		for _, c := range msg.Contents {
			if fc, ok := c.(*message.FunctionCallContent); ok {
				gotFuncCall = fc
			}
		}
	}
	if gotFuncCall == nil {
		t.Fatal("expected FunctionCallContent in response, got none")
	}
	if gotFuncCall.CallID == "" {
		t.Fatal("expected synthesized non-empty CallID for function call without an ID")
	}

	// Drain the captured request bodies; the second turn must include a
	// functionResponse whose id matches the synthesized call id.
	<-bodyCh
	var secondReq map[string]any
	if err := json.Unmarshal(<-bodyCh, &secondReq); err != nil {
		t.Fatalf("unmarshal second request body: %v", err)
	}
	contents, _ := secondReq["contents"].([]any)
	var foundResult bool
	for _, c := range contents {
		cm, _ := c.(map[string]any)
		parts, _ := cm["parts"].([]any)
		for _, p := range parts {
			pm, _ := p.(map[string]any)
			fr, _ := pm["functionResponse"].(map[string]any)
			if fr == nil {
				continue
			}
			foundResult = true
			if id, _ := fr["id"].(string); id != gotFuncCall.CallID {
				t.Errorf("functionResponse.id = %q, want %q", id, gotFuncCall.CallID)
			}
			if name, _ := fr["name"].(string); name != "get_weather" {
				t.Errorf("functionResponse.name = %q, want %q", name, "get_weather")
			}
		}
	}
	if !foundResult {
		t.Error("expected a functionResponse part in the second-turn request")
	}
}

// textResponseWithFinishReason returns a non-streaming Gemini generateContent
// JSON response with a single text part and the given candidate finishReason.
func textResponseWithFinishReason(text, finishReason string) string {
	resp := map[string]any{
		"candidates": []any{
			map[string]any{
				"content": map[string]any{
					"role":  "model",
					"parts": []any{map[string]any{"text": text}},
				},
				"finishReason": finishReason,
			},
		},
		"usageMetadata": map[string]any{
			"promptTokenCount":     10,
			"candidatesTokenCount": 5,
			"totalTokenCount":      15,
		},
	}
	b, _ := json.Marshal(resp)
	return string(b)
}

// TestFinishReason_NonStreaming verifies that the Gemini candidate finish
// reason is mapped onto the framework's canonical Response.FinishReason,
// matching the values produced by the OpenAI and Copilot providers.
func TestFinishReason_NonStreaming(t *testing.T) {
	tests := []struct {
		name         string
		geminiReason string
		want         string
	}{
		{"stop", "STOP", "stop"},
		{"max_tokens", "MAX_TOKENS", "length"},
		{"safety", "SAFETY", "content_filter"},
		{"language", "LANGUAGE", "content_filter"},
		{"image_safety", "IMAGE_SAFETY", "content_filter"},
		{"image_prohibited_content", "IMAGE_PROHIBITED_CONTENT", "content_filter"},
		{"image_recitation", "IMAGE_RECITATION", "content_filter"},
		{"malformed_function_call", "MALFORMED_FUNCTION_CALL", "tool_calls"},
		{"too_many_tool_calls", "TOO_MANY_TOOL_CALLS", "tool_calls"},
		{"unexpected_tool_call", "UNEXPECTED_TOOL_CALL", "tool_calls"},
		{"unmapped", "OTHER", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(captureAndRespond(t, make(chan []byte, 1), "application/json", textResponseWithFinishReason("hi", tt.geminiReason)))
			defer server.Close()

			a := newTestClient(t, server)

			resp, err := a.RunText(t.Context(), "hi").Collect()
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if resp.FinishReason != tt.want {
				t.Errorf("FinishReason = %q, want %q", resp.FinishReason, tt.want)
			}
		})
	}
}

// TestFinishReason_Streaming verifies that the mapped finish reason is carried
// on the streaming terminal chunk (Gemini reports finishReason only on the last
// candidate chunk) and aggregated onto the collected Response.
func TestFinishReason_Streaming(t *testing.T) {
	chunk := func(m map[string]any) string {
		b, _ := json.Marshal(m)
		return "data:" + string(b) + "\n\n"
	}
	stream := chunk(map[string]any{
		"candidates": []any{map[string]any{
			"content": map[string]any{"role": "model", "parts": []any{map[string]any{"text": "hi"}}},
		}},
	}) + chunk(map[string]any{
		"candidates": []any{map[string]any{
			"content":      map[string]any{"role": "model", "parts": []any{map[string]any{"text": " there"}}},
			"finishReason": "MAX_TOKENS",
		}},
		"usageMetadata": map[string]any{"promptTokenCount": 10, "candidatesTokenCount": 5, "totalTokenCount": 15},
	})

	server := httptest.NewServer(captureAndRespond(t, make(chan []byte, 1), "text/event-stream", stream))
	defer server.Close()

	a := newTestClient(t, server)

	var reasons []string
	var resp agent.Response
	for update, err := range a.RunText(t.Context(), "hi", agent.Stream(true)) {
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if update.FinishReason != "" {
			reasons = append(reasons, update.FinishReason)
		}
		resp.Update(update)
	}
	if len(reasons) != 1 || reasons[0] != "length" {
		t.Errorf("streaming per-chunk FinishReason = %v, want exactly [\"length\"] on the terminal chunk", reasons)
	}
	if resp.FinishReason != "length" {
		t.Errorf("aggregated Response.FinishReason = %q, want %q", resp.FinishReason, "length")
	}
}

// Server-side tool invocations echoed back by Gemini (toolCall/toolResponse
// parts) must be surfaced: the call as an informational-only function call so
// the tool loop does not re-execute it, and the response as a function result.
func TestServerSideToolCallAndResponsePartsSurfaced(t *testing.T) {
	body := `{
		"candidates":[{
			"content":{"role":"model","parts":[
				{"toolCall":{"id":"tc_1","toolType":"google_search","args":{"query":"weather"}}},
				{"toolResponse":{"id":"tc_1","toolType":"google_search","response":{"result":"sunny"}}}
			]},
			"finishReason":"STOP"
		}],
		"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}
	}`
	server := httptest.NewServer(captureAndRespond(t, make(chan []byte, 1), "application/json", body))
	defer server.Close()

	resp, err := newTestClient(t, server).RunText(t.Context(), "hi").Collect()
	if err != nil {
		t.Fatal(err)
	}

	var call *message.FunctionCallContent
	var result *message.FunctionResultContent
	for content := range resp.Contents() {
		switch c := content.(type) {
		case *message.FunctionCallContent:
			call = c
		case *message.FunctionResultContent:
			result = c
		}
	}
	if call == nil || !call.InformationalOnly {
		t.Fatalf("function call = %#v, want an informational-only server-side call", call)
	}
	if call.Name != "google_search" || call.CallID != "tc_1" {
		t.Errorf("call = %#v, want name google_search / id tc_1", call)
	}
	if result == nil || result.CallID != "tc_1" {
		t.Fatalf("function result = %#v, want id tc_1", result)
	}
}

// When a tool response omits its own id, it must correlate with the preceding
// tool call's id rather than getting an independent synthesized id.
func TestServerSideToolResponseInheritsCallID(t *testing.T) {
	body := `{
		"candidates":[{
			"content":{"role":"model","parts":[
				{"toolCall":{"id":"tc_9","toolType":"google_search","args":{}}},
				{"toolResponse":{"toolType":"google_search","response":{"result":"ok"}}}
			]},
			"finishReason":"STOP"
		}],
		"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}
	}`
	server := httptest.NewServer(captureAndRespond(t, make(chan []byte, 1), "application/json", body))
	defer server.Close()

	resp, err := newTestClient(t, server).RunText(t.Context(), "hi").Collect()
	if err != nil {
		t.Fatal(err)
	}
	var call *message.FunctionCallContent
	var result *message.FunctionResultContent
	for content := range resp.Contents() {
		switch c := content.(type) {
		case *message.FunctionCallContent:
			call = c
		case *message.FunctionResultContent:
			result = c
		}
	}
	if call == nil || result == nil {
		t.Fatalf("call/result missing: call=%#v result=%#v", call, result)
	}
	if result.CallID != "tc_9" || result.CallID != call.CallID {
		t.Errorf("result CallID = %q, want it to match the call id %q", result.CallID, call.CallID)
	}
}

// On the Developer API, combining a function tool with a server-side (native)
// tool must set toolConfig.includeServerSideToolInvocations so Gemini echoes its
// server-side tool interactions. It must not be set when there are no function
// declarations. Matches the Python client.
func TestIncludeServerSideToolInvocations(t *testing.T) {
	weatherTool := functool.MustNew(functool.Config{
		Name:        "get_weather",
		Description: "Get the weather for a city.",
	}, func(_ context.Context, args struct{ City string }) (string, error) {
		return "sunny", nil
	})

	requestFlag := func(t *testing.T, opts ...agent.Option) any {
		t.Helper()
		bodyCh := make(chan []byte, 1)
		server := httptest.NewServer(captureAndRespond(t, bodyCh, "application/json", minimalTextResponse("ok")))
		defer server.Close()
		if _, err := newTestClient(t, server).RunText(t.Context(), "hi", opts...).Collect(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		var req map[string]any
		if err := json.Unmarshal(<-bodyCh, &req); err != nil {
			t.Fatalf("unmarshal request body: %v", err)
		}
		flag, _ := nestedKey(req, "toolConfig", "includeServerSideToolInvocations")
		return flag
	}

	// Function tool + native tool -> flag set.
	if flag := requestFlag(t, agent.WithTool(weatherTool), agent.WithTool(&hostedtool.WebSearch{})); flag != true {
		t.Errorf("includeServerSideToolInvocations = %v, want true", flag)
	}
	// Native tool only (no function declarations) -> flag absent.
	if flag := requestFlag(t, agent.WithTool(&hostedtool.WebSearch{})); flag != nil {
		t.Errorf("includeServerSideToolInvocations = %v, want absent for native-only", flag)
	}
	// Function tool only -> flag absent.
	if flag := requestFlag(t, agent.WithTool(weatherTool)); flag != nil {
		t.Errorf("includeServerSideToolInvocations = %v, want absent for function-only", flag)
	}
}

// TestHostedTools_MappedToGenaiTools verifies that hosted tools attached via
// agent.WithTool are mapped onto their native genai.Tool entries in the outgoing
// request. Before this mapping, non-FuncTool options were silently dropped and
// the request carried no tools at all.
// Consecutive tool-role messages (e.g. accepted and rejected tool results from
// the approval path) must be coalesced into a single user content carrying all
// function responses, matching the Python client and Gemini's turn structure.
func TestConsecutiveToolMessagesCoalesced(t *testing.T) {
	bodyCh := make(chan []byte, 1)
	server := httptest.NewServer(captureAndRespond(t, bodyCh, "application/json", minimalTextResponse("ok")))
	defer server.Close()

	msgs := []*message.Message{
		{Role: message.RoleUser, Contents: message.Contents{&message.TextContent{Text: "call tools"}}},
		{Role: message.RoleAssistant, Contents: message.Contents{
			&message.FunctionCallContent{CallID: "c1", Name: "get_a", Arguments: "{}"},
			&message.FunctionCallContent{CallID: "c2", Name: "get_b", Arguments: "{}"},
		}},
		{Role: message.RoleTool, Contents: message.Contents{&message.FunctionResultContent{CallID: "c1", Result: "ra"}}},
		{Role: message.RoleTool, Contents: message.Contents{&message.FunctionResultContent{CallID: "c2", Result: "rb"}}},
	}
	if _, err := newTestClient(t, server).Run(t.Context(), msgs).Collect(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var req map[string]any
	if err := json.Unmarshal(<-bodyCh, &req); err != nil {
		t.Fatalf("unmarshal request body: %v", err)
	}
	contents, _ := req["contents"].([]any)
	// Count contents that carry function responses.
	var funcRespContents int
	var totalFuncResps int
	for _, cAny := range contents {
		c, _ := cAny.(map[string]any)
		parts, _ := c["parts"].([]any)
		has := 0
		for _, pAny := range parts {
			if p, ok := pAny.(map[string]any); ok {
				if _, ok := p["functionResponse"]; ok {
					has++
				}
			}
		}
		if has > 0 {
			funcRespContents++
			totalFuncResps += has
		}
	}
	if funcRespContents != 1 {
		t.Errorf("function responses spread across %d contents, want 1 coalesced content", funcRespContents)
	}
	if totalFuncResps != 2 {
		t.Errorf("total function responses = %d, want 2", totalFuncResps)
	}
}

func TestHostedTools_MappedToGenaiTools(t *testing.T) {
	tests := []struct {
		name    string
		tool    tool.Tool
		toolKey string
	}{
		{"web_search", &hostedtool.WebSearch{}, "googleSearch"},
		{"code_interpreter", &hostedtool.CodeInterpreter{}, "codeExecution"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			bodyCh := make(chan []byte, 1)
			server := httptest.NewServer(captureAndRespond(t, bodyCh, "application/json", minimalTextResponse("ok")))
			defer server.Close()

			a := newTestClient(t, server)

			if _, err := a.RunText(t.Context(), "hi", agent.WithTool(tc.tool)).Collect(); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			var req map[string]any
			if err := json.Unmarshal(<-bodyCh, &req); err != nil {
				t.Fatalf("unmarshal request body: %v", err)
			}
			toolsAny, ok := req["tools"].([]any)
			if !ok || len(toolsAny) == 0 {
				t.Fatalf("request missing tools or tools is not an array: %v", req["tools"])
			}
			found := false
			for _, tAny := range toolsAny {
				tMap, ok := tAny.(map[string]any)
				if !ok {
					continue
				}
				if _, ok := tMap[tc.toolKey]; ok {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("request tools missing %q entry: %v", tc.toolKey, toolsAny)
			}
		})
	}
}

// TestHostedTools_FileSearchMapping verifies that a FileSearch hosted tool is
// mapped onto a native genai fileSearch tool with its vector store names and
// (range-checked) TopK serialized. A missing case here previously allowed
// FileSearch to be silently omitted or mis-serialized.
func TestHostedTools_FileSearchMapping(t *testing.T) {
	bodyCh := make(chan []byte, 1)
	server := httptest.NewServer(captureAndRespond(t, bodyCh, "application/json", minimalTextResponse("ok")))
	defer server.Close()

	a := newTestClient(t, server)

	fileSearch := &hostedtool.FileSearch{
		Inputs: []message.Content{
			&message.HostedVectorStoreContent{VectorStoreID: "store-a"},
			&message.HostedVectorStoreContent{VectorStoreID: "store-b"},
		},
		MaximumResultCount: 7,
	}
	if _, err := a.RunText(t.Context(), "hi", agent.WithTool(fileSearch)).Collect(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var req map[string]any
	if err := json.Unmarshal(<-bodyCh, &req); err != nil {
		t.Fatalf("unmarshal request body: %v", err)
	}
	toolsAny, ok := req["tools"].([]any)
	if !ok || len(toolsAny) == 0 {
		t.Fatalf("request missing tools or tools is not an array: %v", req["tools"])
	}
	var fileSearchMap map[string]any
	for _, tAny := range toolsAny {
		tMap, ok := tAny.(map[string]any)
		if !ok {
			continue
		}
		if fsAny, ok := tMap["fileSearch"].(map[string]any); ok {
			fileSearchMap = fsAny
			break
		}
	}
	if fileSearchMap == nil {
		t.Fatalf("request tools missing fileSearch entry: %v", toolsAny)
	}

	names, _ := fileSearchMap["fileSearchStoreNames"].([]any)
	if len(names) != 2 || names[0] != "store-a" || names[1] != "store-b" {
		t.Errorf("fileSearchStoreNames = %v, want [store-a store-b]", fileSearchMap["fileSearchStoreNames"])
	}
	if topK, _ := fileSearchMap["topK"].(float64); topK != 7 {
		t.Errorf("topK = %v, want 7", fileSearchMap["topK"])
	}
}

// TestHostedTools_FileSearchInvalidTopK verifies that a negative
// MaximumResultCount is not serialized as an invalid TopK.
func TestHostedTools_FileSearchInvalidTopK(t *testing.T) {
	bodyCh := make(chan []byte, 1)
	server := httptest.NewServer(captureAndRespond(t, bodyCh, "application/json", minimalTextResponse("ok")))
	defer server.Close()

	a := newTestClient(t, server)

	fileSearch := &hostedtool.FileSearch{
		Inputs:             []message.Content{&message.HostedVectorStoreContent{VectorStoreID: "store-a"}},
		MaximumResultCount: -1,
	}
	if _, err := a.RunText(t.Context(), "hi", agent.WithTool(fileSearch)).Collect(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var req map[string]any
	if err := json.Unmarshal(<-bodyCh, &req); err != nil {
		t.Fatalf("unmarshal request body: %v", err)
	}
	toolsAny, _ := req["tools"].([]any)
	for _, tAny := range toolsAny {
		tMap, ok := tAny.(map[string]any)
		if !ok {
			continue
		}
		if fsAny, ok := tMap["fileSearch"].(map[string]any); ok {
			if _, present := fsAny["topK"]; present {
				t.Errorf("negative MaximumResultCount should not serialize topK, got %v", fsAny["topK"])
			}
		}
	}
}
