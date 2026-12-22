// Copyright (c) Microsoft. All rights reserved.

package agent_test

import (
	"context"
	"errors"
	"iter"
	"slices"
	"strings"
	"testing"

	"github.com/microsoft/agent-framework-go/agent"
	"github.com/microsoft/agent-framework-go/internal/agenttest"
	"github.com/microsoft/agent-framework-go/message"
	"github.com/microsoft/agent-framework-go/message/messagefilter"
	"github.com/microsoft/agent-framework-go/tool"
	"github.com/microsoft/agent-framework-go/tool/functool"
)

func TestAIContext_SetInstructionsRoundtrips(t *testing.T) {
	invoking := agent.InvokingContext{Options: []agent.Option{agent.WithInstructions("Test Instructions")}}

	if got, ok := agent.GetOption(invoking.Options, agent.WithInstructions); !ok || got != "Test Instructions" {
		t.Fatalf("instructions = (%q, %v), want Test Instructions", got, ok)
	}
}

func TestAIContext_SetMessagesRoundtrips(t *testing.T) {
	assistant := message.NewText("Hi there!")
	assistant.Role = message.RoleAssistant
	invoking := agent.InvokingContext{Messages: []*message.Message{message.NewText("Hello"), assistant}}

	if invoking.Messages == nil || len(invoking.Messages) != 2 {
		t.Fatalf("Messages = %v, want two messages", invoking.Messages)
	}
	if invoking.Messages[0].String() != "Hello" || invoking.Messages[1].String() != "Hi there!" {
		t.Fatalf("Messages = %v, want Hello and Hi there!", invoking.Messages)
	}
}

func TestAIContext_SetAIFunctionsRoundtrips(t *testing.T) {
	first := functool.MustNew(functool.Config{Name: "Function1", Description: "Description1"},
		func(_ context.Context, _ struct{}) (string, error) { return "Function1", nil })
	second := functool.MustNew(functool.Config{Name: "Function2", Description: "Description2"},
		func(_ context.Context, _ struct{}) (string, error) { return "Function2", nil })
	invoking := agent.InvokingContext{Options: []agent.Option{agent.WithTool(first), agent.WithTool(second)}}

	tools := slices.Collect(agent.AllOptions(invoking.Options, agent.WithTool))
	if tools == nil || len(tools) != 2 || tools[0].Name() != "Function1" || tools[1].Name() != "Function2" {
		t.Fatalf("tools = %v, want Function1 and Function2", tools)
	}
}

func TestContextProvider_Invoked_DefaultCompletesWithoutError(t *testing.T) {
	provider := agent.NewContextProvider(agent.ContextProviderConfig{SourceID: "test"})

	if err := provider.Invoked(t.Context(), agent.InvokedContext{
		RequestMessages: []*message.Message{}, ResponseMessages: []*message.Message{},
	}); err != nil {
		t.Fatalf("Invoked() = %v, want nil", err)
	}
}

func TestContextProvider_InvokedContext_ResponseMessages_Roundtrips(t *testing.T) {
	request := []*message.Message{message.NewText("Hello")}
	response := []*message.Message{message.NewText("Response message")}
	response[0].Role = message.RoleAssistant

	invoked := agent.InvokedContext{RequestMessages: request, ResponseMessages: response}

	if len(invoked.ResponseMessages) != 1 || &invoked.ResponseMessages[0] != &response[0] {
		t.Fatalf("ResponseMessages = %v, want the supplied slice", invoked.ResponseMessages)
	}
}

func TestContextProvider_InvokedContext_InvokeException_Roundtrips(t *testing.T) {
	request := []*message.Message{message.NewText("Hello")}
	failure := errors.New("Test exception")

	invoked := agent.InvokedContext{RequestMessages: request, Err: failure}

	if invoked.Err != failure {
		t.Fatalf("Err = %v, want the supplied error", invoked.Err)
	}
}

func TestContextProvider_InvokingContext_Session_ReturnsConstructorValue(t *testing.T) {
	session := agenttest.CreateSession()
	invoking := agent.InvokingContext{
		Messages: []*message.Message{message.NewText("Hello")},
		Options:  []agent.Option{agent.WithSession(session)},
	}

	if got, ok := agent.GetOption(invoking.Options, agent.WithSession); !ok || got != session {
		t.Fatalf("session = (%p, %v), want %p", got, ok, session)
	}
}

func TestContextProvider_InvokingContext_Session_CanBeNil(t *testing.T) {
	invoking := agent.InvokingContext{
		Messages: []*message.Message{message.NewText("Hello")},
		Options:  []agent.Option{agent.WithSession(nil)},
	}

	if got, ok := agent.GetOption(invoking.Options, agent.WithSession); !ok || got != nil {
		t.Fatalf("session = (%p, %v), want nil", got, ok)
	}
}

func TestContextProvider_InvokedContext_Session_ReturnsConstructorValue(t *testing.T) {
	session := agenttest.CreateSession()
	invoked := agent.InvokedContext{
		RequestMessages:  []*message.Message{message.NewText("Hello")},
		ResponseMessages: []*message.Message{},
		Options:          []agent.Option{agent.WithSession(session)},
	}

	if got, ok := agent.GetOption(invoked.Options, agent.WithSession); !ok || got != session {
		t.Fatalf("session = (%p, %v), want %p", got, ok, session)
	}
}

func TestContextProvider_InvokedContext_Session_CanBeNil(t *testing.T) {
	invoked := agent.InvokedContext{
		RequestMessages:  []*message.Message{message.NewText("Hello")},
		ResponseMessages: []*message.Message{},
		Options:          []agent.Option{agent.WithSession(nil)},
	}

	if got, ok := agent.GetOption(invoked.Options, agent.WithSession); !ok || got != nil {
		t.Fatalf("session = (%p, %v), want nil", got, ok)
	}
}

func TestContextProvider_Invoking_MergesInstructions(t *testing.T) {
	provider := agent.NewContextProvider(agent.ContextProviderConfig{
		SourceID: "test",
		Provide: func(context.Context, agent.InvokingContext) ([]*message.Message, []agent.Option, error) {
			return nil, []agent.Option{agent.WithInstructions("Provided instructions")}, nil
		},
	})
	input := agent.InvokingContext{Options: []agent.Option{agent.WithInstructions("Input instructions")}}

	_, options, err := provider.Invoking(t.Context(), input)
	if err != nil {
		t.Fatal(err)
	}

	if got := strings.Join(slices.Collect(agent.AllOptions(options, agent.WithInstructions)), "\n"); got != "Input instructions\nProvided instructions" {
		t.Fatalf("merged instructions = %q", got)
	}
}

func TestMessageContextProvider_Invoking_ReturnsOnlyInputWhenNothingProvided(t *testing.T) {
	provider := agent.NewContextProvider(agent.ContextProviderConfig{SourceID: "test"})
	input := agent.InvokingContext{Messages: []*message.Message{message.NewText("Hello")}}

	messages, _, err := provider.Invoking(t.Context(), input)
	if err != nil {
		t.Fatal(err)
	}

	if len(messages) != 1 || messages[0].String() != "Hello" {
		t.Fatalf("messages = %v, want Hello", messages)
	}
}

func TestMessageContextProvider_Invoking_StampsProvidedMessages(t *testing.T) {
	provided := message.NewText("Provided")
	provided.Role = message.RoleSystem
	provider := agent.NewContextProvider(agent.ContextProviderConfig{
		SourceID: "test",
		Provide: func(context.Context, agent.InvokingContext) ([]*message.Message, []agent.Option, error) {
			return []*message.Message{provided}, nil, nil
		},
	})

	messages, _, err := provider.Invoking(t.Context(), agent.InvokingContext{Messages: []*message.Message{}})
	if err != nil {
		t.Fatal(err)
	}

	if len(messages) != 1 || messages[0].Source.Type != agent.SourceTypeContextProvider {
		t.Fatalf("messages = %v, want one context-provider message", messages)
	}
}

func TestMessageContextProvider_Invoking_FiltersInputToExternalOnly(t *testing.T) {
	external := message.NewText("External")
	history := message.NewText("History").WithSource(message.Source{Type: agent.SourceTypeHistoryProvider, ID: "src"})
	provided := message.NewText("ContextProvider").WithSource(message.Source{Type: agent.SourceTypeContextProvider, ID: "src"})
	var captured *agent.InvokingContext
	provider := agent.NewContextProvider(agent.ContextProviderConfig{
		SourceID: "test",
		Provide: func(_ context.Context, invoking agent.InvokingContext) ([]*message.Message, []agent.Option, error) {
			captured = &invoking
			return nil, nil, nil
		},
	})

	if _, _, err := provider.Invoking(t.Context(), agent.InvokingContext{Messages: []*message.Message{external, history, provided}}); err != nil {
		t.Fatal(err)
	}

	if captured == nil || len(captured.Messages) != 1 || captured.Messages[0].String() != "External" {
		t.Fatalf("provided context = %+v, want only External", captured)
	}
}

func TestMessageContextProvider_Invoking_UsesCustomProvideInputFilter(t *testing.T) {
	external := message.NewText("External")
	history := message.NewText("History").WithSource(message.Source{Type: agent.SourceTypeHistoryProvider, ID: "src"})
	var captured *agent.InvokingContext
	provider := agent.NewContextProvider(agent.ContextProviderConfig{
		SourceID: "test",
		ProvideInputMessageFilter: func(_ context.Context, messages []*message.Message) ([]*message.Message, error) {
			return messages, nil
		},
		Provide: func(_ context.Context, invoking agent.InvokingContext) ([]*message.Message, []agent.Option, error) {
			captured = &invoking
			return nil, nil, nil
		},
	})

	if _, _, err := provider.Invoking(t.Context(), agent.InvokingContext{Messages: []*message.Message{external, history}}); err != nil {
		t.Fatal(err)
	}

	if captured == nil || len(captured.Messages) != 2 {
		t.Fatalf("provided context = %+v, want both input messages", captured)
	}
}

func TestMessageContextProvider_Invoking_MergesOriginalUnfilteredMessages(t *testing.T) {
	provided := message.NewText("Provided")
	provided.Role = message.RoleSystem
	provider := agent.NewContextProvider(agent.ContextProviderConfig{
		SourceID: "test",
		Provide: func(context.Context, agent.InvokingContext) ([]*message.Message, []agent.Option, error) {
			return []*message.Message{provided}, nil, nil
		},
	})
	external := message.NewText("External")
	history := message.NewText("History").WithSource(message.Source{Type: agent.SourceTypeHistoryProvider, ID: "src"})

	messages, _, err := provider.Invoking(t.Context(), agent.InvokingContext{Messages: []*message.Message{external, history}})
	if err != nil {
		t.Fatal(err)
	}

	if len(messages) != 3 || messages[0].String() != "External" || messages[1].String() != "History" || messages[2].String() != "Provided" {
		t.Fatalf("messages = %v, want External, History, Provided", messages)
	}
}

func TestMessageContextProvider_Invoking_PreservesAbsentInstructionsAndTools(t *testing.T) {
	provider := agent.NewContextProvider(agent.ContextProviderConfig{SourceID: "test"})
	input := agent.InvokingContext{Messages: []*message.Message{message.NewText("Hello")}}

	messages, options, err := provider.Invoking(t.Context(), input)
	if err != nil {
		t.Fatal(err)
	}

	if _, ok := agent.GetOption(options, agent.WithInstructions); ok {
		t.Fatal("instructions unexpectedly supplied")
	}
	if tools := slices.Collect(agent.AllOptions(options, agent.WithTool)); tools != nil {
		t.Fatalf("tools = %v, want nil", tools)
	}
	if len(messages) != 1 || messages[0].String() != "Hello" {
		t.Fatalf("messages = %v, want Hello", messages)
	}
}

func TestMessageContextProvider_InvokingContext_RequestMessages_SetterAcceptsValidValue(t *testing.T) {
	invoking := agent.InvokingContext{Messages: []*message.Message{}}
	replacement := []*message.Message{message.NewText("Updated")}

	invoking.Messages = replacement

	if len(invoking.Messages) != 1 || &invoking.Messages[0] != &replacement[0] {
		t.Fatalf("Messages = %v, want the replacement slice", invoking.Messages)
	}
}

func TestMessageContextProvider_InvokingContext_AllowsNilSession(t *testing.T) {
	invoking := agent.InvokingContext{
		Messages: []*message.Message{},
		Options:  []agent.Option{agent.WithSession(nil)},
	}

	if got, ok := agent.GetOption(invoking.Options, agent.WithSession); !ok || got != nil {
		t.Fatalf("session = (%p, %v), want nil", got, ok)
	}
}

func TestContextProvider_Invoking_WithoutProvide_ReturnsNoAdditions(t *testing.T) {
	request := message.NewText("r1")
	provider := agent.NewContextProvider(agent.ContextProviderConfig{SourceID: "ctx"})

	messages, options, err := invokeContextProvider(provider, t.Context(), []*message.Message{request}, agent.WithSession(agenttest.CreateSession()))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(messages) != 1 || messages[0] != request {
		t.Fatal("expected original messages when no provider is set")
	}
	if got := messages[0].String(); got != "r1" {
		t.Fatalf("output message text = %q, want r1", got)
	}
	if len(options) != 1 {
		t.Fatalf("expected original options when no provider is set, got %d", len(options))
	}
}

func TestContextProvider_Middleware_PanicsWithNilProvider(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("expected panic")
		}
	}()

	var provider agent.ContextProvider
	_ = agent.ContextProviderMiddleware(provider)
}

func TestContextProviderMiddleware_ContributionScope(t *testing.T) {
	var trace []string
	provider := agent.CallMiddleware{Provider: anonymousMiddlewareTrace(&trace, "contributed")}
	function := agent.CallMiddleware{Function: executionPortTraceMiddleware(&trace, "tool-before", "tool-after").Function}
	for _, tc := range []struct {
		name         string
		contribution agent.CallMiddleware
		agentScope   bool
		wantErr      bool
		wantTrace    []string
	}{
		{name: "provider hook at provider scope", contribution: provider, wantErr: true},
		{name: "function hook at provider scope", contribution: function, wantErr: true},
		{name: "empty hooks at provider scope", wantTrace: []string{"downstream-Pre", "downstream-Post", "stored"}},
		{name: "provider hook at agent scope", contribution: provider, agentScope: true, wantTrace: []string{"downstream-Pre", "contributed-Pre", "contributed-Post", "downstream-Post", "stored"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			trace = nil
			hook := agent.ContextProviderMiddleware(agent.NewContextProvider(agent.ContextProviderConfig{
				SourceID: "contributor",
				Middleware: func(context.Context, agent.InvokingContext) ([]agent.CallMiddleware, error) {
					return []agent.CallMiddleware{tc.contribution}, nil
				},
				Store: func(context.Context, agent.InvokedContext) error {
					trace = append(trace, "stored")
					return nil
				},
			}))
			adapter := agent.Hooks{Provider: hook}
			if tc.agentScope {
				adapter = agent.Hooks{Agent: hook}
			}
			a := agent.New(agent.ProviderConfig{Run: executionPortRun("ok")}, agent.Config{
				Middlewares: []agent.Middleware{adapter, agent.Hooks{Provider: anonymousMiddlewareTrace(&trace, "downstream")}},
			})
			_, err := a.RunText(t.Context(), "hello").Collect()
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "provider hook") {
					t.Errorf("RunText error = %v, want a provider hook registration error", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(trace, tc.wantTrace) {
				t.Errorf("trace = %v, want %v", trace, tc.wantTrace)
			}
		})
	}
}

func TestContextProviderMiddleware_Run_ProviderOptionsEnrichTools(t *testing.T) {
	baselineTool := stubTool{name: "baseline"}
	providerTool := stubTool{name: "provider"}
	var capturedTools []tool.Tool
	provider := agent.NewContextProvider(agent.ContextProviderConfig{
		SourceID: "provider-a",
		Provide: func(_ context.Context, invoking agent.InvokingContext) ([]*message.Message, []agent.Option, error) {
			return nil, []agent.Option{agent.WithTool(providerTool)}, nil
		},
	})

	_, err := collectContextProviderMiddlewareResponse(agent.ContextProviderMiddleware(provider)(
		func(_ context.Context, _ []*message.Message, opts ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
			capturedTools = slices.Collect(agent.AllOptions(opts, agent.WithTool))
			return contextProviderMiddlewareSingleUpdate("ok")
		},
		context.Background(),
		[]*message.Message{message.NewText("hello")},
		agent.WithSession(agenttest.CreateSession()),
		agent.WithTool(baselineTool),
	))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if got := []string{capturedTools[0].Name(), capturedTools[1].Name()}; !slices.Equal(got, []string{"baseline", "provider"}) {
		t.Fatalf("expected tools [baseline provider], got %v", got)
	}
}

func TestContextProviderMiddleware_Run_PassesReadOnlySlicesWithoutCloning(t *testing.T) {
	messages := []*message.Message{message.NewText("request")}
	options := []agent.Option{agent.WithSession(agenttest.CreateSession())}
	provider := contextProviderFunc{
		invoking: func(_ context.Context, invoking agent.InvokingContext) ([]*message.Message, []agent.Option, error) {
			if &invoking.Messages[0] != &messages[0] {
				t.Error("expected InvokingContext to share the input message slice")
			}
			if &invoking.Options[0] != &options[0] {
				t.Error("expected InvokingContext to share the input option slice")
			}
			return invoking.Messages, invoking.Options, nil
		},
		invoked: func(_ context.Context, invoked agent.InvokedContext) error {
			if &invoked.RequestMessages[0] != &messages[0] {
				t.Error("expected InvokedContext to share the request message slice")
			}
			if &invoked.Options[0] != &options[0] {
				t.Error("expected InvokedContext to share the input option slice")
			}
			return nil
		},
	}

	if _, err := collectContextProviderMiddlewareResponse(agent.ContextProviderMiddleware(provider)(
		func(_ context.Context, _ []*message.Message, _ ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
			return contextProviderMiddlewareSingleUpdate("ok")
		},
		context.Background(),
		messages,
		options...,
	)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestContextProviderMiddleware_Run_SharedOptions_ProviderToolsDoNotAccumulateAcrossCalls(t *testing.T) {
	toolCounts := make([]int, 0, 3)
	provider := agent.NewContextProvider(agent.ContextProviderConfig{
		SourceID: "provider-a",
		Provide: func(_ context.Context, invoking agent.InvokingContext) ([]*message.Message, []agent.Option, error) {
			return nil, []agent.Option{agent.WithTool(stubTool{name: "provider"})}, nil
		},
	})
	sharedOptions := []agent.Option{
		agent.WithSession(agenttest.CreateSession()),
		agent.WithTool(stubTool{name: "baseline"}),
	}

	for range 3 {
		_, err := collectContextProviderMiddlewareResponse(agent.ContextProviderMiddleware(provider)(
			func(_ context.Context, _ []*message.Message, opts ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
				toolCounts = append(toolCounts, len(slices.Collect(agent.AllOptions(opts, agent.WithTool))))
				return contextProviderMiddlewareSingleUpdate("ok")
			},
			context.Background(),
			[]*message.Message{message.NewText("hello")},
			sharedOptions...,
		))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}

	if !slices.Equal(toolCounts, []int{2, 2, 2}) {
		t.Fatalf("expected tool counts [2 2 2], got %v", toolCounts)
	}
}

func TestContextProviderMiddleware_Run_SharedOptions_OriginalToolsNotMutated(t *testing.T) {
	baselineTool := &stubTool{name: "baseline"}
	provider := agent.NewContextProvider(agent.ContextProviderConfig{
		SourceID: "provider-a",
		Provide: func(_ context.Context, invoking agent.InvokingContext) ([]*message.Message, []agent.Option, error) {
			return nil, []agent.Option{agent.WithTool(stubTool{name: "provider"})}, nil
		},
	})
	sharedOptions := []agent.Option{
		agent.WithSession(agenttest.CreateSession()),
		agent.WithTool(baselineTool),
	}

	_, err := collectContextProviderMiddlewareResponse(agent.ContextProviderMiddleware(provider)(
		func(_ context.Context, _ []*message.Message, _ ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
			return contextProviderMiddlewareSingleUpdate("ok")
		},
		context.Background(),
		[]*message.Message{message.NewText("hello")},
		sharedOptions...,
	))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	originalTools := slices.Collect(agent.AllOptions(sharedOptions, agent.WithTool))
	if len(originalTools) != 1 {
		t.Fatalf("expected original shared options to keep 1 tool, got %d", len(originalTools))
	}
	if originalTools[0] != baselineTool {
		t.Fatal("expected original shared options to preserve the baseline tool instance")
	}
	if originalTools[0].Name() != baselineTool.Name() {
		t.Fatalf("expected original shared options to preserve baseline tool, got %q", originalTools[0].Name())
	}
}

func TestContextProviderMiddleware_Run_PassesResponseMessagesWithServiceManagedSession(t *testing.T) {
	session := agenttest.CreateSession()
	session.SetServiceID("server-managed")
	var storedResponseMessages []*message.Message
	provider := agent.NewContextProvider(agent.ContextProviderConfig{
		SourceID: "provider-a",
		Store: func(_ context.Context, invoked agent.InvokedContext) error {
			storedResponseMessages = invoked.ResponseMessages
			return nil
		},
	})

	_, err := collectContextProviderMiddlewareResponse(agent.ContextProviderMiddleware(provider)(
		func(_ context.Context, _ []*message.Message, _ ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
			return contextProviderMiddlewareSingleUpdate("ok")
		},
		context.Background(),
		[]*message.Message{message.NewText("hello")},
		agent.WithSession(session),
	))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := messageStrings(storedResponseMessages); !slices.Equal(got, []string{"ok"}) {
		t.Fatalf("stored response messages = %v, want [ok]", got)
	}
}

func TestContextProviderMiddleware_Run_SkipsDefaultStoreOnRunError(t *testing.T) {
	expected := errors.New("run failed")
	storeCalled := false
	provider := agent.NewContextProvider(agent.ContextProviderConfig{
		SourceID: "provider-a",
		Store: func(context.Context, agent.InvokedContext) error {
			storeCalled = true
			return nil
		},
	})

	_, err := collectContextProviderMiddlewareResponse(agent.ContextProviderMiddleware(provider)(
		func(_ context.Context, _ []*message.Message, _ ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
			return func(yield func(*agent.ResponseUpdate, error) bool) {
				yield(nil, expected)
			}
		},
		context.Background(),
		[]*message.Message{message.NewText("hello")},
		agent.WithSession(agenttest.CreateSession()),
	))
	if !errors.Is(err, expected) {
		t.Fatalf("expected %v, got %v", expected, err)
	}
	if storeCalled {
		t.Fatal("expected store to be skipped after run error")
	}
}

func TestContextProviderMiddleware_Run_PassesRunErrorToCustomProvider(t *testing.T) {
	expected := errors.New("run failed")
	var invokedErr error
	provider := contextProviderFunc{
		invoking: func(_ context.Context, invoking agent.InvokingContext) ([]*message.Message, []agent.Option, error) {
			return invoking.Messages, invoking.Options, nil
		},
		invoked: func(_ context.Context, invoked agent.InvokedContext) error {
			invokedErr = invoked.Err
			return nil
		},
	}

	_, err := collectContextProviderMiddlewareResponse(agent.ContextProviderMiddleware(provider)(
		func(_ context.Context, _ []*message.Message, _ ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
			return func(yield func(*agent.ResponseUpdate, error) bool) {
				yield(nil, expected)
			}
		},
		context.Background(),
		[]*message.Message{message.NewText("hello")},
		agent.WithSession(agenttest.CreateSession()),
	))
	if !errors.Is(err, expected) {
		t.Fatalf("expected %v, got %v", expected, err)
	}
	if !errors.Is(invokedErr, expected) {
		t.Fatalf("expected invoked error %v, got %v", expected, invokedErr)
	}
}

func TestContextProviderMiddleware_Run_SuppressesInvokedErrorAfterConsumerStop(t *testing.T) {
	provider := contextProviderFunc{
		invoking: func(_ context.Context, invoking agent.InvokingContext) ([]*message.Message, []agent.Option, error) {
			return invoking.Messages, invoking.Options, nil
		},
		invoked: func(context.Context, agent.InvokedContext) error {
			return errors.New("store failed")
		},
	}

	seq := agent.ContextProviderMiddleware(provider)(
		func(_ context.Context, _ []*message.Message, _ ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
			return func(yield func(*agent.ResponseUpdate, error) bool) {
				if !yield(&agent.ResponseUpdate{Role: message.RoleAssistant, Contents: []message.Content{&message.TextContent{Text: "one"}}}, nil) {
					return
				}
				yield(&agent.ResponseUpdate{Role: message.RoleAssistant, Contents: []message.Content{&message.TextContent{Text: "two"}}}, nil)
			}
		},
		context.Background(),
		[]*message.Message{message.NewText("hello")},
		agent.WithSession(agenttest.CreateSession()),
	)

	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("middleware yielded after consumer stop: %v", r)
		}
	}()

	// Abandon the range after the first update. The provider's Invoked hook then
	// returns an error; the middleware must not yield it because the consumer
	// already stopped, otherwise Go panics with
	// "range function continued iteration after loop body returned false".
	for _, err := range seq {
		if err != nil {
			t.Fatalf("middleware returned an error: %v", err)
		}
		break
	}
}

func contextProviderMiddlewareSingleUpdate(text string) iter.Seq2[*agent.ResponseUpdate, error] {
	return func(yield func(*agent.ResponseUpdate, error) bool) {
		yield(&agent.ResponseUpdate{Role: message.RoleAssistant, Contents: []message.Content{&message.TextContent{Text: text}}}, nil)
	}
}

func collectContextProviderMiddlewareResponse(seq iter.Seq2[*agent.ResponseUpdate, error]) (*agent.Response, error) {
	var resp agent.Response
	for update, err := range seq {
		if err != nil {
			return nil, err
		}
		resp.Update(update)
	}
	resp.Coalesce()
	return &resp, nil
}

func invokeContextProvider(provider agent.ContextProvider, ctx context.Context, messages []*message.Message, options ...agent.Option) ([]*message.Message, []agent.Option, error) {
	return provider.Invoking(ctx, agent.InvokingContext{Messages: messages, Options: options})
}

func invokeContextProviderInvoked(provider agent.ContextProvider, ctx context.Context, requestMessages, responseMessages []*message.Message, options ...agent.Option) error {
	return provider.Invoked(ctx, agent.InvokedContext{RequestMessages: requestMessages, ResponseMessages: responseMessages, Options: options})
}

type contextProviderFunc struct {
	invoking func(context.Context, agent.InvokingContext) ([]*message.Message, []agent.Option, error)
	invoked  func(context.Context, agent.InvokedContext) error
}

func (p contextProviderFunc) Invoking(ctx context.Context, invoking agent.InvokingContext) ([]*message.Message, []agent.Option, error) {
	if p.invoking == nil {
		return invoking.Messages, invoking.Options, nil
	}
	return p.invoking(ctx, invoking)
}

func (p contextProviderFunc) Invoked(ctx context.Context, invoked agent.InvokedContext) error {
	if p.invoked == nil {
		return nil
	}
	return p.invoked(ctx, invoked)
}

func TestNewContextProvider_PanicsWithoutSourceID(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("expected panic")
		}
	}()
	agent.NewContextProvider(agent.ContextProviderConfig{})
}

func TestContextProvider_Invoking_SourceStampsProvidedMessages(t *testing.T) {
	provided := message.NewText("provided")
	request := message.NewText("request")
	provider := agent.NewContextProvider(agent.ContextProviderConfig{
		SourceID: "ctx",
		Provide: func(_ context.Context, invoking agent.InvokingContext) ([]*message.Message, []agent.Option, error) {
			return []*message.Message{provided}, nil, nil
		},
	})

	messages, _, err := invokeContextProvider(provider, t.Context(), []*message.Message{request}, agent.WithSession(agenttest.CreateSession()))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(messages) != 2 {
		t.Fatalf("expected original and provided messages, got %d", len(messages))
	}
	if messages[0] != request {
		t.Fatal("expected original request message to be preserved")
	}
	if messages[1] == provided {
		t.Fatal("expected provided message to be cloned")
	}
	if messages[1].Source != (message.Source{Type: agent.SourceTypeContextProvider, ID: "ctx"}) {
		t.Fatalf("provided message source = %#v, want context provider source", messages[1].Source)
	}
	if got := messageStrings(messages); !slices.Equal(got, []string{"request", "provided"}) {
		t.Fatalf("output messages = %v, want [request provided]", got)
	}
	if provided.Source != (message.Source{}) {
		t.Fatalf("original provided source = %#v, want external source", provided.Source)
	}
	if got := provided.String(); got != "provided" {
		t.Fatalf("original provided text = %q, want provided", got)
	}
}

func TestContextProvider_Invoking_DoesNotMutateProvidedMessageSlice(t *testing.T) {
	provided := message.NewText("provided")
	providedMessages := []*message.Message{provided}
	provider := agent.NewContextProvider(agent.ContextProviderConfig{
		SourceID: "ctx",
		Provide: func(context.Context, agent.InvokingContext) ([]*message.Message, []agent.Option, error) {
			return providedMessages, nil, nil
		},
	})

	if _, _, err := invokeContextProvider(provider, t.Context(), []*message.Message{message.NewText("request")}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if providedMessages[0] != provided {
		t.Fatal("expected context provider not to modify the provided message slice")
	}
}

func TestContextProvider_Invoking_DoesNotMutateInputBackingArrays(t *testing.T) {
	replacement := message.NewText("replacement")
	provider := agent.NewContextProvider(agent.ContextProviderConfig{
		SourceID: "ctx",
		ProvideInputMessageFilter: func(_ context.Context, messages []*message.Message) ([]*message.Message, error) {
			messages[0] = replacement
			return messages, nil
		},
		Provide: func(_ context.Context, invoking agent.InvokingContext) ([]*message.Message, []agent.Option, error) {
			return []*message.Message{message.NewText("provided")}, []agent.Option{agent.WithInstructions("provided")}, nil
		},
	})
	messages := make([]*message.Message, 1, 2)
	messages[0] = message.NewText("request")
	messageSentinel := message.NewText("sentinel")
	messageBacking := messages[:cap(messages)]
	messageBacking[1] = messageSentinel
	options := make([]agent.Option, 1, 2)
	options[0] = agent.WithSession(agenttest.CreateSession())
	optionSentinel := agent.WithInstructions("sentinel")
	optionBacking := options[:cap(options)]
	optionBacking[1] = optionSentinel

	if _, _, err := invokeContextProvider(provider, t.Context(), messages, options...); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if messageBacking[1] != messageSentinel {
		t.Fatal("expected context provider not to modify the input message backing array")
	}
	if messages[0].String() != "request" {
		t.Fatal("expected custom filter not to replace the original message")
	}
	if optionBacking[1] != optionSentinel {
		t.Fatal("expected context provider not to modify the input option backing array")
	}
}

func TestContextProvider_Invoking_HonorsNilProvideOutputs(t *testing.T) {
	provider := agent.NewContextProvider(agent.ContextProviderConfig{
		SourceID: "ctx",
		Provide: func(context.Context, agent.InvokingContext) ([]*message.Message, []agent.Option, error) {
			return nil, nil, nil
		},
	})

	messages, options, err := invokeContextProvider(provider, t.Context(), []*message.Message{message.NewText("r1")}, agent.WithSession(agenttest.CreateSession()))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := messageStrings(messages); !slices.Equal(got, []string{"r1"}) {
		t.Fatalf("expected original messages to be preserved, got %v", got)
	}
	if len(options) != 1 {
		t.Fatalf("expected original options to be preserved, got %d", len(options))
	}
}

func TestContextProvider_Invoking_PropagatesProvideError(t *testing.T) {
	expected := errors.New("provide failed")
	provider := agent.NewContextProvider(agent.ContextProviderConfig{
		SourceID: "ctx",
		Provide: func(context.Context, agent.InvokingContext) ([]*message.Message, []agent.Option, error) {
			return nil, nil, expected
		},
	})

	_, _, err := invokeContextProvider(provider, t.Context(), []*message.Message{message.NewText("r1")}, agent.WithSession(agenttest.CreateSession()))
	if !errors.Is(err, expected) {
		t.Fatalf("expected Provide error, got %v", err)
	}
}

func TestContextProvider_Invoking_FiltersInputMessagesBeforeProvide(t *testing.T) {
	request := message.NewText("request")
	historyMessage := message.NewText("history")
	historyMessage.Source = message.Source{Type: agent.SourceTypeHistoryProvider, ID: "other"}
	ctxMessage := message.NewText("ctx")
	ctxMessage.Source = message.Source{Type: agent.SourceTypeContextProvider, ID: "other"}
	var providedInput []*message.Message
	provider := agent.NewContextProvider(agent.ContextProviderConfig{
		SourceID: "ctx",
		Provide: func(_ context.Context, invoking agent.InvokingContext) ([]*message.Message, []agent.Option, error) {
			providedInput = invoking.Messages
			return nil, nil, nil
		},
	})

	messages, _, err := invokeContextProvider(provider, t.Context(), []*message.Message{request, historyMessage, ctxMessage}, agent.WithSession(agenttest.CreateSession()))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(providedInput) != 1 || providedInput[0] != request {
		t.Fatal("expected Provide to receive only the original external request")
	}
	if got := messageStrings(providedInput); !slices.Equal(got, []string{"request"}) {
		t.Fatalf("provided input messages = %v, want [request]", got)
	}
	if got := messageStrings(messages); !slices.Equal(got, []string{"request", "history", "ctx"}) {
		t.Fatalf("output messages = %v, want original unfiltered messages", got)
	}
	if !slices.Equal(messages, []*message.Message{request, historyMessage, ctxMessage}) {
		t.Fatal("expected all three original messages to be preserved in input order")
	}
}

func TestContextProvider_Invoking_UsesCustomProvideInputMessageFilter(t *testing.T) {
	request := message.NewText("External")
	historyMessage := message.NewText("History")
	historyMessage.Source = message.Source{Type: agent.SourceTypeHistoryProvider, ID: "src"}
	var providedInput []*message.Message
	provider := agent.NewContextProvider(agent.ContextProviderConfig{
		SourceID:                  "ctx",
		ProvideInputMessageFilter: messagefilter.PassThrough,
		Provide: func(_ context.Context, invoking agent.InvokingContext) ([]*message.Message, []agent.Option, error) {
			providedInput = invoking.Messages
			return nil, nil, nil
		},
	})

	inputMessages := []*message.Message{request, historyMessage}
	_, _, err := invokeContextProvider(provider, t.Context(), inputMessages, agent.WithSession(agenttest.CreateSession()))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !slices.Equal(providedInput, inputMessages) {
		t.Fatalf("provided input = %v, want both external and history messages", messageStrings(providedInput))
	}
}

func TestContextProvider_Invoking_ReturnsProvidedMessagesAndSetsSourceID(t *testing.T) {
	provided := message.NewText("ctx")
	request := message.NewText("request")

	provider := agent.NewContextProvider(agent.ContextProviderConfig{
		SourceID: "ctx",
		Provide: func(_ context.Context, invoking agent.InvokingContext) ([]*message.Message, []agent.Option, error) {
			return []*message.Message{provided}, nil, nil
		},
	})

	messages, _, err := invokeContextProvider(provider, t.Context(), []*message.Message{request}, agent.WithSession(agenttest.CreateSession()))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(messages) != 2 {
		t.Fatalf("expected original and provided messages, got %d", len(messages))
	}
	if messages[0] != request {
		t.Fatal("expected original message to be preserved first")
	}
	if messages[1] == provided {
		t.Fatal("expected provided message to be cloned")
	}
	if messages[1].Source.ID != "ctx" {
		t.Fatalf("expected SourceID=ctx, got %q", messages[1].Source.ID)
	}
}

func TestContextProvider_Invoking_MergesWithOriginalUnfilteredMessages(t *testing.T) {
	provided := message.NewText("Provided")
	provided.Role = message.RoleSystem
	request := message.NewText("External")
	historyMessage := message.NewText("History")
	historyMessage.Source = message.Source{Type: agent.SourceTypeHistoryProvider, ID: "src"}

	provider := agent.NewContextProvider(agent.ContextProviderConfig{
		SourceID: "ctx",
		Provide: func(_ context.Context, invoking agent.InvokingContext) ([]*message.Message, []agent.Option, error) {
			if !slices.Equal(invoking.Messages, []*message.Message{request}) {
				t.Errorf("Provide input = %v, want only external request", messageStrings(invoking.Messages))
			}
			return []*message.Message{provided}, nil, nil
		},
	})

	messages, _, err := invokeContextProvider(provider, t.Context(), []*message.Message{request, historyMessage}, agent.WithSession(agenttest.CreateSession()))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(messages) != 3 || messages[0] != request || messages[1] != historyMessage || messages[2].String() != "Provided" {
		t.Fatalf("merged messages = %v, want external, history, provided", messageStrings(messages))
	}
	if messages[2] == provided {
		t.Fatal("expected provided message to be cloned")
	}
	if messages[2].Source != (message.Source{Type: agent.SourceTypeContextProvider, ID: "ctx"}) {
		t.Fatalf("provided source = %+v, want context provider ctx", messages[2].Source)
	}
}

func TestContextProvider_Invoking_AppendsProvidedMessages(t *testing.T) {
	provided := message.NewText("ctx")
	provided.Role = message.RoleSystem
	request := message.NewText("request")
	provider := agent.NewContextProvider(agent.ContextProviderConfig{
		SourceID: "ctx",
		Provide: func(_ context.Context, _ agent.InvokingContext) ([]*message.Message, []agent.Option, error) {
			return []*message.Message{provided}, nil, nil
		},
	})

	messages, _, err := invokeContextProvider(provider, t.Context(), []*message.Message{request}, agent.WithSession(agenttest.CreateSession()))
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) != 2 || messages[0] != request || messages[1].String() != "ctx" {
		t.Fatalf("merged messages = %v, want request, ctx", messageStrings(messages))
	}
	if messages[1] == provided || messages[1].Source != (message.Source{Type: agent.SourceTypeContextProvider, ID: "ctx"}) {
		t.Fatalf("provided message = %+v, want sourced clone", messages[1])
	}
}

func TestContextProvider_Invoking_UsesCustomSourceID(t *testing.T) {
	provider := agent.NewContextProvider(agent.ContextProviderConfig{
		SourceID: "CustomContextSource",
		Provide: func(_ context.Context, invoking agent.InvokingContext) ([]*message.Message, []agent.Option, error) {
			return []*message.Message{{Role: message.RoleSystem, Contents: []message.Content{&message.TextContent{Text: "ctx"}}}}, nil, nil
		},
	})

	messages, _, err := invokeContextProvider(provider, t.Context(), nil, agent.WithSession(agenttest.CreateSession()))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(messages) != 1 {
		t.Fatalf("expected 1 provided message, got %d", len(messages))
	}
	if messages[0].Source.Type != agent.SourceTypeContextProvider {
		t.Fatalf("provided source type = %q, want %q", messages[0].Source.Type, agent.SourceTypeContextProvider)
	}
	if messages[0].Source.ID != "CustomContextSource" {
		t.Fatalf("expected custom source ID, got %q", messages[0].Source.ID)
	}
}

func TestContextProvider_Invoked_CallsStoreAndIncludesExternalRequestMessagesByDefault(t *testing.T) {
	req1 := message.NewText("request1")
	req1.Source.ID = "ctx"
	req2 := message.NewText("request2")
	req2.Source = message.Source{Type: agent.SourceTypeContextProvider, ID: "ctx"}
	req3 := message.NewText("request3")
	req3.Source = message.Source{Type: agent.SourceTypeHistoryProvider, ID: "history"}
	resp := message.NewText("response")
	resp.Role = message.RoleAssistant

	called := false
	var storedRequest []*message.Message
	var storedResponse []*message.Message

	provider := agent.NewContextProvider(agent.ContextProviderConfig{
		SourceID: "ctx",
		Store: func(_ context.Context, invoked agent.InvokedContext) error {
			called = true
			storedRequest = invoked.RequestMessages
			storedResponse = invoked.ResponseMessages
			return nil
		},
	})

	err := invokeContextProviderInvoked(provider, t.Context(), []*message.Message{req1, req2, req3}, []*message.Message{resp}, agent.WithSession(agenttest.CreateSession()))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !called {
		t.Fatal("expected Store to be called")
	}
	if len(storedRequest) != 1 || storedRequest[0] != req1 {
		t.Fatal("expected default request filter to keep only external messages")
	}
	if got := storedRequest[0].String(); got != "request1" {
		t.Fatalf("stored request text = %q, want request1", got)
	}
	if len(storedResponse) != 1 || storedResponse[0] != resp {
		t.Fatal("expected response messages to pass through unchanged")
	}
	if got := storedResponse[0].String(); got != "response" {
		t.Fatalf("stored response text = %q, want response", got)
	}
	if got := storedResponse[0].Role; got != message.RoleAssistant {
		t.Fatalf("stored response role = %q, want assistant", got)
	}
}

func TestContextProvider_Invoked_SkipsStorageWhenRunFails(t *testing.T) {
	called := false
	provider := agent.NewContextProvider(agent.ContextProviderConfig{
		SourceID: "ctx",
		Store: func(context.Context, agent.InvokedContext) error {
			called = true
			return nil
		},
	})
	err := provider.Invoked(t.Context(), agent.InvokedContext{
		RequestMessages: []*message.Message{message.NewText("msg")},
		Err:             errors.New("failed"),
	})
	if err != nil || called {
		t.Fatalf("Invoked error = %v, Store called = %v; want nil and false", err, called)
	}
}

func TestContextProvider_Invoked_UsesCustomStoreInputFilters(t *testing.T) {
	user := message.NewText("User msg")
	system := message.NewText("System msg")
	system.Role = message.RoleSystem
	assistant := message.NewText("Response")
	assistant.Role = message.RoleAssistant
	toolMessage := message.NewText("Response")
	toolMessage.Role = message.RoleTool
	var stored agent.InvokedContext
	provider := agent.NewContextProvider(agent.ContextProviderConfig{
		SourceID: "ctx",
		StoreInputRequestMessageFilter: func(_ context.Context, messages []*message.Message) ([]*message.Message, error) {
			return slices.DeleteFunc(messages, func(msg *message.Message) bool { return msg.Role != message.RoleSystem }), nil
		},
		StoreInputResponseMessageFilter: func(_ context.Context, messages []*message.Message) ([]*message.Message, error) {
			return slices.DeleteFunc(messages, func(msg *message.Message) bool { return msg.Role != message.RoleAssistant }), nil
		},
		Store: func(_ context.Context, invoked agent.InvokedContext) error {
			stored = invoked
			return nil
		},
	})
	if err := invokeContextProviderInvoked(provider, t.Context(), []*message.Message{user, system}, []*message.Message{assistant, toolMessage}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(stored.RequestMessages, []*message.Message{system}) || !slices.Equal(stored.ResponseMessages, []*message.Message{assistant}) {
		t.Fatalf("stored request/response = %v / %v, want system / assistant", messageStrings(stored.RequestMessages), messageStrings(stored.ResponseMessages))
	}
}

func TestContextProvider_Invoked_DefaultFilterExcludesNonExternalMessages(t *testing.T) {
	external := message.NewText("External")
	history := message.NewText("History")
	history.Source = message.Source{Type: agent.SourceTypeHistoryProvider, ID: "src"}
	contextMessage := message.NewText("Context")
	contextMessage.Source = message.Source{Type: agent.SourceTypeContextProvider, ID: "src"}
	var stored []*message.Message
	provider := agent.NewContextProvider(agent.ContextProviderConfig{
		SourceID: "ctx",
		Store: func(_ context.Context, invoked agent.InvokedContext) error {
			stored = invoked.RequestMessages
			return nil
		},
	})
	if err := invokeContextProviderInvoked(provider, t.Context(), []*message.Message{external, history, contextMessage}, nil); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(stored, []*message.Message{external}) {
		t.Fatalf("stored requests = %v, want only external", messageStrings(stored))
	}
}

func TestContextProvider_Invoked_DefaultResponseFilterPassesAllMessages(t *testing.T) {
	external := message.NewText("ExternalResp")
	external.Role = message.RoleAssistant
	history := message.NewText("HistoryResp")
	history.Role = message.RoleAssistant
	history.Source = message.Source{Type: agent.SourceTypeHistoryProvider, ID: "src"}
	contextMessage := message.NewText("ContextResp")
	contextMessage.Role = message.RoleAssistant
	contextMessage.Source = message.Source{Type: agent.SourceTypeContextProvider, ID: "src"}
	responses := []*message.Message{external, history, contextMessage}
	var stored []*message.Message
	provider := agent.NewContextProvider(agent.ContextProviderConfig{
		SourceID: "ctx",
		Store: func(_ context.Context, invoked agent.InvokedContext) error {
			stored = invoked.ResponseMessages
			return nil
		},
	})
	if err := invokeContextProviderInvoked(provider, t.Context(), []*message.Message{message.NewText("Request")}, responses); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(stored, responses) {
		t.Fatalf("stored responses = %v, want all three in order", messageStrings(stored))
	}
}

func TestContextProvider_Invoked_UsesCustomResponseFilter(t *testing.T) {
	keep := message.NewText("Keep")
	keep.Role = message.RoleAssistant
	drop := message.NewText("Drop")
	drop.Role = message.RoleAssistant
	var stored []*message.Message
	provider := agent.NewContextProvider(agent.ContextProviderConfig{
		SourceID: "ctx",
		StoreInputResponseMessageFilter: func(_ context.Context, messages []*message.Message) ([]*message.Message, error) {
			return slices.DeleteFunc(messages, func(msg *message.Message) bool { return msg.String() != "Keep" }), nil
		},
		Store: func(_ context.Context, invoked agent.InvokedContext) error {
			stored = invoked.ResponseMessages
			return nil
		},
	})
	if err := invokeContextProviderInvoked(provider, t.Context(), []*message.Message{message.NewText("Request")}, []*message.Message{keep, drop}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(stored, []*message.Message{keep}) {
		t.Fatalf("stored responses = %v, want Keep", messageStrings(stored))
	}
}

func TestContextProvider_Invoked_RequestAndResponseFiltersOperateIndependently(t *testing.T) {
	user := message.NewText("User")
	system := message.NewText("System")
	system.Role = message.RoleSystem
	first := message.NewText("Resp1")
	first.Role = message.RoleAssistant
	second := message.NewText("Resp2")
	second.Role = message.RoleAssistant
	var stored agent.InvokedContext
	provider := agent.NewContextProvider(agent.ContextProviderConfig{
		SourceID: "ctx",
		StoreInputRequestMessageFilter: func(_ context.Context, messages []*message.Message) ([]*message.Message, error) {
			return slices.DeleteFunc(messages, func(msg *message.Message) bool { return msg.Role != message.RoleSystem }), nil
		},
		StoreInputResponseMessageFilter: func(_ context.Context, messages []*message.Message) ([]*message.Message, error) {
			return slices.DeleteFunc(messages, func(msg *message.Message) bool { return msg.String() != "Resp1" }), nil
		},
		Store: func(_ context.Context, invoked agent.InvokedContext) error {
			stored = invoked
			return nil
		},
	})
	if err := invokeContextProviderInvoked(provider, t.Context(), []*message.Message{user, system}, []*message.Message{first, second}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(stored.RequestMessages, []*message.Message{system}) || !slices.Equal(stored.ResponseMessages, []*message.Message{first}) {
		t.Fatalf("stored request/response = %v / %v, want System / Resp1", messageStrings(stored.RequestMessages), messageStrings(stored.ResponseMessages))
	}
}

func TestContextProvider_Invoked_FiltersDoNotMutateInputSlices(t *testing.T) {
	contextMessage := message.NewText("context")
	contextMessage.Source = message.Source{Type: agent.SourceTypeContextProvider, ID: "ctx"}
	externalMessage := message.NewText("external")
	requestMessages := []*message.Message{contextMessage, externalMessage}
	responseMessages := []*message.Message{contextMessage, externalMessage}
	provider := agent.NewContextProvider(agent.ContextProviderConfig{
		SourceID:                        "ctx",
		StoreInputResponseMessageFilter: messagefilter.ExternalOnly,
		Store: func(context.Context, agent.InvokedContext) error {
			return nil
		},
	})

	if err := invokeContextProviderInvoked(provider, t.Context(), requestMessages, responseMessages); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if requestMessages[0] != contextMessage || requestMessages[1] != externalMessage {
		t.Fatal("expected request filtering not to mutate InvokedContext input")
	}
	if responseMessages[0] != contextMessage || responseMessages[1] != externalMessage {
		t.Fatal("expected response filtering not to mutate InvokedContext input")
	}
}

func TestContextProvider_Invoked_PropagatesStoreError(t *testing.T) {
	expected := errors.New("store failed")
	provider := agent.NewContextProvider(agent.ContextProviderConfig{
		SourceID: "ctx",
		Store: func(context.Context, agent.InvokedContext) error {
			return expected
		},
	})

	err := invokeContextProviderInvoked(provider, t.Context(), []*message.Message{message.NewText("r1")}, nil, agent.WithSession(agenttest.CreateSession()))
	if !errors.Is(err, expected) {
		t.Fatalf("expected store error, got %v", err)
	}
}

func TestContextProvider_InvokingContext_ReturnsProvidedFields(t *testing.T) {
	request := message.NewText("request")
	inputTool := functool.MustNew(functool.Config{Name: "input_tool"}, func(_ context.Context, _ struct{}) (struct{}, error) {
		return struct{}{}, nil
	})
	providedMsg := message.NewText("provided")
	providedTool := functool.MustNew(functool.Config{Name: "provided_tool"}, func(_ context.Context, _ struct{}) (struct{}, error) {
		return struct{}{}, nil
	})

	provider := agent.NewContextProvider(agent.ContextProviderConfig{
		SourceID: "ctx",
		Provide: func(_ context.Context, invoking agent.InvokingContext) ([]*message.Message, []agent.Option, error) {
			return []*message.Message{providedMsg}, []agent.Option{agent.WithTool(providedTool)}, nil
		},
	})

	messages, options, err := invokeContextProvider(provider, t.Context(), []*message.Message{request}, agent.WithSession(agenttest.CreateSession()), agent.WithTool(inputTool))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(messages) != 2 {
		t.Fatalf("expected original and provided messages, got %d", len(messages))
	}
	if messages[0] != request {
		t.Fatal("expected original message to be preserved first")
	}
	if messages[1].String() != "provided" {
		t.Fatal("expected provided message to be appended")
	}
	if messages[1].Source.ID != "ctx" {
		t.Fatal("expected provided message to be source-stamped with provider SourceID")
	}
	tools := slices.Collect(agent.AllOptions(options, agent.WithTool))
	if len(tools) != 2 {
		t.Fatalf("expected input and provided tools, got %d", len(tools))
	}
	if got := []string{tools[0].Name(), tools[1].Name()}; !slices.Equal(got, []string{"input_tool", "provided_tool"}) {
		t.Fatalf("expected input and provided tools, got %v", got)
	}
}

func TestContextProvider_Invoking_MessageOnlyPreservesInstructionsAndTools(t *testing.T) {
	request := message.NewText("Hello")
	provided := message.NewText("Context")
	provided.Role = message.RoleSystem
	inputTool := functool.MustNew(functool.Config{Name: "inputTool"}, func(_ context.Context, _ struct{}) (string, error) {
		return "a", nil
	})
	provider := agent.NewContextProvider(agent.ContextProviderConfig{
		SourceID: "ctx",
		Provide: func(_ context.Context, _ agent.InvokingContext) ([]*message.Message, []agent.Option, error) {
			return []*message.Message{provided}, nil, nil
		},
	})
	session := agenttest.CreateSession()
	messages, options, err := invokeContextProvider(
		provider, t.Context(), []*message.Message{request},
		agent.WithSession(session), agent.WithInstructions("Be helpful"), agent.WithTool(inputTool),
	)
	if err != nil {
		t.Fatal(err)
	}
	if got := slices.Collect(agent.AllOptions(options, agent.WithInstructions)); !slices.Equal(got, []string{"Be helpful"}) {
		t.Errorf("instructions = %v, want [Be helpful]", got)
	}
	if got := slices.Collect(agent.AllOptions(options, agent.WithTool)); !slices.Equal(got, []tool.Tool{inputTool}) {
		t.Errorf("tools = %v, want original inputTool", got)
	}
	if got, ok := agent.GetOption(options, agent.WithSession); !ok || got != session {
		t.Errorf("session = (%p, %v), want original session", got, ok)
	}
	if len(messages) != 2 || messages[0] != request || messages[0].String() != "Hello" ||
		messages[1].String() != "Context" || messages[1].Role != message.RoleSystem ||
		messages[1].Source.Type != agent.SourceTypeContextProvider {
		t.Fatalf("messages = %v, want original request and sourced system context", messages)
	}
}
