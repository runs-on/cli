package cli

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	cwtypes "github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
)

// newV4Doctor is roc stack doctor on a v4 stack, with the stack's settings
// and roc's role.
func newV4Doctor(v *v4Stack, out io.Writer) *StackDoctor {
	return &StackDoctor{
		cfg:        v.cfg,
		cwl:        cloudwatchlogs.NewFromConfig(v.cfg),
		ecs:        ecs.NewFromConfig(v.cfg),
		config:     &RunsOnConfig{StackName: v.Name, AWSConfig: v.cfg, ServiceLogGroupName: v.ControllerLogs},
		httpClient: &http.Client{Timeout: 30 * time.Second},
		result:     &DoctorResult{Timestamp: time.Now(), StackName: v.Name, Checks: []DoctorCheck{}},
		out:        out,
	}
}

// RunV4 checks a v4 stack: its controller service (one Fargate task), its
// alarms (the stack's own health signals), the resolver and the sandbox
// API, then exports the controller's log as v3's doctor does.
func (d *StackDoctor) RunV4(ctx context.Context, v *v4Stack, since time.Duration) error {
	return d.run(ctx, since, func() {
		d.checkECSService(ctx, v.Name, "controller")
		d.checkAlarms(ctx, cloudwatch.NewFromConfig(v.cfg), v.Name)
		fmt.Fprint(d.out, "Checking resolver...")
		if res, err := v.resolve(ctx, map[string]any{"list": true}); err != nil {
			d.check("Resolver answers", doctorCheckFail, v.Resolver, err)
		} else {
			d.check("Resolver answers", doctorCheckPass, fmt.Sprintf("%d live sandboxes", len(res.Sandboxes)), nil)
		}
		d.checkSandboxAPI(ctx, v)
	})
}

func (d *StackDoctor) checkSandboxAPI(ctx context.Context, v *v4Stack) {
	if v.API == "" {
		d.addCheck("Sandbox API answers", doctorCheckSkip, "Skipped - the sandbox product is off", nil)
		return
	}
	fmt.Fprint(d.out, "Checking sandbox API...")
	var mine struct {
		Sandboxes []apiRequest `json:"sandboxes"`
		Truncated bool         `json:"truncated"`
	}
	if err := v.call(ctx, "GET", "/v1/sandboxes", nil, &mine); err != nil {
		d.check("Sandbox API answers", doctorCheckFail, v.API, err)
	} else {
		d.check("Sandbox API answers", doctorCheckPass, v.API, nil)
	}
}

type alarmsAPI interface {
	DescribeAlarms(context.Context, *cloudwatch.DescribeAlarmsInput, ...func(*cloudwatch.Options)) (*cloudwatch.DescribeAlarmsOutput, error)
}

// checkAlarms fails while any of the stack's alarms (named <stack>-…) fires.
func (d *StackDoctor) checkAlarms(ctx context.Context, api alarmsAPI, stack string) {
	fmt.Fprintf(d.out, "Checking alarms (https://%s.console.aws.amazon.com/cloudwatch/home?region=%[1]s#alarmsV2:?search=%s-)...", d.cfg.Region, stack)
	var total int
	var firing []string
	pages := cloudwatch.NewDescribeAlarmsPaginator(api, &cloudwatch.DescribeAlarmsInput{
		AlarmNamePrefix: aws.String(stack + "-"),
		AlarmTypes:      []cwtypes.AlarmType{cwtypes.AlarmTypeMetricAlarm, cwtypes.AlarmTypeCompositeAlarm},
	})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			d.check("No alarm firing", doctorCheckFail, "Failed to read the alarms", err)
			return
		}
		for _, a := range page.MetricAlarms {
			total++
			if a.StateValue == cwtypes.StateValueAlarm {
				firing = append(firing, strings.TrimPrefix(aws.ToString(a.AlarmName), stack+"-"))
			}
		}
		for _, a := range page.CompositeAlarms {
			total++
			if a.StateValue == cwtypes.StateValueAlarm {
				firing = append(firing, strings.TrimPrefix(aws.ToString(a.AlarmName), stack+"-"))
			}
		}
	}
	switch {
	case total == 0:
		d.check("No alarm firing", doctorCheckWarn, "No alarms found for the stack (CloudWatchAlarms=false?)", nil)
	case len(firing) > 0:
		sort.Strings(firing)
		d.check("No alarm firing", doctorCheckFail, fmt.Sprintf("%d of %d firing: %s", len(firing), total, strings.Join(firing, ", ")), nil)
	default:
		d.check("No alarm firing", doctorCheckPass, fmt.Sprintf("%d alarms OK", total), nil)
	}
}
