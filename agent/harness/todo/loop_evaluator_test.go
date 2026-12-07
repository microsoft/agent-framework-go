// Copyright (c) Microsoft. All rights reserved.

package todo_test

import (
	"context"
	"iter"
	"strings"
	"testing"

	"github.com/microsoft/agent-framework-go/agent"
	"github.com/microsoft/agent-framework-go/agent/harness/loop"
	"github.com/microsoft/agent-framework-go/agent/harness/todo"
	"github.com/microsoft/agent-framework-go/message"
)

// fixedModeProvider reports one mode for every session.
type fixedModeProvider string

func (m fixedModeProvider) Mode(*agent.Session) string { return string(m) }

// seedTodos adds the given titles to the provider's session state through the
// provider's own todos_add tool, as the agent would.
func seedTodos(t *testing.T, provider *todo.Provider, opts []agent.Option, titles ...string) {
	t.Helper()
	_, outOpts, err := invokeProvider(provider, context.Background(), newMessages("start"), opts...)
	if err != nil {
		t.Fatalf("Invoking() error = %v", err)
	}
	for _, title := range titles {
		callTool(t, outOpts, "todos_add", `{"todos":[{"title":"`+title+`"}]}`)
	}
}

func completeTodo(t *testing.T, provider *todo.Provider, opts []agent.Option, id string) {
	t.Helper()
	_, outOpts, err := invokeProvider(provider, context.Background(), newMessages("continue"), opts...)
	if err != nil {
		t.Fatalf("Invoking() error = %v", err)
	}
	callTool(t, outOpts, "todos_complete", `{"items":[{"id":`+id+`,"reason":"done"}]}`)
}

func evaluate(t *testing.T, evaluator loop.Evaluator, opts []agent.Option) loop.Evaluation {
	t.Helper()
	evaluation, err := evaluator.Evaluate(context.Background(), &loop.Context{Options: opts})
	if err != nil {
		t.Fatalf("Evaluate() error = %v", err)
	}
	return evaluation
}

func TestCompletionLoopEvaluatorContinuesWhileTodosRemain(t *testing.T) {
	provider := todo.New(nil)
	opts := sessionOpts()
	seedTodos(t, provider, opts, "write tests", "update docs")

	evaluator := todo.NewCompletionLoopEvaluator(provider, todo.CompletionLoopEvaluatorConfig{})

	evaluation := evaluate(t, evaluator, opts)
	if !evaluation.ShouldReinvoke {
		t.Fatal("expected the loop to continue while todos remain")
	}
	for _, want := range []string{"write tests", "update docs"} {
		if !strings.Contains(evaluation.Feedback, want) {
			t.Errorf("feedback %q does not name remaining item %q", evaluation.Feedback, want)
		}
	}

	completeTodo(t, provider, opts, "1")
	evaluation = evaluate(t, evaluator, opts)
	if !evaluation.ShouldReinvoke {
		t.Fatal("expected the loop to continue while one todo remains")
	}
	if strings.Contains(evaluation.Feedback, "write tests") {
		t.Errorf("feedback %q still names the completed item", evaluation.Feedback)
	}

	completeTodo(t, provider, opts, "2")
	evaluation = evaluate(t, evaluator, opts)
	if evaluation.ShouldReinvoke {
		t.Fatal("expected the loop to stop once every todo is complete")
	}
}

func TestCompletionLoopEvaluatorCustomTemplate(t *testing.T) {
	provider := todo.New(nil)
	opts := sessionOpts()
	seedTodos(t, provider, opts, "ship it")

	template := "Remaining:\n{remaining_todos}"
	evaluator := todo.NewCompletionLoopEvaluator(provider, todo.CompletionLoopEvaluatorConfig{
		FeedbackMessageTemplate: &template,
	})

	evaluation := evaluate(t, evaluator, opts)
	if want := "Remaining:\n- 1: ship it"; evaluation.Feedback != want {
		t.Errorf("Feedback = %q, want %q", evaluation.Feedback, want)
	}
}

// Descriptions render with .NET's em-dash separator, and whitespace-only
// descriptions are omitted, matching FormatRemainingTodos.
func TestCompletionLoopEvaluatorDescriptionFormat(t *testing.T) {
	provider := todo.New(nil)
	opts := sessionOpts()
	_, outOpts, err := invokeProvider(provider, context.Background(), newMessages("start"), opts...)
	if err != nil {
		t.Fatalf("Invoking() error = %v", err)
	}
	callTool(t, outOpts, "todos_add", `{"todos":[{"title":"described","description":"has detail"},{"title":"blank desc","description":"   "}]}`)

	template := "{remaining_todos}"
	evaluator := todo.NewCompletionLoopEvaluator(provider, todo.CompletionLoopEvaluatorConfig{
		FeedbackMessageTemplate: &template,
	})

	evaluation := evaluate(t, evaluator, opts)
	if want := "- 1: described — has detail\n- 2: blank desc"; evaluation.Feedback != want {
		t.Errorf("Feedback = %q, want %q", evaluation.Feedback, want)
	}
}

func TestCompletionLoopEvaluatorBlankModePanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("expected a panic for a blank mode name")
		}
	}()
	todo.NewCompletionLoopEvaluator(todo.New(nil), todo.CompletionLoopEvaluatorConfig{
		Modes:        []string{"planning", "  "},
		ModeProvider: fixedModeProvider("planning"),
	})
}

func TestCompletionLoopEvaluatorModeGate(t *testing.T) {
	provider := todo.New(nil)
	opts := sessionOpts()
	seedTodos(t, provider, opts, "plan the feature")

	inMode := todo.NewCompletionLoopEvaluator(provider, todo.CompletionLoopEvaluatorConfig{
		Modes:        []string{"planning"},
		ModeProvider: fixedModeProvider("planning"),
	})
	if evaluation := evaluate(t, inMode, opts); !evaluation.ShouldReinvoke {
		t.Error("expected the loop to continue while in a gated mode with todos remaining")
	}

	outOfMode := todo.NewCompletionLoopEvaluator(provider, todo.CompletionLoopEvaluatorConfig{
		Modes:        []string{"planning"},
		ModeProvider: fixedModeProvider("executing"),
	})
	if evaluation := evaluate(t, outOfMode, opts); evaluation.ShouldReinvoke {
		t.Error("expected the loop to stop while outside every gated mode")
	}
}

func TestCompletionLoopEvaluatorWithoutSessionStops(t *testing.T) {
	provider := todo.New(nil)
	evaluator := todo.NewCompletionLoopEvaluator(provider, todo.CompletionLoopEvaluatorConfig{})
	if evaluation := evaluate(t, evaluator, nil); evaluation.ShouldReinvoke {
		t.Error("expected the loop to stop when the run has no session")
	}
}

// With FreshContextPerIteration, each iteration after the first runs on a
// fresh session restored from the initial snapshot. The evaluator must read
// the todo list from the session the latest iteration used, so completing the
// todos in the second session ends the loop.
func TestCompletionLoopEvaluatorFreshContextReadsActiveSession(t *testing.T) {
	provider := todo.New(nil)
	opts := sessionOpts()
	seedTodos(t, provider, opts, "ship it")
	initialSession := mustSession(t, opts)

	var sessions []*agent.Session
	run := func(_ context.Context, _ []*message.Message, runOpts ...agent.Option) iter.Seq2[*agent.ResponseUpdate, error] {
		return func(yield func(*agent.ResponseUpdate, error) bool) {
			session := mustSession(t, runOpts)
			sessions = append(sessions, session)
			if len(sessions) == 2 {
				completeTodo(t, provider, []agent.Option{agent.WithSession(session)}, "1")
			}
			yield(&agent.ResponseUpdate{
				Role:     message.RoleAssistant,
				Contents: []message.Content{&message.TextContent{Text: "ack"}},
			}, nil)
		}
	}
	a := agent.New(agent.ProviderConfig{Run: run}, agent.Config{
		Middlewares: []agent.Middleware{loop.New(loop.Config{
			FreshContextPerIteration: true,
			MaxIterations:            new(5),
			Evaluators:               []loop.Evaluator{todo.NewCompletionLoopEvaluator(provider, todo.CompletionLoopEvaluatorConfig{})},
		})},
	})

	if _, err := a.RunText(context.Background(), "go", opts...).Collect(); err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 2 {
		t.Fatalf("agent runs = %d, want 2: the loop should stop once the second session has no remaining todos", len(sessions))
	}
	if sessions[1] == initialSession {
		t.Fatal("expected the second iteration to run on a fresh session")
	}
	if remaining := provider.RemainingTodos(initialSession); len(remaining) != 1 {
		t.Fatalf("initial session remaining todos = %d, want 1", len(remaining))
	}
}
