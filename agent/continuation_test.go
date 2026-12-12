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

func TestProviderContinuationToken_JSONRoundtrip(t *testing.T) {
	a, _, pending := issueTestContinuation(t, message.NewText("input"))
	data, err := json.Marshal(pending)
	if err != nil {
		t.Fatal(err)
	}
	var restored ResponseUpdate
	if err := json.Unmarshal(data, &restored); err != nil {
		t.Fatal(err)
	}
	if restored.ContinuationToken != testProviderCursor {
		t.Fatalf("token after JSON round trip = %q, want provider cursor", restored.ContinuationToken)
	}
	response, err := a.Run(t.Context(), nil, WithContinuationToken(restored.ContinuationToken), Stream(true)).Collect()
	if err != nil || response.String() != " done" {
		t.Fatalf("resume from JSON update: response=%q, err=%v", response, err)
	}
}

func TestContinuationDoesNotSerializeTranscript(t *testing.T) {
	input := message.NewText("original input")
	input.AdditionalProperties = map[string]any{"not serializable": make(chan struct{})}
	a, s, pending := issueTestContinuation(t, input)
	if pending.ContinuationToken != testProviderCursor {
		t.Fatal("the agent changed the provider's cursor")
	}
	if _, err := a.Run(t.Context(), nil, WithSession(s), WithContinuationToken(pending.ContinuationToken), Stream(true)).Collect(); err != nil {
		t.Fatal(err)
	}
	history, err := s.InMemoryHistory("")
	if err != nil || len(history) != 1 || history[0].String() != " done" {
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
	if initial.ContinuationToken != "cursor" {
		t.Fatal("polling did not return the provider's cursor")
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
