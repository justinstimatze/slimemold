package main

import (
	"crypto/md5"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A project left alone for weeks has an old status file and nothing wrong
// with it; the warning is for extraction that is failing.
func TestDeliverWarnsOnFailureNotDormancy(t *testing.T) {
	data, cwd := t.TempDir(), filepath.Join(t.TempDir(), "proj")
	tmp := filepath.Join(data, "tmp")
	for _, d := range []string{tmp, cwd} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("SLIMEMOLD_DATA_DIR", data)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ANTHROPIC_API_KEY", "test")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "sess")
	wd, _ := os.Getwd()
	t.Cleanup(func() { _ = os.Chdir(wd) })
	hash := func(s string) string { return fmt.Sprintf("%x", md5.Sum([]byte(s)))[:8] }
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(tmp, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("status-"+hash("proj")+".json", `{"timestamp":"2020-01-01T00:00:00Z"}`)

	deliver := func() string {
		in := filepath.Join(data, "in.json")
		if err := os.WriteFile(in, []byte(`{"cwd":"`+cwd+`"}`), 0600); err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(in)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		pr, pw, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		oldIn, oldOut := os.Stdin, os.Stdout
		os.Stdin, os.Stdout = f, pw
		cmdDeliver()
		os.Stdin, os.Stdout = oldIn, oldOut
		_ = pw.Close()
		out, _ := io.ReadAll(pr)
		return string(out)
	}

	if got := deliver(); got != "" {
		t.Errorf("dormant project warned: %q", got)
	}
	write("lastTurnFail-"+hash("sess")+".txt", "1")
	if got := deliver(); !strings.Contains(got, "No successful extraction") {
		t.Errorf("failing extraction stayed silent: %q", got)
	}
}
