package cli

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// A runner's telemetry capture: OTLP JSON lines files per signal, under the
// instance's own telemetry/{role-id}:{instance-id}/ prefix in the stack's
// cache bucket: <signal>.jsonl, plus <signal>-<time>.jsonl segments the
// collector rotated out. The agent uploads them at shutdown, once its
// collector has drained.
var telemetrySignals = []string{"traces", "logs", "metrics"}

type telemetryCaptureObject struct {
	Bucket     string // v4's log bucket; empty: the replayer's
	InstanceID string
	Signal     string // one of telemetrySignals
	Name       string // the file name
	Key        string
}

// captureSignal returns the signal of a capture file name, or "". A name
// with a path separator, which would escape the `roc logs --full` archive, is
// not a capture.
func captureSignal(name string) string {
	if strings.ContainsAny(name, `/\`) {
		return ""
	}
	for _, signal := range telemetrySignals {
		if name == signal+".jsonl" || (strings.HasPrefix(name, signal+"-") && strings.HasSuffix(name, ".jsonl")) {
			return signal
		}
	}
	return ""
}

// listTelemetryCapture lists the capture files of the given instances: by
// instance, then signal, rotated segments oldest first and the current file
// last. roleID is the runner instance role's unique ID.
func listTelemetryCapture(ctx context.Context, client metricsS3API, bucket, roleID string, instanceIDs []string) ([]telemetryCaptureObject, error) {
	var objects []telemetryCaptureObject
	listed := make(map[string]struct{}, len(instanceIDs))
	for _, instanceID := range instanceIDs {
		if _, done := listed[instanceID]; done {
			continue
		}
		listed[instanceID] = struct{}{}
		prefix := fmt.Sprintf("telemetry/%s:%s/", roleID, instanceID)
		bySignal := make(map[string][]telemetryCaptureObject)
		paginator := s3.NewListObjectsV2Paginator(client, &s3.ListObjectsV2Input{
			Bucket: aws.String(bucket),
			Prefix: aws.String(prefix),
		})
		for paginator.HasMorePages() {
			output, err := paginator.NextPage(ctx)
			if err != nil {
				return nil, err
			}
			for _, object := range output.Contents {
				key := aws.ToString(object.Key)
				name := strings.TrimPrefix(key, prefix)
				if signal := captureSignal(name); signal != "" {
					bySignal[signal] = append(bySignal[signal], telemetryCaptureObject{InstanceID: instanceID, Signal: signal, Name: name, Key: key})
				}
			}
		}
		for _, signal := range telemetrySignals {
			// Rotated names carry the rotation time, so they sort oldest first;
			// the current file goes last.
			files := bySignal[signal]
			slices.SortFunc(files, func(a, b telemetryCaptureObject) int {
				aCurrent, bCurrent := a.Name == signal+".jsonl", b.Name == signal+".jsonl"
				if aCurrent != bCurrent {
					if aCurrent {
						return 1
					}
					return -1
				}
				return strings.Compare(a.Name, b.Name)
			})
			objects = append(objects, files...)
		}
	}
	return objects, nil
}

// replayV4 replays the capture of a v4 job's or sandbox's runners: sandboxd
// uploads <signal>.jsonl under telemetry/ of each sandbox's log prefix, at
// its end.
func (r *captureReplayer) replayV4(ctx context.Context, v *v4Stack, target v4LogTarget, signals map[string]bool) error {
	sess := &v4LogSession{v: v, target: target}
	res, err := sess.resolve(ctx)
	if err != nil {
		return err
	}
	if r.s3 == nil {
		r.s3 = s3.NewFromConfig(v.cfg)
	}
	var objects []telemetryCaptureObject
	for _, sb := range res.Sandboxes {
		if sb.Logs == nil {
			continue
		}
		instance := sb.ID
		if sb.Instance != nil && sb.Instance.ID != "" {
			instance = sb.Instance.ID
		}
		bucket, prefix := cmp.Or(sb.Logs.Bucket, v.Bucket), sb.Logs.Prefix+"telemetry/"
		pages := s3.NewListObjectsV2Paginator(r.s3, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(prefix)})
		for pages.HasMorePages() {
			page, err := pages.NextPage(ctx)
			if err != nil {
				return fmt.Errorf("list telemetry capture: %w", err)
			}
			for _, o := range page.Contents {
				key := aws.ToString(o.Key)
				name := strings.TrimPrefix(key, prefix)
				if signal := captureSignal(name); signal != "" {
					objects = append(objects, telemetryCaptureObject{Bucket: bucket, InstanceID: instance, Signal: signal, Name: name, Key: key})
				}
			}
		}
	}
	return r.replayObjects(ctx, objects, signals)
}
