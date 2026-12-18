package cli

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/spf13/cobra"
)

type fakeSecretsSSM struct {
	params  map[string]ssmtypes.ParameterMetadata
	values  map[string]string
	putType map[string]ssmtypes.ParameterType
}

func (f *fakeSecretsSSM) DescribeParameters(_ context.Context, in *ssm.DescribeParametersInput, _ ...func(*ssm.Options)) (*ssm.DescribeParametersOutput, error) {
	prefix := ""
	for _, flt := range in.ParameterFilters {
		if aws.ToString(flt.Key) == "Name" && len(flt.Values) > 0 {
			prefix = flt.Values[0]
		}
	}
	var out []ssmtypes.ParameterMetadata
	for name, meta := range f.params {
		if strings.HasPrefix(name, prefix) {
			out = append(out, meta)
		}
	}
	return &ssm.DescribeParametersOutput{Parameters: out}, nil
}

func (f *fakeSecretsSSM) PutParameter(_ context.Context, in *ssm.PutParameterInput, _ ...func(*ssm.Options)) (*ssm.PutParameterOutput, error) {
	name := aws.ToString(in.Name)
	if f.values == nil {
		f.values = map[string]string{}
	}
	if f.putType == nil {
		f.putType = map[string]ssmtypes.ParameterType{}
	}
	if f.params == nil {
		f.params = map[string]ssmtypes.ParameterMetadata{}
	}
	now := time.Now().UTC()
	f.values[name] = aws.ToString(in.Value)
	f.putType[name] = in.Type
	f.params[name] = ssmtypes.ParameterMetadata{
		Name:             aws.String(name),
		Type:             in.Type,
		LastModifiedDate: &now,
		Version:          1,
	}
	return &ssm.PutParameterOutput{Version: 1}, nil
}

func (f *fakeSecretsSSM) DeleteParameter(_ context.Context, in *ssm.DeleteParameterInput, _ ...func(*ssm.Options)) (*ssm.DeleteParameterOutput, error) {
	name := aws.ToString(in.Name)
	if _, ok := f.params[name]; !ok {
		return nil, &ssmtypes.ParameterNotFound{}
	}
	delete(f.params, name)
	delete(f.values, name)
	return &ssm.DeleteParameterOutput{}, nil
}

func TestResolveSecretPath(t *testing.T) {
	cases := []struct {
		in        string
		canonical string
		path      string
		wantErr   bool
	}{
		{"license", "keys/license", "/runs-on/my-stack/secrets/keys/license", false},
		{"keys/license", "keys/license", "/runs-on/my-stack/secrets/keys/license", false},
		{"/runs-on/my-stack/secrets/keys/license", "keys/license", "/runs-on/my-stack/secrets/keys/license", false},
		{"enterprise-pat", "github/enterprise-pat", "/runs-on/my-stack/secrets/github/enterprise-pat", false},
		{"github/enterprise-pat", "github/enterprise-pat", "/runs-on/my-stack/secrets/github/enterprise-pat", false},
		{"stepsecurity-api-key", "github/stepsecurity-api-key", "/runs-on/my-stack/secrets/github/stepsecurity-api-key", false},
		{"github/stepsecurity-api-key", "github/stepsecurity-api-key", "/runs-on/my-stack/secrets/github/stepsecurity-api-key", false},
		{"claude_code/dev-fleet/environment-key", "claude_code/dev-fleet/environment-key", "/runs-on/my-stack/secrets/claude_code/dev-fleet/environment-key", false},
		{"claude_code/../bad/environment-key", "", "", true},
		{"unknown", "", "", true},
	}
	for _, tc := range cases {
		canon, path, err := resolveSecretPath("my-stack", tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("resolveSecretPath(%q): expected error, got %q", tc.in, path)
			}
			continue
		}
		if err != nil {
			t.Errorf("resolveSecretPath(%q): unexpected error: %v", tc.in, err)
		}
		if canon != tc.canonical || path != tc.path {
			t.Errorf("resolveSecretPath(%q) = (%q, %q), want (%q, %q)", tc.in, canon, path, tc.canonical, tc.path)
		}
	}
}

type staticConfigStore struct {
	doc  string
	etag string
}

func (s staticConfigStore) get(_ context.Context, _ string) (string, string, map[string]string, error) {
	return s.doc, s.etag, nil, nil
}

func (s staticConfigStore) put(_ context.Context, _, _, _ string, _ map[string]string) (string, error) {
	return "", nil
}

func TestListSetUnsetStackSecrets(t *testing.T) {
	now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	api := &fakeSecretsSSM{
		params: map[string]ssmtypes.ParameterMetadata{
			"/runs-on/my-stack/secrets/keys/license": {
				Name:             aws.String("/runs-on/my-stack/secrets/keys/license"),
				LastModifiedDate: &now,
				Version:          2,
			},
		},
	}
	cfgStore := staticConfigStore{
		doc: `
github:
  fleets:
    ent:
      enterprise: acme-corp
      runner: 2cpu-linux-x64
claude_code:
  fleets:
    dev:
      runner: 2cpu-linux-x64
`,
		etag: "etag-1",
	}

	entries, err := listStackSecrets(t.Context(), api, cfgStore, "my-stack", []string{"github", "claude_code"})
	if err != nil {
		t.Fatalf("listStackSecrets: %v", err)
	}
	byName := map[string]secretEntry{}
	for _, e := range entries {
		byName[e.Name] = e
	}
	if byName["keys/license"].Status != "set" || byName["keys/license"].Version != 2 {
		t.Fatalf("keys/license = %+v, want set v2", byName["keys/license"])
	}
	if byName["github/enterprise-pat"].Status != "missing (required)" || !byName["github/enterprise-pat"].Required {
		t.Fatalf("github/enterprise-pat = %+v, want missing (required)", byName["github/enterprise-pat"])
	}
	if byName["github/stepsecurity-api-key"].Status != "not set" {
		t.Fatalf("github/stepsecurity-api-key = %+v, want not set", byName["github/stepsecurity-api-key"])
	}
	if byName["claude_code/dev/environment-key"].Status != "missing (required)" {
		t.Fatalf("claude_code/dev/environment-key = %+v, want missing (required)", byName["claude_code/dev/environment-key"])
	}

	// Set enterprise PAT using alias and verify SecureString + trailing newline trimmed.
	path, err := setStackSecret(t.Context(), api, "my-stack", "enterprise-pat", "ghp_secret123\n")
	if err != nil {
		t.Fatalf("setStackSecret: %v", err)
	}
	if path != "/runs-on/my-stack/secrets/github/enterprise-pat" {
		t.Fatalf("path = %q", path)
	}
	if api.values[path] != "ghp_secret123" || api.putType[path] != ssmtypes.ParameterTypeSecureString {
		t.Fatalf("stored = (%q, %v)", api.values[path], api.putType[path])
	}

	// Empty secret is rejected.
	if _, err := setStackSecret(t.Context(), api, "my-stack", "license", "   \n"); err == nil {
		t.Fatal("expected error for empty secret")
	}

	// Unset existing, then unset again (idempotent).
	_, deleted, err := unsetStackSecret(t.Context(), api, "my-stack", "github/enterprise-pat")
	if err != nil || !deleted {
		t.Fatalf("unsetStackSecret first = (%v, %v), want (true, nil)", deleted, err)
	}
	_, deleted, err = unsetStackSecret(t.Context(), api, "my-stack", "github/enterprise-pat")
	if err != nil || deleted {
		t.Fatalf("unsetStackSecret second = (%v, %v), want (false, nil)", deleted, err)
	}
}

func TestReadSecretValue(t *testing.T) {
	cmd := &cobra.Command{}
	cmd.SetIn(bytes.NewBufferString("my-token\n"))
	v, err := readSecretValue(cmd, "/runs-on/my-stack/secrets/keys/license", true, "")
	if err != nil || v != "my-token\n" {
		t.Fatalf("stdin read = (%q, %v)", v, err)
	}

	t.Setenv("TEST_RUNSON_SECRET", "env-token")
	v, err = readSecretValue(cmd, "/runs-on/my-stack/secrets/keys/license", false, "TEST_RUNSON_SECRET")
	if err != nil || v != "env-token" {
		t.Fatalf("env read = (%q, %v)", v, err)
	}

	if _, err := readSecretValue(cmd, "/runs-on/my-stack/secrets/keys/license", true, "TEST_RUNSON_SECRET"); err == nil {
		t.Fatal("expected error when both --stdin and --from-env are set")
	}
}
