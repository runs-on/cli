package cli

import (
	"io"
	"log"
	"os"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/spf13/cobra"
)

type RunsOnConfig struct {
	StackName              string
	Product                runsOnProduct
	IngressURL             string
	ServiceLogGroupName    string
	EC2InstanceLogGroupArn string
	JobDiagnosticsResolver string
	CacheBucket            string
	// InstanceRoleID is the runner instance role's unique ID, which names
	// each instance's telemetry capture prefix.
	InstanceRoleID string
	AWSConfig      aws.Config
}

func NewRootCmd(stack *Stack) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "roc",
		Short: "RunsOn CLI",
		// main prints the returned error once.
		SilenceErrors: true,
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			// Flags and arguments are valid by now, so a failure is not a
			// usage problem.
			cmd.SilenceUsage = true
			if region, _ := cmd.Flags().GetString("region"); region != "" {
				stack.cfg.Region = region
			}
			return nil
		},
	}
	cmd.SetFlagErrorFunc(func(_ *cobra.Command, err error) error {
		return &ExitError{Code: exitUsage, Err: err}
	})

	defaultStack := "runs-on"
	for _, envVar := range []string{"RUNS_ON_STACK_NAME", "RUNS_ON_STACK"} {
		if stackName, ok := os.LookupEnv(envVar); ok {
			defaultStack = stackName
			break
		}
	}

	cmd.PersistentFlags().String("stack", defaultStack, "CloudFormation stack name")
	cmd.PersistentFlags().BoolP("debug", "d", false, "Enable debug output")
	cmd.PersistentFlags().String("region", "", "AWS region (default: your AWS configuration's)")
	cmd.PersistentFlags().String("role", "", "v4 stacks: assume one of the stack's roc roles: operator, sandboxes or config")
	cmd.PersistentFlags().Bool("no-assume-role", false, "v4 stacks: use your credentials as they are, where a command assumes the stack's operator role by itself (a CI job whose own role holds the rights)")

	cmd.AddCommand(
		NewSandboxCmd(stack),
		NewVaultCmd(stack),
		NewWhoamiCmd(stack),
		NewStackCmd(stack),
		NewInfoCmd(stack),
		NewLogsCmd(stack),
		NewConnectCmd(stack),
		NewInterruptCmd(stack),
		NewOtelCmd(stack),
		NewCleanupCmd(stack),
		NewMigrateCmd(stack),
		NewLintCmd(),
		NewVersionCmd(),
	)

	return cmd
}

// debugLogger returns the logger for --debug output, which goes to stderr.
func debugLogger(cmd *cobra.Command) *log.Logger {
	out := io.Discard
	if debug, _ := cmd.Flags().GetBool("debug"); debug {
		out = cmd.ErrOrStderr()
	}
	return log.New(out, "", 0)
}
