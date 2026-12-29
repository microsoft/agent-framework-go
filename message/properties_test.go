// Copyright (c) Microsoft. All rights reserved.

package message_test

import (
	"testing"

	"github.com/microsoft/agent-framework-go/message"
)

type propA struct{ N int }
type propB struct{ N int }

func TestTypedProperties(t *testing.T) {
	props := map[string]any{}

	if message.HasProperty[propA](props) {
		t.Fatal("unexpected property")
	}
	if err := message.AddProperty(props, propA{1}); err != nil {
		t.Fatal(err)
	}
	if err := message.AddProperty(props, propA{2}); err == nil {
		t.Fatal("expected duplicate error")
	}
	if message.TryAddProperty(props, propA{3}) {
		t.Fatal("TryAdd replaced existing value")
	}
	if !message.TryAddProperty(props, propB{4}) {
		t.Fatal("TryAdd failed for new type")
	}
	if got, ok := message.GetProperty[propA](props); !ok || got.N != 1 {
		t.Fatalf("got %v, %v", got, ok)
	}
	if got, ok := message.GetProperty[propB](props); !ok || got.N != 4 {
		t.Fatalf("got %v, %v", got, ok)
	}
	if !message.HasProperty[propA](props) {
		t.Fatal("expected property")
	}
	if !message.RemoveProperty[propA](props) || message.RemoveProperty[propA](props) {
		t.Fatal("unexpected remove result")
	}
	if _, ok := message.GetProperty[propA](props); ok {
		t.Fatal("property still present")
	}
}

func TestGetPropertyMismatchedOrNil(t *testing.T) {
	props := map[string]any{message.PropertyKey[propA](): "wrong", message.PropertyKey[*propB](): nil}
	if _, ok := message.GetProperty[propA](props); ok {
		t.Fatal("expected type mismatch to fail")
	}
	if _, ok := message.GetProperty[*propB](props); ok {
		t.Fatal("expected nil pointer to be reported absent")
	}
	if _, ok := message.GetProperty[propA](nil); ok {
		t.Fatal("nil map")
	}
}
