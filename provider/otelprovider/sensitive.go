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
		if value, ok := marshalMessages(messages, nil, ""); ok {
			span.SetAttributes(semconv.GenAIInputMessagesKey.String(value))
		}
	}
	instructions := make([]genAIPart, 0)
	for instruction := range agent.AllOptions(options, agent.WithInstructions) {
		instructions = append(instructions, genAIPart{Type: "text", Content: instruction})
	}
	if len(instructions) > 0 {
		if data, err := json.Marshal(instructions); err == nil {
			span.SetAttributes(semconv.GenAISystemInstructionsKey.String(string(data)))
		}
	}
}

// setResponseContent records the response messages on span. Callers must
// check that sensitive data capture is enabled.
func setResponseContent(span trace.Span, captured *capturedResponse, finishReason string, finishReasons map[*message.Message]string) {
	if len(captured.response.Messages) == 0 {
		return
	}
	if value, ok := marshalMessages(captured.response.Messages, finishReasons, finishReason); ok {
		span.SetAttributes(semconv.GenAIOutputMessagesKey.String(value))
	}
}

type capturedResponse struct {
	response      agent.Response
	finishReasons map[*message.Message]string
}

func (captured *capturedResponse) Update(update *agent.ResponseUpdate) {
	captured.response.Update(update)
	if update != nil && update.FinishReason != "" && len(captured.response.Messages) > 0 {
		if captured.finishReasons == nil {
			captured.finishReasons = make(map[*message.Message]string)
		}
		captured.finishReasons[captured.response.Messages[len(captured.response.Messages)-1]] = update.FinishReason
	}
}

func marshalMessages(messages []*message.Message, finishReasons map[*message.Message]string, finishReason string) (string, bool) {
	out := make([]genAIMessage, 0, len(messages))
	var finalAssistant *message.Message
	for _, msg := range messages {
		if msg != nil && msg.Role == message.RoleAssistant {
			finalAssistant = msg
		}
	}
	for _, msg := range messages {
		if msg == nil {
			continue
		}
		reason := finishReasons[msg]
		if msg == finalAssistant && finishReason != "" {
			reason = finishReason
		}
		m := genAIMessage{Role: string(msg.Role), Parts: []genAIPart{}, FinishReason: reason}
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
