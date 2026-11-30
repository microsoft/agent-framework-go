// Copyright (c) Microsoft. All rights reserved.

package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"iter"
	"testing"

	"github.com/microsoft/agent-framework-go/message"
)

func sessionJSON(t *testing.T, s *Session) []byte {
	t.Helper()
	data, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func continuationPortFixture(t *testing.T) (string, []*message.Message, []*ResponseUpdate) {
	t.Helper()
	inputs := []*message.Message{message.NewText("Hello!"), message.NewText("How are you?")}
	updates := []*ResponseUpdate{
		{Role: message.RoleAssistant, Contents: message.Contents{&message.TextContent{Text: "I'm fine, thank you."}}},
		{Role: message.RoleAssistant, Contents: message.Contents{&message.TextContent{Text: "How can I assist you today?"}}},
	}
	token, err := wrapContinuationToken(string([]byte{1, 2, 3, 4, 5}), inputs, updates)
	if err != nil {
		t.Fatal(err)
	}
	return token, inputs, updates
}

func assertContinuationPortState(t *testing.T, state continuationTokenState, inputs []*message.Message, updates []*ResponseUpdate) {
	t.Helper()
	if state.InnerToken != string([]byte{1, 2, 3, 4, 5}) {
		t.Fatalf("inner token = %q, want original token bytes", state.InnerToken)
	}
	if len(state.InputMessages) != len(inputs) || len(state.ResponseUpdates) != len(updates) {
		t.Fatalf("message/update counts = %d/%d, want %d/%d", len(state.InputMessages), len(state.ResponseUpdates), len(inputs), len(updates))
	}
	for i, input := range inputs {
		got := state.InputMessages[i]
		if got.Role != input.Role || got.String() != input.String() {
			t.Errorf("input %d = (%q, %q), want (%q, %q)", i, got.Role, got.String(), input.Role, input.String())
		}
	}
	for i, update := range updates {
		got := state.ResponseUpdates[i]
		if got.Role != update.Role || got.String() != update.String() {
			t.Errorf("update %d = (%q, %q), want (%q, %q)", i, got.Role, got.String(), update.Role, update.String())
		}
	}
}

func TestContinuationToken_EncodedRoundtrip(t *testing.T) {
	token, inputs, updates := continuationPortFixture(t)
	state, err := parseContinuationToken(token)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := wrapContinuationToken(state.InnerToken, state.InputMessages, state.ResponseUpdates)
	if err != nil {
		t.Fatal(err)
	}
	if encoded != token {
		t.Fatalf("encoded token = %q, want %q", encoded, token)
	}
	assertContinuationPortState(t, state, inputs, updates)
}

const testProviderCursor = "\x01\x02\x03\x04\x05"

func issueTestContinuation(t *testing.T, input *message.Message) (*Agent, *Session, *ResponseUpdate) {
	t.Helper()
	a := New(ProviderConfig{Run: func(_ context.Context, _ []*message.Message, opts ...Option) iter.Seq2[*ResponseUpdate, error] {
		return func(yield func(*ResponseUpdate, error) bool) {
			if cursor, ok := GetOption(opts, WithContinuationToken); ok {
				if cursor != testProviderCursor {
					t.Fatal("provider did not receive its issued cursor")
				}
				yield(&ResponseUpdate{Role: message.RoleAssistant, Contents: message.NewText(" done").Contents}, nil)
				return
			}
			yield(&ResponseUpdate{Role: message.RoleAssistant, Contents: message.NewText("partial").Contents, ContinuationToken: testProviderCursor}, nil)
		}
	}}, Config{})
	s := &Session{}
	for update, err := range a.RunMessage(t.Context(), input, WithSession(s), Stream(true)) {
		if err != nil {
			t.Fatal(err)
		}
		return a, s, update
	}
	t.Fatal("expected a pending update")
	return nil, nil, nil
}

func TestContinuationToken_JSONRoundtrip(t *testing.T) {
	a, s, pending := issueTestContinuation(t, message.NewText("input"))
	data, err := json.Marshal(pending)
	if err != nil {
		t.Fatal(err)
	}
	var restored ResponseUpdate
	if err := json.Unmarshal(data, &restored); err != nil {
		t.Fatal(err)
	}
	response, err := a.Run(t.Context(), nil, WithSession(s), WithContinuationToken(restored.ContinuationToken), Stream(true)).Collect()
	if err != nil || response.String() != " done" {
		t.Fatalf("resume from JSON update: response=%q, err=%v", response, err)
	}
}

func TestContinuationCheckpointFreezesTranscript(t *testing.T) {
	input := message.NewText("original input")
	a, s, pending := issueTestContinuation(t, input)
	input.Contents[0].(*message.TextContent).Text = "edited input"
	pending.Contents[0].(*message.TextContent).Text = "edited update"
	if _, err := a.Run(t.Context(), nil, WithSession(s), WithContinuationToken(pending.ContinuationToken), Stream(true)).Collect(); err != nil {
		t.Fatal(err)
	}
	history, err := s.InMemoryHistory("")
	if err != nil || len(history) != 2 || history[0].String() != "original input" || history[1].String() != "partial done" {
		t.Fatalf("resumed history = %v, err = %v", history, err)
	}
}

func TestContinuationRetryAfterInterruption(t *testing.T) {
	var attempts int
	interrupted := errors.New("interrupted")
	a := New(ProviderConfig{Run: func(_ context.Context, _ []*message.Message, opts ...Option) iter.Seq2[*ResponseUpdate, error] {
		return func(yield func(*ResponseUpdate, error) bool) {
			cursor, resuming := GetOption(opts, WithContinuationToken)
			if !resuming {
				yield(&ResponseUpdate{ContinuationToken: "cursor"}, nil)
				return
			}
			if cursor != "cursor" {
				t.Fatal("provider did not receive its issued cursor")
			}
			attempts++
			if attempts == 1 {
				yield(nil, interrupted)
				return
			}
			yield(&ResponseUpdate{Contents: message.NewText("done").Contents}, nil)
		}
	}}, Config{})
	s := &Session{}
	initial, err := a.RunText(t.Context(), "input", WithSession(s), AllowBackgroundResponses(true)).Collect()
	if err != nil {
		t.Fatal(err)
	}
	if initial.ContinuationToken == "" {
		t.Fatal("expected a pending response")
	}
	resume := func() (*Response, error) {
		return a.Run(t.Context(), nil, WithSession(s), WithContinuationToken(initial.ContinuationToken)).Collect()
	}
	before := sessionJSON(t, s)
	if _, err := resume(); !errors.Is(err, interrupted) {
		t.Fatalf("first poll: %v, want the interruption", err)
	}
	if !bytes.Equal(before, sessionJSON(t, s)) {
		t.Fatal("interrupted poll changed the session")
	}
	response, err := resume()
	if err != nil {
		t.Fatalf("retry after interruption: %v", err)
	}
	if got := response.String(); got != "done" || attempts != 2 {
		t.Fatalf("response = %q after %d polls, want %q after two", got, attempts, "done")
	}
}
