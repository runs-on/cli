package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials/ec2rolecreds"
	"github.com/aws/aws-sdk-go-v2/feature/ec2/imds"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

const (
	claudeSessionTokenFileEnv = "CLAUDE_SESSION_INGRESS_TOKEN_FILE"
	claudeSessionTokenEnv     = "CLAUDE_CODE_SESSION_ACCESS_TOKEN"

	identityBrokerProofTTL      = 60 * time.Second
	identityBrokerInvokeTimeout = 30 * time.Second
)

var errAgentPinned = errors.New("agent sessions cannot use the per-user vault")

var errNotInClaudeSession = errors.New("roc vault works inside Claude Code sessions on a RunsOn stack for now (laptop sign-in comes later)")

type callerIdentityProof struct {
	URL string `json:"url"`
}

type identityBrokerRequest struct {
	CallerIdentity callerIdentityProof `json:"caller_identity"`
	SessionToken   string              `json:"session_token"`
}

type identityBrokerResponse struct {
	AgentPinned     bool   `json:"agent_pinned,omitempty"`
	User            string `json:"user"`
	Email           string `json:"email,omitempty"`
	Table           string `json:"table"`
	Region          string `json:"region"`
	AccessKeyID     string `json:"access_key_id"`
	SecretAccessKey string `json:"secret_access_key"`
	SessionToken    string `json:"session_token"`
	Expiration      string `json:"expiration"`
}

type lambdaInvokeAPI interface {
	Invoke(context.Context, *lambda.InvokeInput, ...func(*lambda.Options)) (*lambda.InvokeOutput, error)
}

type vaultBrokerAPI interface {
	Exchange(ctx context.Context) (*identityBrokerResponse, error)
}

func inClaudeSession() bool {
	return strings.TrimSpace(os.Getenv(claudeSessionTokenFileEnv)) != "" ||
		strings.TrimSpace(os.Getenv(claudeSessionTokenEnv)) != ""
}

// readClaudeSessionToken returns the current Anthropic session token,
// preferring CLAUDE_SESSION_INGRESS_TOKEN_FILE (which Claude Code keeps fresh
// across refreshes) and falling back to CLAUDE_CODE_SESSION_ACCESS_TOKEN.
func readClaudeSessionToken() (string, error) {
	if !inClaudeSession() {
		return "", errNotInClaudeSession
	}
	if path := strings.TrimSpace(os.Getenv(claudeSessionTokenFileEnv)); path != "" {
		if data, err := os.ReadFile(path); err == nil {
			if tok := strings.TrimSpace(string(data)); tok != "" {
				return tok, nil
			}
		}
	}
	if tok := strings.TrimSpace(os.Getenv(claudeSessionTokenEnv)); tok != "" {
		return tok, nil
	}
	return "", errors.New("the Claude Code session token is empty or unreadable")
}

// presignVaultCallerIdentity signs a short-lived regional STS
// GetCallerIdentity URL that proves the sandbox's own IAM role to the identity
// broker.
func presignVaultCallerIdentity(ctx context.Context, client *sts.PresignClient) (callerIdentityProof, error) {
	if client == nil {
		return callerIdentityProof{}, errors.New("STS presign client is not configured")
	}
	presigned, err := client.PresignGetCallerIdentity(ctx, &sts.GetCallerIdentityInput{}, func(options *sts.PresignOptions) {
		options.ClientOptions = append(options.ClientOptions, sts.WithAPIOptions(addVaultCallerIdentityProofTTL))
	})
	if err != nil {
		return callerIdentityProof{}, fmt.Errorf("presign caller identity: %w", err)
	}
	return callerIdentityProof{URL: presigned.URL}, nil
}

func addVaultCallerIdentityProofTTL(stack *middleware.Stack) error {
	return stack.Build.Add(vaultCallerIdentityProofTTL{}, middleware.Before)
}

type vaultCallerIdentityProofTTL struct{}

func (vaultCallerIdentityProofTTL) ID() string {
	return "RunsOn:VaultCallerIdentityProofTTL"
}

func (vaultCallerIdentityProofTTL) HandleBuild(ctx context.Context, in middleware.BuildInput, next middleware.BuildHandler) (middleware.BuildOutput, middleware.Metadata, error) {
	req, ok := in.Request.(*smithyhttp.Request)
	if !ok {
		return middleware.BuildOutput{}, middleware.Metadata{}, fmt.Errorf("expected smithy HTTP request, got %T", in.Request)
	}
	query := req.URL.Query()
	query.Set("X-Amz-Expires", strconv.FormatInt(int64(identityBrokerProofTTL/time.Second), 10))
	req.URL.RawQuery = query.Encode()
	return next.HandleBuild(ctx, in)
}

type lambdaIdentityBroker struct {
	lambdaClient lambdaInvokeAPI
	presign      func(context.Context) (callerIdentityProof, error)
	readToken    func() (string, error)
	functionName string
}

func (b *lambdaIdentityBroker) Exchange(ctx context.Context) (*identityBrokerResponse, error) {
	tok, err := b.readToken()
	if err != nil {
		return nil, err
	}
	proof, err := b.presign(ctx)
	if err != nil {
		return nil, err
	}
	payload, err := json.Marshal(identityBrokerRequest{
		CallerIdentity: proof,
		SessionToken:   tok,
	})
	if err != nil {
		return nil, fmt.Errorf("marshal identity broker request: %w", err)
	}
	invokeCtx, cancel := context.WithTimeout(ctx, identityBrokerInvokeTimeout)
	defer cancel()
	output, err := b.lambdaClient.Invoke(invokeCtx, &lambda.InvokeInput{
		FunctionName: aws.String(b.functionName),
		Payload:      payload,
	})
	if err != nil {
		return nil, fmt.Errorf("invoke identity broker %s: %w", b.functionName, err)
	}
	if output.FunctionError != nil && strings.TrimSpace(*output.FunctionError) != "" {
		return nil, fmt.Errorf("identity broker refused: %s", parseLambdaErrorMessage(output.Payload))
	}
	var resp identityBrokerResponse
	if err := json.Unmarshal(output.Payload, &resp); err != nil {
		return nil, fmt.Errorf("decode identity broker response: %w", err)
	}
	if resp.AgentPinned {
		return nil, errAgentPinned
	}
	if resp.User == "" || resp.Table == "" || resp.AccessKeyID == "" || resp.SecretAccessKey == "" || resp.SessionToken == "" {
		return nil, errors.New("identity broker returned an incomplete response")
	}
	return &resp, nil
}

func parseLambdaErrorMessage(payload []byte) string {
	var parsed struct {
		ErrorMessage string `json:"errorMessage"`
	}
	if err := json.Unmarshal(payload, &parsed); err == nil && strings.TrimSpace(parsed.ErrorMessage) != "" {
		return strings.TrimSpace(parsed.ErrorMessage)
	}
	const maxLen = 512
	s := strings.TrimSpace(string(payload))
	if s == "" {
		return "function returned an error"
	}
	if len(s) > maxLen {
		return s[:maxLen] + "... (truncated)"
	}
	return s
}

// vaultCredProvider adapts the identity broker into an aws.CredentialsProvider
// so aws.NewCredentialsCache automatically refreshes UserRole credentials
// before expiry during long-running vault commands.
type vaultCredProvider struct {
	broker vaultBrokerAPI

	mu      sync.Mutex
	initial *identityBrokerResponse
}

func (p *vaultCredProvider) Retrieve(ctx context.Context) (aws.Credentials, error) {
	p.mu.Lock()
	resp := p.initial
	p.initial = nil
	p.mu.Unlock()

	if resp == nil {
		var err error
		resp, err = p.broker.Exchange(ctx)
		if err != nil {
			return aws.Credentials{}, err
		}
	}
	creds := aws.Credentials{
		AccessKeyID:     resp.AccessKeyID,
		SecretAccessKey: resp.SecretAccessKey,
		SessionToken:    resp.SessionToken,
		Source:          "runs-on-identity-broker",
	}
	if exp, err := time.Parse(time.RFC3339, resp.Expiration); err == nil {
		creds.CanExpire = true
		creds.Expires = exp
	}
	return creds, nil
}

type vaultSession struct {
	User       string
	Email      string
	Stack      string
	Table      string
	Region     string
	InstanceID string
	Store      *vaultStore
}

// openVaultSessionFn is replaced by unit tests to inject fake broker and
// DynamoDB clients without touching EC2 IMDS or AWS.
var openVaultSessionFn = openVaultSession

func openVaultSession(ctx context.Context, stackName, region string) (*vaultSession, error) {
	if !inClaudeSession() {
		return nil, errNotInClaudeSession
	}
	stackName = strings.TrimSpace(stackName)
	if stackName == "" {
		return nil, errors.New("stack name is required (set RUNS_ON_STACK or --stack)")
	}
	region = resolveVaultRegion(region)
	if region == "" {
		return nil, errors.New("AWS region is required (set RUNS_ON_AWS_REGION, AWS_REGION, or --region)")
	}

	// Always authenticate to the identity broker with the sandbox's own EC2
	// instance role from IMDS, ignoring any AWS_* credentials a person's vault
	// may have exported into the session.
	imdsClient := imds.New(imds.Options{})
	baseCfg := aws.Config{
		Region: region,
		Credentials: aws.NewCredentialsCache(ec2rolecreds.New(func(o *ec2rolecreds.Options) {
			o.Client = imdsClient
		})),
	}
	stsClient := sts.NewFromConfig(baseCfg)
	presignClient := sts.NewPresignClient(stsClient)
	broker := &lambdaIdentityBroker{
		lambdaClient: lambda.NewFromConfig(baseCfg),
		presign: func(ctx context.Context) (callerIdentityProof, error) {
			return presignVaultCallerIdentity(ctx, presignClient)
		},
		readToken:    readClaudeSessionToken,
		functionName: stackName + "-identity",
	}

	resp, err := broker.Exchange(ctx)
	if err != nil {
		return nil, err
	}

	vaultRegion := strings.TrimSpace(resp.Region)
	if vaultRegion == "" {
		vaultRegion = region
	}
	ddbCfg := aws.Config{
		Region:      vaultRegion,
		Credentials: aws.NewCredentialsCache(&vaultCredProvider{broker: broker, initial: resp}),
	}
	instanceID := resolveSandboxInstanceID(ctx, imdsClient)
	store := newVaultStore(dynamodb.NewFromConfig(ddbCfg), resp.Table, resp.User, instanceID)
	return &vaultSession{
		User:       resp.User,
		Email:      resp.Email,
		Stack:      stackName,
		Table:      resp.Table,
		Region:     vaultRegion,
		InstanceID: instanceID,
		Store:      store,
	}, nil
}

func resolveVaultRegion(flagRegion string) string {
	for _, v := range []string{flagRegion, os.Getenv("RUNS_ON_AWS_REGION"), os.Getenv("AWS_REGION"), os.Getenv("AWS_DEFAULT_REGION")} {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func resolveSandboxInstanceID(ctx context.Context, imdsClient *imds.Client) string {
	if id := strings.TrimSpace(os.Getenv("RUNS_ON_INSTANCE_ID")); id != "" {
		return id
	}
	if imdsClient != nil {
		mctx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		if out, err := imdsClient.GetMetadata(mctx, &imds.GetMetadataInput{Path: "instance-id"}); err == nil {
			defer out.Content.Close()
			if b, err := io.ReadAll(io.LimitReader(out.Content, 128)); err == nil {
				if id := strings.TrimSpace(string(b)); id != "" {
					return id
				}
			}
		}
	}
	if host, err := os.Hostname(); err == nil && strings.TrimSpace(host) != "" {
		return strings.TrimSpace(host)
	}
	return "unknown"
}
