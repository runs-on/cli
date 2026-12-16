package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/spf13/cobra"
)

func testV4Stack(apiURL string, s3Client *http.Client) *v4Stack {
	cfg := aws.Config{
		Region: "us-east-1",
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: "AKIAFAKE", SecretAccessKey: "secret"}, nil
		}),
	}
	if s3Client != nil {
		cfg.HTTPClient = s3Client
	}
	return &v4Stack{
		Name:   "runs-on-v4-test",
		Region: "us-east-1",
		Bucket: "test-bucket",
		API:    apiURL,
		cfg:    cfg,
		http:   &http.Client{Timeout: 45 * time.Second},
	}
}

func TestLoadV4StackHTTPTimeout(t *testing.T) {
	cfg := aws.Config{Region: "us-east-1", Credentials: aws.AnonymousCredentials{}}
	param := `{"product":"v4","region":"us-east-1","api":"https://api.example/"}`
	v, err := loadV4Stack(context.Background(), cfg, "s", "", fakeSSM{param}, &fakeSTS{})
	if err != nil {
		t.Fatal(err)
	}
	if v.http.Timeout != 45*time.Second {
		t.Fatalf("http.Timeout = %v, want 45s", v.http.Timeout)
	}
}

func TestPollSandbox(t *testing.T) {
	var (
		mu       sync.Mutex
		requests []struct {
			method string
			wait   string
			inm    string
		}
		getStep int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, struct {
			method string
			wait   string
			inm    string
		}{r.Method, r.URL.Query().Get("wait"), r.Header.Get("If-None-Match")})
		if r.Method == "POST" && r.URL.Path == "/v1/sandboxes" {
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("ETag", `"e1"`)
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `{"id":"rq-01j9k8m2n4p6q8r1","uri":"runs-on://us-east-1/runs-on-v4-test/rq-01j9k8m2n4p6q8r1","status":"queued","waiting":{"reason":"group_max"}}`)
			return
		}
		if r.Method == "GET" && r.URL.Path == "/v1/sandboxes/rq-01j9k8m2n4p6q8r1" {
			getStep++
			step := getStep
			mu.Unlock()
			switch step {
			case 1:
				w.Header().Set("ETag", `"e1"`)
				w.WriteHeader(http.StatusNotModified)
			case 2:
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("ETag", `"e2"`)
				_, _ = io.WriteString(w, `{"id":"rq-01j9k8m2n4p6q8r1","uri":"runs-on://us-east-1/runs-on-v4-test/rq-01j9k8m2n4p6q8r1","status":"running"}`)
			default:
				w.Header().Set("ETag", `"e2"`)
				w.WriteHeader(http.StatusNotModified)
			}
			return
		}
		mu.Unlock()
		http.Error(w, "unexpected", http.StatusNotFound)
	}))
	defer srv.Close()

	v := testV4Stack(srv.URL, nil)
	var req apiRequest
	if err := v.call(context.Background(), "POST", "/v1/sandboxes", sandboxBody{Fleet: "devbox"}, &req); err != nil {
		t.Fatalf("POST: %v", err)
	}
	if req.ETag != `"e1"` {
		t.Fatalf("POST ETag = %q, want %q", req.ETag, `"e1"`)
	}
	if raw, err := jsonMarshalNoETag(req); err != nil || strings.Contains(raw, `"e1"`) {
		t.Fatalf("ETag leaked into JSON: %s, %v", raw, err)
	}

	// First poll gets 304: request stays intact and changed is false.
	changed, err := v.pollSandbox(context.Background(), &req)
	if err != nil || changed {
		t.Fatalf("poll 1 = (%v, %v), want (false, nil)", changed, err)
	}
	if req.Status != "queued" || req.Waiting == nil || req.Waiting.Reason != "group_max" || req.ETag != `"e1"` {
		t.Fatalf("304 mutated request: %+v", req)
	}

	// Second poll gets 200 with updated status and ETag; stale Waiting cleared.
	changed, err = v.pollSandbox(context.Background(), &req)
	if err != nil || !changed {
		t.Fatalf("poll 2 = (%v, %v), want (true, nil)", changed, err)
	}
	if req.Status != "running" || req.Waiting != nil || req.ETag != `"e2"` {
		t.Fatalf("200 request = %+v", req)
	}

	// Third poll sends the new ETag.
	changed, err = v.pollSandbox(context.Background(), &req)
	if err != nil || changed {
		t.Fatalf("poll 3 = (%v, %v), want (false, nil)", changed, err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 4 {
		t.Fatalf("request count = %d, want 4", len(requests))
	}
	for i, wantINM := range []string{`"e1"`, `"e1"`, `"e2"`} {
		got := requests[i+1]
		if got.method != "GET" || got.wait != "20" || got.inm != wantINM {
			t.Errorf("GET #%d = %+v, want wait=20 If-None-Match=%s", i+1, got, wantINM)
		}
	}
}

func jsonMarshalNoETag(r apiRequest) (string, error) {
	var buf bytes.Buffer
	err := printJSON(&buf, r)
	return buf.String(), err
}

func TestWaitStartedLongPoll(t *testing.T) {
	var (
		mu   sync.Mutex
		step int
		inms []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/v1/sandboxes/rq-01j9k8m2n4p6q8r2" {
			http.Error(w, "unexpected", http.StatusNotFound)
			return
		}
		if r.URL.Query().Get("wait") != "20" {
			t.Errorf("wait = %q, want 20", r.URL.Query().Get("wait"))
		}
		mu.Lock()
		step++
		s := step
		inms = append(inms, r.Header.Get("If-None-Match"))
		mu.Unlock()
		switch s {
		case 1:
			w.Header().Set("ETag", `"e1"`)
			w.WriteHeader(http.StatusNotModified)
		case 2:
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("ETag", `"e2"`)
			_, _ = io.WriteString(w, `{"id":"rq-01j9k8m2n4p6q8r2","uri":"runs-on://us-east-1/runs-on-v4-test/rq-01j9k8m2n4p6q8r2","status":"queued","waiting":{"reason":"group_max"}}`)
		case 3:
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("ETag", `"e3"`)
			_, _ = io.WriteString(w, `{"id":"rq-01j9k8m2n4p6q8r2","uri":"runs-on://us-east-1/runs-on-v4-test/rq-01j9k8m2n4p6q8r2","status":"starting"}`)
		case 4:
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("ETag", `"e4"`)
			_, _ = io.WriteString(w, `{"id":"rq-01j9k8m2n4p6q8r2","uri":"runs-on://us-east-1/runs-on-v4-test/rq-01j9k8m2n4p6q8r2","status":"running"}`)
		default:
			http.Error(w, "too many polls", http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	v := testV4Stack(srv.URL, nil)
	r := apiRequest{
		ID:     "rq-01j9k8m2n4p6q8r2",
		URI:    "runs-on://us-east-1/runs-on-v4-test/rq-01j9k8m2n4p6q8r2",
		Status: "queued",
		ETag:   `"e1"`,
	}
	var stderr bytes.Buffer
	if err := v.waitStarted(context.Background(), &r, &stderr); err != nil {
		t.Fatalf("waitStarted: %v", err)
	}
	if r.Status != "running" || r.ETag != `"e4"` {
		t.Fatalf("final request = %+v", r)
	}
	if !strings.Contains(stderr.String(), "max_concurrency") {
		t.Fatalf("stderr = %q, want waiting reason", stderr.String())
	}
	mu.Lock()
	defer mu.Unlock()
	wantINMs := []string{`"e1"`, `"e1"`, `"e2"`, `"e3"`}
	if fmt.Sprint(inms) != fmt.Sprint(wantINMs) {
		t.Fatalf("If-None-Match sequence = %v, want %v", inms, wantINMs)
	}
}

func TestRunSandboxLongPollAndRetry(t *testing.T) {
	var (
		mu       sync.Mutex
		pollStep int
		errAt    time.Time
		retryAt  time.Time
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" && r.URL.Path == "/v1/sandboxes" {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("ETag", `"e1"`)
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `{"id":"rq-01j9k8m2n4p6q8r3","uri":"runs-on://us-east-1/runs-on-v4-test/rq-01j9k8m2n4p6q8r3","status":"queued"}`)
			return
		}
		if r.Method == "GET" && r.URL.Path == "/v1/sandboxes/rq-01j9k8m2n4p6q8r3" {
			if r.URL.Query().Get("wait") != "20" {
				t.Errorf("wait = %q, want 20", r.URL.Query().Get("wait"))
			}
			mu.Lock()
			pollStep++
			s := pollStep
			inm := r.Header.Get("If-None-Match")
			switch s {
			case 2:
				errAt = time.Now()
			case 3:
				retryAt = time.Now()
			}
			mu.Unlock()
			switch s {
			case 1:
				if inm != `"e1"` {
					t.Errorf("poll 1 If-None-Match = %q, want %q", inm, `"e1"`)
				}
				w.Header().Set("ETag", `"e1"`)
				w.WriteHeader(http.StatusNotModified)
			case 2:
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, `{"error":"try again","code":"unavailable"}`)
			case 3:
				if inm != `"e1"` {
					t.Errorf("poll 3 If-None-Match = %q, want %q", inm, `"e1"`)
				}
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("ETag", `"e2"`)
				_, _ = io.WriteString(w, `{"id":"rq-01j9k8m2n4p6q8r3","uri":"runs-on://us-east-1/runs-on-v4-test/rq-01j9k8m2n4p6q8r3","status":"running"}`)
			case 4:
				if inm != `"e2"` {
					t.Errorf("poll 4 If-None-Match = %q, want %q", inm, `"e2"`)
				}
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("ETag", `"e3"`)
				_, _ = io.WriteString(w, `{"id":"rq-01j9k8m2n4p6q8r3","uri":"runs-on://us-east-1/runs-on-v4-test/rq-01j9k8m2n4p6q8r3","status":"succeeded","exit_code":0}`)
			}
			return
		}
		http.Error(w, "unexpected", http.StatusNotFound)
	}))
	defer srv.Close()

	var stdout, stderr bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetContext(context.Background())

	v := testV4Stack(srv.URL, nil)
	if err := runSandbox(cmd, v, sandboxBody{Fleet: "devbox", Command: "true"}, runOptions{}); err != nil {
		t.Fatalf("runSandbox: %v", err)
	}
	if !strings.Contains(stderr.String(), "(retrying)") {
		t.Fatalf("stderr = %q, want retrying line", stderr.String())
	}
	if !strings.Contains(stderr.String(), "exit 0") {
		t.Fatalf("stderr = %q, want exit 0 summary", stderr.String())
	}
	mu.Lock()
	delay := retryAt.Sub(errAt)
	mu.Unlock()
	if delay < 900*time.Millisecond {
		t.Fatalf("retry delay = %v, want ~1s backoff", delay)
	}
}

func TestRunSandboxStreamsOutputWhileLongPollInFlight(t *testing.T) {
	pollInFlight := make(chan struct{})
	s3PulledWhilePolling := make(chan struct{})
	var pulledOnce sync.Once
	var s3Gets atomic.Int32

	s3Client := &http.Client{Transport: execTransport(func(r *http.Request) (int, string) {
		if r.URL.Query().Get("list-type") == "2" {
			prefix := r.URL.Query().Get("prefix")
			select {
			case <-pollInFlight:
				// The running long poll is in flight: serve first chunk and release it.
				pulledOnce.Do(func() { close(s3PulledWhilePolling) })
				if r.URL.Query().Get("start-after") == "" {
					return 200, fmt.Sprintf("<ListBucketResult><Contents><Key>%s00000001-1000.log</Key></Contents></ListBucketResult>", prefix)
				}
				return 200, fmt.Sprintf("<ListBucketResult><Contents><Key>%s00000002-2000.log</Key></Contents></ListBucketResult>", prefix)
			default:
				return 200, "<ListBucketResult/>"
			}
		}
		s3Gets.Add(1)
		if strings.HasSuffix(r.URL.Path, "00000001-1000.log") {
			return 200, "hello "
		}
		if strings.HasSuffix(r.URL.Path, "00000002-2000.log") {
			return 200, "world\n"
		}
		return 404, ""
	})}

	var pollStep atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("ETag", `"e1"`)
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `{"id":"rq-01j9k8m2n4p6q8r4","uri":"runs-on://us-east-1/runs-on-v4-test/rq-01j9k8m2n4p6q8r4","status":"queued"}`)
			return
		}
		switch pollStep.Add(1) {
		case 1:
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("ETag", `"e2"`)
			_, _ = io.WriteString(w, `{"id":"rq-01j9k8m2n4p6q8r4","uri":"runs-on://us-east-1/runs-on-v4-test/rq-01j9k8m2n4p6q8r4","status":"running","logs":{"bucket":"test-bucket","prefix":"logs/api/p1/"}}`)
		case 2:
			// Hold the long poll open until the 1s tick has pulled from S3.
			close(pollInFlight)
			select {
			case <-s3PulledWhilePolling:
			case <-r.Context().Done():
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("ETag", `"e3"`)
			_, _ = io.WriteString(w, `{"id":"rq-01j9k8m2n4p6q8r4","uri":"runs-on://us-east-1/runs-on-v4-test/rq-01j9k8m2n4p6q8r4","status":"succeeded","exit_code":0,"logs":{"bucket":"test-bucket","prefix":"logs/api/p1/"}}`)
		}
	}))
	defer srv.Close()

	var stdout, stderr bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetContext(context.Background())

	v := testV4Stack(srv.URL, s3Client)
	if err := runSandbox(cmd, v, sandboxBody{Fleet: "devbox", Command: "echo hi"}, runOptions{}); err != nil {
		t.Fatalf("runSandbox: %v", err)
	}
	if stdout.String() != "hello world\n" {
		t.Fatalf("stdout = %q, want %q", stdout.String(), "hello world\n")
	}
	if s3Gets.Load() != 2 {
		t.Fatalf("s3Gets = %d, want 2", s3Gets.Load())
	}
}

func TestRunSandboxAbortCancelsInFlightPoll(t *testing.T) {
	pollStarted := make(chan struct{})
	pollCanceled := make(chan struct{})
	var deleted atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "POST":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("ETag", `"e1"`)
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `{"id":"rq-01j9k8m2n4p6q8r5","uri":"runs-on://us-east-1/runs-on-v4-test/rq-01j9k8m2n4p6q8r5","status":"queued"}`)
		case "GET":
			close(pollStarted)
			<-r.Context().Done()
			close(pollCanceled)
		case "DELETE":
			deleted.Store(true)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("ETag", `"e1"`)
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `{"id":"rq-01j9k8m2n4p6q8r5","uri":"runs-on://us-east-1/runs-on-v4-test/rq-01j9k8m2n4p6q8r5","status":"queued"}`)
		}
	}))
	defer srv.Close()

	var stdout, stderr bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetContext(context.Background())

	v := testV4Stack(srv.URL, nil)
	err := runSandbox(cmd, v, sandboxBody{Fleet: "devbox", Command: "sleep 60"}, runOptions{timeout: 150 * time.Millisecond})
	var exitErr *ExitError
	if !errors.As(err, &exitErr) || exitErr.Code != exitTimeout {
		t.Fatalf("err = %v, want ExitError(%d)", err, exitTimeout)
	}
	if !deleted.Load() {
		t.Fatal("expected DELETE on timeout abort")
	}
	select {
	case <-pollStarted:
	default:
		t.Fatal("expected long poll to have started")
	}
	select {
	case <-pollCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight long poll was not canceled on abort")
	}
}

// A stack that answers every poll at once (no long poll) is asked no more
// often than pollGap.
func TestWaitStartedPacesPollsThatAnswerAtOnce(t *testing.T) {
	old := pollGap
	pollGap = 200 * time.Millisecond
	t.Cleanup(func() { pollGap = old })
	var (
		mu    sync.Mutex
		times []time.Time
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		times = append(times, time.Now())
		n := len(times)
		mu.Unlock()
		status := "queued"
		if n >= 4 {
			status = "running"
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"id":"rq-01j9k8m2n4p6q8r3","uri":"runs-on://us-east-1/runs-on-v4-test/rq-01j9k8m2n4p6q8r3","status":%q}`, status)
	}))
	defer srv.Close()

	v := testV4Stack(srv.URL, nil)
	r := apiRequest{ID: "rq-01j9k8m2n4p6q8r3", Status: "queued"}
	if err := v.waitStarted(context.Background(), &r, io.Discard); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(times) != 4 || r.Status != "running" {
		t.Fatalf("%d polls, status %q: want 4 and running", len(times), r.Status)
	}
	for i := 1; i < len(times); i++ {
		if gap := times[i].Sub(times[i-1]); gap < 180*time.Millisecond {
			t.Errorf("poll %d came %v after the one before, want at least %v", i+1, gap, pollGap)
		}
	}
}

// A poll that reports the end while an output read is still running wins
// over a --timeout that passes during that read.
func TestRunSandboxEndedPollBeatsDeadlinePassedDuringRead(t *testing.T) {
	const logs = `"logs":{"bucket":"test-bucket","prefix":"logs/api/p9/"}`
	var lists atomic.Int32
	s3Client := &http.Client{Transport: execTransport(func(r *http.Request) (int, string) {
		if lists.Add(1) == 1 {
			time.Sleep(600 * time.Millisecond) // the first tick's read: past the deadline
		}
		return 200, "<ListBucketResult/>"
	})}
	var deleted atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case "POST":
			w.Header().Set("ETag", `"e1"`)
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `{"id":"rq-01j9k8m2n4p6q8r9","uri":"runs-on://us-east-1/runs-on-v4-test/rq-01j9k8m2n4p6q8r9","status":"running",`+logs+`}`)
		case "GET":
			time.Sleep(1200 * time.Millisecond) // ends while the first tick reads
			w.Header().Set("ETag", `"e2"`)
			_, _ = io.WriteString(w, `{"id":"rq-01j9k8m2n4p6q8r9","uri":"runs-on://us-east-1/runs-on-v4-test/rq-01j9k8m2n4p6q8r9","status":"succeeded","exit_code":0,`+logs+`}`)
		case "DELETE":
			deleted.Store(true)
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"id":"rq-01j9k8m2n4p6q8r9","uri":"runs-on://us-east-1/runs-on-v4-test/rq-01j9k8m2n4p6q8r9","status":"succeeded"}`)
		}
	}))
	defer srv.Close()

	var stdout, stderr bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetContext(context.Background())
	v := testV4Stack(srv.URL, s3Client)
	err := runSandbox(cmd, v, sandboxBody{Fleet: "devbox", Command: "true"}, runOptions{timeout: 1400 * time.Millisecond})
	if err != nil {
		t.Fatalf("runSandbox: %v (stderr %q)", err, stderr.String())
	}
	if deleted.Load() {
		t.Fatal("a request that ended in time was deleted")
	}
}

// The last output read after the end is tried twice: the follower keeps
// its place after a failed read.
func TestRunSandboxRetriesTheLastOutputRead(t *testing.T) {
	const logs = `"logs":{"bucket":"test-bucket","prefix":"logs/api/p8/"}`
	var gets atomic.Int32
	s3Client := &http.Client{Transport: execTransport(func(r *http.Request) (int, string) {
		if r.URL.Query().Get("list-type") == "2" {
			if r.URL.Query().Get("start-after") != "" {
				return 200, "<ListBucketResult/>"
			}
			return 200, "<ListBucketResult><Contents><Key>logs/api/p8/00000001-1000.log</Key></Contents></ListBucketResult>"
		}
		if gets.Add(1) == 1 {
			return 403, "<Error><Code>AccessDenied</Code></Error>"
		}
		return 200, "done\n"
	})}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == "POST" {
			w.Header().Set("ETag", `"e1"`)
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `{"id":"rq-01j9k8m2n4p6q8r8","uri":"runs-on://us-east-1/runs-on-v4-test/rq-01j9k8m2n4p6q8r8","status":"running",`+logs+`}`)
			return
		}
		w.Header().Set("ETag", `"e2"`)
		_, _ = io.WriteString(w, `{"id":"rq-01j9k8m2n4p6q8r8","uri":"runs-on://us-east-1/runs-on-v4-test/rq-01j9k8m2n4p6q8r8","status":"succeeded","exit_code":0,`+logs+`}`)
	}))
	defer srv.Close()

	var stdout, stderr bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetContext(context.Background())
	v := testV4Stack(srv.URL, s3Client)
	if err := runSandbox(cmd, v, sandboxBody{Fleet: "devbox", Command: "echo done"}, runOptions{}); err != nil {
		t.Fatalf("runSandbox: %v", err)
	}
	if stdout.String() != "done\n" {
		t.Fatalf("stdout = %q, want %q (stderr %q)", stdout.String(), "done\n", stderr.String())
	}
}
