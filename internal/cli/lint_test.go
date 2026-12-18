package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/runs-on/config/pkg/validate"
)

const validLintYAML = `
runners:
  test-runner:
    cpu: [2]
    ram: [16]
    family: [c7a]

pools:
  test-pool:
    runner: test-runner
    schedule:
      - name: default
        hot: 1
        stopped: 2
`

const invalidLintYAML = `
runners:
  invalid-runner:
    cpu: "not-a-number"
    spot: "invalid-spot-value"
    family: []

pools:
  invalid-pool:
    runner: ""
    schedule:
      - name: test
        hot: -1
        stopped: -2
`

func writeRunsOnConfig(t *testing.T, dir, content string) string {
	t.Helper()

	path := filepath.Join(dir, "runs-on.yml")
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("Failed to write %s: %v", path, err)
	}
	return path
}

// lintJSONReport decodes `--format json` output: a single file's report, or
// (via Files) the all-files report. It is declared independently of the
// production structs so a renamed output field fails the tests.
type lintJSONReport struct {
	Path        string `json:"path"`
	Valid       bool   `json:"valid"`
	Diagnostics []struct {
		Message  string `json:"message"`
		Severity string `json:"severity"`
	} `json:"diagnostics"`
	Files []lintJSONReport `json:"files"`
}

// lintSARIFReport decodes the `--format sarif` fields the tests assert on.
type lintSARIFReport struct {
	Version string `json:"version"`
	Runs    []struct {
		Results []struct {
			Level   string `json:"level"`
			Message struct {
				Text string `json:"text"`
			} `json:"message"`
			Locations []struct {
				PhysicalLocation struct {
					URI string `json:"uri"`
				} `json:"physicalLocation"`
			} `json:"locations"`
		} `json:"results"`
	} `json:"runs"`
}

func decodeLintOutput[T any](t *testing.T, output string) T {
	t.Helper()

	var report T
	if err := json.Unmarshal([]byte(output), &report); err != nil {
		t.Fatalf("Failed to parse output %q: %v", output, err)
	}
	return report
}

func TestLintStdin(t *testing.T) {
	for _, tc := range []struct {
		name       string
		input      string
		wantErr    error
		wantOutput string
	}{
		{
			name:       "valid",
			input:      validLintYAML,
			wantOutput: "Configuration file '<stdin>' is valid!",
		},
		{
			name:       "invalid",
			input:      invalidLintYAML,
			wantErr:    errLintInvalid,
			wantOutput: "Configuration file '<stdin>' has",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			err := lintStdin(context.Background(), strings.NewReader(tc.input), &out, "text")
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("lintStdin() error = %v, want %v", err, tc.wantErr)
			}
			if !strings.Contains(out.String(), tc.wantOutput) {
				t.Errorf("Expected output containing %q, got: %s", tc.wantOutput, out.String())
			}
		})
	}
}

func TestLintCommand_InvalidFileReturnsError(t *testing.T) {
	tmpDir := t.TempDir()
	invalidFile := writeRunsOnConfig(t, tmpDir, invalidLintYAML)

	var out bytes.Buffer
	cmd := NewLintCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--format", "json", invalidFile})
	err := cmd.Execute()
	output := out.String()

	if !errors.Is(err, errLintInvalid) {
		t.Fatalf("Expected lint invalid error from Cobra command execution, got: %v", err)
	}

	result := decodeLintOutput[lintJSONReport](t, output)
	if result.Valid {
		t.Error("Expected valid=false for invalid command execution")
	}
	if len(result.Diagnostics) == 0 {
		t.Fatal("Expected diagnostics for invalid command execution")
	}
	if result.Diagnostics[0].Severity != "error" {
		t.Errorf("Expected first diagnostic severity error, got %s", result.Diagnostics[0].Severity)
	}
}

func TestLintAllFiles_NoFiles(t *testing.T) {
	t.Chdir(t.TempDir())

	var out bytes.Buffer
	err := lintAllFiles(context.Background(), &out, io.Discard, "text")
	output := out.String()

	if err != nil {
		t.Errorf("lintAllFiles returned error when no files found: %v", err)
	}

	if !strings.Contains(output, "No runs-on.yml files found") {
		t.Errorf("Expected 'No runs-on.yml files found' message, got: %s", output)
	}
}

func TestLintAllFiles_MultipleFiles(t *testing.T) {
	tmpDir := t.TempDir()

	subDir1 := filepath.Join(tmpDir, "dir1")
	subDir2 := filepath.Join(tmpDir, "dir2")
	if err := os.MkdirAll(subDir1, 0755); err != nil {
		t.Fatalf("Failed to create %s: %v", subDir1, err)
	}
	if err := os.MkdirAll(subDir2, 0755); err != nil {
		t.Fatalf("Failed to create %s: %v", subDir2, err)
	}

	writeRunsOnConfig(t, subDir1, validLintYAML)
	writeRunsOnConfig(t, subDir2, invalidLintYAML)

	t.Chdir(tmpDir)
	var out bytes.Buffer
	err := lintAllFiles(context.Background(), &out, io.Discard, "text")
	output := out.String()

	if !errors.Is(err, errLintInvalid) {
		t.Fatalf("Expected lint invalid error, got: %v", err)
	}

	if !strings.Contains(output, "dir1/runs-on.yml") || !strings.Contains(output, "dir2/runs-on.yml") {
		t.Errorf("Expected to find both files, got: %s", output)
	}
	if !strings.Contains(output, "Detailed errors:") {
		t.Errorf("Expected detailed errors output, got: %s", output)
	}
}

func TestLintAllFiles_SkipsGitAndNodeModules(t *testing.T) {
	tmpDir := t.TempDir()
	for dir, content := range map[string]string{
		".github":                            validLintYAML,
		".git":                               invalidLintYAML,
		filepath.Join("node_modules", "pkg"): invalidLintYAML,
	} {
		path := filepath.Join(tmpDir, dir)
		if err := os.MkdirAll(path, 0755); err != nil {
			t.Fatalf("Failed to create %s: %v", path, err)
		}
		writeRunsOnConfig(t, path, content)
	}

	t.Chdir(tmpDir)
	var out bytes.Buffer
	err := lintAllFiles(context.Background(), &out, io.Discard, "json")
	output := out.String()
	if err != nil {
		t.Fatalf("lintAllFiles returned error: %v", err)
	}

	result := decodeLintOutput[lintJSONReport](t, output)
	if len(result.Files) != 1 || result.Files[0].Path != filepath.Join(".github", "runs-on.yml") {
		t.Fatalf("Expected only .github/runs-on.yml to be linted, got %+v", result.Files)
	}
}

func TestOutputLintResults_JSONFormat(t *testing.T) {
	for _, tc := range []struct {
		name         string
		severity     validate.Severity
		message      string
		wantErr      error
		wantValid    bool
		wantSeverity string
	}{
		{
			name:         "warnings only",
			severity:     validate.SeverityWarning,
			message:      "Deprecated field",
			wantValid:    true,
			wantSeverity: "warning",
		},
		{
			name:         "with errors",
			severity:     validate.SeverityError,
			message:      "Invalid value",
			wantErr:      errLintInvalid,
			wantValid:    false,
			wantSeverity: "error",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			diags := []validate.Diagnostic{{
				Path:     "test.yml",
				Line:     7,
				Column:   3,
				Message:  tc.message,
				Severity: tc.severity,
			}}

			var out bytes.Buffer
			err := outputLintResults(&out, diags, "test.yml", "json")
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("outputLintResults() error = %v, want %v", err, tc.wantErr)
			}

			result := decodeLintOutput[lintJSONReport](t, out.String())
			if result.Valid != tc.wantValid {
				t.Errorf("valid = %v, want %v", result.Valid, tc.wantValid)
			}
			if len(result.Diagnostics) != 1 {
				t.Fatalf("Expected 1 diagnostic, got %d", len(result.Diagnostics))
			}
			if result.Diagnostics[0].Message != tc.message {
				t.Errorf("Expected diagnostic message %q, got %q", tc.message, result.Diagnostics[0].Message)
			}
			if result.Diagnostics[0].Severity != tc.wantSeverity {
				t.Errorf("Expected severity %q, got %q", tc.wantSeverity, result.Diagnostics[0].Severity)
			}
		})
	}
}

func TestOutputLintResults_SARIFFormat(t *testing.T) {
	for _, tc := range []struct {
		name      string
		severity  validate.Severity
		message   string
		wantErr   error
		wantLevel string
	}{
		{
			name:      "warnings only",
			severity:  validate.SeverityWarning,
			message:   "Deprecated field",
			wantLevel: "warning",
		},
		{
			name:      "with errors",
			severity:  validate.SeverityError,
			message:   "Invalid value",
			wantErr:   errLintInvalid,
			wantLevel: "error",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			diags := []validate.Diagnostic{{
				Path:     "test.yml",
				Line:     5,
				Column:   10,
				Message:  tc.message,
				Severity: tc.severity,
			}}

			var out bytes.Buffer
			err := outputLintResults(&out, diags, "test.yml", "sarif")
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("outputLintResults() error = %v, want %v", err, tc.wantErr)
			}

			result := decodeLintOutput[lintSARIFReport](t, out.String())
			if result.Version != "2.1.0" {
				t.Errorf("Expected SARIF version 2.1.0, got %s", result.Version)
			}
			if len(result.Runs) != 1 || len(result.Runs[0].Results) != 1 {
				t.Fatalf("Expected 1 run with 1 result, got %+v", result.Runs)
			}
			got := result.Runs[0].Results[0]
			if got.Level != tc.wantLevel {
				t.Errorf("Expected level %q, got %q", tc.wantLevel, got.Level)
			}
			if got.Message.Text != tc.message {
				t.Errorf("Expected SARIF message %q, got %q", tc.message, got.Message.Text)
			}
			if len(got.Locations) != 1 || got.Locations[0].PhysicalLocation.URI != "test.yml" {
				t.Errorf("Expected SARIF location URI to be preserved, got %+v", got.Locations)
			}
		})
	}
}

func TestOutputLintAllJSON(t *testing.T) {
	for _, tc := range []struct {
		name        string
		results     []fileResult
		wantErr     error
		wantValid   bool
		wantMessage string
	}{
		{
			name: "all valid",
			results: []fileResult{
				{
					Path:        "file1.yml",
					Valid:       true,
					Diagnostics: []validate.Diagnostic{{Severity: validate.SeverityWarning, Message: "warning"}},
				},
				{
					Path:        "file2.yml",
					Valid:       true,
					Diagnostics: []validate.Diagnostic{},
				},
			},
			wantValid: true,
		},
		{
			name: "invalid results",
			results: []fileResult{
				{
					Path:        "file1.yml",
					Valid:       false,
					Diagnostics: []validate.Diagnostic{{Path: "file1.yml", Severity: validate.SeverityError, Message: "error"}},
				},
			},
			wantErr:     errLintInvalid,
			wantValid:   false,
			wantMessage: "error",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			err := outputLintAllJSON(&out, tc.results)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("outputLintAllJSON() error = %v, want %v", err, tc.wantErr)
			}

			result := decodeLintOutput[lintJSONReport](t, out.String())
			if result.Valid != tc.wantValid {
				t.Errorf("valid = %v, want %v", result.Valid, tc.wantValid)
			}
			if len(result.Files) != len(tc.results) {
				t.Fatalf("Expected %d files, got %d", len(tc.results), len(result.Files))
			}
			for i, wantFile := range tc.results {
				if result.Files[i].Valid != wantFile.Valid {
					t.Errorf("file %s valid = %v, want %v", wantFile.Path, result.Files[i].Valid, wantFile.Valid)
				}
			}
			if tc.wantMessage != "" && (len(result.Files[0].Diagnostics) != 1 || result.Files[0].Diagnostics[0].Message != tc.wantMessage) {
				t.Errorf("Expected diagnostic message %q, got %+v", tc.wantMessage, result.Files[0].Diagnostics)
			}
		})
	}
}

func TestOutputLintAllSARIF(t *testing.T) {
	for _, tc := range []struct {
		name        string
		valid       bool
		severity    validate.Severity
		message     string
		wantErr     error
		wantLevel   string
		wantMessage string
	}{
		{
			name:        "warnings only",
			valid:       true,
			severity:    validate.SeverityWarning,
			message:     "Warning message",
			wantLevel:   "warning",
			wantMessage: "file1.yml: Warning message",
		},
		{
			name:        "invalid results",
			valid:       false,
			severity:    validate.SeverityError,
			message:     "Error message",
			wantErr:     errLintInvalid,
			wantLevel:   "error",
			wantMessage: "file1.yml: Error message",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			results := []fileResult{{
				Path:  "file1.yml",
				Valid: tc.valid,
				Diagnostics: []validate.Diagnostic{{
					Path:     "file1.yml",
					Line:     5,
					Column:   10,
					Message:  tc.message,
					Severity: tc.severity,
				}},
			}}

			var out bytes.Buffer
			err := outputLintAllSARIF(&out, results)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("outputLintAllSARIF() error = %v, want %v", err, tc.wantErr)
			}

			result := decodeLintOutput[lintSARIFReport](t, out.String())
			if len(result.Runs) != 1 || len(result.Runs[0].Results) != 1 {
				t.Fatalf("Expected 1 run with 1 result, got %+v", result.Runs)
			}
			got := result.Runs[0].Results[0]
			if got.Level != tc.wantLevel {
				t.Errorf("Expected level %q, got %q", tc.wantLevel, got.Level)
			}
			if got.Message.Text != tc.wantMessage {
				t.Errorf("Expected SARIF message %q, got %q", tc.wantMessage, got.Message.Text)
			}
		})
	}
}
