package claimtemplate

import (
	"fmt"
	"slices"
	"strings"
	"text/template"
	"text/template/parse"
)

// UsagePlaceholders are the top-level fields a spec.usage text may use
// (#198). The consumer, machinery-order-service internal/usage, fills them:
//
//	.order    id, name, requestedBy, owner, template, managementCluster, phase, pr
//	.params   the order's parameters (map)
//	.xr       apiVersion, kind, name, namespace
//	.live     machinery info fields of the XR (map)
//	.cluster  name (the ManagementCluster)
var UsagePlaceholders = []string{"order", "params", "xr", "live", "cluster"}

// CheckUsage says what is wrong with spec.usage, or "" when it is unset or
// valid: it must parse as a Go text/template without extra functions (the
// consumer registers none, so a call of an unknown function fails here) and
// use no top-level field outside UsagePlaceholders.
func (t *ClaimTemplate) CheckUsage() string {
	if strings.TrimSpace(t.Spec.Usage) == "" {
		return ""
	}
	tmpl, err := template.New("usage").Parse(t.Spec.Usage)
	if err != nil {
		return fmt.Sprintf("spec.usage: %v", err)
	}
	var unknown []string
	for _, tt := range tmpl.Templates() {
		if tt.Tree == nil || tt.Root == nil {
			continue
		}
		// The body of a {{define}} gets whatever dot its caller passes:
		// only $ there is not known, so only the main text is checked.
		if tt.Name() != "usage" {
			continue
		}
		walkUsage(tt.Root, true, func(name string) {
			if !slices.Contains(UsagePlaceholders, name) && !slices.Contains(unknown, name) {
				unknown = append(unknown, name)
			}
		})
	}
	if len(unknown) > 0 {
		return fmt.Sprintf("spec.usage: unknown placeholder(s) %s (allowed: .%s)",
			"."+strings.Join(unknown, ", ."), strings.Join(UsagePlaceholders, ", ."))
	}
	return ""
}

// walkUsage reports the first identifier of every field chain on the
// top-level data: .x while dot is the top level (topDot), $.x anywhere.
// Inside the body of range and with, dot is something else, so .x there is
// not checked (their else branches keep the outer dot).
func walkUsage(n parse.Node, topDot bool, report func(string)) {
	if n == nil {
		return
	}
	switch n := n.(type) {
	case *parse.ListNode:
		if n == nil {
			return
		}
		for _, c := range n.Nodes {
			walkUsage(c, topDot, report)
		}
	case *parse.ActionNode:
		walkUsage(n.Pipe, topDot, report)
	case *parse.PipeNode:
		if n == nil {
			return
		}
		for _, c := range n.Cmds {
			walkUsage(c, topDot, report)
		}
	case *parse.CommandNode:
		for _, a := range n.Args {
			walkUsage(a, topDot, report)
		}
	case *parse.ChainNode:
		walkUsage(n.Node, topDot, report)
	case *parse.FieldNode:
		if topDot && len(n.Ident) > 0 {
			report(n.Ident[0])
		}
	case *parse.VariableNode:
		if len(n.Ident) > 1 && n.Ident[0] == "$" {
			report(n.Ident[1])
		}
	case *parse.IfNode:
		walkUsage(n.Pipe, topDot, report)
		walkUsage(n.List, topDot, report)
		walkUsage(n.ElseList, topDot, report)
	case *parse.RangeNode:
		walkUsage(n.Pipe, topDot, report)
		walkUsage(n.List, false, report)
		walkUsage(n.ElseList, topDot, report)
	case *parse.WithNode:
		walkUsage(n.Pipe, topDot, report)
		walkUsage(n.List, false, report)
		walkUsage(n.ElseList, topDot, report)
	case *parse.TemplateNode:
		walkUsage(n.Pipe, topDot, report)
	}
}
