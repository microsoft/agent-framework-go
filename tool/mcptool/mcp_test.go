// Copyright (c) Microsoft. All rights reserved.

package mcptool_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/microsoft/agent-framework-go/message"
	"github.com/microsoft/agent-framework-go/tool"
	"github.com/microsoft/agent-framework-go/tool/functool"
	"github.com/microsoft/agent-framework-go/tool/mcptool"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type stubFuncTool struct {
	name         string
	description  string
	schema       any
	returnSchema any
	call         func(context.Context, string) (any, error)
}

func (stub stubFuncTool) Name() string { return stub.name }

func (stub stubFuncTool) Description() string { return stub.description }

func (stub stubFuncTool) Schema() any { return stub.schema }

func (stub stubFuncTool) ReturnSchema() any { return stub.returnSchema }

func (stub stubFuncTool) Call(ctx context.Context, args string) (any, error) {
	return stub.call(ctx, args)
}

func TestCallPreservesMCPErrorResult(t *testing.T) {
	ctx := context.Background()
	server := mcp.NewServer(&mcp.Implementation{Name: "test-server", Version: "1.0.0"}, nil)
	server.AddTool(&mcp.Tool{
		Name:        "fail",
		Description: "returns an MCP tool error",
		InputSchema: map[string]any{"type": "object"},
	}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{
			Meta: mcp.Meta{"requestId": "req-1"},
			Content: []mcp.Content{
				&mcp.TextContent{
					Text: "friendly failure",
					Meta: mcp.Meta{"contentId": "content-1"},
				},
			},
			StructuredContent: map[string]any{"code": "bad_input"},
			IsError:           true,
		}, nil
	})

	session := connectInMemory(t, ctx, server)
	tools, err := mcptool.ListTools(ctx, session)
	if err != nil {
		t.Fatalf("ListTools() error = %v", err)
	}
	if len(tools) != 1 {
		t.Fatalf("expected one tool, got %d", len(tools))
	}
	funcTool, ok := tools[0].(tool.FuncTool)
	if !ok {
		t.Fatalf("listed tool is %T, want tool.FuncTool", tools[0])
	}

	result, err := funcTool.Call(ctx, `{}`)
	if err != nil {
		t.Fatalf("Call() error = %v", err)
	}
	contents, ok := result.(message.Contents)
	if !ok {
		t.Fatalf("Call() result is %T, want message.Contents", result)
	}
	if len(contents) != 1 {
		t.Fatalf("expected one content item, got %d", len(contents))
	}
	text, ok := contents[0].(*message.TextContent)
	if !ok {
		t.Fatalf("content is %T, want *message.TextContent", contents[0])
	}
	if !strings.Contains(text.Text, "friendly failure") || !strings.Contains(text.Text, "bad_input") {
		t.Fatalf("text = %q, want serialized MCP result with failure details", text.Text)
	}

	rawResult, ok := text.Header().RawRepresentation.(*mcp.CallToolResult)
	if !ok {
		t.Fatalf("RawRepresentation is %T, want *mcp.CallToolResult", text.Header().RawRepresentation)
	}
	if !rawResult.IsError {
		t.Fatal("raw result IsError = false, want true")
	}
	structured := mustMap(t, rawResult.StructuredContent)
	if structured["code"] != "bad_input" {
		t.Fatalf("raw structured content = %#v, want code bad_input", structured)
	}
	if rawResult.Meta["requestId"] != "req-1" {
		t.Fatalf("raw result meta = %#v, want requestId req-1", rawResult.Meta)
	}
	rawText := rawResult.Content[0].(*mcp.TextContent)
	if rawText.Meta["contentId"] != "content-1" {
		t.Fatalf("raw text meta = %#v, want contentId content-1", rawText.Meta)
	}
}

func TestCallConvertsMCPContentTypes(t *testing.T) {
	ctx := context.Background()
	server := mcp.NewServer(&mcp.Implementation{Name: "test-server", Version: "1.0.0"}, nil)
	server.AddTool(&mcp.Tool{
		Name:        "content",
		Description: "returns MCP content types",
		InputSchema: map[string]any{"type": "object"},
	}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{
			Content: []mcp.Content{
				&mcp.TextContent{Text: "hello"},
				&mcp.ImageContent{Data: []byte("image-bytes"), MIMEType: "image/png"},
				&mcp.AudioContent{Data: []byte("audio-bytes"), MIMEType: "audio/mpeg"},
				&mcp.ResourceLink{URI: "https://example.com/doc", Title: "Example Doc", MIMEType: "text/plain"},
				&mcp.EmbeddedResource{Resource: &mcp.ResourceContents{URI: "file://note.txt", MIMEType: "text/plain", Text: "note text"}},
				&mcp.EmbeddedResource{Resource: &mcp.ResourceContents{URI: "file://data.bin", MIMEType: "application/octet-stream", Blob: []byte("blob-bytes")}},
			},
		}, nil
	})

	session := connectInMemory(t, ctx, server)
	tools, err := mcptool.ListTools(ctx, session)
	if err != nil {
		t.Fatalf("ListTools() error = %v", err)
	}
	funcTool := tools[0].(tool.FuncTool)
	result, err := funcTool.Call(ctx, `{}`)
	if err != nil {
		t.Fatalf("Call() error = %v", err)
	}
	contents := result.(message.Contents)
	if len(contents) != 6 {
		t.Fatalf("expected six content items, got %d", len(contents))
	}
	if got := contents[0].(*message.TextContent).Text; got != "hello" {
		t.Fatalf("text content = %q, want hello", got)
	}
	image := contents[1].(*message.DataContent)
	if image.MediaType != "image/png" || image.Data != base64.StdEncoding.EncodeToString([]byte("image-bytes")) {
		t.Fatalf("image content = (%q, %q), want image/png with encoded bytes", image.MediaType, image.Data)
	}
	audio := contents[2].(*message.DataContent)
	if audio.MediaType != "audio/mpeg" || audio.Data != base64.StdEncoding.EncodeToString([]byte("audio-bytes")) {
		t.Fatalf("audio content = (%q, %q), want audio/mpeg with encoded bytes", audio.MediaType, audio.Data)
	}
	uri := contents[3].(*message.URIContent)
	if uri.URI != "https://example.com/doc" || uri.MediaType != "text/plain" {
		t.Fatalf("uri content = (%q, %q), want example doc text/plain", uri.URI, uri.MediaType)
	}
	rawLink, ok := uri.Header().RawRepresentation.(*mcp.ResourceLink)
	if !ok {
		t.Fatalf("uri RawRepresentation is %T, want *mcp.ResourceLink", uri.Header().RawRepresentation)
	}
	if rawLink.Title != "Example Doc" {
		t.Fatalf("raw resource title = %q, want Example Doc", rawLink.Title)
	}
	embeddedText := contents[4].(*message.TextContent)
	if embeddedText.Text != "note text" {
		t.Fatalf("embedded text = %q, want note text", embeddedText.Text)
	}
	rawEmbedded, ok := embeddedText.Header().RawRepresentation.(*mcp.EmbeddedResource)
	if !ok {
		t.Fatalf("embedded text RawRepresentation is %T, want *mcp.EmbeddedResource", embeddedText.Header().RawRepresentation)
	}
	if rawEmbedded.Resource.URI != "file://note.txt" {
		t.Fatalf("raw embedded resource URI = %q, want file://note.txt", rawEmbedded.Resource.URI)
	}
	embeddedBlob := contents[5].(*message.DataContent)
	if embeddedBlob.MediaType != "application/octet-stream" || embeddedBlob.Name != "file://data.bin" {
		t.Fatalf("embedded blob = (%q, %q), want application/octet-stream file://data.bin", embeddedBlob.MediaType, embeddedBlob.Name)
	}
	if embeddedBlob.Data != base64.StdEncoding.EncodeToString([]byte("blob-bytes")) {
		t.Fatalf("embedded blob data = %q, want encoded blob bytes", embeddedBlob.Data)
	}
}

func TestCallPreservesContentMetadata(t *testing.T) {
	meta := mcp.Meta{"source": "returns-policy.pdf", "page": 3}
	for _, tc := range []struct {
		name    string
		content mcp.Content
	}{
		{"text", &mcp.TextContent{Text: "hello", Meta: meta}},
		{"image", &mcp.ImageContent{Data: []byte("image"), MIMEType: "image/png", Meta: meta}},
		{"audio", &mcp.AudioContent{Data: []byte("audio"), MIMEType: "audio/wav", Meta: meta}},
		{"link", &mcp.ResourceLink{URI: "https://example.com/doc", Meta: meta}},
		{"embedded text", &mcp.EmbeddedResource{Meta: meta, Resource: &mcp.ResourceContents{
			URI: "file://note.txt", Text: "hello", Meta: mcp.Meta{"source": "nested"},
		}}},
		{"embedded blob", &mcp.EmbeddedResource{Meta: meta, Resource: &mcp.ResourceContents{
			URI: "file://data.bin", Blob: []byte("data"),
		}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			content := callSingleMCPContent(t, tc.content)
			header := content.Header()
			if header.AdditionalProperties["source"] != "returns-policy.pdf" || header.AdditionalProperties["page"] != float64(3) {
				t.Fatalf("AdditionalProperties = %#v, want content-block metadata", header.AdditionalProperties)
			}
			if header.RawRepresentation == nil {
				t.Fatal("RawRepresentation was lost")
			}
			// Updating framework metadata must not change the raw protocol object's map.
			header.AdditionalProperties["source"] = "changed"
			raw, err := json.Marshal(header.RawRepresentation)
			if err != nil {
				t.Fatal(err)
			}
			var wire struct {
				Meta mcp.Meta `json:"_meta"`
			}
			if err := json.Unmarshal(raw, &wire); err != nil {
				t.Fatal(err)
			}
			if wire.Meta["source"] != "returns-policy.pdf" {
				t.Fatal("framework metadata aliases RawRepresentation metadata")
			}
		})
	}
	content := callSingleMCPContent(t, &mcp.TextContent{Text: "no metadata"})
	if content.Header().AdditionalProperties != nil {
		t.Fatalf("AdditionalProperties = %#v, want nil", content.Header().AdditionalProperties)
	}
}

func TestAddToolPreservesContentMetadata(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content message.Content
	}{
		{"text", &message.TextContent{Text: "hello"}},
		{"error", &message.ErrorContent{Message: "failed"}},
		{"image", &message.DataContent{Data: "aGk=", MediaType: "image/png"}},
		{"audio", &message.DataContent{Data: "aGk=", MediaType: "audio/wav"}},
		{"text resource", &message.DataContent{Data: "aGk=", MediaType: "text/plain", Name: "file://note.txt"}},
		{"binary resource", &message.DataContent{Data: "aGk=", MediaType: "application/octet-stream", Name: "file://data.bin"}},
		{"invalid UTF-8 text", &message.DataContent{Data: "/w==", MediaType: "text/plain", Name: "file://data.bin"}},
		{"invalid base64", &message.DataContent{Data: "!", MediaType: "image/png"}},
		{"link", &message.URIContent{URI: "https://example.com/doc"}},
		{"JSON fallback", &message.TextReasoningContent{Text: "reasoning"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.content.Header().AdditionalProperties = map[string]any{"source": "returns-policy.pdf", "page": 3}
			result := callAddedTool(t, stubFuncTool{
				name: "content", schema: map[string]any{"type": "object"},
				call: func(context.Context, string) (any, error) { return tc.content, nil },
			})
			if len(result.Content) != 1 {
				t.Fatalf("got %d content blocks, want 1", len(result.Content))
			}
			data, err := json.Marshal(result.Content[0])
			if err != nil {
				t.Fatal(err)
			}
			var wire struct {
				Meta mcp.Meta `json:"_meta"`
			}
			if err := json.Unmarshal(data, &wire); err != nil {
				t.Fatal(err)
			}
			if wire.Meta["source"] != "returns-policy.pdf" || wire.Meta["page"] != float64(3) {
				t.Fatalf("content _meta = %#v, want source and page", wire.Meta)
			}
			if resource, ok := result.Content[0].(*mcp.EmbeddedResource); ok && resource.Resource.Meta != nil {
				t.Fatal("content metadata must be on the outer block, not nested resource data")
			}
		})
	}
}

func TestAddToolContentWithoutMetadata(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content message.Content
		text    string
	}{
		{"text", &message.TextContent{Text: "hello"}, "hello"},
		{"nil", nil, "null"},
		{"typed nil", (*message.TextContent)(nil), "null"},
		{"typed nil fallback", (*message.TextReasoningContent)(nil), "null"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := callAddedTool(t, stubFuncTool{
				name: "content", schema: map[string]any{"type": "object"},
				call: func(context.Context, string) (any, error) {
					return message.Contents{tc.content}, nil
				},
			})
			if len(result.Content) != 1 {
				t.Fatalf("got %d content blocks, want 1", len(result.Content))
			}
			text, ok := result.Content[0].(*mcp.TextContent)
			if !ok || text.Text != tc.text || text.Meta != nil {
				t.Fatalf("content = %#v, want text %q without metadata", result.Content[0], tc.text)
			}
		})
	}
}

func TestCallConvertsMCPDataContent(t *testing.T) {
	tests := []struct {
		name      string
		content   mcp.Content
		mediaType string
		uri       string
	}{
		{
			name:      "image empty data",
			content:   &mcp.ImageContent{Data: []byte{}, MIMEType: "image/png"},
			mediaType: "image/png",
			uri:       "data:image/png;base64,",
		},
		{
			name:      "image base64 payload",
			content:   &mcp.ImageContent{Data: mustDecodeBase64(t, "iVBORw0KGgo="), MIMEType: "image/png"},
			mediaType: "image/png",
			uri:       "data:image/png;base64,iVBORw0KGgo=",
		},
		{
			name:      "image data uri",
			content:   &mcp.ImageContent{Data: []byte("data:image/jpeg;base64,/9j/4AAQ"), MIMEType: "image/jpeg"},
			mediaType: "image/jpeg",
			uri:       "data:image/jpeg;base64,/9j/4AAQ",
		},
		{
			name:      "image default mime type",
			content:   &mcp.ImageContent{Data: mustDecodeBase64(t, "iVBORw0KGgo=")},
			mediaType: "image/*",
			uri:       "data:image/*;base64,iVBORw0KGgo=",
		},
		{
			name:      "audio empty data",
			content:   &mcp.AudioContent{Data: []byte{}, MIMEType: "audio/wav"},
			mediaType: "audio/wav",
			uri:       "data:audio/wav;base64,",
		},
		{
			name:      "audio base64 payload",
			content:   &mcp.AudioContent{Data: mustDecodeBase64(t, "UklGRiQA"), MIMEType: "audio/wav"},
			mediaType: "audio/wav",
			uri:       "data:audio/wav;base64,UklGRiQA",
		},
		{
			name:      "audio data uri",
			content:   &mcp.AudioContent{Data: []byte("data:audio/mp3;base64,//uQxAAA"), MIMEType: "audio/mp3"},
			mediaType: "audio/mp3",
			uri:       "data:audio/mp3;base64,//uQxAAA",
		},
		{
			name:      "audio default mime type",
			content:   &mcp.AudioContent{Data: mustDecodeBase64(t, "UklGRiQA")},
			mediaType: "audio/*",
			uri:       "data:audio/*;base64,UklGRiQA",
		},
		{
			name: "embedded blob",
			content: &mcp.EmbeddedResource{Resource: &mcp.ResourceContents{
				URI:      "resource://example.bin",
				MIMEType: "application/zip",
				Blob:     mustDecodeBase64(t, "UklGRiQA"),
			}},
			mediaType: "application/zip",
			uri:       "data:application/zip;base64,UklGRiQA",
		},
		{
			name: "embedded blob default mime type",
			content: &mcp.EmbeddedResource{Resource: &mcp.ResourceContents{
				URI:  "resource://example.bin",
				Blob: mustDecodeBase64(t, "UklGRiQA"),
			}},
			mediaType: "application/octet-stream",
			uri:       "data:application/octet-stream;base64,UklGRiQA",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			content := callSingleMCPContent(t, tt.content)
			data, ok := content.(*message.DataContent)
			if !ok {
				t.Fatalf("content is %T, want *message.DataContent", content)
			}
			if data.MediaType != tt.mediaType {
				t.Fatalf("MediaType = %q, want %q", data.MediaType, tt.mediaType)
			}
			if data.URI() != tt.uri {
				t.Fatalf("URI() = %q, want %q", data.URI(), tt.uri)
			}
		})
	}
}

func TestCallConvertsMCPEmbeddedTextResource(t *testing.T) {
	content := callSingleMCPContent(t, &mcp.EmbeddedResource{Resource: &mcp.ResourceContents{
		URI:      "resource://example",
		MIMEType: "text/plain",
		Text:     "embedded text payload",
	}})
	text, ok := content.(*message.TextContent)
	if !ok {
		t.Fatalf("content is %T, want *message.TextContent", content)
	}
	if text.Text != "embedded text payload" {
		t.Fatalf("Text = %q, want embedded text payload", text.Text)
	}
}

func TestListToolsPreservesMCPToolMetadata(t *testing.T) {
	ctx := context.Background()
	server := mcp.NewServer(&mcp.Implementation{Name: "test-server", Version: "1.0.0"}, nil)
	server.AddTool(&mcp.Tool{
		Name:        "search",
		Description: "Searches documentation.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{"type": "string"},
			},
			"required": []any{"query"},
		},
		OutputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"answer": map[string]any{"type": "string"},
			},
		},
	}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "done"}}}, nil
	})

	session := connectInMemory(t, ctx, server)
	tools, err := mcptool.ListTools(ctx, session)
	if err != nil {
		t.Fatalf("ListTools() error = %v", err)
	}
	if len(tools) != 1 {
		t.Fatalf("expected one tool, got %d", len(tools))
	}
	funcTool, ok := tools[0].(tool.FuncTool)
	if !ok {
		t.Fatalf("listed tool is %T, want tool.FuncTool", tools[0])
	}
	if funcTool.Name() != "search" {
		t.Fatalf("Name() = %q, want search", funcTool.Name())
	}
	if funcTool.Description() != "Searches documentation." {
		t.Fatalf("Description() = %q, want Searches documentation.", funcTool.Description())
	}

	inputSchema := mustMap(t, funcTool.Schema())
	properties := mustMap(t, inputSchema["properties"])
	query := mustMap(t, properties["query"])
	if query["type"] != "string" {
		t.Fatalf("query type = %v, want string", query["type"])
	}
	outputSchema := mustMap(t, funcTool.ReturnSchema())
	outputProperties := mustMap(t, outputSchema["properties"])
	answer := mustMap(t, outputProperties["answer"])
	if answer["type"] != "string" {
		t.Fatalf("answer type = %v, want string", answer["type"])
	}
}

func TestListToolsNormalizesInvalidToolName(t *testing.T) {
	ctx := context.Background()
	server := mcp.NewServer(&mcp.Implementation{Name: "test-server", Version: "1.0.0"}, nil)
	const remoteName = "search files/v2:beta"
	var called bool
	server.AddTool(&mcp.Tool{
		Name:        remoteName,
		Description: "tool with an invalid provider name",
		InputSchema: map[string]any{"type": "object"},
	}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		called = true
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil
	})

	session := connectInMemory(t, ctx, server)
	tools, err := mcptool.ListTools(ctx, session)
	if err != nil {
		t.Fatalf("ListTools() error = %v", err)
	}
	if len(tools) != 1 {
		t.Fatalf("expected one tool, got %d", len(tools))
	}
	funcTool, ok := tools[0].(tool.FuncTool)
	if !ok {
		t.Fatalf("listed tool is %T, want tool.FuncTool", tools[0])
	}
	// Name() must be normalized to the provider-safe pattern.
	if got, want := funcTool.Name(), "search-files-v2-beta"; got != want {
		t.Fatalf("Name() = %q, want %q", got, want)
	}
	// Call() must still invoke the server under the original remote name.
	if _, err := funcTool.Call(ctx, `{}`); err != nil {
		t.Fatalf("Call() error = %v", err)
	}
	if !called {
		t.Fatalf("server tool %q was not invoked with the original remote name", remoteName)
	}
}

func TestListToolsRejectsNormalizedNameCollision(t *testing.T) {
	ctx := context.Background()
	server := mcp.NewServer(&mcp.Implementation{Name: "test-server", Version: "1.0.0"}, nil)
	// "search a" and "search/a" both normalize to "search-a".
	for _, remoteName := range []string{"search a", "search/a"} {
		server.AddTool(&mcp.Tool{
			Name:        remoteName,
			Description: "collision tool",
			InputSchema: map[string]any{"type": "object"},
		}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{}, nil
		})
	}

	session := connectInMemory(t, ctx, server)
	tools, err := mcptool.ListTools(ctx, session)
	if err == nil {
		t.Fatalf("ListTools() error = nil, want collision error; got %d tools", len(tools))
	}
	if !strings.Contains(err.Error(), "search-a") {
		t.Fatalf("ListTools() error = %v, want it to mention the colliding normalized name", err)
	}
}

func TestCallForwardsArgumentsToMCPTool(t *testing.T) {
	ctx := context.Background()
	server := mcp.NewServer(&mcp.Implementation{Name: "test-server", Version: "1.0.0"}, nil)
	var captured map[string]any
	server.AddTool(&mcp.Tool{
		Name:        "echo-args",
		Description: "captures MCP arguments",
		InputSchema: map[string]any{"type": "object"},
	}, func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if err := json.Unmarshal(req.Params.Arguments, &captured); err != nil {
			return nil, err
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil
	})

	session := connectInMemory(t, ctx, server)
	tools, err := mcptool.ListTools(ctx, session)
	if err != nil {
		t.Fatalf("ListTools() error = %v", err)
	}
	_, err = tools[0].(tool.FuncTool).Call(ctx, `{"query":"go sdk","limit":3}`)
	if err != nil {
		t.Fatalf("Call() error = %v", err)
	}
	if captured["query"] != "go sdk" || captured["limit"] != float64(3) {
		t.Fatalf("captured args = %#v, want query go sdk and limit 3", captured)
	}
}

func TestAddToolReturnsMCPToolErrorResult(t *testing.T) {
	ctx := context.Background()
	server := mcp.NewServer(&mcp.Implementation{Name: "test-server", Version: "1.0.0"}, nil)
	mcptool.AddTool(server, stubFuncTool{
		name:         "explode",
		description:  "fails as a tool result",
		schema:       map[string]any{"type": "object"},
		returnSchema: map[string]any{"type": "object"},
		call: func(context.Context, string) (any, error) {
			return nil, errors.New("boom")
		},
	})

	session := connectInMemory(t, ctx, server)
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "explode", Arguments: map[string]any{}})
	if err != nil {
		t.Fatalf("CallTool() error = %v", err)
	}
	if !result.IsError {
		t.Fatal("CallTool() result IsError = false, want true")
	}
	if len(result.Content) != 1 {
		t.Fatalf("expected one content item, got %d", len(result.Content))
	}
	text, ok := result.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("content is %T, want *mcp.TextContent", result.Content[0])
	}
	if !strings.Contains(text.Text, "boom") {
		t.Fatalf("error text = %q, want it to contain boom", text.Text)
	}
}

func TestAddToolForwardsArgumentsToFuncTool(t *testing.T) {
	ctx := context.Background()
	server := mcp.NewServer(&mcp.Implementation{Name: "test-server", Version: "1.0.0"}, nil)
	var captured string
	mcptool.AddTool(server, stubFuncTool{
		name:         "capture-args",
		description:  "captures arguments",
		schema:       map[string]any{"type": "object"},
		returnSchema: map[string]any{"type": "object"},
		call: func(_ context.Context, args string) (any, error) {
			captured = args
			return "ok", nil
		},
	})

	session := connectInMemory(t, ctx, server)
	_, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "capture-args", Arguments: map[string]any{"query": "go sdk", "limit": 3}})
	if err != nil {
		t.Fatalf("CallTool() error = %v", err)
	}
	var capturedArgs map[string]any
	if err := json.Unmarshal([]byte(captured), &capturedArgs); err != nil {
		t.Fatalf("captured args JSON error = %v; args = %q", err, captured)
	}
	if capturedArgs["query"] != "go sdk" || capturedArgs["limit"] != float64(3) {
		t.Fatalf("captured args = %#v, want query go sdk and limit 3", capturedArgs)
	}
}

func TestAddToolReturnsStructuredResult(t *testing.T) {
	ctx := context.Background()
	server := mcp.NewServer(&mcp.Implementation{Name: "test-server", Version: "1.0.0"}, nil)
	mcptool.AddTool(server, stubFuncTool{
		name:         "structured",
		description:  "returns structured content",
		schema:       map[string]any{"type": "object"},
		returnSchema: map[string]any{"type": "object", "properties": map[string]any{"answer": map[string]any{"type": "integer"}}},
		call: func(context.Context, string) (any, error) {
			return map[string]any{"answer": 42}, nil
		},
	})

	session := connectInMemory(t, ctx, server)
	toolsResult, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools() error = %v", err)
	}
	if len(toolsResult.Tools) != 1 {
		t.Fatalf("expected one tool, got %d", len(toolsResult.Tools))
	}
	if toolsResult.Tools[0].OutputSchema == nil {
		t.Fatal("OutputSchema is nil, want object schema")
	}

	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "structured", Arguments: map[string]any{}})
	if err != nil {
		t.Fatalf("CallTool() error = %v", err)
	}
	structured, ok := result.StructuredContent.(map[string]any)
	if !ok {
		t.Fatalf("StructuredContent is %T, want map[string]any", result.StructuredContent)
	}
	if structured["answer"] != json.Number("42") {
		t.Fatalf("structured answer = %v, want 42", structured["answer"])
	}
	if len(result.Content) != 1 {
		t.Fatalf("expected one content item, got %d", len(result.Content))
	}
	text := result.Content[0].(*mcp.TextContent)
	if !strings.Contains(text.Text, `"answer":42`) {
		t.Fatalf("content text = %q, want JSON answer", text.Text)
	}
}

func TestAddToolReturnsErrorContentResults(t *testing.T) {
	t.Run("error content", func(t *testing.T) {
		result := callAddedTool(t, stubFuncTool{
			name:         "error-content",
			description:  "returns error content",
			schema:       map[string]any{"type": "object"},
			returnSchema: map[string]any{"type": "object"},
			call: func(context.Context, string) (any, error) {
				return &message.ErrorContent{Message: "tool failed"}, nil
			},
		})

		if !result.IsError {
			t.Fatal("IsError = false, want true")
		}
		text := result.Content[0].(*mcp.TextContent)
		if text.Text != "tool failed" {
			t.Fatalf("text = %q, want tool failed", text.Text)
		}
	})

	t.Run("function result error with content", func(t *testing.T) {
		result := callAddedTool(t, stubFuncTool{
			name:         "function-result-error",
			description:  "returns function result error",
			schema:       map[string]any{"type": "object"},
			returnSchema: map[string]any{"type": "object"},
			call: func(context.Context, string) (any, error) {
				return &message.FunctionResultContent{Result: "partial result", Error: errors.New("failed after partial result")}, nil
			},
		})

		if !result.IsError {
			t.Fatal("IsError = false, want true")
		}
		text := result.Content[0].(*mcp.TextContent)
		if text.Text != "partial result" {
			t.Fatalf("text = %q, want partial result", text.Text)
		}
	})

	t.Run("function result error without content", func(t *testing.T) {
		result := callAddedTool(t, stubFuncTool{
			name:         "function-result-error-only",
			description:  "returns function result error only",
			schema:       map[string]any{"type": "object"},
			returnSchema: map[string]any{"type": "object"},
			call: func(context.Context, string) (any, error) {
				return &message.FunctionResultContent{Error: errors.New("only failure")}, nil
			},
		})

		if !result.IsError {
			t.Fatal("IsError = false, want true")
		}
		if len(result.Content) != 1 {
			t.Fatalf("expected one content item, got %d", len(result.Content))
		}
		text := result.Content[0].(*mcp.TextContent)
		if !strings.Contains(text.Text, "only failure") {
			t.Fatalf("text = %q, want it to contain only failure", text.Text)
		}
	})
}

func TestAddToolOmitsUnsupportedReturnSchema(t *testing.T) {
	for _, tc := range []struct {
		name string
		typ  any
	}{
		{"string", "string"},
		{"array or string", []string{"array", "string"}},
		{"array or object", []string{"array", "object"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			server := mcp.NewServer(&mcp.Implementation{Name: "test-server", Version: "1.0.0"}, nil)
			mcptool.AddTool(server, stubFuncTool{
				name:         "string-output",
				description:  "returns a string",
				schema:       map[string]any{"type": "object"},
				returnSchema: map[string]any{"type": tc.typ},
				call: func(context.Context, string) (any, error) {
					return "ok", nil
				},
			})

			session := connectInMemory(t, ctx, server)
			toolsResult, err := session.ListTools(ctx, nil)
			if err != nil {
				t.Fatalf("ListTools() error = %v", err)
			}
			if len(toolsResult.Tools) != 1 {
				t.Fatalf("expected one tool, got %d", len(toolsResult.Tools))
			}
			if toolsResult.Tools[0].OutputSchema != nil {
				t.Fatalf("OutputSchema = %#v, want nil for unsupported schema", toolsResult.Tools[0].OutputSchema)
			}
		})
	}
}

func TestAddToolArrayOutput(t *testing.T) {
	for _, version := range []string{"2025-06-18", "2025-11-25", "2026-07-28"} {
		for _, tc := range []struct {
			name string
			out  []string
		}{
			{"orders", []string{"ORD-1042", "ORD-1043"}},
			{"empty", []string{}},
			{"nil", nil},
		} {
			t.Run(version+"/"+tc.name, func(t *testing.T) {
				server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
				mcptool.AddTool(server, functool.MustNew(functool.Config{Name: "list_orders"},
					func(context.Context, struct{}) ([]string, error) { return tc.out, nil }))
				ct, st := mcp.NewInMemoryTransports()
				ss, err := server.Connect(t.Context(), st, nil)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = ss.Close() })
				client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
				cs, err := client.Connect(t.Context(), ct, &mcp.ClientSessionOptions{ProtocolVersion: version})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = cs.Close() })
				if got := cs.InitializeResult().ProtocolVersion; got != version {
					t.Fatalf("negotiated protocol = %q, want %q", got, version)
				}
				listed, err := cs.ListTools(t.Context(), nil)
				if err != nil {
					t.Fatal(err)
				}
				if len(listed.Tools) != 1 || listed.Tools[0].OutputSchema == nil {
					t.Fatal("array output schema missing")
				}
				result, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "list_orders", Arguments: map[string]any{}})
				if err != nil {
					t.Fatal(err)
				}
				if result.IsError || result.StructuredContent == nil {
					t.Fatalf("missing structured array output: %#v", result)
				}
				want, _ := json.Marshal(map[string]any{"result": tc.out})
				got, err := json.Marshal(result.StructuredContent)
				if err != nil || string(got) != string(want) {
					t.Fatalf("structured output = %s, %v; want %s", got, err, want)
				}
				wantText, err := json.Marshal(tc.out)
				if err != nil {
					t.Fatal(err)
				}
				if len(result.Content) != 1 {
					t.Fatalf("expected one content item, got %d", len(result.Content))
				}
				if text, ok := result.Content[0].(*mcp.TextContent); !ok || text.Text != string(wantText) {
					t.Fatalf("content = %#v, want original JSON text %s", result.Content[0], wantText)
				}
				data, err := json.Marshal(listed.Tools[0].OutputSchema)
				if err != nil {
					t.Fatal(err)
				}
				var schema jsonschema.Schema
				if err := json.Unmarshal(data, &schema); err != nil {
					t.Fatal(err)
				}
				if schema.Type != "object" {
					t.Fatalf("output schema type = %q, want legacy-compatible object", schema.Type)
				}
				resolved, err := schema.Resolve(nil)
				if err != nil {
					t.Fatal(err)
				}
				if err := resolved.Validate(result.StructuredContent); err != nil {
					t.Fatalf("result does not match advertised schema: %v", err)
				}
			})
		}
	}
}

func TestAddToolArrayOutputSchemaReferences(t *testing.T) {
	for _, tc := range []struct {
		name   string
		schema string
		result string
	}{
		{"definitions", `{"type":"array","items":{"$ref":"#/$defs/order"},"$defs":{"order":{"type":"object","properties":{"id":{"type":"string"}},"required":["id"]}}}`, `[{"id":"ORD-1042"}]`},
		{"encoded reference", `{"type":"array","items":{"$ref":"#%2F$defs%2Forder"},"$defs":{"order":{"type":"string"}}}`, `["ORD-1042"]`},
		{"content schema", `{"type":"array","items":{"type":"string","contentMediaType":"application/json","contentSchema":{"$ref":"#/$defs/order"}},"$defs":{"order":{"type":"object","properties":{"id":{"type":"string"}},"required":["id"]}}}`, `["{\"id\":\"ORD-1042\"}"]`},
		{"recursive", `{"type":"array","items":{"anyOf":[{"type":"string"},{"$ref":"#"}]}}`, `["root",["child"]]`},
		{"schema ID", `{"$id":"https://example.com/orders","type":"array","items":{"$ref":"#/$defs/id"},"$defs":{"id":{"type":"string"}}}`, `["ORD-1042"]`},
		{"schema dialect", `{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"array","items":{"type":"string"}}`, `["ORD-1042"]`},
		{"default data", `{"type":"array","items":{"type":"object"},"default":[{"$ref":"#/items"}]}`, `[{"$ref":"#/items"}]`},
		{"formatted JSON", `{"type":"array","items":{"type":"string"}}`, `[ "ORD-1042" ]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var original map[string]any
			if err := json.Unmarshal([]byte(tc.schema), &original); err != nil {
				t.Fatal(err)
			}
			before, err := json.Marshal(original)
			if err != nil {
				t.Fatal(err)
			}
			server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
			mcptool.AddTool(server, stubFuncTool{
				name: "list_orders", schema: map[string]any{"type": "object"}, returnSchema: original,
				call: func(context.Context, string) (any, error) { return json.RawMessage(tc.result), nil },
			})
			session := connectInMemory(t, t.Context(), server)
			listed, err := session.ListTools(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			data, err := json.Marshal(listed.Tools[0].OutputSchema)
			if err != nil {
				t.Fatal(err)
			}
			var schema jsonschema.Schema
			if err := json.Unmarshal(data, &schema); err != nil {
				t.Fatal(err)
			}
			if dialect, _ := original["$schema"].(string); schema.Schema != dialect {
				t.Fatalf("schema dialect = %q, want %q", schema.Schema, dialect)
			}
			resolved, err := schema.Resolve(nil)
			if err != nil {
				t.Fatal(err)
			}
			result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "list_orders"})
			if err != nil {
				t.Fatal(err)
			}
			if err := resolved.Validate(result.StructuredContent); err != nil {
				t.Fatalf("result does not match wrapped schema: %v", err)
			}
			if len(result.Content) != 1 {
				t.Fatalf("expected one content item, got %d", len(result.Content))
			}
			if text, ok := result.Content[0].(*mcp.TextContent); !ok || text.Text != tc.result {
				t.Fatalf("content = %#v, want original JSON text %q", result.Content[0], tc.result)
			}
			after, err := json.Marshal(original)
			if err != nil {
				t.Fatal(err)
			}
			if string(after) != string(before) {
				t.Fatal("original output schema was mutated")
			}
			if tc.name == "default data" && string(schema.Properties["result"].Default) != `[{"$ref":"#/items"}]` {
				t.Fatalf("schema default was changed: %s", schema.Properties["result"].Default)
			}
		})
	}
}

func TestAddToolArrayOutputPreservesContentResults(t *testing.T) {
	for _, tc := range []struct {
		name    string
		result  any
		text    string
		isError bool
	}{
		{"native result", &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "native"}}}, "native", false},
		{"native content", &mcp.TextContent{Text: "native"}, "native", false},
		{"framework content", &message.TextContent{Text: "framework"}, "framework", false},
		{"error content", &message.ErrorContent{Message: "failed"}, "failed", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := callAddedTool(t, stubFuncTool{
				name: "list_orders", schema: map[string]any{"type": "object"},
				returnSchema: map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				call:         func(context.Context, string) (any, error) { return tc.result, nil },
			})
			if result.IsError != tc.isError || result.StructuredContent != nil || len(result.Content) != 1 {
				t.Fatalf("explicit content result was wrapped: %#v", result)
			}
			if text, ok := result.Content[0].(*mcp.TextContent); !ok || text.Text != tc.text {
				t.Fatalf("content = %#v, want text %q", result.Content[0], tc.text)
			}
		})
	}
}

func TestAddToolArrayOutputMarshalError(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result any
	}{
		{"invalid JSON", json.RawMessage(`[`)},
		{"non-finite number", []float64{math.Inf(1)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := callAddedTool(t, stubFuncTool{
				name: "array", schema: map[string]any{"type": "object"},
				returnSchema: map[string]any{"type": "array"},
				call:         func(context.Context, string) (any, error) { return tc.result, nil },
			})
			if !result.IsError || result.StructuredContent != nil {
				t.Fatalf("marshal failure reported as success: %#v", result)
			}
			if len(result.Content) != 1 {
				t.Fatalf("expected an error message, got %#v", result.Content)
			}
			if text, ok := result.Content[0].(*mcp.TextContent); !ok || !strings.Contains(text.Text, "marshaling array tool result") {
				t.Fatalf("missing marshal error detail: %#v", result.Content[0])
			}
		})
	}
}

func TestAddToolReturnsJSONTextResults(t *testing.T) {
	tests := []struct {
		name             string
		result           any
		wantText         string
		wantStructured   bool
		wantStructuredKV map[string]any
	}{
		{
			name:             "json object",
			result:           json.RawMessage(`{"key":"value","number":42}`),
			wantText:         `{"key":"value","number":42}`,
			wantStructured:   true,
			wantStructuredKV: map[string]any{"key": "value", "number": json.Number("42")},
		},
		{
			name:     "json array",
			result:   json.RawMessage(`[1,2,3,"four"]`),
			wantText: `[1,2,3,"four"]`,
		},
		{
			name:     "invalid json text",
			result:   json.RawMessage(`this is not valid json {`),
			wantText: `this is not valid json {`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := callAddedTool(t, stubFuncTool{
				name:         "json-result",
				description:  "returns json-shaped text",
				schema:       map[string]any{"type": "object"},
				returnSchema: map[string]any{"type": "object"},
				call: func(context.Context, string) (any, error) {
					return tt.result, nil
				},
			})

			if len(result.Content) != 1 {
				t.Fatalf("expected one content item, got %d", len(result.Content))
			}
			text, ok := result.Content[0].(*mcp.TextContent)
			if !ok {
				t.Fatalf("content is %T, want *mcp.TextContent", result.Content[0])
			}
			if text.Text != tt.wantText {
				t.Fatalf("text = %q, want %q", text.Text, tt.wantText)
			}
			if !tt.wantStructured {
				if result.StructuredContent != nil {
					t.Fatalf("StructuredContent = %#v, want nil", result.StructuredContent)
				}
				return
			}

			structured := mustMap(t, result.StructuredContent)
			for key, want := range tt.wantStructuredKV {
				if structured[key] != want {
					t.Fatalf("StructuredContent[%q] = %#v, want %#v", key, structured[key], want)
				}
			}
		})
	}
}

func TestAddToolReturnsDataAndMultipleContentResults(t *testing.T) {
	t.Run("data content", func(t *testing.T) {
		result := callAddedTool(t, stubFuncTool{
			name:         "image-result",
			description:  "returns image content",
			schema:       map[string]any{"type": "object"},
			returnSchema: map[string]any{"type": "object"},
			call: func(context.Context, string) (any, error) {
				return &message.DataContent{Data: "iVBORw0KGgo=", MediaType: "image/png"}, nil
			},
		})

		if len(result.Content) != 1 {
			t.Fatalf("expected one content item, got %d", len(result.Content))
		}
		image, ok := result.Content[0].(*mcp.ImageContent)
		if !ok {
			t.Fatalf("content is %T, want *mcp.ImageContent", result.Content[0])
		}
		if image.MIMEType != "image/png" {
			t.Fatalf("MIMEType = %q, want image/png", image.MIMEType)
		}
		if string(image.Data) != string(mustDecodeBase64(t, "iVBORw0KGgo=")) {
			t.Fatalf("image data = %q, want decoded PNG bytes", string(image.Data))
		}
	})

	t.Run("multiple content", func(t *testing.T) {
		result := callAddedTool(t, stubFuncTool{
			name:         "multiple-result",
			description:  "returns multiple content blocks",
			schema:       map[string]any{"type": "object"},
			returnSchema: map[string]any{"type": "object"},
			call: func(context.Context, string) (any, error) {
				return []message.Content{
					&message.TextContent{Text: "First text"},
					&message.TextContent{Text: `{"nested": true}`},
					&message.DataContent{Data: "SUQz", MediaType: "audio/mp3"},
				}, nil
			},
		})

		if len(result.Content) != 3 {
			t.Fatalf("expected three content items, got %d", len(result.Content))
		}
		if got := result.Content[0].(*mcp.TextContent).Text; got != "First text" {
			t.Fatalf("first text = %q, want First text", got)
		}
		if got := result.Content[1].(*mcp.TextContent).Text; got != `{"nested": true}` {
			t.Fatalf("second text = %q, want JSON text", got)
		}
		audio, ok := result.Content[2].(*mcp.AudioContent)
		if !ok {
			t.Fatalf("third content is %T, want *mcp.AudioContent", result.Content[2])
		}
		if audio.MIMEType != "audio/mp3" {
			t.Fatalf("audio MIMEType = %q, want audio/mp3", audio.MIMEType)
		}
		if string(audio.Data) != "ID3" {
			t.Fatalf("audio data = %q, want ID3", string(audio.Data))
		}
	})
}

// message.Contents is the named slice type (type Contents []Content) that
// Message.Contents is declared as. A Go type switch matches on dynamic type
// identity, so a message.Contents value must be handled explicitly; otherwise
// it misses the []message.Content branch, falls through to the JSON fallback,
// and collapses every block into a single TextContent (losing image/audio
// blocks and never setting IsError). This mirrors the .NET/Python behavior of
// iterating each content block individually.
func TestAddToolReturnsNamedContentsSlice(t *testing.T) {
	result := callAddedTool(t, stubFuncTool{
		name:         "named-contents-result",
		description:  "returns a message.Contents named slice",
		schema:       map[string]any{"type": "object"},
		returnSchema: map[string]any{"type": "object"},
		call: func(context.Context, string) (any, error) {
			return message.Contents{
				&message.TextContent{Text: "hi"},
				&message.DataContent{Data: "iVBORw0KGgo=", MediaType: "image/png"},
				&message.ErrorContent{Message: "boom"},
			}, nil
		},
	})

	if len(result.Content) != 3 {
		t.Fatalf("expected three content items, got %d", len(result.Content))
	}
	text, ok := result.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("first content is %T, want *mcp.TextContent", result.Content[0])
	}
	if text.Text != "hi" {
		t.Fatalf("first text = %q, want hi", text.Text)
	}
	image, ok := result.Content[1].(*mcp.ImageContent)
	if !ok {
		t.Fatalf("second content is %T, want *mcp.ImageContent", result.Content[1])
	}
	if image.MIMEType != "image/png" {
		t.Fatalf("image MIMEType = %q, want image/png", image.MIMEType)
	}
	if _, ok := result.Content[2].(*mcp.TextContent); !ok {
		t.Fatalf("third content is %T, want *mcp.TextContent", result.Content[2])
	}
	if !result.IsError {
		t.Fatal("IsError = false, want true (error content block present)")
	}
}

// A text-typed DataContent whose bytes are not valid UTF-8 must fall back to a
// binary Blob resource; putting invalid UTF-8 in Text corrupts it on transport.
func TestAddToolReturnsInvalidUTF8TextAsBlob(t *testing.T) {
	result := callAddedTool(t, stubFuncTool{
		name:         "bad-utf8-result",
		description:  "returns text media type with non-UTF-8 bytes",
		schema:       map[string]any{"type": "object"},
		returnSchema: map[string]any{"type": "object"},
		call: func(context.Context, string) (any, error) {
			// "//4=" is base64 for {0xff, 0xfe}, which is not valid UTF-8.
			return &message.DataContent{Name: "note.txt", Data: "//4=", MediaType: "text/plain"}, nil
		},
	})

	if len(result.Content) != 1 {
		t.Fatalf("expected one content item, got %d", len(result.Content))
	}
	embedded, ok := result.Content[0].(*mcp.EmbeddedResource)
	if !ok {
		t.Fatalf("content is %T, want *mcp.EmbeddedResource", result.Content[0])
	}
	if embedded.Resource.Text != "" {
		t.Errorf("Resource.Text = %q, want empty (non-UTF-8 must not be placed in Text)", embedded.Resource.Text)
	}
	if len(embedded.Resource.Blob) == 0 {
		t.Error("Resource.Blob is empty, want the raw non-UTF-8 bytes")
	}
}

func TestAddToolReturnsBinaryDataAsEmbeddedResource(t *testing.T) {
	result := callAddedTool(t, stubFuncTool{
		name:         "binary-result",
		description:  "returns binary content",
		schema:       map[string]any{"type": "object"},
		returnSchema: map[string]any{"type": "object"},
		call: func(context.Context, string) (any, error) {
			return &message.DataContent{Name: "file.bin", Data: "AQIDBA==", MediaType: "application/octet-stream"}, nil
		},
	})

	if len(result.Content) != 1 {
		t.Fatalf("expected one content item, got %d", len(result.Content))
	}
	embedded, ok := result.Content[0].(*mcp.EmbeddedResource)
	if !ok {
		t.Fatalf("content is %T, want *mcp.EmbeddedResource", result.Content[0])
	}
	if embedded.Resource.URI != "file.bin" || embedded.Resource.MIMEType != "application/octet-stream" {
		t.Fatalf("resource = (%q, %q), want file.bin application/octet-stream", embedded.Resource.URI, embedded.Resource.MIMEType)
	}
	if string(embedded.Resource.Blob) != string([]byte{1, 2, 3, 4}) {
		t.Fatalf("blob = %#v, want [1 2 3 4]", embedded.Resource.Blob)
	}
}

// A text DataContent must be surfaced as an MCP text resource (Resource.Text),
// not a binary Blob; the reverse mapping reads Resource.Text for text resources.
func TestAddToolReturnsTextDataAsTextResource(t *testing.T) {
	result := callAddedTool(t, stubFuncTool{
		name:         "text-result",
		description:  "returns text content",
		schema:       map[string]any{"type": "object"},
		returnSchema: map[string]any{"type": "object"},
		call: func(context.Context, string) (any, error) {
			// "hello" base64-encoded, with a text media type.
			return &message.DataContent{Name: "note.txt", Data: "aGVsbG8=", MediaType: "text/plain"}, nil
		},
	})

	if len(result.Content) != 1 {
		t.Fatalf("expected one content item, got %d", len(result.Content))
	}
	embedded, ok := result.Content[0].(*mcp.EmbeddedResource)
	if !ok {
		t.Fatalf("content is %T, want *mcp.EmbeddedResource", result.Content[0])
	}
	if embedded.Resource.Text != "hello" {
		t.Errorf("resource Text = %q, want %q", embedded.Resource.Text, "hello")
	}
	if len(embedded.Resource.Blob) != 0 {
		t.Errorf("text resource must not use Blob, got %#v", embedded.Resource.Blob)
	}
}

func TestCallReturnsEmptyAndStructuredOnlyMCPResults(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		result := callMCPResult(t, &mcp.CallToolResult{})
		if result != nil {
			t.Fatalf("result = %#v, want nil", result)
		}
	})

	t.Run("structured only", func(t *testing.T) {
		result := callMCPResult(t, &mcp.CallToolResult{StructuredContent: map[string]any{"key": "value", "number": 42}})
		contents, ok := result.(message.Contents)
		if !ok {
			t.Fatalf("result is %T, want message.Contents", result)
		}
		if len(contents) != 1 {
			t.Fatalf("expected one content item, got %d", len(contents))
		}
		text, ok := contents[0].(*message.TextContent)
		if !ok {
			t.Fatalf("content is %T, want *message.TextContent", contents[0])
		}
		if !strings.Contains(text.Text, `"key":"value"`) || !strings.Contains(text.Text, `"number":42`) {
			t.Fatalf("text = %q, want structured JSON object", text.Text)
		}
		rawResult, ok := text.Header().RawRepresentation.(*mcp.CallToolResult)
		if !ok {
			t.Fatalf("RawRepresentation is %T, want *mcp.CallToolResult", text.Header().RawRepresentation)
		}
		structured := mustMap(t, rawResult.StructuredContent)
		if structured["key"] != "value" || structured["number"] != json.Number("42") {
			t.Fatalf("raw structured content = %#v, want key/value and number 42", structured)
		}
	})
}

func TestCallConvertsMCPToolUseAndToolResultContent(t *testing.T) {
	result := callMCPResult(t, &mcp.CallToolResult{Content: []mcp.Content{
		&mcp.ToolUseContent{ //nolint:staticcheck // ToolUseContent is deprecated per SEP-2577 but remains functional during the deprecation window.
			ID:    "call-1",
			Name:  "calculator",
			Input: map[string]any{"x": 1},
			Meta:  mcp.Meta{"source": "assistant"},
		},
		&mcp.ToolResultContent{ //nolint:staticcheck // ToolResultContent is deprecated per SEP-2577 but remains functional during the deprecation window.
			ToolUseID:         "call-1",
			Content:           []mcp.Content{&mcp.TextContent{Text: "done", Meta: mcp.Meta{"source": "nested"}}},
			StructuredContent: map[string]any{"ok": true},
			IsError:           true,
			Meta:              mcp.Meta{"resultId": "result-1"},
		},
	}})

	contents, ok := result.(message.Contents)
	if !ok {
		t.Fatalf("result is %T, want message.Contents", result)
	}
	if len(contents) != 2 {
		t.Fatalf("expected two content items, got %d", len(contents))
	}
	toolUse := contents[0].(*message.TextContent)
	if !strings.Contains(toolUse.Text, `"name":"calculator"`) || !strings.Contains(toolUse.Text, `"id":"call-1"`) {
		t.Fatalf("tool use text = %q, want calculator call JSON", toolUse.Text)
	}
	rawToolUse, ok := toolUse.Header().RawRepresentation.(*mcp.ToolUseContent) //nolint:staticcheck // ToolUseContent is deprecated per SEP-2577 but remains functional during the deprecation window.
	if !ok {
		t.Fatalf("tool use RawRepresentation is %T, want *mcp.ToolUseContent", toolUse.Header().RawRepresentation)
	}
	if rawToolUse.ID != "call-1" || rawToolUse.Name != "calculator" {
		t.Fatalf("raw tool use = %#v, want id/name", rawToolUse)
	}
	input := mustMap(t, rawToolUse.Input)
	if !sameNumber(input["x"], 1) {
		t.Fatalf("tool use input = %#v, want x 1", input)
	}
	if rawToolUse.Meta["source"] != "assistant" {
		t.Fatalf("tool use meta = %#v, want source assistant", rawToolUse.Meta)
	}
	if toolUse.AdditionalProperties["source"] != "assistant" {
		t.Fatalf("tool use AdditionalProperties = %#v, want source assistant", toolUse.AdditionalProperties)
	}

	toolResult := contents[1].(*message.TextContent)
	if toolResult.Text != "done" {
		t.Fatalf("tool result text = %q, want done", toolResult.Text)
	}
	rawToolResult, ok := toolResult.Header().RawRepresentation.(*mcp.ToolResultContent) //nolint:staticcheck // ToolResultContent is deprecated per SEP-2577 but remains functional during the deprecation window.
	if !ok {
		t.Fatalf("tool result RawRepresentation is %T, want *mcp.ToolResultContent", toolResult.Header().RawRepresentation)
	}
	if rawToolResult.ToolUseID != "call-1" || rawToolResult.IsError != true {
		t.Fatalf("raw tool result = %#v, want id and error", rawToolResult)
	}
	structured := mustMap(t, rawToolResult.StructuredContent)
	if structured["ok"] != true {
		t.Fatalf("tool result structured content = %#v, want ok true", structured)
	}
	if rawToolResult.Meta["resultId"] != "result-1" {
		t.Fatalf("tool result meta = %#v, want resultId result-1", rawToolResult.Meta)
	}
	if toolResult.AdditionalProperties["source"] != "nested" || toolResult.AdditionalProperties["resultId"] != nil {
		t.Fatalf("tool result AdditionalProperties = %#v, want nested content metadata only", toolResult.AdditionalProperties)
	}
}

func callSingleMCPContent(t *testing.T, content mcp.Content) message.Content {
	t.Helper()
	result := callMCPResult(t, &mcp.CallToolResult{Content: []mcp.Content{content}})
	contents, ok := result.(message.Contents)
	if !ok {
		t.Fatalf("Call() result is %T, want message.Contents", result)
	}
	if len(contents) != 1 {
		t.Fatalf("expected one content item, got %d", len(contents))
	}
	return contents[0]
}

func callMCPResult(t *testing.T, callResult *mcp.CallToolResult) any {
	t.Helper()
	ctx := context.Background()
	server := mcp.NewServer(&mcp.Implementation{Name: "test-server", Version: "1.0.0"}, nil)
	server.AddTool(&mcp.Tool{
		Name:        "content",
		Description: "returns one MCP content block",
		InputSchema: map[string]any{"type": "object"},
	}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return callResult, nil
	})

	session := connectInMemory(t, ctx, server)
	tools, err := mcptool.ListTools(ctx, session)
	if err != nil {
		t.Fatalf("ListTools() error = %v", err)
	}
	funcTool := tools[0].(tool.FuncTool)
	result, err := funcTool.Call(ctx, `{}`)
	if err != nil {
		t.Fatalf("Call() error = %v", err)
	}
	return result
}

func callAddedTool(t *testing.T, stub stubFuncTool) *mcp.CallToolResult {
	t.Helper()
	ctx := context.Background()
	server := mcp.NewServer(&mcp.Implementation{Name: "test-server", Version: "1.0.0"}, nil)
	mcptool.AddTool(server, stub)
	session := connectInMemory(t, ctx, server)
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: stub.name, Arguments: map[string]any{}})
	if err != nil {
		t.Fatalf("CallTool() error = %v", err)
	}
	return result
}

func mustDecodeBase64(t *testing.T, value string) []byte {
	t.Helper()
	data, err := base64.StdEncoding.DecodeString(value)
	if err != nil {
		t.Fatalf("DecodeString(%q) error = %v", value, err)
	}
	return data
}

func mustMap(t *testing.T, value any) map[string]any {
	t.Helper()
	result, ok := value.(map[string]any)
	if !ok {
		t.Fatalf("value is %T, want map[string]any", value)
	}
	return result
}

func sameNumber(value any, want float64) bool {
	switch value := value.(type) {
	case int:
		return float64(value) == want
	case int64:
		return float64(value) == want
	case float64:
		return value == want
	default:
		return false
	}
}

func connectInMemory(t *testing.T, ctx context.Context, server *mcp.Server) *mcp.ClientSession {
	t.Helper()
	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server Connect() error = %v", err)
	}
	t.Cleanup(func() { _ = serverSession.Close() })

	clientSession, err := mcptool.Connect(ctx, clientTransport)
	if err != nil {
		t.Fatalf("client Connect() error = %v", err)
	}
	t.Cleanup(func() { _ = clientSession.Close() })
	return clientSession
}

func TestConnectLegacyStreamableHTTP(t *testing.T) {
	const version = "2025-11-25"
	server := mcp.NewServer(&mcp.Implementation{Name: "legacy", Version: "1.0.0"}, &mcp.ServerOptions{
		SupportedProtocolVersions: []string{version},
	})
	mcptool.AddTool(server, stubFuncTool{
		name:   "echo",
		schema: map[string]any{"type": "object"},
		call: func(context.Context, string) (any, error) {
			return "legacy result", nil
		},
	})
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil)
	getVersion := make(chan string, 1)
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			select {
			case getVersion <- r.Header.Get("Mcp-Protocol-Version"):
			default:
			}
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(httpServer.Close)
	session, err := mcptool.Connect(t.Context(), &mcp.StreamableClientTransport{Endpoint: httpServer.URL})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := session.Close(); err != nil {
			t.Error(err)
		}
	})
	if got := session.InitializeResult().ProtocolVersion; got != version {
		t.Fatalf("protocol version = %q, want %q", got, version)
	}
	select {
	case got := <-getVersion:
		if got != version {
			t.Fatalf("standalone SSE protocol header = %q, want %q", got, version)
		}
	default:
		t.Fatal("Connect did not establish the standalone server-event stream")
	}
	tools, err := mcptool.ListTools(t.Context(), session)
	if err != nil {
		t.Fatal(err)
	}
	result, err := findFuncTool(t, tools, "echo").Call(t.Context(), `{}`)
	if err != nil {
		t.Fatal(err)
	}
	if got := mustTextResult(t, result); got != "legacy result" {
		t.Fatalf("result = %q, want legacy result", got)
	}
	foundSession := false
	for serverSession := range server.Sessions() {
		foundSession = true
		if err := serverSession.Ping(t.Context(), nil); err != nil {
			t.Fatalf("server-initiated ping: %v", err)
		}
	}
	if !foundSession {
		t.Fatal("server has no active session")
	}
}

// A tool exposed via AddTool may return a typed-nil message.Content (e.g. a
// (*message.ErrorContent)(nil)). Converting that to an MCP result must not
// panic the server handler; it degrades to a "null" text result.
func TestAddToolTypedNilContentDoesNotPanic(t *testing.T) {
	ctx := context.Background()
	server := mcp.NewServer(&mcp.Implementation{Name: "test-server", Version: "1.0.0"}, nil)
	mcptool.AddTool(server, stubFuncTool{
		name:        "typednil",
		description: "returns a typed-nil content",
		schema:      map[string]any{"type": "object"},
		call: func(context.Context, string) (any, error) {
			var ec *message.ErrorContent
			return ec, nil // typed-nil message.Content
		},
	})

	session := connectInMemory(t, ctx, server)
	tools, err := mcptool.ListTools(ctx, session)
	if err != nil {
		t.Fatalf("ListTools() error = %v", err)
	}
	funcTool, ok := tools[0].(tool.FuncTool)
	if !ok {
		t.Fatalf("listed tool is %T, want tool.FuncTool", tools[0])
	}

	result, err := funcTool.Call(ctx, `{}`) // must not panic or error
	if err != nil {
		t.Fatalf("Call() error = %v", err)
	}
	contents, ok := result.(message.Contents)
	if !ok || len(contents) != 1 {
		t.Fatalf("Call() result = %#v, want one content item", result)
	}
	text, ok := contents[0].(*message.TextContent)
	if !ok || !strings.Contains(text.Text, "null") {
		t.Fatalf("content = %#v, want a TextContent containing \"null\"", contents[0])
	}
}

// TestPackageDocNoWebSocket guards against re-introducing the inaccurate
// claim that mcptool supports a WebSocket transport. Connect only wraps an
// mcp.Transport supplied by the pinned go-sdk, which offers stdio and HTTP
// (SSE / streamable HTTP) transports but no WebSocket transport.
func TestPackageDocNoWebSocket(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("ReadDir(.) error = %v", err)
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(".", name))
		if err != nil {
			t.Fatalf("ReadFile(%s) error = %v", name, err)
		}
		if strings.Contains(strings.ToLower(string(data)), "websocket") {
			t.Errorf("%s mentions WebSocket, but the go-sdk provides no WebSocket transport", name)
		}
	}
}
