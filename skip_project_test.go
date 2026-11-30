package main

import "testing"

func TestSkipProject(t *testing.T) {
	for name, want := range map[string]bool{
		"e2e-gl-1764512345": true,
		"agent-a1b2c3":      true,
		"caul-wt-55":        true,
		"aipotluck.org":     false,
		"slimemold":         false,
		"Documents":         false,
		"web":               false,
	} {
		if got := skipProject(name); got != want {
			t.Errorf("skipProject(%q) = %v, want %v", name, got, want)
		}
	}
}
