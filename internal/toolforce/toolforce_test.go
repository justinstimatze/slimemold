package toolforce

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go"
)

func params(model string) anthropic.MessageNewParams {
	return anthropic.MessageNewParams{
		Model:     anthropic.Model(model),
		MaxTokens: 100,
		System:    []anthropic.TextBlockParam{{Text: "sys"}},
		Tools: []anthropic.ToolUnionParam{{OfTool: &anthropic.ToolParam{
			Name: "grade",
			InputSchema: anthropic.ToolInputSchemaParam{
				Properties: map[string]any{"a": map[string]any{"type": "string"}, "b": map[string]any{"type": "string"}},
				Required:   []string{"a"},
			},
		}}},
	}
}

func TestForceKeepsTheForcedCallOnHaiku(t *testing.T) {
	for _, m := range []string{"claude-haiku-5-5", "claude-sonnet-4-6"} {
		p := params(m)
		Force(&p, "grade")
		if p.ToolChoice.OfTool == nil || p.ToolChoice.OfTool.Name != "grade" || p.MaxTokens != 100 ||
			p.OutputConfig.Effort != "" || len(p.System) != 1 || p.Tools[0].OfTool.Strict.Valid() {
			t.Errorf("%s: params = %+v", m, p)
		}
	}
}

func TestForceUsesAStrictAutoToolOnFiveFiveModels(t *testing.T) {
	for _, m := range []string{"claude-sonnet-5-5", "claude-opus-5-5", "claude-fable-5-2"} {
		orig := params(m)
		shared := orig.Tools[0].OfTool
		p := orig
		Force(&p, "grade")
		if p.ToolChoice.OfAuto == nil || p.ToolChoice.OfTool != nil {
			t.Errorf("%s: tool_choice = %+v", m, p.ToolChoice)
		}
		if p.OutputConfig.Effort != anthropic.OutputConfigEffortLow || p.MaxTokens != 100+4096 {
			t.Errorf("%s: effort %q max_tokens %d", m, p.OutputConfig.Effort, p.MaxTokens)
		}
		tool := p.Tools[0].OfTool
		if !tool.Strict.Valid() || !tool.Strict.Value || tool.InputSchema.ExtraFields["additionalProperties"] != false {
			t.Errorf("%s: tool = %+v", m, tool)
		}
		if strings.Join(tool.InputSchema.Required, ",") != "a,b" {
			t.Errorf("%s: required = %v", m, tool.InputSchema.Required)
		}
		if last := p.System[len(p.System)-1].Text; len(p.System) != 2 || !strings.Contains(last, "calling the grade tool") {
			t.Errorf("%s: system = %+v", m, p.System)
		}
		if shared.Strict.Valid() || shared.InputSchema.ExtraFields != nil || len(shared.InputSchema.Required) != 1 {
			t.Errorf("%s: shared tool modified: %+v", m, shared)
		}
		if _, err := json.Marshal(p); err != nil {
			t.Errorf("%s: marshal: %v", m, err)
		}
	}
}
