package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestInitAddsHooksOnlyWhenAsked runs cmdInit in a subprocess with a throwaway
// HOME, so the real settings.json is never touched.
func TestInitAddsHooksOnlyWhenAsked(t *testing.T) {
	if os.Getenv("SLIMEMOLD_INIT_HELPER") == "1" {
		cmdInit(strings.Fields(os.Getenv("SLIMEMOLD_INIT_ARGS")))
		return
	}
	const other = `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"other-tool"}]}]}}`
	const existing = `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"/bin/slimemold hook"}]}],"UserPromptSubmit":[{"hooks":[{"type":"command","command":"/bin/slimemold deliver"}]}]}}`

	cases := []struct {
		name, settings, args string
		wantHooks, wantFail  bool
	}{
		{"plain init adds none", other, "", false, false},
		{"--hooks adds both", other, "--hooks", true, false},
		{"plain init keeps existing hooks", existing, "", true, false},
		{"unknown flag changes nothing", other, "--hook", false, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			home := t.TempDir()
			path := filepath.Join(home, ".claude", "settings.json")
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(c.settings), 0o600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(os.Args[0], "-test.run=^TestInitAddsHooksOnlyWhenAsked$") //nolint:gosec // re-runs this test binary with fixed args
			cmd.Dir = home
			cmd.Env = append(os.Environ(), "HOME="+home, "SLIMEMOLD_INIT_HELPER=1", "SLIMEMOLD_INIT_ARGS="+c.args)
			out, err := cmd.CombinedOutput()
			if (err != nil) != c.wantFail {
				t.Fatalf("err = %v, wantFail %v\n%s", err, c.wantFail, out)
			}
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			s := string(got)
			if has := strings.Contains(s, " hook\"") && strings.Contains(s, " deliver\""); has != c.wantHooks {
				t.Errorf("slimemold hooks present = %v, want %v\n%s", has, c.wantHooks, s)
			}
			if c.settings == other && !strings.Contains(s, "other-tool") {
				t.Errorf("another tool's hook was lost:\n%s", s)
			}
			if !c.wantHooks && s != c.settings {
				t.Errorf("settings.json changed:\n%s", s)
			}
		})
	}
}
