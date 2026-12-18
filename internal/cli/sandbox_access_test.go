package cli

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
)

type execTransport func(*http.Request) (int, string)

func (f execTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	status, body := f(r)
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

func TestRemoteExec(t *testing.T) {
	for _, tc := range []struct {
		name      string
		viaAPI    bool
		exitAfter int
		wantErr   string
	}{
		{"exit denied", true, 1, "read command exit code"},
		{"status denied", false, 0, "GetCommandInvocation"},
		{"sandbox ended", true, 0, "without an exit code"},
		{"long command", true, 7, ""},
		{"blocked read", true, 0, "Run Command deadline"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const prefix = "logs/api/AROAFLEET:i-1/"
				var polls int
				client := &http.Client{Transport: execTransport(func(r *http.Request) (int, string) {
					switch {
					case strings.HasSuffix(r.Header.Get("X-Amz-Target"), ".SendCommand"):
						return 200, `{"Command":{"CommandId":"cmd"}}`
					case strings.HasSuffix(r.Header.Get("X-Amz-Target"), ".GetCommandInvocation"):
						if tc.viaAPI {
							t.Error("API-only caller tried to read account-wide command status")
						}
						return 400, `{"__type":"AccessDeniedException","message":"denied"}`
					case r.URL.Path == "/v1/sandboxes/rq-1":
						if tc.exitAfter == 0 {
							return 200, `{"status":"expired"}`
						}
						return 200, `{"status":"running","instance":{"id":"i-1"}}`
					case r.URL.Query().Get("list-type") == "2":
						if tc.name == "blocked read" {
							<-r.Context().Done()
							return 500, ""
						}
						polls++
						stream := r.URL.Query().Get("prefix")
						if !strings.HasPrefix(stream, prefix+"exec/") {
							t.Fatalf("unexpected prefix %q", stream)
						}
						if tc.exitAfter > 0 && polls >= tc.exitAfter {
							return 200, fmt.Sprintf("<ListBucketResult><Contents><Key>%sexit</Key></Contents></ListBucketResult>", stream)
						}
						return 200, "<ListBucketResult/>"
					case strings.HasSuffix(r.URL.Path, "/exit"):
						if polls < tc.exitAfter || tc.exitAfter == 0 {
							t.Fatal("read exit key before it appeared in the listing")
						}
						if tc.wantErr != "" {
							return 403, "<Error><Code>AccessDenied</Code></Error>"
						}
						return 200, "17"
					default:
						t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
						return 500, ""
					}
				})}
				v := &v4Stack{API: "https://api.example", http: client, cfg: aws.Config{
					Region: "us-east-1", HTTPClient: client,
					Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
						return aws.Credentials{}, nil
					}),
				}}
				sb := &liveSandbox{instance: "i-1", logs: &logLocation{Bucket: "bucket", Prefix: prefix}}
				if tc.viaAPI {
					r := apiRequest{ID: "rq-1", SandboxID: "sb-1", Logs: sb.logs}
					sb.view = *r.toSandboxView(v)
				}
				guard := 10 * time.Second
				if tc.name == "blocked read" {
					guard = 49 * time.Hour
				}
				ctx, cancel := context.WithTimeout(t.Context(), guard)
				defer cancel()
				res := v.remoteExec(ctx, sb, "true", 0, io.Discard)
				if tc.wantErr == "" {
					if res.err != nil || res.code != 17 {
						t.Fatalf("got %d, %v, want exit 17", res.code, res.err)
					}
				} else if res.err == nil || !strings.Contains(res.err.Error(), tc.wantErr) || ctx.Err() != nil {
					t.Fatalf("got %v, want %q before the deadline", res.err, tc.wantErr)
				}
			})
		})
	}
}
