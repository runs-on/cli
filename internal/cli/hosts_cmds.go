package cli

// roc stack byoc: the machines a v4 stack's BYOC runners run on (Mac minis, bare
// metal servers), each running runs-on-hostd. roc talks to the stack's
// bucket only: an invitation and its token (as `runs-on-hostd invite`),
// the operator's orders (hosts/<id>/control.json, which the controller
// carries out and deletes) and the status the controller publishes
// (hosts/status.json). The layout and the token are the server's:
// pkg/sandbox/hosts (enroll.go, control.go) and docs/v4/BYOC.md in the
// monorepo; this module cannot import them.

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/spf13/cobra"
)

// hostTokenLife bounds an invitation (hosts.TokenLife).
const hostTokenLife = time.Hour

// hostID is a host id (hosts.ValidHostID): 16 lowercase hex characters.
var hostID = regexp.MustCompile(`^[0-9a-f]{16}$`)

func hostKey(id, file string) string { return "hosts/" + id + "/" + file }

const hostStatusKey = "hosts/status.json"

// hostToken is hosts.Token.
type hostToken struct {
	V      int    `json:"v"`
	Stack  string `json:"stack"`
	Region string `json:"region"`
	Host   string `json:"host"`
	PutCSR string `json:"csr"`
	GetCfg string `json:"cfg"`
}

func (t hostToken) encode() string {
	b, _ := json.Marshal(t)
	return "roh1." + base64.RawURLEncoding.EncodeToString(b)
}

// hostView is one host of status.json (hosts.HostStats).
type hostView struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Labels    []string  `json:"labels,omitempty"`
	State     string    `json:"state"`
	Seen      time.Time `json:"seen,omitzero"`
	Draining  bool      `json:"draining,omitempty"` // the operator's order, whatever the state
	EndedAt   time.Time `json:"ended_at,omitzero"`
	Version   string    `json:"version,omitempty"`
	Driver    string    `json:"driver,omitempty"`
	Platforms []string  `json:"platforms,omitempty"`
	Slots     int       `json:"slots"`
	UsedSlots int       `json:"used_slots"`
	CPUs      int       `json:"cpus"`
	UsedCPUs  int       `json:"used_cpus"`
	MiB       int       `json:"mib"`
	UsedMiB   int       `json:"used_mib"`
	NotAfter  time.Time `json:"not_after"`
}

// hostStates says what each state (hosts.State) means for the operator,
// under roc stack byoc ls for the hosts that need a look.
var hostStates = map[string]string{
	"enrolled": "has not reported yet: on the host, runs-on-hostd install",
	"outdated": "the sandboxd it gives its jobs is not the stack's release (another protocol), so it gets no new job. It upgrades itself within a couple of minutes of a stack upgrade. One that stays outdated runs with -upgrade=false or a runs-on-hostd too old to upgrade itself (its log says): on the host, download the stack's runs-on-hostd (bin/hostd-<os>-<arch> in the stack's bucket) and run its install again with the same flags",
	"silent":   "not heard from for 90 seconds (or since the controller started): it gets no new job, and its running jobs go on",
	"lost":     "not heard from for 15 minutes: its jobs were ended. It takes jobs again once it reports",
	"expired":  "its certificate ran out while it was off, so it must enroll again: roc stack byoc add, then runs-on-hostd enroll on it. roc stack byoc rm takes it off this list",
}

type hostStatus struct {
	At    time.Time  `json:"at"`
	Hosts []hostView `json:"hosts"`
	Error string     `json:"error,omitempty"`
}

type hostsS3 interface {
	GetObject(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error)
	PutObject(context.Context, *s3.PutObjectInput, ...func(*s3.Options)) (*s3.PutObjectOutput, error)
}

func NewBYOCCmd(stack *Stack) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "byoc",
		Aliases: []string{"hosts"},
		Short:   "Enroll and manage BYOC machines (Mac minis, bare metal servers) running runs-on-hostd",
		Long: `Enroll and manage the machines you own (BYOC) that serve fleets with
backend: byoc/<group> (Mac minis, bare metal servers). Each runs
runs-on-hostd, which reaches the stack over HTTPS only. The stack needs
BYOC=true. roc assumes the stack's operator role unless --role says
otherwise.`,
	}
	cmd.AddCommand(newHostsAddCmd(stack), newHostsLsCmd(stack),
		newHostsOrderCmd(stack, "drain", "Stop starting guests on a BYOC host: running jobs finish (maintenance)", "drain"),
		newHostsOrderCmd(stack, "resume", "Start guests on a drained BYOC host again", "resume"),
		newHostsRmCmd(stack))
	return cmd
}

func newHostsAddCmd(stack *Stack) *cobra.Command {
	var group string
	cmd := &cobra.Command{
		Use:   "add NAME --group GROUP",
		Short: "Invite a BYOC host into a group: prints the one-time token it enrolls with, valid for an hour",
		Long: `Invite a BYOC host into a named group and print its one-time enrollment
token, valid for an hour (or until your AWS session ends, if sooner).
Runners target the group with backend: byoc/<group> in config/stack.yml.

On the host, as root:

  runs-on-hostd enroll <token>
  runs-on-hostd install [-driver docker|firecracker|vz] [-slots N] [-cpus N] [-mib N]

Anyone holding the token can enroll in the host's place until it is used:
hand it over as you would a password.`,
		Example: `  roc stack byoc add mini-1 --group m4-studio
  roc stack byoc add rack-3 --group gpu-rack`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := strings.TrimSpace(args[0])
			if name == "" || len(name) > 64 {
				return usageError("NAME: 1 to 64 characters")
			}
			group = strings.TrimSpace(group)
			if !byocGroupPattern.MatchString(group) {
				return usageError("--group is required: lowercase letters, digits and dashes, 1 to 63 characters (e.g. m4-studio)")
			}
			v, err := operatorStack(stack, cmd)
			if err != nil {
				return err
			}
			api := s3.NewFromConfig(v.cfg)
			t, expires, err := inviteHost(cmd.Context(), api, s3.NewPresignClient(api), v, name, []string{group}, time.Now())
			if err != nil {
				return err
			}
			if wantJSON(cmd) {
				return printJSON(cmd.OutOrStdout(), map[string]any{"host": t.Host, "name": name, "group": group, "expires": expires, "token": t.encode()})
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "BYOC host %s (%s, group %s) invited until %s. On the host, as root:\n\n  runs-on-hostd enroll <the token below>\n  runs-on-hostd install\n\n",
				t.Host, name, group, expires.Local().Format(time.Kitchen))
			fmt.Fprintln(cmd.OutOrStdout(), t.encode())
			return nil
		},
	}
	cmd.Flags().StringVar(&group, "group", "", "BYOC group name referenced by runners via backend: byoc/<group> (required)")
	cmd.Flags().Bool("json", false, "Print JSON (the default when stdout is not a terminal)")
	return cmd
}

// inviteHost is hosts.Invite: the invitation, then the token's two URLs,
// signed with the caller's credentials.
func inviteHost(ctx context.Context, api hostsS3, ps *s3.PresignClient, v *v4Stack, name string, labels []string, now time.Time) (hostToken, time.Time, error) {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	id := hex.EncodeToString(b)
	expires := now.Add(hostTokenLife)
	inv, _ := json.Marshal(map[string]any{"name": name, "labels": labels, "expires": expires})
	if err := putHostObject(ctx, api, v.Bucket, hostKey(id, "enrollment.json"), inv); err != nil {
		return hostToken{}, expires, fmt.Errorf("write the invitation: %w%s", err, hostsHint(err))
	}
	life := func(o *s3.PresignOptions) { o.Expires = hostTokenLife }
	put, err := ps.PresignPutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(v.Bucket), Key: aws.String(hostKey(id, "csr.pem"))}, life)
	if err != nil {
		return hostToken{}, expires, err
	}
	get, err := ps.PresignGetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(v.Bucket), Key: aws.String(hostKey(id, "host.json"))}, life)
	if err != nil {
		return hostToken{}, expires, err
	}
	return hostToken{V: 1, Stack: v.Name, Region: v.Region, Host: id, PutCSR: put.URL, GetCfg: get.URL}, expires, nil
}

func putHostObject(ctx context.Context, api hostsS3, bucket, key string, body []byte) error {
	_, err := api.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(bucket), Key: aws.String(key), Body: bytes.NewReader(body),
		ContentType: aws.String("application/json"), ServerSideEncryption: s3types.ServerSideEncryptionAes256,
	})
	return err
}

// hostsHint explains an access denial: a stack without BYOC, or one older
// than roc stack byoc.
func hostsHint(err error) string {
	var ae interface{ ErrorCode() string }
	if errors.As(err, &ae) && ae.ErrorCode() == "AccessDenied" {
		return " (does the stack have BYOC=true, and a template with BYOC support?)"
	}
	return ""
}

func readHostStatus(ctx context.Context, api hostsS3, bucket string) (hostStatus, error) {
	var st hostStatus
	out, err := api.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(hostStatusKey)})
	if err != nil {
		var ae interface{ ErrorCode() string }
		if errors.As(err, &ae) && ae.ErrorCode() == "NoSuchKey" {
			return st, errors.New("no BYOC hosts status yet: the stack has no enrolled host, or its controller has not started with BYOC=true")
		}
		return st, fmt.Errorf("read the BYOC hosts status: %w%s", err, hostsHint(err))
	}
	defer func() { _ = out.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(out.Body, 16<<20))
	if err == nil {
		err = json.Unmarshal(b, &st)
	}
	slices.SortFunc(st.Hosts, func(a, b hostView) int { return strings.Compare(a.Name+a.ID, b.Name+b.ID) })
	return st, err
}

func newHostsLsCmd(stack *Stack) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "ls",
		Aliases: []string{"list"},
		Short:   "List the stack's enrolled BYOC hosts: state, slots, vCPUs and memory in use, platforms, group",
		Long: `List the stack's enrolled BYOC hosts: state, slots, vCPUs and memory in use,
platforms, group and runs-on-hostd's version. A host is in one state:

  enrolled   holds a certificate, has not reported yet (runs-on-hostd install)
  ready      reports, takes jobs
  draining   reports, takes no new job (roc stack byoc drain); running ones finish
  outdated   reports, takes no new job: its sandboxd is not the stack's
             release (after a stack upgrade); upgrade the host
  silent     not heard from for 90 seconds, or since the controller started:
             no new job; its running jobs go on
  lost       not heard from for 15 minutes: its jobs were ended; it takes
             jobs again once it reports
  expired    its certificate ran out while it was off (7 days, renewed at
             half): it must enroll again (roc stack byoc add); listed for 14 days,
             or until roc stack byoc rm`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			v, err := operatorStack(stack, cmd)
			if err != nil {
				return err
			}
			st, err := readHostStatus(cmd.Context(), s3.NewFromConfig(v.cfg), v.Bucket)
			if err != nil {
				return err
			}
			if wantJSON(cmd) {
				return printJSON(cmd.OutOrStdout(), st)
			}
			if st.Error != "" {
				fmt.Fprintf(cmd.ErrOrStderr(), "BYOC hosts degraded: %s\n", st.Error)
			}
			if time.Since(st.At) > 6*time.Minute {
				fmt.Fprintf(cmd.ErrOrStderr(), "As of %s ago: the controller has not published since (is it running?)\n", age(&st.At))
			}
			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 3, ' ', 0)
			fmt.Fprintln(tw, "HOST\tNAME\tSTATE\tSLOTS\tVCPUS\tMEMORY (GiB)\tPLATFORMS\tGROUP\tVERSION")
			var seen []string
			for _, h := range st.Hosts {
				fmt.Fprintf(tw, "%s\t%s\t%s\t%d/%d\t%d/%d\t%.0f/%.0f\t%s\t%s\t%s\n", h.ID, h.Name, h.State,
					h.UsedSlots, h.Slots, h.UsedCPUs, h.CPUs, float64(h.UsedMiB)/1024, float64(h.MiB)/1024,
					strings.Join(h.Platforms, ","), strings.Join(h.Labels, ","), h.Version)
				if hostStates[h.State] != "" && !slices.Contains(seen, h.State) {
					seen = append(seen, h.State)
				}
			}
			if err := tw.Flush(); err != nil {
				return err
			}
			for _, s := range seen {
				fmt.Fprintf(cmd.ErrOrStderr(), "%s: %s\n", s, hostStates[s])
			}
			return nil
		},
	}
	cmd.Flags().Bool("json", false, "Print JSON (the default when stdout is not a terminal)")
	return cmd
}

// resolveHost finds a host by id or name in the status; an id it does not
// list (an invitation not used yet) is taken as it is.
func resolveHost(st hostStatus, arg string) (string, string, error) {
	var ids []string
	for _, h := range st.Hosts {
		if h.ID == arg {
			return h.ID, h.Name, nil
		}
		if h.Name == arg {
			ids = append(ids, h.ID)
		}
	}
	switch {
	case len(ids) == 1:
		return ids[0], arg, nil
	case len(ids) > 1:
		return "", "", usageError("%d hosts are named %s: give the id (%s)", len(ids), arg, strings.Join(ids, ", "))
	case hostID.MatchString(arg):
		return arg, "", nil
	}
	return "", "", fmt.Errorf("no host %q (roc stack byoc ls)", arg)
}

// order writes a host's control.json and waits until the status shows it
// carried out.
func order(cmd *cobra.Command, stack *Stack, arg, op string, done func(st hostStatus, id string) bool) error {
	v, err := operatorStack(stack, cmd)
	if err != nil {
		return err
	}
	return sendHostOrder(cmd.Context(), s3.NewFromConfig(v.cfg), v.Bucket, v.Name, arg, op, done, func(prompt string) error {
		return consent(cmd, prompt)
	}, 5*time.Second, 2*time.Minute, cmd.OutOrStdout())
}

func sendHostOrder(ctx context.Context, api hostsS3, bucket, stackName, arg, op string, done func(st hostStatus, id string) bool, confirm func(string) error, poll, timeout time.Duration, out io.Writer) error {
	st, err := readHostStatus(ctx, api, bucket)
	if err != nil && (!hostID.MatchString(arg) || op != "revoke") {
		return err
	}
	// A degraded controller lists no host, so its status tells nothing about
	// one: only a removal is sent, and it is confirmed once it recovered.
	if st.Error != "" && op != "revoke" {
		return fmt.Errorf("the controller's hosts are degraded (%s): try again once roc stack byoc ls lists them", st.Error)
	}
	id, name, err := resolveHost(st, arg)
	if err != nil {
		return err
	}
	h, listed := hostIn(st, id)
	if !listed && op != "revoke" {
		return fmt.Errorf("host %s is not enrolled (roc stack byoc ls)", id)
	}
	if listed {
		if h.State == "expired" && op != "revoke" {
			return fmt.Errorf("host %s %s expired: %s", id, name, hostStates["expired"])
		}
		if op == "resume" && h.State == "draining" && !h.Draining {
			return fmt.Errorf("host %s %s is draining because it is leaving (e.g. ASG scale-in or shutdown), not from roc stack byoc drain, and cannot be resumed", id, name)
		}
		if op == "drain" && h.Draining {
			fmt.Fprintf(out, "%s   draining\n", id)
			return nil
		}
		if op == "resume" && !h.Draining {
			fmt.Fprintf(out, "%s   %s\n", id, h.State)
			return nil
		}
	}
	if op == "revoke" {
		if err := confirm(fmt.Sprintf("Remove host %s %s from stack %s for good (its jobs end; it must enroll again)? [y/N] ", id, name, stackName)); err != nil {
			return fmt.Errorf("not removed: %w", err)
		}
	}
	sentAt := time.Now()
	if err := putHostObject(ctx, api, bucket, hostKey(id, "control.json"), []byte(`{"op":"`+op+`"}`)); err != nil {
		return fmt.Errorf("send the order: %w%s", err, hostsHint(err))
	}
	// An unclaimed invitation is not in status.json and withdrawing it does not
	// rewrite status.json; the order has been sent to the controller.
	if op == "revoke" && !listed && st.Error == "" {
		fmt.Fprintf(out, "%s   removed (invitation withdrawal sent)\n", id)
		return nil
	}
	deadline := sentAt.Add(timeout)
	for time.Now().Before(deadline) {
		if st, err := readHostStatus(ctx, api, bucket); err == nil && st.Error == "" && st.At.After(sentAt.Add(-time.Minute)) && done(st, id) {
			label := map[string]string{"drain": "draining", "resume": "ready", "revoke": "removed"}[op]
			if op == "resume" {
				if cur, ok := hostIn(st, id); ok && cur.State != "" {
					label = cur.State
				}
			}
			fmt.Fprintf(out, "%s   %s\n", id, label)
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(poll):
		}
	}
	return fmt.Errorf("%s: order sent, not carried out within %s: see the controller's log (roc stack logs)", id, timeout)
}

// consent asks on the terminal, unless -y answers for it: nil is a yes.
func consent(cmd *cobra.Command, prompt string) error {
	if yes, _ := cmd.Flags().GetBool("yes"); yes {
		return nil
	}
	if !isTerminal(os.Stdin) {
		return errors.New("there is no terminal to confirm on: pass -y")
	}
	fmt.Fprint(cmd.ErrOrStderr(), prompt)
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	if a := strings.ToLower(strings.TrimSpace(line)); a != "y" && a != "yes" {
		return errors.New("not confirmed")
	}
	return nil
}

func hostIn(st hostStatus, id string) (hostView, bool) {
	i := slices.IndexFunc(st.Hosts, func(h hostView) bool { return h.ID == id })
	if i < 0 {
		return hostView{}, false
	}
	return st.Hosts[i], true
}

func newHostsOrderCmd(stack *Stack, use, short, op string) *cobra.Command {
	return &cobra.Command{
		Use:   use + " HOST",
		Short: short,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return order(cmd, stack, args[0], op, func(st hostStatus, id string) bool {
				h, ok := hostIn(st, id)
				return ok && h.Draining == (op == "drain")
			})
		},
	}
}

func newHostsRmCmd(stack *Stack) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "rm HOST",
		Aliases: []string{"remove"},
		Short:   "Remove a host for good, or withdraw an invitation: its certificates are revoked and its jobs end",
		Long: `Remove a host for good (by id or name), or withdraw an invitation not used
yet (by id). The controller refuses the host at once, deletes its command
queue, puts its certificates on the stack's revocation list (IAM Roles
Anywhere) and ends its guests' jobs. To use the machine again, enroll it anew
(roc stack byoc add).`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return order(cmd, stack, args[0], "revoke", func(st hostStatus, id string) bool {
				_, ok := hostIn(st, id)
				return !ok
			})
		},
	}
	cmd.Flags().BoolP("yes", "y", false, "Do not ask for confirmation")
	return cmd
}
