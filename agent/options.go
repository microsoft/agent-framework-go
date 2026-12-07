// Copyright (c) Microsoft. All rights reserved.

package agent

import (
	"iter"
	"reflect"
	"slices"
	"strings"

	"github.com/microsoft/agent-framework-go/format"
	"github.com/microsoft/agent-framework-go/tool"
)

// An Option is a configuration option for an Agent.
//
// Each option must be implemented as its own distinct type.
// [GetOption] and [AllOptions] use the option's type
// to uniquely identify each option.
type Option interface {
	MAFValue() any
}

type (
	responseFormatOpt    struct{ format.ResponseFormat }
	middlewareOpt        struct{ Middleware }
	continuationTokenOpt string
	instructionsOpt      string
	serviceIDOpt         string

	toolOpt   struct{ tool.Tool }
	boxedTool struct{ tool.Tool }

	toolModeOpt                 tool.ToolMode
	streamOpt                   bool
	allowBackgroundResponsesOpt bool

	structuredOutputOpt struct{ any }
)

func (o responseFormatOpt) MAFValue() any           { return o.ResponseFormat }
func (o middlewareOpt) MAFValue() any               { return o.Middleware }
func (o streamOpt) MAFValue() any                   { return bool(o) }
func (o continuationTokenOpt) MAFValue() any        { return string(o) }
func (o instructionsOpt) MAFValue() any             { return string(o) }
func (o allowBackgroundResponsesOpt) MAFValue() any { return bool(o) }
func (o toolModeOpt) MAFValue() any                 { return tool.ToolMode(o) }
func (o structuredOutputOpt) MAFValue() any         { return o.any }
func (o serviceIDOpt) MAFValue() any                { return string(o) }

func (o toolOpt) MAFValue() any {
	if box, ok := o.Tool.(*boxedTool); ok {
		return box.Tool
	}
	return o.Tool
}

type sessionOpt struct{ *Session }

func (o sessionOpt) MAFValue() any { return o.Session }

// GetOption returns the value stored in opts with the provided setter,
// reporting whether the value is present.
//
// Example usage:
//
//	v, ok := agent.GetOption(opts, agent.WithSession)
func GetOption[T any](opts []Option, setter func(T) Option) (T, bool) {
	var zero T
	setterType := reflect.TypeOf(setter(zero))
	for _, opt := range slices.Backward(opts) {
		if reflect.TypeOf(opt) == setterType {
			v, ok := opt.MAFValue().(T)
			return v, ok
		}
	}
	return zero, false
}

// AllOptions returns a sequence of all values of type T stored in opts with the provided setter.
//
// Example usage:
//
//	for v := range agent.AllOptions(opts, agent.WithSession) {
//	   // do something with v of type T
//	}
func AllOptions[T any](opts []Option, setter func(T) Option) iter.Seq[T] {
	return func(yield func(T) bool) {
		var zero T
		setterType := reflect.TypeOf(setter(zero))
		for _, opt := range opts {
			if reflect.TypeOf(opt) == setterType {
				v, ok := opt.MAFValue().(T)
				if !ok {
					// Skip an option whose value is absent for T (e.g. a
					// WithTool(nil) whose MAFValue() is a nil tool.Tool), mirroring
					// GetOption's graceful (zero, false) handling rather than
					// panicking and aborting the entire collection.
					continue
				}
				if !yield(v) {
					return
				}
			}
		}
	}
}

// WithServiceID supplies a provider-specific service ID. On [Agent.CreateSession]
// it seeds the new session; on [Agent.Run] it must match a non-empty session ID.
// During automatic tool calls [ResponseUpdate.ConversationID] determines the ID
// used on the next provider request, including when a missing ID clears an old one.
func WithServiceID(id string) Option {
	return serviceIDOpt(id)
}

// WithStructuredOutput sets the variable pointed to by v to the structured
// output produced by the agent. The final response message is decoded after
// automatic tool execution completes successfully.
//
// Providers that require object-root schemas wrap non-object results in a "data"
// property on the wire, but assign the unwrapped value to v. The response text
// retains the provider's JSON. Use
// [WithResponseFormat] to pass an explicit schema without this wrapping.
func WithStructuredOutput(v any) Option {
	return structuredOutputOpt{v}
}

// WithTool adds a tool to the agent run.
func WithTool(tool tool.Tool) Option {
	// Give the registration a stable identity even for slices or values
	// containing NaN, which do not compare equal to themselves.
	if v := reflect.ValueOf(tool); v.IsValid() && (!v.Comparable() || !v.Equal(v)) {
		return toolOpt{&boxedTool{tool}}
	}
	return toolOpt{tool}
}

// WithToolMode sets the tool mode for the agent run.
func WithToolMode(mode tool.ToolMode) Option {
	return toolModeOpt(mode)
}

// Stream sets whether to use streaming responses during the agent run.
func Stream(stream bool) Option {
	return streamOpt(stream)
}

// WithResponseFormat sets the desired response format for the agent run.
func WithResponseFormat(format format.ResponseFormat) Option {
	return responseFormatOpt{format}
}

// WithSession sets the session to use during the agent run.
func WithSession(session *Session) Option {
	return sessionOpt{session}
}

// WithMiddleware adds the hooks supplied by m to this run. Use [Hooks]
// to register callbacks directly. Repeat the option to add multiple entries.
// Within each category they run in order, inside
// [Config.Middlewares] and outside context-provider contributions.
// Middleware added after the run has started must not supply an agent hook.
// A provider hook cannot add middleware to the current run.
// Nil middleware and nil hooks are ignored.
func WithMiddleware(m Middleware) Option {
	return middlewareOpt{m}
}

// WithContinuationToken lets [Agent.Run] poll a background response or resume
// its stream. Pass the last nonempty token from [Response.ContinuationToken] or
// [ResponseUpdate.ContinuationToken] unchanged, with no input messages.
// Set [Stream] to true to resume streaming instead of polling.
//
// The agent does not replay earlier input or output. A provider may replay
// output when a stream resumes.
//
// Avoid logging continuation tokens because they may contain sensitive data.
// If your application accepts a token from a client, verify that the caller is
// authorized to resume that specific operation. Possession of a token does not
// establish authorization.
func WithContinuationToken(token string) Option {
	return continuationTokenOpt(token)
}

// WithInstructions sets system instructions for an agent run when supported by the provider.
// Use [AllOptions] to access instructions because multiple instruction values can be supplied.
func WithInstructions(instructions string) Option {
	return instructionsOpt(strings.TrimSpace(instructions))
}

// AllowBackgroundResponses sets whether to allow background responses during the agent run.
//
// Background responses allow running long-running operations or tasks asynchronously in the background that can be resumed
// by streaming APIs and polled for completion by non-streaming APIs.
//
// When this property is set to true, non-streaming APIs may start a background operation and return an initial
// response with a continuation token. Subsequent calls to the same API should be made in a polling manner with
// the continuation token to get the final result of the operation.
//
// When this property is set to true, streaming APIs may also start a background operation and begin streaming
// response updates until the operation is completed. If the streaming connection is interrupted, the
// continuation token obtained from the last update that has one can be supplied to a subsequent call to reconnect.
// Providers that report stream positions resume after that update; others reconnect to the operation without an exact position.
//
// This property only takes effect if the implementation it's used with supports background responses.
// If the implementation does not support background responses, this property will be ignored.
func AllowBackgroundResponses(allow bool) Option {
	return allowBackgroundResponsesOpt(allow)
}
