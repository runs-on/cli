package cli

import (
	"bytes"
	"strings"
	"testing"
)

// --debug is one root flag, so every command accepts the spellings the
// commands used to define themselves, and debug output goes to stderr.
func TestDebugFlagOnEveryCommand(t *testing.T) {
	tests := []struct {
		args      []string
		wantDebug bool
	}{
		{args: []string{"logs"}},
		{args: []string{"logs", "-d"}, wantDebug: true},
		{args: []string{"stack", "logs", "-d"}, wantDebug: true},
		{args: []string{"connect", "--debug"}, wantDebug: true},
		{args: []string{"interrupt", "--debug"}, wantDebug: true},
	}
	for _, tt := range tests {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			root := NewRootCmd(&Stack{})
			var stdout, stderr bytes.Buffer
			root.SetOut(&stdout)
			root.SetErr(&stderr)
			cmd, flags, err := root.Find(tt.args)
			if err != nil {
				t.Fatalf("Find(%v): %v", tt.args, err)
			}
			if err := cmd.ParseFlags(flags); err != nil {
				t.Fatalf("ParseFlags(%v): %v", flags, err)
			}

			debugLogger(cmd).Print("debug line")

			want := ""
			if tt.wantDebug {
				want = "debug line\n"
			}
			if stderr.String() != want || stdout.Len() != 0 {
				t.Errorf("stdout = %q, stderr = %q; want only %q on stderr", stdout.String(), stderr.String(), want)
			}
		})
	}
}

// migrate is a stack command: roc stack migrate check|config, and no
// top-level roc migrate.
func TestMigrateUnderStack(t *testing.T) {
	root := NewRootCmd(&Stack{})
	for _, args := range [][]string{{"stack", "migrate", "check"}, {"stack", "migrate", "config"}} {
		cmd, _, err := root.Find(args)
		if err != nil {
			t.Fatalf("Find(%v): %v", args, err)
		}
		if got, want := cmd.CommandPath(), "roc "+strings.Join(args, " "); got != want {
			t.Errorf("Find(%v) = %q, want %q", args, got, want)
		}
	}
	if cmd, _, err := root.Find([]string{"migrate", "check"}); err == nil {
		t.Errorf("Find(migrate check) = %q, want an unknown command", cmd.CommandPath())
	}
}
