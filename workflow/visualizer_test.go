// Copyright (c) Microsoft. All rights reserved.

package workflow_test

import (
	"strings"
	"testing"

	"github.com/microsoft/agent-framework-go/workflow"
	"github.com/microsoft/agent-framework-go/workflow/inproc"
)

func buildVizWorkflow(t *testing.T) *workflow.Workflow {
	t.Helper()
	start, a, b, sink := newNoOpExecutor("start"), newNoOpExecutor("a"), newNoOpExecutor("b"), newNoOpExecutor("sink")
	wf, err := workflow.NewBuilder(start).
		AddFanOutEdge(start, []workflow.ExecutorBinding{a, b}).
		AddFanInBarrierEdge([]workflow.ExecutorBinding{a, b}, sink).
		Build()
	if err != nil {
		t.Fatal(err)
	}
	return wf
}

func TestWorkflowDOT_FanInAndLabels(t *testing.T) {
	wf := buildVizWorkflow(t)
	dot := wf.DOT()
	for _, want := range []string{
		"digraph Workflow {",
		`"start" [fillcolor=lightgreen, label="start\n(Start)"];`,
		`"start" -> "a";`,
		`"start" -> "b";`,
		`shape=ellipse, fillcolor=lightgoldenrod, label="fan-in"`,
	} {
		if !strings.Contains(dot, want) {
			t.Errorf("DOT missing %q in:\n%s", want, dot)
		}
	}
	if strings.Contains(dot, `"a" -> "sink"`) || strings.Contains(dot, `"b" -> "sink"`) {
		t.Errorf("fan-in sources should route through the fan-in node:\n%s", dot)
	}
	if dot != wf.DOT() {
		t.Error("DOT output is not deterministic")
	}
}

func TestWorkflowDOT_ConditionalAndLabeledEdges(t *testing.T) {
	start, a, b := newNoOpExecutor("start"), newNoOpExecutor("a"), newNoOpExecutor("b")
	wf, err := workflow.NewBuilder(start).
		AddEdge(start, a, workflow.WithEdgeCondition0(func() bool { return true })).
		AddEdge(start, b, workflow.WithEdgeLabel(`say "hi"`)).
		Build()
	if err != nil {
		t.Fatal(err)
	}
	dot := wf.DOT()
	for _, want := range []string{
		`"start" -> "a" [style=dashed, label="conditional"];`,
		`"start" -> "b" [label="say \"hi\""];`,
	} {
		if !strings.Contains(dot, want) {
			t.Errorf("DOT missing %q in:\n%s", want, dot)
		}
	}
}

func TestWorkflowDOT_Subworkflow(t *testing.T) {
	inner1, inner2 := newNoOpExecutor("inner1"), newNoOpExecutor("inner2")
	child, err := workflow.NewBuilder(inner1).AddEdge(inner1, inner2).Build()
	if err != nil {
		t.Fatal(err)
	}
	host := inproc.BindSubworkflowAsExecutor(child, "child", inproc.SubworkflowConfig{})
	parent, err := workflow.NewBuilder(host).Build()
	if err != nil {
		t.Fatal(err)
	}
	dot := parent.DOT()
	for _, want := range []string{
		"subgraph cluster_",
		`label="sub-workflow: child";`,
		`"child/inner1" [fillcolor=lightgreen`,
		`"child/inner1" -> "child/inner2";`,
	} {
		if !strings.Contains(dot, want) {
			t.Errorf("DOT missing %q in:\n%s", want, dot)
		}
	}
}

func TestWorkflowMermaid_EdgesAndFanIn(t *testing.T) {
	mermaid := buildVizWorkflow(t).Mermaid()
	for _, want := range []string{
		"flowchart TD",
		`start["start (Start)"];`,
		"start --> a;",
		"((fan-in))",
	} {
		if !strings.Contains(mermaid, want) {
			t.Errorf("Mermaid missing %q in:\n%s", want, mermaid)
		}
	}
	if strings.Contains(mermaid, "a --> sink;") {
		t.Errorf("fan-in sources should route through the fan-in node:\n%s", mermaid)
	}
}

func TestWorkflowMermaid_ConditionalAndEscapedLabels(t *testing.T) {
	start, a, b, c := newNoOpExecutor("start"), newNoOpExecutor("a"), newNoOpExecutor("b"), newNoOpExecutor("c")
	wf, err := workflow.NewBuilder(start).
		AddEdge(start, a, workflow.WithEdgeCondition0(func() bool { return true })).
		AddEdge(start, b, workflow.WithEdgeLabel("x|y<z>\nq")).
		AddEdge(start, c, workflow.WithEdgeCondition0(func() bool { return true }), workflow.WithEdgeLabel("ok")).
		Build()
	if err != nil {
		t.Fatal(err)
	}
	mermaid := wf.Mermaid()
	for _, want := range []string{
		"start -. conditional .-> a;",
		"start -->|x&#124;y&lt;z&gt;<br/>q| b;",
		"start -. ok .-> c;",
	} {
		if !strings.Contains(mermaid, want) {
			t.Errorf("Mermaid missing %q in:\n%s", want, mermaid)
		}
	}
}

func TestWorkflowMermaid_SanitizesAndDeduplicatesIDs(t *testing.T) {
	start, a, b, c := newNoOpExecutor("my start"), newNoOpExecutor("a.b"), newNoOpExecutor("a b"), newNoOpExecutor("1x")
	wf, err := workflow.NewBuilder(start).
		AddEdge(start, a).AddEdge(start, b).AddEdge(start, c).
		Build()
	if err != nil {
		t.Fatal(err)
	}
	mermaid := wf.Mermaid()
	for _, want := range []string{
		`my_start["my start (Start)"];`,
		`a_b["a b"];`,
		`a_b_2["a.b"];`,
		`n_1x["1x"];`,
	} {
		if !strings.Contains(mermaid, want) {
			t.Errorf("Mermaid missing %q in:\n%s", want, mermaid)
		}
	}
}
