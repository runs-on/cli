package cli

// roc logs on a v4 sandbox, request or job: the controller's lines about
// it (CloudWatch, operators), the agent's log and the command output
// (S3 chunks under the instance's prefix), and optionally the EC2
// console, on one timeline.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs"
	cwltypes "github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs/types"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/spf13/cobra"
)

type v4Event struct {
	at     time.Time
	source string // lifecycle, controller, agent, output, console, host
	line   string
}

// Only controller JSON can override the stream timestamp.
func newV4Event(at time.Time, source, line string) v4Event {
	if source == "controller" && strings.HasPrefix(line, "{") {
		var f struct {
			Time string `json:"time"`
		}
		if json.Unmarshal([]byte(line), &f) == nil {
			if t, err := time.Parse(time.RFC3339Nano, f.Time); err == nil {
				at = t
			}
		}
	}
	return v4Event{at: at, source: source, line: line}
}

// v4LogTarget is what roc logs follows: a sandbox, a request (its
// sandboxes, one per try), a GitHub job or a Claude Code session (its
// sandboxes).
type v4LogTarget struct {
	id      string // sb-, rq-, a job id or a session id
	label   string
	session bool
}

type v4LogSession struct {
	v       *v4Stack
	target  v4LogTarget
	opts    *LogOptions
	console bool
	out     io.Writer
	errOut  io.Writer

	s3          s3LogAPI
	cwl         cloudWatchLogsAPI
	ec2         ec2ConsoleAPI
	followers   map[string]*lineFollower // by prefix+stream
	seen        map[string]bool          // CloudWatch event ids
	agents      map[string][]string      // CloudWatch fallback streams (<instance>/agent), by group
	agentPrefix map[string]string        // group+"\x00"+stream -> S3 agent/ prefix
	guests      map[hostStream][]string  // host guests' ids, by their host's stream (--full)
	hostLines   bool                     // roc logs --full: the hosts' lines too
	ids         []string                 // sandbox ids, for the controller filter
	since       time.Time
	warned      map[string]bool
}

// lineFollower turns a stream's chunks into lines; a line split across
// chunks is held until its end arrives.
type lineFollower struct {
	*chunkFollower
	source  string
	partial []byte
	at      time.Time
}

func (f *lineFollower) lines(ctx context.Context, final bool) ([]v4Event, error) {
	chunks, err := f.next(ctx)
	var out []v4Event
	for _, c := range chunks {
		if len(f.partial) == 0 {
			f.at = c.at
		}
		f.partial = append(f.partial, c.data...)
		for {
			i := bytes.IndexByte(f.partial, '\n')
			if i < 0 {
				break
			}
			out = append(out, newV4Event(f.at, f.source, string(f.partial[:i])))
			f.partial, f.at = f.partial[i+1:], c.at
		}
	}
	if final && len(f.partial) > 0 {
		out = append(out, newV4Event(f.at, f.source, string(f.partial)))
		f.partial = nil
	}
	return out, err
}

func (s *v4LogSession) resolve(ctx context.Context) (*resolution, error) {
	if sandboxID.MatchString(s.target.id) {
		return s.v.lookup(ctx, sandboxRef{ID: s.target.id})
	}
	var res *resolution
	var err error
	if s.target.session {
		res, err = s.v.resolveSession(ctx, s.target.id)
	} else {
		res, err = s.v.resolve(ctx, map[string]any{"id": s.target.id})
	}
	if denied(err) {
		return nil, fmt.Errorf("the logs of a job or a session need the operator role (--role operator)")
	}
	if isNotFound(err) {
		if s.target.session { // no sandbox yet: --watch waits for one
			return &resolution{}, nil
		}
		return nil, fmt.Errorf("%s: stack %q in %s has no record of it (records are kept 7 days)", s.target.label, s.v.Name, s.v.Region)
	}
	return res, err
}

// track adds followers for sandboxes not seen yet, and reports whether
// everything followed has ended.
func (s *v4LogSession) track(res *resolution) bool {
	ended := len(res.Sandboxes) > 0
	for _, sb := range res.Sandboxes {
		if !containsString(s.ids, sb.ID) {
			s.ids = append(s.ids, sb.ID)
			if sb.Created != nil && (s.since.IsZero() || sb.Created.Before(s.since)) {
				s.since = sb.Created.Add(-time.Minute)
			}
		}
		if sb.Logs != nil {
			if sb.Logs.Prefix != "" {
				for _, stream := range []string{"output", "agent"} {
					f := newFollower(s.v, s.s3, sb.Logs, stream)
					if s.followers[f.prefix] == nil {
						s.followers[f.prefix] = &lineFollower{chunkFollower: f, source: stream}
					}
				}
			}
			if sb.Logs.Group != "" && sb.Instance != nil && sb.Instance.ID != "" {
				stream := sb.Instance.ID + "/agent"
				s.agents[sb.Logs.Group] = appendNew(s.agents[sb.Logs.Group], stream)
				if sb.Logs.Prefix != "" {
					if s.agentPrefix == nil {
						s.agentPrefix = map[string]string{}
					}
					s.agentPrefix[sb.Logs.Group+"\x00"+stream] = sb.Logs.Prefix + "agent/"
				}
				if m := hostGuest.FindStringSubmatch(sb.Instance.ID); m != nil {
					k := hostStream{sb.Logs.Group, m[1] + "/hostd"}
					s.guests[k] = appendNew(s.guests[k], sb.Instance.ID)
				}
			}
		}
		if sb.State != "ended" && sb.State != "saving" { // saving: no instance is left to log
			ended = false
		}
	}
	if r := res.Request; r != nil && !r.done() {
		ended = false
	}
	return ended
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func (s *v4LogSession) warn(key, format string, a ...any) {
	if !s.warned[key] {
		s.warned[key] = true
		fmt.Fprintf(s.errOut, "roc: "+format+"\n", a...)
	}
}

// controllerFilter matches the controller's lines about these sandboxes.
func controllerFilter(ids []string) string {
	var terms []string
	for _, id := range ids {
		terms = append(terms, fmt.Sprintf(`($.sandbox = %q) || ($.sandbox_id = %q)`, id, id))
	}
	return "{ " + strings.Join(terms, " || ") + " }"
}

// controllerBatch keeps controllerFilter within the 1024 characters of a
// CloudWatch filter pattern: a session can run on many sandboxes.
const controllerBatch = 10

func (s *v4LogSession) controller(ctx context.Context) []v4Event {
	if s.v.ControllerLogs == "" || len(s.ids) == 0 || s.warned["controller"] {
		return nil
	}
	var out []v4Event
	for ids := range slices.Chunk(s.ids, controllerBatch) {
		out = append(out, s.filter(ctx, "controller", &cloudwatchlogs.FilterLogEventsInput{
			LogGroupName:  aws.String(s.v.ControllerLogs),
			FilterPattern: aws.String(controllerFilter(ids)),
		}, "the controller's log needs the operator role (--role operator); showing the sandbox's own logs")...)
		if s.warned["controller "+s.v.ControllerLogs] {
			break
		}
	}
	return out
}

// agentLogs reads sandboxd's own log from CloudWatch Logs (<instance>/agent)
// as a fallback for older sandboxes that did not ship agent/ chunks to S3.
func (s *v4LogSession) agentLogs(ctx context.Context) []v4Event {
	if s.cwl == nil {
		return nil
	}
	var out []v4Event
	for _, group := range slices.Sorted(maps.Keys(s.agents)) {
		if s.warned["agent "+group] {
			continue
		}
		var streams []string
		for _, stream := range s.agents[group] {
			if p := s.agentPrefix[group+"\x00"+stream]; p != "" {
				if f := s.followers[p]; f != nil && (f.after != "" || s.warned[p]) {
					continue // S3 agent/ chunks are present (or S3 access already warned)
				}
			}
			streams = append(streams, stream)
		}
		for len(streams) > 0 { // at most 100 streams a call
			n := min(len(streams), 100)
			out = append(out, s.filter(ctx, "agent", &cloudwatchlogs.FilterLogEventsInput{
				LogGroupName: aws.String(group), LogStreamNames: streams[:n],
			}, "agent log: access denied (a GitHub runner's logs need --role operator)")...)
			streams = streams[n:]
		}
	}
	return out
}

// hostGuest is a host guest's instance id (hosts.GuestID): host-<the
// host's id>.<suffix>.
var hostGuest = regexp.MustCompile(`^host-([0-9a-f]{16})\.[0-9a-f]+$`)

// hostStream is runs-on-hostd's log stream (<host id>/hostd) in a group.
type hostStream struct{ group, stream string }

// hostLogs reads, for roc logs --full, the lines of runs-on-hostd about
// the host guests followed (those that name them: "guest"), never the
// rest of a host's log.
func (s *v4LogSession) hostLogs(ctx context.Context) []v4Event {
	var out []v4Event
	keys := slices.SortedFunc(maps.Keys(s.guests), func(a, b hostStream) int {
		return strings.Compare(a.group+" "+a.stream, b.group+" "+b.stream)
	})
	for _, k := range keys {
		if s.warned["host "+k.group] {
			continue
		}
		out = append(out, s.filter(ctx, "host", &cloudwatchlogs.FilterLogEventsInput{
			LogGroupName: aws.String(k.group), LogStreamNames: []string{k.stream},
			FilterPattern: aws.String(guestFilter(s.guests[k])),
		}, "host log: access denied (it needs --role operator)")...)
	}
	return out
}

// guestFilter matches runs-on-hostd's lines about these guests.
func guestFilter(ids []string) string {
	var terms []string
	for _, id := range ids {
		terms = append(terms, fmt.Sprintf(`($.guest = %q)`, id))
	}
	return "{ " + strings.Join(terms, " || ") + " }"
}

// filter reads a log group's events since the first sandbox's creation,
// each once.
func (s *v4LogSession) filter(ctx context.Context, source string, in *cloudwatchlogs.FilterLogEventsInput, deniedMsg string) []v4Event {
	start := s.since
	if start.IsZero() {
		start = time.Now().Add(-7 * 24 * time.Hour)
	}
	in.StartTime = aws.Int64(start.UnixMilli())
	var out []v4Event
	for {
		page, err := s.cwl.FilterLogEvents(ctx, in)
		if err != nil {
			var missing *cwltypes.ResourceNotFoundException
			switch {
			case errors.As(err, &missing):
				// No stream yet: the sandbox has not logged.
			case denied(err):
				s.warn(source+" "+aws.ToString(in.LogGroupName), "%s", deniedMsg)
			default:
				fmt.Fprintf(s.errOut, "roc: %s log: %v\n", source, err)
			}
			return out
		}
		for _, e := range page.Events {
			id := aws.ToString(e.EventId)
			if s.seen[id] {
				continue
			}
			s.seen[id] = true
			out = append(out, newV4Event(time.UnixMilli(aws.ToInt64(e.Timestamp)), source, strings.TrimRight(aws.ToString(e.Message), "\n")))
		}
		if page.NextToken == nil {
			return out
		}
		in.NextToken = page.NextToken
	}
}

func appendNew(list []string, s string) []string {
	if slices.Contains(list, s) {
		return list
	}
	return append(list, s)
}

// lifecycle reads the milestones of the records (the controller keeps
// them in its table, not its log), each once.
func (s *v4LogSession) lifecycle(res *resolution) []v4Event {
	var out []v4Event
	add := func(at *time.Time, key, format string, a ...any) {
		if at == nil || at.IsZero() || s.seen[key] {
			return
		}
		s.seen[key] = true
		out = append(out, v4Event{at: *at, source: "lifecycle", line: fmt.Sprintf(format, a...)})
	}
	if r := res.Request; r != nil {
		add(r.createdTime(), r.ID+"/created", "request %s queued", r.ID)
		add(r.startedTime(), r.ID+"/started", "command started")
		if r.done() {
			end := r.Status
			if r.Exit != nil {
				end += fmt.Sprintf(", exit %d", *r.Exit)
			}
			if r.Error != "" {
				end += ": " + r.Error
			}
			add(r.endedTime(), r.ID+"/ended", "request %s", end)
		}
	}
	for _, sb := range res.Sandboxes {
		add(sb.Created, sb.ID+"/created", "sandbox %s requested (%s)", sb.ID, sb.Group)
		if i := sb.Instance; i != nil {
			add(i.Created, sb.ID+"/launched", "instance %s launched: %s %s in %s", i.ID, i.Type, i.Lifecycle, i.Zone)
		}
		if b := bindingOf(sb); b != "" { // set when the work starts
			add(sb.Assigned, sb.ID+"/assigned", "sandbox %s assigned to %s", sb.ID, b)
		}
		if e := sb.End; e != nil {
			why := e.Code
			if e.Detail != "" {
				why += ": " + e.Detail
			}
			add(e.At, sb.ID+"/ended", "sandbox %s ended (%s)", sb.ID, why)
		}
	}
	return out
}

func (s *v4LogSession) consoleOutput(ctx context.Context, res *resolution) []v4Event {
	var out []v4Event
	for _, sb := range res.Sandboxes {
		if sb.Instance == nil || sb.Instance.ID == "" {
			continue
		}
		if strings.HasPrefix(sb.Instance.ID, "microvm-") {
			group := "/runs-on/<stack>/sandboxes/microvms"
			if s.v != nil && s.v.Name != "" {
				group = "/runs-on/" + s.v.Name + "/sandboxes/microvms"
			}
			s.warn("console"+sb.ID, "console output of %s: Lambda MicroVMs have no EC2 console; see CloudWatch log group %s", sb.Instance.ID, group)
			continue
		}
		if hostGuest.MatchString(sb.Instance.ID) {
			continue // no EC2 console: its host's lines stand in (hostLogs)
		}
		o, err := s.ec2.GetConsoleOutput(ctx, &ec2.GetConsoleOutputInput{InstanceId: aws.String(sb.Instance.ID), Latest: aws.Bool(true)})
		if err != nil {
			if instanceGone(sb, err) {
				s.warn("console"+sb.ID, "console output of %s: gone with the instance", sb.Instance.ID)
			} else {
				s.warn("console"+sb.ID, "console output of %s: %v", sb.Instance.ID, err)
			}
			continue
		}
		data, _ := base64.StdEncoding.DecodeString(aws.ToString(o.Output))
		at := aws.ToTime(o.Timestamp)
		for _, line := range strings.Split(strings.TrimRight(string(data), "\n"), "\n") {
			if line != "" {
				out = append(out, v4Event{at: at, source: "console", line: strings.TrimRight(line, "\r")})
			}
		}
	}
	return out
}

// instanceGone reports an ended sandbox's instance that EC2 no longer
// knows: the operator's GetConsoleOutput is scoped by the stack's tag, so a
// terminated instance's console is refused once its tags are gone.
func instanceGone(sb sandboxView, err error) bool {
	var ae interface{ ErrorCode() string }
	return sb.State == "ended" && errors.As(err, &ae) &&
		(ae.ErrorCode() == "UnauthorizedOperation" || ae.ErrorCode() == "InvalidInstanceID.NotFound")
}

func (s *v4LogSession) pass(ctx context.Context, res *resolution, final bool) []v4Event {
	events := s.lifecycle(res)
	events = append(events, s.controller(ctx)...)
	if s.s3 != nil {
		prefixes := make([]string, 0, len(s.followers))
		for p := range s.followers {
			prefixes = append(prefixes, p)
		}
		sort.Strings(prefixes)
		for _, p := range prefixes {
			lines, err := s.followers[p].lines(ctx, final)
			if err != nil {
				if denied(err) {
					s.warn(p, "%s log: access denied (a GitHub runner's logs need --role operator)", s.followers[p].source)
				} else {
					fmt.Fprintf(s.errOut, "roc: %s log: %v\n", s.followers[p].source, err)
				}
			}
			events = append(events, lines...)
		}
	}
	events = append(events, s.agentLogs(ctx)...)
	if final && s.console {
		events = append(events, s.consoleOutput(ctx, res)...)
	}
	if final && s.hostLines {
		events = append(events, s.hostLogs(ctx)...)
	}
	sortByTime(events)
	return events
}

func (s *v4LogSession) run(ctx context.Context) error {
	res, err := s.resolve(ctx)
	if err != nil {
		return err
	}
	ended := s.track(res)
	if !s.opts.Watch {
		s.print(s.pass(ctx, res, true))
		switch {
		case len(res.Sandboxes) > 0:
		case s.target.session:
			fmt.Fprintf(s.errOut, "roc: stack %q in %s has no sandbox for %s: the session runs elsewhere, has not taken a machine yet (--watch waits for one), or ended over 7 days ago\n", s.v.Name, s.v.Region, s.target.label)
		default:
			fmt.Fprintf(s.errOut, "roc: %s has no sandbox yet\n", s.target.label)
		}
		return nil
	}
	for {
		s.print(s.pass(ctx, res, ended))
		if ended {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(s.opts.WatchInterval):
		}
		next, err := s.resolve(ctx)
		if err != nil {
			fmt.Fprintf(s.errOut, "roc: %v (retrying)\n", err)
			continue
		}
		res = next
		if s.track(res) {
			// One more pass for what was shipped as it ended.
			ended = true
		}
	}
}

var v4SourceColors = map[string]string{
	"lifecycle":  "\033[36m",
	"controller": "\033[33m",
	"agent":      "\033[34m",
	"output":     "\033[32m",
	"console":    "\033[35m",
	"host":       "\033[90m",
}

func (s *v4LogSession) print(events []v4Event) {
	for _, e := range events {
		printV4Event(s.out, e, s.opts.Format, s.opts.NoColor)
	}
}

// printV4Event prints one line; short shows a JSON line's message and its
// other fields instead of the JSON.
func printV4Event(w io.Writer, e v4Event, format string, noColor bool) {
	line := e.line
	var fields map[string]any
	if format == "short" && strings.HasPrefix(line, "{") && json.Unmarshal([]byte(line), &fields) == nil {
		line = shortJSONLine(fields)
	}
	stamp := e.at.Local().Format("2006-01-02T15:04:05.000Z07:00")
	for part := range strings.SplitSeq(sandboxText(line), "\n") {
		if noColor {
			fmt.Fprintf(w, "%s [%s] %s\n", stamp, e.source, part)
		} else {
			fmt.Fprintf(w, "\033[90m%s\033[0m %s[%s]\033[0m %s\n", stamp, v4SourceColors[e.source], e.source, part)
		}
	}
}

func shortJSONLine(fields map[string]any) string {
	msg, _ := fields["message"].(string)
	level, _ := fields["level"].(string)
	keys := make([]string, 0, len(fields))
	for k := range fields {
		switch k {
		case "message", "level", "time":
		default:
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	parts := []string{}
	if level != "" && level != "info" {
		parts = append(parts, strings.ToUpper(level))
	}
	if msg != "" {
		parts = append(parts, msg)
	}
	for _, k := range keys {
		v, err := json.Marshal(fields[k])
		if err != nil {
			continue
		}
		parts = append(parts, k+"="+strings.Trim(string(v), `"`))
	}
	return strings.Join(parts, " ")
}

// v4Logs runs roc logs on a v4 target.
func (s *Stack) v4Logs(cmd *cobra.Command, v *v4Stack, target v4LogTarget, includes []string, full bool, opts *LogOptions) error {
	console := false
	for _, inc := range includes {
		for _, t := range strings.Split(inc, ",") {
			switch strings.TrimSpace(t) {
			case "console":
				console = true
			case "run", "output", "":
				// A v4 timeline always holds the output.
			default:
				return usageError("--include %q: console", t)
			}
		}
	}
	sess := &v4LogSession{
		v: v, target: target, opts: opts, console: console,
		out: cmd.OutOrStdout(), errOut: &sandboxTextWriter{Writer: cmd.ErrOrStderr()},
		s3: s3.NewFromConfig(v.cfg), cwl: cloudwatchlogs.NewFromConfig(v.cfg), ec2: ec2.NewFromConfig(v.cfg),
		followers: map[string]*lineFollower{}, seen: map[string]bool{}, agents: map[string][]string{}, guests: map[hostStream][]string{}, warned: map[string]bool{},
	}
	if full {
		zipPath, err := sess.full(cmd.Context())
		if zipPath != "" {
			fmt.Fprintf(cmd.OutOrStdout(), "Full log archive exported to: %s\n", zipPath)
		}
		return err
	}
	return sess.run(cmd.Context())
}
