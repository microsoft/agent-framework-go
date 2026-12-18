// Copyright (c) Microsoft. All rights reserved.

package otelprovider

import (
	"cmp"
	"context"
	"fmt"

	"github.com/microsoft/agent-framework-go/agent"
	"github.com/microsoft/agent-framework-go/internal/telemetry"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	semconv "go.opentelemetry.io/otel/semconv/v1.41.0"
	"go.opentelemetry.io/otel/trace"
)

func (m *mw) traceTool(next func(context.Context) (any, error), ctx context.Context, call *agent.FunctionInvocationContext) (result any, err error) {
	const operation = "execute_tool"
	name := operation
	toolName := call.Function.Name()
	if toolName != "" {
		name += " " + toolName
	}
	attrs := []attribute.KeyValue{
		semconv.GenAIOperationNameKey.String(operation),
		semconv.GenAIToolName(toolName),
		semconv.GenAIToolCallID(cmp.Or(call.CallID, "unknown")),
		semconv.GenAIToolType("function"),
	}
	if desc := call.Function.Description(); desc != "" {
		attrs = append(attrs, semconv.GenAIToolDescription(desc))
	}
	if m.enableSensitiveData && call.Arguments != "" {
		attrs = append(attrs, semconv.GenAIToolCallArgumentsKey.String(call.Arguments))
	}
	ctx, span := m.tracer.Start(ctx, name, trace.WithAttributes(attrs...))
	defer func() {
		p := recover()
		if p != nil {
			// Report the failure, but leave panic recovery to the executor.
			if e, ok := p.(error); ok {
				err = fmt.Errorf("tool execution panic: %w", e)
			} else {
				err = fmt.Errorf("tool execution panic: %v", p)
			}
		}
		if err != nil {
			span.SetAttributes(semconv.ErrorTypeKey.String(telemetry.ErrorTypeName(err)))
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
		if p != nil {
			panic(p)
		}
	}()
	result, err = next(ctx)
	if err == nil && m.enableSensitiveData {
		if attr, ok := toolResultAttribute(result); ok {
			span.SetAttributes(attr)
		}
	}
	return result, err
}
