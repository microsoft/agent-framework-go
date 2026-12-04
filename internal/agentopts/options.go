// Copyright (c) Microsoft. All rights reserved.

// Package agentopts shares internal run settings between agents and middleware.
package agentopts

import "context"

// SessionlessHistory lets middleware retain history across its own iterations
// when the caller omitted a session and the agent uses default history.
type SessionlessHistory struct{}

// MAFValue implements agent.Option without depending on the agent package.
func (o SessionlessHistory) MAFValue() any { return o }

type toolAutocallKey struct{}

// ToolAutocallActive reports whether autocall is handling the provider request.
func ToolAutocallActive(ctx context.Context) bool {
	active, _ := ctx.Value(toolAutocallKey{}).(bool)
	return active
}

// WithToolAutocall scopes the autocall signal to the current provider chain.
func WithToolAutocall(ctx context.Context, active bool) context.Context {
	if ToolAutocallActive(ctx) == active {
		return ctx
	}
	return context.WithValue(ctx, toolAutocallKey{}, active)
}
