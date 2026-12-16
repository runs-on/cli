package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// v4FullManifest is manifest.json of a v4 archive.
type v4FullManifest struct {
	StackName string              `json:"stack_name"`
	Region    string              `json:"region"`
	Target    string              `json:"target"`
	Sandboxes []string            `json:"sandboxes"`
	Exported  time.Time           `json:"exported"`
	Errors    []fullArtifactError `json:"errors"`
}

// full writes roc logs --full for a v4 target: the timeline roc logs
// prints (console output included, and a host guest's lines of its host's
// runs-on-hostd), the resolver's records, and every chunk each sandbox
// shipped, as stored.
func (s *v4LogSession) full(ctx context.Context) (string, error) {
	res, err := s.resolve(ctx)
	if err != nil {
		return "", err
	}
	if len(res.Sandboxes) == 0 && res.Request == nil {
		return "", fmt.Errorf("%s has no sandbox yet", s.target.label)
	}
	s.console, s.hostLines = true, true
	s.track(res)
	var timeline bytes.Buffer
	for _, e := range s.pass(ctx, res, true) {
		printV4Event(&timeline, e, "long", true)
	}

	zipPath := fmt.Sprintf("roc-logs-%s-%s.zip", s.target.id, time.Now().Format("2006-01-02-15-04-05"))
	archive, err := newArchiveWriter(zipPath)
	if err != nil {
		return "", fmt.Errorf("create full log archive: %w", err)
	}
	defer archive.Close()

	m := v4FullManifest{StackName: s.v.Name, Region: s.v.Region, Target: s.target.label, Exported: time.Now().UTC(), Errors: []fullArtifactError{}}
	failed := func(p string, err error) {
		m.Errors = append(m.Errors, fullArtifactError{Path: p, Error: err.Error()})
	}
	if err := archive.writeBytes("timeline.log", timeline.Bytes()); err != nil {
		failed("timeline.log", err)
	}
	if raw, err := json.MarshalIndent(res, "", "  "); err != nil || archive.writeBytes("diagnostics/resolver.json", append(raw, '\n')) != nil {
		failed("diagnostics/resolver.json", fmt.Errorf("not written: %v", err))
	}
	for _, sb := range res.Sandboxes {
		m.Sandboxes = append(m.Sandboxes, sb.ID)
		if sb.Logs == nil || sb.Logs.Prefix == "" {
			continue
		}
		dir := path.Join("sandboxes", sb.ID)
		if err := s.copyChunks(ctx, archive, sb.Logs, dir); err != nil {
			failed(dir, err)
		}
	}
	if err := archive.writeJSON("manifest.json", m); err != nil {
		return zipPath, fmt.Errorf("write manifest.json: %w", err)
	}
	if err := archive.Close(); err != nil {
		return zipPath, fmt.Errorf("finalize full log archive: %w", err)
	}
	if len(m.Errors) > 0 {
		return zipPath, fmt.Errorf("%d parts could not be exported: see manifest.json", len(m.Errors))
	}
	return zipPath, nil
}

// copyChunks writes every object under a sandbox's log prefix to dir, at
// its path below the prefix (agent/…, output/…, exec/<id>/…).
func (s *v4LogSession) copyChunks(ctx context.Context, archive *archiveWriter, loc *logLocation, dir string) error {
	bucket := loc.Bucket
	if bucket == "" {
		bucket = s.v.Bucket
	}
	pages := s3.NewListObjectsV2Paginator(s.s3, &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(loc.Prefix)})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return err
		}
		for _, o := range page.Contents {
			key := aws.ToString(o.Key)
			obj, err := s.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
			if err != nil {
				return fmt.Errorf("%s: %w", key, err)
			}
			err = archive.writeReader(path.Join(dir, strings.TrimPrefix(key, loc.Prefix)), obj.Body)
			_ = obj.Body.Close()
			if err != nil {
				return err
			}
		}
	}
	return nil
}
