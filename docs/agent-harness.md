# Agent harness

The [harness package](../agent/harness/harness.go) configures an ordinary
provider-backed agent with Todo, agent modes, file memory, skills, approvals,
history, hosted web search, message injection, and tracing. It does not introduce
another agent type or tool-execution loop.

Use a normal provider constructor if you want to configure those components
individually. Use the harness when you want them assembled with the defaults below.

## Configure an agent

Pass harness options and common agent settings to `harness.AgentConfig`, then use
the result with the normal provider constructor. There is no separate harness
object to keep open or close. The following function accepts an existing OpenAI
client and makes one request:

```go
package example

import (
	"context"

	"github.com/microsoft/agent-framework-go/agent"
	"github.com/microsoft/agent-framework-go/agent/harness"
	"github.com/microsoft/agent-framework-go/provider/openaiprovider"
	"github.com/openai/openai-go/v3"
)

func ask(ctx context.Context, client openai.Client, model, prompt string) (string, error) {
	cfg, err := harness.AgentConfig(harness.Config{}, agent.Config{
		Name: "Assistant",
	})
	if err != nil {
		return "", err
	}
	a := openaiprovider.NewAgent(client, openaiprovider.AgentConfig{
		Config:             cfg,
		Model:              model,
		Instructions:       "Help with software engineering tasks.",
		DisableStoreOutput: true,
	})
	session, err := a.CreateSession(ctx)
	if err != nil {
		return "", err
	}
	response, err := a.RunText(ctx, prompt, agent.WithSession(session)).Collect()
	if err != nil {
		return "", err
	}
	return response.String(), nil
}
```

The same setup works through the Foundry model-deployment, Anthropic, and Gemini
constructors, which embed `agent.Config` in their configuration. The model must
support the requested tools. Hosted web search is service-specific; disable it
when the selected API or deployment does not support it.

The [Foundry example](../examples/02-agents/harness/step04_composite_harness/main.go)
also handles tool-approval requests and demonstrates memory isolation between
sessions. From the repository root, authenticate with `az login`, set
`FOUNDRY_PROJECT_ENDPOINT` and `FOUNDRY_MODEL`, and run:

```bash
go run ./examples/02-agents/harness/step04_composite_harness
```

## Defaults and overrides

All component-disable flags default to `false`.

| Component | Default | Override |
| --- | --- | --- |
| Harness instructions | `harness.DefaultInstructions`, before caller instructions | Set `harness.Config.Instructions`. Nil uses the default; an empty or whitespace-only value omits harness instructions. Provider instructions and `agent.WithInstructions` remain independent. |
| Todo | Session-backed Todo tools and instructions | Set `DisableTodo`. |
| Agent mode | Built-in plan/execute modes, initially plan | Set `AgentMode` to an `agentmode.Config`, or set `DisableAgentMode`. |
| File memory | Persistent files below `<working-directory>/agent-file-memory`, with a unique working folder per session | Set `WorkingDirectory` or `DisableFileMemory`. Session restoration retains its original working folder. |
| Skills | File-backed discovery from the working directory, excluding the reserved `agent-file-memory` subtree, with the existing approval requirements | Set `Skills` to `skills.ContextProviderOptions`, or set `DisableSkills`. Non-nil `Skills.Skills` or `Skills.Sources` replaces default file discovery, including an explicitly empty collection. Caller sources retain their own access policy. |
| Hosted web search | One default `hostedtool.WebSearch`, unless already supplied through `Tools` or `RunOptions` | Set `DisableWebSearch`. Existing caller tools and their settings are retained. |
| Tool-approval middleware | Standing approvals and auto-approval rules enabled | Set `ToolApproval` to `toolapproval.Config`, or set `DisableToolApproval`. Disabling this middleware does not remove approval requirements from tools. |
| History | In-memory history, persisted per model call | Supply `agent.Config.HistoryProvider`. The harness enables `RequirePerServiceCallHistoryPersistence`. |
| History conflicts | Warning and throwing disabled; the core agent's history-clearing default is unchanged | Explicit `WarnOnHistoryProviderConflict`, `ThrowOnHistoryProviderConflict`, and `ClearOnHistoryProviderConflict` settings are retained. |
| Message injection | `EnableMessageInjection` is `true` | Set it to `false` on the returned `agent.Config` to leave session messages queued. |
| Tracing | Agent, tool, and supported model-adapter spans using the global OpenTelemetry providers | Set `OpenTelemetry.SourceName`, set `OpenTelemetry.DisableModelTracing` for agent/tool-only tracing, or set `DisableOpenTelemetry` to omit harness tracing entirely. |

`WorkingDirectory` defaults to the current directory and is resolved when
`harness.AgentConfig` runs. Memory directories are created as needed. A session's
memory files remain on disk when its provider is cleaned up and can be reopened
at the same root. Different sessions receive different UUID folders. Do not
substitute user-controlled paths for the working directory
without applying your application's access policy.

Default skill discovery also denies direct resource access to the memory subtree,
including when the working-directory root contains a skill. Session memory must
not become a shared skill or resource after an agent is recreated.

File-backed skill scripts require a runner. The default harness discovers skills
but does not install a script runner. To enable script execution, pass a source
created with `fsskills.NewSourceOptions` and a `ScriptRunner` through
`Skills.Sources`. This follows the underlying skills provider's explicit runner
and approval contracts.

### Tool invocation stays with the provider

The normal model-provider constructors already install automatic tool invocation.
Do not add a second `toolautocall` middleware around the harness.

Use the provider configuration's `ToolAutoCall` field for an optional
[`toolautocall.Config`](../agent/harness/toolautocall/autocall.go):

- `MaximumIterationsPerRequest` defaults to 40 when nil. At a positive limit,
  the final provider request omits schema-tool declarations but preserves other
  tools and provider-specific options. An explicit zero disables automatic invocation.
- `DisableApprovalResponseBinding` defaults to `false`.
- `DisableApprovalNotRequiredFunctionBypassing` defaults to `false`.

The harness does not override those settings. Approval-required tools can still
pause a run when `DisableToolApproval` is true; the application must return the
approval response through the same session. The runnable example shows that flow.

Function-call updates are buffered until the provider response completes so
server-completed calls can be excluded from local execution and approval handling.
The default approval bypass preserves serial call order when combining hidden
safe calls with explicitly approved calls. Rejected calls produce a result telling
the model that the approver denied the operation and it must not be retried.

With approval bypassing enabled, safe calls returned alongside approval-required
calls are retained in the session for the next run. Stored automatic approvals
are rechecked against the current tools: a removed, declaration-only, or newly
approval-required tool is rejected rather than invoked. The stored batch is
consumed only after the provider loop completes successfully; errors,
cancellation, and early stream termination preserve it for retry.

Providers can advertise [`tool.SchemaTool`](../tool/tool.go) implementations
without a [`tool.FuncTool`](../tool/tool.go) implementation. Automatic invocation
returns these declaration-only calls to the application for execution.

Register function tools on the agent, in run options, or from an agent hook or
context provider. With automatic invocation enabled, a provider hook can omit
function declarations from a request or add hosted tools. Adding or replacing a
function declaration returns an error before the provider is called. This
includes advertising a function registered only in `AdditionalTools`. Omitting
a declaration does not prevent autocall from executing the function if the
provider requests it.

Function-invocation middleware can set
[`FunctionInvocationContext.Terminate`](../agent/middleware.go) to return tool
results without another provider request, including after approval. Remaining
serial calls receive not-invoked results; concurrent calls finish normally.
Invocation errors still follow the configured error handling. Providers that
manage tool execution themselves return a tool error if termination is requested.
When continuing service-managed history after termination, include the returned
tool-result messages in the later run: they have not yet been sent to the service.
Graceful termination counts as successful completion for retained approvals.

### Partial work and cancellation

Tool invocation does not roll back side effects. When request cancellation stops
a tool batch, automatic invocation yields the actual outcomes of completed calls
and failure results for calls that were not invoked, before returning the terminal
error. The original tool error is preserved when a tool fails during cancellation.
The same reporting applies when the consecutive-error limit stops a batch.
Retrying a retained automatic approval may repeat side effects of a tool that
completed before the failure; tool execution is not exactly-once.

With [`agent.Stream(false)`](../agent/options.go), updates remain buffered until
the tool loop stops, including when it fails. To inspect or checkpoint partial
work, consume the returned sequence directly or from middleware.
[`ResponseStream.Collect`](../agent/response.go) still returns no response on
error. Save completed tool exchanges before forwarding the terminal error.
Cancellation cleanup may need a bounded context that is independent of request
cancellation; do not use that context to continue tool execution.

For incremental tool-round updates with non-streaming model requests, compose
`toolautocall` with provider-boundary middleware that applies `agent.Stream(false)`
only to the individual model call, and run the outer loop with `agent.Stream(true)`.
Applying the non-streaming option outside the tool loop also enables buffering.
The normal non-streaming default is unchanged.

### Resuming a background response

Pass the last nonempty token unchanged to [`agent.WithContinuationToken`](../agent/options.go)
with no input messages. Poll for completion, or use [`agent.Stream(true)`](../agent/options.go)
to resume streaming.

A token resumes the operation, not the local transcript. If a stream delivers
`Hel` before it stops and the provider sends only `lo` on resume, the caller
and its history and context providers see `lo`, not `Hello`. If you need the
full turn, save the input and updates as they arrive. Some providers replay
earlier output on resume.

Persisted tokens from Go's previous transcript-wrapping format are not supported.

### Injected messages and external history

The harness enables message injection. For a plain agent, set
[`agent.Config.EnableMessageInjection`](../agent/agent.go) to `true`.
Queue a message with `session.EnqueueMessages(message.NewText("Use the updated address."))`.
Inside a function tool, use [`agent.SessionFromContext(ctx)`](../agent/session.go)
to get the current session instead of capturing one. `session.PendingMessages()`
returns a snapshot; undelivered messages survive session serialization.

Polling or resuming a response leaves queued messages for the next call that
accepts new input. Queuing a message does not interrupt the current call. If the
response requests tool execution or approval, the message waits so the tool
result goes first. Otherwise the agent makes a follow-up call in the same run.
Streaming yields updates from each call; non-streaming returns the final reply
with combined usage.

The harness also enables per-service-call history persistence. When configuring
an agent directly, enable `RequirePerServiceCallHistoryPersistence` to retain
injected messages and earlier replies across stateless model calls. The history
provider can use SQLite or another external store; in-memory history is not required.

Use [`agent.NewHistoryProvider`](../agent/history.go) with `Provide` returning
only stored history and `Store` saving the new request and response messages:

```go
cfg := agent.Config{
	HistoryProvider: agent.NewHistoryProvider(agent.HistoryProviderConfig{
		SourceID: "external-history",
		Provide:  loadHistory,
		Store:    storeMessages,
	}),
	EnableMessageInjection:                  true,
	RequirePerServiceCallHistoryPersistence: true,
}
```

Here, `loadHistory` and `storeMessages` are application-supplied storage callbacks.
The helper source-stamps loaded messages and excludes them from the default
stored request messages, avoiding duplicate history. Preserve typed message
content, for example by JSON-encoding complete `message.Message` values. Saving
only `Message.String()` loses images and other non-text content; enabling
per-call persistence cannot recover content discarded by the storage adapter.

### Provider-managed history

`AgentConfig` does not change provider request-storage settings. The usage example
sets `DisableStoreOutput: true` so OpenAI Responses uses local session history.
If the service manages history instead, the core agent's existing conflict and
continuation rules apply. Foundry server agents own their model and instruction
configuration; they are not equivalent to a locally composed model-client harness.

## Ordering and ownership

Call `AgentConfig` once on each unconfigured `agent.Config`. It preserves caller
identity, logger, function middleware, tools, history, and explicit conflict
settings. It does not mutate the caller's input slices.

`Config.Middlewares` and `agent.WithMiddleware` both accept `agent.Hooks`.
Choose the scope you need: `Agent` wraps the whole run, `Provider` wraps each
call the agent makes to the provider, and `Function` wraps execution of a local
function tool. A type can also implement `agent.Middleware` to supply its own hooks:

```go
func (t *Tracer) Hooks() agent.Hooks {
	return agent.Hooks{Provider: t.TraceProvider, Function: t.TraceTool}
}
```

Given a `*Tracer` and a logging function:

```go
cfg := agent.Config{Middlewares: []agent.Middleware{agent.Hooks{Agent: logRun}}}
a := agent.New(provider, cfg)
response, err := a.RunText(ctx, "Look it up", agent.WithMiddleware(tracer)).Collect()
```

Within each scope, earlier registrations wrap later ones: configured hooks run
outermost, followed by hooks from run options, then hooks from context providers.
Context providers in `Config.ContextProviders` can contribute provider and
function hooks on both new and resumed runs. If you use `ContextProviderMiddleware`
in `Hooks.Provider`, it can enrich requests and observe responses, but contributing
hooks there returns an error. In a function hook, call `next(ctx)` to continue
or return a result to handle the call yourself.

When migrating, wrap callbacks from `Config.FunctionMiddlewares` in
`agent.Hooks{Function: callback}`, change `next(ctx, invocation)` to `next(ctx)`,
and move them into `Config.Middlewares`.
For an existing agent-run method, use `agent.Hooks{Agent: logger.Run}`.

[`otelprovider.NewMiddleware`](../provider/otelprovider/otel.go) traces tools
through its `Function` hook, including tools executed by a provider such as
Copilot. Register it before a hook that can short-circuit if those calls should
also produce spans. In place of `toolautocall.Config.Tracer` or
`toolautocall.WithTracer`, register `agent.Hooks{Function: hooks.Function}`
for tool-only tracing, where `hooks` is the value returned by `otelprovider.NewMiddleware`.

- Caller agent middleware remains outermost. Harness usage tracking, approval,
  and tracing middleware run inside it.
- Built-in context providers run in Todo, mode, FileMemory, and skills order,
  followed by caller context providers.
- Context providers supply tools before the provider's tool-invocation
  middleware runs. History and message injection use the existing agent lifecycle.

File-memory handles are released through `runtime.AddCleanup` when their provider
and tools become unreachable. Cleanup is asynchronous and is not guaranteed to
run before program exit. `filememory.Provider.Close` is an optional optimization
for releasing a handle early after all runs and tool calls finish. It does not
delete memory files. Harness setup never closes caller-supplied components or
shuts down global telemetry providers. Cancellation or early stream termination
releases the active provider call, not the configured components.
Filesystem setup failures return an error. Invalid component configuration retains
the corresponding component constructor's panic contract.

## Tracing and usage tracking

Configure the global OpenTelemetry tracer and meter providers in the application.
The harness does not install exporters.

OpenAI Chat Completions/Responses, Foundry Responses, Anthropic, and Gemini emit
client spans with operation `chat`. A model span covers one adapter invocation,
including any SDK retries or remote server-side orchestration. Model and tool
spans are separate children of the agent span. Model spans include request and
response model identifiers, response IDs, reported usage, duration, and errors,
but not prompt contents or tool arguments/results. Other adapters retain the
agent-level tracing supported by their existing implementations.

`otelprovider.NewMiddleware(otelprovider.MiddlewareConfig{})` instruments supported
model calls by default for ordinary agents as well as the harness, matching the
stable .NET tracing entry point. This adds model spans and per-call metrics to the
previous agent/tool-only default. Set `DisableModelTracing: true` to retain
agent/tool-only output. The harness passes `OpenTelemetry` settings through without
overriding this opt-out.

Agents without this middleware do not gain framework model instrumentation.
Nested agents use their own middleware settings and instrumentation scope.
`DisableOpenTelemetry` suppresses the harness's tracing middleware, not tracing
independently installed by the application or a native model SDK.

[Feature-usage tracking](./feature-usage-telemetry.md) is separate from tracing.
A consumed harness-configured run marks `core.harness_agent`, index 1, in the
existing feature mask. Construction, configuration, and unconsumed streams do not
mark it. Existing feature-mask and User-Agent opt-outs still apply.

## Stable .NET defaults assessment

The composition was checked against
[`HarnessAgent`](https://github.com/microsoft/agent-framework/blob/ebcf4db7f9462ef6c377761e0b3159c4c5a73027/dotnet/src/Microsoft.Agents.AI.Harness/HarnessAgent.cs),
[`HarnessAgentOptions`](https://github.com/microsoft/agent-framework/blob/ebcf4db7f9462ef6c377761e0b3159c4c5a73027/dotnet/src/Microsoft.Agents.AI.Harness/HarnessAgentOptions.cs),
and
[`AsHarnessAgent`](https://github.com/microsoft/agent-framework/blob/ebcf4db7f9462ef6c377761e0b3159c4c5a73027/dotnet/src/Microsoft.Agents.AI.Harness/ChatClientHarnessExtensions.cs)
at revision `ebcf4db7f9462ef6c377761e0b3159c4c5a73027`.

All 21 non-experimental options have a Go configuration counterpart. Declaration
assessments live in the [symbol catalog](../_catalog/dotnet-go-sdk-symbol-mapping.json),
not in a second mapping inventory. These harness declarations were reviewed from
source; their separate .NET assembly is not in the catalog's current binary
extraction scope. Existing extraction hashes and package metadata are unchanged.

The stable composition retains enabled components, provider ordering,
instruction opt-out, approval binding/bypassing defaults, per-call history,
session-isolated memory, and agent/model tracing. Go adaptations are explicit:

- A top-level `AgentConfig` function replaces a C# delegating agent and extension
  method. It returns filesystem setup errors explicitly. The caller selects the
  provider and supplies dependencies directly rather than through `IServiceProvider`.
- File-memory resources have automatic runtime cleanup, with optional early
  release through the provider's `Close` method instead of a harness lifetime object.
- Harness instructions give the same tool-use and progress guidance without
  promising identical prompt wording or instruction separators.
- Memory folders use UUIDs without the .NET timestamp prefix. Memory remains
  session-isolated and persistent, and storage stays SDK-internal.
- Tracing uses the Go SDK instrumentation scope, and model spans describe
  adapter calls rather than exposing individual remote server-agent model calls.
- Tool-loop controls remain in provider configuration. Go additionally permits
  a zero iteration limit to disable invocation.

Eleven experimental options are intentionally excluded from this composition:
compaction strategy and token-budget settings, loop evaluators/options, custom
FileMemory storage injection, FileAccess storage/options, and background-agent
configuration. This does not remove independently available Go components.

The [harness tests](../agent/harness/harness_test.go),
[model-tracing tests](../provider/otelprovider/otel_test.go), and
[activation tests](../internal/telemetry/featureusage_activation_test.go) verify
defaults and opt-outs, caller configuration preservation, approvals after session
restoration, exact history persistence, memory reopening/isolation, tracing
hierarchy and usage, cancellation, early termination, and tracking opt-out.
These checks use fake providers or local HTTP fixtures. They do not establish
bit-for-bit prompt, serialization, or service behavior parity, and no live
Foundry execution was performed.
