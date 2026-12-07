// Copyright (c) Microsoft. All rights reserved.

package agent

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"slices"

	"github.com/microsoft/agent-framework-go/internal/agentopts"
	"github.com/microsoft/agent-framework-go/message"
	"github.com/microsoft/agent-framework-go/tool"
)

// SourceTypeMiddleware represents a message that originated from a middleware component.
const SourceTypeMiddleware message.SourceType = "middleware"

// Middleware provides hooks for one or more stages of an agent run.
// Register it in [Config.Middlewares] or with [WithMiddleware].
type Middleware interface {
	// Hooks returns the callbacks to install for this registration.
	Hooks() Hooks
}

// Hooks is a [Middleware] that can be registered directly.
// Nil hooks are ignored; the zero value wraps nothing.
type Hooks struct {
	// Agent wraps the entire run, before history and context providers.
	Agent RunHook
	// Provider wraps each call the agent makes to the provider.
	// With automatic tool invocation, it can omit function declarations or
	// add hosted tools, but it cannot add or replace a function declaration.
	Provider RunHook
	// Function wraps the execution of a local function tool.
	Function FunctionHook
}

// Hooks returns h.
func (h Hooks) Hooks() Hooks { return h }

// CallMiddleware holds the hooks a [MiddlewareContextProvider] can contribute
// after the agent run has started. Nil hooks are ignored.
type CallMiddleware struct {
	Provider RunHook
	Function FunctionHook
}

// Hooks returns the provider and function hooks.
func (h CallMiddleware) Hooks() Hooks {
	return Hooks{Provider: h.Provider, Function: h.Function}
}

type middlewareSet struct {
	agent    []RunHook
	provider []RunHook
	function []FunctionHook
}

func (m *middlewareSet) add(h Hooks) {
	if h.Agent != nil {
		m.agent = append(m.agent, h.Agent)
	}
	if h.Provider != nil {
		m.provider = append(m.provider, checkedProviderHook(h.Provider))
	}
	if h.Function != nil {
		m.function = append(m.function, h.Function)
	}
}

// RunHook wraps an agent run or a provider call, depending on the field used
// in [Hooks].
// Input message and option slices, and existing messages, are read-only.
// Clone them before making changes. Messages added downstream without a source
// are marked with [SourceTypeMiddleware].
type RunHook func(next RunFunc, ctx context.Context, messages []*message.Message, options ...Option) iter.Seq2[*ResponseUpdate, error]

// FunctionInvocationContext describes a function invocation intercepted by middleware.
type FunctionInvocationContext struct {
	// Function is the tool selected for invocation.
	//
	// Middleware may replace it before calling next. Later middleware sees the
	// replacement. Function is restored when the middleware that changed it returns.
	// Replacing it does not retroactively change tool metadata or approval
	// handling that already happened before the invocation reached middleware.
	Function tool.FuncTool

	// CallID identifies the originating function call. Treat this field as read-only;
	// changing it does not change the ID used by the framework for its result.
	// It is empty when the provider supplied no ID.
	CallID string

	// Arguments contains raw JSON, matching [tool.FuncTool.Call]. Middleware
	// receives it before any validation or normalization performed by the
	// underlying tool.
	//
	// Middleware may replace it before calling next. To inspect or change
	// individual fields, decode the JSON and encode any changes back into Arguments.
	Arguments string

	// Terminate requests that the tool loop stop after this invocation.
	// Automatic tool execution returns the result without another provider
	// request. Remaining serial calls receive not-invoked results; concurrent
	// calls finish normally. Invocation errors still follow the configured
	// error handling. Providers with their own tool loops decide how to handle
	// this request.
	//
	// When continuing a service-managed conversation, pass the returned function
	// results into the later run; termination does not send them to the provider.
	Terminate bool
}

// Invoke calls the function with its raw arguments through the run's function
// middleware. Tool loops should create a fresh invocation for each call after
// any required approval, pass the options received by [ProviderConfig.Run],
// and check [FunctionInvocationContext.Terminate] even if the call fails.
// The tool and its middleware can use [SessionFromContext] to access the
// session supplied in opts. Without function middleware, Invoke calls
// [tool.FuncTool.Call] directly.
func (inv *FunctionInvocationContext) Invoke(ctx context.Context, opts []Option) (any, error) {
	if inv == nil || inv.Function == nil {
		return nil, errors.New("agent: cannot invoke a nil function tool")
	}
	session, _ := GetOption(opts, WithSession)
	ctx = context.WithValue(ctx, sessionKey{}, session)
	if invoke, ok := GetOption(opts, withFunctionInvoker); ok {
		return invoke(ctx, inv)
	}
	return inv.Function.Call(ctx, inv.Arguments)
}

// FunctionHook intercepts individual function calls.
// Call next(ctx) to continue with the same invocation, or return a result/error without
// calling next to replace the tool's behavior. Results and errors may also be
// inspected or replaced after next returns.
// Skipping next replaces only this invocation. Set
// [FunctionInvocationContext.Terminate] to also stop automatic tool execution.
//
// Register it in [Hooks.Function] or [CallMiddleware.Function].
// Callbacks apply when tools are executed, including tools supplied by context
// providers and additional tools configured on automatic tool execution.
// Approval requirements and tool schemas are preserved. Callbacks run only when
// the tool is invoked, including after approval, not when approval is requested.
//
// Multiple callbacks execute in registration order, with the first outermost.
// Each call gets its own FunctionInvocationContext; callbacks must synchronize
// shared application state if tools can execute concurrently.
//
// Providers that execute tools dispatch through [FunctionInvocationContext.Invoke].
type FunctionHook func(next func(context.Context) (any, error), ctx context.Context, invocation *FunctionInvocationContext) (any, error)

// Consume registrations at their installation boundary. Forwarding options to
// another agent must not install an active middleware a second time.
func takeMiddleware(options []Option, agentOnly bool) (middlewareSet, []Option) {
	var m middlewareSet
	var rest []Option
	for i, opt := range options {
		reg, ok := opt.(middlewareOpt)
		if !ok {
			if rest != nil {
				rest = append(rest, opt)
			}
			continue
		}
		if rest == nil {
			rest = make([]Option, 0, len(options))
			rest = append(rest, options[:i]...)
		}
		if reg.Middleware == nil {
			continue
		}
		hooks := reg.Hooks()
		if !agentOnly {
			m.add(hooks)
			continue
		}
		m.add(Hooks{Agent: hooks.Agent})
		// Forward only the uninstalled hooks, not the original middleware.
		hooks.Agent = nil
		if hooks.Provider != nil || hooks.Function != nil {
			rest = append(rest, WithMiddleware(hooks))
		}
	}
	if rest == nil {
		rest = options
	}
	return m, rest
}

// Provider and function hooks are already installed when a provider hook runs.
func checkedProviderHook(hook RunHook) RunHook {
	return func(next RunFunc, ctx context.Context, messages []*message.Message, incoming ...Option) iter.Seq2[*ResponseUpdate, error] {
		autocall := agentopts.ToolAutocallActive(ctx)
		checkedNext := func(ctx context.Context, messages []*message.Message, opts ...Option) iter.Seq2[*ResponseUpdate, error] {
			m, opts := takeMiddleware(opts, false)
			var err error
			if len(m.agent) != 0 || len(m.provider) != 0 || len(m.function) != 0 {
				err = errors.New("agent: cannot add middleware from a provider hook; register it at agent scope instead")
			} else if autocall {
				err = checkProviderTools(incoming, opts)
			}
			if err != nil {
				return func(yield func(*ResponseUpdate, error) bool) { yield(nil, err) }
			}
			// A hook may pass a different context to the next provider hook.
			return next(agentopts.WithToolAutocall(ctx, autocall), messages, opts...)
		}
		return hook(checkedNext, ctx, messages, incoming...)
	}
}

func checkProviderTools(incoming, outgoing []Option) error {
	registration := func(opt Option) (toolOpt, tool.SchemaTool) {
		reg, _ := opt.(toolOpt)
		fn, _ := reg.MAFValue().(tool.SchemaTool)
		return reg, fn
	}
	remaining := make(map[toolOpt]int)
	first := make(map[string]toolOpt)
	for _, opt := range slices.Backward(incoming) {
		if reg, fn := registration(opt); fn != nil {
			remaining[reg]++
			first[fn.Name()] = reg
		}
	}
	for _, opt := range outgoing {
		reg, fn := registration(opt)
		if fn == nil {
			continue
		}
		name := fn.Name()
		// Autocall selects the first registration for a name. Hiding it must
		// not promote a different implementation or approval policy.
		if want, ok := first[name]; remaining[reg] == 0 || (ok && want != reg) {
			return fmt.Errorf("agent: provider hook cannot add or replace function tool %q; register it at agent scope instead", name)
		}
		remaining[reg]--
		delete(first, name)
	}
	return nil
}

func (a *Agent) pipelineForRun(messages []*message.Message, options []Option) (RunFunc, []Option, error) {
	m, options := takeMiddleware(options, false)
	if len(m.agent) != 0 {
		return nil, nil, errors.New("agent: agent middleware cannot be added after the agent run has started")
	}
	run := a.providerCall
	if len(m.provider) > 0 {
		run = compileRunChain(a.provider.Run, m.provider)
		run = compileRunChain(run, a.middleware.provider)
	}
	if loop := a.provider.RunLoop; loop != nil {
		run = loop(withMiddlewareSource(run, messages))
		if run == nil {
			return nil, nil, errors.New("agent: RunLoop returned a nil run function")
		}
	}
	if structured := a.structuredOutput; structured != nil {
		run = middlewareRunner{middleware: structured.Run, next: run}.Run
	}
	functions := a.middleware.function
	if len(m.function) > 0 {
		functions = slices.Concat(functions, m.function)
	}
	if len(functions) > 0 {
		// If another agent forwarded its options, its hooks run inside this agent's.
		inherited, _ := GetOption(options, withFunctionInvoker)
		options = append(slices.Clone(options), compileFunctionChain(inherited, functions))
	}
	return run, options, nil
}

type functionInvoker func(context.Context, *FunctionInvocationContext) (any, error)

func (f functionInvoker) MAFValue() any            { return f }
func withFunctionInvoker(f functionInvoker) Option { return f }

func compileFunctionChain(next functionInvoker, middlewares []FunctionHook) functionInvoker {
	if next == nil {
		next = func(ctx context.Context, invocation *FunctionInvocationContext) (any, error) {
			return invocation.Function.Call(ctx, invocation.Arguments)
		}
	}
	for _, middleware := range slices.Backward(middlewares) {
		inner := next
		next = func(ctx context.Context, invocation *FunctionInvocationContext) (any, error) {
			original := invocation.Function
			defer func() { invocation.Function = original }()
			return middleware(func(ctx context.Context) (any, error) {
				if invocation.Function == nil {
					return nil, errors.New("agent: function invocation middleware called next with nil function")
				}
				return inner(ctx, invocation)
			}, ctx, invocation)
		}
	}
	return next
}

// compileRunChain applies the given middlewares around fn.
func compileRunChain(fn RunFunc, middlewares []RunHook) RunFunc {
	for _, mw := range slices.Backward(middlewares) {
		if mw == nil {
			continue
		}
		fn = middlewareRunner{
			middleware: mw,
			next:       fn,
		}.Run
	}
	return fn
}

type middlewareRunner struct {
	middleware RunHook
	next       RunFunc
}

func (mr middlewareRunner) Run(ctx context.Context, messages []*message.Message, opts ...Option) iter.Seq2[*ResponseUpdate, error] {
	return mr.middleware(withMiddlewareSource(mr.next, messages), ctx, messages, opts...)
}

func withMiddlewareSource(next RunFunc, messages []*message.Message) RunFunc {
	return func(ctx context.Context, outMessages []*message.Message, opts ...Option) iter.Seq2[*ResponseUpdate, error] {
		inputMessages := make(map[*message.Message]struct{}, len(messages))
		for _, msg := range messages {
			inputMessages[msg] = struct{}{}
		}
		var outMessagesCloned bool
		for i, msg := range outMessages {
			if _, ok := inputMessages[msg]; ok {
				continue
			}
			if msg == nil || msg.Source != (message.Source{}) {
				continue
			}
			if !outMessagesCloned {
				outMessages = slices.Clone(outMessages)
				outMessagesCloned = true
			}
			outMessages[i] = msg.WithSource(message.Source{Type: SourceTypeMiddleware})
		}
		return next(ctx, outMessages, opts...)
	}
}
