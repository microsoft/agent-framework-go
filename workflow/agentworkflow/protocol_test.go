// Copyright (c) Microsoft. All rights reserved.

package agentworkflow_test

import (
	"reflect"
	"testing"

	"github.com/microsoft/agent-framework-go/message"
	"github.com/microsoft/agent-framework-go/workflow"
	"github.com/microsoft/agent-framework-go/workflow/agentworkflow"
)

func TestIsChatProtocol(t *testing.T) {
	msgs := reflect.TypeFor[[]*message.Message]()
	token := reflect.TypeFor[workflow.TurnToken]()
	tests := []struct {
		name          string
		descriptor    workflow.ProtocolDescriptor
		allowCatchAll bool
		want          bool
	}{
		{"messages and token", workflow.ProtocolDescriptor{Accepts: []reflect.Type{msgs, token}}, false, true},
		{"messages only", workflow.ProtocolDescriptor{Accepts: []reflect.Type{msgs}}, false, false},
		{"token only", workflow.ProtocolDescriptor{Accepts: []reflect.Type{token}}, true, false},
		{"empty", workflow.ProtocolDescriptor{}, true, false},
		{"catch-all rejected by default", workflow.ProtocolDescriptor{AcceptsAll: true}, false, false},
		{"catch-all allowed", workflow.ProtocolDescriptor{AcceptsAll: true}, true, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := agentworkflow.IsChatProtocol(tt.descriptor, tt.allowCatchAll); got != tt.want {
				t.Fatalf("IsChatProtocol() = %v, want %v", got, tt.want)
			}
			err := agentworkflow.ValidateChatProtocol(tt.descriptor, tt.allowCatchAll)
			if (err == nil) != tt.want {
				t.Fatalf("ValidateChatProtocol() error = %v, want success %v", err, tt.want)
			}
		})
	}
}
