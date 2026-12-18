// Copyright (c) Microsoft. All rights reserved.

package otelprovider

import (
	"encoding/json"
	"strings"

	"github.com/microsoft/agent-framework-go/agent"
	"github.com/microsoft/agent-framework-go/message"

	"go.opentelemetry.io/otel/attribute"
	semconv "go.opentelemetry.io/otel/semconv/v1.41.0"
	"go.opentelemetry.io/otel/trace"
)

type genAIPart struct {
	Type      string          `json:"type"`
	Content   any             `json:"content,omitempty"`
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
	Response  any             `json:"response,omitempty"`
	MimeType  string          `json:"mime_type,omitempty"`
	Modality  string          `json:"modality,omitempty"`
	URI       string          `json:"uri,omitempty"`
}

type genAIMessage struct {
	Role         string      `json:"role"`
	Parts        []genAIPart `json:"parts"`
	FinishReason string      `json:"finish_reason,omitempty"`
}

// setRequestContent records the request messages and system instructions on
// span. Callers must check that sensitive data capture is enabled.
func setRequestContent(span trace.Span, messages []*message.Message, options []agent.Option) {
	if len(messages) > 0 {
		if value, ok := marshalMessages(messages, ""); ok {
			span.SetAttributes(semconv.GenAIInputMessagesKey.String(value))
		}
	}
	if instructions, _ := agent.GetOption(options, agent.WithInstructions); instructions != "" {
		if data, err := json.Marshal([]genAIPart{{Type: "text", Content: instructions}}); err == nil {
			span.SetAttributes(semconv.GenAISystemInstructionsKey.String(string(data)))
		}
	}
}

// setResponseContent records the response messages on span. Callers must
// check that sensitive data capture is enabled.
func setResponseContent(span trace.Span, resp *agent.Response) {
	if len(resp.Messages) == 0 {
		return
	}
	resp.Coalesce()
	if value, ok := marshalMessages(resp.Messages, resp.FinishReason); ok {
		span.SetAttributes(semconv.GenAIOutputMessagesKey.String(value))
	}
}

func marshalMessages(messages []*message.Message, finishReason string) (string, bool) {
	out := make([]genAIMessage, 0, len(messages))
	for _, msg := range messages {
		if msg == nil {
			continue
		}
		m := genAIMessage{Role: string(msg.Role), Parts: []genAIPart{}, FinishReason: finishReason}
		for _, content := range msg.Contents {
			if part, ok := genAIPartOf(content); ok {
				m.Parts = append(m.Parts, part)
			}
		}
		out = append(out, m)
	}
	data, err := json.Marshal(out)
	return string(data), err == nil
}

func genAIPartOf(content message.Content) (genAIPart, bool) {
	switch c := content.(type) {
	case *message.TextContent:
		return genAIPart{Type: "text", Content: c.Text}, true
	case *message.TextReasoningContent:
		return genAIPart{Type: "reasoning", Content: c.Text}, true
	case *message.FunctionCallContent:
		return genAIPart{Type: "tool_call", ID: c.CallID, Name: c.Name, Arguments: rawJSON(c.Arguments)}, true
	case *message.FunctionResultContent:
		response := c.Result
		if c.Error != nil {
			response = c.Error.Error()
		}
		return genAIPart{Type: "tool_call_response", ID: c.CallID, Response: response}, true
	case *message.URIContent:
		return genAIPart{Type: "uri", URI: c.URI, MimeType: c.MediaType, Modality: modality(c.MediaType)}, true
	case *message.DataContent:
		return genAIPart{Type: "blob", Content: c.Data, MimeType: c.MediaType, Modality: modality(c.MediaType)}, true
	}
	return genAIPart{}, false
}

func modality(mediaType string) string {
	top, _, _ := strings.Cut(mediaType, "/")
	return top
}

func rawJSON(s string) json.RawMessage {
	if s == "" {
		return nil
	}
	if json.Valid([]byte(s)) {
		return json.RawMessage(s)
	}
	data, _ := json.Marshal(s)
	return data
}

func toolResultAttribute(result any) (attribute.KeyValue, bool) {
	data, err := json.Marshal(result)
	if err != nil {
		return attribute.KeyValue{}, false
	}
	return semconv.GenAIToolCallResultKey.String(string(data)), true
}
