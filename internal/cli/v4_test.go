package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	cwtypes "github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"
	cwltypes "github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs/types"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"
	"github.com/spf13/cobra"
)

// The URI grammar is the server's (pkg/sandbox, the API and the resolver
// print it): these examples are the contract.
func TestParseSandboxRef(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want sandboxRef
		bad  bool
	}{
		{in: "runs-on://us-east-1/runs-on-prod/sb-01jbx4k2m9r7tq3a", want: sandboxRef{Region: "us-east-1", Stack: "runs-on-prod", ID: "sb-01jbx4k2m9r7tq3a"}},
		{in: "runs-on://eu-west-1/s/rq-01jbx4q8zv3m2kfh", want: sandboxRef{Region: "eu-west-1", Stack: "s", ID: "rq-01jbx4q8zv3m2kfh"}},
		{in: " sb-01jbx4k2m9r7tq3a ", want: sandboxRef{ID: "sb-01jbx4k2m9r7tq3a"}},
		{in: "sb-01JBX4K2M9R7TQ3A", bad: true}, // ids are lower case
		{in: "sb-01jbx4k2m9r7tq3u", bad: true}, // u is not Crockford
		{in: "sb-01jbx4k2m9r7tq3", bad: true},  // 15 characters
		{in: "runs-on://us-east-1/sb-01jbx4k2m9r7tq3a", bad: true},
		{in: "runs-on://us-east-1/s/sb-01jbx4k2m9r7tq3a/x", bad: true},
		{in: "https://github.com/o/r/actions/runs/1/job/2", bad: true},
	} {
		got, err := parseSandboxRef(tc.in)
		if (err != nil) != tc.bad || !tc.bad && got != tc.want {
			t.Errorf("parseSandboxRef(%q) = %+v, %v", tc.in, got, err)
		}
		if !tc.bad && sandboxURI(got.Region, got.Stack, got.ID) != strings.TrimSpace(tc.in) && got.Stack != "" {
			t.Errorf("%q does not print back", tc.in)
		}
	}
}

// A Claude Code session's page URL names the sandboxes it ran on, as a job
// URL does; its id goes to the resolver as is.
func TestClaudeSession(t *testing.T) {
	for in, want := range map[string]string{
		"https://claude.ai/code/cshk_01ABCDEFGHJKLMNPQRSTUVWXFKMaMa8UUShLqBVzvXHqNK": "cshk_01ABCDEFGHJKLMNPQRSTUVWXFKMaMa8UUShLqBVzvXHqNK",
		" https://claude.ai/code/session_01ABCDEFGHJKLMNPQRSTUVWX/ ":                 "session_01ABCDEFGHJKLMNPQRSTUVWX",
		"https://claude.ai/chat/session_01ABCDEFGHJKLMNPQRSTUVWX":                    "",
		"https://example.com/code/session_01ABCDEFGHJKLMNPQRSTUVWX":                  "",
		"https://claude.ai/code/../session_01ABCDEFGHJKLMNPQRSTUVWX":                 "",
		"https://github.com/o/r/actions/runs/1/job/2":                                "",
		"https://claude.ai/code/12345":                                               "",
		"https://claude.ai/code/sb-01m8h7v06s3cf50z":                                 "",
	} {
		if got, ok := claudeSession(in); got != want || ok != (want != "") {
			t.Errorf("claudeSession(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
}

func TestParseMachineLabel(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want map[string]any
		bad  bool
	}{
		{in: "", want: map[string]any{}},
		{in: "runs-on=123/cpu=4+8/ram=16/family=m7+c7/image=ubuntu24-full-x64/spot=false/nested-virt=true",
			want: map[string]any{"cpu": []int{4, 8}, "ram": []int{16}, "family": []string{"m7", "c7"},
				"image": "ubuntu24-full-x64", "spot": false, "nested_virt": true}},
		{in: "runner=2cpu-linux-x64/volume=80gb:gp3", want: map[string]any{"runner": "2cpu-linux-x64", "volume": "80gb:gp3"}},
		{in: "backend=lambda/size=2gb/image=py", want: map[string]any{"backend": "lambda", "size": "2gb", "image": "py"}},
		{in: "backend=lambda,size=2gb,image=py,private=false", want: map[string]any{"backend": "lambda", "size": "2gb", "image": "py", "private": false}},
		{in: "cpu=4,nested-virt", want: map[string]any{"cpu": []int{4}, "nested_virt": true}},
		{in: "cpu=4/extras=efs", want: map[string]any{"cpu": []int{4}, "extras": []string{"efs"}}},
		{in: "cpu=four", bad: true},
		{in: "spot=lowest-price", bad: true}, // the API takes a boolean
		{in: "ssh=false", bad: true},         // not a sandbox field
		{in: "cpu", bad: true},
		{in: "nested-virt=", bad: true},
	} {
		got, err := parseMachineLabel(tc.in)
		if (err != nil) != tc.bad || !tc.bad && !reflect.DeepEqual(got, tc.want) {
			t.Errorf("parseMachineLabel(%q) = %#v, %v", tc.in, got, err)
		}
	}
}

func TestMachineFlagsTargetAndPrivateFalse(t *testing.T) {
	for _, tc := range []struct {
		name    string
		args    []string
		want    string
		wantErr string
	}{
		{name: "flag --private=false", args: []string{"--backend", "ec2", "--family", "c8g.2xlarge", "--private=false"}, want: `"private":false`},
		{name: "flex label private=false", args: []string{"--flex", "backend=ec2/family=c8g.2xlarge/private=false"}, want: `"private":false`},
		{name: "omitted omits private", args: []string{"--backend", "lambda", "--size", "2gb"}, want: `"flex":{"backend":"lambda","size":"2gb"}`},
		{name: "explicit fleet", args: []string{"--fleet", "python"}, want: `{"fleet":"python"}`},
		{name: "neither fleet nor flex fails", args: nil, wantErr: "specify --fleet"},
		{name: "both fleet and flex fails", args: []string{"--fleet", "python", "--backend", "lambda"}, wantErr: "cannot be combined"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mf machineFlags
			cmd := &cobra.Command{}
			mf.add(cmd)
			if err := cmd.ParseFlags(tc.args); err != nil {
				t.Fatal(err)
			}
			fleet, flex, err := mf.buildTarget(cmd)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want substring %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			b, err := json.Marshal(sandboxBody{Fleet: fleet, Flex: flex})
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(b), tc.want) {
				t.Fatalf("json = %s, want %s", b, tc.want)
			}
		})
	}
}

func TestShellCommand(t *testing.T) {
	for _, tc := range []struct {
		in   []string
		want string
	}{
		{[]string{"make test && echo ok"}, "make test && echo ok"},
		{[]string{"echo", "a b", "it's", "--x=1", ""}, `echo 'a b' 'it'"'"'s' --x=1 ''`},
	} {
		if got := shellCommand(tc.in); got != tc.want {
			t.Errorf("shellCommand(%q) = %s, want %s", tc.in, got, tc.want)
		}
	}
}

func TestRunExit(t *testing.T) {
	three := 3
	for _, tc := range []struct {
		r    apiRequest
		want int
	}{
		{apiRequest{Status: "failed", Exit: &three}, 3},
		{apiRequest{Status: "succeeded"}, 0},
		{apiRequest{Status: "expired"}, exitTimeout},
		{apiRequest{Status: "error", Error: "no capacity"}, exitNoRun},
		{apiRequest{Status: "failed"}, exitNoRun}, // the sandbox died under it
		{apiRequest{Status: "deleted"}, exitNoRun},
	} {
		if got, _ := runExit(tc.r); got != tc.want {
			t.Errorf("runExit(%s) = %d, want %d", tc.r.Status, got, tc.want)
		}
	}
}

type fakeSSM struct{ value string }

func (f fakeSSM) GetParameter(_ context.Context, in *ssm.GetParameterInput, _ ...func(*ssm.Options)) (*ssm.GetParameterOutput, error) {
	if f.value == "" {
		return nil, &ssmtypes.ParameterNotFound{}
	}
	return &ssm.GetParameterOutput{Parameter: &ssmtypes.Parameter{
		Name: in.Name, Value: aws.String(f.value), ARN: aws.String("arn:aws:ssm:us-east-1:123456789012:parameter" + aws.ToString(in.Name)),
	}}, nil
}

type fakeSTS struct{ input *sts.AssumeRoleInput }

func (*fakeSTS) GetCallerIdentity(context.Context, *sts.GetCallerIdentityInput, ...func(*sts.Options)) (*sts.GetCallerIdentityOutput, error) {
	return &sts.GetCallerIdentityOutput{Arn: aws.String("arn:aws:sts::123456789012:assumed-role/ops/alice@example.com")}, nil
}

func (f *fakeSTS) AssumeRole(_ context.Context, in *sts.AssumeRoleInput, _ ...func(*sts.Options)) (*sts.AssumeRoleOutput, error) {
	f.input = in
	return nil, errors.New("stop after recording request")
}

func TestValidateStackRoleARN(t *testing.T) {
	for _, tc := range []struct {
		name    string
		roleARN string
		wantErr bool
	}{
		{"valid operator", "arn:aws:iam::123456789012:role/runs-on/s/s-operator-abc", false},
		{"valid sandboxes", "arn:aws:iam::123456789012:role/runs-on/s/s-sandbox-api-user-abc", false},
		{"valid config", "arn:aws:iam::123456789012:role/runs-on/s/s-config-operator-abc", false},
		{"cross account", "arn:aws:iam::999999999999:role/runs-on/s/s-operator-abc", true},
		{"cross partition", "arn:aws-us-gov:iam::123456789012:role/runs-on/s/s-operator-abc", true},
		{"custom path", "arn:aws:iam::123456789012:role/platform/s-operator", false},
		{"user", "arn:aws:iam::123456789012:user/runs-on/s/s-operator", true},
		{"non-iam service", "arn:aws:sts::123456789012:role/runs-on/s/s-operator", true},
		{"malformed", "not-an-arn", true},
	} {
		err := validateStackRoleARN(tc.roleARN, "aws", "123456789012")
		if (err != nil) != tc.wantErr {
			t.Errorf("%s: err = %v, wantErr = %v", tc.name, err, tc.wantErr)
		}
	}
}

func TestLoadV4Stack(t *testing.T) {
	cfg := aws.Config{Region: "us-east-1", Credentials: aws.AnonymousCredentials{}}
	opARN := "arn:aws:iam::123456789012:role/runs-on/s/s-operator-1"
	cfgARN := "arn:aws:iam::123456789012:role/runs-on/s/s-config-operator-1"
	logsARN := "arn:aws:iam::123456789012:role/runs-on/s/s-logs-reader-1"
	param := `{"product":"v4","region":"eu-west-1","api":"https://x/","roles":{"operator":"` + opARN + `","sandboxes":""}}`
	stsAPI := &fakeSTS{}

	if _, err := loadV4Stack(context.Background(), cfg, "s", "", fakeSSM{}, stsAPI); !errors.Is(err, errNotV4) {
		t.Fatalf("no parameter: %v, want errNotV4", err)
	}
	if _, err := loadV4Stack(context.Background(), cfg, "s", "", fakeSSM{`{"product":"v3"}`}, stsAPI); err == nil {
		t.Fatal("a v3 parameter loaded")
	}
	v, err := loadV4Stack(context.Background(), cfg, "s", "operator", fakeSSM{param}, stsAPI)
	if err != nil || v.Region != "eu-west-1" || v.cfg.Region != "eu-west-1" || v.uri("sb-1") != "runs-on://eu-west-1/s/sb-1" {
		t.Fatalf("loaded %+v, %v", v, err)
	}
	_, _ = v.cfg.Credentials.Retrieve(t.Context())
	if stsAPI.input == nil || aws.ToString(stsAPI.input.RoleSessionName) != "roc-alice@example.com" || stsAPI.input.SourceIdentity != nil {
		t.Fatal("role session missing caller identity")
	}
	if got := callerName("arn:aws:iam::123456789012:user/team/a b" + strings.Repeat("x", 70)); len(got) != 60 || !strings.HasPrefix(got, "a-b") {
		t.Fatal(got)
	}
	if _, err := loadV4Stack(context.Background(), cfg, "s", "sandboxes", fakeSSM{param}, stsAPI); err == nil {
		t.Fatal("a missing role was assumed")
	}
	// A stack from before the config role says so.
	if _, err := loadV4Stack(context.Background(), cfg, "s", "config", fakeSSM{param}, stsAPI); err == nil {
		t.Fatal("a missing config role was assumed")
	}
	withConfig := strings.Replace(param, `"sandboxes":""`, `"sandboxes":"","config":"`+cfgARN+`"`, 1)
	if v, err := loadV4Stack(context.Background(), cfg, "s", "config", fakeSSM{withConfig}, stsAPI); err != nil || !v.assumed {
		t.Fatalf("--role config: %v", err)
	}
	// And one from before the logs role.
	if _, err := loadV4Stack(context.Background(), cfg, "s", "logs", fakeSSM{param}, stsAPI); err == nil || !strings.Contains(err.Error(), "older than this role") {
		t.Fatalf("a missing logs role: %v", err)
	}
	withLogs := strings.Replace(param, `"sandboxes":""`, `"sandboxes":"","logs":"`+logsARN+`"`, 1)
	stsAPI.input = nil
	v, err = loadV4Stack(context.Background(), cfg, "s", "logs", fakeSSM{withLogs}, stsAPI)
	if err != nil || !v.assumed {
		t.Fatalf("--role logs: %v", err)
	}
	_, _ = v.cfg.Credentials.Retrieve(t.Context())
	if stsAPI.input == nil || aws.ToString(stsAPI.input.RoleArn) != logsARN {
		t.Fatalf("--role logs assumed %v", stsAPI.input)
	}
	if _, err := loadV4Stack(context.Background(), cfg, "s", "viewer", fakeSSM{withLogs}, stsAPI); err == nil || !strings.Contains(err.Error(), "config or logs") {
		t.Fatalf("an unknown role: %v", err)
	}
	// A planted cross-account role ARN is refused.
	plantedAccount := strings.Replace(param, opARN, "arn:aws:iam::999999999999:role/runs-on/s/evil", 1)
	if _, err := loadV4Stack(context.Background(), cfg, "s", "operator", fakeSSM{plantedAccount}, stsAPI); err == nil {
		t.Fatal("cross-account role ARN was accepted")
	}
	if _, err := loadV4Stack(context.Background(), cfg, "s", "admin", fakeSSM{param}, stsAPI); err == nil {
		t.Fatal("an unknown role was accepted")
	}
}

type fakeChunks struct{ keys, bodies []string }

func (f *fakeChunks) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	out := &s3.ListObjectsV2Output{}
	for _, k := range f.keys {
		if strings.HasPrefix(k, aws.ToString(in.Prefix)) && k > aws.ToString(in.StartAfter) {
			out.Contents = append(out.Contents, s3types.Object{Key: aws.String(k)})
		}
	}
	return out, nil
}

func (f *fakeChunks) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	for i, k := range f.keys {
		if k == aws.ToString(in.Key) {
			return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader([]byte(f.bodies[i])))}, nil
		}
	}
	return nil, errors.New("no such key")
}

// Lines split across chunks come out whole, each chunk is read once, and
// a chunk's time comes from its key.
func TestLineFollower(t *testing.T) {
	api := &fakeChunks{
		keys:   []string{"logs/R:i-1/output/00000000-1000.log", "logs/R:i-1/output/00000001-2000.log"},
		bodies: []string{"one\ntw", "o\nthree"},
	}
	f := &lineFollower{chunkFollower: &chunkFollower{api: api, bucket: "b", prefix: "logs/R:i-1/output/"}, source: "output"}
	got, err := f.lines(context.Background(), false)
	if err != nil || len(got) != 2 || got[0].line != "one" || got[1].line != "two" || !got[0].at.Equal(time.UnixMilli(1000)) {
		t.Fatalf("first pass = %+v, %v", got, err)
	}
	api.keys = append(api.keys, "logs/R:i-1/output/00000002-3000.log")
	api.bodies = append(api.bodies, "\nfour")
	got, _ = f.lines(context.Background(), true)
	if len(got) != 2 || got[0].line != "three" || got[1].line != "four" || !got[1].at.Equal(time.UnixMilli(3000)) {
		t.Fatalf("second pass = %+v", got)
	}
}

// roc logs --full reads a host guest's lines from its host's stream, and
// only the lines that name that guest: never the rest of the host's log,
// nor a stream for an EC2 sandbox. A host guest has no EC2 console.
func TestHostLogsOnlyTheJobsGuest(t *testing.T) {
	var res resolution
	if err := json.Unmarshal([]byte(`{"sandboxes": [
		{"id": "a", "state": "ended", "instance": {"id": "host-0123456789abcdef.0a"}, "logs": {"prefix": "logs/a/", "group": "/runs-on/st/sandboxes"}},
		{"id": "b", "state": "ended", "instance": {"id": "i-0abc"}, "logs": {"prefix": "logs/b/", "group": "/runs-on/st/sandboxes"}}]}`), &res); err != nil {
		t.Fatal(err)
	}
	cwl := &mockCloudWatchLogsClient{events: []cwltypes.FilteredLogEvent{{
		EventId: aws.String("1"), Timestamp: aws.Int64(1000), Message: aws.String(`{"guest":"host-0123456789abcdef.0a","message":"guest started"}` + "\n"),
	}}}
	s := &v4LogSession{v: &v4Stack{}, cwl: cwl, hostLines: true, errOut: io.Discard,
		followers: map[string]*lineFollower{}, seen: map[string]bool{}, agents: map[string][]string{}, guests: map[hostStream][]string{}, warned: map[string]bool{}}
	s.track(&res)
	got := s.hostLogs(context.Background())
	if len(cwl.inputs) != 1 {
		t.Fatalf("%d host log reads, want 1", len(cwl.inputs))
	}
	in := cwl.inputs[0]
	if aws.ToString(in.LogGroupName) != "/runs-on/st/sandboxes" || !reflect.DeepEqual(in.LogStreamNames, []string{"0123456789abcdef/hostd"}) ||
		aws.ToString(in.FilterPattern) != `{ ($.guest = "host-0123456789abcdef.0a") }` {
		t.Fatalf("read %s %v %q", aws.ToString(in.LogGroupName), in.LogStreamNames, aws.ToString(in.FilterPattern))
	}
	if len(got) != 1 || got[0].source != "host" || !strings.Contains(got[0].line, "guest started") {
		t.Fatalf("events %+v", got)
	}
	var errOut bytes.Buffer
	s.ec2, s.errOut, res.Sandboxes = panicEC2Console{}, &errOut, res.Sandboxes[:1]
	if events := s.consoleOutput(context.Background(), &res); len(events) != 0 || errOut.Len() != 0 {
		t.Fatalf("a host guest's console: %+v, %q", events, errOut.String())
	}
}

// CloudWatch refuses a filter pattern over 1024 characters: a session's
// many sandboxes are read in several calls.
func TestControllerLinesOfManySandboxes(t *testing.T) {
	cwl := &mockCloudWatchLogsClient{}
	s := &v4LogSession{v: &v4Stack{ControllerLogs: "/runs-on/st/controller"}, cwl: cwl, errOut: io.Discard, seen: map[string]bool{}, warned: map[string]bool{}}
	for i := range 25 {
		s.ids = append(s.ids, fmt.Sprintf("sb-01jbx4k2m9r7t%03d", i))
	}
	s.controller(context.Background())
	read := map[string]bool{}
	for _, in := range cwl.inputs {
		if p := aws.ToString(in.FilterPattern); len(p) > 1024 {
			t.Fatalf("a filter pattern of %d characters", len(p))
		}
		for _, id := range s.ids {
			if strings.Contains(aws.ToString(in.FilterPattern), id) {
				read[id] = true
			}
		}
	}
	if len(read) != len(s.ids) {
		t.Fatalf("read the lines of %d sandboxes, want %d", len(read), len(s.ids))
	}
}

func TestRemotePath(t *testing.T) {
	for _, tc := range []struct {
		in       string
		id, path string
		ok       bool
	}{
		{"runs-on://us-east-1/s/rq-01jbx4q8zv3m2kfh:/tmp/a b", "rq-01jbx4q8zv3m2kfh", "/tmp/a b", true},
		{"sb-01jbx4k2m9r7tq3a:C:\\out.txt", "sb-01jbx4k2m9r7tq3a", "C:\\out.txt", true},
		{"./local.txt", "", "", false},
		{"C:\\local.txt", "", "", false},
		{"sb-01jbx4k2m9r7tq3a:", "", "", false},
	} {
		ref, p, ok := remotePath(tc.in)
		if ok != tc.ok || ok && (ref.ID != tc.id || p != tc.path) {
			t.Errorf("remotePath(%q) = %+v, %q, %v", tc.in, ref, p, ok)
		}
	}
}

// The line Run Command runs hands runs-on-sandboxd its arguments intact.
func TestSandboxdCommand(t *testing.T) {
	_, line := sandboxdCommand(false, "get", "https://b/k?X-Amz-Signature=a&b=c", "/tmp/it's")
	if line != `/usr/local/bin/runs-on-sandboxd get 'https://b/k?X-Amz-Signature=a&b=c' '/tmp/it'"'"'s'` {
		t.Errorf("linux: %s", line)
	}
	doc, line := sandboxdCommand(true, "put", `C:\it's`, "u")
	if doc != "AWS-RunPowerShellScript" || line != `& 'C:\runs-on\runs-on-sandboxd.exe' 'put' 'C:\it''s' 'u'; exit $LASTEXITCODE` {
		t.Errorf("windows: %s %s", doc, line)
	}
}

// running picks a request's or job's live try, a session's newest sandbox,
// and tells a sandbox still
// to come (which --watch waits for) from one that is gone.
func TestRunning(t *testing.T) {
	for _, tc := range []struct {
		name, res, want string
		waits           bool
	}{
		{name: "job not picked up", res: `{}`, waits: true},
		{name: "request queued", res: `{"request":{"status":"queued"}}`, waits: true},
		{name: "launching", res: `{"sandboxes":[{"id":"sb-1","state":"launching"}]}`, waits: true},
		{name: "retried", res: `{"sandboxes":[{"id":"sb-1","state":"ended","instance":{"id":"i-1"}},{"id":"sb-2","state":"running","instance":{"id":"i-2"}}]}`, want: "sb-2"},
		{name: "ended", res: `{"request":{"status":"succeeded"},"sandboxes":[{"id":"sb-1","state":"ended","instance":{"id":"i-1"}}]}`},
		{name: "job swapped to another runner", res: `{"sandboxes":[{"id":"sb-1","state":"busy","instance":{"id":"i-1"}},{"id":"sb-2","state":"busy","instance":{"id":"i-2"}}]}`, want: "sb-2"},
	} {
		var res resolution
		if err := json.Unmarshal([]byte(tc.res), &res); err != nil {
			t.Fatal(err)
		}
		sb, err := running(&res, "x")
		got := ""
		if sb != nil {
			got = sb.ID
		}
		if got != tc.want || errors.Is(err, errNoInstance) != tc.waits || (got == "") == (err == nil) {
			t.Errorf("%s: running = %q, %v", tc.name, got, err)
		}
	}
}

type fakeAlarms []cwtypes.MetricAlarm

func (f fakeAlarms) DescribeAlarms(context.Context, *cloudwatch.DescribeAlarmsInput, ...func(*cloudwatch.Options)) (*cloudwatch.DescribeAlarmsOutput, error) {
	return &cloudwatch.DescribeAlarmsOutput{MetricAlarms: f}, nil
}

func TestCheckAlarms(t *testing.T) {
	alarm := func(name string, state cwtypes.StateValue) cwtypes.MetricAlarm {
		return cwtypes.MetricAlarm{AlarmName: aws.String("s-" + name), StateValue: state}
	}
	for _, tc := range []struct {
		alarms     fakeAlarms
		status, in string
		wantFail   bool
	}{
		{fakeAlarms{alarm("a", cwtypes.StateValueOk), alarm("b", cwtypes.StateValueInsufficientData)}, doctorCheckPass, "2 alarms OK", false},
		{fakeAlarms{alarm("a", cwtypes.StateValueOk), alarm("z", cwtypes.StateValueAlarm), alarm("b", cwtypes.StateValueAlarm)}, doctorCheckFail, "2 of 3 firing: b, z", true},
		{nil, doctorCheckWarn, "CloudWatchAlarms=false", false}, // CloudWatchAlarms=false or no alarms
	} {
		d := &StackDoctor{cfg: aws.Config{Region: "r"}, result: &DoctorResult{}, out: io.Discard}
		d.checkAlarms(context.Background(), tc.alarms, "s")
		if len(d.result.Checks) != 1 {
			t.Fatalf("%v: got %d checks, want 1", tc.alarms, len(d.result.Checks))
		}
		if c := d.result.Checks[0]; c.Status != tc.status || !strings.Contains(c.Result, tc.in) {
			t.Errorf("%v: %+v", tc.alarms, c)
		}
		if err := d.result.failedChecksError(); (err != nil) != tc.wantFail {
			t.Errorf("%v: failedChecksError() = %v, wantFail=%v", tc.alarms, err, tc.wantFail)
		}
	}
}

func TestResolveHost(t *testing.T) {
	st := hostStatus{Hosts: []hostView{{ID: "aaaaaaaaaaaaaaaa", Name: "mini-1"}, {ID: "bbbbbbbbbbbbbbbb", Name: "twin"}, {ID: "cccccccccccccccc", Name: "twin"}}}
	for _, tc := range []struct{ arg, want string }{
		{"mini-1", "aaaaaaaaaaaaaaaa"},
		{"bbbbbbbbbbbbbbbb", "bbbbbbbbbbbbbbbb"},
		{"dddddddddddddddd", "dddddddddddddddd"}, // an invitation not used yet
		{"twin", ""},                             // ambiguous: the id is needed
		{"nope", ""},
	} {
		if got, _, err := resolveHost(st, tc.arg); got != tc.want || (err == nil) != (tc.want != "") {
			t.Errorf("%s: %q, %v; want %q", tc.arg, got, err, tc.want)
		}
	}
}

func TestFlattenedAPIRequestAndErrorCode(t *testing.T) {
	raw := `{
		"id": "rq-01j9k8m2n4p6q8r0",
		"sandbox_id": "sb-01j9k8m2v9x1z3b5",
		"uri": "runs-on://eu-west-1/runs-on-v4-prod/rq-01j9k8m2n4p6q8r0",
		"status": "running",
		"fleet": "devbox",
		"flex": null,
		"command": "make test",
		"env": ["CI"],
		"ttl": "45m",
		"expires_at": "2026-12-03T17:25:02Z",
		"exit_code": null,
		"error": null,
		"failures": 0,
		"instance": {"backend": "ec2", "id": "i-0abc123", "type": "c8g.2xlarge", "lifecycle": "on-demand", "zone": "eu-west-1a"},
		"logs": {"bucket": "bkt", "prefix": "logs/api/AROA:i-0abc123/", "group": "/runs-on/prod/sandboxes/api"},
		"owner": "arn:aws:sts::123:assumed-role/dev",
		"created_at": "2026-12-03T16:40:00Z",
		"started_at": "2026-12-03T16:40:02Z",
		"ended_at": null,
		"updated_at": "2026-12-03T16:40:02Z"
	}`
	var r apiRequest
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		t.Fatalf("unmarshal flattened apiRequest: %v", err)
	}
	v := &v4Stack{Region: "eu-west-1", Name: "runs-on-v4-prod"}
	sb := r.toSandboxView(v)
	if sb == nil || sb.ID != "sb-01j9k8m2v9x1z3b5" || sb.URI != "runs-on://eu-west-1/runs-on-v4-prod/sb-01j9k8m2v9x1z3b5" || sb.State != "busy" {
		t.Fatalf("toSandboxView = %+v", sb)
	}
	if r.Logs == nil || r.Logs.Prefix != "logs/api/AROA:i-0abc123/" {
		t.Fatalf("Logs = %+v", r.Logs)
	}
	if r.Instance.summary() != "c8g.2xlarge on-demand" {
		t.Fatalf("inst summary = %q", r.Instance.summary())
	}
	var out bytes.Buffer
	printInfo(&out, &resolution{Request: &r, Sandboxes: []sandboxView{*sb}})
	for _, want := range []string{"Fleet", "devbox", "Expires", "c8g.2xlarge"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("printInfo lacks %q:\n%s", want, out.String())
		}
	}
	ae := &apiError{Status: 400, Code: "ttl_exceeded", Message: "too long"}
	if got := ae.Error(); got != "sandbox API: 400 ttl_exceeded: too long" {
		t.Errorf("apiError.Error() = %q", got)
	}
}

// roc stack fleets ls says, for every fleet that is not simply ready/listening,
// what its work waits for, and renders flex rules cleanly.
func TestPrintFleetsSaysWhatAFleetWaitsFor(t *testing.T) {
	var res resolution
	if err := json.Unmarshal([]byte(`{"at": "`+time.Now().UTC().Format(time.RFC3339)+`", "fleets": [
		{"id": "scaleset:1/linux", "product": "github", "name": "linux", "target": "acme", "state": "listening", "backend": "byoc/m4-studio", "runner": "mac-m4", "max_concurrency": 10, "max_ttl": "6h", "default_ttl": "6h", "counts": {"live": 7, "warm": 2, "queued": 3},
		 "waiting": {"reason": "hosts_full", "held": 3}},
		{"id": "api-fleet:python", "product": "sandbox", "name": "python", "state": "ready", "backend": "lambda", "runner": "python-micro", "max_concurrency": 30, "max_ttl": "15m", "default_ttl": "15m", "counts": {"live": 4, "warm": 3, "queued": 0}, "error": null},
		{"id": "scaleset:1/gpu", "product": "github", "name": "gpu", "target": "acme", "state": "failing", "backend": "ec2", "runner": "gpu-runner", "error": "runner group \"gpu\": 403"},
		{"id": "scaleset:1/typo", "product": "github", "name": "typo", "target": "acme", "state": "broken", "backend": "ec2", "runner": "nope", "error": "runner \"nope\" is not defined"},
		{"id": "scaleset:1/old", "product": "github", "name": "old", "target": "acme", "state": "retired", "deleted_at": "2026-11-17T12:00:00Z"}],
		"flex": {"sandbox": {"allow": {"ec2": ["*.large"], "lambda": ["*"]}, "max_concurrency": 20, "max_ttl": "12h", "default_ttl": "1h", "counts": {"live": 2, "queued": 0}}}}`), &res); err != nil {
		t.Fatal(err)
	}
	var out, notes bytes.Buffer
	if err := printFleets(&out, &notes, res.At, res.Fleets, res.Flex, true); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"byoc/m4-studio", "python-micro", "failing", "FLEX", "*.large", "12h"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the table lacks %q:\n%s", want, out.String())
		}
	}
	for _, want := range []string{
		"github/acme/linux: every enrolled BYOC host that fits is busy, or not on the stack's release yet (roc stack byoc ls); 3 launches held",
		`github/acme/gpu: failing: runner group "gpu": 403`,
		`github/acme/typo: broken: runner "nope" is not defined`,
		"github/acme/old: retired; scale set deleted on Nov 17",
	} {
		if !strings.Contains(notes.String(), want) {
			t.Errorf("the notes lack %q:\n%s", want, notes.String())
		}
	}
	if strings.Contains(notes.String(), "sandbox/python") {
		t.Errorf("a ready fleet waiting for nothing was noted:\n%s", notes.String())
	}
	var emptyOut, emptyNotes bytes.Buffer
	if err := printFleets(&emptyOut, &emptyNotes, nil, nil, map[string]*flexView{"sandbox": nil}, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(emptyNotes.String(), "No fleets or flex mode configured") {
		t.Errorf("empty fleets + nil flex entry should report empty message, got stdout=%q stderr=%q", emptyOut.String(), emptyNotes.String())
	}
}

// --no-assume-role keeps the caller's credentials, also where a command
// takes the operator role by itself, and does not go with a named role.
func TestRoleOf(t *testing.T) {
	for _, tt := range []struct {
		args     []string
		byItself bool // the command defaults to the operator role
		want     string
		fails    bool
	}{
		{args: nil, want: ""},
		{args: nil, byItself: true, want: "operator"},
		{args: []string{"--role", "config"}, byItself: true, want: "config"},
		{args: []string{"--no-assume-role"}, byItself: true, want: ""},
		{args: []string{"--no-assume-role"}, want: ""},
		{args: []string{"--no-assume-role", "--role", "operator"}, fails: true},
	} {
		cmd := &cobra.Command{}
		cmd.Flags().String("role", "", "")
		cmd.Flags().Bool("no-assume-role", false, "")
		if err := cmd.ParseFlags(tt.args); err != nil {
			t.Fatal(err)
		}
		if f := cmd.Flag("role"); tt.byItself && !f.Changed { // as operatorStack
			_ = f.Value.Set("operator")
		}
		got, err := roleOf(cmd)
		if (err != nil) != tt.fails || got != tt.want {
			t.Errorf("%v (by itself %v): %q, %v; want %q", tt.args, tt.byItself, got, err, tt.want)
		}
	}
}

// Decision 2A: S3 agent/ chunks are read first (skipping CloudWatch); when S3
// has no agent/ objects, roc logs falls back to CloudWatch <instance>/agent.
func TestV4AgentLogsS3PrimaryAndCWFallback(t *testing.T) {
	res := &resolution{Sandboxes: []sandboxView{
		{
			ID: "sb-1", State: "ended",
			Instance: &instanceView{ID: "i-1"},
			Logs:     &logLocation{Bucket: "b", Prefix: "logs/R:i-1/", Group: "/runs-on/s/sandboxes"},
		},
	}}

	t.Run("reads S3 agent chunks without calling CloudWatch", func(t *testing.T) {
		s3api := &fakeChunks{
			keys:   []string{"logs/R:i-1/agent/00000000-1000.log"},
			bodies: []string{`{"time":"2026-11-27T00:00:01Z","message":"from s3"}` + "\n"},
		}
		cwl := &mockCloudWatchLogsClient{events: []cwltypes.FilteredLogEvent{{
			EventId: aws.String("cw-1"), Timestamp: aws.Int64(2000), Message: aws.String("from cw"),
		}}}
		sess := &v4LogSession{
			v: &v4Stack{Name: "s", Bucket: "b"}, s3: s3api, cwl: cwl, errOut: io.Discard,
			followers: map[string]*lineFollower{}, seen: map[string]bool{}, agents: map[string][]string{}, guests: map[hostStream][]string{}, warned: map[string]bool{},
		}
		sess.track(res)
		events := sess.pass(context.Background(), res, true)
		if len(cwl.inputs) != 0 {
			t.Fatalf("expected 0 CloudWatch calls when S3 agent/ chunks exist, got %d", len(cwl.inputs))
		}
		if len(events) != 1 || events[0].source != "agent" || !strings.Contains(events[0].line, "from s3") {
			t.Fatalf("events = %+v, want 1 S3 agent event", events)
		}
	})

	t.Run("falls back to CloudWatch when S3 has no agent chunks", func(t *testing.T) {
		s3api := &fakeChunks{}
		cwl := &mockCloudWatchLogsClient{events: []cwltypes.FilteredLogEvent{{
			EventId: aws.String("cw-1"), Timestamp: aws.Int64(2000), Message: aws.String("from cw"),
		}}}
		sess := &v4LogSession{
			v: &v4Stack{Name: "s", Bucket: "b"}, s3: s3api, cwl: cwl, errOut: io.Discard,
			followers: map[string]*lineFollower{}, seen: map[string]bool{}, agents: map[string][]string{}, guests: map[hostStream][]string{}, warned: map[string]bool{},
		}
		sess.track(res)
		events := sess.pass(context.Background(), res, true)
		if len(cwl.inputs) != 1 || !reflect.DeepEqual(cwl.inputs[0].LogStreamNames, []string{"i-1/agent"}) {
			t.Fatalf("CloudWatch inputs = %+v, want 1 fallback call for i-1/agent", cwl.inputs)
		}
		if len(events) != 1 || events[0].source != "agent" || events[0].line != "from cw" {
			t.Fatalf("events = %+v, want 1 CW fallback agent event", events)
		}
	})
}

type panicEC2Console struct{}

func (panicEC2Console) GetConsoleOutput(context.Context, *ec2.GetConsoleOutputInput, ...func(*ec2.Options)) (*ec2.GetConsoleOutputOutput, error) {
	panic("GetConsoleOutput must not be called for microvm-* or a host guest")
}

type deniedEC2Console struct{}

func (deniedEC2Console) GetConsoleOutput(context.Context, *ec2.GetConsoleOutputInput, ...func(*ec2.Options)) (*ec2.GetConsoleOutputOutput, error) {
	return nil, &smithy.GenericAPIError{Code: "UnauthorizedOperation", Message: "Encoded authorization failure message: xyz"}
}

func TestConsoleOfAGoneInstance(t *testing.T) {
	for state, wantRaw := range map[string]bool{"ended": false, "running": true} {
		var res resolution
		if err := json.Unmarshal([]byte(`{"sandboxes":[{"id":"sb-1","state":"`+state+`","instance":{"id":"i-1"}}]}`), &res); err != nil {
			t.Fatal(err)
		}
		var errOut bytes.Buffer
		sess := &v4LogSession{ec2: deniedEC2Console{}, errOut: &errOut, warned: map[string]bool{}}
		sess.consoleOutput(context.Background(), &res)
		if strings.Contains(errOut.String(), "Encoded authorization") != wantRaw {
			t.Errorf("%s: console warning = %q, want the AWS error: %v", state, errOut.String(), wantRaw)
		}
	}
}

func TestMicrovmConsoleAndSSMRefusedFast(t *testing.T) {
	var res resolution
	if err := json.Unmarshal([]byte(`{"sandboxes":[{"id":"sb-1","uri":"runs-on://us-east-1/st/sb-1","state":"running","instance":{"id":"microvm-abc123"}}]}`), &res); err != nil {
		t.Fatal(err)
	}
	var errOut bytes.Buffer
	sess := &v4LogSession{v: &v4Stack{Name: "st"}, ec2: panicEC2Console{}, errOut: &errOut, warned: map[string]bool{}}
	if events := sess.consoleOutput(context.Background(), &res); len(events) != 0 {
		t.Fatalf("consoleOutput = %+v, want none", events)
	}
	if !strings.Contains(errOut.String(), "/runs-on/st/sandboxes/microvms") {
		t.Fatalf("console warning = %q, want microvms log group hint", errOut.String())
	}

	v := &v4Stack{Name: "st"}
	_, err := v.online(context.Background(), &res, "sb-1")
	if err == nil || !strings.Contains(err.Error(), "Lambda MicroVMs do not support Session Manager (SSM)") {
		t.Fatalf("online(microvm) = %v, want SSM unsupported error", err)
	}
	if errors.Is(err, errNoInstance) {
		t.Fatalf("online(microvm) must not wrap errNoInstance")
	}
}

type paginatedChunks struct {
	calls int
}

func (p *paginatedChunks) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	p.calls++
	if p.calls > 3 {
		return nil, errors.New("infinite pagination loop")
	}
	if aws.ToString(in.ContinuationToken) == "" {
		// Page 1 has only a non-.log marker and is truncated.
		return &s3.ListObjectsV2Output{
			Contents:              []s3types.Object{{Key: aws.String("logs/x/exec/1/exit")}},
			IsTruncated:           aws.Bool(true),
			NextContinuationToken: aws.String("tok-2"),
		}, nil
	}
	if aws.ToString(in.StartAfter) != "" {
		return nil, errors.New("StartAfter should not be sent with ContinuationToken")
	}
	return &s3.ListObjectsV2Output{
		Contents: []s3types.Object{{Key: aws.String("logs/x/exec/1/00000000-1000.log")}},
	}, nil
}

func (p *paginatedChunks) GetObject(_ context.Context, _ *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	return &s3.GetObjectOutput{Body: io.NopCloser(strings.NewReader("ok\n"))}, nil
}

func TestChunkFollowerPaginatesWithContinuationToken(t *testing.T) {
	p := &paginatedChunks{}
	f := &chunkFollower{api: p, bucket: "b", prefix: "logs/x/exec/1/"}
	chunks, err := f.next(context.Background())
	if err != nil {
		t.Fatalf("next() err = %v", err)
	}
	if p.calls != 2 || len(chunks) != 1 || string(chunks[0].data) != "ok\n" {
		t.Fatalf("calls=%d chunks=%+v", p.calls, chunks)
	}
}

func TestRequestOfResolution(t *testing.T) {
	for _, tc := range []struct {
		name    string
		res     *resolution
		wantID  string
		wantErr string
	}{
		{name: "empty sandboxes does not panic", res: &resolution{}, wantErr: "no sandbox record returned"},
		{name: "api request", res: &resolution{Sandboxes: []sandboxView{{Binding: json.RawMessage(`{"external_id":"api:rq-01jbx4q8zv3m2kfh"}`)}}}, wantID: "rq-01jbx4q8zv3m2kfh"},
		{name: "github job", res: &resolution{Sandboxes: []sandboxView{{Binding: json.RawMessage(`{"repo":"o/r","job_id":42}`)}}}, wantErr: "GitHub job"},
		{name: "claude code session", res: &resolution{Sandboxes: []sandboxView{{Binding: json.RawMessage(`{"external_id":"claude-code:session_01"}`)}}}, wantErr: "bound to claude-code:session_01"},
		{name: "unbound standby", res: &resolution{Sandboxes: []sandboxView{{Group: "scaleset:1/p", State: "ready"}}}, wantErr: "not bound to a sandbox API request (group scaleset:1/p, state ready)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := requestOfResolution("sb-1", tc.res)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || got != tc.wantID {
				t.Fatalf("got %q, %v; want %q", got, err, tc.wantID)
			}
		})
	}
}

func TestImageCmdValidationAndInfo(t *testing.T) {
	if err := validateImageArg("built-in", false); err == nil {
		t.Error("expected built-in to be rejected for build/rm")
	}
	if err := validateImageArg("built-in", true); err != nil {
		t.Errorf("expected built-in to be allowed for info: %v", err)
	}
	if err := validateImageArg("../escape", true); err == nil {
		t.Error("expected path traversal image name to be rejected")
	}

	var builtin imageView
	if err := json.Unmarshal([]byte(`{"name":"built-in","builtin":true,"status":"queued","sizes":[],"updated_at":""}`), &builtin); err != nil {
		t.Fatalf("unmarshal unbuilt built-in image: %v", err)
	}
	var out bytes.Buffer
	printImageInfo(&out, "st", "bkt", builtin)
	if !strings.Contains(out.String(), "Label:    backend=lambda/size=2gb\n") || strings.Contains(out.String(), "Updated:") {
		t.Fatalf("unexpected built-in info:\n%s", out.String())
	}

	now := time.Now().Add(-2 * time.Hour)
	named := imageView{Name: "py", Status: "ready", Source: "microvm/sources/py/abc.zip", UpdatedAt: optionalTime{&now}, Owner: "arn:aws:sts::123:assumed-role/op/roc"}
	out.Reset()
	printImageInfo(&out, "st", "bkt", named)
	if !strings.Contains(out.String(), "Label:    backend=lambda/size=2gb/image=py\n") || !strings.Contains(out.String(), "Updated:  2h ago by roc\n") {
		t.Fatalf("unexpected named info:\n%s", out.String())
	}
}

type fakeHostsS3 struct {
	statusJSON []byte
	statusErr  error
	puts       map[string]string
	onPut      func(key, body string)
}

func (f *fakeHostsS3) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	if aws.ToString(in.Key) == hostStatusKey {
		if f.statusErr != nil {
			return nil, f.statusErr
		}
		return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(f.statusJSON))}, nil
	}
	return nil, errors.New("unexpected get " + aws.ToString(in.Key))
}

func (f *fakeHostsS3) PutObject(_ context.Context, in *s3.PutObjectInput, _ ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	b, _ := io.ReadAll(in.Body)
	if f.puts == nil {
		f.puts = map[string]string{}
	}
	k := aws.ToString(in.Key)
	f.puts[k] = string(b)
	if f.onPut != nil {
		f.onPut(k, string(b))
	}
	return &s3.PutObjectOutput{}, nil
}

func TestSendHostOrderUnclaimedAndASGLeaving(t *testing.T) {
	t.Run("rm unclaimed invitation succeeds without waiting on status.json", func(t *testing.T) {
		stale, _ := json.Marshal(hostStatus{At: time.Now().Add(-10 * time.Minute), Hosts: []hostView{}})
		api := &fakeHostsS3{statusJSON: stale}
		var out bytes.Buffer
		err := sendHostOrder(context.Background(), api, "bkt", "st", "0123456789abcdef", "revoke",
			func(st hostStatus, id string) bool { _, ok := hostIn(st, id); return !ok },
			func(string) error { return nil }, time.Millisecond, 50*time.Millisecond, &out)
		if err != nil {
			t.Fatalf("rm unclaimed err = %v", err)
		}
		if api.puts["hosts/0123456789abcdef/control.json"] != `{"op":"revoke"}` {
			t.Fatalf("control.json = %q", api.puts["hosts/0123456789abcdef/control.json"])
		}
	})

	t.Run("a degraded status confirms no removal and refuses other orders", func(t *testing.T) {
		degraded, _ := json.Marshal(hostStatus{At: time.Now(), Hosts: []hostView{}, Error: "hosts CA: kms unavailable"})
		api := &fakeHostsS3{statusJSON: degraded}
		var out bytes.Buffer
		err := sendHostOrder(context.Background(), api, "bkt", "st", "0123456789abcdef", "revoke",
			func(st hostStatus, id string) bool { _, ok := hostIn(st, id); return !ok },
			func(string) error { return nil }, time.Millisecond, 20*time.Millisecond, &out)
		if err == nil || strings.Contains(out.String(), "removed") {
			t.Fatalf("rm while degraded = %v, out %q; want the order sent, not confirmed", err, out.String())
		}
		if api.puts["hosts/0123456789abcdef/control.json"] != `{"op":"revoke"}` {
			t.Fatalf("control.json = %q", api.puts["hosts/0123456789abcdef/control.json"])
		}
		api.puts = nil
		err = sendHostOrder(context.Background(), api, "bkt", "st", "0123456789abcdef", "drain",
			func(hostStatus, string) bool { return true }, func(string) error { return nil }, time.Millisecond, 20*time.Millisecond, &out)
		if err == nil || !strings.Contains(err.Error(), "degraded") || len(api.puts) != 0 {
			t.Fatalf("drain while degraded = %v (puts %v), want a degraded error and no order", err, api.puts)
		}
	})

	t.Run("resume on ASG-leaving host fails immediately without writing control.json", func(t *testing.T) {
		leaving, _ := json.Marshal(hostStatus{
			At:    time.Now(),
			Hosts: []hostView{{ID: "0123456789abcdef", Name: "asg-1", State: "draining", Draining: false}},
		})
		api := &fakeHostsS3{statusJSON: leaving}
		var out bytes.Buffer
		err := sendHostOrder(context.Background(), api, "bkt", "st", "asg-1", "resume",
			func(st hostStatus, id string) bool { h, ok := hostIn(st, id); return ok && !h.Draining },
			func(string) error { return nil }, time.Millisecond, 50*time.Millisecond, &out)
		if err == nil || !strings.Contains(err.Error(), "leaving") {
			t.Fatalf("resume on ASG-leaving host err = %v, want leaving error", err)
		}
		if len(api.puts) != 0 {
			t.Fatalf("expected no control.json write, got %+v", api.puts)
		}
	})

	t.Run("resume on operator-drained host writes control.json and completes", func(t *testing.T) {
		drained, _ := json.Marshal(hostStatus{
			At:    time.Now(),
			Hosts: []hostView{{ID: "0123456789abcdef", Name: "mini-1", State: "draining", Draining: true}},
		})
		api := &fakeHostsS3{statusJSON: drained}
		api.onPut = func(_, _ string) {
			api.statusJSON, _ = json.Marshal(hostStatus{
				At:    time.Now(),
				Hosts: []hostView{{ID: "0123456789abcdef", Name: "mini-1", State: "ready", Draining: false}},
			})
		}
		var out bytes.Buffer
		err := sendHostOrder(context.Background(), api, "bkt", "st", "mini-1", "resume",
			func(st hostStatus, id string) bool { h, ok := hostIn(st, id); return ok && !h.Draining },
			func(string) error { return nil }, time.Millisecond, 200*time.Millisecond, &out)
		if err != nil {
			t.Fatalf("resume err = %v", err)
		}
		if !strings.Contains(out.String(), "0123456789abcdef   ready") {
			t.Fatalf("out = %q", out.String())
		}
	})
}

func TestSandboxText(t *testing.T) {
	const raw = "ok\tλ\r\x1b]52;test\a\x7f\u009b\nend"
	var out bytes.Buffer
	if n, err := (&sandboxTextWriter{Writer: &out}).Write([]byte(raw)); err != nil || n != len(raw) || out.String() != "ok\tλ]52;test\nend" {
		t.Fatal("unsafe terminal output")
	}
	out.Reset()
	w := &sandboxTextWriter{Writer: &out}
	for _, chunk := range []string{"a\xe2", "\x9c", "\x93b\xce", "\xbb"} { // ✓ and λ split across chunks
		if n, err := w.Write([]byte(chunk)); err != nil || n != len(chunk) {
			t.Fatal(n, err)
		}
	}
	if out.String() != "a✓bλ" {
		t.Fatalf("split characters: %q", out.String())
	}
	out.Reset()
	_, _ = sandboxOutput(&out).Write([]byte(raw))
	if out.String() != raw {
		t.Fatal("redirected bytes changed")
	}
	out.Reset()
	at := time.Unix(1, 0)
	e := newV4Event(at, "output", `{"message":"hello\u001b\n[controller] forged","time":"2024-01-01T00:00:00Z"}`)
	printV4Event(&out, e, "short", true)
	if !e.at.Equal(at) || strings.Contains(out.String(), "\x1b") || !strings.Contains(out.String(), "[output] [controller] forged") {
		t.Fatal("unsafe timeline")
	}
	if strings.Contains(cpFailed("file", nil, raw).Error(), "\x1b") {
		t.Fatal("unsafe copy error")
	}
	out.Reset()
	_ = finishRun(io.Discard, &out, &v4Stack{}, apiRequest{Status: "failed", Error: raw}, 0, false)
	if strings.Contains(out.String(), "\x1b") {
		t.Fatal("unsafe run error")
	}
}
