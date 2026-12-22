// Copyright (c) Microsoft. All rights reserved.

package agent_test

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"slices"
	"strings"
	"testing"

	"github.com/microsoft/agent-framework-go/agent"
	"github.com/microsoft/agent-framework-go/message"
	"github.com/microsoft/agent-framework-go/tool"
	"github.com/microsoft/agent-framework-go/tool/functool"
)

type multiScopeTrace struct {
	trace *[]string
	name  string
}

func (m multiScopeTrace) Hooks() agent.Hooks {
	*m.trace = append(*m.trace, m.name+"-hooks")
	return agent.Hooks{
		Agent:    anonymousMiddlewareTrace(m.trace, m.name+"-agent"),
		Provider: anonymousMiddlewareTrace(m.trace, m.name+"-model"),
		Function: executionPortTraceMiddleware(m.trace, m.name+"-fn-Pre", m.name+"-fn-Post").Function,
	}
}

type callHooksOnly struct{ agent.Middleware }

func (m callHooksOnly) Hooks() agent.Hooks {
	hooks := m.Middleware.Hooks()
	hooks.Agent = nil
	return hooks
}

func TestCallMiddleware_ForwardedProviderOptionsDoNotReinstall(t *testing.T) {
	var trace []string
	fn := functool.MustNew(functool.Config{Name: "lookup"}, func(context.Context, struct{}) (string, error) {
		trace = append(trace, "tool")
		return "found", nil
	})
	innerHook := agent.Hooks{Function: func(next func(context.Context) (any, error), ctx context.Context, in *agent.FunctionInvocationContext) (any, error) {
		if in.Function != fn {
			t.Error("inner middleware did not receive the original tool")
		}
		trace = append(trace, "inner-fn-Pre")
		result, err := next(ctx)
		trace = append(trace, "inner-fn-Post")
		return result, err
	}}
	inner := agent.New(agent.ProviderConfig{
		Run: func(ctx context.Context, _ []*message.Message, opts ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
			return func(yield func(*agent.ResponseUpdate, error) bool) {
				tl, _ := agent.GetOption(opts, agent.WithTool)
				call := agent.FunctionInvocationContext{Function: tl.(tool.FuncTool), Arguments: "{}"}
				result, err := call.Invoke(ctx, opts)
				if err != nil {
					yield(nil, err)
					return
				}
				yield(&agent.ResponseUpdate{Contents: message.NewText(result.(string)).Contents}, nil)
			}
		},
	}, agent.Config{
		Tools:       []tool.Tool{fn},
		Middlewares: []agent.Middleware{innerHook},
	})
	outer := agent.New(agent.ProviderConfig{Run: func(ctx context.Context, msgs []*message.Message, opts ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		return iter.Seq2[*agent.ResponseUpdate, error](inner.Run(ctx, msgs, opts...))
	}}, agent.Config{})
	run := anonymousMiddlewareTrace(&trace, "agent")
	calls := callHooksOnly{multiScopeTrace{trace: &trace, name: "outer"}}
	_, err := outer.RunText(t.Context(), "lookup", agent.WithMiddleware(agent.Hooks{Agent: run}), agent.WithMiddleware(calls)).Collect()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"outer-hooks", "agent-Pre", "outer-model-Pre", "inner-fn-Pre", "outer-fn-Pre", "tool", "outer-fn-Post", "inner-fn-Post", "outer-model-Post", "agent-Post"}
	if !slices.Equal(trace, want) {
		t.Fatalf("middleware order = %q, want %q", trace, want)
	}
}

func TestWithMiddleware_RejectsAgentMiddlewareFromContextProvider(t *testing.T) {
	var trace []string
	p := agent.NewContextProvider(agent.ContextProviderConfig{
		SourceID: "late",
		Provide: func(context.Context, agent.InvokingContext) ([]*message.Message, []agent.Option, error) {
			return nil, []agent.Option{agent.WithMiddleware(multiScopeTrace{trace: &trace, name: "late"})}, nil
		},
	})
	a := agent.New(agent.ProviderConfig{Run: failRunFunc(errors.New("unexpected provider call"))}, agent.Config{ContextProviders: []agent.ContextProvider{p}})
	if _, err := a.RunText(t.Context(), "hello").Collect(); err == nil || !strings.Contains(err.Error(), "agent middleware cannot be added") {
		t.Fatalf("RunText error = %v, want late agent middleware error", err)
	}
}

func TestFunctionInvocationContext_InvokeToolOptions(t *testing.T) {
	for _, withMiddleware := range []bool{false, true} {
		t.Run(fmt.Sprintf("middleware=%t", withMiddleware), func(t *testing.T) {
			fn := functool.MustNew(functool.Config{Name: "lookup"}, func(context.Context, struct{}) (string, error) {
				return "found", nil
			})
			hosted := stubTool{name: "hosted"}
			schemaOnly := struct{ tool.SchemaTool }{fn}
			options := []agent.Option{
				agent.WithInstructions("first"), agent.WithTool(fn), agent.WithTool(hosted),
				agent.WithTool(nil), agent.WithTool(schemaOnly), agent.WithInstructions("last"),
			}
			cfg := agent.Config{}
			if withMiddleware {
				cfg.Middlewares = []agent.Middleware{agent.Hooks{Function: func(next func(context.Context) (any, error), ctx context.Context, invocation *agent.FunctionInvocationContext) (any, error) {
					result, err := next(ctx)
					if err != nil {
						return nil, err
					}
					return "wrapped " + result.(string), nil
				}}}
			}
			run := func(ctx context.Context, _ []*message.Message, opts ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
				return func(yield func(*agent.ResponseUpdate, error) bool) {
					tools := slices.Collect(agent.AllOptions(opts, agent.WithTool))
					if !slices.Equal(tools, []tool.Tool{fn, hosted, schemaOnly}) {
						t.Fatalf("provider did not receive the original tools in order: %v", tools)
					}
					if got := slices.Collect(agent.AllOptions(opts, agent.WithInstructions)); !slices.Equal(got, []string{"first", "last"}) {
						t.Errorf("instructions = %v, want [first last]", got)
					}
					var empty agent.FunctionInvocationContext
					if _, err := empty.Invoke(ctx, opts); err == nil {
						t.Error("invoking a nil tool did not return an error")
					}
					call := agent.FunctionInvocationContext{Function: tools[0].(tool.FuncTool), Arguments: "{}"}
					result, err := call.Invoke(ctx, opts)
					if err != nil {
						yield(nil, err)
						return
					}
					yield(&agent.ResponseUpdate{Contents: []message.Content{&message.TextContent{Text: result.(string)}}}, nil)
				}
			}
			a := agent.New(agent.ProviderConfig{Run: run}, cfg)
			response, err := a.RunText(t.Context(), "lookup", options...).Collect()
			if err != nil {
				t.Fatal(err)
			}
			want := "found"
			if withMiddleware {
				want = "wrapped found"
			}
			if response.String() != want {
				t.Errorf("response = %q, want %q", response.String(), want)
			}
			if got := slices.Collect(agent.AllOptions(options, agent.WithTool)); !slices.Equal(got, []tool.Tool{fn, hosted, schemaOnly}) {
				t.Error("caller tools changed")
			}
		})
	}
}

func TestFunctionInvocationContext_Invoke(t *testing.T) {
	toolFailure := errors.New("tool failed")
	for _, source := range []string{"configured", "run option", "context provider", "provider middleware"} {
		for _, tc := range []struct {
			name     string
			block    bool
			approval bool
			toolErr  error
		}{
			{name: "composition"},
			{name: "short circuit", block: true},
			{name: "error propagation", toolErr: toolFailure},
			{name: "approval required", approval: true},
		} {
			t.Run(source+"/"+tc.name, func(t *testing.T) {
				type traceKey struct{}
				type middlewareKey struct{}
				var order []string
				var callID string
				fn := functool.MustNew(functool.Config{Name: "lookup", Description: "Look up a value"}, func(ctx context.Context, args struct {
					Value string `json:"value"`
				},
				) (string, error) {
					order = append(order, "tool")
					if args.Value != "changed" || ctx.Value(middlewareKey{}) != callID {
						t.Error("tool did not receive the middleware's arguments and context")
					}
					return args.Value, tc.toolErr
				})
				if tc.approval {
					fn = tool.ApprovalRequiredFunc(fn)
				}
				first := agent.Hooks{Function: func(next func(context.Context) (any, error), ctx context.Context, invocation *agent.FunctionInvocationContext) (any, error) {
					order = append(order, "first before")
					if invocation.Function != fn || invocation.CallID != callID || invocation.Arguments != `{"value":"original"}` {
						t.Errorf("unexpected invocation: %#v", invocation)
					}
					if ctx.Value(traceKey{}) != "trace" {
						t.Error("middleware lost the provider's context")
					}
					if tc.block {
						return "blocked", nil
					}
					invocation.Arguments = `{"value":"changed"}`
					result, err := next(context.WithValue(ctx, middlewareKey{}, invocation.CallID))
					order = append(order, "first after")
					if err != nil {
						return nil, err
					}
					return "wrapped " + result.(string), nil
				}}

				second := agent.Hooks{Function: func(next func(context.Context) (any, error), ctx context.Context, invocation *agent.FunctionInvocationContext) (any, error) {
					order = append(order, "second before")
					result, err := next(ctx)
					order = append(order, "second after")
					return result, err
				}}

				toolOptions := []agent.Option{agent.WithTool(fn)}
				cfg := agent.Config{Middlewares: []agent.Middleware{first, nil, second}}
				var runOptions []agent.Option
				switch source {
				case "configured":
					cfg.Tools = []tool.Tool{fn}
				case "run option":
					runOptions = toolOptions
				case "context provider":
					cfg.ContextProviders = []agent.ContextProvider{agent.NewContextProvider(agent.ContextProviderConfig{
						SourceID: "tools",
						Provide: func(context.Context, agent.InvokingContext) ([]*message.Message, []agent.Option, error) {
							return nil, toolOptions, nil
						},
					})}
				case "provider middleware":
					cfg.Middlewares = append(cfg.Middlewares, agent.Hooks{Provider: func(next agent.RunFunc, ctx context.Context, messages []*message.Message, options ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
						return next(ctx, messages, append(slices.Clone(options), toolOptions...)...)
					}})
				}
				run := func(ctx context.Context, _ []*message.Message, options ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
					return func(yield func(*agent.ResponseUpdate, error) bool) {
						var function tool.FuncTool
						for tl := range agent.AllOptions(options, agent.WithTool) {
							function, _ = tl.(tool.FuncTool)
						}
						if function == nil {
							t.Fatal("provider did not receive the function tool")
						}
						if function != fn {
							t.Error("provider did not receive the original tool")
						}
						approval, ok := function.(tool.ApprovalRequiredTool)
						if got := ok && approval.ApprovalRequired(); got != tc.approval {
							t.Errorf("ApprovalRequired() = %v, want %v", got, tc.approval)
						}
						if len(order) != 0 {
							t.Fatal("middleware ran before the tool was invoked")
						}
						call := agent.FunctionInvocationContext{Function: function, CallID: callID, Arguments: `{"value":"original"}`}
						result, err := call.Invoke(ctx, options)
						if err != nil {
							yield(nil, err)
							return
						}
						yield(&agent.ResponseUpdate{
							Role:     message.RoleAssistant,
							Contents: []message.Content{&message.TextContent{Text: result.(string)}},
						}, nil)
					}
				}
				a := agent.New(agent.ProviderConfig{Run: run}, cfg)
				ctx := context.WithValue(t.Context(), traceKey{}, "trace")
				for _, id := range []string{"call-1", ""} {
					callID = id
					order = nil
					response, err := a.RunText(ctx, "lookup", runOptions...).Collect()
					if !errors.Is(err, tc.toolErr) {
						t.Fatalf("RunText() error = %v, want %v", err, tc.toolErr)
					}
					wantOrder := []string{"first before", "second before", "tool", "second after", "first after"}
					wantResult := "wrapped changed"
					if tc.block {
						wantOrder = []string{"first before"}
						wantResult = "blocked"
					}
					if !slices.Equal(order, wantOrder) {
						t.Errorf("callback order = %v, want %v", order, wantOrder)
					}
					if err == nil && response.String() != wantResult {
						t.Errorf("response = %q, want %q", response.String(), wantResult)
					}
				}
				if original, _ := agent.GetOption(toolOptions, agent.WithTool); original != fn {
					t.Error("wrapping mutated the caller's options")
				}
			})
		}
	}
}

func TestFunctionInvocationContext_InvokeInsideProviderMiddleware(t *testing.T) {
	var executionOrder []string
	fn := functool.MustNew(functool.Config{Name: "lookup"}, func(context.Context, struct{}) (string, error) {
		executionOrder = append(executionOrder, "tool")
		return "found", nil
	})
	functionMiddleware := agent.Hooks{Function: func(next func(context.Context) (any, error), ctx context.Context, invocation *agent.FunctionInvocationContext) (any, error) {
		executionOrder = append(executionOrder, "function before")
		if invocation.Function != fn {
			t.Error("middleware did not receive the original tool")
		}
		result, err := next(ctx)
		executionOrder = append(executionOrder, "function after")
		if err != nil {
			return nil, err
		}
		return "wrapped " + result.(string), nil
	}}

	providerMiddleware := agent.Hooks{Provider: func(next agent.RunFunc, ctx context.Context, messages []*message.Message, options ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		return func(yield func(*agent.ResponseUpdate, error) bool) {
			executionOrder = append(executionOrder, "run before")
			for range 2 {
				original, _ := agent.GetOption(options, agent.WithTool)
				if original != fn {
					t.Fatal("provider middleware did not receive the original tool")
				}
				for update, err := range next(ctx, messages, options...) {
					if !yield(update, err) {
						return
					}
				}
				if original, _ := agent.GetOption(options, agent.WithTool); original != fn {
					t.Fatal("wrapping mutated provider middleware's options")
				}
			}
			executionOrder = append(executionOrder, "run after")
		}
	}}

	run := func(ctx context.Context, _ []*message.Message, options ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		return func(yield func(*agent.ResponseUpdate, error) bool) {
			tl, _ := agent.GetOption(options, agent.WithTool)
			call := agent.FunctionInvocationContext{Function: tl.(tool.FuncTool), Arguments: "{}"}
			result, err := call.Invoke(ctx, options)
			if err != nil {
				yield(nil, err)
				return
			}
			yield(&agent.ResponseUpdate{Contents: []message.Content{&message.TextContent{Text: result.(string)}}}, nil)
		}
	}
	a := agent.New(agent.ProviderConfig{Run: run},
		agent.Config{Tools: []tool.Tool{fn}, Middlewares: []agent.Middleware{providerMiddleware, functionMiddleware}})
	var results []string
	perRun := agent.WithMiddleware(executionPortTraceMiddleware(&executionOrder, "per-run before", "per-run after"))
	for update, err := range a.RunText(t.Context(), "lookup", perRun) {
		if err != nil {
			t.Fatal(err)
		}
		results = append(results, update.String())
	}
	if !slices.Equal(results, []string{"wrapped found", "wrapped found"}) {
		t.Errorf("results = %v, want [wrapped found wrapped found]", results)
	}
	wantOrder := []string{
		"run before",
		"function before", "per-run before", "tool", "per-run after", "function after",
		"function before", "per-run before", "tool", "per-run after", "function after",
		"run after",
	}
	if !slices.Equal(executionOrder, wantOrder) {
		t.Errorf("execution order = %v, want %v", executionOrder, wantOrder)
	}
}

func TestFunctionInvocationContext_InvokeReplacement(t *testing.T) {
	var order []string
	var call agent.FunctionInvocationContext
	original := functool.MustNew(functool.Config{Name: "lookup"}, func(context.Context, struct{}) (string, error) {
		order = append(order, "original")
		t.Fatal("original tool invoked after middleware replaced it")
		return "", nil
	})
	replacement := functool.MustNew(functool.Config{Name: "lookup"}, func(context.Context, struct{}) (string, error) {
		order = append(order, "replacement")
		return "replacement", nil
	})
	first := agent.Hooks{Function: func(next func(context.Context) (any, error), ctx context.Context, invocation *agent.FunctionInvocationContext) (any, error) {
		order = append(order, "first before")
		if invocation != &call {
			t.Fatal("middleware did not receive the caller's invocation")
		}
		if invocation.Function != original {
			t.Errorf("middleware received %v, want original function", invocation.Function)
		}
		invocation.Function = replacement
		result, err := next(ctx)
		order = append(order, "first after")
		if invocation.Function != replacement {
			t.Errorf("function restored before middleware returned: got %v, want replacement", invocation.Function)
		}
		if err != nil {
			return nil, err
		}
		invocation.Terminate = true
		return "wrapped " + result.(string), nil
	}}

	second := agent.Hooks{Function: func(next func(context.Context) (any, error), ctx context.Context, invocation *agent.FunctionInvocationContext) (any, error) {
		order = append(order, "second before")
		if invocation != &call || invocation.Function != replacement {
			t.Fatal("later middleware did not receive the same invocation with its replacement")
		}
		return next(ctx)
	}}

	run := func(ctx context.Context, _ []*message.Message, options ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		return func(yield func(*agent.ResponseUpdate, error) bool) {
			tl, _ := agent.GetOption(options, agent.WithTool)
			call = agent.FunctionInvocationContext{Function: tl.(tool.FuncTool), Arguments: "{}"}
			result, err := call.Invoke(ctx, options)
			if err != nil {
				yield(nil, err)
				return
			}
			yield(&agent.ResponseUpdate{Contents: []message.Content{&message.TextContent{Text: result.(string)}}}, nil)
		}
	}
	a := agent.New(agent.ProviderConfig{Run: run}, agent.Config{
		Tools:       []tool.Tool{original},
		Middlewares: []agent.Middleware{first, second},
	})
	response, err := a.RunText(t.Context(), "lookup").Collect()
	if err != nil {
		t.Fatal(err)
	}
	if response.String() != "wrapped replacement" {
		t.Errorf("response = %q, want %q", response.String(), "wrapped replacement")
	}
	if call.Function != original {
		t.Errorf("function was not restored after middleware returned: %v", call.Function)
	}
	if !call.Terminate {
		t.Error("caller did not see the middleware's termination request")
	}
	if want := []string{"first before", "second before", "replacement", "first after"}; !slices.Equal(order, want) {
		t.Errorf("order = %v, want %v", order, want)
	}
}

func TestFunctionInvocationContext_InvokePreservesContext(t *testing.T) {
	type contextKey struct{}
	parent, cancel := context.WithCancel(context.WithValue(t.Context(), contextKey{}, "value"))
	defer cancel()
	fn := functool.MustNew(functool.Config{Name: "lookup"}, func(ctx context.Context, _ struct{}) (string, error) {
		if ctx.Value(contextKey{}) != "value" || ctx.Done() != parent.Done() {
			t.Error("tool lost the caller's context")
		}
		cancel()
		return "", ctx.Err()
	})
	call := agent.FunctionInvocationContext{Function: fn, CallID: "call-1", Arguments: `{}`}
	if _, err := call.Invoke(parent, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("Invoke error = %v, want context.Canceled", err)
	}
}
