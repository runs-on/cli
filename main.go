package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"roc/internal/cli"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/config"
)

func main() {
	os.Exit(run(context.Background(), os.Args[1:], os.Stderr))
}

func loadAWSConfig(ctx context.Context, args []string) (aws.Config, error) {
	cfg, err := config.LoadDefaultConfig(ctx,
		config.WithRetryer(func() aws.Retryer {
			return retry.AddWithMaxAttempts(retry.NewStandard(), 10)
		}),
	)
	if err != nil {
		// Vault and whoami build their own IMDS/broker clients and must still
		// run when shared AWS config loading fails (e.g. a missing AWS_PROFILE).
		if cli.SkipsAWSConfig(cli.NewRootCmd(cli.NewStack(aws.Config{})), args) {
			return aws.Config{}, nil
		}
		return aws.Config{}, err
	}
	return cfg, nil
}

func run(ctx context.Context, args []string, stderr io.Writer) int {
	cfg, err := loadAWSConfig(ctx, args)
	if err != nil {
		fmt.Fprintf(stderr, "unable to load SDK config: %v\n", err)
		return 1
	}

	root := cli.NewRootCmd(cli.NewStack(cfg))
	root.SetArgs(args)
	if err := root.ExecuteContext(ctx); err != nil {
		code := 1
		var exit *cli.ExitError
		if errors.As(err, &exit) {
			code = exit.Code
		}
		if msg := err.Error(); msg != "" {
			fmt.Fprintln(stderr, msg)
		}
		return code
	}
	return 0
}
