package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadAWSConfigSkipsMissingProfileForVaultAndWhoami(t *testing.T) {
	dir := t.TempDir()
	emptyCfg := filepath.Join(dir, "config")
	emptyCreds := filepath.Join(dir, "credentials")
	if err := os.WriteFile(emptyCfg, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(emptyCreds, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_PROFILE", "does-not-exist")
	t.Setenv("AWS_CONFIG_FILE", emptyCfg)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", emptyCreds)

	// Non-vault commands must still fail when AWS config fails to load.
	if _, err := loadAWSConfig(t.Context(), []string{"info"}); err == nil {
		t.Fatal("expected loadAWSConfig error for non-vault command with missing AWS_PROFILE")
	}

	// Vault and whoami commands build their own AWS clients and must proceed.
	for _, args := range [][]string{
		{"whoami"},
		{"whoami", "--json"},
		{"vault", "ls"},
		{"vault", "session-start", "--", "/bin/true"},
		{"--stack", "dev", "vault", "session-start", "--", "/usr/bin/claude", "--resume", "cse_1"},
	} {
		if _, err := loadAWSConfig(t.Context(), args); err != nil {
			t.Errorf("loadAWSConfig(%v) unexpected error: %v", args, err)
		}
	}
}

// TestSessionStartRefusesWithoutPin runs the main entrypoint in a subprocess
// (syscall.Exec would replace the test): without a session to pin, the
// wrapper never starts the command, and a broken AWS_PROFILE is not the
// reason.
func TestSessionStartRefusesWithoutPin(t *testing.T) {
	if os.Getenv("ROC_TEST_SESSION_START_HELPER") == "1" {
		os.Exit(run(t.Context(), []string{"vault", "session-start", "--", "/bin/sh", "-c", "printf session-started"}, os.Stderr))
	}

	dir := t.TempDir()
	emptyCfg := filepath.Join(dir, "config")
	emptyCreds := filepath.Join(dir, "credentials")
	if err := os.WriteFile(emptyCfg, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(emptyCreds, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestSessionStartRefusesWithoutPin$")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	cmd.Env = append(os.Environ(),
		"ROC_TEST_SESSION_START_HELPER=1",
		"AWS_PROFILE=does-not-exist",
		"AWS_CONFIG_FILE="+emptyCfg,
		"AWS_SHARED_CREDENTIALS_FILE="+emptyCreds,
		"CLAUDE_SESSION_INGRESS_TOKEN_FILE=",
		"CLAUDE_CODE_SESSION_ACCESS_TOKEN=",
	)
	if err := cmd.Run(); err == nil {
		t.Fatalf("session-start ran without a pin: stdout=%q", stdout.String())
	}
	if stdout.String() != "" {
		t.Fatalf("stdout = %q, want nothing: the command must not start", stdout.String())
	}
	if !strings.Contains(stderr.String(), "refusing to start session") || strings.Contains(stderr.String(), "unable to load SDK config") {
		t.Fatalf("stderr = %q", stderr.String())
	}
}
