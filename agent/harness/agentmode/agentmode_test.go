// Copyright (c) Microsoft. All rights reserved.

package agentmode_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/microsoft/agent-framework-go/agent"
	"github.com/microsoft/agent-framework-go/agent/harness/agentmode"
	"github.com/microsoft/agent-framework-go/internal/agenttest"
	"github.com/microsoft/agent-framework-go/internal/messagetest"
	"github.com/microsoft/agent-framework-go/message"
	"github.com/microsoft/agent-framework-go/tool"
)

func newMessages(text string) []*message.Message {
	return []*message.Message{message.NewText(text)}
}

func sessionOpts() []agent.Option {
	return []agent.Option{agent.WithSession(agenttest.CreateSession())}
}

func mustSession(t *testing.T, opts []agent.Option) *agent.Session {
	t.Helper()
	session, ok := agent.GetOption(opts, agent.WithSession)
	if !ok || session == nil {
		t.Fatal("expected a session option")
	}
	return session
}

func invokeProvider(provider *agentmode.Provider, ctx context.Context, messages []*message.Message, options ...agent.Option) ([]*message.Message, []agent.Option, error) {
	return provider.Invoking(ctx, agent.InvokingContext{Messages: messages, Options: options})
}

func collectTools(opts []agent.Option) []tool.Tool {
	var tools []tool.Tool
	for _, opt := range opts {
		if tt, ok := opt.MAFValue().(tool.Tool); ok {
			tools = append(tools, tt)
		}
	}
	return tools
}

func collectInstructions(opts []agent.Option) string {
	var sb strings.Builder
	for inst := range agent.AllOptions(opts, agent.WithInstructions) {
		if sb.Len() > 0 {
			sb.WriteString("\n")
		}
		sb.WriteString(inst)
	}
	return sb.String()
}

// TestConcurrentToolInvocations_NoDataRace mirrors toolautocall with
// AllowConcurrentInvocations enabled, which invokes multiple tool calls from a
// single model response on separate goroutines that share one session. The
// mode_set/mode_get tools must therefore be safe for concurrent use. Run with
// -race to surface unsynchronized session/state access.
func TestConcurrentToolInvocations_NoDataRace(t *testing.T) {
	p := agentmode.New(agentmode.Config{})
	opts := sessionOpts()

	_, outOpts, err := invokeProvider(p, context.Background(), newMessages("hi"), opts...)
	if err != nil {
		t.Fatal(err)
	}

	var setTool, getTool tool.FuncTool
	for _, tt := range collectTools(outOpts) {
		ft, ok := tt.(tool.FuncTool)
		if !ok {
			continue
		}
		switch ft.Name() {
		case "mode_set":
			setTool = ft
		case "mode_get":
			getTool = ft
		}
	}
	if setTool == nil || getTool == nil {
		t.Fatalf("expected mode_set and mode_get tools, got set=%v get=%v", setTool, getTool)
	}

	const n = 50
	var wg sync.WaitGroup
	wg.Add(n * 2)
	// Each goroutine records its error in a distinct slot so the slice itself
	// is not a source of races; assert them all after the goroutines finish so
	// a functional regression (e.g. argument-decode failure) fails the test
	// deterministically, independent of the race detector.
	errs := make([]error, n*2)
	for i := range n {
		mode := "plan"
		if i%2 == 0 {
			mode = "execute"
		}
		go func(idx int, mode string) {
			defer wg.Done()
			_, errs[idx] = setTool.Call(context.Background(), `{"mode":"`+mode+`"}`)
		}(i*2, mode)
		go func(idx int) {
			defer wg.Done()
			_, errs[idx] = getTool.Call(context.Background(), "")
		}(i*2 + 1)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatalf("concurrent tool call failed: %v", err)
		}
	}
}

// 1. ProvideAIContextAsync_ReturnsToolsAndInstructions
func TestProvide_ReturnsToolsAndInstructions(t *testing.T) {
	p := agentmode.New(agentmode.Config{})
	opts := sessionOpts()

	_, outOpts, err := invokeProvider(p, context.Background(), newMessages("hi"), opts...)
	if err != nil {
		t.Fatal(err)
	}

	tools := collectTools(outOpts)
	if len(tools) != 2 {
		t.Fatalf("expected 2 tools, got %d", len(tools))
	}

	instructions := collectInstructions(outOpts)
	if instructions == "" {
		t.Fatal("expected non-empty instructions")
	}
}

// 2. ProvideAIContextAsync_InstructionsIncludeCurrentMode
func TestProvide_InstructionsIncludeCurrentMode(t *testing.T) {
	p := agentmode.New(agentmode.Config{})
	opts := sessionOpts()

	_, outOpts, err := invokeProvider(p, context.Background(), newMessages("hi"), opts...)
	if err != nil {
		t.Fatal(err)
	}

	instructions := collectInstructions(outOpts)
	if !strings.Contains(instructions, "You are currently operating in the plan mode.") {
		t.Error("expected instructions to identify plan as the current mode")
	}
}

// 3. Options_CustomModes_AreUsed
func TestCustomModes_AreUsed(t *testing.T) {
	p := agentmode.New(agentmode.Config{
		Modes: []agentmode.Mode{
			{Name: "draft", Instructions: "Draft mode"},
			{Name: "review", Instructions: "Review mode"},
		},
	})
	opts := sessionOpts()

	mode := p.Mode(mustSession(t, opts))
	if mode != "draft" {
		t.Errorf("expected default mode 'draft', got %q", mode)
	}
}

// 4. Options_CustomModes_SetModeValidatesAgainstList
func TestCustomModes_SetModeValidatesAgainstList(t *testing.T) {
	p := agentmode.New(agentmode.Config{
		Modes: []agentmode.Mode{
			{Name: "draft", Instructions: "Draft mode"},
			{Name: "review", Instructions: "Review mode"},
		},
	})
	opts := sessionOpts()

	if err := p.SetMode(mustSession(t, opts), "review", false); err != nil {
		t.Fatalf("expected valid mode 'review' to succeed: %v", err)
	}
	if mode := p.Mode(mustSession(t, opts)); mode != "review" {
		t.Errorf("expected 'review', got %q", mode)
	}

	if err := p.SetMode(mustSession(t, opts), "plan", false); err == nil || !strings.Contains(err.Error(), "invalid mode") {
		t.Fatalf("expected invalid mode error for 'plan', got %v", err)
	}
}

func TestUnreadableRestoredMode(t *testing.T) {
	const snapshot = `{"State":{"agentModeState":{"currentMode":"execute","previousMode":42}},"ServiceID":""}`
	for _, operation := range []string{"Invoking", "Mode", "SetMode", "mode_get", "mode_set"} {
		t.Run(operation, func(t *testing.T) {
			p := agentmode.New(agentmode.Config{})
			session := agenttest.CreateSession()
			opts := []agent.Option{agent.WithSession(session)}
			_, tools, err := invokeProvider(p, t.Context(), nil, opts...)
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(snapshot), session); err != nil {
				t.Fatal(err)
			}

			switch operation {
			case "Invoking":
				_, _, err = invokeProvider(p, t.Context(), nil, opts...)
			case "Mode":
				if mode := p.Mode(session); mode != "" {
					t.Errorf("Mode = %q, want empty for unreadable state", mode)
				}
			case "SetMode":
				err = p.SetMode(session, "plan", false)
			case "mode_get":
				_, err = modeTool(t, tools, operation).Call(t.Context(), "{}")
			case "mode_set":
				_, err = modeTool(t, tools, operation).Call(t.Context(), `{"mode":"plan"}`)
			}
			if operation != "Mode" {
				var typeErr *json.UnmarshalTypeError
				if !errors.As(err, &typeErr) || typeErr.Field != "previousMode" {
					t.Errorf("got %v, want a JSON type error for previousMode", err)
				}
			}
			got, err := json.Marshal(session)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != snapshot {
				t.Errorf("session after %s = %s, want %s", operation, got, snapshot)
			}
		})
	}
}

func TestInvokingAfterRestoredModeWasInspected(t *testing.T) {
	p := agentmode.New(agentmode.Config{})
	var session agent.Session
	if err := json.Unmarshal([]byte(`{"State":{"agentModeState":{"currentMode":"execute"}}}`), &session); err != nil {
		t.Fatal(err)
	}
	var inspected map[string]any
	if ok, err := session.Get(p.StateKeys()[0], &inspected); !ok || err != nil {
		t.Fatalf("inspect mode state: ok=%v, err=%v", ok, err)
	}
	if got := p.Mode(&session); got != "execute" {
		t.Errorf("Mode = %q, want execute", got)
	}
	if ok, err := session.Get(p.StateKeys()[0], &inspected); !ok || err != nil {
		t.Errorf("read cached map after Mode: ok=%v, err=%v", ok, err)
	}
	_, opts, err := invokeProvider(p, t.Context(), nil, agent.WithSession(&session))
	if err != nil {
		t.Fatal(err)
	}
	if got := collectInstructions(opts); !strings.Contains(got, "You are currently operating in the execute mode.") {
		t.Errorf("missing execute-mode instructions in %q", got)
	}
}

func TestRestoredUnconfiguredModeFallsBackToDefault(t *testing.T) {
	v1 := agentmode.New(agentmode.Config{
		Modes: []agentmode.Mode{
			{Name: "draft", Instructions: "Draft instructions."},
			{Name: "review", Instructions: "Review instructions."},
		},
	})
	opts := sessionOpts()
	session := mustSession(t, opts)
	if err := v1.SetMode(session, "review", false); err != nil {
		t.Fatal(err)
	}

	v2 := agentmode.New(agentmode.Config{
		Modes: []agentmode.Mode{
			{Name: "draft", Instructions: "Draft instructions."},
			{Name: "publish", Instructions: "Publish instructions."},
		},
	})
	if mode := v2.Mode(session); mode != "draft" {
		t.Fatalf("expected fallback to 'draft', got %q", mode)
	}

	ctx := context.Background()
	msgs, _, err := invokeProvider(v2, ctx, newMessages("hi"), opts...)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range msgs {
		if strings.Contains(m.Contents.Text(), "Mode changed") {
			t.Errorf("unexpected mode change notification: %q", m.Contents.Text())
		}
	}
}

// 5. Options_CustomDefaultMode_IsUsed
func TestCustomDefaultMode_IsUsed(t *testing.T) {
	p := agentmode.New(agentmode.Config{
		Modes: []agentmode.Mode{
			{Name: "draft", Instructions: "Draft mode"},
			{Name: "review", Instructions: "Review mode"},
		},
		DefaultMode: new("review"),
	})
	opts := sessionOpts()

	mode := p.Mode(mustSession(t, opts))
	if mode != "review" {
		t.Errorf("expected default mode 'review', got %q", mode)
	}
}

// 6. Options_InvalidDefaultMode_Throws
func TestInvalidDefaultMode_Panics(t *testing.T) {
	defer func() {
		if r := recover(); r == nil {
			t.Fatal("expected panic for invalid default mode")
		}
	}()
	agentmode.New(agentmode.Config{
		Modes: []agentmode.Mode{
			{Name: "plan", Instructions: "Plan mode"},
		},
		DefaultMode: new("nonexistent"),
	})
}

// 7. Options_EmptyModes_Panics
func TestEmptyModes_Panics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("expected panic for empty modes")
		}
	}()
	agentmode.New(agentmode.Config{Modes: []agentmode.Mode{}})
}

// 8. Options_CustomModes_AppearInInstructions
func TestCustomModes_AppearInInstructions(t *testing.T) {
	p := agentmode.New(agentmode.Config{
		Modes: []agentmode.Mode{
			{Name: "alpha", Instructions: "Alpha mode description"},
			{Name: "beta", Instructions: "Beta mode description"},
		},
	})
	opts := sessionOpts()

	_, outOpts, err := invokeProvider(p, context.Background(), newMessages("hi"), opts...)
	if err != nil {
		t.Fatal(err)
	}

	instructions := collectInstructions(outOpts)
	if !strings.Contains(instructions, "alpha") {
		t.Error("expected 'alpha' in instructions")
	}
	if !strings.Contains(instructions, "Alpha mode description") {
		t.Error("expected 'Alpha mode description' in instructions")
	}
	if !strings.Contains(instructions, "beta") {
		t.Error("expected 'beta' in instructions")
	}
	if !strings.Contains(instructions, "Beta mode description") {
		t.Error("expected 'Beta mode description' in instructions")
	}
}

// 9. AgentMode_RequiresNameAndInstructions
func TestEmptyModeName_Panics(t *testing.T) {
	for _, mode := range []agentmode.Mode{
		{Name: "", Instructions: "No name"},
		{Name: "name", Instructions: ""},
	} {
		t.Run(fmt.Sprintf("name=%q instructions=%q", mode.Name, mode.Instructions), func(t *testing.T) {
			defer func() {
				if r := recover(); r == nil {
					t.Fatalf("expected panic for mode name %q and instructions %q", mode.Name, mode.Instructions)
				}
			}()
			agentmode.New(agentmode.Config{Modes: []agentmode.Mode{mode}})
		})
	}
}

func TestEmptyModeInstructions_Panics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("expected panic for empty mode instructions")
		}
	}()
	agentmode.New(agentmode.Config{
		Modes: []agentmode.Mode{{Name: "plan"}},
	})
}

// 10. Options_DuplicateModeNames_Throws
func TestDuplicateModeNames_Panics(t *testing.T) {
	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("expected panic for duplicate mode names")
		}
		if !strings.Contains(strings.ToLower(fmt.Sprint(r)), "duplicate") {
			t.Fatalf("expected duplicate diagnostic, got %v", r)
		}
	}()
	agentmode.New(agentmode.Config{
		Modes: []agentmode.Mode{
			{Name: "plan", Instructions: "Plan mode"},
			{Name: "plan", Instructions: "Duplicate"},
		},
	})
}

// 11. ExternalModeChange_InjectsNotificationMessage
func TestExternalModeChange_InjectsNotification(t *testing.T) {
	p := agentmode.New(agentmode.Config{})
	opts := sessionOpts()
	if err := p.SetMode(mustSession(t, opts), "execute", false); err != nil {
		t.Fatal(err)
	}
	outMessages, _, err := invokeProvider(p, t.Context(), nil, opts...)
	if err != nil {
		t.Fatal(err)
	}
	if len(outMessages) != 1 || outMessages[0].Role != message.RoleUser {
		t.Fatalf("notification messages = %v, want one user message", outMessages)
	}
	for _, mode := range []string{"plan", "execute"} {
		if !strings.Contains(outMessages[0].String(), mode) {
			t.Errorf("notification = %q, want %q", outMessages[0].String(), mode)
		}
	}
}

// 12. ExternalModeChange_NotificationClearedAfterFirstRead
func TestExternalModeChange_NotificationClearedAfterFirstRead(t *testing.T) {
	for _, state := range []string{"fresh session", "initialized session"} {
		t.Run(state, func(t *testing.T) {
			p := agentmode.New(agentmode.Config{})
			opts := sessionOpts()
			session := mustSession(t, opts)
			msgs := newMessages("hi")

			if state == "initialized session" {
				if _, _, err := invokeProvider(p, t.Context(), msgs, opts...); err != nil {
					t.Fatal(err)
				}
			}
			if err := p.SetMode(session, "execute", false); err != nil {
				t.Fatal(err)
			}

			outMessages, _, err := invokeProvider(p, t.Context(), msgs, opts...)
			if err != nil {
				t.Fatal(err)
			}
			if len(outMessages) != len(msgs)+1 {
				t.Fatalf("expected one notification on first read, got %d messages", len(outMessages))
			}
			if err := messagetest.MessagesEqual(outMessages[:len(msgs)], newMessages("hi")); err != nil {
				t.Fatalf("original messages before notification: %v", err)
			}
			notification := outMessages[len(msgs)]
			if notification.Role != message.RoleUser {
				t.Errorf("notification role = %q, want user", notification.Role)
			}
			for _, want := range []string{"Mode changed", "plan", "execute"} {
				if !strings.Contains(notification.String(), want) {
					t.Errorf("notification = %q, want %q", notification.String(), want)
				}
			}

			outMessages, _, err = invokeProvider(p, t.Context(), msgs, opts...)
			if err != nil {
				t.Fatal(err)
			}
			if err := messagetest.MessagesEqual(outMessages, newMessages("hi")); err != nil {
				t.Fatalf("expected only original messages after notification was read: %v", err)
			}
		})
	}
}

// 13. ExternalModeChange_SameMode_NoNotification
func TestExternalModeChange_SameMode_NoNotification(t *testing.T) {
	for _, state := range []string{"fresh session", "initialized session"} {
		t.Run(state, func(t *testing.T) {
			p := agentmode.New(agentmode.Config{})
			opts := sessionOpts()
			session := mustSession(t, opts)
			msgs := newMessages("hi")

			if state == "initialized session" {
				if _, _, err := invokeProvider(p, t.Context(), msgs, opts...); err != nil {
					t.Fatal(err)
				}
			}
			if err := p.SetMode(session, "plan", false); err != nil {
				t.Fatal(err)
			}

			outMessages, _, err := invokeProvider(p, t.Context(), msgs, opts...)
			if err != nil {
				t.Fatal(err)
			}
			if err := messagetest.MessagesEqual(outMessages, newMessages("hi")); err != nil {
				t.Fatalf("expected only original messages when setting the same mode: %v", err)
			}
			if mode := p.Mode(session); mode != "plan" {
				t.Errorf("mode = %q, want plan", mode)
			}
		})
	}
}

// 14. SetMode_ChangesMode
func TestSetMode_ChangesMode(t *testing.T) {
	p := agentmode.New(agentmode.Config{})
	opts := sessionOpts()

	_, _, _ = invokeProvider(p, context.Background(), newMessages("hi"), opts...)

	if err := p.SetMode(mustSession(t, opts), "execute", false); err != nil {
		t.Fatal(err)
	}
	if mode := p.Mode(mustSession(t, opts)); mode != "execute" {
		t.Errorf("expected 'execute', got %q", mode)
	}
}

// 15. SetMode_ReturnsConfirmation — verified via instructions reflecting the new mode
func TestSetMode_ReflectedInInstructions(t *testing.T) {
	p := agentmode.New(agentmode.Config{})
	opts := sessionOpts()

	_, _, _ = invokeProvider(p, context.Background(), newMessages("hi"), opts...)
	_ = p.SetMode(mustSession(t, opts), "execute", false)

	_, outOpts, err := invokeProvider(p, context.Background(), newMessages("hi"), opts...)
	if err != nil {
		t.Fatal(err)
	}

	instructions := collectInstructions(outOpts)
	if !strings.Contains(instructions, "execute") {
		t.Error("expected instructions to reflect 'execute' mode")
	}
}

// 16. SetMode_InvalidMode_Throws
func TestSetMode_InvalidMode_ReturnsError(t *testing.T) {
	p := agentmode.New(agentmode.Config{})
	opts := sessionOpts()

	err := p.SetMode(mustSession(t, opts), "nonexistent", false)
	if err == nil {
		t.Fatal("expected error for invalid mode")
	}
	if !strings.Contains(err.Error(), "invalid mode") {
		t.Errorf("expected 'invalid mode' in error, got: %v", err)
	}
	if mode := p.Mode(mustSession(t, opts)); mode != "plan" {
		t.Errorf("expected 'plan' after invalid mode, got %q", mode)
	}
}

// 17. Mode_ReturnsDefaultMode
func TestMode_ReturnsDefaultMode(t *testing.T) {
	p := agentmode.New(agentmode.Config{})
	opts := sessionOpts()

	mode := p.Mode(mustSession(t, opts))
	if mode != "plan" {
		t.Errorf("expected 'plan', got %q", mode)
	}
}

// 18. Mode_ReturnsUpdatedModeAfterSet
func TestMode_ReturnsUpdatedModeAfterSet(t *testing.T) {
	p := agentmode.New(agentmode.Config{})
	opts := sessionOpts()

	_ = p.SetMode(mustSession(t, opts), "execute", false)
	mode := p.Mode(mustSession(t, opts))
	if mode != "execute" {
		t.Errorf("expected 'execute', got %q", mode)
	}
}

// 19. Mode_WithSessionOption_ReturnsDefaultMode
func TestMode_WithSessionOption_ReturnsDefaultMode(t *testing.T) {
	p := agentmode.New(agentmode.Config{})
	opts := sessionOpts()

	if mode := p.Mode(mustSession(t, opts)); mode != "plan" {
		t.Errorf("expected 'plan', got %q", mode)
	}
}

// 20. PublicMode_ReturnsDefaultMode
func TestPublicMode_ReturnsDefaultMode(t *testing.T) {
	p := agentmode.New(agentmode.Config{})
	session := agenttest.CreateSession()

	if mode := p.Mode(session); mode != "plan" {
		t.Errorf("expected 'plan', got %q", mode)
	}
}

// 21. PublicSetMode_ChangesMode
func TestPublicSetMode_ChangesMode(t *testing.T) {
	p := agentmode.New(agentmode.Config{})
	session := agenttest.CreateSession()

	if err := p.SetMode(session, "execute", false); err != nil {
		t.Fatal(err)
	}
	if mode := p.Mode(session); mode != "execute" {
		t.Errorf("expected 'execute', got %q", mode)
	}
}

// 22. PublicSetMode_NoSession_ReturnsError
func TestPublicSetMode_NoSession_ReturnsError(t *testing.T) {
	p := agentmode.New(agentmode.Config{})

	err := p.SetMode(nil, "execute", false)
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "no session available") {
		t.Fatalf("expected no-session error, got %v", err)
	}
}

// 23. PublicSetMode_ReflectedInToolResults
func TestPublicSetMode_ReflectedInInstructions(t *testing.T) {
	p := agentmode.New(agentmode.Config{})
	opts := sessionOpts()

	if err := p.SetMode(mustSession(t, opts), "execute", false); err != nil {
		t.Fatal(err)
	}

	_, outOpts, err := invokeProvider(p, context.Background(), newMessages("hi"), opts...)
	if err != nil {
		t.Fatal(err)
	}

	instructions := collectInstructions(outOpts)
	if !strings.Contains(instructions, "execute") {
		t.Error("expected 'execute' in instructions after SetMode")
	}
	if got, err := modeTool(t, outOpts, "mode_get").Call(t.Context(), "{}"); err != nil || got != "execute" {
		t.Fatalf("mode_get = %v, %v, want execute", got, err)
	}
}

// 24. State_PersistsAcrossInvocations
func TestState_PersistsAcrossInvocations(t *testing.T) {
	p := agentmode.New(agentmode.Config{})
	opts := sessionOpts()

	_, first, err := invokeProvider(p, t.Context(), nil, opts...)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := modeTool(t, first, "mode_set").Call(t.Context(), `{"mode":"execute"}`); err != nil {
		t.Fatal(err)
	}

	// Second invocation — mode should persist.
	_, outOpts, err := invokeProvider(p, context.Background(), newMessages("hi"), opts...)
	if err != nil {
		t.Fatal(err)
	}

	instructions := collectInstructions(outOpts)
	if !strings.Contains(instructions, "execute") {
		t.Error("expected mode 'execute' to persist across invocations")
	}

	if mode := p.Mode(mustSession(t, opts)); mode != "execute" {
		t.Errorf("expected 'execute', got %q", mode)
	}
	if got, err := modeTool(t, outOpts, "mode_get").Call(t.Context(), "{}"); err != nil || got != "execute" {
		t.Fatalf("mode_get = %v, %v, want execute", got, err)
	}
}

func TestSetMode_DisableNotificationChangesModeWithoutNotification(t *testing.T) {
	p := agentmode.New(agentmode.Config{})
	opts := sessionOpts()
	session := mustSession(t, opts)

	_, _, err := invokeProvider(p, context.Background(), newMessages("hi"), opts...)
	if err != nil {
		t.Fatal(err)
	}

	if err := p.SetMode(session, "execute", true); err != nil {
		t.Fatal(err)
	}
	if mode := p.Mode(session); mode != "execute" {
		t.Fatalf("expected mode to be updated to execute, got %q", mode)
	}

	outMessages, _, err := invokeProvider(p, context.Background(), newMessages("hi"), opts...)
	if err != nil {
		t.Fatal(err)
	}
	for _, msg := range outMessages {
		if strings.Contains(msg.Contents.Text(), "Mode changed") {
			t.Fatal("expected no mode-change notification after silent mode change")
		}
	}
}

func TestSetMode_DisableNotification(t *testing.T) {
	p := agentmode.New(agentmode.Config{})
	opts := sessionOpts()
	session := mustSession(t, opts)
	msgs := newMessages("hi")

	if err := p.SetMode(session, "execute", true); err != nil {
		t.Fatal(err)
	}
	if mode := p.Mode(session); mode != "execute" {
		t.Fatalf("expected mode to be updated to execute, got %q", mode)
	}

	outMessages, _, err := invokeProvider(p, context.Background(), msgs, opts...)
	if err != nil {
		t.Fatal(err)
	}
	if err := messagetest.MessagesEqual(outMessages, newMessages("hi")); err != nil {
		t.Fatalf("expected only original messages after silent mode change: %v", err)
	}
	if mode := p.Mode(session); mode != "execute" {
		t.Fatalf("mode after invocation = %q, want execute", mode)
	}
}

func TestSetMode_DisableNotificationClearsPendingNotification(t *testing.T) {
	for _, state := range []string{"fresh session", "initialized session"} {
		t.Run(state, func(t *testing.T) {
			p := agentmode.New(agentmode.Config{})
			opts := sessionOpts()
			session := mustSession(t, opts)
			msgs := newMessages("hi")

			if state == "initialized session" {
				if _, _, err := invokeProvider(p, t.Context(), msgs, opts...); err != nil {
					t.Fatal(err)
				}
			}
			if err := p.SetMode(session, "execute", false); err != nil {
				t.Fatal(err)
			}
			if err := p.SetMode(session, "plan", true); err != nil {
				t.Fatal(err)
			}

			outMessages, outOpts, err := invokeProvider(p, t.Context(), msgs, opts...)
			if err != nil {
				t.Fatal(err)
			}
			if err := messagetest.MessagesEqual(outMessages, newMessages("hi")); err != nil {
				t.Fatalf("expected silent mode change to clear pending notification: %v", err)
			}
			if mode := p.Mode(session); mode != "plan" {
				t.Errorf("mode = %q, want plan", mode)
			}
			if instructions := collectInstructions(outOpts); !strings.Contains(instructions, "You are currently operating in the plan mode.") {
				t.Fatal("expected instructions to reflect the current mode")
			}
		})
	}
}

// 27. Options_CustomInstructions_OverridesDefault
func TestCustomInstructions_OverridesDefault(t *testing.T) {
	p := agentmode.New(agentmode.Config{
		Instructions: new("Custom instructions for mode {current_mode}"),
	})
	opts := sessionOpts()

	_, outOpts, err := invokeProvider(p, context.Background(), newMessages("hi"), opts...)
	if err != nil {
		t.Fatal(err)
	}

	instructions := collectInstructions(outOpts)
	if !strings.Contains(instructions, "Custom instructions") {
		t.Error("expected custom instructions")
	}
	if !strings.Contains(instructions, "plan") {
		t.Error("expected {current_mode} to be replaced with 'plan'")
	}
	if instructions != "Custom instructions for mode plan" {
		t.Errorf("instructions = %q, want %q", instructions, "Custom instructions for mode plan")
	}
}

func TestCustomInstructions_AreNotRewrittenWhenModeToolsDisabled(t *testing.T) {
	customInstructions := "Use custom mode_set and mode_get behavior in {current_mode}.\n{available_modes}"
	p := agentmode.New(agentmode.Config{
		Instructions:       &customInstructions,
		DisableModeSetTool: true,
		DisableModeGetTool: true,
		Modes:              []agentmode.Mode{{Name: "draft", Instructions: "Custom mode_set and mode_get guidance."}},
	})
	opts := sessionOpts()

	_, outOpts, err := invokeProvider(p, context.Background(), newMessages("hi"), opts...)
	if err != nil {
		t.Fatal(err)
	}

	instructions := collectInstructions(outOpts)
	if len(collectTools(outOpts)) != 0 {
		t.Fatal("disabled tools were returned")
	}
	for _, want := range []string{"Use custom mode_set and mode_get behavior in draft.", "Custom mode_set and mode_get guidance."} {
		if !strings.Contains(instructions, want) {
			t.Fatalf("instructions = %q, want %q", instructions, want)
		}
	}
}

func modeTool(t *testing.T, opts []agent.Option, name string) tool.FuncTool {
	t.Helper()
	for _, candidate := range collectTools(opts) {
		if candidate.Name() == name {
			if ft, ok := candidate.(tool.FuncTool); ok {
				return ft
			}
		}
	}
	t.Fatalf("invocable tool %q not found", name)
	return nil
}

func TestModeGetTool_ReturnsDefaultMode(t *testing.T) {
	p := agentmode.New(agentmode.Config{})
	_, opts, err := invokeProvider(p, t.Context(), nil, sessionOpts()...)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := modeTool(t, opts, "mode_get").Call(t.Context(), "{}"); err != nil || got != "plan" {
		t.Fatalf("mode_get = %v, %v, want plan", got, err)
	}
}

func TestModeGetTool_ReturnsUpdatedModeAfterSet(t *testing.T) {
	p := agentmode.New(agentmode.Config{})
	_, opts, err := invokeProvider(p, t.Context(), nil, sessionOpts()...)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := modeTool(t, opts, "mode_set").Call(t.Context(), `{"mode":"execute"}`); err != nil {
		t.Fatal(err)
	}
	if got, err := modeTool(t, opts, "mode_get").Call(t.Context(), "{}"); err != nil || got != "execute" {
		t.Fatalf("mode_get = %v, %v, want execute", got, err)
	}
}

func TestModeSetTool_ReturnsConfirmation(t *testing.T) {
	p := agentmode.New(agentmode.Config{})
	_, opts, err := invokeProvider(p, t.Context(), nil, sessionOpts()...)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := modeTool(t, opts, "mode_set").Call(t.Context(), `{"mode":"execute"}`); err != nil || got != `Mode changed to "execute".` {
		t.Fatalf("mode_set = %v, %v", got, err)
	}
}

func TestModeSetTool_InvalidModePreservesState(t *testing.T) {
	p := agentmode.New(agentmode.Config{})
	_, opts, err := invokeProvider(p, t.Context(), nil, sessionOpts()...)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := modeTool(t, opts, "mode_set").Call(t.Context(), `{"mode":"foo"}`); err == nil {
		t.Fatal("expected an invalid-mode error")
	}
	if got, err := modeTool(t, opts, "mode_get").Call(t.Context(), "{}"); err != nil || got != "plan" {
		t.Fatalf("mode_get after invalid mode = %v, %v, want plan", got, err)
	}
}

func TestToolModeChange_DoesNotInjectNotification(t *testing.T) {
	p := agentmode.New(agentmode.Config{})
	opts := sessionOpts()
	_, first, err := invokeProvider(p, t.Context(), nil, opts...)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := modeTool(t, first, "mode_set").Call(t.Context(), `{"mode":"execute"}`); err != nil {
		t.Fatal(err)
	}
	messages, _, err := invokeProvider(p, t.Context(), nil, opts...)
	if err != nil || len(messages) != 0 {
		t.Fatalf("messages after tool mode change = %v, %v", messages, err)
	}
}

func TestDisabledTools_PreserveStateInstructionsAndNotifications(t *testing.T) {
	p := agentmode.New(agentmode.Config{DisableModeSetTool: true, DisableModeGetTool: true})
	opts := sessionOpts()
	if _, _, err := invokeProvider(p, t.Context(), nil, opts...); err != nil {
		t.Fatal(err)
	}
	if err := p.SetMode(mustSession(t, opts), "execute", false); err != nil {
		t.Fatal(err)
	}
	messages, outOpts, err := invokeProvider(p, t.Context(), nil, opts...)
	if err != nil {
		t.Fatal(err)
	}
	if len(collectTools(outOpts)) != 0 || p.Mode(mustSession(t, opts)) != "execute" {
		t.Fatal("disabled tools changed mode state or returned tools")
	}
	if got := collectInstructions(outOpts); !strings.Contains(got, "You are currently operating in the execute mode.") {
		t.Fatalf("instructions = %q", got)
	}
	if len(messages) != 1 || !strings.Contains(messages[0].String(), "plan") || !strings.Contains(messages[0].String(), "execute") {
		t.Fatalf("notification = %v", messages)
	}
}

// Verify tool names are present in options.
func TestToolNames(t *testing.T) {
	p := agentmode.New(agentmode.Config{})
	opts := sessionOpts()

	_, outOpts, err := invokeProvider(p, context.Background(), newMessages("hi"), opts...)
	if err != nil {
		t.Fatal(err)
	}

	tools := collectTools(outOpts)
	names := make([]string, len(tools))
	for i, tt := range tools {
		names[i] = tt.Name()
	}

	if !slices.Contains(names, "mode_set") {
		t.Error("expected mode_set tool")
	}
	if !slices.Contains(names, "mode_get") {
		t.Error("expected mode_get tool")
	}
}

func TestModeSetTool_UsesNamedModeArgument(t *testing.T) {
	p := agentmode.New(agentmode.Config{})
	opts := sessionOpts()

	_, outOpts, err := invokeProvider(p, context.Background(), newMessages("hi"), opts...)
	if err != nil {
		t.Fatal(err)
	}

	for _, candidate := range collectTools(outOpts) {
		if candidate.Name() != "mode_set" {
			continue
		}
		modeSet, ok := candidate.(tool.FuncTool)
		if !ok {
			t.Fatalf("mode_set has type %T, want tool.FuncTool", candidate)
		}
		schema, err := json.Marshal(modeSet.Schema())
		if err != nil {
			t.Fatalf("marshal mode_set schema: %v", err)
		}
		if !strings.Contains(string(schema), `"mode"`) {
			t.Errorf("mode_set schema does not contain a named mode argument: %s", schema)
		}
		if strings.Contains(string(schema), `"value"`) {
			t.Errorf("mode_set schema contains the generic value argument: %s", schema)
		}
		if _, err := modeSet.Call(context.Background(), `{"mode":"execute"}`); err != nil {
			t.Fatalf("mode_set rejected its named mode argument: %v", err)
		}
		if mode := p.Mode(mustSession(t, opts)); mode != "execute" {
			t.Errorf("expected execute mode, got %q", mode)
		}
		return
	}
	t.Fatal("mode_set tool not found")
}

func TestToolNames_DisableModeSetToolOmitsOnlyModeSet(t *testing.T) {
	for _, tc := range []struct {
		disableSet    bool
		disableGet    bool
		expectedNames []string
	}{
		{false, false, []string{"mode_set", "mode_get"}},
		{false, true, []string{"mode_set"}},
		{true, false, []string{"mode_get"}},
		{true, true, []string{}},
	} {
		t.Run(fmt.Sprintf("disableSet=%t disableGet=%t", tc.disableSet, tc.disableGet), func(t *testing.T) {
			p := agentmode.New(agentmode.Config{
				DisableModeSetTool: tc.disableSet,
				DisableModeGetTool: tc.disableGet,
			})
			opts := sessionOpts()

			_, outOpts, err := invokeProvider(p, context.Background(), newMessages("hi"), opts...)
			if err != nil {
				t.Fatal(err)
			}

			tools := collectTools(outOpts)
			names := make([]string, len(tools))
			for i, tt := range tools {
				names[i] = tt.Name()
			}

			if !slices.Equal(names, tc.expectedNames) {
				t.Errorf("tool names = %v, want %v", names, tc.expectedNames)
			}

			instructions := collectInstructions(outOpts)
			if got := strings.Contains(instructions, "mode_set"); got != !tc.disableSet {
				t.Errorf("instructions contain mode_set = %t, want %t", got, !tc.disableSet)
			}
			if got := strings.Contains(instructions, "mode_get"); got != !tc.disableGet {
				t.Errorf("instructions contain mode_get = %t, want %t", got, !tc.disableGet)
			}
			if !strings.Contains(instructions, "### Mandatory Mode based Workflow") {
				t.Error("expected instructions to include the mandatory mode workflow")
			}
			if !strings.Contains(instructions, "You are currently operating in the plan mode.") {
				t.Error("expected instructions to identify plan as the current mode")
			}
			for _, placeholder := range []string{"{mode_get_instructions}", "{mode_set_instructions}", "{plan_mode_transition}"} {
				if strings.Contains(instructions, placeholder) {
					t.Errorf("expected instructions not to contain unexpanded placeholder %q", placeholder)
				}
			}
			session := mustSession(t, opts)
			if mode := p.Mode(session); mode != "plan" {
				t.Errorf("mode = %q, want plan", mode)
			}
		})
	}
}

func TestToolNames_DisableModeGetToolOmitsOnlyModeGet(t *testing.T) {
	p := agentmode.New(agentmode.Config{DisableModeGetTool: true})
	opts := sessionOpts()

	_, outOpts, err := invokeProvider(p, context.Background(), newMessages("hi"), opts...)
	if err != nil {
		t.Fatal(err)
	}

	tools := collectTools(outOpts)
	names := make([]string, len(tools))
	for i, tt := range tools {
		names[i] = tt.Name()
	}

	if !slices.Contains(names, "mode_set") {
		t.Error("expected mode_set tool to remain enabled")
	}
	if slices.Contains(names, "mode_get") {
		t.Error("expected mode_get tool to be omitted")
	}
}

func TestToolNames_DisableBothModeToolsOmitsAllModeTools(t *testing.T) {
	p := agentmode.New(agentmode.Config{
		DisableModeSetTool: true,
		DisableModeGetTool: true,
	})
	opts := sessionOpts()

	_, outOpts, err := invokeProvider(p, context.Background(), newMessages("hi"), opts...)
	if err != nil {
		t.Fatal(err)
	}

	if tools := collectTools(outOpts); len(tools) != 0 {
		t.Fatalf("expected no mode tools, got %d", len(tools))
	}
}

// Verify default instructions contain mode_set/mode_get tool references and mode-check guidance.
func TestDefaultInstructions_ContainToolNamesAndModeCheckGuidance(t *testing.T) {
	p := agentmode.New(agentmode.Config{})
	opts := sessionOpts()

	_, outOpts, err := invokeProvider(p, context.Background(), newMessages("hi"), opts...)
	if err != nil {
		t.Fatal(err)
	}

	instructions := collectInstructions(outOpts)
	for _, want := range []string{"mode_get", "mode_set", "check your current operating mode", "Mandatory Mode based Workflow"} {
		if !strings.Contains(instructions, want) {
			t.Errorf("expected instructions to contain %q", want)
		}
	}
}

func TestDefaultInstructions_DisableModeSetToolOmitsSetGuidance(t *testing.T) {
	p := agentmode.New(agentmode.Config{DisableModeSetTool: true})
	opts := sessionOpts()

	_, outOpts, err := invokeProvider(p, context.Background(), newMessages("hi"), opts...)
	if err != nil {
		t.Fatal(err)
	}

	instructions := collectInstructions(outOpts)
	if strings.Contains(instructions, "Use the mode_set tool to switch between modes") {
		t.Fatal("expected mode_set guidance to be omitted")
	}
	if strings.Contains(instructions, "When approval is granted, always switch to execute mode (using the `mode_set` tool)") {
		t.Fatal("expected plan-to-execute mode_set transition guidance to be omitted")
	}
	if !strings.Contains(instructions, "Use the mode_get tool to check your current operating mode.") {
		t.Fatal("expected mode_get guidance to remain enabled")
	}
}

func TestDefaultInstructions_DisableModeGetToolOmitsGetGuidance(t *testing.T) {
	p := agentmode.New(agentmode.Config{DisableModeGetTool: true})
	opts := sessionOpts()

	_, outOpts, err := invokeProvider(p, context.Background(), newMessages("hi"), opts...)
	if err != nil {
		t.Fatal(err)
	}

	instructions := collectInstructions(outOpts)
	if strings.Contains(instructions, "Use the mode_get tool to check your current operating mode.") {
		t.Fatal("expected mode_get guidance to be omitted")
	}
	if !strings.Contains(instructions, "Use the mode_set tool to switch between modes") {
		t.Fatal("expected mode_set guidance to remain enabled")
	}
}

// Verify the default instructions omit the extra hardcoded bullet that is not
// present in the .NET AgentModeProvider default instructions. That bullet baked
// the built-in 'plan'/'execute' names into the prose, which misleads when custom
// modes are configured.
func TestDefaultInstructions_OmitExtraHardcodedBullet(t *testing.T) {
	p := agentmode.New(agentmode.Config{})
	opts := sessionOpts()

	_, outOpts, err := invokeProvider(p, context.Background(), newMessages("hi"), opts...)
	if err != nil {
		t.Fatal(err)
	}

	instructions := collectInstructions(outOpts)
	if strings.Contains(instructions, "You must check the current mode after any user input") {
		t.Error("expected default instructions to omit the extra hardcoded bullet")
	}
}

// Verify default mode list uses section headers (#### mode_name) not bullet points.
func TestDefaultInstructions_ModesSectionHeaderFormat(t *testing.T) {
	p := agentmode.New(agentmode.Config{})
	opts := sessionOpts()

	_, outOpts, err := invokeProvider(p, context.Background(), newMessages("hi"), opts...)
	if err != nil {
		t.Fatal(err)
	}

	instructions := collectInstructions(outOpts)
	if !strings.Contains(instructions, "#### plan") {
		t.Error("expected '#### plan' section header in instructions")
	}
	if !strings.Contains(instructions, "#### execute") {
		t.Error("expected '#### execute' section header in instructions")
	}
}

// Verify the execute-mode description matches the current .NET AgentModeProvider
// text: it opens with the simple-vs-complex "Determine the type of ask" decision
// and no longer uses the old "carrying out approved plans" phrasing.
func TestDefaultInstructions_ExecuteModeDescription(t *testing.T) {
	p := agentmode.New(agentmode.Config{})
	opts := sessionOpts()

	_, outOpts, err := invokeProvider(p, context.Background(), newMessages("hi"), opts...)
	if err != nil {
		t.Fatal(err)
	}

	instructions := collectInstructions(outOpts)
	if !strings.Contains(instructions, "Determine the type of ask:") {
		t.Error("expected execute-mode instructions to contain 'Determine the type of ask:'")
	}
	if strings.Contains(instructions, "carrying out approved plans") {
		t.Error("expected execute-mode instructions to no longer contain 'carrying out approved plans'")
	}
}

func TestStateKeys(t *testing.T) {
	p := agentmode.New(agentmode.Config{})
	session := agenttest.CreateSession()
	if err := p.SetMode(session, "execute", false); err != nil {
		t.Fatal(err)
	}

	keys := p.StateKeys()
	if len(keys) != 1 || keys[0] != "agentModeState" {
		t.Fatalf("StateKeys() = %v, want [agentModeState]", keys)
	}
	keys[0] = "changed"
	if !session.Delete(p.StateKeys()[0]) {
		t.Fatal("reported key did not identify the provider's stored state")
	}
}
