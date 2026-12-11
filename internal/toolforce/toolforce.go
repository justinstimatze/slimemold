// Package toolforce makes a "answer only by calling this tool" request safe on
// models that reject a forced tool_choice.
package toolforce

import (
	"sort"
	"strings"

	"github.com/anthropics/anthropic-sdk-go"
)

// noForcedTool lists model prefixes that reject tool_choice type "tool" with a
// 400 (Sonnet, Opus and Fable 5.5). Haiku 5.5 and older accept the forced call.
// This is the only place the list lives.
var noForcedTool = []string{"claude-sonnet-5-5", "claude-opus-5-5", "claude-fable-5"}

// Rejects reports whether model refuses a forced tool_choice.
func Rejects(model string) bool {
	for _, p := range noForcedTool {
		if strings.HasPrefix(model, p) {
			return true
		}
	}
	return false
}

// Force makes p answer only through the tool called name, which must already be
// in p.Tools. Models that accept a forced call get tool_choice tool. The others
// get the tool strict with a closed schema, tool_choice auto, effort low,
// 4096 extra max_tokens for thinking, and a trailing system line asking for
// exactly one call. The caller's tool definition is not modified.
func Force(p *anthropic.MessageNewParams, name string) {
	if !Rejects(string(p.Model)) {
		p.ToolChoice = anthropic.ToolChoiceParamOfTool(name)
		return
	}
	for i, u := range p.Tools {
		if u.OfTool == nil || u.OfTool.Name != name {
			continue
		}
		t := *u.OfTool
		t.Strict = anthropic.Bool(true)
		t.InputSchema = closedSchema(t.InputSchema)
		p.Tools = append([]anthropic.ToolUnionParam(nil), p.Tools...)
		p.Tools[i] = anthropic.ToolUnionParam{OfTool: &t}
	}
	p.ToolChoice = anthropic.ToolChoiceUnionParam{OfAuto: &anthropic.ToolChoiceAutoParam{}}
	p.OutputConfig.Effort = anthropic.OutputConfigEffortLow
	p.MaxTokens += 4096
	p.System = append(append([]anthropic.TextBlockParam(nil), p.System...),
		anthropic.TextBlockParam{Text: "Answer only by calling the " + name + " tool, exactly once."})
}

// closedSchema copies s with additionalProperties false and every property
// required, as strict tools demand.
func closedSchema(s anthropic.ToolInputSchemaParam) anthropic.ToolInputSchemaParam {
	extra := make(map[string]any, len(s.ExtraFields)+1)
	for k, v := range s.ExtraFields {
		extra[k] = v
	}
	extra["additionalProperties"] = false
	s.ExtraFields = extra
	if props, ok := s.Properties.(map[string]any); ok {
		req := make([]string, 0, len(props))
		for k := range props {
			req = append(req, k)
		}
		sort.Strings(req)
		s.Required = req
	}
	return s
}
