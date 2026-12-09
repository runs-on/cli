package cli

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

// v4Target is what connect and interrupt act on: a sandbox (its URI or id),
// or a GitHub job or Claude Code session URL on a v4 stack, whose sandboxes
// the resolver knows.
type v4Target struct {
	v       *v4Stack
	label   string
	resolve func(context.Context) (*resolution, error)
}

// v4TargetOf reads arg as a v4 target. ok is false for a job URL when the
// stack is not a v4 one: the v3 commands take it, as roc logs does.
func (s *Stack) v4TargetOf(cmd *cobra.Command, arg string) (t *v4Target, ok bool, err error) {
	if isSandboxRef(arg) {
		v, ref, err := s.loadRef(cmd, arg)
		if err != nil {
			return nil, true, err
		}
		return &v4Target{v: v, label: v.uri(ref.ID), resolve: func(ctx context.Context) (*resolution, error) {
			return v.lookup(ctx, ref)
		}}, true, nil
	}
	if id, ok := claudeSession(arg); ok {
		v, err := s.v4(cmd, sandboxRef{})
		if err != nil {
			return nil, true, fmt.Errorf("a Claude Code session runs on a v4 stack: %w", err)
		}
		return &v4Target{v: v, label: arg, resolve: func(ctx context.Context) (*resolution, error) {
			res, err := v.resolveSession(ctx, id)
			if isNotFound(err) { // no sandbox yet
				return &resolution{}, nil
			}
			return res, err
		}}, true, nil
	}
	job, err := parseGitHubJobURL(arg)
	if err != nil {
		return nil, true, err
	}
	v, v4Err := s.v4(cmd, sandboxRef{})
	if v4Err != nil {
		if !errors.Is(v4Err, errNotV4) {
			return nil, true, v4Err
		}
		debugLogger(cmd).Printf("not a v4 stack: %v", v4Err)
		return nil, false, nil
	}
	id := strconv.FormatInt(job.JobID, 10)
	return &v4Target{v: v, label: job.URL, resolve: func(ctx context.Context) (*resolution, error) {
		res, err := v.resolve(ctx, map[string]any{"id": id})
		if isNotFound(err) { // not picked up yet
			return &resolution{}, nil
		}
		return res, err
	}}, true, nil
}

// sessionID is the shape of a Claude Code session id (cshk_…, session_…):
// checked here so that a claude.ai URL never reaches the resolver as a job
// or sandbox id.
var sessionID = regexp.MustCompile(`^[a-z]{1,16}_[0-9A-Za-z]{24,88}$`)

// claudeSession is the session id in a Claude Code session's page URL
// (https://claude.ai/code/<id>): the resolver answers the sandboxes the
// session ran on, one more each time it resumed after an idle release.
func claudeSession(arg string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(arg))
	if err != nil || u.Scheme != "https" || u.Host != "claude.ai" {
		return "", false
	}
	id, ok := strings.CutPrefix(strings.TrimSuffix(u.Path, "/"), "/code/")
	if !ok || !sessionID.MatchString(id) {
		return "", false
	}
	return id, true
}

// resolveSession asks the resolver for a session's sandboxes. A stack older
// than session URLs refuses the id as malformed: ask for its upgrade.
func (v *v4Stack) resolveSession(ctx context.Context, id string) (*resolution, error) {
	res, err := v.resolve(ctx, map[string]any{"id": id})
	var ae *apiError
	if errors.As(err, &ae) && strings.HasPrefix(ae.Message, "id: ") && !strings.Contains(ae.Message, "session") {
		return nil, fmt.Errorf("stack %q predates Claude Code session URLs: upgrade it, or name the session's sandbox (roc sandbox ls)", v.Name)
	}
	return res, err
}

// await calls find until it answers, or, with watch, while it reports a
// sandbox still to come.
func await[T any](ctx context.Context, cmd *cobra.Command, watch bool, find func(context.Context) (T, error)) (T, error) {
	waiting := false
	for {
		got, err := find(ctx)
		if err == nil || !watch || !errors.Is(err, errNoInstance) {
			return got, err
		}
		if !waiting {
			fmt.Fprintf(cmd.ErrOrStderr(), "%v; waiting...\n", err)
			waiting = true
		}
		select {
		case <-ctx.Done():
			return got, ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
}

// running is the target's live sandbox, Session Manager or not.
func (t *v4Target) running(ctx context.Context) (*sandboxView, error) {
	res, err := t.resolve(ctx)
	if err != nil {
		return nil, err
	}
	return running(res, t.label)
}

// online is the target's live sandbox, once Session Manager has it.
func (t *v4Target) online(ctx context.Context) (*liveSandbox, error) {
	res, err := t.resolve(ctx)
	if err != nil {
		return nil, err
	}
	return t.v.online(ctx, res, t.label)
}
