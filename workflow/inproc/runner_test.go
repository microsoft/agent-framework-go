// Copyright (c) Microsoft. All rights reserved.

package inproc

import (
	"reflect"
	"testing"

	"github.com/microsoft/agent-framework-go/workflow"
)

func TestRunnerEnqueueMessageUntypedExternalResponseDeclaredAsAnyUsesMessagePath(t *testing.T) {
	start := workflow.NewExecutor("start", func(any) {}).Bind()
	wf, err := workflow.NewBuilder(start).Build()
	if err != nil {
		t.Fatal(err)
	}
	runner, err := createTopLevelRunner(wf, nil, "session", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runner.RequestEndRun(t.Context()) })

	accepted, err := runner.EnqueueMessageUntyped(
		t.Context(),
		&workflow.ExternalResponse{},
		reflect.TypeFor[any](),
	)
	if err != nil || !accepted {
		t.Fatalf("EnqueueMessageUntyped() = (%v, %v), want (true, nil)", accepted, err)
	}
}

func TestSubworkflowHostExecutor_CheckAndUnqualifyResponse_PreservesPendingOnMismatch(t *testing.T) {
	original := workflow.RequestPortInfo{
		PortID:       "ask",
		RequestType:  workflow.NewTypeID(reflect.TypeFor[string]()),
		ResponseType: workflow.NewTypeID(reflect.TypeFor[string]()),
	}
	host := &subworkflowHostExecutor{id: "child"}
	host.pendingResponsePorts.Store("req-1", original)

	for _, portID := range []string{"other.wrong", "ask", ""} {
		resp := &workflow.ExternalResponse{
			RequestID: "req-1",
			PortInfo: workflow.RequestPortInfo{
				PortID:       portID,
				RequestType:  original.RequestType,
				ResponseType: original.ResponseType,
			},
		}
		if got, ok := host.checkAndUnqualifyResponse(resp); ok || got != nil {
			t.Fatalf("port %q: got (%#v, %v), want (nil, false)", portID, got, ok)
		}
		if _, exists := host.pendingResponsePorts.Load("req-1"); !exists {
			t.Fatalf("port %q: pending request was consumed on mismatch", portID)
		}
	}

	valid := &workflow.ExternalResponse{
		RequestID: "req-1",
		PortInfo: workflow.RequestPortInfo{
			PortID:       "child.ask",
			RequestType:  original.RequestType,
			ResponseType: original.ResponseType,
		},
	}
	got, ok := host.checkAndUnqualifyResponse(valid)
	if !ok || got == nil {
		t.Fatalf("valid response: got (%#v, %v), want accepted", got, ok)
	}
	if got.PortInfo != original {
		t.Fatalf("unqualified PortInfo = %#v, want %#v", got.PortInfo, original)
	}
	if _, exists := host.pendingResponsePorts.Load("req-1"); exists {
		t.Fatal("pending request was not removed after valid response")
	}
}
