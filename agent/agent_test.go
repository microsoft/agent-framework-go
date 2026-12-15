// Copyright (c) Microsoft. All rights reserved.

package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/microsoft/agent-framework-go/agent"
	"github.com/microsoft/agent-framework-go/agent/harness/toolautocall"
	responseformat "github.com/microsoft/agent-framework-go/format"
	"github.com/microsoft/agent-framework-go/format/jsonformat"
	"github.com/microsoft/agent-framework-go/internal/agenttest"
	"github.com/microsoft/agent-framework-go/message"
	"github.com/microsoft/agent-framework-go/provider/openaiprovider"
	"github.com/microsoft/agent-framework-go/tool"
	"github.com/microsoft/agent-framework-go/tool/functool"
	"github.com/openai/openai-go/v3"
)

type stubTool struct {
	name string
}

// pausableRun issues the test's initial provider update on demand. Resume
// fixtures go through the same Agent.Run and session as the request under test.
type pauseUpdate struct{ *agent.ResponseUpdate }

func (u pauseUpdate) MAFValue() any { return u.ResponseUpdate }

func pauseWith(u *agent.ResponseUpdate) agent.Option { return pauseUpdate{u} }

func pausableRun(run agent.RunFunc) agent.RunFunc {
	return func(ctx context.Context, messages []*message.Message, options ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		if u, ok := agent.GetOption(options, pauseWith); ok {
			return func(yield func(*agent.ResponseUpdate, error) bool) { yield(u, nil) }
		}
		return run(ctx, messages, options...)
	}
}

func pauseRun(t *testing.T, a *agent.Agent, session *agent.Session, inputs []*message.Message, u *agent.ResponseUpdate) string {
	t.Helper()
	for update, err := range a.Run(t.Context(), inputs, agent.WithSession(session), agent.Stream(true), agent.AllowBackgroundResponses(true), pauseWith(u)) {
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

func TestAgentMetadata_Constructor_WithProviderName_SetsProperty(t *testing.T) {
	var runner agenttest.Runner
	a := agent.New(agent.ProviderConfig{
		ProviderName: "TestProvider",
		Run:          runner.Run,
	}, agent.Config{})
	if got := a.ProviderName(); got != "TestProvider" {
		t.Fatalf("ProviderName() = %q, want TestProvider", got)
	}
}

func TestAgent_Name_ReturnsValueFromConfig(t *testing.T) {
	var runner agenttest.Runner
	a := agent.New(agent.ProviderConfig{Run: runner.Run}, agent.Config{
		Name: "TestAgentName", Description: "TestAgentDescription",
	})
	if got := a.Name(); got != "TestAgentName" {
		t.Fatalf("Name() = %q, want TestAgentName", got)
	}
}

func TestAgent_Description_ReturnsValueFromConfig(t *testing.T) {
	var runner agenttest.Runner
	a := agent.New(agent.ProviderConfig{Run: runner.Run}, agent.Config{
		Name: "TestAgentName", Description: "TestAgentDescription",
	})
	if got := a.Description(); got != "TestAgentDescription" {
		t.Fatalf("Description() = %q, want TestAgentDescription", got)
	}
}

func TestAgent_ID_IsStable(t *testing.T) {
	var runner agenttest.Runner
	a := agent.New(agent.ProviderConfig{Run: runner.Run}, agent.Config{})
	id := a.ID()
	if id == "" || a.ID() != id {
		t.Fatalf("ID() = %q, subsequent ID() = %q; want stable non-empty ID", id, a.ID())
	}
}

func TestAgent_ID_UsesConfiguredID(t *testing.T) {
	var runner agenttest.Runner
	a := agent.New(agent.ProviderConfig{Run: runner.Run}, agent.Config{ID: "test-agent-id"})
	if got := a.ID(); got != "test-agent-id" {
		t.Fatalf("ID() = %q, want test-agent-id", got)
	}
}

func TestAgent_InvokeWithoutMessageCallsRunWithEmptyMessages(t *testing.T) {
	testAgentInvocation(t, "none", false)
}

func TestAgent_InvokeWithStringMessageCallsRunWithOneMessage(t *testing.T) {
	testAgentInvocation(t, "text", false)
}

func TestAgent_InvokeWithSingleMessageCallsRunWithSameMessage(t *testing.T) {
	testAgentInvocation(t, "message", false)
}

func TestAgent_InvokeStreamingWithoutMessageCallsRunWithEmptyMessages(t *testing.T) {
	testAgentInvocation(t, "none", true)
}

func TestAgent_InvokeStreamingWithStringMessageCallsRunWithOneMessage(t *testing.T) {
	testAgentInvocation(t, "text", true)
}

func TestAgent_InvokeStreamingWithSingleMessageCallsRunWithSameMessage(t *testing.T) {
	testAgentInvocation(t, "message", true)
}

func testAgentInvocation(t *testing.T, inputKind string, streaming bool) {
	t.Helper()
	session := agenttest.CreateSession()
	input := message.NewText("Hello, Agent!")
	providerCalls := 0
	a := agent.New(agent.ProviderConfig{
		Run: func(_ context.Context, messages []*message.Message, options ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
			providerCalls++
			gotSession, ok := agent.GetOption(options, agent.WithSession)
			if !ok || gotSession != session {
				t.Errorf("provider session = %p, want %p", gotSession, session)
			}
			gotStream, ok := agent.GetOption(options, agent.Stream)
			if !ok || gotStream != streaming {
				t.Errorf("provider stream = (%v, %v), want (%v, true)", gotStream, ok, streaming)
			}
			switch inputKind {
			case "none":
				if len(messages) != 0 {
					t.Errorf("provider messages = %v, want empty", messages)
				}
			case "text":
				if len(messages) != 1 || messages[0].Role != message.RoleUser || messages[0].String() != "Hello, Agent!" {
					t.Errorf("provider messages = %v, want one user text message", messages)
				}
			case "message":
				if len(messages) != 1 || messages[0] != input {
					t.Errorf("provider messages = %v, want original message", messages)
				}
			default:
				t.Fatalf("unknown input kind %q", inputKind)
			}
			return func(yield func(*agent.ResponseUpdate, error) bool) {
				yield(&agent.ResponseUpdate{
					Role: message.RoleAssistant, Contents: message.Contents{&message.TextContent{Text: "Hi"}},
				}, nil)
			}
		},
	}, agent.Config{})

	options := []agent.Option{agent.WithSession(session), agent.Stream(streaming)}
	var updates agent.ResponseStream
	switch inputKind {
	case "none":
		updates = a.Run(t.Context(), nil, options...)
	case "text":
		updates = a.RunText(t.Context(), input.String(), options...)
	case "message":
		updates = a.RunMessage(t.Context(), input, options...)
	}
	if streaming {
		count := 0
		for update, err := range updates {
			if err != nil {
				t.Fatal(err)
			}
			count++
			if got := update.String(); got != "Hi" {
				t.Errorf("streamed text = %q, want Hi", got)
			}
		}
		if count != 1 {
			t.Errorf("streamed updates = %d, want 1", count)
		}
	} else {
		resp, err := updates.Collect()
		if err != nil {
			t.Fatal(err)
		}
		if got := resp.String(); got != "Hi" {
			t.Errorf("response text = %q, want Hi", got)
		}
	}
	if providerCalls != 1 {
		t.Errorf("provider calls = %d, want 1", providerCalls)
	}
}

func TestFunctionInvocationMiddleware_Composition(t *testing.T) {
	toolFailure := errors.New("tool failed")
	for _, tc := range []struct {
		name      string
		short     bool
		replace   bool
		direct    bool
		toolError error
	}{
		{name: "arguments and result replacement"},
		{name: "function replacement", replace: true},
		{name: "direct replacement bypasses remaining hooks", replace: true, direct: true},
		{name: "error propagation", toolError: toolFailure},
		{name: "short circuit", short: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var order []string
			fn := functool.MustNew(functool.Config{Name: "lookup", Description: "Look up a value"}, func(_ context.Context, args struct {
				Value string `json:"value"`
			},
			) (string, error) {
				order = append(order, "tool")
				if tc.replace {
					t.Fatal("original tool invoked after middleware replaced it")
				}
				if args.Value != "changed" {
					t.Errorf("tool argument = %q, want changed", args.Value)
				}
				return args.Value, tc.toolError
			})
			replacement := functool.MustNew(functool.Config{Name: "lookup", Description: "Look up a value"}, func(_ context.Context, args struct {
				Value string `json:"value"`
			},
			) (string, error) {
				order = append(order, "replacement tool")
				if args.Value != "changed" {
					t.Errorf("replacement tool argument = %q, want changed", args.Value)
				}
				return "replacement " + args.Value, tc.toolError
			})
			first := agent.Hooks{Function: func(next func(context.Context) (any, error), ctx context.Context, invocation *agent.FunctionInvocationContext) (any, error) {
				order = append(order, "first before")
				if invocation.Function != fn || invocation.Arguments != `{"value":"original"}` || invocation.CallID != "" {
					t.Errorf("unexpected direct invocation: %#v", invocation)
				}
				if tc.short {
					return "cached", nil
				}
				if tc.replace {
					invocation.Function = replacement
				}
				invocation.Arguments = `{"value":"changed"}`
				if tc.direct {
					return invocation.Function.Call(ctx, invocation.Arguments)
				}
				result, err := next(ctx)
				order = append(order, "first after")
				if tc.replace && invocation.Function != replacement {
					t.Errorf("function restored before middleware returned: got %v, want replacement", invocation.Function)
				}
				if err != nil {
					return nil, err
				}
				return "wrapped " + result.(string), nil
			}}

			second := agent.Hooks{Function: func(next func(context.Context) (any, error), ctx context.Context, invocation *agent.FunctionInvocationContext) (any, error) {
				order = append(order, "second before")
				if tc.replace && invocation.Function != replacement {
					t.Error("later middleware did not receive the replacement")
				}
				result, err := next(ctx)
				order = append(order, "second after")
				return result, err
			}}

			other := stubTool{name: "hosted"}
			options := []agent.Option{agent.WithTool(fn), agent.WithTool(other), agent.WithTool(nil)}
			provider := agent.NewContextProvider(agent.ContextProviderConfig{SourceID: "tools", Provide: func(context.Context, agent.InvokingContext) ([]*message.Message, []agent.Option, error) {
				return nil, options, nil
			}})
			checkTools := func(_ context.Context, _ []*message.Message, opts ...agent.Option) {
				tools := slices.Collect(agent.AllOptions(opts, agent.WithTool))
				if len(tools) != 2 || tools[0] != fn || tools[1] != other {
					t.Fatalf("provider tools changed: %v", tools)
				}
			}
			var runner agenttest.Runner
			middlewares := []agent.Middleware{first, nil, second}
			a := agent.New(agent.ProviderConfig{
				Run: runner.Run, RunLoop: toolautocall.New(toolautocall.Config{}),
			}, agent.Config{
				ContextProviders: []agent.ContextProvider{provider},
				Middlewares:      middlewares,
			})
			// Registration owns a copy; later changes to the caller's slice must not affect it.
			middlewares[0] = nil
			for range 2 {
				order = nil
				runner = agenttest.Runner{Responses: agenttest.NewResponseBuilder(checkTools).
					AddFunctionCall("", "lookup", `{"value":"original"}`).
					NewTurn(checkTools).AddText("done").Build()}
				var results []*message.FunctionResultContent
				for update, err := range a.RunText(t.Context(), "start") {
					if err != nil {
						t.Fatal(err)
					}
					for _, content := range update.Contents {
						if result, ok := content.(*message.FunctionResultContent); ok {
							results = append(results, result)
						}
					}
				}
				if len(results) != 1 || !errors.Is(results[0].Error, tc.toolError) {
					t.Fatalf("results = %v, want one result with error %v", results, tc.toolError)
				}
				wantResult := "wrapped changed"
				wantOrder := []string{"first before", "second before", "tool", "second after", "first after"}
				if tc.replace {
					wantResult = "wrapped replacement changed"
					wantOrder = []string{"first before", "second before", "replacement tool", "second after", "first after"}
				}
				if tc.direct {
					wantResult = "replacement changed"
					wantOrder = []string{"first before", "replacement tool"}
				}
				if tc.short {
					wantResult = "cached"
					wantOrder = []string{"first before"}
				}
				if tc.toolError == nil && results[0].Result != wantResult {
					t.Errorf("result = %v, want %q", results[0].Result, wantResult)
				}
				if !slices.Equal(order, wantOrder) {
					t.Errorf("callback order = %v, want %v", order, wantOrder)
				}
			}
			if original, _ := agent.GetOption(options[:1], agent.WithTool); original != fn {
				t.Error("middleware mutated the context provider's options")
			}
		})
	}
}

func TestFunctionInvocationMiddleware_RejectsNilFunctionBeforeInnerMiddleware(t *testing.T) {
	fn := functool.MustNew(functool.Config{Name: "lookup"}, func(context.Context, struct{}) (string, error) {
		t.Fatal("original tool invoked despite nil replacement")
		return "", nil
	})
	outer := agent.Hooks{Function: func(next func(context.Context) (any, error), ctx context.Context, invocation *agent.FunctionInvocationContext) (any, error) {
		invocation.Function = nil
		return next(ctx)
	}}
	inner := agent.Hooks{Function: func(func(context.Context) (any, error), context.Context, *agent.FunctionInvocationContext) (any, error) {
		t.Fatal("inner middleware received a nil function")
		return nil, nil
	}}
	runner := agenttest.Runner{Responses: agenttest.NewResponseBuilder().AddFunctionCall("", "lookup", `{}`).Build()}
	a := agent.New(agent.ProviderConfig{
		Run: runner.Run, RunLoop: toolautocall.New(toolautocall.Config{MaximumConsecutiveErrorsPerRequest: new(0)}),
	}, agent.Config{Tools: []tool.Tool{fn}, Middlewares: []agent.Middleware{outer, inner}})
	if _, err := a.RunText(t.Context(), "start").Collect(); err == nil || err.Error() != "agent: function invocation middleware called next with nil function" {
		t.Fatalf("unexpected error for nil replacement: %v", err)
	}
}

func (t stubTool) Name() string {
	return t.name
}

func (t stubTool) Description() string {
	return t.name
}

type prependMiddleware struct {
	prependMessages []*message.Message
	instructions    string
	runCalls        int
	lastSession     *agent.Session
}

func (m *prependMiddleware) Run(next agent.RunFunc, ctx context.Context, messages []*message.Message, opts ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
	m.runCalls++
	if session, ok := agent.GetOption(opts, agent.WithSession); ok {
		m.lastSession = session
	}
	msgForNext := make([]*message.Message, 0, len(m.prependMessages)+1+len(messages))
	msgForNext = append(msgForNext, m.prependMessages...)
	if m.instructions != "" {
		msgForNext = append(msgForNext, &message.Message{
			Role: message.RoleSystem,
			Contents: []message.Content{
				&message.TextContent{Text: m.instructions},
			},
		})
	}
	msgForNext = append(msgForNext, messages...)
	return next(ctx, msgForNext, opts...)
}

type errorMiddleware struct {
	err error
}

func (m *errorMiddleware) Run(_ agent.RunFunc, _ context.Context, _ []*message.Message, _ ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
	return func(yield func(*agent.ResponseUpdate, error) bool) {
		yield(nil, m.err)
	}
}

type trackingMiddleware struct {
	runCalls int
	lastErr  error
}

func (m *trackingMiddleware) Run(next agent.RunFunc, ctx context.Context, messages []*message.Message, opts ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
	m.runCalls++
	return func(yield func(*agent.ResponseUpdate, error) bool) {
		for update, err := range next(ctx, messages, opts...) {
			if err != nil {
				m.lastErr = err
			}
			if !yield(update, err) {
				return
			}
		}
	}
}

func failRunFunc(runErr error) func(_ context.Context, _ []*message.Message, _ ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
	return func(_ context.Context, _ []*message.Message, _ ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		return func(yield func(*agent.ResponseUpdate, error) bool) {
			yield(nil, runErr)
		}
	}
}

func messageStrings(messages []*message.Message) []string {
	strings := make([]string, 0, len(messages))
	for _, msg := range messages {
		strings = append(strings, msg.String())
	}
	return strings
}

func newGenericTestAgent(runFn func(context.Context, []*message.Message, ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error], middlewares []agent.Middleware, runOptions ...agent.Option) *agent.Agent {
	return agent.New(agent.ProviderConfig{
		Run: runFn,
	}, agent.Config{
		ID: "test-agent", Name: "test-agent",
		Middlewares: middlewares,
		RunOptions:  runOptions,
	})
}

func TestNew_IgnoresNilMiddleware(t *testing.T) {
	var providerCalls, agentMiddlewareCalls, providerMiddlewareCalls int
	run := func(context.Context, []*message.Message, ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		providerCalls++
		return func(func(*agent.ResponseUpdate, error) bool) {}
	}
	agentMiddleware := agent.Hooks{Agent: func(next agent.RunFunc, ctx context.Context, messages []*message.Message, options ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		agentMiddlewareCalls++
		return next(ctx, messages, options...)
	}}

	providerMiddleware := agent.Hooks{Provider: func(next agent.RunFunc, ctx context.Context, messages []*message.Message, options ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		providerMiddlewareCalls++
		return next(ctx, messages, options...)
	}}

	a := agent.New(agent.ProviderConfig{Run: run}, agent.Config{
		Middlewares: []agent.Middleware{nil, agentMiddleware, agent.Hooks{}, providerMiddleware, nil},
	})
	if _, err := a.RunText(t.Context(), "hello", agent.WithMiddleware(agent.Hooks{})).Collect(); err != nil {
		t.Fatalf("RunText() error = %v", err)
	}
	if providerCalls != 1 || agentMiddlewareCalls != 1 || providerMiddlewareCalls != 1 {
		t.Fatalf("calls = provider:%d agent middleware:%d provider middleware:%d, want all 1", providerCalls, agentMiddlewareCalls, providerMiddlewareCalls)
	}
}

func TestAgentSession_DefaultServiceIDIsEmpty(t *testing.T) {
	session := &agent.Session{}
	if got := session.ServiceID(); got != "" {
		t.Fatalf("ServiceID() = %q, want empty", got)
	}
}

func TestAgentSession_ServiceIDRoundtrips(t *testing.T) {
	session := &agent.Session{}
	session.SetServiceID("test-session-id")
	if got := session.ServiceID(); got != "test-session-id" {
		t.Fatalf("ServiceID() = %q, want test-session-id", got)
	}
}

func TestAgentSession_DeserializeRejectsArray(t *testing.T) {
	var session agent.Session
	if err := json.Unmarshal([]byte(`[42]`), &session); err == nil {
		t.Fatal("expected an error decoding an array as a session")
	}
}

func TestAgentSession_DeserializeRestoresHistory(t *testing.T) {
	var session agent.Session
	data := []byte(`{"State":{"in-memory":{"messages":[{"AuthorName":"testAuthor"}]}}}`)
	if err := json.Unmarshal(data, &session); err != nil {
		t.Fatal(err)
	}
	if session.ServiceID() != "" {
		t.Fatalf("ServiceID() = %q, want empty", session.ServiceID())
	}
	messages, err := session.InMemoryHistory("")
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) != 1 || messages[0].AuthorName != "testAuthor" {
		t.Fatalf("messages = %#v, want one message authored by testAuthor", messages)
	}
}

func TestAgentSession_SerializePreservesServiceID(t *testing.T) {
	session := &agent.Session{}
	session.SetServiceID("TestConvId")
	data, err := json.Marshal(session)
	if err != nil {
		t.Fatal(err)
	}
	var document map[string]json.RawMessage
	if err := json.Unmarshal(data, &document); err != nil {
		t.Fatal(err)
	}
	if string(document["ServiceID"]) != `"TestConvId"` {
		t.Fatalf("service ID = %s, want TestConvId", document["ServiceID"])
	}
	if _, ok := document["chatHistoryProviderState"]; ok {
		t.Fatal("unexpected legacy history property")
	}
}

func TestAgentSession_SerializePreservesHistory(t *testing.T) {
	session := &agent.Session{}
	input := message.NewText("TestContent")
	input.AuthorName = "TestAuthor"
	if err := session.SetInMemoryHistory("", []*message.Message{input}); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(session)
	if err != nil {
		t.Fatal(err)
	}
	var document struct {
		ServiceID string
		State     map[string]struct {
			Messages []*message.Message `json:"messages"`
		}
	}
	if err := json.Unmarshal(data, &document); err != nil {
		t.Fatal(err)
	}
	if document.ServiceID != "" {
		t.Fatalf("service ID = %q, want empty", document.ServiceID)
	}
	messages := document.State["in-memory"].Messages
	if len(messages) != 1 || messages[0].AuthorName != "TestAuthor" {
		t.Fatalf("messages = %#v, want one message authored by TestAuthor", messages)
	}
	if len(messages[0].Contents) != 1 {
		t.Fatalf("contents = %#v, want one text content", messages[0].Contents)
	}
	text, ok := messages[0].Contents[0].(*message.TextContent)
	if !ok || text.Text != "TestContent" {
		t.Fatalf("content = %#v, want TestContent", messages[0].Contents[0])
	}
}

func TestAgentSession_SerializePreservesState(t *testing.T) {
	session := &agent.Session{}
	session.Set("dog", struct {
		Name string `json:"name"`
	}{Name: "Fido"})
	data, err := json.Marshal(session)
	if err != nil {
		t.Fatal(err)
	}
	var document struct {
		State map[string]struct {
			Name string `json:"name"`
		}
	}
	if err := json.Unmarshal(data, &document); err != nil {
		t.Fatal(err)
	}
	if dog, ok := document.State["dog"]; !ok || dog.Name != "Fido" {
		t.Fatalf("dog = (%#v, %v), want Fido", dog, ok)
	}
}

func TestAgentSession_StateRoundtrips(t *testing.T) {
	type animal struct {
		Name string
	}
	session := &agent.Session{}
	session.Set("dog", &animal{Name: "Fido"})
	data, err := json.Marshal(session)
	if err != nil {
		t.Fatal(err)
	}
	var restored agent.Session
	if err := json.Unmarshal(data, &restored); err != nil {
		t.Fatal(err)
	}
	var dog *animal
	if ok, err := restored.Get("dog", &dog); err != nil || !ok {
		t.Fatalf("Get(dog) = (%v, %v)", ok, err)
	}
	if dog == nil || dog.Name != "Fido" {
		t.Fatalf("dog = %#v, want Fido", dog)
	}
}

type structuredPortAnimal struct {
	ID       int    `json:"id"`
	FullName string `json:"fullName"`
	Species  string `json:"species"`
}

func TestAgent_ResponseFormatFromConfigReachesProvider(t *testing.T) {
	format := jsonformat.MustFor[structuredPortAnimal]()
	var captured responseformat.ResponseFormat
	responses := agenttest.NewResponseBuilder(func(_ context.Context, _ []*message.Message, options ...agent.Option) {
		captured, _ = agent.GetOption(options, agent.WithResponseFormat)
	}).AddText("test")
	runner := &agenttest.Runner{Responses: responses.Build()}
	a := agent.New(agent.ProviderConfig{Run: runner.Run}, agent.Config{
		RunOptions: []agent.Option{agent.WithResponseFormat(format)},
	})
	if _, err := a.RunMessage(t.Context(), message.NewText("Hello")).Collect(); err != nil {
		t.Fatal(err)
	}
	if captured.Schema != format.Schema || !reflect.DeepEqual(captured, format) {
		t.Fatalf("response format = %#v, want configured format %#v", captured, format)
	}
}

func TestAgent_ResponseFormatFromRunReachesProvider(t *testing.T) {
	format := jsonformat.MustFor[structuredPortAnimal]()
	var captured responseformat.ResponseFormat
	responses := agenttest.NewResponseBuilder(func(_ context.Context, _ []*message.Message, options ...agent.Option) {
		captured, _ = agent.GetOption(options, agent.WithResponseFormat)
	}).AddText("test")
	runner := &agenttest.Runner{Responses: responses.Build()}
	a := agent.New(agent.ProviderConfig{Run: runner.Run}, agent.Config{})
	if _, err := a.RunMessage(t.Context(), message.NewText("Hello"), agent.WithResponseFormat(format)).Collect(); err != nil {
		t.Fatal(err)
	}
	if captured.Schema != format.Schema || !reflect.DeepEqual(captured, format) {
		t.Fatalf("response format = %#v, want per-run format %#v", captured, format)
	}
}

func TestAgent_ResponseFormatFromRunOverridesConfig(t *testing.T) {
	initial := jsonformat.MustFor[structuredPortAnimal]()
	invocation := jsonformat.MustFor[structuredPortAnimal]()
	var captured responseformat.ResponseFormat
	responses := agenttest.NewResponseBuilder(func(_ context.Context, _ []*message.Message, options ...agent.Option) {
		captured, _ = agent.GetOption(options, agent.WithResponseFormat)
	}).AddText("test")
	runner := &agenttest.Runner{Responses: responses.Build()}
	a := agent.New(agent.ProviderConfig{Run: runner.Run}, agent.Config{
		RunOptions: []agent.Option{agent.WithResponseFormat(initial)},
	})
	if _, err := a.RunMessage(t.Context(), message.NewText("Hello"), agent.WithResponseFormat(invocation)).Collect(); err != nil {
		t.Fatal(err)
	}
	if captured.Schema != invocation.Schema || captured.Schema == initial.Schema || !reflect.DeepEqual(captured, invocation) {
		t.Fatalf("response format = %#v, want invocation format %#v", captured, invocation)
	}
}

func TestAgent_StructuredResponseRemainsAvailableAsText(t *testing.T) {
	want := structuredPortAnimal{ID: 1, FullName: "Wally the Walrus", Species: "Walrus"}
	data, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	runner := &agenttest.Runner{Responses: agenttest.NewResponseBuilder().AddText(string(data)).Build()}
	a := agent.New(agent.ProviderConfig{Run: runner.Run}, agent.Config{
		RunOptions: []agent.Option{agent.WithResponseFormat(jsonformat.MustFor[structuredPortAnimal]())},
	})
	response, err := a.RunMessage(t.Context(), message.NewText("Hello")).Collect()
	if err != nil {
		t.Fatal(err)
	}
	var got *structuredPortAnimal
	if err := json.Unmarshal([]byte(response.String()), &got); err != nil {
		t.Fatal(err)
	}
	if got == nil || *got != want {
		t.Fatalf("structured text = %#v, want %#v", got, want)
	}
}

func TestAgent_StructuredOutputSetsSchemaAndDecodesResult(t *testing.T) {
	want := structuredPortAnimal{ID: 1, FullName: "Tigger", Species: "Tiger"}
	expectedFormat := jsonformat.MustFor[structuredPortAnimal]()
	data, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	var captured responseformat.ResponseFormat
	responses := agenttest.NewResponseBuilder(func(_ context.Context, _ []*message.Message, options ...agent.Option) {
		captured, _ = agent.GetOption(options, agent.WithResponseFormat)
	}).AddText(string(data))
	runner := &agenttest.Runner{Responses: responses.Build()}
	a := agent.New(agent.ProviderConfig{
		Run: runner.Run,
		Format: func(v any) (responseformat.ResponseFormat, error) {
			return jsonformat.ForType(reflect.TypeOf(v))
		},
		Unmarshal: func(format responseformat.ResponseFormat, data []byte, v any) error {
			f, err := jsonformat.FromResponseFormat(format)
			if err != nil {
				return err
			}
			return f.UnmarshalStructuredOutput(data, v)
		},
	}, agent.Config{})
	var result structuredPortAnimal
	if _, err := a.RunMessage(t.Context(), message.NewText("Hello"), agent.WithStructuredOutput(&result)).Collect(); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(captured.Schema, expectedFormat.Schema) {
		t.Fatalf("schema = %#v, want %#v", captured.Schema, expectedFormat.Schema)
	}
	if result != want {
		t.Fatalf("structured output = %#v, want %#v", result, want)
	}
}

func testAgentRunWithCustomOptions(t *testing.T, inputKind string, streaming, structured bool) {
	t.Helper()
	session := agenttest.CreateSession()
	input := message.NewText("Test message")
	calls := 0
	run := func(_ context.Context, messages []*message.Message, options ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		calls++
		if got, ok := agent.GetOption(options, agent.WithSession); !ok || got != session {
			t.Errorf("session = (%p, %v), want %p", got, ok, session)
		}
		switch inputKind {
		case "text":
			if !slices.ContainsFunc(messages, func(m *message.Message) bool { return m.String() == "Test message" }) {
				t.Error("provider did not receive Test message")
			}
		case "message":
			if !slices.Contains(messages, input) {
				t.Error("provider did not receive the supplied message")
			}
		}
		return func(yield func(*agent.ResponseUpdate, error) bool) {
			if streaming {
				if yield(&agent.ResponseUpdate{Contents: message.Contents{&message.TextContent{Text: "Hello"}}}, nil) {
					yield(&agent.ResponseUpdate{Contents: message.Contents{&message.TextContent{Text: " World"}}}, nil)
				}
				return
			}
			text := "Response"
			if structured {
				text = `{"id":2,"fullName":"Tigger","species":"Tiger"}`
			}
			yield(&agent.ResponseUpdate{Role: message.RoleAssistant, Contents: message.Contents{&message.TextContent{Text: text}}}, nil)
		}
	}
	a := agent.New(agent.ProviderConfig{
		Run: run,
		Format: func(v any) (responseformat.ResponseFormat, error) {
			return jsonformat.ForType(reflect.TypeOf(v))
		},
		Unmarshal: func(format responseformat.ResponseFormat, data []byte, v any) error {
			f, err := jsonformat.FromResponseFormat(format)
			if err != nil {
				return err
			}
			return f.UnmarshalStructuredOutput(data, v)
		},
	}, agent.Config{})
	options := []agent.Option{agent.WithSession(session), agent.Stream(streaming)}
	var result structuredPortAnimal
	if structured {
		options = append(options, agent.WithStructuredOutput(&result))
	}
	var response agent.ResponseStream
	switch inputKind {
	case "none":
		response = a.Run(t.Context(), nil, options...)
	case "text":
		response = a.RunText(t.Context(), "Test message", options...)
	case "message":
		response = a.RunMessage(t.Context(), input, options...)
	case "messages":
		response = a.Run(t.Context(), []*message.Message{message.NewText("Message 1"), message.NewText("Message 2")}, options...)
	default:
		t.Fatalf("unknown input kind %q", inputKind)
	}
	if streaming {
		updates := 0
		for _, err := range response {
			if err != nil {
				t.Fatal(err)
			}
			updates++
		}
		if updates == 0 {
			t.Fatal("expected streaming updates")
		}
	} else {
		collected, err := response.Collect()
		if err != nil {
			t.Fatal(err)
		}
		if collected == nil || len(collected.Messages) != 1 {
			t.Fatalf("response = %#v, want one message", collected)
		}
		if structured && result.FullName != "Tigger" {
			t.Fatalf("structured name = %q, want Tigger", result.FullName)
		}
	}
	if calls != 1 {
		t.Fatalf("provider calls = %d, want 1", calls)
	}
}

func TestAgent_RunWithOptionsAndSession(t *testing.T) {
	testAgentRunWithCustomOptions(t, "none", false, false)
}

func TestAgent_RunTextWithOptionsAndSession(t *testing.T) {
	testAgentRunWithCustomOptions(t, "text", false, false)
}

func TestAgent_RunMessageWithOptionsAndSession(t *testing.T) {
	testAgentRunWithCustomOptions(t, "message", false, false)
}

func TestAgent_RunMessagesWithOptionsAndSession(t *testing.T) {
	testAgentRunWithCustomOptions(t, "messages", false, false)
}

func TestAgent_StreamWithOptionsAndSession(t *testing.T) {
	testAgentRunWithCustomOptions(t, "none", true, false)
}

func TestAgent_StreamTextWithOptionsAndSession(t *testing.T) {
	testAgentRunWithCustomOptions(t, "text", true, false)
}

func TestAgent_StreamMessageWithOptionsAndSession(t *testing.T) {
	testAgentRunWithCustomOptions(t, "message", true, false)
}

func TestAgent_StreamMessagesWithOptionsAndSession(t *testing.T) {
	testAgentRunWithCustomOptions(t, "messages", true, false)
}

func TestAgent_RunStructuredWithOptionsAndSession(t *testing.T) {
	testAgentRunWithCustomOptions(t, "none", false, true)
}

func TestAgent_RunStructuredTextWithOptionsAndSession(t *testing.T) {
	testAgentRunWithCustomOptions(t, "text", false, true)
}

func TestAgent_RunStructuredMessageWithOptionsAndSession(t *testing.T) {
	testAgentRunWithCustomOptions(t, "message", false, true)
}

func TestAgent_RunStructuredMessagesWithOptionsAndSession(t *testing.T) {
	testAgentRunWithCustomOptions(t, "messages", false, true)
}

func testAgentChatOptionPassthrough(t *testing.T, initial, invocation []agent.Option, want *openai.ChatCompletionNewParams, instructions string) {
	t.Helper()
	calls := 0
	responses := agenttest.NewResponseBuilder(func(_ context.Context, _ []*message.Message, options ...agent.Option) {
		calls++
		got, ok := agent.GetOption(options, openaiprovider.ChatCompletionNewParams)
		if want == nil {
			if ok {
				t.Errorf("unexpected model parameters: %#v", got)
			}
		} else if !ok || !reflect.DeepEqual(got, *want) {
			t.Errorf("model parameters = (%#v, %v), want %#v", got, ok, *want)
		}
		if got := strings.Join(slices.Collect(agent.AllOptions(options, agent.WithInstructions)), "\n"); got != instructions {
			t.Errorf("instructions = %q, want %q", got, instructions)
		}
	}).AddText("response")
	runner := &agenttest.Runner{Responses: responses.Build()}
	a := agent.New(agent.ProviderConfig{Run: runner.Run}, agent.Config{RunOptions: initial})
	if _, err := a.RunMessage(t.Context(), message.NewText("test"), invocation...).Collect(); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("provider calls = %d, want 1", calls)
	}
}

func TestAgent_RunWithModelParametersUsesTemperature(t *testing.T) {
	params := openai.ChatCompletionNewParams{Temperature: openai.Float(0.5)}
	testAgentChatOptionPassthrough(t, nil, []agent.Option{openaiprovider.ChatCompletionNewParams(params)}, &params, "")
}

func TestAgent_OptionsUseConfiguredParametersWithoutOverrides(t *testing.T) {
	params := openai.ChatCompletionNewParams{MaxCompletionTokens: openai.Int(100), Temperature: openai.Float(0.7)}
	testAgentChatOptionPassthrough(t,
		[]agent.Option{openaiprovider.ChatCompletionNewParams(params), agent.WithInstructions("test instructions")},
		nil, &params, "test instructions")
}

func TestAgent_OptionsUseConfiguredInstructionsWithoutOverrides(t *testing.T) {
	testAgentChatOptionPassthrough(t, []agent.Option{agent.WithInstructions("test instructions")}, nil, nil, "test instructions")
}

func TestAgent_OptionsUseRunParametersWithoutDefaults(t *testing.T) {
	params := openai.ChatCompletionNewParams{MaxCompletionTokens: openai.Int(200), Temperature: openai.Float(0.3)}
	testAgentChatOptionPassthrough(t, nil,
		[]agent.Option{openaiprovider.ChatCompletionNewParams(params), agent.WithInstructions("test instructions")},
		&params, "test instructions")
}

func TestAgent_OptionsLeaveModelParametersUnset(t *testing.T) {
	testAgentChatOptionPassthrough(t, nil, nil, nil, "")
}

func TestAgent_OptionsCombineConfiguredAndRunTools(t *testing.T) {
	agentTool := functool.MustNew(functool.Config{Name: "agent_tool"}, func(context.Context, struct{}) (string, error) {
		return "agent tool", nil
	})
	requestTool := functool.MustNew(functool.Config{Name: "request_tool"}, func(context.Context, struct{}) (string, error) {
		return "request tool", nil
	})
	var captured []tool.Tool
	responses := agenttest.NewResponseBuilder(func(_ context.Context, _ []*message.Message, options ...agent.Option) {
		captured = slices.Collect(agent.AllOptions(options, agent.WithTool))
	}).AddText("response")
	runner := &agenttest.Runner{Responses: responses.Build()}
	a := agent.New(agent.ProviderConfig{Run: runner.Run}, agent.Config{
		Tools: []tool.Tool{agentTool}, RunOptions: []agent.Option{agent.WithInstructions("test instructions")},
	})
	if _, err := a.RunMessage(t.Context(), message.NewText("test"), agent.WithTool(requestTool)).Collect(); err != nil {
		t.Fatal(err)
	}
	if len(captured) != 2 || !slices.Contains(captured, tool.Tool(agentTool)) || !slices.Contains(captured, tool.Tool(requestTool)) {
		t.Fatalf("tools = %#v, want configured and request tools", captured)
	}
}

func TestAgent_OptionsRetainConfiguredToolsWhenRunHasNone(t *testing.T) {
	agentTool := functool.MustNew(functool.Config{Name: "agent_tool"}, func(context.Context, struct{}) (string, error) {
		return "agent tool", nil
	})
	var captured []tool.Tool
	responses := agenttest.NewResponseBuilder(func(_ context.Context, _ []*message.Message, options ...agent.Option) {
		captured = slices.Collect(agent.AllOptions(options, agent.WithTool))
	}).AddText("response")
	runner := &agenttest.Runner{Responses: responses.Build()}
	a := agent.New(agent.ProviderConfig{Run: runner.Run}, agent.Config{
		Tools: []tool.Tool{agentTool}, RunOptions: []agent.Option{agent.WithInstructions("test instructions")},
	})
	options := openaiprovider.ChatCompletionNewParams(openai.ChatCompletionNewParams{MaxCompletionTokens: openai.Int(100)})
	if _, err := a.RunMessage(t.Context(), message.NewText("test"), options).Collect(); err != nil {
		t.Fatal(err)
	}
	if len(captured) != 1 || captured[0] != agentTool {
		t.Fatalf("tools = %#v, want configured tool", captured)
	}
}

func newAnonymousMiddlewarePortAgent(middlewares ...agent.Middleware) *agent.Agent {
	return agent.New(agent.ProviderConfig{
		Run: func(_ context.Context, _ []*message.Message, options ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
			return func(yield func(*agent.ResponseUpdate, error) bool) {
				texts := []string{"Test response"}
				if stream, _ := agent.GetOption(options, agent.Stream); stream {
					texts = []string{"Response 1", "Response 2"}
				}
				for _, text := range texts {
					if !yield(&agent.ResponseUpdate{
						Role: message.RoleAssistant, Contents: message.Contents{&message.TextContent{Text: text}},
					}, nil) {
						return
					}
				}
			}
		},
	}, agent.Config{Middlewares: middlewares})
}

func anonymousMiddlewareTrace(trace *[]string, name string) agent.RunHook {
	return func(next agent.RunFunc, ctx context.Context, messages []*message.Message, options ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		return func(yield func(*agent.ResponseUpdate, error) bool) {
			*trace = append(*trace, name+"-Pre")
			for update, err := range next(ctx, messages, options...) {
				if !yield(update, err) || err != nil {
					return
				}
			}
			*trace = append(*trace, name+"-Post")
		}
	}
}

func TestAnonymousMiddleware_SharedFunctionRunsInBothModes(t *testing.T) {
	calls := 0
	a := newAnonymousMiddlewarePortAgent(agent.Hooks{Agent: func(next agent.RunFunc, ctx context.Context, messages []*message.Message, options ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		calls++
		return next(ctx, messages, options...)
	}})
	messages := []*message.Message{message.NewText("Test message")}
	session := agenttest.CreateSession()
	if _, err := a.Run(t.Context(), messages, agent.WithSession(session)).Collect(); err != nil {
		t.Fatal(err)
	}
	updates := 0
	for _, err := range a.Run(t.Context(), messages, agent.WithSession(session), agent.Stream(true)) {
		if err != nil {
			t.Fatal(err)
		}
		updates++
	}
	if calls != 2 || updates != 2 {
		t.Fatalf("middleware calls/updates = %d/%d, want 2/2", calls, updates)
	}
}

func testAnonymousMiddlewareForcedMode(t *testing.T, innerStream, outerStream bool) {
	t.Helper()
	called := false
	a := newAnonymousMiddlewarePortAgent(agent.Hooks{Agent: func(next agent.RunFunc, ctx context.Context, messages []*message.Message, options ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		called = true
		return next(ctx, messages, append(slices.Clone(options), agent.Stream(innerStream))...)
	}})
	response := a.Run(t.Context(), []*message.Message{message.NewText("Test message")},
		agent.WithSession(agenttest.CreateSession()), agent.Stream(outerStream))
	if outerStream {
		updates := 0
		for _, err := range response {
			if err != nil {
				t.Fatal(err)
			}
			updates++
		}
		if updates == 0 || innerStream && updates != 2 {
			t.Fatalf("updates = %d, want provider updates for the selected mode", updates)
		}
	} else if result, err := response.Collect(); err != nil || result == nil {
		t.Fatalf("response = (%#v, %v), want a collected response", result, err)
	}
	if !called {
		t.Fatal("configured middleware was not called")
	}
}

func TestAnonymousMiddleware_StreamingCallbackSupportsCollectedRuns(t *testing.T) {
	testAnonymousMiddlewareForcedMode(t, true, false)
}

func TestAnonymousMiddleware_StreamingCallbackSupportsStreamingRuns(t *testing.T) {
	testAnonymousMiddlewareForcedMode(t, true, true)
}

func TestAnonymousMiddleware_NonStreamingCallbackSupportsStreamingRuns(t *testing.T) {
	testAnonymousMiddlewareForcedMode(t, false, true)
}

func TestAnonymousMiddleware_UsesModeSpecificLogic(t *testing.T) {
	var runCalled, streamingCalled bool
	a := newAnonymousMiddlewarePortAgent(agent.Hooks{Agent: func(next agent.RunFunc, ctx context.Context, messages []*message.Message, options ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		if stream, _ := agent.GetOption(options, agent.Stream); stream {
			streamingCalled = true
		} else {
			runCalled = true
		}
		return next(ctx, messages, options...)
	}})
	messages := []*message.Message{message.NewText("Test message")}
	session := agenttest.CreateSession()
	if _, err := a.Run(t.Context(), messages, agent.WithSession(session)).Collect(); err != nil {
		t.Fatal(err)
	}
	for _, err := range a.Run(t.Context(), messages, agent.WithSession(session), agent.Stream(true)) {
		if err != nil {
			t.Fatal(err)
		}
	}
	if !runCalled || !streamingCalled {
		t.Fatalf("run/streaming callbacks = %v/%v, want both", runCalled, streamingCalled)
	}
}

func TestAnonymousMiddleware_SharedFunctionPreservesError(t *testing.T) {
	want := errors.New("Test exception")
	a := newAnonymousMiddlewarePortAgent(agent.Hooks{Agent: func(_ agent.RunFunc, ctx context.Context, messages []*message.Message, options ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		return failRunFunc(want)(ctx, messages, options...)
	}})
	if _, err := a.Run(t.Context(), []*message.Message{message.NewText("Test message")}, agent.WithSession(agenttest.CreateSession())).Collect(); err != want {
		t.Fatalf("error = %v, want original error %v", err, want)
	}
}

func TestAnonymousMiddleware_StreamingFunctionPreservesError(t *testing.T) {
	want := errors.New("Test exception")
	a := newAnonymousMiddlewarePortAgent(agent.Hooks{Agent: func(_ agent.RunFunc, ctx context.Context, messages []*message.Message, options ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		return failRunFunc(want)(ctx, messages, options...)
	}})
	var got error
	for _, err := range a.Run(t.Context(), []*message.Message{message.NewText("Test message")}, agent.WithSession(agenttest.CreateSession()), agent.Stream(true)) {
		if err != nil {
			got = err
			break
		}
	}
	if got != want {
		t.Fatalf("error = %v, want original error %v", got, want)
	}
}

func TestAnonymousMiddleware_ContextValueRemainsScopedToRun(t *testing.T) {
	type key struct{}
	ctx := context.WithValue(t.Context(), key{}, 0)
	captured := 0
	middleware := agent.Hooks{Agent: func(next agent.RunFunc, ctx context.Context, messages []*message.Message, options ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		return func(yield func(*agent.ResponseUpdate, error) bool) {
			ctx = context.WithValue(ctx, key{}, 42)
			for update, err := range next(ctx, messages, options...) {
				if !yield(update, err) {
					return
				}
			}
			captured = ctx.Value(key{}).(int)
		}
	}}

	responses := agenttest.NewResponseBuilder(func(ctx context.Context, _ []*message.Message, _ ...agent.Option) {
		if got := ctx.Value(key{}); got != 42 {
			t.Errorf("provider context value = %v, want 42", got)
		}
	}).AddText("Test response")
	runner := &agenttest.Runner{Responses: responses.Build()}
	a := agent.New(agent.ProviderConfig{Run: runner.Run}, agent.Config{Middlewares: []agent.Middleware{middleware}})
	if ctx.Value(key{}) != 0 {
		t.Fatal("caller context did not start at zero")
	}
	if _, err := a.Run(ctx, []*message.Message{message.NewText("Test message")}, agent.WithSession(agenttest.CreateSession())).Collect(); err != nil {
		t.Fatal(err)
	}
	if ctx.Value(key{}) != 0 || captured != 42 {
		t.Fatalf("caller/middleware context values = %v/%d, want 0/42", ctx.Value(key{}), captured)
	}
}

func TestAnonymousMiddleware_NestedOrder(t *testing.T) {
	var trace []string
	a := newAnonymousMiddlewarePortAgent(
		agent.Hooks{Agent: anonymousMiddlewareTrace(&trace, "Inner")},
		agent.Hooks{Agent: anonymousMiddlewareTrace(&trace, "Middle")},
		agent.Hooks{Agent: anonymousMiddlewareTrace(&trace, "Outer")},
	)
	if _, err := a.Run(t.Context(), []*message.Message{message.NewText("Test message")}, agent.WithSession(agenttest.CreateSession())).Collect(); err != nil {
		t.Fatal(err)
	}
	want := []string{"Inner-Pre", "Middle-Pre", "Outer-Pre", "Outer-Post", "Middle-Post", "Inner-Post"}
	if !slices.Equal(trace, want) {
		t.Fatalf("trace = %v, want %v", trace, want)
	}
}

func TestAnonymousMiddleware_MiddleErrorStopsOuterMiddleware(t *testing.T) {
	want := errors.New("Middle middleware error")
	outerExecuted, innerExecuted := false, false
	outer := agent.Hooks{Agent: func(next agent.RunFunc, ctx context.Context, messages []*message.Message, options ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		outerExecuted = true
		return next(ctx, messages, options...)
	}}

	middle := agent.Hooks{Agent: func(_ agent.RunFunc, ctx context.Context, messages []*message.Message, options ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		return failRunFunc(want)(ctx, messages, options...)
	}}

	inner := agent.Hooks{Agent: func(next agent.RunFunc, ctx context.Context, messages []*message.Message, options ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		innerExecuted = true
		return next(ctx, messages, options...)
	}}

	a := newAnonymousMiddlewarePortAgent(inner, middle, outer)
	_, err := a.Run(t.Context(), []*message.Message{message.NewText("Test message")}, agent.WithSession(agenttest.CreateSession())).Collect()
	if err != want || !innerExecuted || outerExecuted {
		t.Fatalf("error/inner/outer = %v/%v/%v, want original error/true/false", err, innerExecuted, outerExecuted)
	}
}

func TestAnonymousMiddleware_NestedStreamingErrorIsPreserved(t *testing.T) {
	want := errors.New("Streaming middleware error")
	outer := agent.Hooks{Agent: func(_ agent.RunFunc, ctx context.Context, messages []*message.Message, options ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		return failRunFunc(want)(ctx, messages, options...)
	}}

	inner := agent.Hooks{Agent: func(next agent.RunFunc, ctx context.Context, messages []*message.Message, options ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		return next(ctx, messages, options...)
	}}

	a := newAnonymousMiddlewarePortAgent(inner, outer)
	var got error
	for _, err := range a.Run(t.Context(), []*message.Message{message.NewText("Test message")}, agent.WithSession(agenttest.CreateSession()), agent.Stream(true)) {
		if err != nil {
			got = err
			break
		}
	}
	if got != want {
		t.Fatalf("error = %v, want original error %v", got, want)
	}
}

func TestAnonymousMiddleware_RegistrationOrder(t *testing.T) {
	var trace []string
	a := newAnonymousMiddlewarePortAgent(agent.Hooks{Agent: anonymousMiddlewareTrace(&trace, "First")}, agent.Hooks{Agent: anonymousMiddlewareTrace(&trace, "Second")})
	if _, err := a.Run(t.Context(), []*message.Message{message.NewText("Test message")}, agent.WithSession(agenttest.CreateSession())).Collect(); err != nil {
		t.Fatal(err)
	}
	want := []string{"First-Pre", "Second-Pre", "Second-Post", "First-Post"}
	if !slices.Equal(trace, want) {
		t.Fatalf("trace = %v, want %v", trace, want)
	}
}

func TestAnonymousMiddleware_ModifiedMessagesReachFollowingMiddleware(t *testing.T) {
	var capturedMessages []*message.Message
	var capturedOptions []agent.Option
	modify := agent.Hooks{Agent: func(next agent.RunFunc, ctx context.Context, messages []*message.Message, options ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		added := message.NewText("Added by first middleware")
		added.Role = message.RoleSystem
		return next(ctx, append(slices.Clone(messages), added), slices.Clone(options)...)
	}}

	capture := agent.Hooks{Agent: func(next agent.RunFunc, ctx context.Context, messages []*message.Message, options ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		capturedMessages, capturedOptions = messages, options
		return next(ctx, messages, options...)
	}}

	a := newAnonymousMiddlewarePortAgent(modify, capture)
	if _, err := a.Run(t.Context(), []*message.Message{message.NewText("Test message")}, agent.WithSession(agenttest.CreateSession())).Collect(); err != nil {
		t.Fatal(err)
	}
	if capturedMessages == nil || capturedOptions == nil || len(capturedMessages) != 2 {
		t.Fatalf("captured messages/options = %#v/%#v, want two messages and non-nil options", capturedMessages, capturedOptions)
	}
	if !slices.ContainsFunc(capturedMessages, func(m *message.Message) bool { return m.String() == "Added by first middleware" }) {
		t.Fatal("following middleware did not receive the added message")
	}
}

func TestAnonymousMiddleware_OuterMiddlewareObservesInnerError(t *testing.T) {
	want := errors.New("Test exception from middleware")
	var trace []string
	first := agent.Hooks{Agent: func(next agent.RunFunc, ctx context.Context, messages []*message.Message, options ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		return func(yield func(*agent.ResponseUpdate, error) bool) {
			trace = append(trace, "First-Pre")
			for update, err := range next(ctx, messages, options...) {
				if err != nil {
					trace = append(trace, "First-Post-Exception")
					yield(update, err)
					return
				}
				if !yield(update, nil) {
					return
				}
			}
			trace = append(trace, "First-Post-Success")
		}
	}}

	second := agent.Hooks{Agent: func(_ agent.RunFunc, ctx context.Context, messages []*message.Message, options ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		trace = append(trace, "Second-Pre")
		return failRunFunc(want)(ctx, messages, options...)
	}}

	a := newAnonymousMiddlewarePortAgent(first, second)
	_, err := a.Run(t.Context(), []*message.Message{message.NewText("Test message")}, agent.WithSession(agenttest.CreateSession())).Collect()
	expectedTrace := []string{"First-Pre", "Second-Pre", "First-Post-Exception"}
	if err != want || !slices.Equal(trace, expectedTrace) {
		t.Fatalf("error/trace = %v/%v, want original error/%v", err, trace, expectedTrace)
	}
}

func TestAnonymousMiddleware_CancellationReachesEveryLayer(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var captured []context.Context
	capture := agent.Hooks{Agent: func(next agent.RunFunc, ctx context.Context, messages []*message.Message, options ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		captured = append(captured, ctx)
		return next(ctx, messages, options...)
	}}

	run := func(ctx context.Context, _ []*message.Message, _ ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		if ctx.Err() != context.Canceled {
			t.Error("provider did not receive canceled context")
		}
		return func(yield func(*agent.ResponseUpdate, error) bool) { yield(nil, context.Canceled) }
	}
	a := agent.New(agent.ProviderConfig{Run: run}, agent.Config{Middlewares: []agent.Middleware{capture, capture}})
	if _, err := a.Run(ctx, []*message.Message{message.NewText("Test message")}, agent.WithSession(agenttest.CreateSession())).Collect(); err != context.Canceled {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if len(captured) != 2 {
		t.Fatalf("captured contexts = %d, want 2", len(captured))
	}
	for _, got := range captured {
		if got.Done() != ctx.Done() {
			t.Error("middleware received a different cancellation signal")
		}
	}
}

func TestAgent_ConfiguredMiddlewareHasCurrentAgentAndSessionInBothModes(t *testing.T) {
	session := agenttest.CreateSession()
	seen := map[bool]bool{}
	var a *agent.Agent
	middleware := agent.Hooks{Agent: func(_ agent.RunFunc, ctx context.Context, _ []*message.Message, options ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		if current, ok := agent.AgentFromContext(ctx); !ok || current != a {
			t.Errorf("current agent = (%p, %v), want %p", current, ok, a)
		}
		if current, ok := agent.GetOption(options, agent.WithSession); !ok || current != session {
			t.Errorf("current session = (%p, %v), want %p", current, ok, session)
		}
		stream, _ := agent.GetOption(options, agent.Stream)
		seen[stream] = true
		return func(func(*agent.ResponseUpdate, error) bool) {}
	}}

	a = newAnonymousMiddlewarePortAgent(middleware)
	if _, err := a.RunText(t.Context(), "Input message", agent.WithSession(session)).Collect(); err != nil {
		t.Fatal(err)
	}
	for _, err := range a.RunText(t.Context(), "Input message", agent.WithSession(session), agent.Stream(true)) {
		if err != nil {
			t.Fatal(err)
		}
	}
	if !seen[false] || !seen[true] {
		t.Fatalf("executed modes = %v, want non-streaming and streaming", seen)
	}
}

func TestAnonymousMiddleware_SeparateLogicPreservesLayerOrder(t *testing.T) {
	var trace []string
	layer := func(name string) agent.Middleware {
		return agent.Hooks{Agent: func(next agent.RunFunc, ctx context.Context, messages []*message.Message, options ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
			mode := "Run"
			if stream, _ := agent.GetOption(options, agent.Stream); stream {
				mode = "Streaming"
			}
			trace = append(trace, name+"-"+mode)
			return next(ctx, messages, options...)
		}}
	}
	a := newAnonymousMiddlewarePortAgent(layer("Middle"), layer("Outer"))
	messages := []*message.Message{message.NewText("Test message")}
	session := agenttest.CreateSession()
	if _, err := a.Run(t.Context(), messages, agent.WithSession(session)).Collect(); err != nil {
		t.Fatal(err)
	}
	for _, err := range a.Run(t.Context(), messages, agent.WithSession(session), agent.Stream(true)) {
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, event := range []string{"Middle-Run", "Outer-Run", "Middle-Streaming", "Outer-Streaming"} {
		if !slices.Contains(trace, event) {
			t.Errorf("missing %s in %v", event, trace)
		}
	}
	if slices.Index(trace, "Middle-Run") >= slices.Index(trace, "Outer-Run") ||
		slices.Index(trace, "Middle-Streaming") >= slices.Index(trace, "Outer-Streaming") {
		t.Fatalf("middle middleware did not precede outer middleware: %v", trace)
	}
}

func TestAnonymousMiddleware_SeparateLogicPreservesEntryAndExitOrder(t *testing.T) {
	var runTrace, streamingTrace []string
	layer := func(name string) agent.Middleware {
		return agent.Hooks{Agent: func(next agent.RunFunc, ctx context.Context, messages []*message.Message, options ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
			mode, trace := "Run", &runTrace
			if stream, _ := agent.GetOption(options, agent.Stream); stream {
				mode, trace = "Streaming", &streamingTrace
			}
			return anonymousMiddlewareTrace(trace, name+"-"+mode)(next, ctx, messages, options...)
		}}
	}
	a := newAnonymousMiddlewarePortAgent(layer("First"), layer("Second"))
	messages := []*message.Message{message.NewText("Test message")}
	session := agenttest.CreateSession()
	if _, err := a.Run(t.Context(), messages, agent.WithSession(session)).Collect(); err != nil {
		t.Fatal(err)
	}
	for _, err := range a.Run(t.Context(), messages, agent.WithSession(session), agent.Stream(true)) {
		if err != nil {
			t.Fatal(err)
		}
	}
	wantRun := []string{"First-Run-Pre", "Second-Run-Pre", "Second-Run-Post", "First-Run-Post"}
	wantStreaming := []string{"First-Streaming-Pre", "Second-Streaming-Pre", "Second-Streaming-Post", "First-Streaming-Post"}
	if !slices.Equal(runTrace, wantRun) || !slices.Equal(streamingTrace, wantStreaming) {
		t.Fatalf("run/streaming traces = %v/%v, want %v/%v", runTrace, streamingTrace, wantRun, wantStreaming)
	}
}

func testAgentUsesOriginalProvider(t *testing.T, stream bool) {
	t.Helper()
	calls := 0
	a := agent.New(agent.ProviderConfig{
		Run: func(context.Context, []*message.Message, ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
			calls++
			return func(yield func(*agent.ResponseUpdate, error) bool) {
				if stream {
					for _, text := range []string{"Original ", "streaming"} {
						if !yield(&agent.ResponseUpdate{Contents: message.Contents{&message.TextContent{Text: text}}}, nil) {
							return
						}
					}
				} else {
					yield(&agent.ResponseUpdate{Role: message.RoleAssistant, Contents: message.Contents{&message.TextContent{Text: "Original response"}}}, nil)
				}
			}
		},
	}, agent.Config{})
	response := a.Run(t.Context(), []*message.Message{message.NewText("Test message")}, agent.Stream(stream))
	if stream {
		count := 0
		for _, err := range response {
			if err != nil {
				t.Fatal(err)
			}
			count++
		}
		if count == 0 {
			t.Fatal("expected streaming responses")
		}
	} else if result, err := response.Collect(); err != nil || result == nil {
		t.Fatalf("response = (%#v, %v), want a response from the original provider", result, err)
	}
	if calls != 1 {
		t.Fatalf("provider calls = %d, want 1", calls)
	}
}

func TestAgent_DefaultRunOptionsUseOriginalProvider(t *testing.T) {
	testAgentUsesOriginalProvider(t, false)
}

func TestAgent_DefaultStreamingRunOptionsUseOriginalProvider(t *testing.T) {
	testAgentUsesOriginalProvider(t, true)
}

func testAgentConstructionSettings(t *testing.T, cfg agent.Config, name, description, instructions string, tools []tool.Tool) {
	t.Helper()
	var capturedInstructions []string
	var capturedTools []tool.Tool
	responses := agenttest.NewResponseBuilder(func(_ context.Context, _ []*message.Message, options ...agent.Option) {
		capturedInstructions = slices.Collect(agent.AllOptions(options, agent.WithInstructions))
		capturedTools = slices.Collect(agent.AllOptions(options, agent.WithTool))
	}).AddText("response")
	runner := &agenttest.Runner{Responses: responses.Build()}
	provider := agent.ProviderConfig{Run: runner.Run}
	a := agent.New(provider, cfg)
	if a == nil || a.Name() != name || a.Description() != description {
		t.Fatalf("constructed agent = %#v, want name %q and description %q", a, name, description)
	}
	if _, err := a.RunMessage(t.Context(), message.NewText("inspect configuration")).Collect(); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(capturedInstructions, "\n"); got != instructions {
		t.Fatalf("configured instructions = %q, want %q", got, instructions)
	}
	if !slices.Equal(capturedTools, tools) {
		t.Fatalf("configured tools = %#v, want %#v", capturedTools, tools)
	}
}

func TestAgentConstruction_PreservesBasicSettings(t *testing.T) {
	cfg := agent.Config{
		Name: "TestAgent", Description: "Test description",
		RunOptions: []agent.Option{agent.WithInstructions("Test instructions")},
	}
	testAgentConstructionSettings(t, cfg, "TestAgent", "Test description", "Test instructions", nil)
}

func TestAgentConstruction_PreservesConfiguredTools(t *testing.T) {
	configuredTool := &stubTool{name: "configured-tool"}
	tools := []tool.Tool{configuredTool}
	testAgentConstructionSettings(t, agent.Config{Tools: tools}, "", "", "", tools)
}

func TestAgentConstruction_PreservesSettingsFromOptions(t *testing.T) {
	options := agent.Config{
		Name: "AgentWithOptions", Description: "Desc",
		RunOptions: []agent.Option{agent.WithInstructions("Instr")},
	}
	testAgentConstructionSettings(t, options, "AgentWithOptions", "Desc", "Instr", nil)
}

func TestAgentConstruction_EmptySettingsCreateMinimalAgent(t *testing.T) {
	testAgentConstructionSettings(t, agent.Config{}, "", "", "", nil)
}

func TestAgentConstruction_RequiresProvider(t *testing.T) {
	defer func() {
		if got := recover(); got == nil {
			t.Fatal("expected a panic for a missing provider")
		}
	}()
	agent.New(agent.ProviderConfig{}, agent.Config{
		RunOptions: []agent.Option{agent.WithInstructions("instructions")},
	})
}

func TestAgent_CreateSession_UsesConfiguredServiceID(t *testing.T) {
	var runner agenttest.Runner
	a := agent.New(agent.ProviderConfig{Run: runner.Run}, agent.Config{})
	session, err := a.CreateSession(t.Context(), agent.WithServiceID("test_conversation_id"))
	if err != nil {
		t.Fatal(err)
	}
	if got := session.ServiceID(); got != "test_conversation_id" {
		t.Fatalf("ServiceID() = %q, want test_conversation_id", got)
	}
}

func TestAgent_RunLoopRejectsNilRun(t *testing.T) {
	a := agent.New(agent.ProviderConfig{
		Run: func(context.Context, []*message.Message, ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
			t.Fatal("provider called after RunLoop returned nil")
			return nil
		},
		RunLoop: func(agent.RunFunc) agent.RunFunc { return nil },
	}, agent.Config{})

	_, err := a.RunText(t.Context(), "hello").Collect()
	if err == nil || !strings.Contains(err.Error(), "RunLoop returned a nil run function") {
		t.Fatalf("RunText error = %v, want nil RunLoop result error", err)
	}
}

func TestAgent_RunLoopMessageSources(t *testing.T) {
	added := message.NewText("from loop")
	source := message.Source{Type: agent.SourceTypeContextProvider, ID: "context"}
	tagged := message.NewText("already tagged").WithSource(source)
	var outgoing []*message.Message
	runLoop := func(call agent.RunFunc) agent.RunFunc {
		return func(ctx context.Context, messages []*message.Message, opts ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
			outgoing = append(slices.Clone(messages), added, tagged)
			return call(ctx, outgoing, opts...)
		}
	}
	check := func(_ context.Context, messages []*message.Message, _ ...agent.Option) {
		var got []message.Source
		for _, msg := range messages {
			got = append(got, msg.Source)
		}
		if want := []message.Source{{}, {Type: agent.SourceTypeMiddleware}, source}; !slices.Equal(got, want) {
			t.Errorf("provider message sources = %v, want %v", got, want)
		}
	}
	runner := agenttest.Runner{Responses: agenttest.NewResponseBuilder(check).AddText("done").Build()}
	a := agent.New(agent.ProviderConfig{Run: runner.Run, RunLoop: runLoop}, agent.Config{})
	if _, err := a.RunText(t.Context(), "input").Collect(); err != nil {
		t.Fatal(err)
	}
	if outgoing[1] != added || added.Source != (message.Source{}) {
		t.Fatal("source attribution modified the loop's messages")
	}
}

func TestAgent_MessageInjectionRunsInsideProviderLoop(t *testing.T) {
	session := &agent.Session{}
	var loopCalls int
	var calls, observed [][]string
	run := func(_ context.Context, messages []*message.Message, _ ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		calls = append(calls, messageStrings(messages))
		return func(yield func(*agent.ResponseUpdate, error) bool) {
			if len(calls) == 1 {
				if err := session.EnqueueMessages(message.NewText("during run")); err != nil {
					yield(nil, err)
					return
				}
				yield(&agent.ResponseUpdate{Contents: message.Contents{&message.TextContent{Text: "working"}}}, nil)
				return
			}
			yield(&agent.ResponseUpdate{Contents: message.Contents{
				&message.FunctionCallContent{CallID: "call-1", Name: "tool"},
			}}, nil)
		}
	}
	runLoop := func(call agent.RunFunc) agent.RunFunc {
		return func(ctx context.Context, messages []*message.Message, options ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
			loopCalls++
			return call(ctx, messages, options...)
		}
	}
	observe := agent.Hooks{Provider: func(next agent.RunFunc, ctx context.Context, messages []*message.Message, options ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		observed = append(observed, messageStrings(messages))
		return next(ctx, messages, options...)
	}}

	a := agent.New(agent.ProviderConfig{Run: run, RunLoop: runLoop}, agent.Config{
		EnableMessageInjection:                  true,
		RequirePerServiceCallHistoryPersistence: true,
	})
	if err := session.EnqueueMessages(message.NewText("before run")); err != nil {
		t.Fatal(err)
	}
	if _, err := a.RunText(t.Context(), "original", agent.WithSession(session), agent.WithMiddleware(observe)).Collect(); err != nil {
		t.Fatal(err)
	}

	if loopCalls != 1 {
		t.Fatalf("provider loop calls = %d, want 1", loopCalls)
	}
	if len(calls) != 2 {
		t.Fatalf("provider calls = %d, want 2", len(calls))
	}
	if want := []string{"original", "before run"}; !slices.Equal(calls[0], want) {
		t.Fatalf("first provider messages = %v, want %v", calls[0], want)
	}
	if want := []string{"original", "before run", "working", "during run"}; !slices.Equal(calls[1], want) {
		t.Fatalf("second provider messages = %v, want %v", calls[1], want)
	}
	if !slices.EqualFunc(observed, calls, slices.Equal[[]string]) {
		t.Fatalf("per-call middleware saw %q, provider received %q", observed, calls)
	}
}

func TestAgent_NamedAgentPreservesAuthorOnToolLoopResendAndReplay(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, perCall := range []bool{false, true} {
			t.Run(fmt.Sprintf("stream=%t/perCall=%t", stream, perCall), func(t *testing.T) {
				fn := functool.MustNew(functool.Config{Name: "lookup"}, func(context.Context, struct{}) (string, error) {
					return "found", nil
				})
				var sentAuthors [][]string
				a := agent.New(agent.ProviderConfig{
					RunLoop: toolautocall.New(toolautocall.Config{}),
					Run: func(_ context.Context, messages []*message.Message, _ ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
						return func(yield func(*agent.ResponseUpdate, error) bool) {
							var authors []string
							for _, msg := range messages {
								for _, content := range msg.Contents {
									if call, ok := content.(*message.FunctionCallContent); ok && call.CallID == "call-1" {
										authors = append(authors, msg.AuthorName)
									}
								}
							}
							sentAuthors = append(sentAuthors, authors)
							if len(sentAuthors) == 1 {
								yield(&agent.ResponseUpdate{Role: message.RoleAssistant, Contents: message.Contents{
									&message.FunctionCallContent{CallID: "call-1", Name: "lookup", Arguments: `{}`},
								}}, nil)
								return
							}
							yield(&agent.ResponseUpdate{Role: message.RoleAssistant, Contents: message.Contents{&message.TextContent{Text: "done"}}}, nil)
						}
					},
				}, agent.Config{
					Name:                                    "helper",
					Tools:                                   []tool.Tool{fn},
					RequirePerServiceCallHistoryPersistence: perCall,
				})
				session := &agent.Session{}
				for _, input := range []string{"start", "next"} {
					if _, err := a.RunText(t.Context(), input, agent.Stream(stream), agent.WithSession(session)).Collect(); err != nil {
						t.Fatal(err)
					}
				}
				want := [][]string{nil, {"helper"}, {"helper"}}
				if !slices.EqualFunc(sentAuthors, want, slices.Equal[[]string]) {
					t.Fatalf("tool-call authors by provider call = %q, want %q", sentAuthors, want)
				}
			})
		}
	}
}

func TestAgent_PerServiceCallHistory_FunctionLoop(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, withSession := range []bool{false, true} {
			t.Run(fmt.Sprintf("stream=%t/session=%t", stream, withSession), func(t *testing.T) {
				var calls, contextInvoking int
				var notifications []agent.InvokedContext
				contextProvider := contextProviderFunc{
					invoking: func(_ context.Context, invoking agent.InvokingContext) ([]*message.Message, []agent.Option, error) {
						contextInvoking++
						return append(slices.Clone(invoking.Messages), message.NewText("context")), invoking.Options, nil
					},
					invoked: func(_ context.Context, invoked agent.InvokedContext) error {
						notifications = append(notifications, invoked)
						return nil
					},
				}
				fn := functool.MustNew(functool.Config{Name: "lookup"}, func(context.Context, struct{}) (string, error) {
					if len(notifications) != 1 {
						t.Errorf("tool executed before the first service call was persisted")
					}
					return "found", nil
				})
				a := agent.New(agent.ProviderConfig{
					RunLoop: toolautocall.New(toolautocall.Config{}),
					Run: func(_ context.Context, messages []*message.Message, opts ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
						return func(yield func(*agent.ResponseUpdate, error) bool) {
							calls++
							if id, _ := agent.GetOption(opts, agent.WithServiceID); id != "" {
								t.Errorf("local history ID reached the service: %q", id)
							}
							switch calls {
							case 1:
								if got := messageStrings(messages); !slices.Equal(got, []string{"start", "context"}) {
									t.Fatalf("first request = %v", got)
								}
								yield(&agent.ResponseUpdate{Role: message.RoleAssistant, Contents: message.Contents{
									&message.FunctionCallContent{CallID: "call-1", Name: "lookup", Arguments: `{}`},
								}}, nil)
								return
							case 2:
								if len(messages) != 4 || messages[2].Role != message.RoleAssistant || messages[3].Role != message.RoleTool {
									t.Fatalf("follow-up lost or duplicated history: %+v", messages)
								}
								call, callOK := messages[2].Contents[0].(*message.FunctionCallContent)
								result, resultOK := messages[3].Contents[0].(*message.FunctionResultContent)
								if !callOK || !resultOK || call.CallID != result.CallID || result.Result != "found" {
									t.Fatalf("tool call/result pair was not preserved: %+v", messages)
								}
							case 3:
								if got := messageStrings(messages); !slices.Equal(got, []string{"start", "context", "", "", "done", "next", "context"}) {
									t.Fatalf("restored session request = %v", got)
								}
							default:
								t.Fatal("unexpected extra provider call")
							}
							yield(&agent.ResponseUpdate{Role: message.RoleAssistant, Contents: message.Contents{&message.TextContent{Text: "done"}}}, nil)
						}
					},
				}, agent.Config{
					RequirePerServiceCallHistoryPersistence: true,
					ContextProviders:                        []agent.ContextProvider{contextProvider},
					Tools:                                   []tool.Tool{fn},
				})
				session := &agent.Session{}
				opts := []agent.Option{agent.Stream(stream)}
				if withSession {
					opts = append(opts, agent.WithSession(session))
				}
				response, err := a.RunText(t.Context(), "start", opts...).Collect()
				if err != nil {
					t.Fatal(err)
				}
				if calls != 2 || contextInvoking != 1 || len(notifications) != 2 {
					t.Fatalf("calls/context loads/notifications = %d/%d/%d, want 2/1/2", calls, contextInvoking, len(notifications))
				}
				if len(notifications[0].RequestMessages) != 2 || len(notifications[1].RequestMessages) != 1 || notifications[1].RequestMessages[0].Role != message.RoleTool {
					t.Fatal("completion notifications replayed messages from an earlier call")
				}
				if response.String() != "done" || response.ConversationID == nil || *response.ConversationID == "" {
					t.Fatalf("response did not report retained history: %+v", response)
				}
				if withSession {
					if session.ServiceID() != *response.ConversationID {
						t.Fatal("session and response history IDs differ")
					}
					data, err := json.Marshal(session)
					if err != nil {
						t.Fatal(err)
					}
					var restored agent.Session
					if err := json.Unmarshal(data, &restored); err != nil {
						t.Fatal(err)
					}
					if _, err := a.RunText(t.Context(), "next", agent.WithSession(&restored), agent.Stream(stream)).Collect(); err != nil {
						t.Fatal(err)
					}
				}
			})
		}
	}
}

func TestAgent_MessageInjection_HistoryPersistenceAndFinalResponse(t *testing.T) {
	for _, perCall := range []bool{false, true} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("per-call=%t/stream=%t", perCall, stream), func(t *testing.T) {
				session := &agent.Session{}
				var calls int
				usage := &message.UsageContent{Details: message.UsageDetails{InputTokenCount: 2, AdditionalCounts: map[string]int64{"custom": 3}}}
				a := agent.New(agent.ProviderConfig{Run: func(_ context.Context, messages []*message.Message, _ ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
					return func(yield func(*agent.ResponseUpdate, error) bool) {
						calls++
						if calls == 1 {
							if err := session.EnqueueMessages(message.NewText("injected")); err != nil {
								t.Fatal(err)
							}
						} else {
							want := []string{"injected"}
							if perCall {
								want = []string{"original", "reply-1", "injected"}
							}
							if got := messageStrings(messages); !slices.Equal(got, want) {
								t.Fatalf("follow-up request = %v, want %v", got, want)
							}
						}
						yield(&agent.ResponseUpdate{
							ResponseID: fmt.Sprintf("response-%d", calls), MessageID: fmt.Sprintf("message-%d", calls), Role: message.RoleAssistant,
							Contents: message.Contents{&message.TextContent{Text: fmt.Sprintf("reply-%d", calls)}, usage},
						}, nil)
					}
				}}, agent.Config{EnableMessageInjection: true, RequirePerServiceCallHistoryPersistence: perCall})
				response, err := a.RunText(t.Context(), "original", agent.WithSession(session), agent.Stream(stream)).Collect()
				if err != nil {
					t.Fatal(err)
				}
				wantText := "reply-2"
				if stream {
					wantText = "reply-1\nreply-2"
				}
				if calls != 2 || response.ID != "response-2" || response.String() != wantText {
					t.Fatalf("calls=%d response ID=%q text=%q, want 2/response-2/%q", calls, response.ID, response.String(), wantText)
				}
				if got := response.Usage(); got.InputTokenCount != 4 || got.AdditionalCounts["custom"] != 6 {
					t.Errorf("usage = %+v, want totals from both calls", got)
				}
				if usage.Details.InputTokenCount != 2 || usage.Details.AdditionalCounts["custom"] != 3 {
					t.Fatal("usage aggregation mutated the provider's usage")
				}
				if perCall != (response.ConversationID != nil) {
					t.Errorf("retained history ID present=%t, want %t", response.ConversationID != nil, perCall)
				}
			})
		}
	}
}

func TestAgent_MessageInjection_NonStreamingUsesFinalConversationID(t *testing.T) {
	session := &agent.Session{}
	var calls int
	a := agent.New(agent.ProviderConfig{Run: func(_ context.Context, _ []*message.Message, opts ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		return func(yield func(*agent.ResponseUpdate, error) bool) {
			calls++
			if calls == 1 {
				if err := session.EnqueueMessages(message.NewText("injected")); err != nil {
					t.Fatal(err)
				}
				yield(&agent.ResponseUpdate{ConversationID: new("conversation-first"), Contents: message.Contents{&message.TextContent{Text: "first"}}}, nil)
				return
			}
			if id, _ := agent.GetOption(opts, agent.WithServiceID); id != "conversation-first" {
				t.Errorf("follow-up request ID = %q, want conversation-first", id)
			}
			yield(&agent.ResponseUpdate{Contents: message.Contents{&message.TextContent{Text: "final"}}}, nil)
		}
	}}, agent.Config{EnableMessageInjection: true})
	response, err := a.RunText(t.Context(), "start", agent.WithSession(session)).Collect()
	if err != nil {
		t.Fatal(err)
	}
	if calls != 2 || response.String() != "final" || response.ConversationID != nil || session.ServiceID() != "" {
		t.Fatalf("calls=%d text=%q conversation=%v session=%q; want only the final stateless response", calls, response.String(), response.ConversationID, session.ServiceID())
	}
}

func TestAgent_PerServiceCallHistory_PauseAndFailure(t *testing.T) {
	serviceErr := errors.New("service failed")
	for _, mode := range []string{"failure", "pause", "cancelled pause"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var saved []*message.Message
			history := agent.NewHistoryProvider(agent.HistoryProviderConfig{
				SourceID: "history",
				Provide:  func(context.Context, agent.InvokingContext) ([]*message.Message, error) { return saved, nil },
				Store: func(_ context.Context, invoked agent.InvokedContext) error {
					saved = append(saved, invoked.RequestMessages...)
					saved = append(saved, invoked.ResponseMessages...)
					return nil
				},
			})
			var notifications []agent.InvokedContext
			observer := contextProviderFunc{invoked: func(ctx context.Context, invoked agent.InvokedContext) error {
				notifications = append(notifications, invoked)
				if mode == "cancelled pause" && len(notifications) == 2 {
					if ctx.Err() != nil {
						t.Error("early-exit persistence received an already cancelled context")
					}
					return errors.New("cleanup failed")
				}
				return nil
			}}
			var calls, closed int
			fn := functool.MustNew(functool.Config{Name: "lookup"}, func(context.Context, struct{}) (string, error) { return "found", nil })
			a := agent.New(agent.ProviderConfig{
				RunLoop: toolautocall.New(toolautocall.Config{}),
				Run: func(context.Context, []*message.Message, ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
					return func(yield func(*agent.ResponseUpdate, error) bool) {
						calls++
						defer func() { closed++ }()
						if calls == 1 {
							yield(&agent.ResponseUpdate{Role: message.RoleAssistant, Contents: message.Contents{
								&message.FunctionCallContent{CallID: "call-1", Name: "lookup", Arguments: `{}`},
							}}, nil)
							return
						}
						if !yield(&agent.ResponseUpdate{Role: message.RoleAssistant, Contents: message.Contents{&message.TextContent{Text: "partial"}}}, nil) {
							return
						}
						yield(nil, serviceErr)
					}
				},
			}, agent.Config{
				RequirePerServiceCallHistoryPersistence: true,
				HistoryProvider:                         history,
				ContextProviders:                        []agent.ContextProvider{observer},
				Tools:                                   []tool.Tool{fn},
			})
			var runErr error
			for update, err := range a.RunText(ctx, "start", agent.WithSession(&agent.Session{}), agent.Stream(true)) {
				if err != nil {
					runErr = err
					break
				}
				if mode != "failure" && update != nil && update.String() == "partial" {
					if mode == "cancelled pause" {
						cancel()
					}
					break
				}
			}
			if calls != 2 || closed != 2 || len(notifications) != 2 {
				t.Fatalf("calls/closed/notifications = %d/%d/%d, want 2/2/2", calls, closed, len(notifications))
			}
			last := notifications[1]
			if len(last.RequestMessages) != 1 || last.RequestMessages[0].Role != message.RoleTool || len(last.ResponseMessages) != 0 {
				t.Fatalf("second notification lost the input or retained an incomplete response: %+v", last)
			}
			if mode == "failure" {
				if !errors.Is(runErr, serviceErr) || !errors.Is(last.Err, serviceErr) || len(saved) != 2 {
					t.Fatalf("failed call error=%v notification=%v saved=%d; want original failure without persisting the failed call", runErr, last.Err, len(saved))
				}
			} else if runErr != nil || last.Err != nil || len(saved) != 3 || saved[2].Role != message.RoleTool {
				t.Fatalf("pause error=%v notification=%v saved=%+v; want the pending tool result persisted", runErr, last.Err, saved)
			}
		})
	}
}

func TestAgent_PerServiceCallHistory_RealConversationID(t *testing.T) {
	serviceErr := errors.New("second service call failed")
	for _, stream := range []bool{false, true} {
		for _, tc := range []struct {
			name      string
			initialID string
			fail      bool
		}{
			{name: "new conversation"},
			{name: "existing conversation", initialID: "conversation-0"},
			{name: "failure retains last completed call", initialID: "conversation-0", fail: true},
		} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				simulatedStream := stream && tc.initialID == ""
				session := &agent.Session{}
				session.SetServiceID(tc.initialID)
				var calls int
				var notifications []agent.InvokedContext
				observer := contextProviderFunc{invoked: func(_ context.Context, invoked agent.InvokedContext) error {
					notifications = append(notifications, invoked)
					return nil
				}}
				fn := functool.MustNew(functool.Config{Name: "lookup"}, func(context.Context, struct{}) (string, error) {
					if session.ServiceID() != "conversation-1" || len(notifications) != 1 {
						t.Fatal("tool ran before the completed service call's session update and notification")
					}
					return "found", nil
				})
				a := agent.New(agent.ProviderConfig{
					RunLoop: toolautocall.New(toolautocall.Config{}),
					Run: func(_ context.Context, messages []*message.Message, opts ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
						return func(yield func(*agent.ResponseUpdate, error) bool) {
							calls++
							wantID := tc.initialID
							if calls == 2 {
								wantID = "conversation-1"
								wantMessages := 1
								if simulatedStream {
									// ID-less updates on an initially local stream keep
									// advertising local persistence for the next call.
									wantID = ""
									wantMessages = 3
								}
								if len(messages) != wantMessages || messages[len(messages)-1].Role != message.RoleTool {
									t.Fatalf("follow-up messages=%+v, want %d messages ending in the new tool result", messages, wantMessages)
								}
							}
							if id, _ := agent.GetOption(opts, agent.WithServiceID); id != wantID {
								t.Errorf("request ID = %q, want %q", id, wantID)
							}
							if calls == 2 && tc.fail {
								yield(nil, serviceErr)
								return
							}
							if !yield(&agent.ResponseUpdate{ConversationID: new(fmt.Sprintf("conversation-%d", calls))}, nil) {
								return
							}
							contents := message.Contents{&message.TextContent{Text: "done"}}
							if calls == 1 {
								contents = message.Contents{&message.FunctionCallContent{CallID: "call-1", Name: "lookup", Arguments: `{}`}}
							}
							yield(&agent.ResponseUpdate{Role: message.RoleAssistant, Contents: contents}, nil)
						}
					},
				}, agent.Config{
					RequirePerServiceCallHistoryPersistence: true,
					ContextProviders:                        []agent.ContextProvider{observer},
					Tools:                                   []tool.Tool{fn},
				})
				response, err := a.RunText(t.Context(), "start", agent.WithSession(session), agent.Stream(stream)).Collect()
				if calls != 2 || len(notifications) != 2 {
					t.Fatalf("calls/notifications = %d/%d, want 2/2", calls, len(notifications))
				}
				if tc.fail {
					if !errors.Is(err, serviceErr) || !errors.Is(notifications[1].Err, serviceErr) || session.ServiceID() != "conversation-1" {
						t.Fatalf("failure error=%v notification=%v session=%q", err, notifications[1].Err, session.ServiceID())
					}
				} else if err != nil {
					t.Fatal(err)
				} else {
					if response.ConversationID == nil || *response.ConversationID == "" || session.ServiceID() != "conversation-2" {
						t.Fatalf("response/session ID = %v/%q, want a retained-history response ID and conversation-2 on the session", response.ConversationID, session.ServiceID())
					}
					if gotRealID := *response.ConversationID == "conversation-2"; gotRealID == simulatedStream {
						t.Errorf("response has real service ID=%t, want %t", gotRealID, !simulatedStream)
					}
				}
			})
		}
	}
}

func TestAgent_PerServiceCallHistory_ConflictsAfterNotifyingProviders(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, withResponse := range []bool{false, true} {
			t.Run(fmt.Sprintf("stream=%t/response=%t", stream, withResponse), func(t *testing.T) {
				var notifications []agent.InvokedContext
				history := agent.NewHistoryProvider(agent.HistoryProviderConfig{SourceID: "history", Store: func(_ context.Context, invoked agent.InvokedContext) error {
					notifications = append(notifications, invoked)
					return nil
				}})
				a := agent.New(agent.ProviderConfig{Run: func(context.Context, []*message.Message, ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
					return func(yield func(*agent.ResponseUpdate, error) bool) {
						update := &agent.ResponseUpdate{ConversationID: new("service-conversation")}
						if withResponse {
							update.Role = message.RoleAssistant
							update.Contents = message.Contents{&message.TextContent{Text: "response"}}
						}
						yield(update, nil)
					}
				}}, agent.Config{HistoryProvider: history, RequirePerServiceCallHistoryPersistence: true})
				session := &agent.Session{}
				_, err := a.RunText(t.Context(), "start", agent.WithSession(session), agent.Stream(stream)).Collect()
				if err == nil || !strings.Contains(err.Error(), "HistoryProvider") || len(notifications) != 1 || session.ServiceID() != "" {
					t.Fatalf("error=%v notifications=%d session=%q; want conflict after one notification without committing the ID", err, len(notifications), session.ServiceID())
				}
				if notifications[0].Err != nil {
					t.Fatalf("notification error = %v, want successful service call before conflict", notifications[0].Err)
				}
				if got := messageStrings(notifications[0].RequestMessages); !slices.Equal(got, []string{"start"}) {
					t.Fatalf("stored requests = %v, want [start]", got)
				}
				if withResponse {
					if got := messageStrings(notifications[0].ResponseMessages); !slices.Equal(got, []string{"response"}) {
						t.Fatalf("stored responses = %v, want [response]", got)
					}
				}
			})
		}
	}
}

func TestAgent_PerServiceCallHistory_ApprovalRoundTrip(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprint(stream), func(t *testing.T) {
			var calls, toolCalls int
			fn := tool.ApprovalRequiredFunc(functool.MustNew(functool.Config{Name: "lookup"}, func(context.Context, struct{}) (string, error) {
				toolCalls++
				return "found", nil
			}))
			a := agent.New(agent.ProviderConfig{
				RunLoop: toolautocall.New(toolautocall.Config{}),
				Run: func(_ context.Context, messages []*message.Message, _ ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
					return func(yield func(*agent.ResponseUpdate, error) bool) {
						calls++
						if calls == 1 {
							yield(&agent.ResponseUpdate{Role: message.RoleAssistant, Contents: message.Contents{
								&message.FunctionCallContent{CallID: "call-1", Name: "lookup", Arguments: `{}`},
							}}, nil)
							return
						}
						if len(messages) != 3 || messages[0].String() != "start" || messages[1].Role != message.RoleAssistant || messages[2].Role != message.RoleTool {
							t.Fatalf("approved request lost or duplicated history: %+v", messages)
						}
						call, callOK := messages[1].Contents[0].(*message.FunctionCallContent)
						result, resultOK := messages[2].Contents[0].(*message.FunctionResultContent)
						if !callOK || !resultOK || call.CallID != "call-1" || result.CallID != call.CallID {
							t.Fatalf("approval did not preserve the original call/result pair: %+v", messages)
						}
						yield(&agent.ResponseUpdate{Role: message.RoleAssistant, Contents: message.Contents{&message.TextContent{Text: "done"}}}, nil)
					}
				},
			}, agent.Config{Tools: []tool.Tool{fn}, RequirePerServiceCallHistoryPersistence: true})
			session := &agent.Session{}
			response, err := a.RunText(t.Context(), "start", agent.WithSession(session), agent.Stream(stream)).Collect()
			if err != nil {
				t.Fatal(err)
			}
			var request *message.ToolApprovalRequestContent
			for content := range response.Contents() {
				if approval, ok := content.(*message.ToolApprovalRequestContent); ok {
					request = approval
				}
			}
			if request == nil || toolCalls != 0 {
				t.Fatal("expected an approval request before executing the tool")
			}
			data, err := json.Marshal(session)
			if err != nil {
				t.Fatal(err)
			}
			var restored agent.Session
			if err := json.Unmarshal(data, &restored); err != nil {
				t.Fatal(err)
			}
			if _, err := a.RunMessage(t.Context(), message.New(request.CreateResponse(true, "")), agent.WithSession(&restored), agent.Stream(stream)).Collect(); err != nil {
				t.Fatal(err)
			}
			if calls != 2 || toolCalls != 1 {
				t.Fatalf("provider/tool calls = %d/%d, want 2/1", calls, toolCalls)
			}
		})
	}
}

func TestAgent_PerServiceCallHistory_BackgroundAndContinuation(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, continuation := range []bool{false, true} {
			t.Run(fmt.Sprintf("stream=%t/continuation=%t", stream, continuation), func(t *testing.T) {
				var historyLoads, notifications int
				history := agent.NewHistoryProvider(agent.HistoryProviderConfig{
					SourceID: "history",
					Provide: func(context.Context, agent.InvokingContext) ([]*message.Message, error) {
						historyLoads++
						return []*message.Message{message.NewText("history")}, nil
					},
					Store: func(_ context.Context, invoked agent.InvokedContext) error {
						notifications++
						if got := messageStrings(invoked.ResponseMessages); !slices.Equal(got, []string{"done"}) {
							t.Errorf("stored response = %v, want [done]", got)
						}
						return nil
					},
				})
				a := agent.New(agent.ProviderConfig{Run: func(_ context.Context, messages []*message.Message, _ ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
					return func(yield func(*agent.ResponseUpdate, error) bool) {
						if continuation && len(messages) != 0 || !continuation && (len(messages) != 1 || messages[0].String() != "start") {
							t.Fatalf("unexpected history in background request: %+v", messages)
						}
						yield(&agent.ResponseUpdate{Role: message.RoleAssistant, Contents: message.Contents{&message.TextContent{Text: "done"}}}, nil)
					}
				}}, agent.Config{HistoryProvider: history, RequirePerServiceCallHistoryPersistence: true})
				session := &agent.Session{}
				opts := []agent.Option{agent.WithSession(session), agent.Stream(stream)}
				messages := []*message.Message{message.NewText("start")}
				if continuation {
					opts = append(opts, agent.WithContinuationToken("response-1"))
					messages = nil
				} else {
					opts = append(opts, agent.AllowBackgroundResponses(true))
				}
				response, err := a.Run(t.Context(), messages, opts...).Collect()
				if err != nil {
					t.Fatal(err)
				}
				if historyLoads != 0 || notifications != 1 || response.ConversationID != nil || session.ServiceID() != "" {
					t.Fatalf("loads=%d notifications=%d response/session ID=%v/%q; want one end-of-run notification without local history simulation", historyLoads, notifications, response.ConversationID, session.ServiceID())
				}
			})
		}
	}
}

func TestAgent_PerServiceCallHistory_AbandonedStreamWithContinuationToken(t *testing.T) {
	for _, withToken := range []bool{false, true} {
		t.Run(fmt.Sprintf("token=%t", withToken), func(t *testing.T) {
			var stored [][]*message.Message
			history := agent.NewHistoryProvider(agent.HistoryProviderConfig{
				SourceID: "history",
				Store: func(_ context.Context, invoked agent.InvokedContext) error {
					stored = append(stored, invoked.RequestMessages)
					return nil
				},
			})
			a := agent.New(agent.ProviderConfig{Run: func(context.Context, []*message.Message, ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
				return func(yield func(*agent.ResponseUpdate, error) bool) {
					update := &agent.ResponseUpdate{Role: message.RoleAssistant, Contents: message.Contents{&message.TextContent{Text: "partial"}}}
					if withToken {
						update.ContinuationToken = "response-1"
					}
					yield(update, nil)
				}
			}}, agent.Config{HistoryProvider: history, RequirePerServiceCallHistoryPersistence: true})
			for _, err := range a.Run(t.Context(), []*message.Message{message.NewText("start")}, agent.WithSession(&agent.Session{}), agent.Stream(true), agent.AllowBackgroundResponses(true)) {
				if err != nil {
					t.Fatal(err)
				}
				break
			}
			if len(stored) != 1 || !slices.Equal(messageStrings(stored[0]), []string{"start"}) {
				t.Fatalf("per-call history did not retain the interrupted call's inputs: %v", stored)
			}
		})
	}
}

func TestAgent_PerServiceCallHistory_EarlyExitAfterToolUpdate(t *testing.T) {
	var stored [][]*message.Message
	history := agent.NewHistoryProvider(agent.HistoryProviderConfig{
		SourceID: "history",
		Store: func(_ context.Context, invoked agent.InvokedContext) error {
			stored = append(stored, invoked.RequestMessages)
			return nil
		},
	})
	lookup := tool.ApprovalRequiredFunc(functool.MustNew(functool.Config{Name: "lookup"}, func(context.Context, struct{}) (string, error) {
		return "found", nil
	}))
	a := agent.New(agent.ProviderConfig{
		RunLoop: toolautocall.New(toolautocall.Config{}),
		Run: func(context.Context, []*message.Message, ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
			return func(yield func(*agent.ResponseUpdate, error) bool) {
				yield(&agent.ResponseUpdate{Role: message.RoleAssistant, Contents: message.Contents{
					&message.FunctionCallContent{CallID: "call-1", Name: "lookup", Arguments: `{}`},
				}}, nil)
			}
		},
	}, agent.Config{
		HistoryProvider:                         history,
		RequirePerServiceCallHistoryPersistence: true,
		Tools:                                   []tool.Tool{lookup},
	})

	approvalSeen := false
	for update, err := range a.RunText(t.Context(), "start", agent.WithSession(&agent.Session{}), agent.Stream(true)) {
		if err != nil {
			t.Fatal(err)
		}
		if update != nil {
			for _, content := range update.Contents {
				if _, ok := content.(*message.ToolApprovalRequestContent); ok {
					approvalSeen = true
					break
				}
			}
		}
		if approvalSeen {
			break
		}
	}
	if !approvalSeen {
		t.Fatal("expected tool approval update")
	}
	if len(stored) != 1 || !slices.Equal(messageStrings(stored[0]), []string{"start"}) {
		t.Fatalf("stored requests = %v, want one [start] notification", stored)
	}
}

func TestAgent_PerServiceCallHistory_ContextProviderEnablesBackgroundPersistence(t *testing.T) {
	var stored [][]*message.Message
	history := agent.NewHistoryProvider(agent.HistoryProviderConfig{
		SourceID: "history",
		Store: func(_ context.Context, invoked agent.InvokedContext) error {
			stored = append(stored, invoked.RequestMessages)
			return nil
		},
	})
	var contextNotifications int
	contextProvider := contextProviderFunc{
		invoking: func(_ context.Context, invoking agent.InvokingContext) ([]*message.Message, []agent.Option, error) {
			return invoking.Messages, append(slices.Clone(invoking.Options), agent.AllowBackgroundResponses(true)), nil
		},
		invoked: func(context.Context, agent.InvokedContext) error {
			contextNotifications++
			return nil
		},
	}
	a := agent.New(agent.ProviderConfig{Run: func(context.Context, []*message.Message, ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		return func(yield func(*agent.ResponseUpdate, error) bool) {
			yield(&agent.ResponseUpdate{Role: message.RoleAssistant, Contents: message.Contents{&message.TextContent{Text: "done"}}}, nil)
		}
	}}, agent.Config{
		HistoryProvider:                         history,
		RequirePerServiceCallHistoryPersistence: true,
		ContextProviders:                        []agent.ContextProvider{contextProvider},
	})

	if _, err := a.RunText(t.Context(), "start", agent.WithSession(&agent.Session{})).Collect(); err != nil {
		t.Fatal(err)
	}
	if len(stored) != 1 || !slices.Equal(messageStrings(stored[0]), []string{"start"}) || contextNotifications != 1 {
		t.Fatalf("stored=%v context notifications=%d; want one history and context notification for [start]", stored, contextNotifications)
	}
}

func TestAgent_PerServiceCallHistory_AbandonedStreamWithInjectedMessages(t *testing.T) {
	for _, background := range []bool{false, true} {
		t.Run(fmt.Sprintf("background=%t", background), func(t *testing.T) {
			session := &agent.Session{}
			var stored [][]*message.Message
			history := agent.NewHistoryProvider(agent.HistoryProviderConfig{
				SourceID: "history",
				Store: func(_ context.Context, invoked agent.InvokedContext) error {
					stored = append(stored, invoked.RequestMessages)
					return nil
				},
			})
			a := agent.New(agent.ProviderConfig{Run: func(context.Context, []*message.Message, ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
				return func(yield func(*agent.ResponseUpdate, error) bool) {
					yield(&agent.ResponseUpdate{Role: message.RoleAssistant, Contents: message.Contents{&message.TextContent{Text: "done"}}}, nil)
				}
			}}, agent.Config{
				HistoryProvider:                         history,
				EnableMessageInjection:                  true,
				RequirePerServiceCallHistoryPersistence: true,
			})
			if err := session.EnqueueMessages(message.NewText("injected")); err != nil {
				t.Fatal(err)
			}
			for _, err := range a.RunText(t.Context(), "start", agent.WithSession(session), agent.Stream(true), agent.AllowBackgroundResponses(background)) {
				if err != nil {
					t.Fatal(err)
				}
				break
			}
			if len(stored) != 1 || !slices.Equal(messageStrings(stored[0]), []string{"start", "injected"}) {
				t.Fatalf("stored requests = %v, want one [start injected] notification", stored)
			}
		})
	}
}

func TestAgent_PerServiceCallHistory_BackgroundPauseAndFailure(t *testing.T) {
	serviceErr := errors.New("background service failed")
	notificationErr := errors.New("notification failed")
	for _, continuation := range []bool{false, true} {
		for _, tc := range []struct {
			mode   string
			stream bool
		}{
			{mode: "failure"},
			{mode: "failure", stream: true},
			{mode: "pause", stream: true},
			{mode: "cancelled pause", stream: true},
		} {
			mode := tc.mode
			t.Run(fmt.Sprintf("stream=%t/continuation=%t/%s", tc.stream, continuation, mode), func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var notifications []agent.InvokedContext
				observer := contextProviderFunc{invoked: func(ctx context.Context, invoked agent.InvokedContext) error {
					notifications = append(notifications, invoked)
					if mode == "cancelled pause" && ctx.Err() != nil {
						t.Error("early-exit persistence received a cancelled context")
					}
					return notificationErr
				}}
				closed := false
				a := agent.New(agent.ProviderConfig{Run: pausableRun(func(context.Context, []*message.Message, ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
					return func(yield func(*agent.ResponseUpdate, error) bool) {
						defer func() { closed = true }()
						if !yield(&agent.ResponseUpdate{Role: message.RoleAssistant, Contents: message.Contents{&message.TextContent{Text: "partial"}}}, nil) {
							return
						}
						yield(nil, serviceErr)
					}
				})}, agent.Config{
					RequirePerServiceCallHistoryPersistence: true,
					ContextProviders:                        []agent.ContextProvider{observer},
				})
				session := &agent.Session{}
				opts := []agent.Option{agent.WithSession(session), agent.Stream(tc.stream)}
				messages := []*message.Message{message.NewText("start")}
				if continuation {
					opts = append(opts, agent.WithContinuationToken(pauseRun(t, a, session, nil, &agent.ResponseUpdate{ContinuationToken: "response-1"})))
					messages = nil
				} else {
					opts = append(opts, agent.AllowBackgroundResponses(true))
				}
				var runErr error
				for update, err := range a.Run(ctx, messages, opts...) {
					if err != nil {
						runErr = err
						break
					}
					if update.ConversationID != nil {
						t.Error("background update advertised simulated local history")
					}
					if mode != "failure" {
						if mode == "cancelled pause" {
							cancel()
						}
						break
					}
				}
				if !closed || session.ServiceID() != "" {
					t.Fatalf("closed=%t session=%q; incomplete calls must release the stream without changing the session ID", closed, session.ServiceID())
				}
				if continuation && mode != "failure" {
					if len(notifications) != 0 {
						t.Fatal("an abandoned continuation without new inputs should not notify providers")
					}
					return
				}
				if len(notifications) != 1 {
					t.Fatalf("notifications=%d, want one per-call notification", len(notifications))
				}
				notification := notifications[0]
				if !slices.Equal(notification.RequestMessages, messages) || len(notification.ResponseMessages) != 0 {
					t.Fatalf("notification must contain only this call's inputs, not its partial response: %+v", notification)
				}
				if mode == "failure" {
					if !errors.Is(runErr, serviceErr) || !errors.Is(runErr, notificationErr) || !errors.Is(notification.Err, serviceErr) {
						t.Fatalf("run error=%v notification error=%v; want original service failure retained with the notification failure", runErr, notification.Err)
					}
				} else if runErr != nil || notification.Err != nil {
					t.Fatalf("run error=%v notification error=%v; a cooperative pause must persist inputs best-effort", runErr, notification.Err)
				}
			})
		}
	}
}

func TestAgent_PerServiceCallHistory_StreamingUsesInitialSimulationMode(t *testing.T) {
	for _, tc := range []struct {
		name         string
		initialID    string
		background   bool
		continuation bool
		wantLocalID  bool
	}{
		{name: "local request", wantLocalID: true},
		{name: "service-managed request", initialID: "conversation-request"},
		{name: "background request", background: true},
		{name: "continuation request", continuation: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := agent.New(agent.ProviderConfig{Run: func(context.Context, []*message.Message, ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
				return func(yield func(*agent.ResponseUpdate, error) bool) {
					if !yield(&agent.ResponseUpdate{ConversationID: new("conversation-response")}, nil) {
						return
					}
					yield(&agent.ResponseUpdate{Role: message.RoleAssistant, Contents: message.Contents{&message.TextContent{Text: "done"}}}, nil)
				}
			}}, agent.Config{RequirePerServiceCallHistoryPersistence: true})
			session := &agent.Session{}
			session.SetServiceID(tc.initialID)
			opts := []agent.Option{agent.WithSession(session), agent.Stream(true), agent.AllowBackgroundResponses(tc.background)}
			messages := []*message.Message{message.NewText("start")}
			if tc.continuation {
				opts = append(opts, agent.WithContinuationToken("response-1"))
				messages = nil
			}
			var updates []*agent.ResponseUpdate
			for update, err := range a.Run(t.Context(), messages, opts...) {
				if err != nil {
					t.Fatal(err)
				}
				updates = append(updates, update)
			}
			if len(updates) != 2 || updates[0].ConversationID == nil || *updates[0].ConversationID != "conversation-response" {
				t.Fatalf("expected the original service ID on the first of two updates: %+v", updates)
			}
			id := updates[1].ConversationID
			if tc.wantLocalID {
				if id == nil || *id == "" || *id == "conversation-response" {
					t.Errorf("later ID-less update should advertise local persistence for an initially local request, got %v", id)
				}
			} else if id != nil {
				t.Errorf("later ID-less update should remain unchanged when simulation is skipped, got %q", *id)
			}
			if session.ServiceID() != "conversation-response" {
				t.Errorf("session must use the original service response ID, got %q", session.ServiceID())
			}
		})
	}
}

func TestAgent_RunText(t *testing.T) {
	var capturedMessages []*message.Message
	responseBuilder := agenttest.NewResponseBuilder(
		func(ctx context.Context, messages []*message.Message, opts ...agent.Option) {
			capturedMessages = messages
		},
	).AddText("Hello, world!")

	a := agenttest.New(responseBuilder.Build())

	ctx := t.Context()
	resp, err := a.RunText(ctx, "test message").Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Verify message was converted correctly
	if len(capturedMessages) != 1 {
		t.Fatalf("expected 1 message, got %d", len(capturedMessages))
	}

	if capturedMessages[0].Role != message.RoleUser {
		t.Errorf("expected role %s, got %s", message.RoleUser, capturedMessages[0].Role)
	}

	textContent, ok := capturedMessages[0].Contents[0].(*message.TextContent)
	if !ok {
		t.Fatalf("expected TextContent, got %T", capturedMessages[0].Contents[0])
	}

	if textContent.Text != "test message" {
		t.Errorf("expected text 'test message', got %q", textContent.Text)
	}

	// Verify response and author info
	if len(resp.Messages) != 1 {
		t.Fatalf("expected 1 response message, got %d", len(resp.Messages))
	}

	if resp.Messages[0].Role != message.RoleAssistant {
		t.Errorf("expected role %s, got %s", message.RoleAssistant, resp.Messages[0].Role)
	}

	if resp.AgentID != a.ID() {
		t.Errorf("expected agent ID %q, got %q", a.ID(), resp.AgentID)
	}

	if resp.Messages[0].AuthorName != a.Name() {
		t.Errorf("expected author name %q, got %q", a.Name(), resp.Messages[0].AuthorName)
	}
}

func TestAgent_RunTextRejectsBlankMessage(t *testing.T) {
	providerCalled := false
	a := agent.New(agent.ProviderConfig{
		Run: func(context.Context, []*message.Message, ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
			providerCalled = true
			return func(func(*agent.ResponseUpdate, error) bool) {}
		},
	}, agent.Config{ID: "test-agent"})

	for _, input := range []string{"", " ", "\t"} {
		if _, err := a.RunText(t.Context(), input).Collect(); err == nil {
			t.Errorf("RunText(%q) error = nil, want blank-message error", input)
		}
	}
	if providerCalled {
		t.Fatal("provider was called for blank input")
	}
}

func TestAgent_Run_AppliesAuthorAttributionAfterProviderMiddleware(t *testing.T) {
	var observed bool
	middleware := agent.Hooks{Provider: func(next agent.RunFunc, ctx context.Context, messages []*message.Message, options ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		return func(yield func(*agent.ResponseUpdate, error) bool) {
			for update, err := range next(ctx, messages, options...) {
				if update != nil {
					observed = true
					if update.AgentID != "" || update.AuthorName != "" {
						t.Errorf("expected attribution after provider middleware, got agent ID %q and author name %q", update.AgentID, update.AuthorName)
					}
				}
				if !yield(update, err) {
					return
				}
			}
		}
	}}

	run := func(context.Context, []*message.Message, ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		return func(yield func(*agent.ResponseUpdate, error) bool) {
			yield(&agent.ResponseUpdate{Role: message.RoleAssistant}, nil)
		}
	}
	a := agent.New(agent.ProviderConfig{Run: run}, agent.Config{
		ID:          "test-agent",
		Name:        "Test Agent",
		Middlewares: []agent.Middleware{middleware},
	})

	for update, err := range a.RunText(t.Context(), "hello") {
		if err != nil {
			t.Fatal(err)
		}
		if update.AgentID != a.ID() || update.AuthorName != a.Name() {
			t.Fatalf("expected agent attribution, got agent ID %q and author name %q", update.AgentID, update.AuthorName)
		}
	}
	if !observed {
		t.Fatal("expected provider middleware to observe a response update")
	}
}

func TestAgent_RunMessage(t *testing.T) {
	var capturedMessages []*message.Message
	var capturedOptions []agent.Option
	responseBuilder := agenttest.NewResponseBuilder(
		func(ctx context.Context, messages []*message.Message, opts ...agent.Option) {
			capturedMessages = messages
			capturedOptions = opts
		},
	).AddText("response")

	a := agenttest.New(responseBuilder.Build())

	ctx := t.Context()
	inputMsg := message.NewText("input")
	customOption := agent.Stream(false)
	resp, err := a.RunMessage(ctx, inputMsg, customOption).Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Verify message was passed through
	if len(capturedMessages) != 1 {
		t.Fatalf("expected 1 message, got %d", len(capturedMessages))
	}

	if capturedMessages[0] != inputMsg {
		t.Errorf("expected input message to be passed through")
	}

	// Verify options were passed
	if len(capturedOptions) == 0 {
		t.Fatal("expected options to be passed, got none")
	}

	if _, ok := agent.GetOption(capturedOptions, agent.Stream); !ok {
		t.Error("expected Stream option to be present")
	}

	if len(resp.Messages) != 1 {
		t.Fatalf("expected 1 response message, got %d", len(resp.Messages))
	}
}

func TestAgent_RunMessageRejectsNil(t *testing.T) {
	a := agenttest.New(agenttest.NewResponseBuilder().Build())
	if _, err := a.RunMessage(t.Context(), nil).Collect(); err == nil {
		t.Fatal("RunMessage(nil) error = nil, want error")
	}
}

func TestAgent_Run(t *testing.T) {
	var capturedMessages []*message.Message
	responseBuilder := agenttest.NewResponseBuilder(
		func(ctx context.Context, messages []*message.Message, opts ...agent.Option) {
			capturedMessages = messages
		},
	).AddText("response")

	a := agenttest.New(responseBuilder.Build())

	messages := []*message.Message{
		message.NewText("first"),
		message.NewText("second"),
	}

	ctx := t.Context()
	resp, err := a.Run(ctx, messages).Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(capturedMessages) != 2 {
		t.Fatalf("expected 2 messages, got %d", len(capturedMessages))
	}

	if len(resp.Messages) != 1 {
		t.Fatalf("expected 1 response message, got %d", len(resp.Messages))
	}
}

func TestAgent_Run_DoesNotMutateInputOptionBackingArray(t *testing.T) {
	a := agenttest.New(agenttest.NewResponseBuilder().AddText("response").Build())
	options := make([]agent.Option, 1, 3)
	options[0] = agent.Stream(false)
	firstSentinel := agent.WithInstructions("first sentinel")
	secondSentinel := agent.WithInstructions("second sentinel")
	backing := options[:cap(options)]
	backing[1] = firstSentinel
	backing[2] = secondSentinel

	if _, err := a.RunText(t.Context(), "input", options...).Collect(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if backing[1] != firstSentinel || backing[2] != secondSentinel {
		t.Fatal("expected Agent.Run not to modify the input option backing array")
	}
}

func TestAgent_Run_RejectsMessagesWithContinuationToken(t *testing.T) {
	var runner agenttest.Runner
	token := "token-123"
	a := agent.New(agent.ProviderConfig{
		CreateSession: func(context.Context, *agent.Session, ...agent.Option) error {
			t.Fatal("created a session for invalid resume arguments")
			return nil
		},
		Run: runner.Run,
	}, agent.Config{RunOptions: []agent.Option{agent.WithContinuationToken(token)}})
	_, err := a.RunText(t.Context(), "test").Collect()
	if err == nil {
		t.Fatal("expected error when continuation token and messages are both provided")
	}
	if err.Error() != "messages are not allowed when continuing a background response using a continuation token" {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestAgent_Run_CreatesSession(t *testing.T) {
	var capturedOptions []agent.Option
	responseBuilder := agenttest.NewResponseBuilder(
		func(ctx context.Context, messages []*message.Message, opts ...agent.Option) {
			capturedOptions = opts
		},
	).AddText("response")

	a := agenttest.New(responseBuilder.Build())

	ctx := t.Context()
	_, err := a.RunText(ctx, "test").Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Check that a session was created and passed
	session, ok := agent.GetOption(capturedOptions, agent.WithSession)
	if !ok {
		t.Fatal("expected session to be created")
	}

	if session == nil {
		t.Error("expected session to be non-nil")
	}
}

func TestAgent_Run_RequiresSessionWhenAllowBackgroundResponsesEnabled(t *testing.T) {
	runCalled := false
	responseBuilder := agenttest.NewResponseBuilder(
		func(ctx context.Context, messages []*message.Message, opts ...agent.Option) {
			runCalled = true
		},
	).AddText("response")

	a := agenttest.New(responseBuilder.Build())

	ctx := t.Context()
	_, err := a.RunText(ctx, "test", agent.AllowBackgroundResponses(true)).Collect()
	if err == nil {
		t.Fatal("expected error when AllowBackgroundResponses is enabled without a session")
	}
	if err.Error() != "a session must be provided when AllowBackgroundResponses is enabled" {
		t.Fatalf("unexpected error: %v", err)
	}
	if runCalled {
		t.Fatal("expected run function not to be called when validation fails")
	}
}

func TestAgent_Run_RejectsNilSessionWhenAllowBackgroundResponsesEnabled(t *testing.T) {
	for _, stream := range []bool{false, true} {
		runCalled := false
		a := agenttest.New(agenttest.NewResponseBuilder(
			func(context.Context, []*message.Message, ...agent.Option) {
				runCalled = true
			},
		).AddText("response").Build())

		_, err := a.RunText(t.Context(), "test", agent.WithSession(nil), agent.AllowBackgroundResponses(true), agent.Stream(stream)).Collect()
		if err == nil || err.Error() != "a session must be provided when AllowBackgroundResponses is enabled" {
			t.Fatalf("RunText() with stream=%t error = %v, want session-required error", stream, err)
		}
		if runCalled {
			t.Fatalf("run function called with a nil background-response session and stream=%t", stream)
		}
	}
}

func TestAgent_Run_UsesProvidedSession(t *testing.T) {
	var capturedOptions []agent.Option
	responseBuilder := agenttest.NewResponseBuilder(
		func(ctx context.Context, messages []*message.Message, opts ...agent.Option) {
			capturedOptions = opts
		},
	).AddText("response")

	a := agenttest.New(responseBuilder.Build())

	ctx := t.Context()
	providedSession := agenttest.CreateSession()
	_, err := a.RunText(ctx, "test", agent.WithSession(providedSession)).Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	session, ok := agent.GetOption(capturedOptions, agent.WithSession)
	if !ok {
		t.Fatal("expected session to be present")
	}

	if session != providedSession {
		t.Error("expected provided session to be used")
	}
}

func TestAgent_InitializesSessionBeforeCallbacks(t *testing.T) {
	for _, tc := range []struct {
		name             string
		create           bool
		providerCallback bool
		provided         bool
		configured       bool
	}{
		{name: "CreateSession provider callback", create: true, providerCallback: true},
		{name: "automatic provider callback", providerCallback: true},
		{name: "automatic middleware"},
		{name: "provided zero value", provided: true},
		{name: "configured zero value", configured: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantID := ""
			if tc.create {
				wantID = "requested"
			}
			var captured *agent.Session
			checkSession := func(session *agent.Session) {
				captured = session
				if got := session.ServiceID(); got != wantID {
					t.Fatalf("ServiceID before callback writes = %q, want %q", got, wantID)
				}
				const keys = 32
				start := make(chan struct{})
				var wg sync.WaitGroup
				for i := range keys {
					wg.Go(func() {
						<-start
						key := fmt.Sprintf("key%d", i)
						session.Set(key, i)
						target := any(session)
						if i%2 == 0 {
							target = *session
						}
						data, err := json.Marshal(target)
						if err != nil {
							t.Error(err)
							return
						}
						var payload struct {
							State     map[string]int
							ServiceID string
						}
						if err := json.Unmarshal(data, &payload); err != nil {
							t.Error(err)
							return
						}
						if value, ok := payload.State[key]; !ok || value != i || payload.ServiceID != wantID {
							t.Errorf("snapshot after Set(%q, %d) = %s, want stored value and service ID %q", key, i, data, wantID)
						}
					})
				}
				close(start)
				wg.Wait()
				for i := range keys {
					var value int
					key := fmt.Sprintf("key%d", i)
					if ok, err := session.Get(key, &value); err != nil || !ok || value != i {
						t.Fatalf("Get(%q) = (%d, %v, %v), want (%d, true, nil)", key, value, ok, err, i)
					}
				}
			}

			runner := &agenttest.Runner{Responses: agenttest.NewResponseBuilder().AddText("done").Build()}
			provider := agent.ProviderConfig{Run: runner.Run}
			var cfg agent.Config
			if tc.providerCallback {
				provider.CreateSession = func(_ context.Context, session *agent.Session, _ ...agent.Option) error {
					checkSession(session)
					return nil
				}
			} else {
				cfg.Middlewares = []agent.Middleware{
					agent.Hooks{Agent: func(next agent.RunFunc, ctx context.Context, messages []*message.Message, options ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
						session, ok := agent.GetOption(options, agent.WithSession)
						if !ok || session == nil {
							t.Fatal("middleware did not receive a session")
						}
						checkSession(session)
						return next(ctx, messages, options...)
					}},
				}
			}
			var provided agent.Session
			options := []agent.Option{agent.WithServiceID("requested")}
			if tc.provided {
				options = append(options, agent.WithSession(&provided))
			}
			if tc.configured {
				cfg.RunOptions = []agent.Option{agent.WithSession(&provided)}
			}
			a := agent.New(provider, cfg)
			if tc.create {
				session, err := a.CreateSession(t.Context(), options...)
				if err != nil {
					t.Fatal(err)
				}
				if session != captured {
					t.Fatal("CreateSession returned a different session from its callback")
				}
			} else if _, err := a.RunText(t.Context(), "test", options...).Collect(); err != nil {
				t.Fatal(err)
			}
			if captured == nil {
				t.Fatal("session callback was not invoked")
			}
			if (tc.provided || tc.configured) && captured != &provided {
				t.Fatal("run replaced the supplied session")
			}
			if got := captured.ServiceID(); got != wantID {
				t.Fatalf("ServiceID after callback = %q, want %q", got, wantID)
			}
		})
	}
}

func TestAgent_Run_PrependsAgentOptions(t *testing.T) {
	var capturedOptions []agent.Option
	runner := &agenttest.Runner{
		Responses: []agenttest.Turn{{
			Callbacks: []func(context.Context, []*message.Message, ...agent.Option){
				func(ctx context.Context, messages []*message.Message, opts ...agent.Option) {
					capturedOptions = opts
				},
			},
			Responses: []agenttest.Response{
				{Response: &agent.ResponseUpdate{
					Role: message.RoleAssistant,
					Contents: []message.Content{
						&message.TextContent{Text: "response"},
					},
				}},
			},
		}},
	}

	agentOption := agent.Stream(true)
	a := agent.New(agent.ProviderConfig{
		Run: runner.Run,
	}, agent.Config{
		ID:         "test",
		Name:       "test",
		RunOptions: []agent.Option{agentOption},
	})

	ctx := t.Context()
	callOption := agent.Stream(false)
	_, err := a.RunText(ctx, "test", callOption).Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Agent options should be prepended, so call options come after
	if len(capturedOptions) < 2 {
		t.Fatalf("expected at least 2 options, got %d", len(capturedOptions))
	}
}

func TestAgent_New_DoesNotAutomaticallyInvokeTools(t *testing.T) {
	invoked := false
	weatherTool := functool.MustNew(functool.Config{Name: "GetWeather", Description: "Get weather"}, func(context.Context, struct{}) (string, error) {
		invoked = true
		return "sunny", nil
	})

	runFn := func(context.Context, []*message.Message, ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		return func(yield func(*agent.ResponseUpdate, error) bool) {
			yield(&agent.ResponseUpdate{
				Role: message.RoleAssistant,
				Contents: []message.Content{
					&message.FunctionCallContent{CallID: "call-1", Name: "GetWeather", Arguments: `{}`},
				},
			}, nil)
		}
	}

	a := agent.New(agent.ProviderConfig{Run: runFn}, agent.Config{})
	resp, err := a.RunText(t.Context(), "weather", agent.WithTool(weatherTool)).Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if invoked {
		t.Fatal("expected agent.New not to invoke tools automatically")
	}
	if len(resp.Messages) != 1 || len(resp.Messages[0].Contents) != 1 {
		t.Fatalf("expected one function-call response message, got %#v", resp.Messages)
	}
	if _, ok := resp.Messages[0].Contents[0].(*message.FunctionCallContent); !ok {
		t.Fatalf("expected function call content to pass through, got %T", resp.Messages[0].Contents[0])
	}
}

func TestAgent_Run_AddsConfigToolsToRunOptions(t *testing.T) {
	var capturedOptions []agent.Option
	runner := &agenttest.Runner{
		Responses: []agenttest.Turn{{
			Callbacks: []func(context.Context, []*message.Message, ...agent.Option){
				func(ctx context.Context, messages []*message.Message, opts ...agent.Option) {
					capturedOptions = opts
				},
			},
			Responses: []agenttest.Response{{
				Response: &agent.ResponseUpdate{
					Role: message.RoleAssistant,
					Contents: []message.Content{
						&message.TextContent{Text: "response"},
					},
				},
			}},
		}},
	}

	a := agent.New(agent.ProviderConfig{Run: runner.Run}, agent.Config{
		ID:    "test",
		Name:  "test",
		Tools: []tool.Tool{stubTool{name: "weather"}, stubTool{name: "time"}},
	})

	_, err := a.RunText(t.Context(), "test").Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var names []string
	for configuredTool := range agent.AllOptions(capturedOptions, agent.WithTool) {
		names = append(names, configuredTool.Name())
	}

	if !slices.Equal(names, []string{"weather", "time"}) {
		t.Fatalf("expected configured tools to be added to run options, got %v", names)
	}
}

func TestAgent_Run_StreamingResponses(t *testing.T) {
	responseBuilder := agenttest.NewResponseBuilder().
		AddText("chunk 1").
		AddText("chunk 2").
		AddText("chunk 3")

	a := agenttest.New(responseBuilder.Build())

	ctx := t.Context()
	updates := []*agent.ResponseUpdate{}
	for update, err := range a.RunText(ctx, "test", agent.Stream(true)) {
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		updates = append(updates, update)
	}

	if len(updates) != 3 {
		t.Fatalf("expected 3 updates, got %d", len(updates))
	}
	if got := updates[0].String(); got != "chunk 1" {
		t.Fatalf("first update text = %q, want chunk 1", got)
	}
	if got := updates[1].String(); got != "chunk 2" {
		t.Fatalf("second update text = %q, want chunk 2", got)
	}
	if got := updates[2].String(); got != "chunk 3" {
		t.Fatalf("third update text = %q, want chunk 3", got)
	}
}

func TestAgent_Run_AddsMetadataToContext(t *testing.T) {
	var capturedCtx context.Context
	responseBuilder := agenttest.NewResponseBuilder(
		func(ctx context.Context, messages []*message.Message, opts ...agent.Option) {
			capturedCtx = ctx
		},
	).AddText("response")

	a := agenttest.New(responseBuilder.Build())

	ctx := t.Context()
	_, err := a.RunText(ctx, "test").Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	actx, ok := agent.AgentFromContext(capturedCtx)
	if !ok {
		t.Fatal("expected metadata in context")
	}

	if a != actx {
		t.Errorf("expected agent %+v, got %+v", a, actx)
	}
}

func TestAgent_Run_InvokesSingleContextMiddleware(t *testing.T) {
	mw := &prependMiddleware{
		prependMessages: []*message.Message{{Role: message.RoleSystem, Contents: []message.Content{&message.TextContent{Text: "context message"}}}},
	}

	var capturedMessages []*message.Message
	runFn := func(_ context.Context, msgs []*message.Message, _ ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		capturedMessages = msgs
		return func(yield func(*agent.ResponseUpdate, error) bool) {
			yield(&agent.ResponseUpdate{Role: message.RoleAssistant, Contents: []message.Content{&message.TextContent{Text: "response"}}}, nil)
		}
	}

	a := newGenericTestAgent(runFn, []agent.Middleware{agent.Hooks{Agent: mw.Run}})

	ctx := t.Context()
	session := agenttest.CreateSession()
	_, err := a.RunText(ctx, "user input", agent.WithSession(session)).Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if mw.runCalls != 1 {
		t.Errorf("expected 1 middleware call, got %d", mw.runCalls)
	}

	foundContext := false
	for _, msg := range capturedMessages {
		for _, c := range msg.Contents {
			if tc, ok := c.(*message.TextContent); ok && tc.Text == "context message" {
				foundContext = true
			}
		}
	}
	if !foundContext {
		t.Error("expected context message to be included in messages sent to run function")
	}
}

func TestAgent_Run_MarksMiddlewareAddedMessagesWithSource(t *testing.T) {
	added := message.NewText("middleware")
	var middlewareMessages []*message.Message
	mw := agent.Hooks{Agent: func(next agent.RunFunc, ctx context.Context, messages []*message.Message, opts ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		messages = append(slices.Clone(messages), added)
		middlewareMessages = messages
		return next(ctx, messages, opts...)
	}}

	var capturedMessages []*message.Message
	runFn := func(_ context.Context, msgs []*message.Message, _ ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		capturedMessages = msgs
		return func(yield func(*agent.ResponseUpdate, error) bool) {
			yield(&agent.ResponseUpdate{Role: message.RoleAssistant, Contents: []message.Content{&message.TextContent{Text: "response"}}}, nil)
		}
	}
	a := newGenericTestAgent(runFn, []agent.Middleware{mw})

	_, err := a.RunText(t.Context(), "input", agent.WithSession(agenttest.CreateSession())).Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(capturedMessages) != 2 {
		t.Fatalf("expected 2 messages, got %d", len(capturedMessages))
	}
	if capturedMessages[1] == added {
		t.Fatal("expected middleware message to be cloned before source stamping")
	}
	if capturedMessages[1].Source != (message.Source{Type: agent.SourceTypeMiddleware}) {
		t.Fatalf("middleware message source = %#v, want middleware source", capturedMessages[1].Source)
	}
	if middlewareMessages[1] != added || middlewareMessages[1].Source != (message.Source{}) {
		t.Fatal("expected source stamping not to mutate messages passed by middleware")
	}
}

func TestAgent_Run_PreservesMiddlewareAddedMessagesWithSource(t *testing.T) {
	source := message.Source{Type: agent.SourceTypeContextProvider, ID: "ctx"}
	added := message.NewText("context")
	added.Source = source
	mw := agent.Hooks{Agent: func(next agent.RunFunc, ctx context.Context, messages []*message.Message, opts ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		messages = append(slices.Clone(messages), added)
		return next(ctx, messages, opts...)
	}}

	var capturedMessages []*message.Message
	runFn := func(_ context.Context, msgs []*message.Message, _ ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		capturedMessages = msgs
		return func(yield func(*agent.ResponseUpdate, error) bool) {
			yield(&agent.ResponseUpdate{Role: message.RoleAssistant, Contents: []message.Content{&message.TextContent{Text: "response"}}}, nil)
		}
	}
	a := newGenericTestAgent(runFn, []agent.Middleware{mw})

	_, err := a.RunText(t.Context(), "input", agent.WithSession(agenttest.CreateSession())).Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(capturedMessages) != 2 {
		t.Fatalf("expected 2 messages, got %d", len(capturedMessages))
	}
	if capturedMessages[1] != added {
		t.Fatal("expected middleware message with existing source to be preserved")
	}
	if capturedMessages[1].Source != source {
		t.Fatalf("middleware message source = %#v, want %#v", capturedMessages[1].Source, source)
	}
}

func TestAgent_Run_ContextMiddlewareReceivesSession(t *testing.T) {
	mw := &prependMiddleware{}
	runFn := func(_ context.Context, _ []*message.Message, _ ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		return func(yield func(*agent.ResponseUpdate, error) bool) {
			yield(&agent.ResponseUpdate{Role: message.RoleAssistant, Contents: []message.Content{&message.TextContent{Text: "response"}}}, nil)
		}
	}
	a := newGenericTestAgent(runFn, []agent.Middleware{agent.Hooks{Agent: mw.Run}})

	ctx := t.Context()
	session := agenttest.CreateSession()
	_, err := a.RunText(ctx, "test", agent.WithSession(session)).Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if mw.lastSession != session {
		t.Error("expected middleware to receive the session")
	}
}

func TestAgent_Run_ContextMiddlewareCanFailBeforeInvokingNext(t *testing.T) {
	middlewareErr := errors.New("middleware failed")
	runFn := func(_ context.Context, _ []*message.Message, _ ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		return func(yield func(*agent.ResponseUpdate, error) bool) {
			yield(&agent.ResponseUpdate{Role: message.RoleAssistant, Contents: []message.Content{&message.TextContent{Text: "response"}}}, nil)
		}
	}
	mw := &errorMiddleware{err: middlewareErr}
	a := newGenericTestAgent(runFn, []agent.Middleware{agent.Hooks{Agent: mw.Run}})

	ctx := t.Context()
	_, err := a.RunText(ctx, "test", agent.WithSession(agenttest.CreateSession())).Collect()
	if !errors.Is(err, middlewareErr) {
		t.Fatalf("expected %v, got %v", middlewareErr, err)
	}
}

func TestAgent_Run_MiddlewareObservesRunFailure(t *testing.T) {
	runErr := errors.New("run failed")
	tracker := &trackingMiddleware{}
	a := newGenericTestAgent(failRunFunc(runErr), []agent.Middleware{agent.Hooks{Agent: tracker.Run}})

	ctx := t.Context()
	_, err := a.RunText(ctx, "test", agent.WithSession(agenttest.CreateSession())).Collect()
	if err == nil {
		t.Fatal("expected error")
	}

	if tracker.runCalls != 1 {
		t.Errorf("expected 1 middleware call, got %d", tracker.runCalls)
	}
	if !errors.Is(tracker.lastErr, runErr) {
		t.Errorf("expected middleware to observe %v, got %v", runErr, tracker.lastErr)
	}
}

func TestAgent_Run_IncludesInstructionsRunOption(t *testing.T) {
	var capturedMessages []*message.Message
	var capturedInstructions []string
	runFn := func(_ context.Context, msgs []*message.Message, opts ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		capturedMessages = msgs
		capturedInstructions = slices.Collect(agent.AllOptions(opts, agent.WithInstructions))
		return func(yield func(*agent.ResponseUpdate, error) bool) {
			yield(&agent.ResponseUpdate{Role: message.RoleAssistant, Contents: []message.Content{&message.TextContent{Text: "response"}}}, nil)
		}
	}
	a := newGenericTestAgent(runFn, nil, agent.WithInstructions("  You are a helpful assistant.  "))

	ctx := t.Context()
	_, err := a.RunText(ctx, "hello", agent.WithSession(agenttest.CreateSession())).Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if got := messageStrings(capturedMessages); !slices.Equal(got, []string{"hello"}) {
		t.Fatalf("messages = %v, want [hello]", got)
	}
	if capturedMessages[0].Role != message.RoleUser {
		t.Fatalf("request message role = %q, want %q", capturedMessages[0].Role, message.RoleUser)
	}
	if !slices.Equal(capturedInstructions, []string{"You are a helpful assistant."}) {
		t.Fatalf("instructions = %q, want %q", capturedInstructions, []string{"You are a helpful assistant."})
	}
}

func TestAgent_Run_CombinesInstructionOptions(t *testing.T) {
	var capturedInstructions []string
	runFn := func(_ context.Context, _ []*message.Message, opts ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		capturedInstructions = slices.Collect(agent.AllOptions(opts, agent.WithInstructions))
		return func(yield func(*agent.ResponseUpdate, error) bool) {
			yield(&agent.ResponseUpdate{Role: message.RoleAssistant, Contents: []message.Content{&message.TextContent{Text: "response"}}}, nil)
		}
	}
	a := newGenericTestAgent(runFn, nil, agent.WithInstructions(" base instructions "))

	_, err := a.RunText(t.Context(), "hello", agent.WithSession(agenttest.CreateSession()), agent.WithInstructions(" run instructions ")).Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !slices.Equal(capturedInstructions, []string{"base instructions", "run instructions"}) {
		t.Fatalf("instructions = %q, want combined instruction options", capturedInstructions)
	}
}

func TestRun_Collect(t *testing.T) {
	providerCalls := 0
	responseBuilder := agenttest.NewResponseBuilder(func(context.Context, []*message.Message, ...agent.Option) {
		providerCalls++
	}).
		AddText("hello").
		AddText(" world")

	a := agenttest.New(responseBuilder.Build())

	ctx := t.Context()
	resp, err := a.RunText(ctx, "test").Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if providerCalls != 1 {
		t.Fatalf("provider calls = %d, want 1", providerCalls)
	}
	if resp == nil {
		t.Fatal("expected a collected response")
	}

	if len(resp.Messages) != 1 {
		t.Fatalf("expected 1 message after coalescing, got %d", len(resp.Messages))
	}

	if resp.Messages[0].Role != message.RoleAssistant {
		t.Errorf("expected role %s, got %s", message.RoleAssistant, resp.Messages[0].Role)
	}
	if got := resp.String(); got != "hello world" {
		t.Errorf("collected text = %q, want hello world", got)
	}
}

func TestRun_Collect_WithError(t *testing.T) {
	expectedErr := errors.New("collection error")
	responseBuilder := agenttest.NewResponseBuilder().
		AddText("before error").
		AddError(expectedErr).
		AddText("after error")

	a := agenttest.New(responseBuilder.Build())

	ctx := t.Context()
	_, err := a.RunText(ctx, "test").Collect()
	if err == nil {
		t.Fatal("expected error, got nil")
	}

	if err != expectedErr {
		t.Errorf("expected error %v, got %v", expectedErr, err)
	}
}

func TestRun_All(t *testing.T) {
	responseBuilder := agenttest.NewResponseBuilder().
		AddText("chunk 1").
		AddText("chunk 2").
		AddText("chunk 3")

	a := agenttest.New(responseBuilder.Build())

	ctx := t.Context()
	updates := []*agent.ResponseUpdate{}
	for update, err := range a.RunText(ctx, "test", agent.Stream(true)) {
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		updates = append(updates, update)
	}

	if len(updates) != 3 {
		t.Fatalf("expected 3 updates, got %d", len(updates))
	}
}

func TestRun_All_WithError(t *testing.T) {
	expectedErr := errors.New("streaming error")
	responseBuilder := agenttest.NewResponseBuilder().
		AddText("before error").
		AddError(expectedErr).
		AddText("after error")

	a := agenttest.New(responseBuilder.Build())

	ctx := t.Context()
	updateCount := 0
	var receivedErr error
	for _, err := range a.RunText(ctx, "test", agent.Stream(true)) {
		if err != nil {
			receivedErr = err
			break
		}
		updateCount++
	}

	if receivedErr == nil {
		t.Fatal("expected error, got nil")
	}

	if receivedErr != expectedErr {
		t.Errorf("expected error %v, got %v", expectedErr, receivedErr)
	}

	if updateCount != 1 {
		t.Errorf("expected 1 update before error, got %d", updateCount)
	}
}

func TestAgent_Run_ContextProvider_RunsWithServiceManagedSession(t *testing.T) {
	provideCalled := false
	var capturedMessages []*message.Message
	var storedResponseMessages []*message.Message

	historyProvider := agent.NewContextProvider(agent.ContextProviderConfig{
		SourceID: "history",
		Provide: func(_ context.Context, _ agent.InvokingContext) ([]*message.Message, []agent.Option, error) {
			provideCalled = true
			return []*message.Message{{Role: message.RoleSystem, Contents: []message.Content{&message.TextContent{Text: "Extra context"}}}}, nil, nil
		},
		Store: func(_ context.Context, invoked agent.InvokedContext) error {
			storedResponseMessages = invoked.ResponseMessages
			return nil
		},
	})

	runFn := func(_ context.Context, msgs []*message.Message, _ ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		capturedMessages = msgs
		return func(yield func(*agent.ResponseUpdate, error) bool) {
			yield(&agent.ResponseUpdate{ConversationID: new("server-managed"), Role: message.RoleAssistant, Contents: []message.Content{&message.TextContent{Text: "Response"}}}, nil)
		}
	}

	a := agent.New(agent.ProviderConfig{Run: runFn}, agent.Config{
		ID: "test-agent", Name: "test-agent",
		ContextProviders: []agent.ContextProvider{historyProvider},
	})

	session := agenttest.CreateSession()
	session.SetServiceID("server-managed")
	_, err := a.RunText(t.Context(), "Hello", agent.WithSession(session)).Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !provideCalled {
		t.Fatal("expected history provider to be used for service-managed sessions")
	}
	if len(capturedMessages) != 2 {
		t.Fatal("expected provider context to be appended to request")
	}
	if capturedMessages[0].Role != message.RoleUser {
		t.Errorf("request role = %q, want user", capturedMessages[0].Role)
	}
	if capturedMessages[1].Role != message.RoleSystem {
		t.Errorf("context role = %q, want system", capturedMessages[1].Role)
	}
	if capturedMessages[0].String() != "Hello" || capturedMessages[1].String() != "Extra context" {
		t.Fatalf("expected message order [Hello Extra context], got [%s %s]", capturedMessages[0].String(), capturedMessages[1].String())
	}
	if got := messageStrings(storedResponseMessages); !slices.Equal(got, []string{"Response"}) {
		t.Fatalf("stored response messages = %v, want [Response]", got)
	}
}

func TestAgent_Run_ContextProviders_SkipWithContinuationToken(t *testing.T) {
	provideCalled := false
	runCalled := false

	historyProvider := agent.NewContextProvider(agent.ContextProviderConfig{
		SourceID: "history",
		Provide: func(_ context.Context, _ agent.InvokingContext) ([]*message.Message, []agent.Option, error) {
			provideCalled = true
			return nil, nil, nil
		},
	})

	runFn := func(_ context.Context, msgs []*message.Message, _ ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		runCalled = true
		if len(msgs) != 0 {
			t.Fatalf("expected no messages with continuation token run, got %d", len(msgs))
		}
		return func(yield func(*agent.ResponseUpdate, error) bool) {
			yield(&agent.ResponseUpdate{Role: message.RoleAssistant, Contents: []message.Content{&message.TextContent{Text: "ok"}}}, nil)
		}
	}

	a := agent.New(agent.ProviderConfig{Run: pausableRun(runFn)}, agent.Config{
		ID: "test-agent", Name: "test-agent",
		ContextProviders: []agent.ContextProvider{historyProvider},
	})

	session := &agent.Session{}
	token := pauseRun(t, a, session, nil, &agent.ResponseUpdate{ContinuationToken: "ct-1"})
	provideCalled = false
	_, err := a.Run(t.Context(), nil, agent.WithSession(session), agent.WithContinuationToken(token)).Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !runCalled {
		t.Fatal("expected provider run function to be called")
	}
	if provideCalled {
		t.Fatal("expected context provider to be skipped with continuation token")
	}
}

func TestCallMiddleware_ObservesInterruptedAndResumedStreams(t *testing.T) {
	type turn struct{ Prompt, Answer string }
	session := &agent.Session{}
	var token string
	var provided, registered int
	recorder := agent.NewContextProvider(agent.ContextProviderConfig{
		SourceID: "recorder",
		Provide: func(context.Context, agent.InvokingContext) ([]*message.Message, []agent.Option, error) {
			provided++
			return nil, nil, nil
		},
		Middleware: func(_ context.Context, in agent.InvokingContext) ([]agent.CallMiddleware, error) {
			registered++
			s, _ := agent.GetOption(in.Options, agent.WithSession)
			cursor, _ := agent.GetOption(in.Options, agent.WithContinuationToken)
			if s != session || cursor != token {
				t.Fatal("recorder did not receive this invocation's session and checkpoint")
			}
			var saved turn
			if cursor == "" {
				saved.Prompt = in.Messages[0].String()
			} else if ok, err := s.Get("recorder:"+cursor, &saved); err != nil {
				return nil, err
			} else if !ok {
				return nil, errors.New("recorder checkpoint not found")
			}
			observe := func(next agent.RunFunc, ctx context.Context, msgs []*message.Message, opts ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
				return func(yield func(*agent.ResponseUpdate, error) bool) {
					for update, err := range next(ctx, msgs, opts...) {
						if update != nil {
							saved.Answer += update.String()
							if update.ContinuationToken != "" {
								s.Set("recorder:"+update.ContinuationToken, saved)
							}
						}
						if !yield(update, err) || err != nil {
							return
						}
					}
					s.Set("recorder:complete", saved)
				}
			}
			return []agent.CallMiddleware{{Provider: observe}}, nil
		},
	})
	runner := agenttest.Runner{Responses: agenttest.NewResponseBuilder().AddText("lo").Build()}
	a := agent.New(agent.ProviderConfig{Run: pausableRun(runner.Run)}, agent.Config{ContextProviders: []agent.ContextProvider{recorder}})
	token = pauseRun(t, a, session, []*message.Message{message.NewText("input")}, &agent.ResponseUpdate{
		Contents: message.NewText("Hel").Contents, ContinuationToken: "cursor",
	})
	data, err := json.Marshal(session)
	if err != nil {
		t.Fatal(err)
	}
	session = new(agent.Session)
	if err := json.Unmarshal(data, session); err != nil {
		t.Fatal(err)
	}
	resp, err := a.Run(t.Context(), nil, agent.WithSession(session), agent.WithContinuationToken(token), agent.Stream(true)).Collect()
	if err != nil || resp.String() != "lo" {
		t.Fatalf("resumed response = %q, err=%v", resp, err)
	}
	var got turn
	if ok, err := session.Get("recorder:complete", &got); !ok || err != nil || got != (turn{"input", "Hello"}) {
		t.Fatalf("reconstructed turn = %+v, ok=%t, err=%v", got, ok, err)
	}
	if provided != 1 || registered != 2 {
		t.Fatalf("prompt enrichments = %d, middleware registrations = %d; want 1, 2", provided, registered)
	}
}

func TestAgent_Run_ResumesFromLatestProviderToken(t *testing.T) {
	runCalls := 0
	runFn := func(_ context.Context, messages []*message.Message, options ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		runCalls++
		if runCalls == 1 {
			if got := messageStrings(messages); !slices.Equal(got, []string{"Tell me a story"}) {
				t.Fatalf("initial messages = %v, want [Tell me a story]", got)
			}
			return func(yield func(*agent.ResponseUpdate, error) bool) {
				yield(&agent.ResponseUpdate{Role: message.RoleAssistant, Contents: []message.Content{&message.TextContent{Text: "Once"}}, ContinuationToken: "inner-1"}, nil)
			}
		}

		if len(messages) != 0 {
			t.Fatalf("resume messages = %v, want none", messageStrings(messages))
		}
		token, _ := agent.GetOption(options, agent.WithContinuationToken)
		if runCalls == 3 && token == "inner-4" {
			return func(yield func(*agent.ResponseUpdate, error) bool) {
				yield(&agent.ResponseUpdate{Role: message.RoleAssistant, Contents: message.NewText(".").Contents}, nil)
			}
		}
		if runCalls != 2 || token != "inner-1" {
			t.Fatal("provider did not receive the cursor for the requested checkpoint")
		}
		return func(yield func(*agent.ResponseUpdate, error) bool) {
			if !yield(&agent.ResponseUpdate{Role: message.RoleAssistant, Contents: []message.Content{&message.TextContent{Text: " upon"}}, ContinuationToken: "inner-2"}, nil) {
				return
			}
			if !yield(&agent.ResponseUpdate{Role: message.RoleAssistant, Contents: []message.Content{&message.TextContent{Text: " a"}}, ContinuationToken: "inner-3"}, nil) {
				return
			}
			yield(&agent.ResponseUpdate{Role: message.RoleAssistant, Contents: []message.Content{&message.TextContent{Text: " time"}}, ContinuationToken: "inner-4"}, nil)
		}
	}
	a := agent.New(agent.ProviderConfig{Run: runFn}, agent.Config{ID: "test-agent", Name: "test-agent"})
	session := agenttest.CreateSession()

	var firstToken string
	for update, err := range a.RunText(t.Context(), "Tell me a story", agent.WithSession(session), agent.Stream(true)) {
		if err != nil {
			t.Fatalf("unexpected initial error: %v", err)
		}
		if got := update.String(); got != "Once" {
			t.Fatalf("first delta = %q, want Once", got)
		}
		firstToken = update.ContinuationToken
		break
	}
	if firstToken != "inner-1" {
		t.Fatalf("first token = %q, want inner-1", firstToken)
	}

	var lastToken string
	var deltas []string
	for update, err := range a.Run(t.Context(), nil, agent.WithSession(session), agent.WithContinuationToken(firstToken), agent.Stream(true)) {
		if err != nil {
			t.Fatalf("unexpected resume error: %v", err)
		}
		if update.ContinuationToken == "" {
			t.Fatal("expected a continuation on the resumed update")
		}
		deltas = append(deltas, update.String())
		if len(deltas) == 3 {
			lastToken = update.ContinuationToken
			break
		}
	}
	if want := []string{" upon", " a", " time"}; !slices.Equal(deltas, want) {
		t.Fatalf("first resume delivered %q, want %q", deltas, want)
	}
	if lastToken != "inner-4" {
		t.Fatalf("last token = %q, want inner-4", lastToken)
	}
	response, err := a.Run(t.Context(), nil, agent.WithSession(session), agent.WithContinuationToken(lastToken), agent.Stream(true)).Collect()
	if err != nil {
		t.Fatal(err)
	}
	if got := response.String(); got != "." {
		t.Fatalf("second resume delivered %q, want only the new delta %q", got, ".")
	}
	history, err := session.InMemoryHistory("")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := messageStrings(history), []string{"."}; !slices.Equal(got, want) {
		t.Fatalf("history after two resumptions = %q, want %q", got, want)
	}
}

func TestAgent_Run_ContinuationNotifiesProvidersWithResumedUpdatesOnly(t *testing.T) {
	var historyResponseMessages []*message.Message
	var contextResponseMessages []*message.Message
	var historyStoreCalls, contextStoreCalls int
	var historyStoreSawContinuationToken bool
	var contextStoreSawContinuationToken bool
	historyProvider := agent.NewHistoryProvider(agent.HistoryProviderConfig{
		SourceID: "history",
		Store: func(_ context.Context, invoked agent.InvokedContext) error {
			historyStoreCalls++
			historyResponseMessages = invoked.ResponseMessages
			_, historyStoreSawContinuationToken = agent.GetOption(invoked.Options, agent.WithContinuationToken)
			return nil
		},
	})
	contextProvider := agent.NewContextProvider(agent.ContextProviderConfig{
		SourceID: "ctx",
		Store: func(_ context.Context, invoked agent.InvokedContext) error {
			contextStoreCalls++
			contextResponseMessages = invoked.ResponseMessages
			_, contextStoreSawContinuationToken = agent.GetOption(invoked.Options, agent.WithContinuationToken)
			return nil
		},
	})
	runFn := func(_ context.Context, messages []*message.Message, options ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		if len(messages) != 0 {
			t.Fatalf("resume messages = %v, want none", messageStrings(messages))
		}
		if token, _ := agent.GetOption(options, agent.WithContinuationToken); token != "inner" {
			t.Fatalf("provider continuation token = %q, want inner", token)
		}
		return func(yield func(*agent.ResponseUpdate, error) bool) {
			if !yield(&agent.ResponseUpdate{Role: message.RoleAssistant, Contents: []message.Content{&message.TextContent{Text: " upon"}}}, nil) {
				return
			}
			if !yield(&agent.ResponseUpdate{Role: message.RoleAssistant, Contents: []message.Content{&message.TextContent{Text: " a"}}}, nil) {
				return
			}
			yield(&agent.ResponseUpdate{Role: message.RoleAssistant, Contents: []message.Content{&message.TextContent{Text: " time"}}}, nil)
		}
	}
	a := agent.New(agent.ProviderConfig{Run: pausableRun(runFn)}, agent.Config{
		ID:               "test-agent",
		Name:             "test-agent",
		HistoryProvider:  historyProvider,
		ContextProviders: []agent.ContextProvider{contextProvider},
	})
	session := &agent.Session{}
	token := pauseRun(t, a, session, nil, &agent.ResponseUpdate{
		Role: message.RoleAssistant, Contents: message.Contents{&message.TextContent{Text: "once"}}, ContinuationToken: "inner",
	})

	_, err := a.Run(t.Context(), nil, agent.WithSession(session), agent.WithContinuationToken(token), agent.Stream(true)).Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if historyStoreCalls != 1 || contextStoreCalls != 1 {
		t.Fatalf("history/context store calls = %d/%d, want 1/1", historyStoreCalls, contextStoreCalls)
	}
	if got := messageStrings(historyResponseMessages); !slices.Equal(got, []string{" upon a time"}) {
		t.Fatalf("history response messages = %q, want only the resumed text", got)
	}
	if got := messageStrings(contextResponseMessages); !slices.Equal(got, []string{" upon a time"}) {
		t.Fatalf("context response messages = %q, want only the resumed text", got)
	}
	if historyStoreSawContinuationToken {
		t.Fatal("history provider Store saw continuation token option")
	}
	if contextStoreSawContinuationToken {
		t.Fatal("context provider Store saw continuation token option")
	}
}

func TestAgent_Run_ContinuationDoesNotReplayInputMessages(t *testing.T) {
	var historyRequestMessages []*message.Message
	var contextRequestMessages []*message.Message
	historyProvider := agent.NewHistoryProvider(agent.HistoryProviderConfig{
		SourceID: "history",
		Store: func(_ context.Context, invoked agent.InvokedContext) error {
			historyRequestMessages = invoked.RequestMessages
			return nil
		},
	})
	contextProvider := agent.NewContextProvider(agent.ContextProviderConfig{
		SourceID: "ctx",
		Store: func(_ context.Context, invoked agent.InvokedContext) error {
			contextRequestMessages = invoked.RequestMessages
			return nil
		},
	})
	runFn := func(_ context.Context, messages []*message.Message, options ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		if len(messages) != 0 {
			t.Fatalf("resume messages = %v, want none", messageStrings(messages))
		}
		if token, _ := agent.GetOption(options, agent.WithContinuationToken); token != "inner" {
			t.Fatalf("provider continuation token = %q, want inner", token)
		}
		return func(yield func(*agent.ResponseUpdate, error) bool) {}
	}
	a := agent.New(agent.ProviderConfig{Run: pausableRun(runFn)}, agent.Config{
		ID:               "test-agent",
		Name:             "test-agent",
		HistoryProvider:  historyProvider,
		ContextProviders: []agent.ContextProvider{contextProvider},
	})
	session := &agent.Session{}
	token := pauseRun(t, a, session, []*message.Message{message.NewText("Tell me a story")}, &agent.ResponseUpdate{ContinuationToken: "inner"})

	_, err := a.Run(t.Context(), nil, agent.WithSession(session), agent.WithContinuationToken(token), agent.Stream(true)).Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(historyRequestMessages) != 0 {
		t.Fatalf("history received earlier input: %v", historyRequestMessages)
	}
	if len(contextRequestMessages) != 0 {
		t.Fatalf("context provider received earlier input: %v", contextRequestMessages)
	}
}

func TestAgent_FirstContinuationAfterToolRound(t *testing.T) {
	lookup := functool.MustNew(functool.Config{Name: "lookup"}, func(context.Context, struct{}) (string, error) { return "Monday", nil })
	for _, mode := range []string{"uninterrupted", "resumed"} {
		t.Run(mode, func(t *testing.T) {
			turns := agenttest.NewResponseBuilder().AddFunctionCall("call", "lookup", "{}").NewTurn().
				AddText("Mon").Add(&agent.ResponseUpdate{Contents: message.NewText("day").Contents, ContinuationToken: "cursor"})
			if mode == "resumed" {
				turns.NewTurn()
			}
			runner := agenttest.Runner{Responses: turns.AddText("!").Build()}
			a := agent.New(agent.ProviderConfig{Run: runner.Run, RunLoop: toolautocall.New(toolautocall.Config{})},
				agent.Config{Tools: []tool.Tool{lookup}})
			s := new(agent.Session)
			opts := []agent.Option{agent.WithSession(s), agent.Stream(true)}
			if mode == "uninterrupted" {
				opts = append(opts, agent.AllowBackgroundResponses(true))
			}
			var ref string
			for update, err := range a.RunText(t.Context(), "Which day?", opts...) {
				if err != nil {
					t.Fatal(err)
				}
				if mode == "resumed" && update.ContinuationToken != "" {
					ref = update.ContinuationToken
					break
				}
			}
			if mode == "resumed" {
				if ref == "" {
					t.Fatal("stream ended without a checkpoint after the tool round")
				}
				last, err := a.Run(t.Context(), nil, agent.WithSession(s), agent.Stream(true), agent.WithContinuationToken(ref)).Collect()
				if err != nil || last.String() != "!" {
					t.Fatalf("resumed output = %q, err = %v; want only !", last, err)
				}
			}
			history, err := s.InMemoryHistory("")
			if err != nil {
				t.Fatal(err)
			}
			if mode == "resumed" {
				if got := messageStrings(history); !slices.Equal(got, []string{"!"}) {
					t.Fatalf("resumed history = %q, want only the new segment", got)
				}
				return
			}
			executionPortHistoryTypes(t, history,
				[]message.Role{message.RoleUser, message.RoleAssistant, message.RoleTool, message.RoleAssistant},
				[]reflect.Type{nil, reflect.TypeFor[*message.FunctionCallContent](), reflect.TypeFor[*message.FunctionResultContent](), nil})
			if history[0].String() != "Which day?" || history[3].String() != "Monday!" {
				t.Fatalf("stored turn = %v", history)
			}
		})
	}
}

func TestAgent_Run_UsesConfigContextProvider(t *testing.T) {
	provideCalled := false
	runCalled := false
	contextProvider := agent.NewContextProvider(agent.ContextProviderConfig{
		SourceID: "ctx-provider",
		Provide: func(_ context.Context, _ agent.InvokingContext) ([]*message.Message, []agent.Option, error) {
			provideCalled = true
			return nil, nil, nil
		},
	})

	runFn := func(_ context.Context, msgs []*message.Message, _ ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		runCalled = true
		return func(yield func(*agent.ResponseUpdate, error) bool) {
			yield(&agent.ResponseUpdate{Role: message.RoleAssistant, Contents: []message.Content{&message.TextContent{Text: "ok"}}}, nil)
		}
	}

	a := agent.New(agent.ProviderConfig{Run: runFn}, agent.Config{
		ID: "test-agent", Name: "test-agent",
		ContextProviders: []agent.ContextProvider{contextProvider},
	})

	_, err := a.RunText(t.Context(), "input", agent.WithSession(agenttest.CreateSession())).Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !runCalled {
		t.Fatal("expected run function to be called")
	}
	if !provideCalled {
		t.Fatal("expected context provider to be used")
	}
}

func TestAgent_Run_PassesReadOnlyContextSlicesWithoutCloning(t *testing.T) {
	messages := []*message.Message{message.NewText("request")}
	options := []agent.Option{agent.WithSession(agenttest.CreateSession())}
	var invokingMessages []*message.Message
	contextProvider := contextProviderFunc{
		invoking: func(_ context.Context, invoking agent.InvokingContext) ([]*message.Message, []agent.Option, error) {
			invokingMessages = invoking.Messages
			if &invoking.Options[0] != &options[0] {
				t.Error("expected InvokingContext to share the run option slice")
			}
			return invoking.Messages, invoking.Options, nil
		},
		invoked: func(_ context.Context, invoked agent.InvokedContext) error {
			if &invoked.RequestMessages[0] != &invokingMessages[0] {
				t.Error("expected InvokedContext to share the invocation message slice")
			}
			return nil
		},
	}
	runFn := func(_ context.Context, _ []*message.Message, _ ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		return func(yield func(*agent.ResponseUpdate, error) bool) {
			yield(&agent.ResponseUpdate{Role: message.RoleAssistant, Contents: []message.Content{&message.TextContent{Text: "ok"}}}, nil)
		}
	}
	a := agent.New(agent.ProviderConfig{Run: runFn}, agent.Config{
		ID:               "test-agent",
		ContextProviders: []agent.ContextProvider{contextProvider},
	})

	if _, err := a.Run(t.Context(), messages, options...).Collect(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestAgent_Run_DefaultHistoryProvider_SkipsAutoCreatedSession(t *testing.T) {
	runner := &agenttest.Runner{
		Responses: []agenttest.Turn{
			{
				Callbacks: []func(context.Context, []*message.Message, ...agent.Option){
					func(_ context.Context, messages []*message.Message, _ ...agent.Option) {
						if got := messageStrings(messages); !slices.Equal(got, []string{"first"}) {
							t.Fatalf("first turn messages = %v, want [first]", got)
						}
					},
				},
				Responses: []agenttest.Response{{Response: &agent.ResponseUpdate{Role: message.RoleAssistant, Contents: []message.Content{&message.TextContent{Text: "one"}}}}},
			},
			{
				Callbacks: []func(context.Context, []*message.Message, ...agent.Option){
					func(_ context.Context, messages []*message.Message, _ ...agent.Option) {
						if got := messageStrings(messages); !slices.Equal(got, []string{"second"}) {
							t.Fatalf("second turn messages = %v, want [second]", got)
						}
					},
				},
				Responses: []agenttest.Response{{Response: &agent.ResponseUpdate{Role: message.RoleAssistant, Contents: []message.Content{&message.TextContent{Text: "two"}}}}},
			},
		},
	}
	a := agent.New(agent.ProviderConfig{Run: runner.Run}, agent.Config{ID: "test-agent", Name: "test-agent"})

	if _, err := a.RunText(t.Context(), "first").Collect(); err != nil {
		t.Fatalf("unexpected first turn error: %v", err)
	}
	if _, err := a.RunText(t.Context(), "second").Collect(); err != nil {
		t.Fatalf("unexpected second turn error: %v", err)
	}
}

func TestAgent_Run_DefaultHistoryProvider_SkipsServiceManagedSession(t *testing.T) {
	runner := &agenttest.Runner{
		Responses: []agenttest.Turn{
			{
				Callbacks: []func(context.Context, []*message.Message, ...agent.Option){
					func(_ context.Context, messages []*message.Message, _ ...agent.Option) {
						if got := messageStrings(messages); !slices.Equal(got, []string{"first"}) {
							t.Fatalf("first turn messages = %v, want [first]", got)
						}
					},
				},
				Responses: []agenttest.Response{{Response: &agent.ResponseUpdate{ConversationID: new("server-managed"), Role: message.RoleAssistant, Contents: []message.Content{&message.TextContent{Text: "one"}}}}},
			},
			{
				Callbacks: []func(context.Context, []*message.Message, ...agent.Option){
					func(_ context.Context, messages []*message.Message, _ ...agent.Option) {
						if got := messageStrings(messages); !slices.Equal(got, []string{"second"}) {
							t.Fatalf("second turn messages = %v, want [second]", got)
						}
					},
				},
				Responses: []agenttest.Response{{Response: &agent.ResponseUpdate{ConversationID: new("server-managed"), Role: message.RoleAssistant, Contents: []message.Content{&message.TextContent{Text: "two"}}}}},
			},
		},
	}
	a := agent.New(agent.ProviderConfig{Run: runner.Run}, agent.Config{ID: "test-agent", Name: "test-agent"})
	session := agenttest.CreateSession()
	session.SetServiceID("server-managed")

	if _, err := a.RunText(t.Context(), "first", agent.WithSession(session)).Collect(); err != nil {
		t.Fatalf("unexpected first turn error: %v", err)
	}
	if _, err := a.RunText(t.Context(), "second", agent.WithSession(session)).Collect(); err != nil {
		t.Fatalf("unexpected second turn error: %v", err)
	}
}

func TestAgent_Run_DefaultHistoryProvider_SkipsWhenSessionBecomesServiceManaged(t *testing.T) {
	turn := 0
	runFn := func(_ context.Context, msgs []*message.Message, options ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		turn++
		want := []string{"first"}
		if turn == 2 {
			want = []string{"second"}
		}
		if got := messageStrings(msgs); !slices.Equal(got, want) {
			t.Fatalf("turn %d messages = %v, want %v", turn, got, want)
		}
		return func(yield func(*agent.ResponseUpdate, error) bool) {
			yield(&agent.ResponseUpdate{ConversationID: new("server-managed"), Role: message.RoleAssistant, Contents: []message.Content{&message.TextContent{Text: "ok"}}}, nil)
		}
	}
	a := agent.New(agent.ProviderConfig{Run: runFn}, agent.Config{ID: "test-agent", Name: "test-agent"})
	session := agenttest.CreateSession()

	if _, err := a.RunText(t.Context(), "first", agent.WithSession(session)).Collect(); err != nil {
		t.Fatalf("unexpected first turn error: %v", err)
	}
	if _, err := a.RunText(t.Context(), "second", agent.WithSession(session)).Collect(); err != nil {
		t.Fatalf("unexpected second turn error: %v", err)
	}
}

func TestAgent_Run_DefaultHistoryProvider_UsesExplicitLocalSession(t *testing.T) {
	runner := &agenttest.Runner{
		Responses: []agenttest.Turn{
			{
				Callbacks: []func(context.Context, []*message.Message, ...agent.Option){
					func(_ context.Context, messages []*message.Message, _ ...agent.Option) {
						if got := messageStrings(messages); !slices.Equal(got, []string{"first"}) {
							t.Fatalf("first turn messages = %v, want [first]", got)
						}
					},
				},
				Responses: []agenttest.Response{{Response: &agent.ResponseUpdate{Role: message.RoleAssistant, Contents: []message.Content{&message.TextContent{Text: "one"}}}}},
			},
			{
				Callbacks: []func(context.Context, []*message.Message, ...agent.Option){
					func(_ context.Context, messages []*message.Message, _ ...agent.Option) {
						if got := messageStrings(messages); !slices.Equal(got, []string{"first", "one", "second"}) {
							t.Fatalf("second turn messages = %v, want [first one second]", got)
						}
					},
				},
				Responses: []agenttest.Response{{Response: &agent.ResponseUpdate{Role: message.RoleAssistant, Contents: []message.Content{&message.TextContent{Text: "two"}}}}},
			},
		},
	}
	a := agent.New(agent.ProviderConfig{Run: runner.Run}, agent.Config{ID: "test-agent", Name: "test-agent"})
	session := agenttest.CreateSession()

	if _, err := a.RunText(t.Context(), "first", agent.WithSession(session)).Collect(); err != nil {
		t.Fatalf("unexpected first turn error: %v", err)
	}
	if _, err := a.RunText(t.Context(), "second", agent.WithSession(session)).Collect(); err != nil {
		t.Fatalf("unexpected second turn error: %v", err)
	}
}

func TestAgent_Run_DefaultHistoryProvider_RunsWithContextProviders(t *testing.T) {
	contextProvider := agent.NewContextProvider(agent.ContextProviderConfig{
		SourceID: "ctx",
		Provide: func(_ context.Context, _ agent.InvokingContext) ([]*message.Message, []agent.Option, error) {
			return []*message.Message{message.NewText("context")}, nil, nil
		},
	})
	runner := &agenttest.Runner{
		Responses: []agenttest.Turn{
			{
				Callbacks: []func(context.Context, []*message.Message, ...agent.Option){
					func(_ context.Context, messages []*message.Message, _ ...agent.Option) {
						if got := messageStrings(messages); !slices.Equal(got, []string{"first", "context"}) {
							t.Fatalf("first turn messages = %v, want [first context]", got)
						}
					},
				},
				Responses: []agenttest.Response{{Response: &agent.ResponseUpdate{Role: message.RoleAssistant, Contents: []message.Content{&message.TextContent{Text: "one"}}}}},
			},
			{
				Callbacks: []func(context.Context, []*message.Message, ...agent.Option){
					func(_ context.Context, messages []*message.Message, _ ...agent.Option) {
						if got := messageStrings(messages); !slices.Equal(got, []string{"first", "context", "one", "second", "context"}) {
							t.Fatalf("second turn messages = %v, want [first context one second context]", got)
						}
					},
				},
				Responses: []agenttest.Response{{Response: &agent.ResponseUpdate{Role: message.RoleAssistant, Contents: []message.Content{&message.TextContent{Text: "two"}}}}},
			},
		},
	}
	a := agent.New(agent.ProviderConfig{Run: runner.Run}, agent.Config{
		ID:               "test-agent",
		Name:             "test-agent",
		ContextProviders: []agent.ContextProvider{contextProvider},
	})
	session := agenttest.CreateSession()

	if _, err := a.RunText(t.Context(), "first", agent.WithSession(session)).Collect(); err != nil {
		t.Fatalf("unexpected first turn error: %v", err)
	}
	if _, err := a.RunText(t.Context(), "second", agent.WithSession(session)).Collect(); err != nil {
		t.Fatalf("unexpected second turn error: %v", err)
	}
}

func TestAgent_Run_UsesConfigHistoryProvider(t *testing.T) {
	runner := &agenttest.Runner{
		Responses: []agenttest.Turn{
			{
				Callbacks: []func(context.Context, []*message.Message, ...agent.Option){
					func(_ context.Context, messages []*message.Message, _ ...agent.Option) {
						if got := messageStrings(messages); !slices.Equal(got, []string{"first"}) {
							t.Fatalf("first turn messages = %v, want [first]", got)
						}
					},
				},
				Responses: []agenttest.Response{{Response: &agent.ResponseUpdate{Role: message.RoleAssistant, Contents: []message.Content{&message.TextContent{Text: "one"}}}}},
			},
			{
				Callbacks: []func(context.Context, []*message.Message, ...agent.Option){
					func(_ context.Context, messages []*message.Message, _ ...agent.Option) {
						if got := messageStrings(messages); !slices.Equal(got, []string{"first", "one", "second"}) {
							t.Fatalf("second turn messages = %v, want [first one second]", got)
						}
						if messages[0].Source.ID != "in-memory" || messages[1].Source.ID != "in-memory" || messages[2].Source.ID != "" {
							t.Fatalf("unexpected source IDs: [%q %q %q]", messages[0].Source.ID, messages[1].Source.ID, messages[2].Source.ID)
						}
					},
				},
				Responses: []agenttest.Response{{Response: &agent.ResponseUpdate{Role: message.RoleAssistant, Contents: []message.Content{&message.TextContent{Text: "two"}}}}},
			},
		},
	}
	a := agent.New(agent.ProviderConfig{Run: runner.Run}, agent.Config{
		ID:              "test-agent",
		Name:            "test-agent",
		HistoryProvider: agent.NewInMemoryHistoryProvider(agent.InMemoryHistoryProviderConfig{}),
	})
	session := agenttest.CreateSession()

	if _, err := a.RunText(t.Context(), "first", agent.WithSession(session)).Collect(); err != nil {
		t.Fatalf("unexpected first turn error: %v", err)
	}
	if _, err := a.RunText(t.Context(), "second", agent.WithSession(session)).Collect(); err != nil {
		t.Fatalf("unexpected second turn error: %v", err)
	}
}

func TestAgent_Run_HistoryProvider_ConflictsWhenSessionHasServiceID(t *testing.T) {
	provideCalled := false
	storeCalled := false
	var capturedMessages []*message.Message
	historyProvider := agent.NewHistoryProvider(agent.HistoryProviderConfig{
		SourceID: "history",
		Provide: func(_ context.Context, invoking agent.InvokingContext) ([]*message.Message, error) {
			provideCalled = true
			return []*message.Message{message.NewText("history")}, nil
		},
		Store: func(context.Context, agent.InvokedContext) error {
			storeCalled = true
			return nil
		},
	})
	runFn := func(_ context.Context, msgs []*message.Message, _ ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		capturedMessages = msgs
		return func(yield func(*agent.ResponseUpdate, error) bool) {
			yield(&agent.ResponseUpdate{ConversationID: new("server-managed"), Role: message.RoleAssistant, Contents: []message.Content{&message.TextContent{Text: "ok"}}}, nil)
		}
	}
	a := agent.New(agent.ProviderConfig{Run: runFn}, agent.Config{ID: "test-agent", Name: "test-agent", HistoryProvider: historyProvider})
	session := agenttest.CreateSession()
	session.SetServiceID("server-managed")

	_, err := a.RunText(t.Context(), "input", agent.WithSession(session)).Collect()
	if err == nil || !strings.Contains(err.Error(), "HistoryProvider") {
		t.Fatalf("error = %v, want a history provider conflict", err)
	}
	if provideCalled || storeCalled {
		t.Fatal("expected configured history provider to be skipped even though the returned ID conflicts")
	}
	if got := messageStrings(capturedMessages); !slices.Equal(got, []string{"input"}) {
		t.Fatalf("messages = %v, want [input]", got)
	}
}

func TestAgent_Run_ConversationID(t *testing.T) {
	for _, tc := range []struct {
		name             string
		initialID        string
		responseID       string
		wantID           string
		wantMissingIDErr bool
	}{
		{name: "new service session", responseID: "conversation-1", wantID: "conversation-1"},
		{name: "existing service session advances", initialID: "conversation-1", responseID: "conversation-2", wantID: "conversation-2"},
		{name: "existing service session gets no ID", initialID: "conversation-1", wantID: "conversation-1", wantMissingIDErr: true},
		{name: "stateless provider has no session ID"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session := &agent.Session{}
			session.SetServiceID(tc.initialID)
			a := agent.New(agent.ProviderConfig{
				Run: func(context.Context, []*message.Message, ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
					return func(yield func(*agent.ResponseUpdate, error) bool) {
						update := &agent.ResponseUpdate{
							ResponseID: "response-1", Role: message.RoleAssistant,
							Contents: message.Contents{&message.TextContent{Text: "done"}},
						}
						if tc.responseID != "" {
							update.ConversationID = new(tc.responseID)
						}
						yield(update, nil)
					}
				},
			}, agent.Config{})
			response, err := a.RunText(t.Context(), "start", agent.WithSession(session)).Collect()
			if tc.wantMissingIDErr {
				if err == nil || !strings.Contains(err.Error(), "did not return a valid conversation ID") {
					t.Fatalf("error = %v, want missing conversation ID error", err)
				}
			} else if err != nil {
				t.Fatal(err)
			} else if response.String() != "done" {
				t.Fatalf("response = %q, want done", response.String())
			}
			if got := session.ServiceID(); got != tc.wantID {
				t.Errorf("session ID = %q, want %q", got, tc.wantID)
			}
		})
	}
}

func TestAgent_Run_ServiceIDOptionsMatchSession(t *testing.T) {
	for _, tc := range []struct {
		name      string
		sessionID string
		optionID  string
		wantID    string
		wantError bool
	}{
		{name: "session ID used by provider", sessionID: "conversation-1", wantID: "conversation-1"},
		{name: "matching IDs", sessionID: "conversation-1", optionID: "conversation-1", wantID: "conversation-1"},
		{name: "run ID stays in options until returned", optionID: "conversation-1", wantID: "conversation-1"},
		{name: "conflicting IDs fail before provider", sessionID: "conversation-1", optionID: "conversation-2", wantID: "conversation-1", wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session := &agent.Session{}
			session.SetServiceID(tc.sessionID)
			called := false
			a := agent.New(agent.ProviderConfig{Run: func(_ context.Context, _ []*message.Message, opts ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
				return func(yield func(*agent.ResponseUpdate, error) bool) {
					called = true
					if got := session.ServiceID(); got != tc.sessionID {
						t.Errorf("session changed before the provider returned: %q, want %q", got, tc.sessionID)
					}
					id, ok := agent.GetOption(opts, agent.WithServiceID)
					if !ok || id != tc.wantID {
						t.Errorf("provider service ID = %q (present=%t), want %q", id, ok, tc.wantID)
					}
					yield(&agent.ResponseUpdate{ConversationID: new(tc.wantID)}, nil)
				}
			}}, agent.Config{})
			opts := []agent.Option{agent.WithSession(session)}
			if tc.optionID != "" {
				opts = append(opts, agent.WithServiceID(tc.optionID))
			}
			response, err := a.RunText(t.Context(), "start", opts...).Collect()
			if tc.wantError {
				if err == nil || !strings.Contains(err.Error(), "differs") || called {
					t.Fatalf("error = %v, provider called = %t; want an early ID conflict", err, called)
				}
			} else if err != nil || !called || response == nil {
				t.Fatalf("error = %v, provider called = %t, response = %#v", err, called, response)
			}
			if session.ServiceID() != tc.wantID {
				t.Errorf("session ID = %q, want %q", session.ServiceID(), tc.wantID)
			}
		})
	}
}

func TestAgent_Run_RequestIDDoesNotCommitSession(t *testing.T) {
	providerErr := errors.New("provider failed")
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "stateless response", true: "provider failure"}[fail], func(t *testing.T) {
			session := &agent.Session{}
			called := false
			a := agent.New(agent.ProviderConfig{Run: func(_ context.Context, _ []*message.Message, opts ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
				return func(yield func(*agent.ResponseUpdate, error) bool) {
					called = true
					id, _ := agent.GetOption(opts, agent.WithServiceID)
					if id != "request-id" || session.ServiceID() != "" {
						t.Fatalf("request ID = %q, session ID = %q; request state leaked into session", id, session.ServiceID())
					}
					if fail {
						yield(nil, providerErr)
						return
					}
					yield(&agent.ResponseUpdate{Role: message.RoleAssistant, Contents: message.Contents{&message.TextContent{Text: "done"}}}, nil)
				}
			}}, agent.Config{})
			stream := a.RunText(t.Context(), "hello", agent.WithSession(session), agent.WithServiceID("request-id"))
			if session.ServiceID() != "" || called {
				t.Fatal("preparing a run changed the session or invoked the provider")
			}
			_, err := stream.Collect()
			if fail && !errors.Is(err, providerErr) || !fail && err != nil {
				t.Fatalf("run error = %v", err)
			}
			if session.ServiceID() != "" {
				t.Errorf("request ID committed without a returned conversation ID: %q", session.ServiceID())
			}
		})
	}
}

func TestAgent_Run_PreservesSparseConversationID(t *testing.T) {
	session := &agent.Session{}
	session.SetServiceID("conversation-old")
	a := agent.New(agent.ProviderConfig{Run: func(context.Context, []*message.Message, ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		return func(yield func(*agent.ResponseUpdate, error) bool) {
			if !yield(&agent.ResponseUpdate{ResponseID: "response-1", ConversationID: new("conversation-new")}, nil) {
				return
			}
			if !yield(&agent.ResponseUpdate{Role: message.RoleAssistant, Contents: message.Contents{&message.TextContent{Text: "done"}}}, nil) {
				return
			}
			yield(&agent.ResponseUpdate{Contents: message.Contents{&message.UsageContent{Details: message.UsageDetails{TotalTokenCount: 2}}}}, nil)
		}
	}}, agent.Config{})
	response, err := a.RunText(t.Context(), "hello", agent.WithSession(session), agent.Stream(true)).Collect()
	if err != nil {
		t.Fatal(err)
	}
	if response.ConversationID == nil || *response.ConversationID != "conversation-new" || session.ServiceID() != "conversation-new" {
		t.Fatalf("response/session IDs = %v/%q, want conversation-new", response.ConversationID, session.ServiceID())
	}
}

func TestAgent_Run_ResponseConversationIDConflictsWithConfiguredHistory(t *testing.T) {
	var provided, stored bool
	history := agent.NewHistoryProvider(agent.HistoryProviderConfig{
		SourceID: "history",
		Provide: func(context.Context, agent.InvokingContext) ([]*message.Message, error) {
			provided = true
			return nil, nil
		},
		Store: func(context.Context, agent.InvokedContext) error {
			stored = true
			return nil
		},
	})
	a := agent.New(agent.ProviderConfig{
		Run: func(context.Context, []*message.Message, ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
			return func(yield func(*agent.ResponseUpdate, error) bool) {
				yield(&agent.ResponseUpdate{ResponseID: "response-1", ConversationID: new("conversation-1")}, nil)
			}
		},
	}, agent.Config{
		HistoryProvider:                history,
		ThrowOnHistoryProviderConflict: new(true),
		ClearOnHistoryProviderConflict: new(true),
	})
	session := &agent.Session{}
	_, err := a.RunText(t.Context(), "start", agent.WithSession(session)).Collect()
	if err == nil || err.Error() != "only Session.ServiceID or HistoryProvider may be used, but not both; the service returned an ID indicating service-managed history while the agent has a HistoryProvider configured" {
		t.Fatalf("error = %v, want history provider conflict", err)
	}
	if !provided || stored {
		t.Errorf("history provider was invoked/stored = %t/%t, want true/false", provided, stored)
	}
	if got := session.ServiceID(); got != "" {
		t.Errorf("session ID = %q, want empty after conflict", got)
	}
}

func TestAgent_Run_StreamingPreservesReportedConversationID(t *testing.T) {
	var calls int
	fn := functool.MustNew(functool.Config{Name: "lookup"}, func(context.Context, struct{}) (string, error) {
		return "found", nil
	})
	a := agent.New(agent.ProviderConfig{
		RunLoop: toolautocall.New(toolautocall.Config{}),
		Run: func(_ context.Context, messages []*message.Message, opts ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
			return func(yield func(*agent.ResponseUpdate, error) bool) {
				calls++
				if calls == 1 {
					yield(&agent.ResponseUpdate{
						ConversationID: new("conversation-1"), Role: message.RoleAssistant,
						Contents: message.Contents{&message.FunctionCallContent{CallID: "call-1", Name: "lookup", Arguments: `{}`}},
					}, nil)
					return
				}
				if len(messages) != 1 || messages[0].Role != message.RoleTool {
					t.Fatalf("second provider call messages = %+v, want only a tool result", messages)
				}
				id, _ := agent.GetOption(opts, agent.WithServiceID)
				if id != "conversation-1" {
					t.Errorf("second provider call service ID = %q, want conversation-1", id)
				}
				yield(&agent.ResponseUpdate{Role: message.RoleAssistant, Contents: message.Contents{&message.TextContent{Text: "done"}}}, nil)
			}
		},
	}, agent.Config{Tools: []tool.Tool{fn}})
	session := &agent.Session{}
	response, err := a.RunText(t.Context(), "start", agent.WithSession(session), agent.Stream(true)).Collect()
	if err != nil {
		t.Fatal(err)
	}
	if calls != 2 || response.String() != "done" || response.ConversationID == nil || *response.ConversationID != "conversation-1" || session.ServiceID() != "conversation-1" {
		t.Fatalf("provider calls = %d, response = %q, conversation = %v, session ID = %q; want the latest reported conversation ID", calls, response.String(), response.ConversationID, session.ServiceID())
	}
}

func TestAgent_Run_BufferingPreservesMessageProperties(t *testing.T) {
	for _, tc := range []struct {
		name      string
		autocall  bool
		injection bool
		history   bool
	}{
		{name: "no buffering"},
		{name: "automatic tools", autocall: true},
		{name: "message injection", injection: true},
		{name: "per-call history", history: true},
		{name: "combined", autocall: true, injection: true, history: true},
	} {
		for _, stream := range []bool{false, true} {
			for _, lastHasProperties := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/stream=%t/last-properties=%t", tc.name, stream, lastHasProperties), func(t *testing.T) {
					properties := []map[string]any{{"first-only": "first-value", "shared": "first"}, nil}
					if lastHasProperties {
						properties[1] = map[string]any{"second-only": "second-value", "shared": "second"}
					}
					wantResponseProperties := map[string]any{"response-only": "response-value", "shared": "response"}
					var calls int
					provider := agent.ProviderConfig{Run: func(_ context.Context, _ []*message.Message, opts ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
						return func(yield func(*agent.ResponseUpdate, error) bool) {
							calls++
							if calls == 2 {
								if cursor, _ := agent.GetOption(opts, agent.WithContinuationToken); cursor != "inner-token" {
									t.Error("buffering lost the provider cursor")
								}
								yield(&agent.ResponseUpdate{ConversationID: new("conversation-1")}, nil)
								return
							}
							for i, props := range properties {
								update := &agent.ResponseUpdate{
									ResponseID: "response-1", ConversationID: new("conversation-1"),
									MessageID: fmt.Sprintf("message-%d", i+1), Role: message.RoleAssistant,
									AdditionalProperties: maps.Clone(props),
									Contents: message.Contents{
										&message.TextContent{Text: fmt.Sprintf("text-%d", i+1)},
										&message.UsageContent{Details: message.UsageDetails{TotalTokenCount: int64(i + 1)}},
									},
								}
								if i == len(properties)-1 {
									update.FinishReason = "stop"
								}
								if !yield(update, nil) {
									return
								}
							}
							yield(&agent.ResponseUpdate{
								AdditionalProperties: maps.Clone(wantResponseProperties),
								ConversationID:       new("conversation-1"),
								ContinuationToken:    "inner-token",
							}, nil)
						}
					}}
					if tc.autocall {
						provider.RunLoop = toolautocall.New(toolautocall.Config{})
					}
					a := agent.New(provider, agent.Config{
						RequirePerServiceCallHistoryPersistence: tc.history,
						EnableMessageInjection:                  tc.injection,
					})
					session := &agent.Session{}
					response, err := a.RunText(t.Context(), "start", agent.WithSession(session), agent.Stream(stream), agent.AllowBackgroundResponses(true)).Collect()
					if err != nil {
						t.Fatal(err)
					}
					if calls != 1 || len(response.Messages) != len(properties) {
						t.Fatalf("provider calls=%d messages=%d, want 1 and 2", calls, len(response.Messages))
					}
					for i, msg := range response.Messages {
						if !maps.Equal(msg.AdditionalProperties, properties[i]) {
							t.Errorf("message %d properties=%v, want %v", i+1, msg.AdditionalProperties, properties[i])
						}
						if msg.ID != fmt.Sprintf("message-%d", i+1) || msg.String() != fmt.Sprintf("text-%d", i+1) || msg.Usage().TotalTokenCount != int64(i+1) {
							t.Errorf("message %d lost its ID, text, or usage: %+v", i+1, msg)
						}
					}
					if !maps.Equal(response.AdditionalProperties, wantResponseProperties) {
						t.Errorf("response properties=%v, want %v", response.AdditionalProperties, wantResponseProperties)
					}
					if response.ID != "response-1" || response.ConversationID == nil || *response.ConversationID != "conversation-1" || response.FinishReason != "stop" {
						t.Errorf("buffering lost response metadata: %+v", response)
					}
					if _, err := a.Run(t.Context(), nil, agent.WithSession(session), agent.Stream(stream), agent.WithContinuationToken(response.ContinuationToken)).Collect(); err != nil || calls != 2 {
						t.Fatalf("resume of buffered response: calls=%d, error=%v", calls, err)
					}
				})
			}
		}
	}
}

func TestAgent_Run_NonStreamingUsesFinalToolResponseConversationID(t *testing.T) {
	for _, tc := range []struct {
		name             string
		initialID        string
		finalID          string
		wantMissingIDErr bool
	}{
		{name: "final response is stateless"},
		{name: "final response is stored", finalID: "conversation-final"},
		{name: "existing session requires a final ID", initialID: "conversation-initial", wantMissingIDErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			fn := functool.MustNew(functool.Config{Name: "lookup"}, func(context.Context, struct{}) (string, error) {
				return "found", nil
			})
			a := agent.New(agent.ProviderConfig{
				RunLoop: toolautocall.New(toolautocall.Config{}),
				Run: func(_ context.Context, messages []*message.Message, opts ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
					return func(yield func(*agent.ResponseUpdate, error) bool) {
						calls++
						if calls == 1 {
							yield(&agent.ResponseUpdate{
								ResponseID: "response-1", ConversationID: new("conversation-intermediate"), Role: message.RoleAssistant,
								Contents: message.Contents{&message.FunctionCallContent{CallID: "call-1", Name: "lookup", Arguments: `{}`}},
							}, nil)
							return
						}
						if len(messages) != 1 || messages[0].Role != message.RoleTool {
							t.Fatalf("second provider call messages = %+v, want only a tool result", messages)
						}
						if id, _ := agent.GetOption(opts, agent.WithServiceID); id != "conversation-intermediate" {
							t.Errorf("second provider call ID = %q, want conversation-intermediate", id)
						}
						update := &agent.ResponseUpdate{
							ResponseID: "response-2", Role: message.RoleAssistant,
							Contents: message.Contents{&message.TextContent{Text: "done"}},
						}
						if tc.finalID != "" {
							update.ConversationID = new(tc.finalID)
						}
						yield(update, nil)
					}
				},
			}, agent.Config{Tools: []tool.Tool{fn}})
			session := &agent.Session{}
			session.SetServiceID(tc.initialID)
			response, err := a.RunText(t.Context(), "start", agent.WithSession(session)).Collect()
			if calls != 2 {
				t.Fatalf("provider calls = %d, want 2", calls)
			}
			if tc.wantMissingIDErr {
				if err == nil || !strings.Contains(err.Error(), "did not return a valid conversation ID") {
					t.Fatalf("error = %v, want missing conversation ID error", err)
				}
				if session.ServiceID() != tc.initialID {
					t.Errorf("failed run changed session ID to %q, want %q", session.ServiceID(), tc.initialID)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.finalID == "" {
				if response.ConversationID != nil {
					t.Errorf("final stateless response retained conversation ID %q", *response.ConversationID)
				}
			} else if response.ConversationID == nil || *response.ConversationID != tc.finalID {
				t.Errorf("conversation ID = %v, want %q", response.ConversationID, tc.finalID)
			}
			if response.ID != "response-2" || response.String() != "done" || len(response.Messages) != 3 {
				t.Errorf("response ID=%q text=%q messages=%d; want response-2, done, and all 3 messages", response.ID, response.String(), len(response.Messages))
			}
			if session.ServiceID() != tc.finalID {
				t.Errorf("session ID = %q, want %q", session.ServiceID(), tc.finalID)
			}
		})
	}
}

func TestAgent_Run_HistoryProvider_ThrowsWhenServiceIDReturnedByDefault(t *testing.T) {
	provideCalled := false
	storeCalled := false
	historyProvider := agent.NewHistoryProvider(agent.HistoryProviderConfig{
		SourceID: "history",
		Provide: func(_ context.Context, invoking agent.InvokingContext) ([]*message.Message, error) {
			provideCalled = true
			return nil, nil
		},
		Store: func(context.Context, agent.InvokedContext) error {
			storeCalled = true
			return nil
		},
	})
	runFn := func(_ context.Context, _ []*message.Message, _ ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		return func(yield func(*agent.ResponseUpdate, error) bool) {
			yield(&agent.ResponseUpdate{ConversationID: new("server-managed"), Role: message.RoleAssistant, Contents: []message.Content{&message.TextContent{Text: "ok"}}}, nil)
		}
	}
	a := agent.New(agent.ProviderConfig{Run: runFn}, agent.Config{ID: "test-agent", Name: "test-agent", HistoryProvider: historyProvider})

	_, err := a.RunText(t.Context(), "input", agent.WithSession(agenttest.CreateSession())).Collect()
	if err == nil {
		t.Fatal("expected history provider conflict error")
	}
	if err.Error() != "only Session.ServiceID or HistoryProvider may be used, but not both; the service returned an ID indicating service-managed history while the agent has a HistoryProvider configured" {
		t.Fatalf("error = %q", err.Error())
	}
	if !provideCalled {
		t.Fatal("expected history provider to run before the service returned an ID")
	}
	if storeCalled {
		t.Fatal("expected history provider store to be skipped on conflict")
	}
}

func TestAgent_Run_HistoryProvider_ClearsWhenThrowDisabledAndClearEnabled(t *testing.T) {
	provideCalls := 0
	storeCalled := false
	historyProvider := agent.NewHistoryProvider(agent.HistoryProviderConfig{
		SourceID: "history",
		Provide: func(_ context.Context, invoking agent.InvokingContext) ([]*message.Message, error) {
			provideCalls++
			return nil, nil
		},
		Store: func(context.Context, agent.InvokedContext) error {
			storeCalled = true
			return nil
		},
	})
	runCalls := 0
	runFn := func(_ context.Context, _ []*message.Message, _ ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		runCalls++
		return func(yield func(*agent.ResponseUpdate, error) bool) {
			update := &agent.ResponseUpdate{Role: message.RoleAssistant, Contents: []message.Content{&message.TextContent{Text: "ok"}}}
			if runCalls == 1 {
				update.ConversationID = new("server-managed")
			}
			yield(update, nil)
		}
	}
	a := agent.New(agent.ProviderConfig{Run: runFn}, agent.Config{
		ID:                             "test-agent",
		Name:                           "test-agent",
		HistoryProvider:                historyProvider,
		ThrowOnHistoryProviderConflict: new(false),
	})

	if _, err := a.RunText(t.Context(), "input", agent.WithSession(agenttest.CreateSession())).Collect(); err != nil {
		t.Fatalf("unexpected first run error: %v", err)
	}
	if storeCalled {
		t.Fatal("expected cleared history provider not to store conflict run")
	}
	if provideCalls != 1 {
		t.Fatalf("provide calls = %d, want 1", provideCalls)
	}
	if _, err := a.RunText(t.Context(), "next", agent.WithSession(agenttest.CreateSession())).Collect(); err != nil {
		t.Fatalf("unexpected second run error: %v", err)
	}
	if provideCalls != 1 {
		t.Fatalf("expected cleared history provider not to run again, got %d calls", provideCalls)
	}
}

func TestAgent_Run_HistoryProvider_KeepsReferenceButSkipsStoreWhenThrowAndClearDisabled(t *testing.T) {
	provideCalls := 0
	storeCalls := 0
	historyProvider := agent.NewHistoryProvider(agent.HistoryProviderConfig{
		SourceID: "history",
		Provide: func(_ context.Context, invoking agent.InvokingContext) ([]*message.Message, error) {
			provideCalls++
			return nil, nil
		},
		Store: func(context.Context, agent.InvokedContext) error {
			storeCalls++
			return nil
		},
	})
	runCalls := 0
	runFn := func(_ context.Context, _ []*message.Message, _ ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		runCalls++
		return func(yield func(*agent.ResponseUpdate, error) bool) {
			update := &agent.ResponseUpdate{Role: message.RoleAssistant, Contents: []message.Content{&message.TextContent{Text: "ok"}}}
			if runCalls == 1 {
				update.ConversationID = new("server-managed")
			}
			yield(update, nil)
		}
	}
	a := agent.New(agent.ProviderConfig{Run: runFn}, agent.Config{
		ID:                             "test-agent",
		Name:                           "test-agent",
		HistoryProvider:                historyProvider,
		ThrowOnHistoryProviderConflict: new(false),
		WarnOnHistoryProviderConflict:  new(false),
		ClearOnHistoryProviderConflict: new(false),
	})

	if _, err := a.RunText(t.Context(), "input", agent.WithSession(agenttest.CreateSession())).Collect(); err != nil {
		t.Fatalf("unexpected first run error: %v", err)
	}
	if provideCalls != 1 || storeCalls != 0 {
		t.Fatalf("after first run provide/store = %d/%d, want 1/0", provideCalls, storeCalls)
	}
	if _, err := a.RunText(t.Context(), "next", agent.WithSession(agenttest.CreateSession())).Collect(); err != nil {
		t.Fatalf("unexpected second run error: %v", err)
	}
	if provideCalls != 2 || storeCalls != 1 {
		t.Fatalf("after second run provide/store = %d/%d, want 2/1", provideCalls, storeCalls)
	}
}

func TestAgent_Run_HistoryProvider_SkipsWithContinuationToken(t *testing.T) {
	provideCalled := false
	runCalled := false
	historyProvider := agent.NewHistoryProvider(agent.HistoryProviderConfig{
		SourceID: "history",
		Provide: func(_ context.Context, invoking agent.InvokingContext) ([]*message.Message, error) {
			provideCalled = true
			return nil, nil
		},
	})
	runFn := func(_ context.Context, msgs []*message.Message, _ ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		runCalled = true
		if len(msgs) != 0 {
			t.Fatalf("expected no messages with continuation token run, got %d", len(msgs))
		}
		return func(yield func(*agent.ResponseUpdate, error) bool) {
			yield(&agent.ResponseUpdate{Role: message.RoleAssistant, Contents: []message.Content{&message.TextContent{Text: "ok"}}}, nil)
		}
	}
	a := agent.New(agent.ProviderConfig{Run: pausableRun(runFn)}, agent.Config{ID: "test-agent", Name: "test-agent", HistoryProvider: historyProvider})

	session := &agent.Session{}
	token := pauseRun(t, a, session, nil, &agent.ResponseUpdate{ContinuationToken: "ct-1"})
	provideCalled = false
	_, err := a.Run(t.Context(), nil, agent.WithSession(session), agent.WithContinuationToken(token)).Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !runCalled {
		t.Fatal("expected provider run function to be called")
	}
	if provideCalled {
		t.Fatal("expected history provider to be skipped with continuation token")
	}
}

func TestAgent_Run_UsesHistoryBeforeContextProviders(t *testing.T) {
	sequence := make([]string, 0, 5)
	var storedRequestMessages []*message.Message
	historyProvider := agent.NewHistoryProvider(agent.HistoryProviderConfig{
		SourceID: "history",
		Provide: func(_ context.Context, invoking agent.InvokingContext) ([]*message.Message, error) {
			sequence = append(sequence, "history-before")
			return []*message.Message{message.NewText("history")}, nil
		},
		Store: func(_ context.Context, invoked agent.InvokedContext) error {
			sequence = append(sequence, "history-after")
			storedRequestMessages = invoked.RequestMessages
			return nil
		},
	})
	contextProvider := agent.NewContextProvider(agent.ContextProviderConfig{
		SourceID: "ctx",
		Provide: func(_ context.Context, _ agent.InvokingContext) ([]*message.Message, []agent.Option, error) {
			sequence = append(sequence, "context-before")
			return []*message.Message{message.NewText("context")}, nil, nil
		},
		Store: func(context.Context, agent.InvokedContext) error {
			sequence = append(sequence, "context-after")
			return nil
		},
	})
	runFn := func(_ context.Context, msgs []*message.Message, _ ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		sequence = append(sequence, "run")
		if got := messageStrings(msgs); !slices.Equal(got, []string{"history", "input", "context"}) {
			t.Fatalf("messages = %v, want [history input context]", got)
		}
		if msgs[0].Source.ID != "history" || msgs[1].Source.ID != "" || msgs[2].Source.ID != "ctx" {
			t.Fatalf("unexpected source IDs: [%q %q %q]", msgs[0].Source.ID, msgs[1].Source.ID, msgs[2].Source.ID)
		}
		return func(yield func(*agent.ResponseUpdate, error) bool) {
			yield(&agent.ResponseUpdate{Role: message.RoleAssistant, Contents: []message.Content{&message.TextContent{Text: "ok"}}}, nil)
		}
	}
	a := agent.New(agent.ProviderConfig{Run: runFn}, agent.Config{
		ID:               "test-agent",
		Name:             "test-agent",
		HistoryProvider:  historyProvider,
		ContextProviders: []agent.ContextProvider{contextProvider},
	})

	_, err := a.RunText(t.Context(), "input", agent.WithSession(agenttest.CreateSession())).Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	expected := []string{"history-before", "context-before", "run", "history-after", "context-after"}
	if !slices.Equal(sequence, expected) {
		t.Fatalf("sequence = %v, want %v", sequence, expected)
	}
	if got := messageStrings(storedRequestMessages); !slices.Equal(got, []string{"input", "context"}) {
		t.Fatalf("stored request messages = %v, want [input context]", got)
	}
}

func TestAgent_Run_HistoryProvider_DoesNotStoreInstructions(t *testing.T) {
	var storedRequestMessages []*message.Message
	var capturedInstructions []string
	historyProvider := agent.NewHistoryProvider(agent.HistoryProviderConfig{
		SourceID: "history",
		Store: func(_ context.Context, invoked agent.InvokedContext) error {
			storedRequestMessages = invoked.RequestMessages
			return nil
		},
	})
	runFn := func(_ context.Context, msgs []*message.Message, opts ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		capturedInstructions = slices.Collect(agent.AllOptions(opts, agent.WithInstructions))
		if got := messageStrings(msgs); !slices.Equal(got, []string{"input"}) {
			t.Fatalf("messages = %v, want [input]", got)
		}
		return func(yield func(*agent.ResponseUpdate, error) bool) {
			yield(&agent.ResponseUpdate{Role: message.RoleAssistant, Contents: []message.Content{&message.TextContent{Text: "ok"}}}, nil)
		}
	}
	a := agent.New(agent.ProviderConfig{Run: runFn}, agent.Config{
		ID:              "test-agent",
		Name:            "test-agent",
		HistoryProvider: historyProvider,
		RunOptions:      []agent.Option{agent.WithInstructions(" instructions ")},
	})

	_, err := a.RunText(t.Context(), "input", agent.WithSession(agenttest.CreateSession())).Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !slices.Equal(capturedInstructions, []string{"instructions"}) {
		t.Fatalf("instructions = %q, want instructions", capturedInstructions)
	}
	if got := messageStrings(storedRequestMessages); !slices.Equal(got, []string{"input"}) {
		t.Fatalf("stored request messages = %v, want [input]", got)
	}
}

func TestAgent_Run_HistoryProvider_SkipsStoreOnRunError(t *testing.T) {
	expected := errors.New("run failed")
	storeCalled := false
	historyProvider := agent.NewHistoryProvider(agent.HistoryProviderConfig{
		SourceID: "history",
		Provide: func(_ context.Context, invoking agent.InvokingContext) ([]*message.Message, error) {
			return nil, nil
		},
		Store: func(context.Context, agent.InvokedContext) error {
			storeCalled = true
			return nil
		},
	})
	runFn := func(_ context.Context, _ []*message.Message, _ ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		return func(yield func(*agent.ResponseUpdate, error) bool) {
			yield(nil, expected)
		}
	}
	a := agent.New(agent.ProviderConfig{Run: runFn}, agent.Config{
		ID:              "test-agent",
		Name:            "test-agent",
		HistoryProvider: historyProvider,
	})

	_, err := a.RunText(t.Context(), "input", agent.WithSession(agenttest.CreateSession())).Collect()
	if !errors.Is(err, expected) {
		t.Fatalf("error = %v, want %v", err, expected)
	}
	if storeCalled {
		t.Fatal("expected history provider store to be skipped after run error")
	}
}

func TestAgent_Run_ContextProvider_PropagatesInvokingError(t *testing.T) {
	expected := errors.New("invoking failed")
	runCalled := false

	historyProvider := agent.NewContextProvider(agent.ContextProviderConfig{
		SourceID: "history",
		Provide: func(context.Context, agent.InvokingContext) ([]*message.Message, []agent.Option, error) {
			return nil, nil, expected
		},
	})

	runFn := func(_ context.Context, msgs []*message.Message, _ ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		runCalled = true
		return func(yield func(*agent.ResponseUpdate, error) bool) {}
	}

	a := agent.New(agent.ProviderConfig{Run: runFn}, agent.Config{
		ID: "test-agent", Name: "test-agent",
		ContextProviders: []agent.ContextProvider{historyProvider},
	})

	_, err := a.RunText(t.Context(), "input", agent.WithSession(agenttest.CreateSession())).Collect()
	if !errors.Is(err, expected) {
		t.Fatalf("expected %v, got %v", expected, err)
	}
	if runCalled {
		t.Fatal("expected run function not to be called when invoking fails")
	}
}

func TestAgent_Run_ContextProvider_RunsWithAutoCreatedSession(t *testing.T) {
	provideCalled := false
	runCalled := false

	historyProvider := agent.NewContextProvider(agent.ContextProviderConfig{
		SourceID: "history",
		Provide: func(_ context.Context, _ agent.InvokingContext) ([]*message.Message, []agent.Option, error) {
			provideCalled = true
			return nil, nil, nil
		},
	})

	runFn := func(_ context.Context, msgs []*message.Message, _ ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		runCalled = true
		return func(yield func(*agent.ResponseUpdate, error) bool) {
			yield(&agent.ResponseUpdate{Role: message.RoleAssistant, Contents: []message.Content{&message.TextContent{Text: "ok"}}}, nil)
		}
	}

	a := agent.New(agent.ProviderConfig{Run: runFn}, agent.Config{
		ID: "test-agent", Name: "test-agent",
		ContextProviders: []agent.ContextProvider{historyProvider},
	})

	_, err := a.RunText(t.Context(), "input").Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !runCalled {
		t.Fatal("expected run function to be called")
	}
	if !provideCalled {
		t.Fatal("expected history provider to run for auto-created session")
	}
}

func TestAgent_Run_ContextProvider_PersistsAfterSuccessfulRun(t *testing.T) {
	historyMessage := message.NewText("history")
	requestMessage := message.NewText("input")

	var capturedMessages []*message.Message
	var storedRequest []*message.Message
	var storedResponse []*message.Message
	storeCalled := false

	historyProvider := agent.NewContextProvider(agent.ContextProviderConfig{
		SourceID: "history",
		Provide: func(_ context.Context, _ agent.InvokingContext) ([]*message.Message, []agent.Option, error) {
			return []*message.Message{historyMessage}, nil, nil
		},
		Store: func(_ context.Context, invoked agent.InvokedContext) error {
			storeCalled = true
			storedRequest = invoked.RequestMessages
			storedResponse = invoked.ResponseMessages
			return nil
		},
	})

	runFn := func(_ context.Context, msgs []*message.Message, _ ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		capturedMessages = msgs
		return func(yield func(*agent.ResponseUpdate, error) bool) {
			if !yield(&agent.ResponseUpdate{Role: message.RoleAssistant, Contents: []message.Content{&message.TextContent{Text: "part1"}}}, nil) {
				return
			}
			yield(&agent.ResponseUpdate{Role: message.RoleAssistant, Contents: []message.Content{&message.TextContent{Text: "part2"}}}, nil)
		}
	}

	a := agent.New(agent.ProviderConfig{Run: runFn}, agent.Config{
		ID: "test-agent", Name: "test-agent",
		ContextProviders: []agent.ContextProvider{historyProvider},
	})

	_, err := a.RunMessage(t.Context(), requestMessage, agent.WithSession(agenttest.CreateSession())).Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !slices.Contains(capturedMessages, requestMessage) {
		t.Fatal("expected request message to be included")
	}
	if !storeCalled {
		t.Fatal("expected store to be called")
	}
	if len(storedRequest) != 1 || storedRequest[0] != requestMessage {
		t.Fatal("expected default store filter to remove history-sourced request")
	}
	if len(storedResponse) == 0 {
		t.Fatal("expected response messages to be persisted")
	}
}

func TestAgent_Run_ContextProvider_PersistsWithoutResponseMessages(t *testing.T) {
	storeCalled := false
	storedResponseCount := -1

	historyProvider := agent.NewContextProvider(agent.ContextProviderConfig{
		SourceID: "history",
		Store: func(_ context.Context, invoked agent.InvokedContext) error {
			storeCalled = true
			storedResponseCount = len(invoked.ResponseMessages)
			return nil
		},
	})

	runFn := func(_ context.Context, msgs []*message.Message, _ ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		return func(yield func(*agent.ResponseUpdate, error) bool) {
			yield(nil, nil)
		}
	}

	a := agent.New(agent.ProviderConfig{Run: runFn}, agent.Config{
		ID: "test-agent", Name: "test-agent",
		ContextProviders: []agent.ContextProvider{historyProvider},
	})

	_, err := a.RunText(t.Context(), "input", agent.WithSession(agenttest.CreateSession())).Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !storeCalled {
		t.Fatal("expected store to be called when no response messages are produced")
	}
	if storedResponseCount != 0 {
		t.Fatalf("expected zero response messages, got %d", storedResponseCount)
	}
}

func TestAgent_Run_ContextProvider_PropagatesStoreError(t *testing.T) {
	expected := errors.New("store failed")

	historyProvider := agent.NewContextProvider(agent.ContextProviderConfig{
		SourceID: "history",
		Store: func(context.Context, agent.InvokedContext) error {
			return expected
		},
	})

	runFn := func(_ context.Context, msgs []*message.Message, _ ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		return func(yield func(*agent.ResponseUpdate, error) bool) {
			yield(&agent.ResponseUpdate{Role: message.RoleAssistant, Contents: []message.Content{&message.TextContent{Text: "response"}}}, nil)
		}
	}

	a := agent.New(agent.ProviderConfig{Run: runFn}, agent.Config{
		ID: "test-agent", Name: "test-agent",
		ContextProviders: []agent.ContextProvider{historyProvider},
	})

	_, err := a.RunText(t.Context(), "input", agent.WithSession(agenttest.CreateSession())).Collect()
	if !errors.Is(err, expected) {
		t.Fatalf("expected %v, got %v", expected, err)
	}
}

func TestAgent_Run_ContextProvider_SkipsDefaultStoreOnRunError(t *testing.T) {
	runErr := errors.New("run failed")
	storeCalled := false

	historyProvider := agent.NewContextProvider(agent.ContextProviderConfig{
		SourceID: "history",
		Store: func(_ context.Context, invoked agent.InvokedContext) error {
			storeCalled = true
			return nil
		},
	})

	runFn := func(_ context.Context, msgs []*message.Message, _ ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		return func(yield func(*agent.ResponseUpdate, error) bool) {
			if !yield(&agent.ResponseUpdate{Role: message.RoleAssistant, Contents: []message.Content{&message.TextContent{Text: "before error"}}}, nil) {
				return
			}
			yield(nil, runErr)
		}
	}

	a := agent.New(agent.ProviderConfig{Run: runFn}, agent.Config{
		ID: "test-agent", Name: "test-agent",
		ContextProviders: []agent.ContextProvider{historyProvider},
	})

	_, err := a.RunText(t.Context(), "input", agent.WithSession(agenttest.CreateSession())).Collect()
	if !errors.Is(err, runErr) {
		t.Fatalf("expected %v, got %v", runErr, err)
	}
	if storeCalled {
		t.Fatal("expected store to be skipped when run stops on error")
	}
}

func TestAgent_Run_ContextProvider_InvokedReceivesRunError(t *testing.T) {
	runErr := errors.New("run failed")
	var invokedErr error
	contextProvider := contextProviderFunc{
		invoked: func(_ context.Context, invoked agent.InvokedContext) error {
			invokedErr = invoked.Err
			return nil
		},
	}

	runFn := func(_ context.Context, msgs []*message.Message, _ ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		return func(yield func(*agent.ResponseUpdate, error) bool) {
			yield(nil, runErr)
		}
	}

	a := agent.New(agent.ProviderConfig{Run: runFn}, agent.Config{
		ID: "test-agent", Name: "test-agent",
		ContextProviders: []agent.ContextProvider{contextProvider},
	})

	_, err := a.RunText(t.Context(), "input", agent.WithSession(agenttest.CreateSession())).Collect()
	if !errors.Is(err, runErr) {
		t.Fatalf("expected %v, got %v", runErr, err)
	}
	if !errors.Is(invokedErr, runErr) {
		t.Fatalf("expected invoked error %v, got %v", runErr, invokedErr)
	}
}

func TestAgent_Run_ContextProvider_EarlyStopWithoutErrorDoesNotStore(t *testing.T) {
	storeCalled := false

	historyProvider := agent.NewContextProvider(agent.ContextProviderConfig{
		SourceID: "history",
		Store: func(context.Context, agent.InvokedContext) error {
			storeCalled = true
			return nil
		},
	})

	runFn := func(_ context.Context, msgs []*message.Message, _ ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		return func(yield func(*agent.ResponseUpdate, error) bool) {
			if !yield(&agent.ResponseUpdate{Role: message.RoleAssistant, Contents: []message.Content{&message.TextContent{Text: "first"}}}, nil) {
				return
			}
			yield(&agent.ResponseUpdate{Role: message.RoleAssistant, Contents: []message.Content{&message.TextContent{Text: "second"}}}, nil)
		}
	}

	a := agent.New(agent.ProviderConfig{Run: runFn}, agent.Config{
		ID: "test-agent", Name: "test-agent",
		ContextProviders: []agent.ContextProvider{historyProvider},
	})

	for _, err := range a.RunText(t.Context(), "input", agent.WithSession(agenttest.CreateSession()), agent.Stream(true)) {
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		break
	}

	if storeCalled {
		t.Fatal("store called after response stream was abandoned")
	}
}

func TestAgent_Run_UsesContextProvidersInOrder(t *testing.T) {
	sequence := make([]string, 0, 4)
	providerA := agent.NewContextProvider(agent.ContextProviderConfig{
		SourceID: "provider-a",
		Provide: func(_ context.Context, _ agent.InvokingContext) ([]*message.Message, []agent.Option, error) {
			sequence = append(sequence, "before-a")
			return []*message.Message{{Role: message.RoleSystem, Contents: []message.Content{&message.TextContent{Text: "a"}}}}, nil, nil
		},
		Store: func(context.Context, agent.InvokedContext) error {
			sequence = append(sequence, "after-a")
			return nil
		},
	})
	providerB := agent.NewContextProvider(agent.ContextProviderConfig{
		SourceID: "provider-b",
		Provide: func(_ context.Context, _ agent.InvokingContext) ([]*message.Message, []agent.Option, error) {
			sequence = append(sequence, "before-b")
			return []*message.Message{{Role: message.RoleSystem, Contents: []message.Content{&message.TextContent{Text: "b"}}}}, nil, nil
		},
		Store: func(context.Context, agent.InvokedContext) error {
			sequence = append(sequence, "after-b")
			return nil
		},
	})

	runFn := func(_ context.Context, msgs []*message.Message, _ ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		if len(msgs) != 3 {
			t.Fatalf("expected providers to append 2 messages to request, got %d", len(msgs))
		}
		if got := []string{msgs[0].String(), msgs[1].String(), msgs[2].String()}; !slices.Equal(got, []string{"input", "a", "b"}) {
			t.Fatalf("expected providers to append messages in order, got %v", got)
		}
		return func(yield func(*agent.ResponseUpdate, error) bool) {
			yield(&agent.ResponseUpdate{Role: message.RoleAssistant, Contents: []message.Content{&message.TextContent{Text: "ok"}}}, nil)
		}
	}

	a := agent.New(agent.ProviderConfig{Run: runFn}, agent.Config{
		ID: "test-agent", Name: "test-agent",
		ContextProviders: []agent.ContextProvider{providerA, providerB},
	})

	_, err := a.RunText(t.Context(), "input", agent.WithSession(agenttest.CreateSession())).Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	expected := []string{"before-a", "before-b", "after-a", "after-b"}
	if !slices.Equal(sequence, expected) {
		t.Fatalf("expected sequence %v, got %v", expected, sequence)
	}
}

func TestAgent_Run_PipelineOrder_AgentHistoryContextProviderMiddlewareRun(t *testing.T) {
	contextTool := stubTool{name: "context-tool"}
	sequence := make([]string, 0, 5)
	var agentTools []tool.Tool
	var historyMessages []string
	var contextMessages []string
	var providerMessages []string
	var providerTools []tool.Tool
	var runMessages []string

	agentMiddleware := agent.Hooks{Agent: func(next agent.RunFunc, ctx context.Context, messages []*message.Message, options ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		sequence = append(sequence, "agent")
		agentTools = slices.Collect(agent.AllOptions(options, agent.WithTool))
		messages = append(slices.Clone(messages), message.NewText("agent"))
		return next(ctx, messages, options...)
	}}

	historyProvider := agent.NewHistoryProvider(agent.HistoryProviderConfig{
		SourceID: "history",
		Provide: func(_ context.Context, invoking agent.InvokingContext) ([]*message.Message, error) {
			sequence = append(sequence, "history")
			historyMessages = messageStrings(invoking.Messages)
			return []*message.Message{message.NewText("history")}, nil
		},
	})
	contextProvider := agent.NewContextProvider(agent.ContextProviderConfig{
		SourceID: "context",
		Provide: func(_ context.Context, invoking agent.InvokingContext) ([]*message.Message, []agent.Option, error) {
			sequence = append(sequence, "context")
			contextMessages = messageStrings(invoking.Messages)
			return []*message.Message{message.NewText("context")}, []agent.Option{agent.WithTool(contextTool)}, nil
		},
	})
	providerMiddleware := agent.Hooks{Provider: func(next agent.RunFunc, ctx context.Context, messages []*message.Message, options ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		sequence = append(sequence, "provider")
		providerMessages = messageStrings(messages)
		providerTools = slices.Collect(agent.AllOptions(options, agent.WithTool))
		return next(ctx, messages, options...)
	}}

	runFn := func(_ context.Context, messages []*message.Message, _ ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		sequence = append(sequence, "run")
		runMessages = messageStrings(messages)
		return func(yield func(*agent.ResponseUpdate, error) bool) {
			yield(&agent.ResponseUpdate{Role: message.RoleAssistant, Contents: []message.Content{&message.TextContent{Text: "ok"}}}, nil)
		}
	}

	a := agent.New(agent.ProviderConfig{Run: runFn}, agent.Config{
		ID:               "test-agent",
		Name:             "test-agent",
		Middlewares:      []agent.Middleware{agentMiddleware, providerMiddleware},
		HistoryProvider:  historyProvider,
		ContextProviders: []agent.ContextProvider{contextProvider},
	})

	_, err := a.RunText(t.Context(), "input", agent.WithSession(agenttest.CreateSession())).Collect()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	expectedSequence := []string{"agent", "history", "context", "provider", "run"}
	if !slices.Equal(sequence, expectedSequence) {
		t.Fatalf("expected sequence %v, got %v", expectedSequence, sequence)
	}
	if len(agentTools) != 0 {
		t.Fatalf("expected agent middleware not to see context provider tools, got %d", len(agentTools))
	}
	if got, want := toolNames(providerTools), []string{"context-tool"}; !slices.Equal(got, want) {
		t.Fatalf("expected provider middleware tools %v, got %v", want, got)
	}
	if got, want := historyMessages, []string{"input", "agent"}; !slices.Equal(got, want) {
		t.Fatalf("expected history messages %v, got %v", want, got)
	}
	if got, want := contextMessages, []string{"input"}; !slices.Equal(got, want) {
		t.Fatalf("expected context messages %v, got %v", want, got)
	}
	if got, want := providerMessages, []string{"history", "input", "agent", "context"}; !slices.Equal(got, want) {
		t.Fatalf("expected provider middleware messages %v, got %v", want, got)
	}
	if got, want := runMessages, []string{"history", "input", "agent", "context"}; !slices.Equal(got, want) {
		t.Fatalf("expected run messages %v, got %v", want, got)
	}
}

func TestMiddleware_OrderAndRunScope(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			var trace []string
			middleware := func(name string) agent.Middleware {
				return multiScopeTrace{trace: &trace, name: name}
			}
			toolFn := functool.MustNew(functool.Config{Name: "lookup"}, func(context.Context, struct{}) (string, error) {
				trace = append(trace, "tool")
				return "found", nil
			})
			model := func(context.Context, []*message.Message, ...agent.Option) { trace = append(trace, "model") }
			runner := agenttest.Runner{Responses: agenttest.NewResponseBuilder(model).AddFunctionCall("call", "lookup", "{}").
				NewTurn(model).AddText("done").NewTurn(model).AddText("plain").Build()}
			a := agent.New(agent.ProviderConfig{
				Run: runner.Run, RunLoop: toolautocall.New(toolautocall.Config{AdditionalTools: []tool.Tool{toolFn}}),
			}, agent.Config{
				Middlewares: []agent.Middleware{middleware("configured")},
				ContextProviders: []agent.ContextProvider{agent.NewContextProvider(agent.ContextProviderConfig{
					SourceID: "recorder",
					Middleware: func(_ context.Context, in agent.InvokingContext) ([]agent.CallMiddleware, error) {
						trace = append(trace, "register")
						if in.Messages[0].String() == "lookup" {
							hooks := middleware("provider").Hooks()
							return []agent.CallMiddleware{{Provider: hooks.Provider, Function: hooks.Function}}, nil
						}
						return nil, nil
					},
				})},
			})
			if _, err := a.RunText(t.Context(), "lookup", agent.Stream(stream), agent.WithMiddleware(middleware("run").Hooks())).Collect(); err != nil {
				t.Fatal(err)
			}
			modelCall := []string{"configured-model-Pre", "run-model-Pre", "provider-model-Pre", "model", "provider-model-Post", "run-model-Post", "configured-model-Post"}
			toolCall := []string{"configured-fn-Pre", "run-fn-Pre", "provider-fn-Pre", "tool", "provider-fn-Post", "run-fn-Post", "configured-fn-Post"}
			if want := slices.Concat([]string{"configured-hooks", "run-hooks", "configured-agent-Pre", "run-agent-Pre", "register", "provider-hooks"}, modelCall, toolCall, modelCall,
				[]string{"run-agent-Post", "configured-agent-Post"}); !slices.Equal(trace, want) {
				t.Fatalf("middleware order = %q, want %q", trace, want)
			}
			trace = nil
			if _, err := a.RunText(t.Context(), "plain", agent.Stream(stream)).Collect(); err != nil {
				t.Fatal(err)
			}
			if want := []string{"configured-agent-Pre", "register", "configured-model-Pre", "model", "configured-model-Post", "configured-agent-Post"}; !slices.Equal(trace, want) {
				t.Fatalf("next invocation = %q, want %q", trace, want)
			}
		})
	}
}

func TestCallMiddleware_ContributionError(t *testing.T) {
	want := errors.New("cannot configure middleware")
	p := agent.NewContextProvider(agent.ContextProviderConfig{
		SourceID: "recorder",
		Middleware: func(context.Context, agent.InvokingContext) ([]agent.CallMiddleware, error) {
			return nil, want
		},
	})
	a := agent.New(agent.ProviderConfig{Run: failRunFunc(errors.New("unexpected provider call"))}, agent.Config{ContextProviders: []agent.ContextProvider{p}})
	if _, err := a.RunText(t.Context(), "input").Collect(); !errors.Is(err, want) {
		t.Fatalf("RunText error = %v, want %v", err, want)
	}
}

func TestAgent_Run_HistoryProvider_ConcurrentConflictClearIsRaceFree(t *testing.T) {
	historyProvider := agent.NewHistoryProvider(agent.HistoryProviderConfig{
		SourceID: "history",
		Provide: func(_ context.Context, _ agent.InvokingContext) ([]*message.Message, error) {
			return nil, nil
		},
		Store: func(context.Context, agent.InvokedContext) error {
			return nil
		},
	})
	// Every run promotes its own session to service-managed mid-run, which drives
	// the clear-on-conflict path that used to mutate the shared Agent field.
	runFn := func(_ context.Context, _ []*message.Message, _ ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		return func(yield func(*agent.ResponseUpdate, error) bool) {
			yield(&agent.ResponseUpdate{ConversationID: new("server-managed"), Role: message.RoleAssistant, Contents: []message.Content{&message.TextContent{Text: "ok"}}}, nil)
		}
	}
	a := agent.New(agent.ProviderConfig{Run: runFn}, agent.Config{
		ID:                             "test-agent",
		Name:                           "test-agent",
		HistoryProvider:                historyProvider,
		ThrowOnHistoryProviderConflict: new(false),
		WarnOnHistoryProviderConflict:  new(false),
	})

	const goroutines = 64
	var wg sync.WaitGroup
	wg.Add(goroutines)
	for range goroutines {
		go func() {
			defer wg.Done()
			// Each goroutine drives a shared *Agent with its own session, so the
			// only shared state exercised is the agent's history-provider handling.
			if _, err := a.RunText(t.Context(), "input", agent.WithSession(agenttest.CreateSession())).Collect(); err != nil {
				t.Errorf("unexpected run error: %v", err)
			}
		}()
	}
	wg.Wait()
}

func toolNames(tools []tool.Tool) []string {
	names := make([]string, 0, len(tools))
	for _, tool := range tools {
		names = append(names, tool.Name())
	}
	return names
}
