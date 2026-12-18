package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs"
	cwltypes "github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs/types"
	"github.com/spf13/cobra"
)

// roc stack migrate check says what changes on v4 for the jobs a v3 Flex
// stack ran lately, before any v4 stack exists. It reads the stack's own log
// with two CloudWatch Logs Insights queries: what v3 launched for each job
// (the "RunnerSpec" line: the job's labels and the runner v3 resolved from
// them and from the repository's runs-on.yml) and the jobs that named a
// pool. Both lines, and their fields, are in every v3 release. The rules
// are those of the migration guide (runs-on.com, maintenance/v4-migration)
// that a job's labels and resolved runner can tell; migrateNotChecked lists
// the others.

const migrateGuideURL = "https://runs-on.com/v4/docs/maintenance/v4-migration/"

// The labels are read out of the line's "labels" array, so that a job name
// that looks like a label never counts. A label is one string of
// key=value parts joined by "/" or ",", or several strings.
const (
	migrateLabels        = `| parse @message /"labels":\[(?<lbl>[^\]]*)\]/` + "\n"
	migrateLaunchesQuery = `filter message = "RunnerSpec" and ispresent(job_id)
` + migrateLabels + `| parse lbl /["\/,]pool=(?<l_pool>[^\/",]+)/
| filter not ispresent(l_pool)
| parse lbl /["\/,]runner=(?<l_runner>[^\/",]+)/
| parse lbl /["\/,](?<l_image>image|ami)=/
| parse lbl /["\/,]ssh=(?<l_ssh>[^\/",]+)/
| stats count_distinct(job_id) as jobs, latest(job_url) as example by org_name, repo_name, l_runner, l_image, l_ssh, runner_spec.image, runner_spec.ssh
| sort jobs desc
| limit 10000`
	migratePoolsQuery = `filter message = "Processing workflow job in progress webhook"
` + migrateLabels + `| parse lbl /["\/,]pool=(?<l_pool>[^\/",]+)/
| parse lbl /["\/,]env=(?<l_env>[^\/",]+)/
| filter ispresent(l_pool)
| stats count_distinct(job_id) as jobs, latest(job_url) as example by org_name, repo_name, l_pool, l_env
| sort jobs desc
| limit 10000`
	migrateRowLimit = 10000
)

// migrateNotChecked is what a stack's log cannot tell.
var migrateNotChecked = []string{
	"_extends and admins in runs-on.yml files: v4 ignores both, and reads no .github-private: its fleets, runners and images go in the stack's config (roc stack migrate config)",
	"RunnerCustomPolicy on v3 stacks is replaced by AssignablePolicies on the v4 stack plus policies: on fleets.<name> or flex in config/stack.yml",
	"boost apps, which v4 does not have: move their load to github.fleets",
	"what allowlists the v3 stack's egress IP, and policies that name v3's roles or outputs",
	"caches and sticky disks, which start empty on the new stack",
}

type migrateQueryAPI interface {
	StartQuery(ctx context.Context, params *cloudwatchlogs.StartQueryInput, optFns ...func(*cloudwatchlogs.Options)) (*cloudwatchlogs.StartQueryOutput, error)
	GetQueryResults(ctx context.Context, params *cloudwatchlogs.GetQueryResultsInput, optFns ...func(*cloudwatchlogs.Options)) (*cloudwatchlogs.GetQueryResultsOutput, error)
}

// migrateShape is the jobs of one repository that v3 served alike: a row of
// one of the queries.
type migrateShape struct {
	Org, Repo string
	Jobs      int
	Example   string // one of the jobs, its URL

	// Launched jobs.
	Runner     string // runner= in the labels
	ImageLabel bool   // image= or ami= in the labels
	SSHLabel   string // ssh= in the labels
	Image      string // the image v3 resolved
	SSH        bool   // v3 opened SSH for the job

	// Pool jobs.
	Pool, Env string
}

type migrateReport struct {
	Stack      string           `json:"stack"`
	Since      string           `json:"since"`
	Jobs       int              `json:"jobs"`
	PoolJobs   int              `json:"pool_jobs"`
	Repos      int              `json:"repositories"`
	Findings   []migrateFinding `json:"findings"`
	NotChecked []string         `json:"not_checked"`
	Truncated  bool             `json:"truncated,omitempty"` // a query hit its row limit
	Guide      string           `json:"guide"`
}

// A finding's severity: the jobs fail on v4 until updated, run differently
// on v4, or run the same and only lose something.
const (
	migrateFails   = "fails"
	migrateChanges = "changes"
	migrateNote    = "note"
)

type migrateFinding struct {
	ID       string         `json:"id"`
	Severity string         `json:"severity"`
	Title    string         `json:"title"`
	Why      string         `json:"why"`
	Action   string         `json:"action"`
	Jobs     int            `json:"jobs"`
	Repos    int            `json:"repositories"`
	Groups   []migrateGroup `json:"groups"`
}

// migrateGroup is a finding's jobs of one repository that take the same
// change.
type migrateGroup struct {
	Repo    string `json:"repository"`
	What    string `json:"what"`
	Jobs    int    `json:"jobs"`
	Example string `json:"example,omitempty"`
}

func NewMigrateCmd(stack *Stack) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "migrate",
		Short: "Prepare a v3 stack's move to RunsOn v4",
	}
	cmd.AddCommand(newMigrateCheckCmd(stack), newMigrateConfigCmd())
	return cmd
}

func newMigrateCheckCmd(stack *Stack) *cobra.Command {
	var since, format string
	cmd := &cobra.Command{
		Use:   "check",
		Short: "List what changes on v4 for the jobs a v3 stack ran lately",
		Long: `List what changes on RunsOn v4 for the jobs a v3 Flex stack ran lately:
jobs that would fail, pool jobs to relabel, jobs whose default image changes.

It reads the v3 stack's application log (CloudWatch Logs Insights, billed by
AWS per GB scanned) and needs no v4 stack. Nothing is changed.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if format != "text" && format != "json" {
				return usageError("--format %q: want text or json", format)
			}
			window, err := parseDays(since)
			if err != nil {
				return usageError("--since %q: %v", since, err)
			}
			config, err := stack.discoverResources(cmd)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if config.Product == productFleet {
				_, err := fmt.Fprintf(out, "%s is a v3 Fleet stack: its pools keep their label on v4 (runs-on/fleet=<name>/env=<env>), so no workflow changes.\nThe stack itself moves as the guide says: %s\n", config.StackName, migrateGuideURL)
				return err
			}
			if config.ServiceLogGroupName == "" {
				return fmt.Errorf("stack %s does not name its application log group", config.StackName)
			}
			ctx := cmd.Context()
			cwl := cloudwatchlogs.NewFromConfig(config.AWSConfig)
			now := time.Now()
			fmt.Fprintf(cmd.ErrOrStderr(), "Reading the last %s of %s...\n", since, config.ServiceLogGroupName)
			queries := []string{migrateLaunchesQuery, migratePoolsQuery}
			ids := make([]*string, len(queries))
			for i, q := range queries { // both at once: each scans the whole window
				if ids[i], err = migrateStart(ctx, cwl, config.ServiceLogGroupName, q, now.Add(-window), now); err != nil {
					return err
				}
			}
			shapes := make([][]migrateShape, len(queries))
			var scanned float64
			for i, id := range ids {
				rows, bytes, err := migrateResults(ctx, cwl, id)
				if err != nil {
					return err
				}
				scanned += bytes
				for _, r := range rows {
					shapes[i] = append(shapes[i], migrateShapeOf(r))
				}
			}
			launched, pooled := shapes[0], shapes[1]
			debugLogger(cmd).Printf("scanned %.1f MB of %s", scanned/(1<<20), config.ServiceLogGroupName)
			report := migrateCheck(launched, pooled)
			report.Stack, report.Since = config.StackName, since
			report.Truncated = len(launched) >= migrateRowLimit || len(pooled) >= migrateRowLimit
			if format == "json" {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				return enc.Encode(report)
			}
			return report.write(out)
		},
	}
	cmd.Flags().StringVarP(&since, "since", "s", "7d", "How far back to read the stack's jobs (e.g. 24h, 7d, 30d)")
	cmd.Flags().StringVarP(&format, "format", "f", "text", "Output format: text or json")
	return cmd
}

// parseDays reads a duration that may count days ("7d").
func parseDays(s string) (time.Duration, error) {
	if n, ok := strings.CutSuffix(s, "d"); ok {
		days, err := strconv.Atoi(n)
		if err != nil || days <= 0 {
			return 0, errors.New("want a number of days, such as 7d")
		}
		return time.Duration(days) * 24 * time.Hour, nil
	}
	d, err := time.ParseDuration(s)
	if err == nil && d <= 0 {
		err = errors.New("want a positive duration")
	}
	return d, err
}

// migrateStart starts one Logs Insights query on the stack's log.
func migrateStart(ctx context.Context, cwl migrateQueryAPI, group, query string, from, to time.Time) (*string, error) {
	start, err := cwl.StartQuery(ctx, &cloudwatchlogs.StartQueryInput{
		LogGroupName: aws.String(group),
		QueryString:  aws.String(query),
		StartTime:    aws.Int64(from.Unix()),
		EndTime:      aws.Int64(to.Unix()),
	})
	if err != nil {
		return nil, fmt.Errorf("query the stack's log group %s (logs:StartQuery): %w", group, err)
	}
	return start.QueryId, nil
}

// migrateResults waits for a query's end and returns its rows, by field
// name, with the bytes it scanned.
func migrateResults(ctx context.Context, cwl migrateQueryAPI, id *string) ([]map[string]string, float64, error) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, 0, ctx.Err()
		case <-tick.C:
		}
		res, err := cwl.GetQueryResults(ctx, &cloudwatchlogs.GetQueryResultsInput{QueryId: id})
		if err != nil {
			return nil, 0, fmt.Errorf("read the query's results (logs:GetQueryResults): %w", err)
		}
		switch res.Status {
		case cwltypes.QueryStatusScheduled, cwltypes.QueryStatusRunning:
			continue
		case cwltypes.QueryStatusComplete:
		default:
			return nil, 0, fmt.Errorf("the query on the stack's log ended %s", strings.ToLower(string(res.Status)))
		}
		rows := make([]map[string]string, 0, len(res.Results))
		for _, r := range res.Results {
			row := map[string]string{}
			for _, f := range r {
				row[aws.ToString(f.Field)] = aws.ToString(f.Value)
			}
			rows = append(rows, row)
		}
		scanned := 0.0
		if res.Statistics != nil {
			scanned = res.Statistics.BytesScanned
		}
		return rows, scanned, nil
	}
}

func migrateShapeOf(r map[string]string) migrateShape {
	jobs, _ := strconv.Atoi(r["jobs"])
	return migrateShape{
		Org: r["org_name"], Repo: r["repo_name"], Jobs: jobs, Example: r["example"],
		Runner: r["l_runner"], ImageLabel: r["l_image"] != "", SSHLabel: r["l_ssh"],
		Image: r["runner_spec.image"], SSH: r["runner_spec.ssh"] == "true",
		Pool: r["l_pool"], Env: r["l_env"],
	}
}

// builtinRunner matches v3's built-in runners, which all run v3's default
// image.
var builtinRunner = regexp.MustCompile(`^\d+cpu-linux-(x64|arm64)$`)

// migrateCheck applies the guide's rules to what the stack launched and to
// its pool jobs.
func migrateCheck(launched, pooled []migrateShape) migrateReport {
	report := migrateReport{NotChecked: migrateNotChecked, Guide: migrateGuideURL}
	repos := map[string]bool{}
	for _, s := range launched {
		report.Jobs += s.Jobs
		repos[s.Org+"/"+s.Repo] = true
	}
	for _, s := range pooled {
		report.Jobs += s.Jobs
		report.PoolJobs += s.Jobs
		repos[s.Org+"/"+s.Repo] = true
	}
	report.Repos = len(repos)

	image := migrateFinding{
		ID: "default-image", Severity: migrateChanges, Title: "Jobs that name no image move from Ubuntu 24 to Ubuntu 26",
		Why:    "v4's default image, and that of every built-in runner, is ubuntu26-full (v3: ubuntu24-full).",
		Action: "To stay on Ubuntu 24, add image=ubuntu24-full-x64 (or -arm64) to the label, or image: to the runner in runs-on.yml.",
	}
	pools := migrateFinding{
		ID: "pool-labels", Severity: migrateFails, Title: "Pool jobs will fail on v4 until relabeled",
		Why:    "A v4 pool is a GitHub runner scale set with one label (runs-on/fleet=<name>/env=<env>), matched exactly. Jobs using pool= fail fast on v4 until changed to the pool's exact scale-set label.",
		Action: "Once v4 serves these jobs, set runs-on to exactly the label shown (not before: v3 Flex does not take it).",
	}
	ssh := migrateFinding{
		ID: "ssh", Severity: migrateNote, Title: "Jobs that ran with SSH access",
		Why:    "v4 opens no SSH port: ssh=true only adds a warning to the job, and runs-on.yml's admins are ignored.",
		Action: "Connect with roc connect (Session Manager): grant the stack's roc roles to the people who should.",
	}
	for _, s := range launched {
		repo := s.Org + "/" + s.Repo
		if !s.ImageLabel && strings.HasPrefix(s.Image, "ubuntu24-full-") {
			switch {
			case s.Runner == "":
				image.add(repo, "no runner and no image in the label", s)
			case builtinRunner.MatchString(s.Runner):
				image.add(repo, "runner="+s.Runner, s)
			default:
				image.add(repo, "runner="+s.Runner+" (runs-on.yml): only if it names no image", s)
			}
		}
		switch {
		case s.SSHLabel != "" && s.SSHLabel != "false":
			ssh.add(repo, "ssh="+s.SSHLabel+" in the label: a warning on each job", s)
		case s.SSH:
			ssh.add("", "SSH was open, with no ssh= label", s) // most jobs of most stacks: one line
		}
	}
	for _, s := range pooled {
		env := cmp.Or(s.Env, "production")
		pools.add(s.Org+"/"+s.Repo, fmt.Sprintf("pool=%s: runs-on/fleet=%s/env=%s", s.Pool, s.Pool, env), s)
	}
	for _, f := range []migrateFinding{pools, image, ssh} {
		if f.Jobs > 0 {
			slices.SortStableFunc(f.Groups, func(a, b migrateGroup) int { return cmp.Compare(b.Jobs, a.Jobs) })
			report.Findings = append(report.Findings, f)
		}
	}
	return report
}

// add counts a shape's jobs under the finding, with the repository's other
// jobs that take the same change.
func (f *migrateFinding) add(repo, what string, s migrateShape) {
	f.Jobs += s.Jobs
	i := slices.IndexFunc(f.Groups, func(g migrateGroup) bool { return g.Repo == repo && g.What == what })
	if i < 0 {
		if repo != "" && !slices.ContainsFunc(f.Groups, func(g migrateGroup) bool { return g.Repo == repo }) {
			f.Repos++
		}
		g := migrateGroup{Repo: repo, What: what}
		if repo != "" {
			g.Example = s.Example
		}
		f.Groups = append(f.Groups, g)
		i = len(f.Groups) - 1
	}
	f.Groups[i].Jobs += s.Jobs
}

// migrateShown is how many of a finding's groups the text report lists:
// the JSON holds them all.
const migrateShown = 15

func (r migrateReport) write(w io.Writer) error {
	p := func(format string, a ...any) { fmt.Fprintf(w, format, a...) }
	if r.Jobs == 0 {
		p("%s: no job found in the last %s of the stack's log. Is it a v3 Flex stack that ran jobs in that time?\n", r.Stack, r.Since)
		return nil
	}
	p("%s (v3 Flex), last %s: %s in %s", r.Stack, r.Since, plural(r.Jobs, "job"), plural(r.Repos, "repository"))
	if r.PoolJobs > 0 {
		p(", %d from pools", r.PoolJobs)
	}
	p(".\n")
	if len(r.Findings) == 0 {
		p("\nNothing in these jobs' labels or runners changes on v4.\n")
	}
	head := map[string]string{migrateFails: "FAILS ON V4", migrateChanges: "CHANGES ON V4", migrateNote: "NOTE"}
	for _, f := range r.Findings {
		p("\n%s: %s (%s", head[f.Severity], f.Title, plural(f.Jobs, "job"))
		if f.Repos > 0 {
			p(" in %s", plural(f.Repos, "repository"))
		}
		p(")\n")
		p("  %s\n  %s\n", f.Why, f.Action)
		for i, g := range f.Groups {
			if i == migrateShown {
				p("  ... and %d more (--format json lists them all)\n", len(f.Groups)-i)
				break
			}
			if g.Repo == "" {
				p("  - %s: %s\n", g.What, plural(g.Jobs, "job"))
				continue
			}
			p("  - %s: %s, %s\n", g.Repo, g.What, plural(g.Jobs, "job"))
			if g.Example != "" {
				p("    e.g. %s\n", g.Example)
			}
		}
	}
	if r.Truncated {
		p("\nThe stack ran more kinds of jobs than one query returns: the counts are a lower bound. Try a shorter --since.\n")
	}
	p("\nNot checked (the stack's log cannot tell):\n")
	for _, n := range r.NotChecked {
		p("  - %s\n", n)
	}
	_, err := fmt.Fprintf(w, "\nThe migration guide has the whole list and the steps: %s\n", r.Guide)
	return err
}

func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	if strings.HasSuffix(noun, "y") {
		return fmt.Sprintf("%d %sies", n, strings.TrimSuffix(noun, "y"))
	}
	return fmt.Sprintf("%d %ss", n, noun)
}
