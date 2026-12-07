package cli

// RunsOn v4 stacks: sandboxes and their URIs. roc finds a v4 stack by its
// /runs-on/<stack>/cli parameter (no secrets), talks to its sandbox API
// (SigV4), its resolver function and its log prefixes, and never reads the
// stack's table. The URI grammar and the log layout are the server's:
// pkg/sandbox/protocol.go (LogPrefix, LogKey) and docs/v4/ARCHITECTURE.md
// ("roc") in the monorepo; this module cannot import them.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4signer "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/spf13/cobra"
)

// sandboxID is a sandbox (sb-) or API request (rq-) id: a prefix and 16
// Crockford base32 characters.
var sandboxID = regexp.MustCompile(`^(sb|rq)-[0-9a-hjkmnp-tv-z]{16}$`)

// sandboxRef names a sandbox or request: runs-on://<region>/<stack>/<id>, or
// a bare id on --stack in the AWS region.
type sandboxRef struct {
	Region string // "" for a bare id
	Stack  string // "" for a bare id
	ID     string
}

func (r sandboxRef) request() bool { return strings.HasPrefix(r.ID, "rq-") }

// isSandboxRef reports whether arg is a URI or a bare id rather than a job URL.
func isSandboxRef(arg string) bool {
	arg = strings.TrimSpace(arg)
	return strings.HasPrefix(arg, "runs-on://") || sandboxID.MatchString(arg)
}

func parseSandboxRef(arg string) (sandboxRef, error) {
	arg = strings.TrimSpace(arg)
	if sandboxID.MatchString(arg) {
		return sandboxRef{ID: arg}, nil
	}
	rest, ok := strings.CutPrefix(arg, "runs-on://")
	parts := strings.Split(rest, "/")
	if !ok || len(parts) != 3 || parts[0] == "" || parts[1] == "" || !sandboxID.MatchString(parts[2]) {
		return sandboxRef{}, fmt.Errorf("%q: want runs-on://<region>/<stack>/<sb-… or rq-…>, a bare sb-…/rq-… id, or a GitHub job URL", arg)
	}
	return sandboxRef{Region: parts[0], Stack: parts[1], ID: parts[2]}, nil
}

func sandboxURI(region, stack, id string) string {
	return "runs-on://" + region + "/" + stack + "/" + id
}

// v4Stack is a v4 stack's /runs-on/<stack>/cli parameter, with the AWS
// config roc reaches it with.
type v4Stack struct {
	Name           string `json:"-"`
	Product        string `json:"product"`
	Region         string `json:"region"`
	Bucket         string `json:"bucket"`
	Resolver       string `json:"resolver"`
	API            string `json:"api"`
	InterruptRole  string `json:"interrupt_role"` // the role FIS assumes for roc interrupt
	ControllerLogs string `json:"controller_logs"`
	Roles          struct {
		Operator  string `json:"operator"`
		Sandboxes string `json:"sandboxes"`
		Config    string `json:"config"` // roc stack config only; stacks before it have none
	} `json:"roles"`

	cfg     aws.Config
	http    *http.Client
	assumed bool // cfg holds one of the stack's roles
}

// errNotV4 means the stack has no CLI parameter: a v3 stack, or none.
var errNotV4 = errors.New("not a RunsOn v4 stack")

func cliParameter(stack string) string { return "/runs-on/" + stack + "/cli" }

// v4 loads the stack named by --stack (or ref, when it names one), in ref's
// region, as --role when set.
func (s *Stack) v4(cmd *cobra.Command, ref sandboxRef) (*v4Stack, error) {
	name := strings.TrimSpace(cmd.Flag("stack").Value.String())
	cfg := s.cfg.Copy()
	if ref.Stack != "" {
		name, cfg.Region = ref.Stack, ref.Region
	}
	role, err := roleOf(cmd)
	if err != nil {
		return nil, err
	}
	return loadV4Stack(cmd.Context(), cfg, name, role, ssm.NewFromConfig(cfg), sts.NewFromConfig(cfg))
}

// roleOf is the stack role the command runs as: --role, or none with
// --no-assume-role (the caller's credentials as they are), which also
// overrides the role a command takes by itself (operatorStack).
func roleOf(cmd *cobra.Command) (string, error) {
	role, named := "", false
	if f := cmd.Flag("role"); f != nil {
		role, named = strings.TrimSpace(f.Value.String()), f.Changed
	}
	if f := cmd.Flag("no-assume-role"); f != nil && f.Value.String() == "true" {
		if named && role != "" {
			return "", errors.New("--role and --no-assume-role: one or the other")
		}
		return "", nil
	}
	return role, nil
}

type ssmGetAPI interface {
	GetParameter(context.Context, *ssm.GetParameterInput, ...func(*ssm.Options)) (*ssm.GetParameterOutput, error)
}

func loadV4Stack(ctx context.Context, cfg aws.Config, name, role string, params ssmGetAPI, stsAPI stscreds.AssumeRoleAPIClient) (*v4Stack, error) {
	if name == "" {
		return nil, errors.New("stack name is required")
	}
	out, err := params.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String(cliParameter(name))})
	if err != nil {
		var nf interface{ ErrorCode() string }
		if errors.As(err, &nf) && nf.ErrorCode() == "ParameterNotFound" {
			return nil, fmt.Errorf("stack %q in %s: %w (no %s parameter)", name, cfg.Region, errNotV4, cliParameter(name))
		}
		return nil, fmt.Errorf("read %s: %w", cliParameter(name), err)
	}
	v := &v4Stack{Name: name, http: &http.Client{Timeout: 30 * time.Second}}
	if err := json.Unmarshal([]byte(aws.ToString(out.Parameter.Value)), v); err != nil || v.Product != "v4" {
		return nil, fmt.Errorf("%s: not a v4 stack's settings", cliParameter(name))
	}
	if v.Region == "" {
		v.Region = cfg.Region
	}
	cfg.Region = v.Region
	switch role {
	case "": // the caller's own credentials
	case "operator", "sandboxes", "config":
		arn := map[string]string{"operator": v.Roles.Operator, "sandboxes": v.Roles.Sandboxes, "config": v.Roles.Config}[role]
		if arn == "" {
			why := "the sandbox product is off?"
			if role == "config" {
				why = "the stack is older than this role: upgrade it, or use --role operator"
			}
			return nil, fmt.Errorf("stack %q has no %s role (%s)", name, role, why)
		}
		cfg.Credentials = aws.NewCredentialsCache(stscreds.NewAssumeRoleProvider(stsAPI, arn, func(o *stscreds.AssumeRoleOptions) {
			o.RoleSessionName = "roc"
			o.Duration = time.Hour
		}))
	default:
		return nil, fmt.Errorf("--role %q: operator, sandboxes or config", role)
	}
	v.cfg, v.assumed = cfg, role != ""
	return v, nil
}

func (v *v4Stack) uri(id string) string { return sandboxURI(v.Region, v.Name, id) }

// apiError is the sandbox API's error answer.
type apiError struct {
	Status  int
	Code    string
	Message string
}

func (e *apiError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("sandbox API: %d %s: %s", e.Status, e.Code, e.Message)
	}
	return fmt.Sprintf("sandbox API: %d %s", e.Status, e.Message)
}

// call sends one signed request to the sandbox API (a Lambda function URL,
// service lambda) and decodes its JSON answer into out.
func (v *v4Stack) call(ctx context.Context, method, path string, body, out any) error {
	if v.API == "" {
		return fmt.Errorf("stack %q has no sandbox API: add sandbox to its Products", v.Name)
	}
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(v.API, "/")+path, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	creds, err := v.cfg.Credentials.Retrieve(ctx)
	if err != nil {
		return fmt.Errorf("AWS credentials: %w", err)
	}
	sum := sha256.Sum256(payload)
	if err := v4signer.NewSigner().SignHTTP(ctx, creds, req, hex.EncodeToString(sum[:]), "lambda", v.Region, time.Now()); err != nil {
		return err
	}
	resp, err := v.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		var e struct {
			Error   string `json:"error"`
			Code    string `json:"code"`
			Message string `json:"Message"` // the function URL's own refusals
		}
		_ = json.Unmarshal(data, &e)
		msg := e.Error
		if msg == "" {
			msg = e.Message
		}
		if msg == "" {
			msg = http.StatusText(resp.StatusCode)
		}
		return &apiError{Status: resp.StatusCode, Code: e.Code, Message: msg}
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(data, out)
}

// instanceView is the compute backing a sandbox across EC2, Lambda MicroVM,
// and BYOC hosts.
type instanceView struct {
	Backend   string     `json:"backend,omitempty"`
	ID        string     `json:"id"`
	Type      string     `json:"type,omitempty"`
	Lifecycle string     `json:"lifecycle,omitempty"`
	Zone      string     `json:"zone,omitempty"`
	Size      string     `json:"size,omitempty"`
	Created   *time.Time `json:"created_at,omitempty"`
}

func (in *instanceView) summary() string {
	if in == nil {
		return ""
	}
	switch {
	case in.Backend == "lambda":
		return strings.TrimSpace("lambda " + in.Size)
	case strings.HasPrefix(in.Backend, "byoc"):
		return in.Backend
	case in.Type != "" || in.Lifecycle != "":
		return strings.TrimSpace(in.Type + " " + in.Lifecycle)
	default:
		return in.ID
	}
}

// apiRequest is a sandbox request as /v1/sandboxes (flattened) and the
// resolver show it.
type apiRequest struct {
	ID        string          `json:"id"`
	SandboxID string          `json:"sandbox_id,omitempty"`
	URI       string          `json:"uri"`
	Owner     string          `json:"owner,omitempty"`
	Status    string          `json:"status"`
	Fleet     string          `json:"fleet,omitempty"`
	Flex      json.RawMessage `json:"flex,omitempty"`
	Machine   json.RawMessage `json:"machine,omitempty"` // legacy resolver/stack fallback
	Command   string          `json:"command,omitempty"`
	Env       []string        `json:"env,omitempty"`
	TTL       string          `json:"ttl,omitempty"`
	ExpiresAt *time.Time      `json:"expires_at,omitempty"`
	Exit      *int            `json:"exit_code,omitempty"`
	Error     string          `json:"error,omitempty"`
	Failures  int             `json:"failures,omitempty"`
	Instance  *instanceView   `json:"instance,omitempty"`
	Waiting   *waitingView    `json:"waiting,omitempty"`
	Logs      *logLocation    `json:"logs,omitempty"`
	CreatedAt *time.Time      `json:"created_at,omitempty"`
	StartedAt *time.Time      `json:"started_at,omitempty"`
	EndedAt   *time.Time      `json:"ended_at,omitempty"`
	UpdatedAt *time.Time      `json:"updated_at,omitempty"`
	// Legacy timestamp/nested fields from resolver or older stacks.
	Created *time.Time   `json:"created,omitempty"`
	Started *time.Time   `json:"started,omitempty"`
	Ended   *time.Time   `json:"ended,omitempty"`
	Sandbox *sandboxView `json:"sandbox,omitempty"`
}

func (r apiRequest) createdTime() *time.Time {
	if r.CreatedAt != nil {
		return r.CreatedAt
	}
	return r.Created
}

func (r apiRequest) startedTime() *time.Time {
	if r.StartedAt != nil {
		return r.StartedAt
	}
	return r.Started
}

func (r apiRequest) endedTime() *time.Time {
	if r.EndedAt != nil {
		return r.EndedAt
	}
	return r.Ended
}

func (r apiRequest) logLoc() *logLocation {
	if r.Logs != nil {
		return r.Logs
	}
	if r.Sandbox != nil {
		return r.Sandbox.Logs
	}
	return nil
}

func (r apiRequest) inst() *instanceView {
	if r.Instance != nil {
		return r.Instance
	}
	if r.Sandbox != nil {
		return r.Sandbox.Instance
	}
	return nil
}

func (r apiRequest) sandboxURI(v *v4Stack) string {
	if r.SandboxID != "" && v != nil {
		return v.uri(r.SandboxID)
	}
	if r.Sandbox != nil {
		return r.Sandbox.URI
	}
	return ""
}

func (r apiRequest) toSandboxView(v *v4Stack) *sandboxView {
	if r.Sandbox != nil {
		return r.Sandbox
	}
	if r.SandboxID == "" && r.Instance == nil && r.Logs == nil {
		return nil
	}
	state := ""
	switch r.Status {
	case "running":
		state = "busy"
	case "starting":
		state = "assigned"
	case "succeeded", "failed", "deleted", "expired", "error":
		state = "ended"
	}
	return &sandboxView{
		ID:       r.SandboxID,
		URI:      r.sandboxURI(v),
		State:    state,
		Created:  r.createdTime(),
		Expires:  r.ExpiresAt,
		Instance: r.Instance,
		Logs:     r.Logs,
	}
}

func (r apiRequest) done() bool {
	switch r.Status {
	case "queued", "starting", "running":
		return false
	}
	return true
}

// sandboxView is a sandbox as the API and the resolver show it.
type sandboxView struct {
	ID       string          `json:"id"`
	URI      string          `json:"uri"`
	Group    string          `json:"group,omitempty"`
	Adapter  string          `json:"adapter,omitempty"`
	State    string          `json:"state,omitempty"`
	Created  *time.Time      `json:"created,omitempty"`
	Expires  *time.Time      `json:"expires,omitempty"`
	Assigned *time.Time      `json:"assigned_at,omitempty"`
	Binding  json.RawMessage `json:"binding,omitempty"`
	End      *sandboxEnd     `json:"end,omitempty"`
	Instance *instanceView   `json:"instance,omitempty"`
	Logs     *logLocation    `json:"logs,omitempty"`
}

type sandboxEnd struct {
	Code   string     `json:"code"`
	Detail string     `json:"detail,omitempty"`
	At     *time.Time `json:"at,omitempty"`
	Exit   *int       `json:"exit,omitempty"`
}

type logLocation struct {
	Bucket string `json:"bucket"`
	Prefix string `json:"prefix"`
	Group  string `json:"group,omitempty"` // sandboxd's log, stream <instance>/agent
}

// resolution is the resolver's answer.
type resolution struct {
	Error     string          `json:"error,omitempty"`
	Sandboxes []sandboxView   `json:"sandboxes"`
	Request   *apiRequest     `json:"request,omitempty"`
	Job       json.RawMessage `json:"job,omitempty"`
	Truncated bool            `json:"truncated,omitempty"` // a list: the newest only
	// The fleets book ({"fleets": true}) and legacy pools ({"pools": true}).
	Fleets []fleetView          `json:"fleets,omitempty"`
	Flex   map[string]*flexView `json:"flex,omitempty"`
	At     *time.Time           `json:"at,omitempty"`
}
