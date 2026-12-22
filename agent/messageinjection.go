// Copyright (c) Microsoft. All rights reserved.

package agent

import (
	"context"
	"errors"
	"iter"
	"slices"

	"github.com/microsoft/agent-framework-go/message"
)

const pendingInjectedMessagesStateKey = "agent.pendingInjectedMessages"

type pendingInjectedMessagesState struct {
	Messages []*message.Message
}

func injectMessages(next RunFunc, ctx context.Context, messages []*message.Message, options ...Option) iter.Seq2[*ResponseUpdate, error] {
	if token, _ := GetOption(options, WithContinuationToken); token != "" {
		return next(ctx, messages, options...)
	}
	return func(yield func(*ResponseUpdate, error) bool) {
		session, _ := GetOption(options, WithSession)
		if session == nil {
			yield(nil, errors.New("agent: message injection requires a session"))
			return
		}

		injected, err := session.drainPendingMessages()
		if err != nil {
			yield(nil, err)
			return
		}
		currentMessages := messages
		if len(injected) != 0 {
			currentMessages = slices.Concat(messages, injected)
		}

		stream, _ := GetOption(options, Stream)
		structuredOutput, _ := GetOption(options, WithStructuredOutput)
		var priorUsage message.UsageDetails
		var hasPriorUsage bool
		var resetOutput bool
		for {
			var needsToolFollowUp bool
			var conversationID *string
			var response Response
			for update, runErr := range next(ctx, currentMessages, options...) {
				if update != nil {
					if update.ConversationID != nil {
						conversationID = update.ConversationID
					}
					if requiresToolFollowUp(update.Contents) {
						needsToolFollowUp = true
					}
				}
				if stream {
					if resetOutput && update != nil {
						out := *update
						out.resetStructuredOutput = true
						update = &out
						resetOutput = false
					}
					if !yield(update, runErr) || runErr != nil {
						return
					}
				} else {
					if runErr != nil {
						yield(nil, runErr)
						return
					}
					response.Update(update)
				}
			}
			if resetOutput {
				if !yield(&ResponseUpdate{resetStructuredOutput: true}, nil) {
					return
				}
			}

			var injected []*message.Message
			if !needsToolFollowUp {
				injected, err = session.drainPendingMessages()
				if err != nil {
					yield(nil, err)
					return
				}
			}
			if len(injected) == 0 {
				if !stream {
					// Non-streaming injection returns the final service response,
					// with usage from earlier calls but without their messages or IDs.
					if hasPriorUsage {
						if len(response.Messages) == 0 {
							response.Messages = append(response.Messages, &message.Message{Role: message.RoleAssistant})
						}
						last := response.Messages[len(response.Messages)-1]
						last.Contents = append(last.Contents, &message.UsageContent{Details: priorUsage})
					}
					response.Coalesce()
					for _, update := range response.ToUpdates() {
						if !yield(update, nil) {
							return
						}
					}
				}
				return
			}
			if !stream {
				for content := range response.Contents() {
					if usage, ok := content.(*message.UsageContent); ok {
						priorUsage.Add(usage.Details)
						hasPriorUsage = true
					}
				}
			}
			// Each provider call supplies the history handle for the next call;
			// an absent handle clears the previous request's ID.
			var serviceID string
			if conversationID != nil {
				serviceID = *conversationID
			}
			if currentID, _ := GetOption(options, WithServiceID); currentID != serviceID {
				options = append(slices.Clone(options), WithServiceID(serviceID))
			}
			currentMessages = injected
			resetOutput = stream && structuredOutput != nil
		}
	}
}

// EnqueueMessages queues non-nil messages in order for the next provider call
// that accepts new input and has [Config.EnableMessageInjection] enabled.
// Messages may be queued before or during a run. Polling or resuming a response
// leaves them queued. Treat queued messages as read-only.
func (s *Session) EnqueueMessages(messages ...*message.Message) error {
	if s == nil {
		return errors.New("agent: message injection requires a session")
	}
	state := s.initState()
	if len(messages) == 0 {
		return nil
	}

	state.mu.Lock()
	defer state.mu.Unlock()
	pending, err := state.pendingMessagesLocked()
	if err != nil {
		return err
	}
	for _, msg := range messages {
		if msg != nil {
			pending = append(pending, msg)
		}
	}
	state.setLocked(pendingInjectedMessagesStateKey, newStateValue(pendingInjectedMessagesState{Messages: pending}))
	return nil
}

// PendingMessages returns a snapshot of the queue without draining it.
// The returned slice is independent; the messages themselves are read-only.
func (s *Session) PendingMessages() ([]*message.Message, error) {
	if s == nil {
		return nil, errors.New("agent: message injection requires a session")
	}
	if s.state == nil {
		return nil, nil
	}
	s.state.mu.RLock()
	defer s.state.mu.RUnlock()
	pending, err := s.state.pendingMessagesLocked()
	return slices.Clone(pending), err
}

func (s *Session) drainPendingMessages() ([]*message.Message, error) {
	if s.state == nil {
		return nil, nil
	}
	s.state.mu.Lock()
	defer s.state.mu.Unlock()
	pending, err := s.state.pendingMessagesLocked()
	if err != nil {
		return nil, err
	}
	delete(s.state.values, pendingInjectedMessagesStateKey)
	return pending, nil
}

func (s *sessionState) pendingMessagesLocked() ([]*message.Message, error) {
	value := s.values[pendingInjectedMessagesStateKey]
	if value == nil {
		return nil, nil
	}
	var state pendingInjectedMessagesState
	if ok, err := value.readInto(&state); err != nil {
		return nil, err
	} else if !ok {
		return nil, errors.New("agent: invalid pending message state")
	}
	return state.Messages, nil
}

func requiresToolFollowUp(contents message.Contents) bool {
	return slices.ContainsFunc(contents, func(content message.Content) bool {
		switch c := content.(type) {
		case *message.FunctionCallContent:
			return c != nil && !c.InformationalOnly
		case *message.ToolApprovalRequestContent:
			return c != nil
		}
		return false
	})
}
