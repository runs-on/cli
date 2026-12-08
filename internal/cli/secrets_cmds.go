package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"regexp"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"
	"golang.org/x/term"
)

type secretsSSMAPI interface {
	DescribeParameters(context.Context, *ssm.DescribeParametersInput, ...func(*ssm.Options)) (*ssm.DescribeParametersOutput, error)
	PutParameter(context.Context, *ssm.PutParameterInput, ...func(*ssm.Options)) (*ssm.PutParameterOutput, error)
	DeleteParameter(context.Context, *ssm.DeleteParameterInput, ...func(*ssm.Options)) (*ssm.DeleteParameterOutput, error)
}

var secretFleetName = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

func secretsPrefix(env string) string {
	return "/runs-on/v4/" + env + "/"
}

// secretsStack is the stack the secrets commands act on, as its operator,
// and the env its secrets live under.
func secretsStack(stack *Stack, cmd *cobra.Command) (*v4Stack, string, error) {
	v, err := operatorStack(stack, cmd)
	if err != nil {
		return nil, "", err
	}
	env := strings.TrimSpace(v.Env)
	if env == "" {
		return nil, "", fmt.Errorf("stack %s: its roc settings name no env: update the stack", v.Name)
	}
	return v, env, nil
}

// resolveSecretPath maps a short alias or canonical secret key to its canonical
// key and full SSM SecureString parameter path under /runs-on/v4/<env>/.
func resolveSecretPath(env, raw string) (canonical, path string, err error) {
	name := strings.TrimSpace(raw)
	name = strings.TrimPrefix(name, secretsPrefix(env))
	name = strings.TrimPrefix(name, "/")
	switch name {
	case "license", "keys/license":
		canonical = "keys/license"
	case "enterprise-pat", "github/enterprise-pat":
		canonical = "github/enterprise-pat"
	case "stepsecurity-api-key", "github/stepsecurity-api-key":
		canonical = "github/stepsecurity-api-key"
	default:
		if rest, ok := strings.CutPrefix(name, "claude_code/"); ok {
			if fleet, ok := strings.CutSuffix(rest, "/environment-key"); ok && secretFleetName.MatchString(fleet) {
				canonical = "claude_code/" + fleet + "/environment-key"
			}
		}
	}
	if canonical == "" {
		return "", "", fmt.Errorf("unknown secret %q: want license, github/enterprise-pat, github/stepsecurity-api-key, or claude_code/<fleet>/environment-key", raw)
	}
	return canonical, secretsPrefix(env) + canonical, nil
}

type secretEntry struct {
	Name         string     `json:"name"`
	Path         string     `json:"path"`
	Status       string     `json:"status"` // "set", "not set", "missing (required)"
	Required     bool       `json:"required,omitempty"`
	LastModified *time.Time `json:"last_modified,omitempty"`
	Version      int64      `json:"version,omitempty"`
}

func listStackSecrets(ctx context.Context, api secretsSSMAPI, cfgStore configStore, env string, products []string) ([]secretEntry, error) {
	prefix := secretsPrefix(env)
	existing := map[string]ssmtypes.ParameterMetadata{}
	var nextToken *string
	for {
		out, err := api.DescribeParameters(ctx, &ssm.DescribeParametersInput{
			ParameterFilters: []ssmtypes.ParameterStringFilter{{
				Key:    aws.String("Name"),
				Option: aws.String("BeginsWith"),
				Values: []string{prefix},
			}},
			NextToken: nextToken,
		})
		if err != nil {
			return nil, fmt.Errorf("describe SSM parameters under %s: %w", prefix, err)
		}
		for _, p := range out.Parameters {
			if key, ok := strings.CutPrefix(aws.ToString(p.Name), prefix); ok {
				existing[key] = p
			}
		}
		if out.NextToken == nil || *out.NextToken == "" {
			break
		}
		nextToken = out.NextToken
	}

	hasProduct := func(name string) bool {
		return len(products) == 0 || slices.Contains(products, name)
	}

	required := map[string]bool{}
	expected := []string{"keys/license"}
	if hasProduct("github") {
		expected = append(expected, "github/enterprise-pat", "github/stepsecurity-api-key")
	}

	// Best-effort read of config/stack.yml to discover per-fleet claude_code
	// environment keys and enterprise fleets that require github/enterprise-pat.
	if cfgStore != nil {
		if doc, etag, _, err := cfgStore.get(ctx, stackConfigKey); err == nil && etag != "" && strings.TrimSpace(doc) != "" {
			var cfg stackConfig
			if yaml.Unmarshal([]byte(doc), &cfg) == nil {
				if cfg.GitHub != nil {
					for _, f := range cfg.GitHub.Fleets {
						if f != nil && strings.TrimSpace(f.Enterprise) != "" {
							required["github/enterprise-pat"] = true
						}
					}
				}
				if cfg.ClaudeCode != nil {
					fleets := make([]string, 0, len(cfg.ClaudeCode.Fleets))
					for k := range cfg.ClaudeCode.Fleets {
						fleets = append(fleets, k)
					}
					slices.Sort(fleets)
					for _, k := range fleets {
						key := "claude_code/" + k + "/environment-key"
						expected = append(expected, key)
						required[key] = true
					}
				}
			}
		}
	}

	seen := map[string]bool{}
	var keys []string
	for _, k := range expected {
		if !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	var extras []string
	for k := range existing {
		if !seen[k] {
			seen[k] = true
			extras = append(extras, k)
		}
	}
	slices.Sort(extras)
	keys = append(keys, extras...)

	entries := make([]secretEntry, 0, len(keys))
	for _, k := range keys {
		entry := secretEntry{
			Name:     k,
			Path:     prefix + k,
			Required: required[k],
		}
		if meta, ok := existing[k]; ok {
			entry.Status = "set"
			entry.Version = meta.Version
			if meta.LastModifiedDate != nil {
				t := meta.LastModifiedDate.UTC()
				entry.LastModified = &t
			}
		} else if required[k] {
			entry.Status = "missing (required)"
		} else {
			entry.Status = "not set"
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

func setStackSecret(ctx context.Context, api secretsSSMAPI, env, rawName, value string) (string, error) {
	_, path, err := resolveSecretPath(env, rawName)
	if err != nil {
		return "", err
	}
	value = strings.TrimRight(value, "\r\n")
	if strings.TrimSpace(value) == "" {
		return "", errors.New("secret value must not be empty")
	}
	_, err = api.PutParameter(ctx, &ssm.PutParameterInput{
		Name:      aws.String(path),
		Type:      ssmtypes.ParameterTypeSecureString,
		Value:     aws.String(value),
		Overwrite: aws.Bool(true),
	})
	if err != nil {
		return "", fmt.Errorf("put SSM parameter %s: %w", path, err)
	}
	return path, nil
}

func unsetStackSecret(ctx context.Context, api secretsSSMAPI, env, rawName string) (path string, deleted bool, err error) {
	_, path, err = resolveSecretPath(env, rawName)
	if err != nil {
		return "", false, err
	}
	_, err = api.DeleteParameter(ctx, &ssm.DeleteParameterInput{
		Name: aws.String(path),
	})
	if err != nil {
		var notFound *ssmtypes.ParameterNotFound
		if errors.As(err, &notFound) {
			return path, false, nil
		}
		return "", false, fmt.Errorf("delete SSM parameter %s: %w", path, err)
	}
	return path, true, nil
}

func readSecretValue(cmd *cobra.Command, path string, fromStdin bool, fromEnv string) (string, error) {
	if fromEnv != "" && fromStdin {
		return "", errors.New("cannot combine --from-env and --stdin")
	}
	if fromEnv != "" {
		v := os.Getenv(fromEnv)
		if strings.TrimSpace(v) == "" {
			return "", fmt.Errorf("environment variable %s is empty or unset", fromEnv)
		}
		return v, nil
	}
	in := cmd.InOrStdin()
	f, isFile := in.(*os.File)
	if fromStdin || !isFile || !term.IsTerminal(int(f.Fd())) {
		data, err := io.ReadAll(io.LimitReader(in, 64<<10))
		if err != nil {
			return "", fmt.Errorf("read secret from stdin: %w", err)
		}
		return string(data), nil
	}

	fmt.Fprintf(cmd.ErrOrStderr(), "Enter secret value for %s: ", path)
	value, err := readHidden(int(f.Fd()))
	fmt.Fprintln(cmd.ErrOrStderr())
	if err != nil {
		return "", fmt.Errorf("read secret without echo: %w", err)
	}
	return string(value), nil
}

// readHidden reads a line from the terminal fd without echo (Windows
// consoles too), and puts the terminal back when Ctrl-C interrupts the read,
// which would otherwise leave echo off.
func readHidden(fd int) ([]byte, error) {
	state, err := term.GetState(fd)
	if err != nil {
		return nil, err
	}
	interrupted := make(chan os.Signal, 1)
	signal.Notify(interrupted, os.Interrupt)
	done := make(chan struct{})
	defer func() {
		signal.Stop(interrupted)
		close(done)
	}()
	go func() {
		select {
		case <-interrupted:
			_ = term.Restore(fd, state)
			os.Exit(130)
		case <-done:
		}
	}()
	return term.ReadPassword(fd)
}

func NewSecretsCmd(stack *Stack) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "secrets",
		Short: "List, set and unset a v4 stack's SSM SecureString secrets",
		Long: `Manage a RunsOn v4 stack's SSM Parameter Store SecureString secrets under
/runs-on/v4/<env>/. Secret values are never stored in Terraform state and are
never printed by this command; the controller polls SSM every minute and
picks up changes automatically.

Supported secret names (aliases in parentheses):
  keys/license                         (license)
  github/enterprise-pat                (enterprise-pat)
  github/stepsecurity-api-key          (stepsecurity-api-key)
  claude_code/<fleet>/environment-key`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runSecretsList(stack, cmd, asJSON)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "output as JSON")
	cmd.AddCommand(newSecretsListCmd(stack), newSecretsSetCmd(stack), newSecretsUnsetCmd(stack))
	return cmd
}

func runSecretsList(stack *Stack, cmd *cobra.Command, asJSON bool) error {
	v, env, err := secretsStack(stack, cmd)
	if err != nil {
		return err
	}
	ssmClient := ssm.NewFromConfig(v.cfg)
	var cfgStore configStore
	if v.Bucket != "" {
		cfgStore = s3ConfigStore{s3.NewFromConfig(v.cfg), v.Bucket}
	}
	entries, err := listStackSecrets(cmd.Context(), ssmClient, cfgStore, env, v.Products)
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(entries)
	}
	tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tSSM PATH\tSTATUS\tUPDATED")
	for _, e := range entries {
		updated := "-"
		if e.LastModified != nil {
			updated = e.LastModified.Format(time.RFC3339)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", e.Name, e.Path, e.Status, updated)
	}
	return tw.Flush()
}

func newSecretsListCmd(stack *Stack) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List a stack's SSM secret paths and status (never prints values)",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runSecretsList(stack, cmd, asJSON)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "output as JSON")
	return cmd
}

func newSecretsSetCmd(stack *Stack) *cobra.Command {
	var (
		fromStdin bool
		fromEnv   string
	)
	cmd := &cobra.Command{
		Use:   "set NAME",
		Short: "Set an SSM SecureString secret (reads from prompt, stdin, or --from-env)",
		Long: `Write a SecureString secret under /runs-on/v4/<env>/ without passing the
value on the command line. Reads from --from-env, piped stdin (--stdin), or a
hidden interactive prompt.

The controller reloads SSM parameters every minute.`,
		Example: `  roc stack secrets set license
  printf '%s' "$RUNS_ON_LICENSE" | roc stack secrets set license --stdin
  roc stack secrets set github/enterprise-pat --from-env GITHUB_ENTERPRISE_PAT
  roc stack secrets set claude_code/my-fleet/environment-key`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			v, env, err := secretsStack(stack, cmd)
			if err != nil {
				return err
			}
			_, path, err := resolveSecretPath(env, args[0])
			if err != nil {
				return err
			}
			val, err := readSecretValue(cmd, path, fromStdin, fromEnv)
			if err != nil {
				return err
			}
			written, err := setStackSecret(cmd.Context(), ssm.NewFromConfig(v.cfg), env, args[0], val)
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Updated %s (controller reloads within a minute).\n", written)
			return nil
		},
	}
	cmd.Flags().BoolVar(&fromStdin, "stdin", false, "read secret value from stdin")
	cmd.Flags().StringVar(&fromEnv, "from-env", "", "read secret value from an environment variable")
	return cmd
}

func newSecretsUnsetCmd(stack *Stack) *cobra.Command {
	return &cobra.Command{
		Use:     "unset NAME",
		Aliases: []string{"rm", "delete"},
		Short:   "Delete an SSM SecureString secret",
		Example: `  roc stack secrets unset github/enterprise-pat`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			v, env, err := secretsStack(stack, cmd)
			if err != nil {
				return err
			}
			path, deleted, err := unsetStackSecret(cmd.Context(), ssm.NewFromConfig(v.cfg), env, args[0])
			if err != nil {
				return err
			}
			if !deleted {
				fmt.Fprintf(cmd.OutOrStdout(), "%s is already unset.\n", path)
				return nil
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Deleted %s (controller reloads within a minute).\n", path)
			return nil
		},
	}
}
