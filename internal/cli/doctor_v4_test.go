package cli

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
)

func TestCheckSandboxAPI(t *testing.T) {
	testCreds := credentials.NewStaticCredentialsProvider("AKIAEXAMPLE", "secret", "")

	t.Run("object response passes", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "GET" || r.URL.Path != "/v1/sandboxes" {
				t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"sandboxes":[{"id":"rq-01jbx4q8zv3m2kfh","uri":"runs-on://us-east-1/s/rq-01jbx4q8zv3m2kfh","status":"running"}],"truncated":false}`))
		}))
		defer srv.Close()

		var out bytes.Buffer
		d := &StackDoctor{result: &DoctorResult{}, out: &out}
		v := &v4Stack{
			Name:   "s",
			Region: "us-east-1",
			API:    srv.URL,
			cfg:    aws.Config{Region: "us-east-1", Credentials: testCreds},
			http:   srv.Client(),
		}
		d.checkSandboxAPI(context.Background(), v)
		if len(d.result.Checks) != 1 || d.result.Checks[0].Status != doctorCheckPass {
			t.Fatalf("checks = %+v, want 1 pass", d.result.Checks)
		}
		if err := d.result.failedChecksError(); err != nil {
			t.Fatalf("failedChecksError = %v, want nil", err)
		}
	})

	t.Run("api disabled skips", func(t *testing.T) {
		var out bytes.Buffer
		d := &StackDoctor{result: &DoctorResult{}, out: &out}
		d.checkSandboxAPI(context.Background(), &v4Stack{Name: "s"})
		if len(d.result.Checks) != 1 || d.result.Checks[0].Status != doctorCheckSkip {
			t.Fatalf("checks = %+v, want 1 skip", d.result.Checks)
		}
	})

	t.Run("server error fails", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"try again"}`))
		}))
		defer srv.Close()

		var out bytes.Buffer
		d := &StackDoctor{result: &DoctorResult{}, out: &out}
		v := &v4Stack{
			Name:   "s",
			Region: "us-east-1",
			API:    srv.URL,
			cfg:    aws.Config{Region: "us-east-1", Credentials: testCreds},
			http:   srv.Client(),
		}
		d.checkSandboxAPI(context.Background(), v)
		if len(d.result.Checks) != 1 || d.result.Checks[0].Status != doctorCheckFail {
			t.Fatalf("checks = %+v, want 1 fail", d.result.Checks)
		}
		if err := d.result.failedChecksError(); err == nil || !strings.Contains(err.Error(), "Sandbox API answers") {
			t.Fatalf("failedChecksError = %v, want Sandbox API answers failure", err)
		}
	})
}

func TestCheckAlarmsZeroWarnsWithoutFailing(t *testing.T) {
	var out bytes.Buffer
	d := &StackDoctor{cfg: aws.Config{Region: "us-east-1"}, result: &DoctorResult{}, out: &out}
	d.checkAlarms(context.Background(), fakeAlarms(nil), "s")
	if len(d.result.Checks) != 1 {
		t.Fatalf("got %d checks, want 1", len(d.result.Checks))
	}
	c := d.result.Checks[0]
	if c.Status != doctorCheckWarn || !strings.Contains(c.Result, "CloudWatchAlarms=false") {
		t.Fatalf("check = %+v, want warn mentioning CloudWatchAlarms=false", c)
	}
	if err := d.result.failedChecksError(); err != nil {
		t.Fatalf("0 alarms warning should not fail doctor: %v", err)
	}
}
