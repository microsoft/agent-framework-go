// Copyright (c) Microsoft. All rights reserved.

package agentworkflow

import (
	"errors"
	"reflect"
	"slices"

	"github.com/microsoft/agent-framework-go/workflow"
)

var turnTokenType = reflect.TypeFor[workflow.TurnToken]()

// IsChatProtocol reports whether descriptor represents the agent workflow chat
// protocol: it accepts both [[]*message.Message] and [workflow.TurnToken].
// When allowCatchAll is true, a descriptor with a catch-all handler also
// qualifies.
func IsChatProtocol(descriptor workflow.ProtocolDescriptor, allowCatchAll bool) bool {
	if allowCatchAll && descriptor.AcceptsAll {
		return true
	}
	return slices.Contains(descriptor.Accepts, messagesSliceType) &&
		slices.Contains(descriptor.Accepts, turnTokenType)
}

// ValidateChatProtocol returns an error if descriptor does not satisfy
// [IsChatProtocol] with the same allowCatchAll value.
func ValidateChatProtocol(descriptor workflow.ProtocolDescriptor, allowCatchAll bool) error {
	if !IsChatProtocol(descriptor, allowCatchAll) {
		return errors.New("workflow does not support the chat protocol: it must accept at least []*message.Message and workflow.TurnToken as input")
	}
	return nil
}
