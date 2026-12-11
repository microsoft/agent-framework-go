// Copyright (c) Microsoft. All rights reserved.

package agent_test

import (
	"testing"

	"github.com/microsoft/agent-framework-go/agent"
)

type propsA struct{ Name string }
type propsB struct{ ID int }

func TestAdditionalProperties(t *testing.T) {
	props := map[string]any{}
	a := &propsA{Name: "a"}
	if err := agent.AddProperty(props, a); err != nil {
		t.Fatal(err)
	}
	if err := agent.AddProperty(props, &propsA{Name: "dup"}); err == nil {
		t.Fatal("expected duplicate error")
	}
	if agent.TryAddProperty(props, &propsA{Name: "dup"}) {
		t.Fatal("TryAddProperty replaced existing value")
	}
	if got, ok := agent.GetProperty[*propsA](props); !ok || got != a {
		t.Fatalf("GetProperty = %v, %v", got, ok)
	}
	for _, ok := range []bool{
		agent.TryAddProperty(props, propsB{ID: 1}),
		agent.TryAddProperty(props, "s"),
		agent.TryAddProperty(props, 42),
	} {
		if !ok {
			t.Fatal("TryAddProperty failed for distinct type")
		}
	}
	if len(props) != 4 {
		t.Fatalf("len = %d, want 4", len(props))
	}
	if s, ok := agent.GetProperty[string](props); !ok || s != "s" {
		t.Fatalf("string = %q, %v", s, ok)
	}
	if n, ok := agent.GetProperty[int](props); !ok || n != 42 {
		t.Fatalf("int = %d, %v", n, ok)
	}
	if _, ok := agent.GetProperty[propsA](props); ok {
		t.Fatal("value type propsA must not match *propsA entry")
	}
	if _, ok := agent.GetProperty[float64](props); ok {
		t.Fatal("missing type found")
	}
	if !agent.HasProperty[propsB](props) || agent.HasProperty[float64](props) {
		t.Fatal("HasProperty wrong")
	}
	if !agent.RemoveProperty[propsB](props) || agent.RemoveProperty[propsB](props) {
		t.Fatal("RemoveProperty wrong")
	}
	if agent.HasProperty[propsB](props) {
		t.Fatal("propsB still present")
	}
}
