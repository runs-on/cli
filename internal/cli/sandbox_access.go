package cli

// Reaching a v4 sandbox: Session Manager only (docs/v4/ARCHITECTURE.md,
// "roc"). ssh and forward open sessions through the aws CLI and its Session
// Manager plugin, as roc connect does; exec and cp use Run Command, which
// runs runs-on-sandboxd on the instance: it ships the output and the exit
// code to the instance's own log prefix, where roc reads them.

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/spf13/cobra"
)

const (
	sandboxdLinux   = "/usr/local/bin/runs-on-sandboxd"
	sandboxdWindows = `C:\runs-on\runs-on-sandboxd.exe`
)

// liveSandbox is a running sandbox's instance, as Session Manager sees it.
type liveSandbox struct {
	view     sandboxView
	instance string
	windows  bool
	logs     *logLocation
}

// reach finds the instance of a live sandbox, registered with Session
// Manager.
func (v *v4Stack) reach(ctx context.Context, ref sandboxRef) (*liveSandbox, error) {
	res, err := v.lookup(ctx, ref)
	if err != nil {
		return nil, err
	}
	return v.online(ctx, res, v.uri(ref.ID))
}

// running is the live sandbox of a resolution: a request's last try, a
// job's current sandbox, a session's newest (the resolver lists them
// newest last).
func running(res *resolution, label string) (*sandboxView, error) {
	var sb *sandboxView
	launching := false
	for i := range res.Sandboxes {
		switch s := res.Sandboxes[i]; {
		case s.State == "ended", s.State == "saving": // saving: the instance is gone, its sticky disk is saved
		case s.Instance != nil && s.Instance.ID != "":
			sb = &res.Sandboxes[i]
		default:
			launching = true
		}
	}
	if sb != nil {
		return sb, nil
	}
	if r := res.Request; r != nil && !r.done() {
		return nil, fmt.Errorf("%s is %s: no instance yet: %w", label, r.Status, errNoInstance)
	}
	if launching || res.Request == nil && len(res.Sandboxes) == 0 {
		return nil, fmt.Errorf("%s: no instance yet: %w", label, errNoInstance)
	}
	return nil, fmt.Errorf("%s has no running sandbox", label)
}

// errNoInstance is a sandbox still to come: --watch waits for it.
var errNoInstance = errors.New("waiting for an instance")

// online is the live sandbox of res, once Session Manager has it.
func (v *v4Stack) online(ctx context.Context, res *resolution, label string) (*liveSandbox, error) {
	sb, err := running(res, label)
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(sb.Instance.ID, "microvm-") {
		return nil, fmt.Errorf("%s (%s): Lambda MicroVMs do not support Session Manager (SSM)", sb.URI, sb.Instance.ID)
	}
	out, err := ssm.NewFromConfig(v.cfg).DescribeInstanceInformation(ctx, &ssm.DescribeInstanceInformationInput{
		Filters: []ssmtypes.InstanceInformationStringFilter{{Key: aws.String("InstanceIds"), Values: []string{sb.Instance.ID}}},
	})
	if err != nil {
		return nil, fmt.Errorf("session manager: %w", err)
	}
	if len(out.InstanceInformationList) == 0 || out.InstanceInformationList[0].PingStatus != ssmtypes.PingStatusOnline {
		return nil, fmt.Errorf("%s (%s) is not online in Session Manager yet: it registers a few seconds after boot; a private sandbox needs a route to the SSM endpoints: %w", sb.URI, sb.Instance.ID, errNoInstance)
	}
	return &liveSandbox{view: *sb, instance: sb.Instance.ID, windows: out.InstanceInformationList[0].PlatformType == ssmtypes.PlatformTypeWindows, logs: sb.Logs}, nil
}

func randomID() string {
	const alphabet = "0123456789abcdefghjkmnpqrstvwxyz"
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return string(b)
}

// sandboxdCommand is the Run Command line that runs runs-on-sandboxd with
// args, quoted for the instance's shell.
func sandboxdCommand(windows bool, args ...string) (doc, line string) {
	if windows {
		quoted := make([]string, len(args))
		for i, a := range args {
			quoted[i] = "'" + strings.ReplaceAll(a, "'", "''") + "'"
		}
		return "AWS-RunPowerShellScript", "& '" + sandboxdWindows + "' " + strings.Join(quoted, " ") + "; exit $LASTEXITCODE"
	}
	return "AWS-RunShellScript", shellCommand(append([]string{sandboxdLinux}, args...))
}

// execResult is how a remote command ended.
type execResult struct {
	code int
	err  error // it did not run, or its end is unknown
}

// remoteExec runs script on the sandbox through runs-on-sandboxd, writing
// its output to out as it arrives, until it exits, the timeout passes or
// ctx ends.
func (v *v4Stack) remoteExec(ctx context.Context, sb *liveSandbox, script string, timeout time.Duration, out io.Writer) execResult {
	if sb.logs == nil || sb.logs.Prefix == "" {
		return execResult{err: errors.New("the sandbox's log prefix is unknown")}
	}
	id := randomID()
	doc, line := sandboxdCommand(sb.windows, "exec", id, base64.StdEncoding.EncodeToString([]byte(script)))
	const maxExecution = 48 * time.Hour // Run Command's longest
	limit := maxExecution
	if timeout > 0 && timeout < maxExecution {
		limit = min(timeout+time.Minute, maxExecution)
	}
	api := ssm.NewFromConfig(v.cfg)
	sent, err := api.SendCommand(ctx, &ssm.SendCommandInput{
		DocumentName: aws.String(doc),
		InstanceIds:  []string{sb.instance},
		Comment:      aws.String("roc " + id),
		Parameters: map[string][]string{
			"commands":         {line},
			"executionTimeout": {strconv.Itoa(int(limit.Seconds()))},
		},
		TimeoutSeconds: aws.Int32(60), // delivery
	})
	if err != nil {
		return execResult{err: fmt.Errorf("run command: %w", err)}
	}
	commandID := aws.ToString(sent.Command.CommandId)

	s3api := s3.NewFromConfig(v.cfg)
	follower := newFollower(v, s3api, sb.logs, "exec/"+id)
	out = sandboxOutput(out)
	wait := maxExecution + 2*time.Minute // delivery and final upload
	if timeout > 0 && timeout < wait {
		wait = timeout
	}
	pollCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	ended := ""
	for n := 0; ; n++ {
		select {
		case <-pollCtx.Done():
			if ctx.Err() != nil {
				return execResult{code: exitSignal, err: errors.New("interrupted: the command may still run on the sandbox")}
			}
			if wait != timeout {
				return execResult{code: exitTimeout, err: errors.New("Run Command deadline passed without an exit code")}
			}
			return execResult{code: exitTimeout, err: fmt.Errorf("--timeout %s passed: the command may still run on the sandbox", timeout)}
		case <-tick.C:
		}
		chunks, err := follower.next(pollCtx)
		for _, c := range chunks {
			if _, werr := out.Write(c.data); werr != nil {
				return execResult{err: werr}
			}
		}
		if denied(err) {
			return execResult{err: fmt.Errorf("read command output: %w", err)}
		}
		if err != nil && pollCtx.Err() == nil {
			fmt.Fprintf(os.Stderr, "roc: output: %s\n", sandboxText(err.Error()))
		}
		// A prefix-scoped ListBucket grant can make a missing key look
		// denied. Only read the exit object once it appears in the listing.
		if follower.exitKey != "" {
			obj, err := s3api.GetObject(pollCtx, &s3.GetObjectInput{Bucket: aws.String(follower.bucket), Key: aws.String(follower.exitKey)})
			if denied(err) {
				return execResult{err: fmt.Errorf("read command exit code: %w", err)}
			}
			if err == nil {
				b, readErr := io.ReadAll(obj.Body)
				_ = obj.Body.Close()
				if readErr != nil {
					return execResult{err: fmt.Errorf("read command exit code: %w", readErr)}
				}
				code, perr := strconv.Atoi(strings.TrimSpace(string(b)))
				if perr != nil {
					return execResult{err: fmt.Errorf("exit code %q", b)}
				}
				return execResult{code: code}
			}
		}
		if ended != "" { // one last poll after the command or sandbox ended
			return execResult{err: errors.New(ended)}
		}
		if n%5 != 4 {
			continue
		}
		// API-only callers cannot read account-wide Run Command results.
		// Check whether the request still runs on this instance instead.
		if request := sb.view.apiRequestID; request != "" {
			var r apiRequest
			err := v.call(pollCtx, "GET", "/v1/sandboxes/"+request, nil, &r)
			if denied(err) || isNotFound(err) {
				return execResult{err: fmt.Errorf("check sandbox status: %w", err)}
			}
			if err == nil && (r.done() || r.Instance == nil || r.Instance.ID != sb.instance) {
				ended = "sandbox ended without an exit code"
			}
			continue
		}
		inv, err := api.GetCommandInvocation(pollCtx, &ssm.GetCommandInvocationInput{CommandId: aws.String(commandID), InstanceId: aws.String(sb.instance)})
		if denied(err) {
			return execResult{err: fmt.Errorf("check command status (GetCommandInvocation): %w", err)}
		}
		if err != nil {
			continue
		}
		switch inv.Status {
		case ssmtypes.CommandInvocationStatusSuccess, ssmtypes.CommandInvocationStatusFailed,
			ssmtypes.CommandInvocationStatusTimedOut, ssmtypes.CommandInvocationStatusCancelled:
			why := strings.TrimSpace(aws.ToString(inv.StandardErrorContent))
			if why == "" {
				why = aws.ToString(inv.StatusDetails)
			}
			ended = fmt.Sprintf("run command %s (code %d) without runs-on-sandboxd's exit code: %s", inv.Status, inv.ResponseCode, clip(sandboxText(why), 300))
		}
	}
}

// exitOf turns an exec result into roc's exit.
func exitOf(r execResult) error {
	switch {
	case r.err != nil && r.code == 0:
		return &ExitError{Code: exitNoRun, Err: r.err}
	case r.err != nil:
		return &ExitError{Code: r.code, Err: r.err}
	case r.code != 0:
		return &ExitError{Code: r.code}
	}
	return nil
}

func NewExecCmd(stack *Stack) *cobra.Command {
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:   "exec TARGET [--timeout D] -- COMMAND [ARG...]",
		Short: "Run a command in a running v4 sandbox, stream its output and exit with its code",
		Long: `Run a command in a running sandbox through Run Command (nothing to install).

The output streams to stdout and roc exits with the command's code: 124 when
--timeout passes, 125 when the command could not run, 130 on Ctrl-C (the
command may keep running).`,
		Args: cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.ArgsLenAtDash() != 1 {
				return usageError("roc sandbox exec TARGET -- COMMAND")
			}
			v, ref, err := stack.loadRef(cmd, args[0])
			if err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			sb, err := v.reach(ctx, ref)
			if err != nil {
				return err
			}
			return exitOf(v.remoteExec(ctx, sb, shellCommand(args[1:]), timeout, cmd.OutOrStdout()))
		},
	}
	cmd.Flags().DurationVar(&timeout, "timeout", 0, "Stop waiting after this long (exit 124)")
	return cmd
}

func NewSSHCmd(stack *Stack) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "ssh TARGET [COMMAND...]",
		Short: "Open a shell in a v4 sandbox over Session Manager, or run one command with a terminal",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			plugin, err := sessionPlugin(ctx, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			v, ref, err := stack.loadRef(cmd, args[0])
			if err != nil {
				return err
			}
			sb, err := v.reach(ctx, ref)
			if err != nil {
				return err
			}
			shell := "sudo -i"
			if sb.windows {
				shell = "powershell"
			}
			if len(args) > 1 {
				shell = shellCommand(args[1:])
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "Connecting to %s (%s)...\n", sb.view.URI, sb.instance)
			return startSSMSession(ctx, v.cfg, plugin, ssmSession{
				Target: sb.instance, DocumentName: "AWS-StartInteractiveCommand",
				Parameters: map[string][]string{"command": {shell}},
			})
		},
	}
	return cmd
}

func NewForwardCmd(stack *Stack) *cobra.Command {
	var remote, local int
	cmd := &cobra.Command{
		Use:   "forward TARGET --remote PORT [--local PORT]",
		Short: "Forward a local port to a port of a v4 sandbox over Session Manager",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if remote <= 0 || remote > 65535 || local < 0 || local > 65535 {
				return usageError("--remote (and --local) take a port number")
			}
			if local == 0 {
				local = remote
			}
			ctx := cmd.Context()
			plugin, err := sessionPlugin(ctx, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			v, ref, err := stack.loadRef(cmd, args[0])
			if err != nil {
				return err
			}
			sb, err := v.reach(ctx, ref)
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "Forwarding localhost:%d to %s port %d (Ctrl-C to stop)\n", local, sb.view.URI, remote)
			return startSSMSession(ctx, v.cfg, plugin, ssmSession{
				Target: sb.instance, DocumentName: "AWS-StartPortForwardingSession",
				Parameters: map[string][]string{"portNumber": {strconv.Itoa(remote)}, "localPortNumber": {strconv.Itoa(local)}},
			})
		},
	}
	cmd.Flags().IntVar(&remote, "remote", 0, "The sandbox's port")
	cmd.Flags().IntVar(&local, "local", 0, "The local port (default: the same)")
	return cmd
}

// remotePath reads TARGET:/path, where TARGET is a sandbox URI or id.
func remotePath(arg string) (sandboxRef, string, bool) {
	i := strings.Index(arg, ":")
	if strings.HasPrefix(arg, "runs-on://") {
		rest := arg[len("runs-on://"):]
		j := strings.Index(rest, ":")
		if j < 0 {
			return sandboxRef{}, "", false
		}
		i = len("runs-on://") + j
	}
	if i <= 0 || !isSandboxRef(arg[:i]) {
		return sandboxRef{}, "", false
	}
	ref, err := parseSandboxRef(arg[:i])
	return ref, arg[i+1:], err == nil && arg[i+1:] != ""
}

func NewCpCmd(stack *Stack) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "cp SRC DST",
		Short: "Copy a file to or from a v4 sandbox (TARGET:/path), through S3",
		Long: `Copy one file to or from a running sandbox. The sandbox's side is written
TARGET:/path, TARGET a sandbox URI or id. The file goes through the stack's
bucket (transfer/, deleted after a day) and a presigned URL the sandbox
uses: nothing to install. At most 5 GB.`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			srcRef, srcPath, fromSandbox := remotePath(args[0])
			dstRef, dstPath, toSandbox := remotePath(args[1])
			if fromSandbox == toSandbox {
				return usageError("one side of roc sandbox cp is TARGET:/path, the other a local path")
			}
			ref := dstRef
			if fromSandbox {
				ref = srcRef
			}
			v, err := stack.v4(cmd, ref)
			if err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			sb, err := v.reach(ctx, ref)
			if err != nil {
				return err
			}
			s3api := s3.NewFromConfig(v.cfg)
			presign := s3.NewPresignClient(s3api)
			name := filepath.Base(args[0])
			if fromSandbox {
				name = path.Base(strings.ReplaceAll(srcPath, `\`, "/"))
			}
			key := "transfer/" + randomID() + "/" + name
			var discard strings.Builder
			if toSandbox {
				f, err := os.Open(args[0])
				if err != nil {
					return err
				}
				defer func() { _ = f.Close() }()
				if _, err := s3api.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(v.Bucket), Key: aws.String(key), Body: f}); err != nil {
					return fmt.Errorf("upload: %w", err)
				}
				get, err := presign.PresignGetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(v.Bucket), Key: aws.String(key)}, s3.WithPresignExpires(15*time.Minute))
				if err != nil {
					return err
				}
				_, line := sandboxdCommand(sb.windows, "get", get.URL, dstPath)
				if err := exitOf(v.remoteExec(ctx, sb, line, 15*time.Minute, &discard)); err != nil {
					return cpFailed(dstPath, err, discard.String())
				}
				fmt.Fprintf(cmd.ErrOrStderr(), "%s -> %s:%s\n", args[0], sb.view.URI, dstPath)
				return nil
			}
			put, err := presign.PresignPutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(v.Bucket), Key: aws.String(key)}, s3.WithPresignExpires(15*time.Minute))
			if err != nil {
				return err
			}
			_, line := sandboxdCommand(sb.windows, "put", srcPath, put.URL)
			if err := exitOf(v.remoteExec(ctx, sb, line, 15*time.Minute, &discard)); err != nil {
				return cpFailed(srcPath, err, discard.String())
			}
			obj, err := s3api.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(v.Bucket), Key: aws.String(key)})
			if err != nil {
				return fmt.Errorf("download: %w", err)
			}
			defer func() { _ = obj.Body.Close() }()
			dst := args[1]
			if info, err := os.Stat(dst); err == nil && info.IsDir() {
				dst = filepath.Join(dst, name)
			}
			f, err := os.Create(dst)
			if err != nil {
				return err
			}
			if _, err := io.Copy(f, obj.Body); err != nil {
				_ = f.Close()
				return err
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "%s:%s -> %s\n", sb.view.URI, srcPath, dst)
			return f.Close()
		},
	}
	return cmd
}

// cpFailed reports the sandbox side of a failed copy: runs-on-sandboxd's
// own words when it said any.
func cpFailed(path string, err error, said string) error {
	if said = strings.TrimSpace(said); said == "" {
		said = err.Error()
	}
	if said == "" {
		said = "failed"
	}
	return fmt.Errorf("%s on the sandbox: %s", path, sandboxText(said))
}

func NewExtendCmd(stack *Stack) *cobra.Command {
	var ttl time.Duration
	cmd := &cobra.Command{
		Use:   "extend TARGET --ttl D",
		Short: "Set the time a v4 sandbox has left, from now (up to the stack's max TTL)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if ttl < time.Minute {
				return usageError("--ttl takes a duration of at least 1m, such as 2h")
			}
			v, ref, err := stack.loadRef(cmd, args[0])
			if err != nil {
				return err
			}
			id, err := v.requestOf(cmd.Context(), ref)
			if err != nil {
				return err
			}
			if err := v.call(cmd.Context(), "PATCH", "/v1/sandboxes/"+id, map[string]string{"ttl": ttl.String()}, nil); err != nil {
				return err
			}
			// The controller caps it at the fleet's maximum lifetime.
			fmt.Fprintf(cmd.OutOrStdout(), "%s   %s left requested (roc info shows the expiry)\n", v.uri(id), ttl)
			return nil
		},
	}
	cmd.Flags().DurationVar(&ttl, "ttl", 0, "The time left, from now, such as 2h")
	return cmd
}

// requestOf is the API request behind a sandbox or request id.
func (v *v4Stack) requestOf(ctx context.Context, ref sandboxRef) (string, error) {
	if ref.request() {
		return ref.ID, nil
	}
	res, err := v.lookup(ctx, ref)
	if err != nil {
		return "", err
	}
	return requestOfResolution(ref.ID, res)
}

func requestOfResolution(id string, res *resolution) (string, error) {
	if res == nil || len(res.Sandboxes) == 0 {
		return "", fmt.Errorf("%s: no sandbox record returned", id)
	}
	sb := res.Sandboxes[0]
	b := bindingOf(sb)
	if strings.HasPrefix(b, "rq-") {
		return b, nil
	}
	if strings.Contains(b, " job ") {
		return "", fmt.Errorf("%s runs a GitHub job (%s), not a sandbox API request (cancel the job instead)", id, b)
	}
	if b != "" {
		return "", fmt.Errorf("%s is bound to %s, not a sandbox API request", id, b)
	}
	if sb.Group != "" || sb.State != "" {
		return "", fmt.Errorf("%s is not bound to a sandbox API request (group %s, state %s)", id, sb.Group, sb.State)
	}
	return "", fmt.Errorf("%s is not bound to a sandbox API request", id)
}
