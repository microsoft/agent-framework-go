// Copyright (c) Microsoft. All rights reserved.

package workflow

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
)

type vizFanIn struct {
	nodeID  string
	sources []string
	target  string
}

type vizEdge struct {
	source, target string
	conditional    bool
	label          string
}

// DOT renders the workflow as a Graphviz DOT digraph. Nested workflows bound
// as executors are rendered as dashed clusters. Output is deterministic.
func (w *Workflow) DOT() string {
	lines := []string{
		"digraph Workflow {",
		"  rankdir=TD;",
		"  node [shape=box, style=filled, fillcolor=lightblue];",
		"  edge [color=black, arrowhead=vee];",
		"",
	}
	lines = w.emitDOT(lines, "  ", "")
	lines = w.emitDOTSubworkflows(lines, "  ")
	lines = append(lines, "}")
	return strings.Join(lines, "\n")
}

// Mermaid renders the workflow as a Mermaid.js flowchart. Executor IDs are
// converted to Mermaid-safe node identifiers and the original IDs are kept in
// node labels.
func (w *Workflow) Mermaid() string {
	lines := []string{"flowchart TD"}
	lines = w.emitMermaid(lines, "  ")
	return strings.Join(lines, "\n")
}

func (w *Workflow) sortedExecutorIDs() []string {
	ids := make([]string, 0, len(w.executorBindings))
	for id := range w.executorBindings {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

func (w *Workflow) vizFanIns() []vizFanIn {
	var result []vizFanIn
	seen := map[string]bool{}
	for _, src := range w.sortedEdgeSources() {
		for _, edge := range w.edges[src] {
			if !isFanInEdge(edge) {
				continue
			}
			target := edge.Connection.SinkIDs[0]
			sources := slices.Clone(edge.Connection.SourceIDs)
			slices.Sort(sources)
			nodeID := fmt.Sprintf("fan_in_%s_%s", target, vizShortHash(target+"|"+strings.Join(sources, "|")))
			if seen[nodeID] {
				continue
			}
			seen[nodeID] = true
			result = append(result, vizFanIn{nodeID: nodeID, sources: sources, target: target})
		}
	}
	return result
}

func (w *Workflow) vizNormalEdges() []vizEdge {
	var edges []vizEdge
	for _, src := range w.sortedEdgeSources() {
		for _, edge := range w.edges[src] {
			if isFanInEdge(edge) {
				continue
			}
			conditional := edge.Condition != nil
			for _, sink := range edge.Connection.SinkIDs {
				edges = append(edges, vizEdge{
					source:      edge.Connection.SourceIDs[0],
					target:      sink,
					conditional: conditional,
					label:       edge.Label,
				})
			}
		}
	}
	return edges
}

func (w *Workflow) sortedEdgeSources() []string {
	ids := make([]string, 0, len(w.edges))
	for id := range w.edges {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

func isFanInEdge(edge Edge) bool {
	return len(edge.Connection.SourceIDs) > 1 && len(edge.Connection.SinkIDs) == 1
}

func (w *Workflow) emitDOT(lines []string, indent, ns string) []string {
	mapID := func(id string) string {
		if ns != "" {
			id = ns + "/" + id
		}
		return `"` + escapeDOT(id) + `"`
	}

	start := w.startExecutorID
	lines = append(lines, fmt.Sprintf(`%s%s [fillcolor=lightgreen, label="%s\n(Start)"];`, indent, mapID(start), escapeDOT(start)))
	for _, id := range w.sortedExecutorIDs() {
		if id != start {
			lines = append(lines, fmt.Sprintf(`%s%s [label="%s"];`, indent, mapID(id), escapeDOT(id)))
		}
	}

	fanIns := w.vizFanIns()
	if len(fanIns) > 0 {
		lines = append(lines, "")
		for _, f := range fanIns {
			lines = append(lines, fmt.Sprintf(`%s%s [shape=ellipse, fillcolor=lightgoldenrod, label="fan-in"];`, indent, mapID(f.nodeID)))
		}
	}
	for _, f := range fanIns {
		for _, src := range f.sources {
			lines = append(lines, fmt.Sprintf("%s%s -> %s;", indent, mapID(src), mapID(f.nodeID)))
		}
		lines = append(lines, fmt.Sprintf("%s%s -> %s;", indent, mapID(f.nodeID), mapID(f.target)))
	}

	for _, e := range w.vizNormalEdges() {
		var attrs []string
		if e.conditional {
			attrs = append(attrs, "style=dashed")
		}
		if e.label != "" {
			attrs = append(attrs, fmt.Sprintf(`label="%s"`, escapeDOT(e.label)))
		} else if e.conditional {
			attrs = append(attrs, `label="conditional"`)
		}
		attrString := ""
		if len(attrs) > 0 {
			attrString = " [" + strings.Join(attrs, ", ") + "]"
		}
		lines = append(lines, fmt.Sprintf("%s%s -> %s%s;", indent, mapID(e.source), mapID(e.target), attrString))
	}
	return lines
}

func (w *Workflow) emitDOTSubworkflows(lines []string, indent string) []string {
	for _, id := range w.sortedExecutorIDs() {
		nested, ok := w.executorBindings[id].RawValue.(*Workflow)
		if !ok || nested == nil {
			continue
		}
		lines = append(lines,
			fmt.Sprintf("%ssubgraph cluster_%s {", indent, vizShortHash(id)),
			fmt.Sprintf(`%s  label="sub-workflow: %s";`, indent, escapeDOT(id)),
			indent+"  style=dashed;",
		)
		lines = nested.emitDOT(lines, indent+"  ", id)
		lines = nested.emitDOTSubworkflows(lines, indent+"  ")
		lines = append(lines, indent+"}")
	}
	return lines
}

func (w *Workflow) emitMermaid(lines []string, indent string) []string {
	aliases := map[string]string{}
	used := map[string]bool{}
	safeID := func(id string) string {
		if alias, ok := aliases[id]; ok {
			return alias
		}
		alias := sanitizeMermaidID(id)
		if used[alias] {
			base := alias
			for i := 2; ; i++ {
				alias = fmt.Sprintf("%s_%d", base, i)
				if !used[alias] {
					break
				}
			}
		}
		used[alias] = true
		aliases[id] = alias
		return alias
	}

	start := w.startExecutorID
	lines = append(lines, fmt.Sprintf(`%s%s["%s (Start)"];`, indent, safeID(start), escapeMermaid(start)))
	for _, id := range w.sortedExecutorIDs() {
		if id != start {
			lines = append(lines, fmt.Sprintf(`%s%s["%s"];`, indent, safeID(id), escapeMermaid(id)))
		}
	}

	fanIns := w.vizFanIns()
	if len(fanIns) > 0 {
		lines = append(lines, "")
		for _, f := range fanIns {
			lines = append(lines, fmt.Sprintf("%s%s((fan-in))", indent, safeID(f.nodeID)))
		}
	}
	for _, f := range fanIns {
		for _, src := range f.sources {
			lines = append(lines, fmt.Sprintf("%s%s --> %s;", indent, safeID(src), safeID(f.nodeID)))
		}
		lines = append(lines, fmt.Sprintf("%s%s --> %s;", indent, safeID(f.nodeID), safeID(f.target)))
	}

	for _, e := range w.vizNormalEdges() {
		src, dst := safeID(e.source), safeID(e.target)
		switch {
		case e.conditional:
			label := "conditional"
			if e.label != "" {
				label = escapeMermaid(e.label)
			}
			lines = append(lines, fmt.Sprintf("%s%s -. %s .-> %s;", indent, src, label, dst))
		case e.label != "":
			lines = append(lines, fmt.Sprintf("%s%s -->|%s| %s;", indent, src, escapeMermaid(e.label), dst))
		default:
			lines = append(lines, fmt.Sprintf("%s%s --> %s;", indent, src, dst))
		}
	}
	return lines
}

func vizShortHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return strings.ToUpper(hex.EncodeToString(sum[:]))[:8]
}

func sanitizeMermaidID(id string) string {
	var sb strings.Builder
	lastUnderscore := false
	for _, r := range id {
		if r < 128 && (r == '_' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9') {
			sb.WriteRune(r)
			lastUnderscore = r == '_'
		} else if !lastUnderscore {
			sb.WriteByte('_')
			lastUnderscore = true
		}
	}
	s := strings.TrimRight(sb.String(), "_")
	if s == "" {
		return "node"
	}
	if s[0] >= '0' && s[0] <= '9' {
		s = "n_" + s
	}
	return s
}

func escapeDOT(s string) string {
	return strings.NewReplacer(`"`, `\"`, "\n", `\n`).Replace(s)
}

func escapeMermaid(s string) string {
	return strings.NewReplacer(
		"&", "&amp;",
		"|", "&#124;",
		`"`, "&quot;",
		"<", "&lt;",
		">", "&gt;",
		"\n", "<br/>",
		"\r", "",
	).Replace(s)
}
