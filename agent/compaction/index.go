// Copyright (c) Microsoft. All rights reserved.

package compaction

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/microsoft/agent-framework-go/message"
)

// TokenCounter counts tokens for text-bearing content.
type TokenCounter interface {
	// CountTokens returns the token count for text content.
	CountTokens(string) int
}

// MessageIndex groups a flat message list into atomic units and tracks compaction metrics.
//
// Groups may be marked as excluded without being removed, allowing strategies to project a compacted
// message list while preserving the original grouped history for diagnostics and storage. Metrics are
// available for all groups and for the included, non-excluded subset.
type MessageIndex struct {
	// Groups is the ordered list of message groups in the index.
	Groups []*MessageGroup

	// TokenCounter is used to compute token counts for newly created groups.
	// When nil, token counts are estimated from byte counts.
	TokenCounter TokenCounter `json:"-"`

	currentTurn          int
	lastProcessedMessage *message.Message
}

// NewMessageIndex creates a message index from pre-built groups.
//
// The index restores its turn counter and last processed message from the provided groups so it can
// continue incremental updates when new messages are appended.
func NewMessageIndex(groups []*MessageGroup, tokenCounter TokenCounter) *MessageIndex {
	index := &MessageIndex{
		Groups:       groups,
		TokenCounter: tokenCounter,
	}
	for _, group := range slices.Backward(groups) {
		if index.lastProcessedMessage == nil && group.isRaw() && len(group.Messages) > 0 {
			index.lastProcessedMessage = group.Messages[len(group.Messages)-1]
		}
		if group.TurnIndex != nil {
			index.currentTurn = *group.TurnIndex
			if index.lastProcessedMessage != nil {
				break
			}
		}
	}
	return index
}

// CreateMessageIndex creates a message index from a flat message list.
//
// The grouping algorithm preserves system messages, user turns, assistant text, summaries, and
// assistant tool-call/result pairs as logical groups.
func CreateMessageIndex(messages []*message.Message, tokenCounter TokenCounter) *MessageIndex {
	index := NewMessageIndex(nil, tokenCounter)
	index.appendFromMessages(messages, 0)
	return index
}

// Update appends new messages from either the full history or the compacted
// projection. For partially trimmed histories it looks for the last processed
// message and rebuilds the index if that boundary was lost.
// When both histories match, message pointers and IDs distinguish repeated
// exchanges. If identity is also ambiguous, Update consumes the longer prefix.
func (index *MessageIndex) Update(messages []*message.Message) {
	raw := index.matchingPrefix(messages, (*MessageGroup).isRaw)
	projected := index.matchingPrefix(messages, (*MessageGroup).isIncluded)
	match := raw
	if projected.identities > raw.identities || (projected.identities == raw.identities && projected.length > raw.length) {
		match = projected
	}
	if match.length > 0 {
		index.appendFromMessages(messages, match.length)
		return
	}

	// A partially trimmed history may still contain the previous boundary.
	if index.lastProcessedMessage != nil && len(messages) > 0 {
		expected := index.includedRawMessageCount() - 1
		if expected >= 0 && expected < len(messages) && sameIndexedMessage(messages[expected], index.lastProcessedMessage) {
			index.appendFromMessages(messages, expected+1)
			return
		}
		for i := len(messages) - 1; i > expected; i-- {
			if sameIndexedMessage(messages[i], index.lastProcessedMessage) {
				index.appendFromMessages(messages, i+1)
				return
			}
		}
	}
	index.Groups = nil
	index.currentTurn = 0
	index.lastProcessedMessage = nil
	index.appendFromMessages(messages, 0)
}

type prefixMatch struct {
	length     int
	identities int
}

func (index *MessageIndex) matchingPrefix(messages []*message.Message, include func(*MessageGroup) bool) prefixMatch {
	var match prefixMatch
	for _, group := range index.Groups {
		if !include(group) {
			continue
		}
		for _, indexed := range group.Messages {
			if match.length == len(messages) || !sameIndexedMessage(indexed, messages[match.length]) {
				return prefixMatch{}
			}
			incoming := messages[match.length]
			if indexed == incoming || (indexed.ID != "" && indexed.ID == incoming.ID) {
				match.identities++
			}
			match.length++
		}
	}
	return match
}

// A summary and an ordinary reply with identical text occupy different groups.
func sameIndexedMessage(a, b *message.Message) bool {
	return a == b || (messageContentEqual(a, b) && isSummaryMessage(a) == isSummaryMessage(b))
}

func (index *MessageIndex) appendFromMessages(messages []*message.Message, startIndex int) {
	for i := startIndex; i < len(messages); {
		msg := messages[i]
		switch {
		case msg.Role == message.RoleSystem:
			index.Groups = append(index.Groups, index.createGroup(GroupKindSystem, []*message.Message{msg}, nil))
			i++
		case msg.Role == message.RoleUser:
			index.currentTurn++
			turnIndex := index.currentTurn
			index.Groups = append(index.Groups, index.createGroup(GroupKindUser, []*message.Message{msg}, &turnIndex))
			i++
		case msg.Role == message.RoleAssistant && hasToolCalls(msg):
			turnIndex := index.currentTurn
			groupMessages := []*message.Message{msg}
			i++
			for i < len(messages) && (messages[i].Role == message.RoleTool || (messages[i].Role == message.RoleAssistant && hasOnlyReasoning(messages[i]))) {
				groupMessages = append(groupMessages, messages[i])
				i++
			}
			index.Groups = append(index.Groups, index.createGroup(GroupKindToolCall, groupMessages, &turnIndex))
		case msg.Role == message.RoleAssistant && isSummaryMessage(msg):
			turnIndex := index.currentTurn
			group := index.AddGroup(GroupKindSummary, []*message.Message{msg}, &turnIndex)
			group.InputSummary = true
			i++
		case msg.Role == message.RoleAssistant && hasOnlyReasoning(msg):
			lookahead := i + 1
			for lookahead < len(messages) && messages[lookahead].Role == message.RoleAssistant && hasOnlyReasoning(messages[lookahead]) {
				lookahead++
			}
			if lookahead < len(messages) && messages[lookahead].Role == message.RoleAssistant && hasToolCalls(messages[lookahead]) {
				turnIndex := index.currentTurn
				groupMessages := slices.Clone(messages[i : lookahead+1])
				i = lookahead + 1
				for i < len(messages) && (messages[i].Role == message.RoleTool || (messages[i].Role == message.RoleAssistant && hasOnlyReasoning(messages[i]))) {
					groupMessages = append(groupMessages, messages[i])
					i++
				}
				index.Groups = append(index.Groups, index.createGroup(GroupKindToolCall, groupMessages, &turnIndex))
			} else {
				turnIndex := index.currentTurn
				index.Groups = append(index.Groups, index.createGroup(GroupKindAssistantText, []*message.Message{msg}, &turnIndex))
				i++
			}
		default:
			turnIndex := index.currentTurn
			index.Groups = append(index.Groups, index.createGroup(GroupKindAssistantText, []*message.Message{msg}, &turnIndex))
			i++
		}
	}
	if startIndex < len(messages) {
		index.lastProcessedMessage = messages[len(messages)-1]
	}
}

// InsertGroup creates and inserts a group at the specified index.
func (index *MessageIndex) InsertGroup(at int, kind GroupKind, messages []*message.Message, turnIndex *int) *MessageGroup {
	group := index.createGroup(kind, messages, turnIndex)
	index.Groups = slices.Insert(index.Groups, at, group)
	return group
}

// AddGroup creates and appends a group to the end of the index.
func (index *MessageIndex) AddGroup(kind GroupKind, messages []*message.Message, turnIndex *int) *MessageGroup {
	group := index.createGroup(kind, messages, turnIndex)
	index.Groups = append(index.Groups, group)
	return group
}

// IncludedMessages returns messages from groups that are not excluded.
func (index *MessageIndex) IncludedMessages() []*message.Message {
	var messages []*message.Message
	for _, group := range index.Groups {
		if group.isIncluded() {
			messages = append(messages, group.Messages...)
		}
	}
	return messages
}

// AllMessages returns messages from all groups, including excluded groups.
func (index *MessageIndex) AllMessages() []*message.Message {
	var messages []*message.Message
	for _, group := range index.Groups {
		messages = append(messages, group.Messages...)
	}
	return messages
}

// TotalGroupCount returns the number of groups, including excluded groups.
func (index *MessageIndex) TotalGroupCount() int { return len(index.Groups) }

// TotalMessageCount returns the number of messages across all groups, including excluded groups.
func (index *MessageIndex) TotalMessageCount() int {
	var total int
	for _, group := range index.Groups {
		total += group.MessageCount
	}
	return total
}

// TotalByteCount returns the UTF-8 byte count across all groups, including excluded groups.
func (index *MessageIndex) TotalByteCount() int {
	var total int
	for _, group := range index.Groups {
		total += group.ByteCount
	}
	return total
}

// TotalTokenCount returns the token count across all groups, including excluded groups.
func (index *MessageIndex) TotalTokenCount() int {
	var total int
	for _, group := range index.Groups {
		total += group.TokenCount
	}
	return total
}

// IncludedGroupCount returns the number of groups that are not excluded.
func (index *MessageIndex) IncludedGroupCount() int {
	var total int
	for _, group := range index.Groups {
		if group.isIncluded() {
			total++
		}
	}
	return total
}

// IncludedMessageCount returns the number of messages across non-excluded groups.
func (index *MessageIndex) IncludedMessageCount() int {
	var total int
	for _, group := range index.Groups {
		if group.isIncluded() {
			total += group.MessageCount
		}
	}
	return total
}

// IncludedByteCount returns the UTF-8 byte count across non-excluded groups.
func (index *MessageIndex) IncludedByteCount() int {
	var total int
	for _, group := range index.Groups {
		if group.isIncluded() {
			total += group.ByteCount
		}
	}
	return total
}

// IncludedTokenCount returns the token count across non-excluded groups.
func (index *MessageIndex) IncludedTokenCount() int {
	var total int
	for _, group := range index.Groups {
		if group.isIncluded() {
			total += group.TokenCount
		}
	}
	return total
}

// TotalTurnCount returns the number of user turns across all groups.
func (index *MessageIndex) TotalTurnCount() int {
	seen := make(map[int]bool)
	for _, group := range index.Groups {
		if group.TurnIndex != nil && *group.TurnIndex > 0 {
			seen[*group.TurnIndex] = true
		}
	}
	return len(seen)
}

// IncludedTurnCount returns the number of user turns with at least one non-excluded group.
func (index *MessageIndex) IncludedTurnCount() int {
	seen := make(map[int]bool)
	for _, group := range index.Groups {
		if group.isIncluded() && group.TurnIndex != nil && *group.TurnIndex > 0 {
			seen[*group.TurnIndex] = true
		}
	}
	return len(seen)
}

// IncludedNonSystemGroupCount returns the number of non-system groups that are not excluded.
func (index *MessageIndex) IncludedNonSystemGroupCount() int {
	var total int
	for _, group := range index.Groups {
		if group.isIncludedNonSystem() {
			total++
		}
	}
	return total
}

// RawMessageCount returns the number of original messages represented by the index.
//
// It includes summaries supplied in the input and excludes summaries inserted by compaction.
func (index *MessageIndex) RawMessageCount() int {
	var total int
	for _, group := range index.Groups {
		if group.isRaw() {
			total += group.MessageCount
		}
	}
	return total
}

func (index *MessageIndex) includedRawMessageCount() int {
	var total int
	for _, group := range index.Groups {
		if group.isIncluded() && group.isRaw() {
			total += group.MessageCount
		}
	}
	return total
}

// TurnGroups returns all groups that belong to the specified user turn.
func (index *MessageIndex) TurnGroups(turnIndex int) []*MessageGroup {
	var groups []*MessageGroup
	for _, group := range index.Groups {
		if group.TurnIndex != nil && *group.TurnIndex == turnIndex {
			groups = append(groups, group)
		}
	}
	return groups
}

func (index *MessageIndex) createGroup(kind GroupKind, messages []*message.Message, turnIndex *int) *MessageGroup {
	byteCount := computeByteCount(messages)
	tokenCount := byteCount / 4
	if index.TokenCounter != nil {
		tokenCount = computeTokenCount(messages, index.TokenCounter)
	}
	return newMessageGroup(kind, messages, byteCount, tokenCount, turnIndex)
}

func computeByteCount(messages []*message.Message) int {
	var total int
	for _, msg := range messages {
		for _, content := range msg.Contents {
			total += computeContentByteCount(content)
		}
	}
	return total
}

func computeTokenCount(messages []*message.Message, tokenCounter TokenCounter) int {
	var total int
	for _, msg := range messages {
		for _, content := range msg.Contents {
			switch typed := content.(type) {
			case *message.TextContent:
				if typed.Text != "" {
					total += tokenCounter.CountTokens(typed.Text)
				}
			case *message.TextReasoningContent:
				if typed.Text != "" {
					total += tokenCounter.CountTokens(typed.Text)
				}
				if typed.ProtectedData != "" {
					total += tokenCounter.CountTokens(typed.ProtectedData)
				}
			default:
				total += computeContentByteCount(content) / 4
			}
		}
	}
	return total
}

func computeContentByteCount(content message.Content) int {
	switch typed := content.(type) {
	case *message.TextContent:
		return stringByteCount(typed.Text)
	case *message.TextReasoningContent:
		return stringByteCount(typed.Text) + stringByteCount(typed.ProtectedData)
	case *message.DataContent:
		// Data is base64-encoded; count the original bytes without decoding them.
		dataBytes := base64.RawStdEncoding.DecodedLen(len(strings.TrimRight(typed.Data, "=")))
		return dataBytes + stringByteCount(typed.MediaType) + stringByteCount(typed.Name)
	case *message.URIContent:
		return stringByteCount(typed.URI) + stringByteCount(typed.MediaType)
	case *message.FunctionCallContent:
		return stringByteCount(typed.CallID) + stringByteCount(typed.Name) + stringByteCount(typed.Arguments)
	case *message.FunctionResultContent:
		if typed.Result == nil {
			return stringByteCount(typed.CallID)
		}
		if raw, ok := typed.Result.(json.RawMessage); ok {
			return stringByteCount(typed.CallID) + len(raw)
		}
		return stringByteCount(typed.CallID) + stringByteCount(fmt.Sprint(typed.Result))
	case *message.ErrorContent:
		return stringByteCount(typed.Message) + stringByteCount(typed.ErrorCode) + stringByteCount(typed.Details)
	case *message.HostedFileContent:
		return stringByteCount(typed.FileID) + stringByteCount(typed.MediaType) + stringByteCount(typed.Name)
	case *message.HostedVectorStoreContent:
		return stringByteCount(typed.VectorStoreID)
	case *message.MCPServerToolCallContent:
		return stringByteCount(typed.CallID) + stringByteCount(typed.Name) + stringByteCount(typed.ServerName) + stringByteCount(typed.Arguments)
	case *message.MCPServerToolResultContent:
		return stringByteCount(typed.CallID) + contentsByteCount(typed.Outputs)
	case *message.CodeInterpreterToolCallContent:
		return stringByteCount(typed.CallID) + contentsByteCount(typed.Inputs)
	case *message.CodeInterpreterToolResultContent:
		return stringByteCount(typed.CallID) + contentsByteCount(typed.Outputs)
	case *message.ImageGenerationToolCallContent:
		return stringByteCount(typed.CallID)
	case *message.ImageGenerationToolResultContent:
		return stringByteCount(typed.CallID) + contentsByteCount(typed.Outputs)
	case *message.WebSearchToolCallContent:
		total := stringByteCount(typed.CallID)
		for _, query := range typed.Queries {
			total += stringByteCount(query)
		}
		return total
	case *message.WebSearchToolResultContent:
		return stringByteCount(typed.CallID) + contentsByteCount(typed.Outputs)
	case *message.ToolApprovalRequestContent:
		return stringByteCount(typed.RequestID) + computeContentByteCount(typed.ToolCall)
	case *message.ToolApprovalResponseContent:
		return stringByteCount(typed.RequestID) + stringByteCount(typed.Reason) + computeContentByteCount(typed.ToolCall)
	case *message.AlwaysApproveToolApprovalResponseContent:
		return computeContentByteCount(typed.InnerResponse)
	default:
		return 0
	}
}

func contentsByteCount(contents message.Contents) int {
	var total int
	for _, content := range contents {
		total += computeContentByteCount(content)
	}
	return total
}

func stringByteCount(value string) int { return len(value) }

func hasToolCalls(msg *message.Message) bool {
	return slices.ContainsFunc(msg.Contents, func(content message.Content) bool {
		_, ok := content.(*message.FunctionCallContent)
		return ok
	})
}

func hasOnlyReasoning(msg *message.Message) bool {
	return !slices.ContainsFunc(msg.Contents, func(content message.Content) bool {
		_, ok := content.(*message.TextReasoningContent)
		return !ok
	})
}

func isSummaryMessage(msg *message.Message) bool {
	if msg.AdditionalProperties == nil {
		return false
	}
	value, ok := msg.AdditionalProperties[summaryPropertyKey]
	if !ok {
		return false
	}
	switch typed := value.(type) {
	case bool:
		return typed
	case json.RawMessage:
		return rawSummaryMessageValue(typed)
	case *json.RawMessage:
		return typed != nil && rawSummaryMessageValue(*typed)
	case []byte:
		return rawSummaryMessageValue(typed)
	default:
		return false
	}
}

func rawSummaryMessageValue(value []byte) bool {
	var boolValue bool
	if err := json.Unmarshal(value, &boolValue); err != nil {
		return false
	}
	return boolValue
}
