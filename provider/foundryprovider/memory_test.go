// Copyright (c) Microsoft. All rights reserved.

package foundryprovider_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/microsoft/agent-framework-go/agent"
	"github.com/microsoft/agent-framework-go/message"
	"github.com/microsoft/agent-framework-go/provider/foundryprovider"
)

func TestNewMemoryProviderPanicsWithInvalidArguments(t *testing.T) {
	tests := []struct {
		name        string
		act         func()
		wantMessage string
	}{
		{
			name: "empty endpoint",
			act: func() {
				_ = foundryprovider.NewMemoryProvider(" ", validCredential, "memory", validScope, foundryprovider.MemoryProviderConfig{})
			},
			wantMessage: "endpoint is required",
		},
		{
			name: "nil credential",
			act: func() {
				_ = foundryprovider.NewMemoryProvider(validEndpoint, nil, "memory", validScope, foundryprovider.MemoryProviderConfig{})
			},
			wantMessage: "credential is required",
		},
		{
			name: "empty memory store",
			act: func() {
				_ = foundryprovider.NewMemoryProvider(validEndpoint, validCredential, " ", validScope, foundryprovider.MemoryProviderConfig{})
			},
			wantMessage: "memory store name is required",
		},
		{
			name: "nil scope",
			act: func() {
				_ = foundryprovider.NewMemoryProvider(validEndpoint, validCredential, "memory", nil, foundryprovider.MemoryProviderConfig{})
			},
			wantMessage: "memory scope is required",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertPanics(t, tt.act, tt.wantMessage)
		})
	}
}

func TestNewMemoryProviderSucceedsWithValidParameters(t *testing.T) {
	provider := foundryprovider.NewMemoryProvider(validEndpoint, validCredential, "memory", validScope, foundryprovider.MemoryProviderConfig{})
	if provider == nil {
		t.Fatal("provider is nil")
	}
	messages, options, err := provider.Invoking(t.Context(), agent.InvokingContext{})
	if err != nil {
		t.Fatalf("Invoking error = %v", err)
	}
	if len(messages) != 0 || len(options) != 0 {
		t.Fatalf("messages/options = %d/%d, want 0/0", len(messages), len(options))
	}
}

func TestNewMemoryProviderRejectsEmptyStoreName(t *testing.T) {
	assertPanics(t, func() {
		foundryprovider.NewMemoryProvider(validEndpoint, validCredential, "", validScope, foundryprovider.MemoryProviderConfig{})
	}, "memory store name is required")
}

func TestNewMemoryProviderUsesCustomSearchInputFilter(t *testing.T) {
	called := false
	filter := func(context.Context, []*message.Message) ([]*message.Message, error) {
		called = true
		return nil, nil
	}
	provider := foundryprovider.NewMemoryProvider(validEndpoint, validCredential, "memory", validScope, foundryprovider.MemoryProviderConfig{SearchInputFilter: filter})

	_, _, err := provider.Invoking(t.Context(), agent.InvokingContext{Messages: []*message.Message{message.NewText("hello")}})
	if err != nil {
		t.Fatalf("Invoking error = %v", err)
	}
	if !called {
		t.Fatal("custom search input filter was not called")
	}
}

func TestNewMemoryProviderUsesCustomStoreFilters(t *testing.T) {
	transport := &recordingTransport{}
	transport.handle = func(req *http.Request, _ string) (*http.Response, error) {
		resp := jsonResponse(req, http.StatusAccepted, `{"update_id":"update_1","status":"queued"}`)
		resp.Header.Set("Operation-Location", validEndpoint+"/memory_stores/memory/updates/update_1?api-version=v1")
		return resp, nil
	}
	requestCalled := false
	responseCalled := false
	requestFilter := func(_ context.Context, messages []*message.Message) ([]*message.Message, error) {
		requestCalled = true
		return messages, nil
	}
	responseFilter := func(_ context.Context, messages []*message.Message) ([]*message.Message, error) {
		responseCalled = true
		return messages, nil
	}
	provider := foundryprovider.NewMemoryProvider(validEndpoint, validCredential, "memory", validScope, foundryprovider.MemoryProviderConfig{
		ClientOptions:                     azcore.ClientOptions{Transport: transport},
		StorageInputRequestMessageFilter:  requestFilter,
		StorageInputResponseMessageFilter: responseFilter,
	})

	err := provider.Invoked(t.Context(), agent.InvokedContext{
		RequestMessages:  []*message.Message{message.NewText("remember me")},
		ResponseMessages: []*message.Message{{Role: message.RoleAssistant, Contents: message.Contents{&message.TextContent{Text: "assistant text"}}}},
	})
	if err != nil {
		t.Fatalf("Invoked error = %v", err)
	}
	if !requestCalled {
		t.Fatal("custom store request filter was not called")
	}
	if !responseCalled {
		t.Fatal("custom store response filter was not called")
	}
}

func TestNewMemoryProviderStoreFiltersDefaultToExternalOnlyRequestAndPassThroughResponse(t *testing.T) {
	transport := &recordingTransport{}
	transport.handle = func(req *http.Request, _ string) (*http.Response, error) {
		resp := jsonResponse(req, http.StatusAccepted, `{"update_id":"update_1","status":"queued"}`)
		resp.Header.Set("Operation-Location", validEndpoint+"/memory_stores/memory/updates/update_1?api-version=v1")
		return resp, nil
	}
	provider := foundryprovider.NewMemoryProvider(validEndpoint, validCredential, "memory", validScope, foundryprovider.MemoryProviderConfig{
		ClientOptions: azcore.ClientOptions{Transport: transport},
	})

	// Request message with a non-external source is dropped by the default
	// ExternalOnly request filter; response message with a non-external source is
	// kept by the default PassThrough response filter.
	err := provider.Invoked(t.Context(), agent.InvokedContext{
		RequestMessages:  []*message.Message{{Role: message.RoleUser, Source: message.Source{Type: agent.SourceTypeContextProvider}, Contents: message.Contents{&message.TextContent{Text: "internal request"}}}},
		ResponseMessages: []*message.Message{{Role: message.RoleAssistant, Source: message.Source{Type: agent.SourceTypeContextProvider}, Contents: message.Contents{&message.TextContent{Text: "internal response"}}}},
	})
	if err != nil {
		t.Fatalf("Invoked error = %v", err)
	}

	requests := transport.Requests()
	if len(requests) != 1 {
		t.Fatalf("request count = %d, want 1", len(requests))
	}
	items, ok := jsonMap(t, requests[0].Body)["items"].([]any)
	if !ok || len(items) != 1 {
		t.Fatalf("items = %#v, want only the response message", items)
	}
	if items[0].(map[string]any)["role"] != "assistant" {
		t.Fatalf("item role = %#v, want assistant", items[0])
	}
}

// Static (user-profile) memories are fetched once per session with an item-less
// search and prepended to the contextual memories on every turn, matching the
// Python provider.
func TestMemoryProviderInjectsStaticMemories(t *testing.T) {
	transport := &recordingTransport{}
	transport.handle = func(req *http.Request, body string) (*http.Response, error) {
		// A populated items array marks the contextual search; the item-less
		// static search sends no items.
		if strings.Contains(body, `"items":[{`) {
			return jsonResponse(req, http.StatusOK, `{"memories":[{"memory_item":{"content":"contextual memory","kind":"procedural","memory_id":"mem_c","scope":"user-456","updated_at":1}}]}`), nil
		}
		return jsonResponse(req, http.StatusOK, `{"memories":[{"memory_item":{"content":"static profile","kind":"user_profile","memory_id":"mem_s","scope":"user-456","updated_at":1}}]}`), nil
	}
	provider := foundryprovider.NewMemoryProvider(validEndpoint, validCredential, "memory", validScope, foundryprovider.MemoryProviderConfig{
		ClientOptions: azcore.ClientOptions{Transport: transport},
		ContextPrompt: new("Memories:"),
	})
	session := &agent.Session{}

	// First turn: item-less static search + contextual search; both surfaced.
	messages, _, err := provider.Invoking(t.Context(), agent.InvokingContext{
		Messages: []*message.Message{message.NewText("what do you remember?")},
		Options:  []agent.Option{agent.WithSession(session)},
	})
	if err != nil {
		t.Fatalf("Invoking error = %v", err)
	}
	// Static memories are prepended before the contextual ones, so assert order,
	// not just presence.
	if ctx := messagesString(messages); !strings.Contains(ctx, "static profile\ncontextual memory") {
		t.Fatalf("first-turn context = %q, want static memory prepended before contextual", ctx)
	}

	// Second turn: static is cached, so no second item-less search is issued,
	// but the static memory is still prepended.
	messages, _, err = provider.Invoking(t.Context(), agent.InvokingContext{
		Messages: []*message.Message{message.NewText("again")},
		Options:  []agent.Option{agent.WithSession(session)},
	})
	if err != nil {
		t.Fatalf("Invoking error = %v", err)
	}
	if ctx := messagesString(messages); !strings.Contains(ctx, "static profile") {
		t.Fatalf("second-turn context = %q, want static memory prepended", ctx)
	}

	// One item-less static search total (turn 1) + one contextual search per turn.
	itemless := 0
	for _, r := range transport.Requests() {
		if !strings.Contains(r.Body, `"items":[{`) {
			itemless++
		}
	}
	if itemless != 1 {
		t.Fatalf("item-less static searches = %d, want 1 (cached after first turn)", itemless)
	}
}

// A failed item-less static search is attempted only once per session: the
// provider caches an empty static list and proceeds, matching the Python
// provider's one-shot semantics (test_static_memories_only_retrieved_once).
func TestMemoryProviderStaticSearchFailureNotRetried(t *testing.T) {
	transport := &recordingTransport{}
	transport.handle = func(req *http.Request, body string) (*http.Response, error) {
		if strings.Contains(body, `"items":[{`) {
			return jsonResponse(req, http.StatusOK, `{"memories":[{"memory_item":{"content":"contextual memory","kind":"procedural","memory_id":"mem_c","scope":"user-456","updated_at":1}}]}`), nil
		}
		return jsonResponse(req, http.StatusInternalServerError, `{"error":{"code":"InternalError"}}`), nil
	}
	provider := foundryprovider.NewMemoryProvider(validEndpoint, validCredential, "memory", validScope, foundryprovider.MemoryProviderConfig{
		// Disable the SDK's own retry policy so each provider-level search is
		// exactly one recorded request.
		ClientOptions: azcore.ClientOptions{Transport: transport, Retry: policy.RetryOptions{MaxRetries: -1}},
		ContextPrompt: new("Memories:"),
	})
	session := &agent.Session{}

	for turn := 1; turn <= 2; turn++ {
		messages, _, err := provider.Invoking(t.Context(), agent.InvokingContext{
			Messages: []*message.Message{message.NewText("turn")},
			Options:  []agent.Option{agent.WithSession(session)},
		})
		if err != nil {
			t.Fatalf("turn %d Invoking error = %v", turn, err)
		}
		if ctx := messagesString(messages); !strings.Contains(ctx, "contextual memory") {
			t.Fatalf("turn %d context = %q, want contextual memories despite static failure", turn, ctx)
		}
	}

	itemless := 0
	for _, r := range transport.Requests() {
		if !strings.Contains(r.Body, `"items":[{`) {
			itemless++
		}
	}
	if itemless != 1 {
		t.Fatalf("item-less static searches = %d, want 1 (failure cached, not retried)", itemless)
	}
}

func messagesString(messages []*message.Message) string {
	var b strings.Builder
	for _, m := range messages {
		b.WriteString(m.String())
	}
	return b.String()
}

func TestMemoryProviderPanicsWhenScopeIsEmptyOnUse(t *testing.T) {
	provider := foundryprovider.NewMemoryProvider(validEndpoint, validCredential, "memory", func(*agent.Session) string { return " " }, foundryprovider.MemoryProviderConfig{})
	assertPanics(t, func() {
		_, _, _ = provider.Invoking(t.Context(), agent.InvokingContext{Messages: []*message.Message{message.NewText("hello")}})
	}, "memory scope must not be empty")
}

func TestMemoryProviderInvokingSearchesAndInjectsRetrievedMemories(t *testing.T) {
	transport := &recordingTransport{}
	transport.handle = func(req *http.Request, _ string) (*http.Response, error) {
		return jsonResponse(req, http.StatusOK, `{
			"memories":[
				{"memory_item":{"content":"memory one","kind":"user_profile","memory_id":"mem_1","scope":"user-456","updated_at":1700000000}},
				{"memory_item":{"content":" memory two ","kind":"procedural","memory_id":"mem_2","scope":"user-456","updated_at":1700000001}}
			],
			"search_id":"search_1"
		}`), nil
	}
	provider := foundryprovider.NewMemoryProvider(validEndpoint, validCredential, "memory", validScope, foundryprovider.MemoryProviderConfig{
		ClientOptions: azcore.ClientOptions{Transport: transport},
		ContextPrompt: new("Memories:"),
		MaxMemories:   new(int32(2)),
	})

	messages, options, err := provider.Invoking(t.Context(), agent.InvokingContext{Messages: []*message.Message{message.NewText("what do you remember?")}})
	if err != nil {
		t.Fatalf("Invoking error = %v", err)
	}
	if len(options) != 0 {
		t.Fatalf("options length = %d, want 0", len(options))
	}
	if len(messages) != 2 {
		t.Fatalf("messages length = %d, want 2", len(messages))
	}
	if got := messages[1].String(); got != "Memories:\nmemory one\nmemory two" {
		t.Fatalf("context message = %q", got)
	}
	if messages[1].Source.Type != agent.SourceTypeContextProvider {
		t.Fatalf("context source type = %q", messages[1].Source.Type)
	}

	requests := transport.Requests()
	if len(requests) != 1 {
		t.Fatalf("request count = %d, want 1", len(requests))
	}
	req := requests[0]
	if req.Method != http.MethodPost || req.Path != "/memory_stores/memory:search_memories" {
		t.Fatalf("request = %s %s", req.Method, req.Path)
	}
	if req.Query != "api-version=v1" {
		t.Fatalf("query = %q", req.Query)
	}
	if got := req.Header.Get("Foundry-Features"); got != "MemoryStores=V1Preview" {
		t.Fatalf("Foundry-Features = %q", got)
	}
	body := jsonMap(t, req.Body)
	if body["scope"] != "user-456" {
		t.Fatalf("scope = %#v", body["scope"])
	}
	optionsBody, ok := body["options"].(map[string]any)
	if !ok || optionsBody["max_memories"] != float64(2) {
		t.Fatalf("options = %#v", body["options"])
	}
	items, ok := body["items"].([]any)
	if !ok || len(items) != 1 {
		t.Fatalf("items = %#v", body["items"])
	}
	item := items[0].(map[string]any)
	if item["role"] != "user" {
		t.Fatalf("item role = %#v", item["role"])
	}
}

// The search id returned on one turn must be sent as previous_search_id on the
// next turn (over the same session) so searches are incremental, matching the
// Python provider.
func TestMemoryProviderThreadsPreviousSearchID(t *testing.T) {
	transport := &recordingTransport{}
	transport.handle = func(req *http.Request, _ string) (*http.Response, error) {
		return jsonResponse(req, http.StatusOK, `{
			"memories":[{"memory_item":{"content":"memory one","kind":"user_profile","memory_id":"mem_1","scope":"user-456","updated_at":1700000000}}],
			"search_id":"search_1"
		}`), nil
	}
	provider := foundryprovider.NewMemoryProvider(validEndpoint, validCredential, "memory", validScope, foundryprovider.MemoryProviderConfig{
		ClientOptions: azcore.ClientOptions{Transport: transport},
		ContextPrompt: new("Memories:"),
	})

	session := &agent.Session{}
	for i := 0; i < 2; i++ {
		if _, _, err := provider.Invoking(t.Context(), agent.InvokingContext{
			Messages: []*message.Message{message.NewText("what do you remember?")},
			Options:  []agent.Option{agent.WithSession(session)},
		}); err != nil {
			t.Fatalf("Invoking[%d] error = %v", i, err)
		}
	}

	// Filter to the contextual (item-bearing) searches; the static
	// (user-profile) search issued once per session is item-less and does not
	// participate in incremental search-id threading.
	var contextual []string
	for _, r := range transport.Requests() {
		if strings.Contains(r.Body, `"items":[{`) {
			contextual = append(contextual, r.Body)
		}
	}
	if len(contextual) != 2 {
		t.Fatalf("contextual request count = %d, want 2", len(contextual))
	}
	if got := jsonMap(t, contextual[0])["previous_search_id"]; got != nil {
		t.Fatalf("first contextual request previous_search_id = %#v, want absent", got)
	}
	if got := jsonMap(t, contextual[1])["previous_search_id"]; got != "search_1" {
		t.Fatalf("second contextual request previous_search_id = %#v, want search_1", got)
	}
}

func TestMemoryProviderInvokingSearchFailureLogsAndReturnsOriginalMessages(t *testing.T) {
	transport := &recordingTransport{handle: func(req *http.Request, _ string) (*http.Response, error) {
		return jsonResponse(req, http.StatusInternalServerError, `{"error":"boom"}`), nil
	}}
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	request := message.NewText("hello")
	provider := foundryprovider.NewMemoryProvider(validEndpoint, validCredential, "memory", validScope, foundryprovider.MemoryProviderConfig{
		ClientOptions: azcore.ClientOptions{Transport: transport},
		Logger:        logger,
	})

	messages, _, err := provider.Invoking(t.Context(), agent.InvokingContext{Messages: []*message.Message{request}})
	if err != nil {
		t.Fatalf("Invoking error = %v", err)
	}
	if len(messages) != 1 || messages[0] != request {
		t.Fatalf("messages = %#v", messages)
	}
	logText := logs.String()
	if !strings.Contains(logText, "foundrymemory: failed to search memories") {
		t.Fatalf("logs = %q", logText)
	}
	if strings.Contains(logText, "user-456") {
		t.Fatalf("logs should not include scope: %q", logText)
	}
}

func TestMemoryProviderInvokingCallerCancellationPropagates(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	transport := &recordingTransport{handle: func(req *http.Request, _ string) (*http.Response, error) {
		cancel()
		return nil, context.Canceled
	}}
	provider := foundryprovider.NewMemoryProvider(validEndpoint, validCredential, "memory", validScope, foundryprovider.MemoryProviderConfig{
		ClientOptions: azcore.ClientOptions{Transport: transport},
	})

	_, _, err := provider.Invoking(ctx, agent.InvokingContext{Messages: []*message.Message{message.NewText("what do you remember?")}})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Invoking error = %v, want context.Canceled", err)
	}
}

func TestMemoryProviderInvokedUpdatesMemories(t *testing.T) {
	transport := &recordingTransport{}
	transport.handle = func(req *http.Request, _ string) (*http.Response, error) {
		resp := jsonResponse(req, http.StatusAccepted, `{"update_id":"update_1","status":"queued"}`)
		resp.Header.Set("Operation-Location", validEndpoint+"/memory_stores/memory/updates/update_1?api-version=v1")
		return resp, nil
	}
	provider := foundryprovider.NewMemoryProvider(validEndpoint, validCredential, "memory", validScope, foundryprovider.MemoryProviderConfig{
		ClientOptions: azcore.ClientOptions{Transport: transport},
		UpdateDelay:   7,
	})

	err := provider.Invoked(t.Context(), agent.InvokedContext{
		RequestMessages: []*message.Message{
			message.NewText("remember me"),
			{Role: message.RoleTool, Contents: message.Contents{&message.TextContent{Text: "skip tool"}}},
		},
		ResponseMessages: []*message.Message{{Role: message.RoleAssistant, Contents: message.Contents{&message.TextContent{Text: "assistant text"}}}},
	})
	if err != nil {
		t.Fatalf("Invoked error = %v", err)
	}

	requests := transport.Requests()
	if len(requests) != 1 {
		t.Fatalf("request count = %d, want 1", len(requests))
	}
	req := requests[0]
	if req.Method != http.MethodPost || req.Path != "/memory_stores/memory:update_memories" {
		t.Fatalf("request = %s %s", req.Method, req.Path)
	}
	if got := req.Header.Get("Foundry-Features"); got != "MemoryStores=V1Preview" {
		t.Fatalf("Foundry-Features = %q", got)
	}
	body := jsonMap(t, req.Body)
	if body["scope"] != "user-456" {
		t.Fatalf("scope = %#v", body["scope"])
	}
	if body["update_delay"] != float64(7) {
		t.Fatalf("update_delay = %#v", body["update_delay"])
	}
	items, ok := body["items"].([]any)
	if !ok || len(items) != 2 {
		t.Fatalf("items = %#v", body["items"])
	}
	if items[0].(map[string]any)["role"] != "user" || items[1].(map[string]any)["role"] != "assistant" {
		t.Fatalf("items = %#v", items)
	}
	if got := contentPartType(t, items[0]); got != "input_text" {
		t.Fatalf("user content type = %q, want input_text", got)
	}
	if got := contentPartType(t, items[1]); got != "output_text" {
		t.Fatalf("assistant content type = %q, want output_text", got)
	}
}

func contentPartType(t *testing.T, item any) string {
	t.Helper()
	content, ok := item.(map[string]any)["content"].([]any)
	if !ok || len(content) == 0 {
		t.Fatalf("item content = %#v", item)
	}
	partType, _ := content[0].(map[string]any)["type"].(string)
	return partType
}

func TestMemoryProviderInvokedSkipsStoreWhenInvocationFailed(t *testing.T) {
	transport := &recordingTransport{}
	provider := foundryprovider.NewMemoryProvider(validEndpoint, validCredential, "memory", validScope, foundryprovider.MemoryProviderConfig{
		ClientOptions: azcore.ClientOptions{Transport: transport},
	})

	if err := provider.Invoked(t.Context(), agent.InvokedContext{RequestMessages: []*message.Message{message.NewText("remember me")}, Err: errors.New("run failed")}); err != nil {
		t.Fatalf("Invoked error = %v", err)
	}
	if got := len(transport.Requests()); got != 0 {
		t.Fatalf("request count = %d, want 0", got)
	}
}

func TestMemoryProviderInvokedLogsUpdateFailureAndDoesNotReturnError(t *testing.T) {
	expected := errors.New("update failed")
	transport := &recordingTransport{handle: func(*http.Request, string) (*http.Response, error) {
		return nil, expected
	}}
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	provider := foundryprovider.NewMemoryProvider(validEndpoint, validCredential, "memory", validScope, foundryprovider.MemoryProviderConfig{
		ClientOptions: azcore.ClientOptions{Transport: transport},
		Logger:        logger,
	})

	err := provider.Invoked(t.Context(), agent.InvokedContext{RequestMessages: []*message.Message{message.NewText("remember me")}})
	if err != nil {
		t.Fatalf("Invoked error = %v", err)
	}
	logText := logs.String()
	if !strings.Contains(logText, "foundrymemory: failed to update memories") || !strings.Contains(logText, expected.Error()) {
		t.Fatalf("logs = %q", logText)
	}
	if strings.Contains(logText, "user-456") {
		t.Fatalf("logs should not include scope: %q", logText)
	}
}

func TestMemoryProviderInvokedCallerCancellationPropagates(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	transport := &recordingTransport{handle: func(req *http.Request, _ string) (*http.Response, error) {
		cancel()
		return nil, context.Canceled
	}}
	provider := foundryprovider.NewMemoryProvider(validEndpoint, validCredential, "memory", validScope, foundryprovider.MemoryProviderConfig{
		ClientOptions: azcore.ClientOptions{Transport: transport},
	})

	err := provider.Invoked(ctx, agent.InvokedContext{RequestMessages: []*message.Message{message.NewText("remember me")}})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Invoked error = %v, want context.Canceled", err)
	}
}

func TestMemoryProviderEnsureMemoryStoreCreated(t *testing.T) {
	description := "team memory"
	tests := []struct {
		name        string
		description *string
		handle      func(req *http.Request, body string) (*http.Response, error)
		wantErr     bool
		wantPaths   []string
	}{
		{
			name: "store exists returns nil without create",
			handle: func(req *http.Request, _ string) (*http.Response, error) {
				return jsonResponse(req, http.StatusOK, `{"name":"memory"}`), nil
			},
			wantPaths: []string{"/memory_stores/memory"},
		},
		{
			name:        "store missing creates default store",
			description: &description,
			handle: func(req *http.Request, _ string) (*http.Response, error) {
				if req.Method == http.MethodGet {
					return jsonResponse(req, http.StatusNotFound, `{"error":{"code":"NotFound"}}`), nil
				}
				return jsonResponse(req, http.StatusOK, `{"name":"memory"}`), nil
			},
			wantPaths: []string{"/memory_stores/memory", "/memory_stores"},
		},
		{
			name:        "concurrent create conflict is treated as no-op",
			description: &description,
			handle: func(req *http.Request, _ string) (*http.Response, error) {
				if req.Method == http.MethodGet {
					return jsonResponse(req, http.StatusNotFound, `{"error":{"code":"NotFound"}}`), nil
				}
				return jsonResponse(req, http.StatusConflict, `{"error":{"code":"Conflict"}}`), nil
			},
			wantPaths: []string{"/memory_stores/memory", "/memory_stores"},
		},
		{
			name: "non-404 error is propagated",
			handle: func(req *http.Request, _ string) (*http.Response, error) {
				return jsonResponse(req, http.StatusInternalServerError, `{"error":{"code":"Boom"}}`), nil
			},
			wantErr:   true,
			wantPaths: []string{"/memory_stores/memory"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			transport := &recordingTransport{handle: tt.handle}
			provider := foundryprovider.NewMemoryProvider(validEndpoint, validCredential, "memory", validScope, foundryprovider.MemoryProviderConfig{
				ClientOptions: azcore.ClientOptions{Transport: transport, Retry: policy.RetryOptions{MaxRetries: -1}},
			})

			err := provider.EnsureMemoryStoreCreated(t.Context(), "gpt-4o-mini", "text-embedding-3-small", tt.description)
			if tt.wantErr != (err != nil) {
				t.Fatalf("EnsureMemoryStoreCreated error = %v, wantErr = %v", err, tt.wantErr)
			}

			requests := transport.Requests()
			if len(requests) != len(tt.wantPaths) {
				t.Fatalf("request count = %d, want %d", len(requests), len(tt.wantPaths))
			}
			for i, want := range tt.wantPaths {
				if requests[i].Path != want {
					t.Fatalf("request[%d] path = %q, want %q", i, requests[i].Path, want)
				}
			}
			if requests[0].Method != http.MethodGet {
				t.Fatalf("first request method = %q, want GET", requests[0].Method)
			}

			if len(tt.wantPaths) != 2 {
				return
			}
			post := requests[1]
			if post.Method != http.MethodPost {
				t.Fatalf("second request method = %q, want POST", post.Method)
			}
			body := jsonMap(t, post.Body)
			if body["name"] != "memory" || body["description"] != "team memory" {
				t.Fatalf("create body = %#v", body)
			}
			definition, ok := body["definition"].(map[string]any)
			if !ok {
				t.Fatalf("definition = %#v", body["definition"])
			}
			if definition["chat_model"] != "gpt-4o-mini" || definition["embedding_model"] != "text-embedding-3-small" {
				t.Fatalf("definition = %#v", definition)
			}
		})
	}
}

func TestMemoryProviderEnsureStoredMemoriesDeletedDeletesScope(t *testing.T) {
	transport := &recordingTransport{handle: func(req *http.Request, _ string) (*http.Response, error) {
		return jsonResponse(req, http.StatusOK, `{"deleted_count":3}`), nil
	}}
	provider := foundryprovider.NewMemoryProvider(validEndpoint, validCredential, "memory", validScope, foundryprovider.MemoryProviderConfig{
		ClientOptions: azcore.ClientOptions{Transport: transport},
	})

	if err := provider.EnsureStoredMemoriesDeleted(t.Context(), nil); err != nil {
		t.Fatalf("EnsureStoredMemoriesDeleted error = %v", err)
	}

	requests := transport.Requests()
	if len(requests) != 1 {
		t.Fatalf("request count = %d, want 1", len(requests))
	}
	req := requests[0]
	if req.Method != http.MethodPost || req.Path != "/memory_stores/memory:delete_scope" {
		t.Fatalf("request = %s %s", req.Method, req.Path)
	}
	if got := req.Header.Get("Foundry-Features"); got != "MemoryStores=V1Preview" {
		t.Fatalf("Foundry-Features = %q", got)
	}
	if body := jsonMap(t, req.Body); body["scope"] != "user-456" {
		t.Fatalf("scope = %#v", body["scope"])
	}
}

func TestMemoryProviderEnsureStoredMemoriesDeletedTreatsNotFoundAsSuccess(t *testing.T) {
	transport := &recordingTransport{handle: func(req *http.Request, _ string) (*http.Response, error) {
		return jsonResponse(req, http.StatusNotFound, `{"error":{"code":"NotFound","message":"scope not found"}}`), nil
	}}
	provider := foundryprovider.NewMemoryProvider(validEndpoint, validCredential, "memory", validScope, foundryprovider.MemoryProviderConfig{
		ClientOptions: azcore.ClientOptions{Transport: transport},
	})

	if err := provider.EnsureStoredMemoriesDeleted(t.Context(), nil); err != nil {
		t.Fatalf("EnsureStoredMemoriesDeleted error = %v", err)
	}

	requests := transport.Requests()
	if len(requests) != 1 {
		t.Fatalf("request count = %d, want 1", len(requests))
	}
	req := requests[0]
	if req.Method != http.MethodPost || req.Path != "/memory_stores/memory:delete_scope" {
		t.Fatalf("request = %s %s", req.Method, req.Path)
	}
	if got := req.Header.Get("Foundry-Features"); got != "MemoryStores=V1Preview" {
		t.Fatalf("Foundry-Features = %q", got)
	}
	if body := jsonMap(t, req.Body); body["scope"] != "user-456" {
		t.Fatalf("scope = %#v", body["scope"])
	}
}

func TestMemoryProviderEnsureStoredMemoriesDeletedSurfacesOtherErrors(t *testing.T) {
	transport := &recordingTransport{handle: func(req *http.Request, _ string) (*http.Response, error) {
		return jsonResponse(req, http.StatusInternalServerError, `{"error":{"code":"InternalError","message":"boom"}}`), nil
	}}
	provider := foundryprovider.NewMemoryProvider(validEndpoint, validCredential, "memory", validScope, foundryprovider.MemoryProviderConfig{
		ClientOptions: azcore.ClientOptions{Transport: transport},
	})

	err := provider.EnsureStoredMemoriesDeleted(t.Context(), nil)
	if err == nil {
		t.Fatal("expected error")
	}
	respErr, ok := errors.AsType[*azcore.ResponseError](err)
	if !ok || respErr.StatusCode != http.StatusInternalServerError {
		t.Fatalf("error = %v", err)
	}
}

func TestMemoryProviderEnsureStoredMemoriesDeletedPanicsWhenScopeIsEmpty(t *testing.T) {
	provider := foundryprovider.NewMemoryProvider(validEndpoint, validCredential, "memory", func(*agent.Session) string { return " " }, foundryprovider.MemoryProviderConfig{})
	assertPanics(t, func() {
		_ = provider.EnsureStoredMemoriesDeleted(t.Context(), nil)
	})
}

func validScope(*agent.Session) string { return "user-456" }

// Deleting a scope's stored memories must also drop the session's cached static
// memories, so the next turn does not inject a profile that no longer exists.
func TestMemoryProviderEnsureStoredMemoriesDeletedClearsStaticCache(t *testing.T) {
	for _, deleteStatus := range []int{http.StatusOK, http.StatusNotFound} {
		t.Run(http.StatusText(deleteStatus), func(t *testing.T) {
			deleted := false
			transport := &recordingTransport{}
			transport.handle = func(req *http.Request, _ string) (*http.Response, error) {
				if strings.HasSuffix(req.URL.Path, ":delete_scope") {
					deleted = true
					return jsonResponse(req, deleteStatus, `{"deleted_count":1}`), nil
				}
				if deleted {
					return jsonResponse(req, http.StatusOK, `{"memories":[]}`), nil
				}
				return jsonResponse(req, http.StatusOK, `{"memories":[{"memory_item":{"content":"static profile","kind":"user_profile","memory_id":"mem_s","scope":"user-456","updated_at":1}}]}`), nil
			}
			provider := foundryprovider.NewMemoryProvider(validEndpoint, validCredential, "memory", validScope, foundryprovider.MemoryProviderConfig{
				ClientOptions: azcore.ClientOptions{Transport: transport},
				ContextPrompt: new("Memories:"),
			})
			session := &agent.Session{}
			invoke := func() string {
				t.Helper()
				messages, _, err := provider.Invoking(t.Context(), agent.InvokingContext{
					Messages: []*message.Message{message.NewText("hello")},
					Options:  []agent.Option{agent.WithSession(session)},
				})
				if err != nil {
					t.Fatalf("Invoking error = %v", err)
				}
				return messagesString(messages)
			}

			if ctx := invoke(); !strings.Contains(ctx, "static profile") {
				t.Fatalf("context before delete = %q, want static profile", ctx)
			}
			if err := provider.EnsureStoredMemoriesDeleted(t.Context(), session); err != nil {
				t.Fatalf("EnsureStoredMemoriesDeleted error = %v", err)
			}
			if ctx := invoke(); strings.Contains(ctx, "static profile") {
				t.Fatalf("context after delete = %q, want deleted static profile not injected", ctx)
			}
		})
	}
}

// A caller cancellation during the static search must surface the error and
// leave the session uninitialized, so a later turn fetches the static profile.
func TestMemoryProviderStaticSearchCallerCancellationNotCached(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	canceled := false
	transport := &recordingTransport{}
	transport.handle = func(req *http.Request, _ string) (*http.Response, error) {
		if !canceled {
			canceled = true
			cancel()
			return nil, context.Canceled
		}
		return jsonResponse(req, http.StatusOK, `{"memories":[{"memory_item":{"content":"static profile","kind":"user_profile","memory_id":"mem_s","scope":"user-456","updated_at":1}}]}`), nil
	}
	provider := foundryprovider.NewMemoryProvider(validEndpoint, validCredential, "memory", validScope, foundryprovider.MemoryProviderConfig{
		ClientOptions: azcore.ClientOptions{Transport: transport},
		ContextPrompt: new("Memories:"),
	})
	session := &agent.Session{}

	// No contextual search items, so only the static search runs.
	_, _, err := provider.Invoking(ctx, agent.InvokingContext{Options: []agent.Option{agent.WithSession(session)}})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Invoking error = %v, want context.Canceled", err)
	}

	messages, _, err := provider.Invoking(t.Context(), agent.InvokingContext{Options: []agent.Option{agent.WithSession(session)}})
	if err != nil {
		t.Fatalf("Invoking error = %v", err)
	}
	if got := messagesString(messages); !strings.Contains(got, "static profile") {
		t.Fatalf("context after cancellation = %q, want static profile fetched on the next turn", got)
	}
}

// Store names are scoped to a Foundry project, so two providers sharing a
// session, store name and scope but targeting different project endpoints must
// not reuse each other's static memories.
func TestMemoryProviderStaticCacheScopedByProjectEndpoint(t *testing.T) {
	newProvider := func(endpoint, profile string) (*foundryprovider.MemoryProvider, *recordingTransport) {
		transport := &recordingTransport{}
		transport.handle = func(req *http.Request, _ string) (*http.Response, error) {
			return jsonResponse(req, http.StatusOK, `{"memories":[{"memory_item":{"content":"`+profile+`","kind":"user_profile","memory_id":"mem_s","scope":"user-456","updated_at":1}}]}`), nil
		}
		return foundryprovider.NewMemoryProvider(endpoint, validCredential, "memory", validScope, foundryprovider.MemoryProviderConfig{
			ClientOptions: azcore.ClientOptions{Transport: transport},
			ContextPrompt: new("Memories:"),
		}), transport
	}
	first, _ := newProvider("https://project-a.example.test", "profile from project a")
	second, secondTransport := newProvider("https://project-b.example.test", "profile from project b")
	session := &agent.Session{}

	for _, tc := range []struct {
		provider *foundryprovider.MemoryProvider
		want     string
	}{
		{first, "profile from project a"},
		{second, "profile from project b"},
	} {
		messages, _, err := tc.provider.Invoking(t.Context(), agent.InvokingContext{Options: []agent.Option{agent.WithSession(session)}})
		if err != nil {
			t.Fatalf("Invoking error = %v", err)
		}
		if got := messagesString(messages); !strings.Contains(got, tc.want) || strings.Count(got, "profile from") != 1 {
			t.Fatalf("context = %q, want only %q", got, tc.want)
		}
	}
	if n := len(secondTransport.Requests()); n != 1 {
		t.Fatalf("second provider requests = %d, want 1 static search of its own project", n)
	}
}
