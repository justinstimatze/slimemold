package deliveryharness

import "testing"

func TestGraderThinkingDisabledOnFiveGen(t *testing.T) {
	if graderThinking("claude-haiku-5-5").OfDisabled == nil {
		t.Fatal("Haiku 5.5 grader should send thinking disabled")
	}
	if got := graderThinking("claude-haiku-4-5"); got.OfDisabled != nil || got.OfEnabled != nil || got.OfAdaptive != nil {
		t.Fatalf("Haiku 4.5 grader should send no thinking config, got %+v", got)
	}
}
