package cli

import (
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/spf13/cobra"
)

func NewConnectCmd(stack *Stack) *cobra.Command {
	var watch bool

	cmd := &cobra.Command{
		Use:           "connect JOB_URL|SESSION_URL|SANDBOX",
		Short:         "Connect to the instance running a specific job, or a v4 sandbox, via SSM",
		Args:          cobra.ExactArgs(1),
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			// Check local prerequisites before any lookup, so --watch does not
			// wait for a job only to fail here.
			plugin, err := sessionPlugin(cmd.Context(), cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			if t, ok, err := stack.v4TargetOf(cmd, args[0]); err != nil || ok {
				if err != nil {
					return err
				}
				return t.connect(cmd, plugin, watch, !isSandboxRef(args[0]))
			}
			job, err := parseGitHubJobURL(args[0])
			if err != nil {
				return err
			}
			config, err := stack.discoverResources(cmd)
			if err != nil {
				return err
			}
			if err := config.validateJobLookup(); err != nil {
				return err
			}

			ctx := cmd.Context()
			ssmClient := ssm.NewFromConfig(config.AWSConfig)
			facts, err := lookupWorkflowJobFacts(ctx, config, job, watch, debugLogger(cmd))
			if err != nil {
				return err
			}
			instanceID := facts.CurrentInstanceID

			// Check if instance is running and get platform type
			describeInput := &ssm.DescribeInstanceInformationInput{
				Filters: []types.InstanceInformationStringFilter{
					{
						Key:    aws.String("InstanceIds"),
						Values: []string{instanceID},
					},
				},
			}
			describeOutput, err := ssmClient.DescribeInstanceInformation(ctx, describeInput)
			if err != nil {
				return fmt.Errorf("failed to check instance status: %w", err)
			}
			if len(describeOutput.InstanceInformationList) == 0 {
				return fmt.Errorf("instance %s is not running or not registered with SSM", instanceID)
			}

			fmt.Fprintf(cmd.OutOrStdout(), "Connecting to instance %s...\n", instanceID)

			// Determine shell command based on platform type
			shellCmd := "cd /home/runner && sudo -s bash"
			if describeOutput.InstanceInformationList[0].PlatformType == "Windows" {
				// will still work even if directory does not exist (defaults to C:\Windows\system32)
				shellCmd = "cd C:\\actions-runner; powershell"
			}

			return startSSMSession(ctx, config.AWSConfig, plugin, ssmSession{
				Target: instanceID, DocumentName: "AWS-StartInteractiveCommand",
				Parameters: map[string][]string{"command": {shellCmd}},
			})
		},
	}

	cmd.Flags().BoolVar(&watch, "watch", false, "Wait for instance ID if not found")
	return cmd
}

// connect opens a shell on a v4 target: a job's as v3's (the runner's
// directory, root), a sandbox's as roc sandbox ssh.
func (t *v4Target) connect(cmd *cobra.Command, plugin string, watch, job bool) error {
	ctx := cmd.Context()
	sb, err := await(ctx, cmd, watch, t.online)
	if err != nil {
		return err
	}
	shell := "sudo -i"
	switch {
	case job && sb.windows:
		shell = `cd C:\actions-runner; powershell`
	case job:
		shell = "cd /home/runner && sudo -s bash"
	case sb.windows:
		shell = "powershell"
	}
	fmt.Fprintf(cmd.ErrOrStderr(), "Connecting to %s (%s)...\n", sb.view.URI, sb.instance)
	return startSSMSession(ctx, t.v.cfg, plugin, ssmSession{
		Target: sb.instance, DocumentName: "AWS-StartInteractiveCommand",
		Parameters: map[string][]string{"command": {shell}},
	})
}
