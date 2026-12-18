package cli

// The v4 sandbox commands: run, new, ls, info and rm, named as boat's.

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"text/tabwriter"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/spf13/cobra"
)

// NewSandboxCmd groups all v4 sandbox commands (`roc sandbox ...`).
func NewSandboxCmd(stack *Stack) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "sandbox",
		Short: "Create, inspect, and interact with v4 sandboxes",
	}
	cmd.AddCommand(
		NewRunCmd(stack),
		NewNewCmd(stack),
		newSandboxFleetsCmd(stack),
		NewLsCmd(stack),
		NewSSHCmd(stack),
		NewExecCmd(stack),
		NewCpCmd(stack),
		NewForwardCmd(stack),
		NewExtendCmd(stack),
		NewRmCmd(stack),
	)
	return cmd
}

// ExitError ends roc with Code, printing Err when there is one.
type ExitError struct {
	Code int
	Err  error
}

func (e *ExitError) Error() string {
	if e.Err == nil {
		return ""
	}
	return e.Err.Error()
}

func (e *ExitError) Unwrap() error { return e.Err }

// roc sandbox run's exit codes besides the command's own.
const (
	exitUsage   = 2
	exitTimeout = 124
	exitNoRun   = 125
	exitSignal  = 130
)

func usageError(format string, a ...any) error {
	return &ExitError{Code: exitUsage, Err: fmt.Errorf(format, a...)}
}

func isTerminal(f any) bool {
	file, ok := f.(*os.File)
	if !ok {
		return false
	}
	info, err := file.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

// sandboxText keeps formatting whitespace but strips terminal controls and
// invisible direction changes from untrusted text.
func sandboxText(s string) string {
	return strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && (unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp)) {
			return -1
		}
		return r
	}, s)
}

// sandboxTextWriter filters each write with sandboxText. Output chunks can
// split a character: it holds a trailing incomplete one for the next write.
type sandboxTextWriter struct {
	io.Writer
	tail []byte
}

func (w *sandboxTextWriter) Write(p []byte) (int, error) {
	b := append(w.tail, p...)
	w.tail = nil
	for i := len(b) - 1; i >= max(0, len(b)-utf8.UTFMax); i-- {
		if utf8.RuneStart(b[i]) {
			if !utf8.FullRune(b[i:]) {
				w.tail, b = bytes.Clone(b[i:]), b[:i]
			}
			break
		}
	}
	if _, err := io.WriteString(w.Writer, sandboxText(string(b))); err != nil {
		return 0, err
	}
	return len(p), nil
}

func sandboxOutput(w io.Writer) io.Writer {
	if isTerminal(w) {
		return &sandboxTextWriter{Writer: w}
	}
	return w
}

// wantJSON is --json, on by default when stdout is not a terminal.
func wantJSON(cmd *cobra.Command) bool {
	if f := cmd.Flag("json"); f != nil && f.Changed {
		on, _ := strconv.ParseBool(f.Value.String())
		return on
	}
	return !isTerminal(cmd.OutOrStdout())
}

func printJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(sandboxOutput(w))
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

// machineFlags select either a named sandbox fleet (--fleet) or an ad-hoc flex
// machine (--flex label string and/or explicit machine flags).
type machineFlags struct {
	fleet, flex, backend, size, runner, image, volume string
	family, extras                                    []string
	cpu, ram                                          []int
	spot, private, nestedVirt                         bool
}

var flexFlagNames = []string{
	"flex", "backend", "size", "runner", "image", "volume",
	"family", "cpu", "ram", "spot", "private", "nested-virt", "extras",
}

func (m *machineFlags) add(cmd *cobra.Command) {
	f := cmd.Flags()
	f.StringVar(&m.fleet, "fleet", "", "Named sandbox fleet from config/stack.yml (see 'roc sandbox fleets')")
	f.StringVar(&m.flex, "flex", "", "Flex label shorthand, such as 'family=c8g.2xlarge/spot=false/image=ubuntu26-full-arm64' (explicit flags below win)")
	f.StringVar(&m.backend, "backend", "", "Flex compute backend: ec2 or lambda")
	f.StringVar(&m.size, "size", "", "Flex Lambda MicroVM size: 512mb, 1gb, 2gb, 4gb, or 8gb")
	f.StringVar(&m.runner, "runner", "", "Flex runner name, such as 2cpu-linux-x64")
	f.StringVar(&m.image, "image", "", "Flex image name, such as ubuntu26-full-arm64 or a MicroVM image")
	f.StringSliceVar(&m.family, "family", nil, "Flex EC2 instance families or types (repeatable)")
	f.IntSliceVar(&m.cpu, "cpu", nil, "Flex vCPUs (one, or a range as 4,8)")
	f.IntSliceVar(&m.ram, "ram", nil, "Flex memory in GB (one, or a range as 16,32)")
	f.BoolVar(&m.spot, "spot", false, "Flex EC2 spot capacity (on by default for EC2; pass --spot=false for on-demand)")
	f.StringVar(&m.volume, "volume", "", "Flex root volume, such as 80gb:gp3")
	f.BoolVar(&m.private, "private", false, "Flex launch in a private subnet")
	f.BoolVar(&m.nestedVirt, "nested-virt", false, "Flex enable nested virtualization")
	f.StringSliceVar(&m.extras, "extras", nil, "Flex extras: efs mounts the stack's EFS /sandbox directory at /mnt/efs")
}

// parseMachineLabel reads a runs-on flex label (k=v parts joined by "/" or ",",
// lists joined by "+") into the API's flex object.
func parseMachineLabel(label string) (map[string]any, error) {
	m := map[string]any{}
	parts := strings.FieldsFunc(strings.TrimSpace(label), func(r rune) bool { return r == '/' || r == ',' })
	for _, part := range parts {
		if part = strings.TrimSpace(part); part == "" {
			continue
		}
		k, v, ok := strings.Cut(part, "=")
		k = strings.ReplaceAll(strings.TrimSpace(k), "-", "_")
		if !ok {
			if k == "nested_virt" {
				m[k] = true
				continue
			}
			return nil, fmt.Errorf("--flex: %q is not key=value", part)
		}
		v = strings.TrimSpace(v)
		if v == "" {
			return nil, fmt.Errorf("--flex: %q is not key=value", part)
		}
		switch k {
		case "runs_on":
			// The workflow label's run id: not a machine field.
		case "backend", "size", "runner", "image", "volume":
			m[k] = v
		case "family", "extras":
			m[k] = strings.Split(v, "+")
		case "cpu", "ram":
			var ns []int
			for _, s := range strings.Split(v, "+") {
				n, err := strconv.Atoi(s)
				if err != nil || n <= 0 {
					return nil, fmt.Errorf("--flex: %s=%s: want whole numbers above 0", k, v)
				}
				ns = append(ns, n)
			}
			m[k] = ns
		case "spot", "private", "nested_virt":
			b, err := strconv.ParseBool(v)
			if err != nil {
				return nil, fmt.Errorf("--flex: %s=%s: want true or false", k, v)
			}
			m[k] = b
		default:
			return nil, fmt.Errorf("--flex: %q is not supported for sandboxes", k)
		}
	}
	return m, nil
}

func (m *machineFlags) buildTarget(cmd *cobra.Command) (fleet string, flex map[string]any, err error) {
	hasFleet := strings.TrimSpace(m.fleet) != ""
	hasFlex := false
	for _, name := range flexFlagNames {
		if f := cmd.Flags().Lookup(name); f != nil && f.Changed {
			hasFlex = true
			break
		}
	}
	if hasFleet && hasFlex {
		return "", nil, errors.New("--fleet cannot be combined with --flex or machine flags")
	}
	if !hasFleet && !hasFlex {
		return "", nil, errors.New("specify --fleet <name> or --flex / machine flags (see 'roc sandbox fleets')")
	}
	if hasFleet {
		return strings.TrimSpace(m.fleet), nil, nil
	}
	out, err := parseMachineLabel(m.flex)
	if err != nil {
		return "", nil, err
	}
	set := func(flag, key string, v any) {
		if cmd.Flags().Changed(flag) {
			out[key] = v
		}
	}
	set("backend", "backend", m.backend)
	set("size", "size", m.size)
	set("runner", "runner", m.runner)
	set("image", "image", m.image)
	set("volume", "volume", m.volume)
	set("family", "family", m.family)
	set("cpu", "cpu", m.cpu)
	set("ram", "ram", m.ram)
	set("spot", "spot", m.spot)
	set("private", "private", m.private)
	set("nested-virt", "nested_virt", m.nestedVirt)
	set("extras", "extras", m.extras)
	if len(out) == 0 {
		return "", nil, errors.New("--flex label must specify at least one key=value pair")
	}
	return "", out, nil
}

// parseEnv reads -e K=V (or -e K, taken from roc's own environment).
func parseEnv(vals []string, lookup func(string) (string, bool)) (map[string]string, error) {
	env := map[string]string{}
	for _, kv := range vals {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			if v, ok = lookup(k); !ok {
				return nil, fmt.Errorf("-e %s: not set here; pass %s=VALUE", k, k)
			}
		}
		if k == "" {
			return nil, fmt.Errorf("-e %q: want NAME=VALUE", kv)
		}
		env[k] = v
	}
	return env, nil
}

// shellCommand joins argv for the sandbox's shell: one argument is a
// script as written, several are quoted words.
func shellCommand(args []string) string {
	if len(args) == 1 {
		return args[0]
	}
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = shellQuote(a)
	}
	return strings.Join(quoted, " ")
}

// shellQuote quotes one word for a POSIX shell, when it needs it.
func shellQuote(a string) string {
	if a != "" && strings.Trim(a, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_./=:,+@%") == "" {
		return a
	}
	return "'" + strings.ReplaceAll(a, "'", `'"'"'`) + "'"
}

// sandboxBody is a POST /v1/sandboxes request (strict oneOf: fleet or flex).
type sandboxBody struct {
	Fleet   string            `json:"fleet,omitempty"`
	Flex    map[string]any    `json:"flex,omitempty"`
	Command string            `json:"command,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	TTL     string            `json:"ttl,omitempty"`
}

func newSandboxBody(cmd *cobra.Command, m *machineFlags, env []string, ttl time.Duration) (sandboxBody, error) {
	fleet, flex, err := m.buildTarget(cmd)
	if err != nil {
		return sandboxBody{}, usageError("%w", err)
	}
	vars, err := parseEnv(env, os.LookupEnv)
	if err != nil {
		return sandboxBody{}, usageError("%w", err)
	}
	b := sandboxBody{Fleet: fleet, Flex: flex, Env: vars}
	if ttl < 0 {
		return sandboxBody{}, usageError("--ttl must be positive")
	}
	if ttl > 0 {
		b.TTL = ttl.String()
	}
	return b, nil
}

// chunkFollower reads one log stream's chunks in order:
// <prefix><stream>/<seq08>-<unixms>.log, as sandboxd writes them.
type chunkFollower struct {
	api     s3LogAPI
	bucket  string
	prefix  string // <logs prefix><stream>/
	after   string
	exitKey string // set when the exec exit object appears
}

type s3LogAPI interface {
	ListObjectsV2(context.Context, *s3.ListObjectsV2Input, ...func(*s3.Options)) (*s3.ListObjectsV2Output, error)
	GetObject(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error)
}

type logChunk struct {
	at   time.Time
	data []byte
}

// chunkTime is the time of a chunk's first byte, from its key.
func chunkTime(key string) time.Time {
	base := key[strings.LastIndex(key, "/")+1:]
	_, ms, _ := strings.Cut(strings.TrimSuffix(base, ".log"), "-")
	n, err := strconv.ParseInt(ms, 10, 64)
	if err != nil {
		return time.Time{}
	}
	return time.UnixMilli(n)
}

func (f *chunkFollower) next(ctx context.Context) ([]logChunk, error) {
	var out []logChunk
	var token *string
	for {
		in := &s3.ListObjectsV2Input{Bucket: aws.String(f.bucket), Prefix: aws.String(f.prefix)}
		if token != nil {
			in.ContinuationToken = token
		} else if f.after != "" {
			in.StartAfter = aws.String(f.after)
		}
		page, err := f.api.ListObjectsV2(ctx, in)
		if err != nil {
			return out, err
		}
		for _, o := range page.Contents {
			key := aws.ToString(o.Key)
			if key == f.prefix+"exit" {
				f.exitKey = key
			}
			if !strings.HasSuffix(key, ".log") {
				continue
			}
			obj, err := f.api.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(f.bucket), Key: aws.String(key)})
			if err != nil {
				return out, err
			}
			data, err := io.ReadAll(obj.Body)
			_ = obj.Body.Close()
			if err != nil {
				return out, err
			}
			out = append(out, logChunk{at: chunkTime(key), data: data})
			f.after = key
		}
		if !aws.ToBool(page.IsTruncated) || aws.ToString(page.NextContinuationToken) == "" {
			return out, nil
		}
		token = page.NextContinuationToken
	}
}

func newFollower(v *v4Stack, api s3LogAPI, loc *logLocation, stream string) *chunkFollower {
	bucket := loc.Bucket
	if bucket == "" {
		bucket = v.Bucket
	}
	return &chunkFollower{api: api, bucket: bucket, prefix: loc.Prefix + stream + "/"}
}

// resolve asks the stack's resolver about a sandbox, request or job id
// (operators), or {"list": true}.
func (v *v4Stack) resolve(ctx context.Context, event map[string]any) (*resolution, error) {
	if v.Resolver == "" {
		return nil, fmt.Errorf("stack %q has no resolver function", v.Name)
	}
	payload, _ := json.Marshal(event)
	out, err := lambda.NewFromConfig(v.cfg).Invoke(ctx, &lambda.InvokeInput{FunctionName: aws.String(v.Resolver), Payload: payload})
	if err != nil {
		return nil, err
	}
	if out.FunctionError != nil {
		return nil, fmt.Errorf("resolver failed: %s", aws.ToString(out.FunctionError))
	}
	var r resolution
	if err := json.Unmarshal(out.Payload, &r); err != nil {
		return nil, fmt.Errorf("resolver answer: %w", err)
	}
	if r.Error != "" {
		return nil, &apiError{Status: 404, Message: r.Error}
	}
	return &r, nil
}

// denied reports a refusal by IAM: the API's 403, or an AWS call's.
func denied(err error) bool {
	var ae *apiError
	if errors.As(err, &ae) {
		return ae.Status == 403
	}
	return isAccessDenied(err)
}

func isNotFound(err error) bool {
	var ae *apiError
	return errors.As(err, &ae) && ae.Status == 404
}

// lookup finds a sandbox or request through the resolver (operators),
// or a request through the sandbox API (the sandboxes role, which may not
// call the resolver).
func (v *v4Stack) lookup(ctx context.Context, ref sandboxRef) (*resolution, error) {
	res, err := v.resolve(ctx, map[string]any{"id": ref.ID})
	if denied(err) && ref.request() && v.API != "" {
		var r apiRequest
		if err := v.call(ctx, "GET", "/v1/sandboxes/"+ref.ID, nil, &r); err != nil {
			return nil, err
		}
		out := &resolution{Request: &r}
		if sb := r.toSandboxView(v); sb != nil {
			out.Sandboxes = []sandboxView{*sb}
		}
		return out, nil
	}
	switch {
	case denied(err):
		return nil, fmt.Errorf("%s: this role sees only sandbox API requests (rq-…); use --role operator", ref.ID)
	case isNotFound(err):
		return nil, fmt.Errorf("%s: no such sandbox on stack %q in %s (records are kept 7 days)", ref.ID, v.Name, v.Region)
	}
	return res, err
}

func (s *Stack) loadRef(cmd *cobra.Command, arg string) (*v4Stack, sandboxRef, error) {
	ref, err := parseSandboxRef(arg)
	if err != nil {
		return nil, ref, usageError("%w", err)
	}
	v, err := s.v4(cmd, ref)
	return v, ref, err
}

func NewRunCmd(stack *Stack) *cobra.Command {
	var (
		m       machineFlags
		env     []string
		timeout time.Duration
		detach  bool
		asJSON  bool
		keep    bool
		ttl     time.Duration
	)
	cmd := &cobra.Command{
		Use:   "run (--fleet NAME | --flex LABEL | [machine flags]) [-e K=V] [--ttl D] [--timeout D] [--keep] [--detach] -- COMMAND [ARG...]",
		Short: "Run a command in a fresh v4 sandbox, stream its output and exit with its code",
		Long: `Run a command in a fresh sandbox of a RunsOn v4 stack.

Target either a named sandbox fleet (--fleet) or an ad-hoc flex machine
(--flex / machine flags). See 'roc sandbox fleets' for what the stack offers.

roc prints the sandbox's URI on stderr, streams the command's output on
stdout, prints a summary line on stderr and exits with the command's exit
code. The sandbox ends with the command unless --keep is passed.

Exit codes: the command's own; 124 when --timeout passes; 125 when no
sandbox could run the command; 130 on Ctrl-C (the sandbox is deleted);
1 for roc's own errors; 2 for bad flags.`,
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.ArgsLenAtDash() < 0 && len(args) > 0 || cmd.ArgsLenAtDash() > 0 {
				return usageError("put the command after --: roc sandbox run [flags] -- COMMAND")
			}
			if len(args) == 0 {
				return usageError("a command is required: roc sandbox run [flags] -- COMMAND")
			}
			if timeout < 0 {
				return usageError("--timeout must be positive")
			}
			if keep && (detach || asJSON) {
				return usageError("--keep cannot be combined with --detach or --json")
			}
			sandboxTTL := ttl
			if !keep && sandboxTTL == 0 && timeout > 0 {
				sandboxTTL = timeout
			}
			body, err := newSandboxBody(cmd, &m, env, sandboxTTL)
			if err != nil {
				return err
			}
			v, err := stack.v4(cmd, sandboxRef{})
			if err != nil {
				return err
			}
			if keep {
				return runKept(cmd, v, body, shellCommand(args), timeout)
			}
			body.Command = shellCommand(args)
			return runSandbox(cmd, v, body, runOptions{timeout: timeout, detach: detach, json: asJSON})
		},
	}
	m.add(cmd)
	cmd.Flags().StringArrayVarP(&env, "env", "e", nil, "Environment variable K=V, or K to pass roc's own (repeatable)")
	cmd.Flags().DurationVar(&timeout, "timeout", 0, "End the command after this long (exit 124)")
	cmd.Flags().BoolVar(&detach, "detach", false, "Print the URI and return at once")
	cmd.Flags().BoolVar(&keep, "keep", false, "Leave the sandbox up after the command, for roc sandbox ssh, exec and cp (until --ttl or roc sandbox rm)")
	cmd.Flags().DurationVar(&ttl, "ttl", 0, "Sandbox TTL (up to fleet or flex max_ttl)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Print JSON lines: one per output chunk, then a summary")
	return cmd
}

type runOptions struct {
	timeout time.Duration
	detach  bool
	json    bool
}

func runSandbox(cmd *cobra.Command, v *v4Stack, body sandboxBody, o runOptions) error {
	stdout, stderr := cmd.OutOrStdout(), cmd.ErrOrStderr()
	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var r apiRequest
	if err := v.call(ctx, "POST", "/v1/sandboxes", body, &r); err != nil {
		return err
	}
	if o.detach {
		if o.json {
			return printJSON(stdout, r)
		}
		_, err := fmt.Fprintln(stdout, r.URI)
		return err
	}
	fmt.Fprintf(stderr, "%s   %s\n", r.URI, r.Status)

	var deadline <-chan time.Time
	if o.timeout > 0 {
		t := time.NewTimer(o.timeout)
		defer t.Stop()
		deadline = t.C
	}
	type pollResult struct {
		req     apiRequest
		changed bool
		err     error
	}
	pollCtx, cancelPoll := context.WithCancel(ctx)
	polls := make(chan pollResult, 1)
	var pollWG sync.WaitGroup
	defer func() {
		cancelPoll()
		pollWG.Wait()
	}()
	var pace pacer
	startPoll := func(cur apiRequest) {
		pollWG.Add(1)
		go func() {
			defer pollWG.Done()
			if err := pace.wait(pollCtx); err != nil {
				polls <- pollResult{err: err}
				return
			}
			changed, err := v.pollSandbox(pollCtx, &cur)
			polls <- pollResult{req: cur, changed: changed, err: err}
		}()
	}

	abort := func(code int, why string) error {
		cancelPoll()
		dctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := v.call(dctx, "DELETE", "/v1/sandboxes/"+r.ID, nil, nil); err != nil {
			fmt.Fprintf(stderr, "roc: delete %s: %v\n", r.URI, err)
		}
		return &ExitError{Code: code, Err: fmt.Errorf("%s: %s deleted", why, r.URI)}
	}

	api := s3.NewFromConfig(v.cfg)
	stream := sandboxOutput(stdout)
	var out *chunkFollower
	updateLogs := func() {
		if loc := r.Logs; loc != nil {
			if f := newFollower(v, api, loc, "output"); out == nil || out.prefix != f.prefix {
				out = f // a new sandbox: the request moved after a failure
			}
		}
	}
	pull := func() error {
		if out == nil {
			return nil
		}
		chunks, err := out.next(ctx)
		for _, c := range chunks {
			if o.json {
				_ = printJSON(stdout, map[string]any{"type": "output", "time": c.at.UTC(), "data": string(c.data)})
			} else if _, werr := stream.Write(c.data); werr != nil {
				return werr
			}
		}
		return err
	}
	updateLogs()
	status, started := r.Status, time.Now()
	showStatus := isTerminal(stderr)
	// The status comes from long polls, one at a time in a goroutine; the
	// output from S3, every second meanwhile.
	handle := func(res pollResult) error {
		if res.err != nil {
			if ctx.Err() != nil {
				return abort(exitSignal, "interrupted")
			}
			fmt.Fprintf(stderr, "roc: %v (retrying)\n", res.err)
		} else if res.changed {
			r = res.req
			line := r.Status
			if w := r.Waiting; w != nil {
				line += ": " + w.why()
			}
			if line != status {
				status = line
				if !r.done() && (r.Waiting != nil || showStatus) {
					fmt.Fprintf(stderr, "%s   %s\n", r.URI, sandboxText(line))
				}
			}
			updateLogs()
		}
		if !r.done() {
			startPoll(r)
		}
		return nil
	}
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	if !r.done() {
		startPoll(r)
	}
	for !r.done() {
		// A poll that came back while the output was read wins over the
		// deadline and Ctrl-C: the command may have ended in time.
		select {
		case res := <-polls:
			if err := handle(res); err != nil {
				return err
			}
			continue
		default:
		}
		select {
		case <-ctx.Done():
			return abort(exitSignal, "interrupted")
		case <-deadline:
			return abort(exitTimeout, "--timeout "+o.timeout.String()+" passed")
		case <-tick.C:
			if err := pull(); err != nil && ctx.Err() == nil {
				fmt.Fprintf(stderr, "roc: output: %s\n", sandboxText(err.Error()))
			}
		case res := <-polls:
			if err := handle(res); err != nil {
				return err
			}
		}
	}
	// sandboxd ships the output before it reports the exit. The follower
	// keeps its place, so a failed read is tried once more.
	err := pull()
	if err != nil && ctx.Err() == nil {
		err = pull()
	}
	if err != nil {
		fmt.Fprintf(stderr, "roc: output: %s\n", sandboxText(err.Error()))
	}
	return finishRun(stdout, stderr, v, r, time.Since(started), o.json)
}

// runExit maps a finished request to roc sandbox run's exit code.
func runExit(r apiRequest) (int, string) {
	switch {
	case r.Exit != nil:
		return *r.Exit, ""
	case r.Status == "expired":
		return exitTimeout, "the TTL ended the command"
	case r.Status == "succeeded":
		return 0, ""
	}
	why := sandboxText(r.Error)
	if why == "" {
		why = "the request ended " + r.Status
	}
	return exitNoRun, why
}

func finishRun(stdout, stderr io.Writer, v *v4Stack, r apiRequest, took time.Duration, asJSON bool) error {
	code, why := runExit(r)
	uri := r.sandboxURI(v)
	inst := r.Instance
	var itype, lifecycle string
	if inst != nil {
		itype, lifecycle = inst.Type, inst.Lifecycle
	}
	if asJSON {
		_ = printJSON(stdout, map[string]any{
			"type": "summary", "exit": code, "seconds": int(took.Seconds()), "status": r.Status,
			"error": why, "instance_type": itype, "lifecycle": lifecycle, "instance": inst,
			"uri": uri, "request": r.URI, "ended": true,
		})
	} else {
		parts := []string{"exit " + strconv.Itoa(code), took.Round(time.Second).String()}
		if s := inst.summary(); s != "" {
			parts = append(parts, s)
		}
		if uri != "" {
			parts = append(parts, uri+" ended")
		}
		if why != "" {
			parts = append(parts, why)
		}
		fmt.Fprintln(stderr, sandboxText(strings.Join(parts, " · ")))
	}
	if code == 0 {
		return nil
	}
	return &ExitError{Code: code}
}

// waitStarted follows a request until its sandbox runs or it ends.
func (v *v4Stack) waitStarted(ctx context.Context, r *apiRequest, stderr io.Writer) error {
	shown := ""
	var pace pacer
	for r.Status == "queued" || r.Status == "starting" {
		// A held launch says why once, whatever stderr is: it can last.
		status := r.Status
		if w := r.Waiting; w != nil {
			status += ": " + w.why()
		}
		if status != shown && (r.Waiting != nil || isTerminal(stderr)) {
			fmt.Fprintf(stderr, "%s   %s\n", r.URI, sandboxText(status))
		}
		shown = status
		if err := pace.wait(ctx); err != nil {
			return err
		}
		if _, err := v.pollSandbox(ctx, r); err != nil {
			return err
		}
	}
	return nil
}

// runKept is roc sandbox run --keep: a held sandbox (roc sandbox new), then
// the command through Run Command (roc sandbox exec). The sandbox stays up.
func runKept(cmd *cobra.Command, v *v4Stack, body sandboxBody, script string, timeout time.Duration) error {
	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	stderr := cmd.ErrOrStderr()
	env := body.Env
	body.Env = nil // the held sandbox needs none: the command gets them
	if len(env) > 0 {
		fmt.Fprintln(stderr, "roc: warning: with --keep, -e variables are passed in SSM Run Command parameters and recorded in SSM Command History; avoid passing secrets with --keep -e")
	}
	var r apiRequest
	if err := v.call(ctx, "POST", "/v1/sandboxes", body, &r); err != nil {
		return err
	}
	fmt.Fprintf(stderr, "%s   %s\n", r.URI, r.Status)
	if err := v.waitStarted(ctx, &r, stderr); err != nil {
		return err
	}
	if r.done() {
		_, why := runExit(r)
		return &ExitError{Code: exitNoRun, Err: fmt.Errorf("%s ended %s: %s", r.URI, r.Status, why)}
	}
	ref, _ := parseSandboxRef(r.URI)
	var sb *liveSandbox
	var err error
	for range 30 { // Session Manager hears of a new instance within seconds
		if sb, err = v.reach(ctx, ref); err == nil || !errors.Is(err, errNoInstance) || ctx.Err() != nil {
			break
		}
		time.Sleep(2 * time.Second)
	}
	if err != nil {
		return &ExitError{Code: exitNoRun, Err: err}
	}
	started := time.Now()
	res := v.remoteExec(ctx, sb, withEnv(sb.windows, env, script), timeout, cmd.OutOrStdout())
	code := res.code
	if res.err != nil && code == 0 {
		code = exitNoRun
	}
	fmt.Fprintf(stderr, "exit %d · %s · %s kept: roc sandbox ssh, exec, cp, extend or rm it\n", code, time.Since(started).Round(time.Second), sb.view.URI)
	return exitOf(res)
}

// withEnv prefixes a script with its variables. They travel in Run
// Command's parameters, which its history keeps.
func withEnv(windows bool, env map[string]string, script string) string {
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		if windows {
			fmt.Fprintf(&b, "$env:%s = '%s'; ", k, strings.ReplaceAll(env[k], "'", "''"))
		} else {
			fmt.Fprintf(&b, "export %s=%s; ", k, shellQuote(env[k]))
		}
	}
	return b.String() + script
}

func NewNewCmd(stack *Stack) *cobra.Command {
	var (
		m      machineFlags
		env    []string
		ttl    time.Duration
		detach bool
	)
	cmd := &cobra.Command{
		Use:   "new (--fleet NAME | --flex LABEL | [machine flags]) [-e K=V] [--ttl D]",
		Short: "Start a v4 sandbox that waits until deleted or its TTL, and print its URI",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			body, err := newSandboxBody(cmd, &m, env, ttl)
			if err != nil {
				return err
			}
			v, err := stack.v4(cmd, sandboxRef{})
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			var r apiRequest
			if err := v.call(ctx, "POST", "/v1/sandboxes", body, &r); err != nil {
				return err
			}
			if !detach {
				if err := v.waitStarted(ctx, &r, cmd.ErrOrStderr()); err != nil {
					return err
				}
			}
			if wantJSON(cmd) {
				if err := printJSON(cmd.OutOrStdout(), r); err != nil {
					return err
				}
			} else {
				fmt.Fprintln(cmd.OutOrStdout(), r.URI)
			}
			if r.done() {
				code, why := runExit(r)
				if code == 0 {
					code = exitNoRun
				}
				return &ExitError{Code: code, Err: fmt.Errorf("%s ended %s: %s", r.URI, r.Status, why)}
			}
			return nil
		},
	}
	m.add(cmd)
	cmd.Flags().StringArrayVarP(&env, "env", "e", nil, "Environment variable K=V, or K to pass roc's own (repeatable)")
	cmd.Flags().DurationVar(&ttl, "ttl", 0, "How long the sandbox stays up (up to fleet or flex max_ttl)")
	cmd.Flags().BoolVar(&detach, "detach", false, "Return at once instead of waiting for the sandbox to start")
	cmd.Flags().Bool("json", false, "Print JSON (the default when stdout is not a terminal)")
	return cmd
}

func NewLsCmd(stack *Stack) *cobra.Command {
	var (
		all    bool
		fleet  string
		status string
	)
	cmd := &cobra.Command{
		Use:     "ls",
		Aliases: []string{"list"},
		Short:   "List open v4 sandboxes (filter with --all, --fleet, --status)",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			v, err := stack.v4(cmd, sandboxRef{})
			if err != nil {
				return err
			}
			ctx, w := cmd.Context(), cmd.OutOrStdout()
			var res *resolution
			team := false
			if all && fleet == "" && status == "" {
				var err error
				res, err = v.resolve(ctx, map[string]any{"list": true})
				// Without the operator's resolver: every API sandbox, which
				// the sandboxes role reaches anyway.
				if team = denied(err); err != nil && !team {
					return err
				}
			}
			if all && fleet == "" && status == "" && !team {
				if res.Truncated {
					fmt.Fprintf(cmd.ErrOrStderr(), "Showing the newest %d live sandboxes only.\n", len(res.Sandboxes))
				}
				if wantJSON(cmd) {
					return printJSON(w, map[string]any{"sandboxes": res.Sandboxes})
				}
				tw := tabwriter.NewWriter(&sandboxTextWriter{Writer: w}, 0, 0, 3, ' ', 0)
				fmt.Fprintln(tw, "URI\tSTATE\tGROUP\tINSTANCE\tAGE\tFOR")
				for _, sb := range res.Sandboxes {
					fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", sb.URI, sb.State, sb.Group, sb.Instance.summary(), age(sb.Created), bindingOf(sb))
				}
				return tw.Flush()
			}
			var list struct {
				Sandboxes []apiRequest `json:"sandboxes"`
				Truncated bool         `json:"truncated,omitempty"`
			}
			q := url.Values{}
			if all || team {
				q.Set("all", "true")
			}
			if fleet != "" {
				q.Set("fleet", fleet)
			}
			if status != "" {
				q.Set("status", status)
			}
			path := "/v1/sandboxes"
			if enc := q.Encode(); enc != "" {
				path += "?" + enc
			}
			if err := v.call(ctx, "GET", path, nil, &list); err != nil {
				return err
			}
			if list.Truncated {
				fmt.Fprintf(cmd.ErrOrStderr(), "Showing the newest %d sandboxes only.\n", len(list.Sandboxes))
			}
			if wantJSON(cmd) {
				return printJSON(w, list)
			}
			showOwner := all || team
			tw := tabwriter.NewWriter(&sandboxTextWriter{Writer: w}, 0, 0, 3, ' ', 0)
			if showOwner {
				fmt.Fprintln(tw, "URI\tSTATUS\tFLEET\tINSTANCE\tAGE\tOWNER\tCOMMAND")
			} else {
				fmt.Fprintln(tw, "URI\tSTATUS\tFLEET\tINSTANCE\tAGE\tCOMMAND")
			}
			for _, r := range list.Sandboxes {
				target := r.Fleet
				if target == "" {
					target = "flex"
				}
				inst := r.Instance.summary()
				if inst == "" {
					inst = "-"
				}
				if showOwner {
					fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", r.URI, r.Status, target, inst, age(r.createdTime()), ownerName(r.Owner), clip(r.Command, 50))
				} else {
					fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", r.URI, r.Status, target, inst, age(r.createdTime()), clip(r.Command, 50))
				}
			}
			return tw.Flush()
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "Every API sandbox of the team (or stack-wide with the operator role when unfiltered)")
	cmd.Flags().StringVar(&fleet, "fleet", "", "Filter to sandboxes of one named fleet")
	cmd.Flags().StringVar(&status, "status", "", "Filter by status (queued, starting, running, succeeded, failed, deleted, expired, error)")
	cmd.Flags().Bool("json", false, "Print JSON (the default when stdout is not a terminal)")
	return cmd
}

// ownerName is an owner ARN's last part: the IAM user or role name.
func ownerName(arn string) string {
	return arn[strings.LastIndex(arn, "/")+1:]
}

func age(t *time.Time) string {
	if t == nil || t.IsZero() {
		return ""
	}
	d := time.Since(*t)
	switch {
	case d < time.Minute:
		return d.Round(time.Second).String()
	case d < time.Hour:
		return strings.TrimSuffix(d.Round(time.Minute).String(), "0s")
	}
	return strings.TrimSuffix(d.Round(time.Hour).String(), "0m0s")
}

func clip(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

// bindingOf names what a sandbox works for: a GitHub job or an API request.
func bindingOf(sb sandboxView) string {
	var b struct {
		ExternalID string `json:"external_id"`
		Repo       string `json:"repo"`
		JobID      any    `json:"job_id"`
	}
	_ = json.Unmarshal(sb.Binding, &b)
	switch {
	case strings.HasPrefix(b.ExternalID, "api:"):
		return strings.TrimPrefix(b.ExternalID, "api:")
	case b.Repo != "" && b.JobID != nil:
		return fmt.Sprintf("%s job %v", b.Repo, b.JobID)
	}
	return b.ExternalID
}

func NewInfoCmd(stack *Stack) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "info JOB_URL|SESSION_URL|SANDBOX",
		Short: "Show a v4 sandbox, request, GitHub job or Claude Code session (its claude.ai/code URL): state, end reason, machine, instance, timings, and why a queued job still waits",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			t, ok, err := stack.v4TargetOf(cmd, args[0])
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("roc info reads v4 stacks: for a job of a v3 stack, use roc logs %s", args[0])
			}
			res, err := t.resolve(cmd.Context())
			if err != nil {
				return err
			}
			if _, session := claudeSession(args[0]); session && len(res.Sandboxes) == 0 {
				return fmt.Errorf("stack %q has no sandbox for this session: a session runs on the stack whose Claude Code environment it uses, once a sandbox takes it", t.v.Name)
			}
			if len(res.Job) == 0 && res.Request == nil && len(res.Sandboxes) == 0 {
				// A job is recorded when its webhook arrives with labels the
				// stack serves; a fleet's job (GitHub assigns it to the
				// fleet's scale set) only once a runner has taken it.
				return fmt.Errorf("stack %q has no record of this job: check that its runs-on labels (and env=) are this stack's, and the GitHub App's webhook deliveries; a job that waits for a fleet's runner (runs-on/fleet=...) is recorded once one takes it: roc stack fleets ls says whether its fleet listens and what its launches wait for", t.v.Name)
			}
			if wantJSON(cmd) {
				return printJSON(cmd.OutOrStdout(), res)
			}
			printInfo(cmd.OutOrStdout(), res)
			return nil
		},
	}
	cmd.Flags().Bool("json", false, "Print JSON (the default when stdout is not a terminal)")
	return cmd
}

// jobView is the resolver's view of a GitHub job, with why its launch
// waits when the controller holds it back.
type jobView struct {
	ID          int64        `json:"id"`
	Repo        string       `json:"repo"`
	Name        string       `json:"name"`
	URL         string       `json:"url"`
	Labels      []string     `json:"labels"`
	Status      string       `json:"status"`
	Conclusion  string       `json:"conclusion"`
	QueuedAt    *time.Time   `json:"queued_at"`
	LaunchError string       `json:"launch_error"`
	Waiting     *waitingView `json:"waiting"`
}

// waitingView is the controller's sandbox.Waiting.
type waitingView struct {
	Reason string     `json:"reason"`
	Held   int        `json:"held"`
	Detail string     `json:"detail"`
	Until  *time.Time `json:"until"`
	Since  *time.Time `json:"since"`
}

// why names what holds the launches back, for a person.
func (w waitingView) why() string {
	switch w.Reason {
	case "launch_backoff":
		if w.Detail != "" {
			return "launches are retried after EC2 refused them (" + w.Detail + ")"
		}
		return "launches are retried after EC2 refused them"
	case "boot_backoff":
		return "launches are paused after instances that did not boot"
	case "hosts_full":
		return "every enrolled BYOC host that fits is busy, or not on the stack's release yet (roc stack byoc ls)"
	case "group_max":
		return "its fleet or flex mode is at its max_concurrency"
	}
	return w.Reason
}

// String is why, with the next try, how many launches wait and since when.
func (w waitingView) String() string {
	s := w.why()
	if w.Until != nil && !w.Until.IsZero() {
		s += ", next try at " + w.Until.Local().Format(time.TimeOnly)
	}
	if w.Held > 1 {
		s += fmt.Sprintf("; %d launches held", w.Held)
	}
	if w.Since != nil && !w.Since.IsZero() {
		s += ", since " + w.Since.Local().Format(time.TimeOnly)
	}
	return s
}

func printInfo(w io.Writer, res *resolution) {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	row := func(k string, v any) {
		s := fmt.Sprint(v)
		if t, ok := v.(*time.Time); ok {
			if t == nil {
				return
			}
			s = t.Local().Format(time.RFC3339)
		}
		if s != "" && s != "<nil>" {
			fmt.Fprintf(tw, "%s\t%s\n", k, sandboxText(s))
		}
	}
	if r := res.Request; r != nil {
		row("Request", r.URI)
		row("Status", r.Status)
		row("Error", r.Error)
		if r.Exit != nil {
			row("Exit", *r.Exit)
		}
		row("Command", clip(r.Command, 120))
		if r.Fleet != "" {
			row("Fleet", r.Fleet)
		} else if flex := strings.TrimSpace(string(r.Flex)); flex != "" && flex != "null" {
			row("Flex", flex)
		}
		row("TTL", r.TTL)
		row("Expires", r.ExpiresAt)
		row("Env", strings.Join(r.Env, " "))
		row("Created", r.createdTime())
		row("Started", r.startedTime())
		row("Ended", r.endedTime())
		if r.Failures > 0 {
			row("Failed sandboxes", r.Failures)
		}
		if r.Waiting != nil {
			row("Waiting", r.Waiting)
		}
	}
	var job jobView
	if len(res.Job) > 0 && json.Unmarshal(res.Job, &job) == nil {
		row("Job", cmp.Or(job.URL, strconv.FormatInt(job.ID, 10)))
		row("Repository", job.Repo)
		row("Name", job.Name)
		row("Labels", strings.Join(job.Labels, ", "))
		row("Status", strings.TrimSpace(job.Status+" "+job.Conclusion))
		row("Queued", job.QueuedAt)
		row("Launch error", job.LaunchError)
		if job.Waiting != nil {
			row("Waiting", job.Waiting)
		}
	}
	for _, sb := range res.Sandboxes {
		fmt.Fprintln(tw, "\t")
		row("Sandbox", sb.URI)
		row("State", sb.State)
		row("Group", sb.Group)
		row("For", bindingOf(sb))
		if sb.Instance != nil {
			row("Instance", strings.Join(strings.Fields(sb.Instance.Backend+" "+sb.Instance.ID+" "+sb.Instance.Type+" "+sb.Instance.Size+" "+sb.Instance.Lifecycle+" "+sb.Instance.Zone), " "))
		}
		row("Created", sb.Created)
		row("Expires", sb.Expires)
		if e := sb.End; e != nil {
			end := e.Code
			if e.Detail != "" {
				end += ": " + e.Detail
			}
			row("End", end)
			row("Ended", e.At)
		}
	}
	_ = tw.Flush()
}

func NewRmCmd(stack *Stack) *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:     "rm TARGET",
		Aliases: []string{"delete"},
		Short:   "End a v4 sandbox started by roc sandbox run, roc sandbox new or the sandbox API",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			v, ref, err := stack.loadRef(cmd, args[0])
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			id, err := v.requestOf(ctx, ref)
			if err != nil {
				return err
			}
			if !yes {
				if !isTerminal(os.Stdin) {
					return usageError("pass --yes to delete without a terminal")
				}
				fmt.Fprintf(cmd.ErrOrStderr(), "Delete %s? [y/N] ", v.uri(id))
				line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
				if a := strings.ToLower(strings.TrimSpace(line)); a != "y" && a != "yes" {
					return errors.New("not deleted")
				}
			}
			var r apiRequest
			if err := v.call(ctx, "DELETE", "/v1/sandboxes/"+id, nil, &r); err != nil {
				return err
			}
			if wantJSON(cmd) {
				return printJSON(cmd.OutOrStdout(), r)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s   deleting\n", v.uri(id))
			return nil
		},
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "Do not ask for confirmation")
	cmd.Flags().Bool("json", false, "Print JSON (the default when stdout is not a terminal)")
	return cmd
}

// sortByTime orders events by time, keeping each source's order.
func sortByTime(events []v4Event) {
	sort.SliceStable(events, func(i, j int) bool { return events[i].at.Before(events[j].at) })
}
