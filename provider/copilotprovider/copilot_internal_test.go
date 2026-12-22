// Copyright (c) Microsoft. All rights reserved.

package copilotprovider

import (
	"bytes"
	"context"
	"errors"
	"iter"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"testing"

	copilot "github.com/github/copilot-sdk/go"
	"github.com/microsoft/agent-framework-go/agent"
	"github.com/microsoft/agent-framework-go/message"
	"github.com/microsoft/agent-framework-go/provider/otelprovider"
	"github.com/microsoft/agent-framework-go/tool"
	"github.com/microsoft/agent-framework-go/tool/functool"

	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func TestCopilotTool_FunctionInvocation(t *testing.T) {
	toolFailure := errors.New("original tool failure")
	for _, tc := range []struct {
		name            string
		callID          string
		trace           bool
		contextProvider bool
		block           bool
		terminate       bool
		toolErr         error
	}{
		{name: "trace context", callID: "call-1", trace: true},
		{name: "nil trace context", callID: "call-2"},
		{name: "missing call ID", trace: true},
		{name: "context provider tool", callID: "call-3", contextProvider: true},
		{name: "blocked context provider tool", callID: "call-4", contextProvider: true, block: true},
		{name: "termination after success", callID: "call-5", terminate: true},
		{name: "termination with tool error", callID: "call-6", terminate: true, toolErr: toolFailure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			type contextKey struct{}
			session := &agent.Session{}
			var traceContext context.Context
			if tc.trace {
				traceContext = context.WithValue(t.Context(), contextKey{}, "trace")
			}
			var toolCalls, middlewareCalls int
			fn := functool.MustNew(functool.Config{Name: "lookup", Description: "Look up a value"}, func(ctx context.Context, _ struct{}) (string, error) {
				toolCalls++
				if tc.trace && ctx.Value(contextKey{}) != "trace" {
					t.Error("tool lost the trace context")
				}
				if active, ok := agent.SessionFromContext(ctx); !ok || active != session {
					t.Error("tool did not receive the run's session")
				}
				return "found", tc.toolErr
			})
			middleware := agent.Hooks{Function: func(next func(context.Context) (any, error), ctx context.Context, invocation *agent.FunctionInvocationContext) (any, error) {
				middlewareCalls++
				if active, ok := agent.SessionFromContext(ctx); !ok || active != session {
					t.Error("function middleware did not receive the run's session")
				}
				if invocation.Function != fn || invocation.CallID != tc.callID {
					t.Errorf("unexpected invocation: %#v", invocation)
				}
				invocation.Terminate = tc.terminate
				if tc.block {
					return "blocked", nil
				}
				return next(ctx)
			}}

			run := func(_ context.Context, _ []*message.Message, options ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
				return func(yield func(*agent.ResponseUpdate, error) bool) {
					converted := copilotTools(options)
					if len(converted) != 1 {
						t.Fatalf("converted tools = %d, want 1", len(converted))
					}
					_, err := converted[0].Handler(copilot.ToolInvocation{ToolCallID: tc.callID, Arguments: map[string]any{}, TraceContext: traceContext})
					if err != nil {
						yield(nil, err)
					}
				}
			}
			cfg := agent.Config{Middlewares: []agent.Middleware{middleware}}
			if tc.contextProvider {
				cfg.ContextProviders = []agent.ContextProvider{agent.NewContextProvider(agent.ContextProviderConfig{
					SourceID: "tools",
					Provide: func(context.Context, agent.InvokingContext) ([]*message.Message, []agent.Option, error) {
						return nil, []agent.Option{agent.WithTool(fn)}, nil
					},
				})}
			} else {
				cfg.Tools = []tool.Tool{fn}
			}
			a := agent.New(agent.ProviderConfig{Run: run}, cfg)
			_, err := a.RunText(t.Context(), "lookup", agent.WithSession(session)).Collect()
			if tc.terminate {
				if err == nil || !strings.Contains(err.Error(), "copilotprovider: graceful tool termination is not supported") {
					t.Fatalf("expected unsupported termination error, got %v", err)
				}
				if tc.toolErr != nil && !errors.Is(err, tc.toolErr) {
					t.Fatalf("termination masked the tool error: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			wantToolCalls := 1
			if tc.block {
				wantToolCalls = 0
			}
			if middlewareCalls != 1 || toolCalls != wantToolCalls {
				t.Errorf("calls = middleware:%d tool:%d, want 1 and %d", middlewareCalls, toolCalls, wantToolCalls)
			}
		})
	}
}

func TestCopilotTool_TracesNativeInvocationsInHookOrder(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		otel.SetTracerProvider(previous)
		_ = tp.Shutdown(t.Context())
	})
	sdkCtx, parent := tp.Tracer("copilot").Start(t.Context(), "sdk tool callback")
	defer parent.End()
	tracing := agent.Hooks{Function: otelprovider.NewMiddleware(otelprovider.MiddlewareConfig{}).Function}
	block := agent.Hooks{Function: func(func(context.Context) (any, error), context.Context, *agent.FunctionInvocationContext) (any, error) {
		return "cached", nil
	}}
	for _, tc := range []struct {
		name        string
		middlewares []agent.Middleware
		wantSpan    bool
		wantTool    bool
	}{
		{"invoke", []agent.Middleware{tracing}, true, true},
		{"short circuit before tracing", []agent.Middleware{block, tracing}, false, false},
		{"short circuit after tracing", []agent.Middleware{tracing, block}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := len(recorder.Ended())
			var toolSpan trace.SpanContext
			fn := functool.MustNew(functool.Config{Name: "lookup"}, func(ctx context.Context, _ struct{}) (string, error) {
				toolSpan = trace.SpanContextFromContext(ctx)
				return "found", nil
			})
			run := func(_ context.Context, _ []*message.Message, opts ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
				return func(yield func(*agent.ResponseUpdate, error) bool) {
					_, err := copilotTools(opts)[0].Handler(copilot.ToolInvocation{TraceContext: sdkCtx, ToolCallID: "sdk-call"})
					if err != nil {
						yield(nil, err)
					}
				}
			}
			a := agent.New(agent.ProviderConfig{Run: run}, agent.Config{Tools: []tool.Tool{fn}, Middlewares: tc.middlewares})
			if _, err := a.RunText(t.Context(), "lookup").Collect(); err != nil {
				t.Fatal(err)
			}
			spans := recorder.Ended()[before:]
			if toolSpan.IsValid() != tc.wantTool {
				t.Fatalf("tool received span %v, want invoked = %t", toolSpan, tc.wantTool)
			}
			if !tc.wantSpan {
				if len(spans) != 0 {
					t.Fatalf("short-circuited call produced %d spans", len(spans))
				}
				return
			}
			if len(spans) != 1 || spans[0].Name() != "execute_tool lookup" || spans[0].Parent().SpanID() != parent.SpanContext().SpanID() {
				t.Fatalf("expected one execute_tool span parented by the SDK callback, got %v", spans)
			}
			if tc.wantTool && toolSpan.SpanID() != spans[0].SpanContext().SpanID() {
				t.Error("the native tool did not receive its execute_tool span")
			}
		})
	}
}

func TestSessionConfig_WithApprovalRequiredTool_InstallsAskPreToolUseHook(t *testing.T) {
	dangerousTool := tool.ApprovalRequiredFunc(testFuncTool(t, "dangerous"))
	plainTool := testFuncTool(t, "plain")
	p := &provider{}

	cfg := p.sessionConfig(true, nil, []agent.Option{
		agent.WithTool(dangerousTool),
		agent.WithTool(plainTool),
	})

	if cfg.Hooks == nil || cfg.Hooks.OnPreToolUse == nil {
		t.Fatal("OnPreToolUse hook was not installed")
	}

	dangerousDecision, err := cfg.Hooks.OnPreToolUse(copilot.PreToolUseHookInput{ToolName: "dangerous"}, copilot.HookInvocation{})
	if err != nil {
		t.Fatalf("OnPreToolUse(dangerous): %v", err)
	}
	if dangerousDecision == nil || dangerousDecision.PermissionDecision != "ask" {
		t.Fatalf("dangerous permission decision = %#v, want ask", dangerousDecision)
	}
	if dangerousDecision.PermissionDecisionReason == "" {
		t.Fatal("approval permission decision has no reason")
	}

	plainDecision, err := cfg.Hooks.OnPreToolUse(copilot.PreToolUseHookInput{ToolName: "plain"}, copilot.HookInvocation{})
	if err != nil {
		t.Fatalf("OnPreToolUse(plain): %v", err)
	}
	if plainDecision != nil {
		t.Fatalf("plain permission decision = %#v, want nil", plainDecision)
	}
}

func TestSessionConfig_RawSessionConfigToolNotGatedButFrameworkApprovalToolIs(t *testing.T) {
	// A raw copilot.Tool supplied via SessionConfig.Tools carries no approval
	// marker, so it must not be auto-gated. Only tools explicitly marked
	// approval-required via tool.ApprovalRequiredFunc are gated, mirroring .NET's
	// ApprovalRequiredAIFunction (SkipPermission is a separate, orthogonal concept).
	source := &copilot.SessionConfig{
		Tools: []copilot.Tool{{Name: "dangerous"}},
		Hooks: &copilot.SessionHooks{},
	}
	p := &provider{cfg: AgentConfig{SessionConfig: source}}

	cfg := p.sessionConfig(true, nil, []agent.Option{
		agent.WithTool(tool.ApprovalRequiredFunc(testFuncTool(t, "fw-dangerous"))),
	})

	if source.Hooks.OnPreToolUse != nil {
		t.Fatal("source hooks were mutated")
	}
	if len(source.Tools) != 1 {
		t.Fatalf("source tools length = %d, want 1", len(source.Tools))
	}
	if len(cfg.Tools) != 2 {
		t.Fatalf("session tools length = %d, want 2", len(cfg.Tools))
	}
	if cfg.Hooks == nil || cfg.Hooks == source.Hooks {
		t.Fatal("session hooks were not cloned")
	}

	// The explicitly-marked framework tool is gated.
	fw, err := cfg.Hooks.OnPreToolUse(copilot.PreToolUseHookInput{ToolName: "fw-dangerous"}, copilot.HookInvocation{})
	if err != nil {
		t.Fatalf("OnPreToolUse(fw-dangerous): %v", err)
	}
	if fw == nil || fw.PermissionDecision != "ask" {
		t.Fatalf("fw-dangerous permission decision = %#v, want ask", fw)
	}

	// The raw SessionConfig tool carries no approval marker and must not be gated.
	raw, err := cfg.Hooks.OnPreToolUse(copilot.PreToolUseHookInput{ToolName: "dangerous"}, copilot.HookInvocation{})
	if err != nil {
		t.Fatalf("OnPreToolUse(dangerous): %v", err)
	}
	if raw != nil {
		t.Fatalf("raw session-config tool should not be gated, got %#v", raw)
	}
}

func TestSessionConfig_WithExistingPreToolUseHook_PreservesCallerHook(t *testing.T) {
	expected := &copilot.PreToolUseHookOutput{PermissionDecision: "allow"}
	source := &copilot.SessionConfig{
		Hooks: &copilot.SessionHooks{
			OnPreToolUse: func(copilot.PreToolUseHookInput, copilot.HookInvocation) (*copilot.PreToolUseHookOutput, error) {
				return expected, nil
			},
		},
	}
	p := &provider{cfg: AgentConfig{SessionConfig: source}}

	cfg := p.sessionConfig(true, nil, []agent.Option{agent.WithTool(tool.ApprovalRequiredFunc(testFuncTool(t, "dangerous")))})

	if cfg.Hooks == nil || cfg.Hooks.OnPreToolUse == nil {
		t.Fatal("OnPreToolUse hook is nil")
	}
	got, err := cfg.Hooks.OnPreToolUse(copilot.PreToolUseHookInput{ToolName: "dangerous"}, copilot.HookInvocation{})
	if err != nil {
		t.Fatalf("OnPreToolUse: %v", err)
	}
	if got != expected {
		t.Fatalf("permission decision = %#v, want %#v", got, expected)
	}
}

func TestSessionConfig_WithExistingPreToolUseHookAndApprovalTools_LogsWarning(t *testing.T) {
	var logs bytes.Buffer
	defaultLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() {
		slog.SetDefault(defaultLogger)
	})

	expected := &copilot.PreToolUseHookOutput{PermissionDecision: "allow"}
	source := &copilot.SessionConfig{
		Hooks: &copilot.SessionHooks{
			OnPreToolUse: func(copilot.PreToolUseHookInput, copilot.HookInvocation) (*copilot.PreToolUseHookOutput, error) {
				return expected, nil
			},
		},
	}
	p := &provider{cfg: AgentConfig{SessionConfig: source}}

	cfg := p.sessionConfig(true, nil, []agent.Option{
		agent.WithTool(tool.ApprovalRequiredFunc(testFuncTool(t, "dangerous-a"))),
		agent.WithTool(tool.ApprovalRequiredFunc(testFuncTool(t, "dangerous-b"))),
	})

	logOutput := logs.String()
	if !strings.Contains(logOutput, "not be automatically gated") {
		t.Fatalf("expected warning log for skipped approval gating, got %q", logOutput)
	}
	if !strings.Contains(logOutput, "approvalRequiredToolCount=2") {
		t.Fatalf("expected tool count in warning log, got %q", logOutput)
	}
	if !strings.Contains(logOutput, "dangerous-a, dangerous-b") {
		t.Fatalf("expected tool names in warning log, got %q", logOutput)
	}
	if strings.Count(strings.TrimSpace(logOutput), "\n") != 0 {
		t.Fatalf("expected one warning, got %q", logOutput)
	}
	decision, err := cfg.Hooks.OnPreToolUse(copilot.PreToolUseHookInput{ToolName: "dangerous-a"}, copilot.HookInvocation{})
	if err != nil || decision != expected {
		t.Fatalf("caller hook decision = %#v, %v; want original output", decision, err)
	}
}

func TestSessionConfigApprovalToolDoesNotMutateCallerHooks(t *testing.T) {
	hooks := &copilot.SessionHooks{}
	source := &copilot.SessionConfig{Hooks: hooks}
	p := &provider{cfg: AgentConfig{SessionConfig: source}}
	_ = p.sessionConfig(true, nil, []agent.Option{
		agent.WithTool(tool.ApprovalRequiredFunc(testFuncTool(t, "ApprovalRequiredOperation"))),
	})
	if hooks.OnPreToolUse != nil || source.Hooks != hooks {
		t.Fatal("caller-owned hooks were mutated")
	}
}

func TestSessionConfigPlainToolsDoNotInstallApprovalHook(t *testing.T) {
	p := &provider{}
	config := p.sessionConfig(true, nil, []agent.Option{agent.WithTool(testFuncTool(t, "PlainOperation"))})
	if config.Hooks != nil && config.Hooks.OnPreToolUse != nil {
		t.Fatal("plain tool installed an approval hook")
	}
}

func TestSessionConfigUserHookWithoutApprovalToolsDoesNotWarn(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	source := &copilot.SessionConfig{Hooks: &copilot.SessionHooks{
		OnPreToolUse: func(copilot.PreToolUseHookInput, copilot.HookInvocation) (*copilot.PreToolUseHookOutput, error) {
			return nil, nil
		},
	}}
	p := &provider{cfg: AgentConfig{SessionConfig: source}}
	_ = p.sessionConfig(true, nil, []agent.Option{agent.WithTool(testFuncTool(t, "PlainOperation"))})
	if logs.Len() != 0 {
		t.Fatalf("unexpected warning: %s", logs.String())
	}
}

func TestCopyResumeSessionConfigNullSourceReturnsDefaults(t *testing.T) {
	got := copyResumeSessionConfig(nil)
	want := copilot.ResumeSessionConfig{Streaming: new(true)}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("default resume config = %#v, want %#v", got, want)
	}
}

func TestCopySessionConfigPreservesConfiguredProperties(t *testing.T) {
	source := configuredCopilotSession()
	got := copySessionConfig(source)
	assertCopiedCopilotProperties(t, got, source)
	if got.Streaming == nil || !*got.Streaming {
		t.Fatal("unset streaming did not default to true")
	}
}

func TestCopyResumeSessionConfigPreservesConfiguredProperties(t *testing.T) {
	source := configuredCopilotSession()
	got := copyResumeSessionConfig(source)
	assertCopiedCopilotProperties(t, got, source)
	source.MCPServers["identity-probe"] = copilot.MCPStdioServerConfig{Command: "probe"}
	if _, ok := got.MCPServers["identity-probe"]; !ok {
		t.Fatal("MCP server map identity was not preserved")
	}
	if got.ReasoningSummary != copilot.ReasoningSummaryDetailed || got.ContextTier != copilot.ContextTierLongContext {
		t.Fatalf("reasoning summary/context tier = %q / %q", got.ReasoningSummary, got.ContextTier)
	}
	if got.Streaming == nil || !*got.Streaming {
		t.Fatal("unset streaming did not default to true")
	}
}

func TestCopySessionConfigPreservesDisabledStreaming(t *testing.T) {
	got := copySessionConfig(&copilot.SessionConfig{Streaming: new(false), Model: "gpt-4o"})
	if got.Streaming == nil || *got.Streaming {
		t.Fatal("explicitly disabled streaming was not preserved")
	}
}

func TestCopySessionConfigDefaultsUnsetStreaming(t *testing.T) {
	got := copySessionConfig(&copilot.SessionConfig{Model: "gpt-4o"})
	if got.Streaming == nil || !*got.Streaming {
		t.Fatal("unset streaming did not default to true")
	}
}

func TestCopyResumeSessionConfigPreservesDisabledStreaming(t *testing.T) {
	got := copyResumeSessionConfig(&copilot.SessionConfig{Streaming: new(false), Model: "gpt-4o"})
	if got.Streaming == nil || *got.Streaming {
		t.Fatal("explicitly disabled streaming was not preserved")
	}
}

func TestCopyResumeSessionConfigDefaultsUnsetStreaming(t *testing.T) {
	got := copyResumeSessionConfig(&copilot.SessionConfig{Model: "gpt-4o"})
	if got.Streaming == nil || !*got.Streaming {
		t.Fatal("unset streaming did not default to true")
	}
}

func configuredCopilotSession() *copilot.SessionConfig {
	return &copilot.SessionConfig{
		Model: "gpt-4o", ReasoningEffort: "high",
		ReasoningSummary: copilot.ReasoningSummaryDetailed, ContextTier: copilot.ContextTierLongContext,
		Tools:            []copilot.Tool{{Name: "TestFunc", Description: "Test function"}},
		SystemMessage:    &copilot.SystemMessageConfig{Mode: "append", Content: "Be helpful"},
		AvailableTools:   []string{"tool1", "tool2"},
		ExcludedTools:    []string{"tool3"},
		WorkingDirectory: "/workspace", ConfigDirectory: "/config",
		Hooks: &copilot.SessionHooks{}, InfiniteSessions: &copilot.InfiniteSessionConfig{},
		OnPermissionRequest: copilot.PermissionHandler.ApproveAll,
		OnUserInputRequest: func(copilot.UserInputRequest, copilot.UserInputInvocation) (copilot.UserInputResponse, error) {
			return copilot.UserInputResponse{Answer: "input"}, nil
		},
		MCPServers:     map[string]copilot.MCPServerConfig{"server1": copilot.MCPStdioServerConfig{}},
		DisabledSkills: []string{"skill1"},
	}
}

func assertCopiedCopilotProperties(t *testing.T, got any, source *copilot.SessionConfig) {
	t.Helper()
	actual, original := reflect.ValueOf(got), reflect.ValueOf(source).Elem()
	for _, name := range []string{
		"Model", "ReasoningEffort", "Tools", "SystemMessage", "AvailableTools", "ExcludedTools",
		"WorkingDirectory", "ConfigDirectory", "Hooks", "InfiniteSessions",
		"OnPermissionRequest", "OnUserInputRequest", "MCPServers", "DisabledSkills",
	} {
		a, b := actual.FieldByName(name), original.FieldByName(name)
		if a.Kind() == reflect.Func || a.Kind() == reflect.Pointer {
			if a.Pointer() != b.Pointer() {
				t.Errorf("%s was not preserved", name)
			}
		} else if !reflect.DeepEqual(a.Interface(), b.Interface()) {
			t.Errorf("%s = %#v, want %#v", name, a.Interface(), b.Interface())
		}
	}
}

func TestResumeSessionConfig_WithApprovalRequiredTool_InstallsAskPreToolUseHook(t *testing.T) {
	p := &provider{}

	cfg := p.resumeSessionConfig(true, nil, []agent.Option{
		agent.WithTool(tool.ApprovalRequiredFunc(testFuncTool(t, "dangerous"))),
	})

	if cfg.Hooks == nil || cfg.Hooks.OnPreToolUse == nil {
		t.Fatal("OnPreToolUse hook was not installed")
	}
	decision, err := cfg.Hooks.OnPreToolUse(copilot.PreToolUseHookInput{ToolName: "dangerous"}, copilot.HookInvocation{})
	if err != nil {
		t.Fatalf("OnPreToolUse: %v", err)
	}
	if decision == nil || decision.PermissionDecision != "ask" {
		t.Fatalf("dangerous permission decision = %#v, want ask", decision)
	}
}

func TestCopyResumeSessionConfig_CopiesRecentSDKFields(t *testing.T) {
	githubMCPToolConfig := &copilot.GitHubMCPToolConfig{}
	managedSettings := &copilot.ManagedSettings{}
	source := &copilot.SessionConfig{
		AdditionalDirectories:    []string{"/shared"},
		EnableFileChangeTracking: new(true),
		EnableExperimentalMode:   new(true),
		DisabledMCPServers:       []string{"legacy"},
		GitHubMCPToolConfig:      githubMCPToolConfig,
		ManagedSettings:          managedSettings,
		ReasoningEffort:          "high",
		ReasoningSummary:         copilot.ReasoningSummaryDetailed,
	}

	got := copyResumeSessionConfig(source)

	if !slices.Equal(got.AdditionalDirectories, source.AdditionalDirectories) {
		t.Errorf("AdditionalDirectories = %v, want %v", got.AdditionalDirectories, source.AdditionalDirectories)
	}
	if got.EnableFileChangeTracking != source.EnableFileChangeTracking {
		t.Error("EnableFileChangeTracking was not preserved")
	}
	if got.EnableExperimentalMode != source.EnableExperimentalMode {
		t.Error("EnableExperimentalMode was not preserved")
	}
	if !slices.Equal(got.DisabledMCPServers, source.DisabledMCPServers) {
		t.Errorf("DisabledMCPServers = %v, want %v", got.DisabledMCPServers, source.DisabledMCPServers)
	}
	if got.GitHubMCPToolConfig != githubMCPToolConfig {
		t.Error("GitHubMCPToolConfig was not preserved")
	}
	if got.ManagedSettings != managedSettings {
		t.Error("ManagedSettings was not preserved")
	}
	if got.ReasoningEffort != "high" {
		t.Errorf("ReasoningEffort = %q, want %q", got.ReasoningEffort, "high")
	}
	if got.ReasoningSummary != copilot.ReasoningSummaryDetailed {
		t.Errorf("ReasoningSummary = %q, want %q", got.ReasoningSummary, copilot.ReasoningSummaryDetailed)
	}
}

func testFuncTool(t *testing.T, name string) tool.FuncTool {
	t.Helper()
	return functool.MustNew(
		functool.Config{Name: name, Description: name + " description"},
		func(context.Context, struct{}) (string, error) { return "ok", nil },
	)
}
