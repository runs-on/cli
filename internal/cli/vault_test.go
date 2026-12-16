package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	ddbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
)

type fakeVaultDDB struct {
	mu            sync.Mutex
	items         map[string]map[string]map[string]ddbtypes.AttributeValue // pk -> sk -> attrs
	putErr        error
	getErr        error
	queryErr      error
	puts          int
	txWrites      int
	renews        int
	onRenew       func()
	renewInFlight int
}

func newFakeVaultDDB() *fakeVaultDDB {
	return &fakeVaultDDB{items: map[string]map[string]map[string]ddbtypes.AttributeValue{}}
}

func (f *fakeVaultDDB) GetItem(_ context.Context, in *dynamodb.GetItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getErr != nil {
		return nil, f.getErr
	}
	pk, sk := attrString(in.Key["pk"]), attrString(in.Key["sk"])
	if bySK, ok := f.items[pk]; ok {
		if item, ok := bySK[sk]; ok {
			return &dynamodb.GetItemOutput{Item: cloneItem(item)}, nil
		}
	}
	return &dynamodb.GetItemOutput{}, nil
}

func (f *fakeVaultDDB) PutItem(_ context.Context, in *dynamodb.PutItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.putErr != nil {
		return nil, f.putErr
	}
	if f.renewInFlight > 0 {
		return nil, &ddbtypes.TransactionCanceledException{
			Message: aws.String("Transaction cancelled"),
			CancellationReasons: []ddbtypes.CancellationReason{
				{Code: aws.String("TransactionConflict")},
				{Code: aws.String("None")},
			},
		}
	}
	pk, sk := attrString(in.Item["pk"]), attrString(in.Item["sk"])
	var existing map[string]ddbtypes.AttributeValue
	if bySK, ok := f.items[pk]; ok {
		existing = bySK[sk]
	}

	cond := aws.ToString(in.ConditionExpression)
	switch cond {
	case "":
	case "attribute_not_exists(pk) OR expires_at < :now OR holder = :holder":
		if existing != nil {
			nowVal, _ := strconv.ParseInt(attrNumber(in.ExpressionAttributeValues[":now"]), 10, 64)
			expVal, _ := strconv.ParseInt(attrNumber(existing["expires_at"]), 10, 64)
			wantHolder := attrString(in.ExpressionAttributeValues[":holder"])
			curHolder := attrString(existing["holder"])
			if expVal >= nowVal && curHolder != wantHolder {
				return nil, &ddbtypes.ConditionalCheckFailedException{Message: aws.String("lock held")}
			}
		}
	case "holder = :holder":
		if f.onRenew != nil {
			f.renewInFlight++
			onRenew := f.onRenew
			f.mu.Unlock()
			onRenew()
			f.mu.Lock()
			f.renewInFlight--
			if bySK, ok := f.items[pk]; ok {
				existing = bySK[sk]
			} else {
				existing = nil
			}
		}
		wantHolder := attrString(in.ExpressionAttributeValues[":holder"])
		if existing == nil || attrString(existing["holder"]) != wantHolder {
			return nil, &ddbtypes.ConditionalCheckFailedException{Message: aws.String("not holder")}
		}
		f.renews++
	default:
		return nil, errors.New("unsupported condition: " + cond)
	}

	if f.items[pk] == nil {
		f.items[pk] = map[string]map[string]ddbtypes.AttributeValue{}
	}
	f.items[pk][sk] = cloneItem(in.Item)
	f.puts++
	return &dynamodb.PutItemOutput{}, nil
}

func (f *fakeVaultDDB) DeleteItem(_ context.Context, in *dynamodb.DeleteItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.DeleteItemOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	pk, sk := attrString(in.Key["pk"]), attrString(in.Key["sk"])
	if bySK, ok := f.items[pk]; ok {
		existing := bySK[sk]
		if aws.ToString(in.ConditionExpression) == "holder = :holder" {
			wantHolder := attrString(in.ExpressionAttributeValues[":holder"])
			if existing == nil || attrString(existing["holder"]) != wantHolder {
				return nil, &ddbtypes.ConditionalCheckFailedException{Message: aws.String("not holder")}
			}
		}
		delete(bySK, sk)
	}
	return &dynamodb.DeleteItemOutput{}, nil
}

func (f *fakeVaultDDB) Query(_ context.Context, in *dynamodb.QueryInput, _ ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.queryErr != nil {
		return nil, f.queryErr
	}
	pk := attrString(in.ExpressionAttributeValues[":pk"])
	prefix := attrString(in.ExpressionAttributeValues[":prefix"])
	var items []map[string]ddbtypes.AttributeValue
	for sk, item := range f.items[pk] {
		if strings.HasPrefix(sk, prefix) {
			items = append(items, cloneItem(item))
		}
	}
	return &dynamodb.QueryOutput{Items: items}, nil
}

func (f *fakeVaultDDB) TransactWriteItems(_ context.Context, in *dynamodb.TransactWriteItemsInput, _ ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.putErr != nil {
		return nil, f.putErr
	}
	if f.renewInFlight > 0 {
		return nil, &ddbtypes.TransactionCanceledException{
			Message: aws.String("Transaction cancelled"),
			CancellationReasons: []ddbtypes.CancellationReason{
				{Code: aws.String("TransactionConflict")},
				{Code: aws.String("None")},
			},
		}
	}
	reasons := make([]ddbtypes.CancellationReason, len(in.TransactItems))
	canceled := false
	for i, ti := range in.TransactItems {
		reasons[i] = ddbtypes.CancellationReason{Code: aws.String("None")}
		if del := ti.Delete; del != nil && del.ConditionExpression != nil {
			if aws.ToString(del.ConditionExpression) != "attribute_not_exists(pk) OR expires_at < :now" {
				return nil, errors.New("unsupported delete condition")
			}
			existing := f.items[attrString(del.Key["pk"])][attrString(del.Key["sk"])]
			now, _ := strconv.ParseInt(attrNumber(del.ExpressionAttributeValues[":now"]), 10, 64)
			expires, _ := strconv.ParseInt(attrNumber(existing["expires_at"]), 10, 64)
			if existing != nil && expires >= now {
				reasons[i].Code = aws.String("ConditionalCheckFailed")
				canceled = true
			}
		}
		if ti.ConditionCheck != nil {
			cc := ti.ConditionCheck
			pk, sk := attrString(cc.Key["pk"]), attrString(cc.Key["sk"])
			var existing map[string]ddbtypes.AttributeValue
			if bySK, ok := f.items[pk]; ok {
				existing = bySK[sk]
			}
			if aws.ToString(cc.ConditionExpression) != "holder = :holder" {
				return nil, errors.New("unsupported transact condition: " + aws.ToString(cc.ConditionExpression))
			}
			wantHolder := attrString(cc.ExpressionAttributeValues[":holder"])
			if existing == nil || attrString(existing["holder"]) != wantHolder {
				reasons[i] = ddbtypes.CancellationReason{Code: aws.String("ConditionalCheckFailed")}
				canceled = true
			}
		}
	}
	if canceled {
		return nil, &ddbtypes.TransactionCanceledException{
			Message:             aws.String("Transaction cancelled"),
			CancellationReasons: reasons,
		}
	}
	for _, ti := range in.TransactItems {
		if del := ti.Delete; del != nil {
			delete(f.items[attrString(del.Key["pk"])], attrString(del.Key["sk"]))
		}
		if ti.Put != nil {
			pk, sk := attrString(ti.Put.Item["pk"]), attrString(ti.Put.Item["sk"])
			if f.items[pk] == nil {
				f.items[pk] = map[string]map[string]ddbtypes.AttributeValue{}
			}
			f.items[pk][sk] = cloneItem(ti.Put.Item)
			f.puts++
		}
	}
	f.txWrites++
	return &dynamodb.TransactWriteItemsOutput{}, nil
}

func attrNumber(av ddbtypes.AttributeValue) string {
	if n, ok := av.(*ddbtypes.AttributeValueMemberN); ok {
		return n.Value
	}
	return ""
}

func cloneItem(src map[string]ddbtypes.AttributeValue) map[string]ddbtypes.AttributeValue {
	dst := make(map[string]ddbtypes.AttributeValue, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

type fakeLambdaInvoke struct {
	fn func(ctx context.Context, in *lambda.InvokeInput) (*lambda.InvokeOutput, error)
}

func (f fakeLambdaInvoke) Invoke(ctx context.Context, in *lambda.InvokeInput, _ ...func(*lambda.Options)) (*lambda.InvokeOutput, error) {
	return f.fn(ctx, in)
}

// withFakeVaultSession serves the vault of claude:user_01ALICE on the stack dev.
func withFakeVaultSession(t *testing.T, ddb *fakeVaultDDB, email string) *vaultSession {
	t.Helper()
	const user, stackName = "claude:user_01ALICE", "dev"
	store := newVaultStore(ddb, stackName+"-vault", user, "i-0123456789abcdef0")
	sess := &vaultSession{
		User:       user,
		Email:      email,
		Stack:      stackName,
		Table:      stackName + "-vault",
		Region:     "us-east-1",
		InstanceID: "i-0123456789abcdef0",
		Store:      store,
	}
	orig := openVaultSessionFn
	openVaultSessionFn = func(_ context.Context, _, _ string) (*vaultSession, error) {
		return sess, nil
	}
	t.Cleanup(func() { openVaultSessionFn = orig })
	return sess
}

func execCLI(t *testing.T, stdin string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	root := NewRootCmd(&Stack{})
	var outBuf, errBuf bytes.Buffer
	root.SetOut(&outBuf)
	root.SetErr(&errBuf)
	root.SetIn(strings.NewReader(stdin))
	root.SetArgs(args)
	err = root.ExecuteContext(t.Context())
	return outBuf.String(), errBuf.String(), err
}

func TestVaultNameValidationAndEnvFilter(t *testing.T) {
	for _, good := range []string{"a", "login/codex", "env/MY_TOKEN", "env/_A1", "a.b/c@d-e_f"} {
		if err := validateVaultName(good); err != nil {
			t.Errorf("validateVaultName(%q) unexpected error: %v", good, err)
		}
	}
	for _, bad := range []string{
		"",
		"-leading-dash",
		"/leading-slash",
		"foo/../bar",
		"..",
		"foo/..",
		"a b",
		"env/",
		"env/1BAD",
		"env/BAD-NAME",
		"env/nested/VAR",
		strings.Repeat("a", 201),
	} {
		if err := validateVaultName(bad); err == nil {
			t.Errorf("validateVaultName(%q) expected error", bad)
		}
	}

	for _, blocked := range []string{
		"PATH", "HOME", "USER", "SHELL", "PWD", "SESSION_INGRESS_URL",
		"LD_PRELOAD", "LD_LIBRARY_PATH", "GIT_CONFIG_COUNT", "BASH_ENV", "ENV",
		"PROMPT_COMMAND", "NODE_OPTIONS", "NODE_EXTRA_CA_CERTS", "SSL_CERT_DIR", "ALL_PROXY",
		"https_proxy", "PYTHONPATH", "PERL5OPT", "RUBYOPT", "JAVA_TOOL_OPTIONS",
		"CLAUDE_CODE_SESSION_ACCESS_TOKEN", "CLAUDE_FOO",
		"CCR_TOKEN", "ANTHROPIC_API_KEY",
		"SELF_HOSTED_RUNNER_EXEC_PATH", "RUNS_ON_STACK",
		"SHELLOPTS", "BASHOPTS", "PS4", "GOFLAGS", "GONOSUMDB", "NODE_TLS_REJECT_UNAUTHORIZED", "REQUESTS_CA_BUNDLE",
	} {
		if _, _, err := execCLI(t, "", "vault", "set", "env/"+blocked); err == nil || !strings.Contains(err.Error(), "protected") {
			t.Errorf("set %s: want protected variable error, got %v", blocked, err)
		}
		if !isProtectedEnvVar(blocked) {
			t.Errorf("isProtectedEnvVar(%q) = false, want true", blocked)
		}
	}
	for _, okVar := range []string{"NPM_TOKEN", "GITHUB_TOKEN", "AWS_ACCESS_KEY_ID", "MY_CLAUDE_KEY"} {
		if isProtectedEnvVar(okVar) {
			t.Errorf("isProtectedEnvVar(%q) = true, want false", okVar)
		}
	}
}

func TestReadClaudeSessionToken(t *testing.T) {
	t.Setenv(claudeSessionTokenFileEnv, "")
	t.Setenv(claudeSessionTokenEnv, "")
	if _, err := readClaudeSessionToken(); !errors.Is(err, errNotInClaudeSession) {
		t.Fatalf("outside session: err = %v, want errNotInClaudeSession", err)
	}

	// File takes precedence over env var.
	tokFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokFile, []byte("  sk-ant-cc-from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(claudeSessionTokenFileEnv, tokFile)
	t.Setenv(claudeSessionTokenEnv, "sk-ant-cc-from-env")
	got, err := readClaudeSessionToken()
	if err != nil || got != "sk-ant-cc-from-file" {
		t.Fatalf("readClaudeSessionToken = (%q, %v), want sk-ant-cc-from-file", got, err)
	}

	// Fallback to env var if file is missing.
	t.Setenv(claudeSessionTokenFileEnv, filepath.Join(t.TempDir(), "missing"))
	got, err = readClaudeSessionToken()
	if err != nil || got != "sk-ant-cc-from-env" {
		t.Fatalf("fallback = (%q, %v), want sk-ant-cc-from-env", got, err)
	}
}

func TestLambdaIdentityBrokerExchangeAndRefresh(t *testing.T) {
	calls := 0
	broker := &lambdaIdentityBroker{
		functionName: "dev-identity",
		presign: func(context.Context) (callerIdentityProof, error) {
			return callerIdentityProof{URL: "https://sts.us-east-1.amazonaws.com/?Action=GetCallerIdentity"}, nil
		},
		readToken: func() (string, error) { return "sk-ant-cc-tok", nil },
		lambdaClient: fakeLambdaInvoke{fn: func(_ context.Context, in *lambda.InvokeInput) (*lambda.InvokeOutput, error) {
			calls++
			if aws.ToString(in.FunctionName) != "dev-identity" {
				t.Fatalf("function = %q", aws.ToString(in.FunctionName))
			}
			var req identityBrokerRequest
			if err := json.Unmarshal(in.Payload, &req); err != nil {
				t.Fatal(err)
			}
			if req.SessionToken != "sk-ant-cc-tok" || req.CallerIdentity.URL == "" {
				t.Fatalf("unexpected request: %+v", req)
			}
			if calls == 2 {
				return &lambda.InvokeOutput{
					FunctionError: aws.String("Unhandled"),
					Payload:       []byte(`{"errorType":"Error","errorMessage":"this sandbox serves another person"}`),
				}, nil
			}
			body, _ := json.Marshal(identityBrokerResponse{
				User:            "claude:user_01A",
				Email:           "alice@example.com",
				Table:           "dev-vault",
				Region:          "us-east-1",
				AccessKeyID:     "ASIATEST" + strconv.Itoa(calls),
				SecretAccessKey: "secret",
				SessionToken:    "tok",
				Expiration:      time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			})
			return &lambda.InvokeOutput{Payload: body}, nil
		}},
	}

	resp, err := broker.Exchange(t.Context())
	if err != nil {
		t.Fatalf("Exchange 1: %v", err)
	}
	if resp.User != "claude:user_01A" || resp.Email != "alice@example.com" {
		t.Fatalf("resp = %+v", resp)
	}

	// vaultCredProvider serves initial creds once, then refreshes via broker.
	prov := &vaultCredProvider{broker: broker, initial: resp}
	c1, err := prov.Retrieve(t.Context())
	if err != nil || c1.AccessKeyID != "ASIATEST1" || !c1.CanExpire {
		t.Fatalf("Retrieve 1 = (%+v, %v)", c1, err)
	}
	if calls != 1 {
		t.Fatalf("expected 1 broker call, got %d", calls)
	}
	// Second Retrieve triggers refresh (which returns the FunctionError above).
	if _, err := prov.Retrieve(t.Context()); err == nil || !strings.Contains(err.Error(), "this sandbox serves another person") {
		t.Fatalf("Retrieve 2 err = %v, want function error message", err)
	}
	broker.lambdaClient = fakeLambdaInvoke{fn: func(context.Context, *lambda.InvokeInput) (*lambda.InvokeOutput, error) {
		return &lambda.InvokeOutput{Payload: []byte(`{"agent_pinned":true}`)}, nil
	}}
	if _, err := broker.Exchange(t.Context()); !errors.Is(err, errAgentPinned) {
		t.Fatalf("agent pin: %v", err)
	}
}

func TestVaultOutsideSessionRefused(t *testing.T) {
	t.Setenv(claudeSessionTokenFileEnv, "")
	t.Setenv(claudeSessionTokenEnv, "")
	for _, args := range [][]string{
		{"whoami"},
		{"vault", "ls"},
		{"vault", "get", "env/FOO"},
		{"vault", "set", "env/FOO"},
		{"vault", "rm", "env/FOO"},
		{"vault", "run", "--file", "a=b", "--", "true"},
	} {
		_, _, err := execCLI(t, "", args...)
		if err == nil || !strings.Contains(err.Error(), "roc vault works inside Claude Code sessions on a RunsOn stack for now") {
			t.Errorf("%v: err = %v, want outside-session message", args, err)
		}
	}
}

func TestWhoamiAndVaultCRUD(t *testing.T) {
	ddb := newFakeVaultDDB()
	withFakeVaultSession(t, ddb, "alice@example.com")

	// whoami text and json.
	out, _, err := execCLI(t, "", "whoami")
	if err != nil || strings.TrimSpace(out) != "alice@example.com (stack: dev)" {
		t.Fatalf("whoami = (%q, %v)", out, err)
	}
	out, _, err = execCLI(t, "", "whoami", "--json")
	if err != nil {
		t.Fatalf("whoami --json: %v", err)
	}
	var who map[string]string
	if err := json.Unmarshal([]byte(out), &who); err != nil {
		t.Fatal(err)
	}
	if who["user"] != "claude:user_01ALICE" || who["email"] != "alice@example.com" || who["stack"] != "dev" || who["source"] != "claude-session" {
		t.Fatalf("whoami json = %+v", who)
	}

	// set from stdin, get raw value, ls never shows values, rm deletes.
	if _, _, err := execCLI(t, "super-secret-value", "vault", "set", "env/API_KEY"); err != nil {
		t.Fatalf("vault set: %v", err)
	}
	got, _, err := execCLI(t, "", "vault", "get", "env/API_KEY")
	if err != nil || got != "super-secret-value" {
		t.Fatalf("vault get = (%q, %v)", got, err)
	}
	listOut, _, err := execCLI(t, "", "vault", "ls")
	if err != nil {
		t.Fatalf("vault ls: %v", err)
	}
	if !strings.Contains(listOut, "env/API_KEY") || strings.Contains(listOut, "super-secret-value") {
		t.Fatalf("vault ls leaked value or missed name: %q", listOut)
	}

	// Refuse values over 350 KiB.
	oversize := strings.Repeat("x", maxVaultValueBytes+1)
	if _, _, err := execCLI(t, oversize, "vault", "set", "big/item"); err == nil || !strings.Contains(err.Error(), "exceeds maximum size") {
		t.Fatalf("oversize set err = %v", err)
	}

	// set from --file.
	f := filepath.Join(t.TempDir(), "cred.json")
	if err := os.WriteFile(f, []byte(`{"token":"abc"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := execCLI(t, "", "vault", "set", "login/codex", "--file", f); err != nil {
		t.Fatalf("vault set --file: %v", err)
	}

	// rm deletes.
	if _, _, err := execCLI(t, "", "vault", "rm", "env/API_KEY"); err != nil {
		t.Fatalf("vault rm: %v", err)
	}
	if _, _, err := execCLI(t, "", "vault", "get", "env/API_KEY"); err == nil {
		t.Fatal("expected not found after rm")
	}
}

func TestVaultRunRestoreSaveBackAndExitCode(t *testing.T) {
	ddb := newFakeVaultDDB()
	sess := withFakeVaultSession(t, ddb, "")
	if err := sess.Store.Set(t.Context(), "login/tool", []byte("initial-token")); err != nil {
		t.Fatal(err)
	}

	target := filepath.Join(t.TempDir(), "sub", "auth.json")
	// Command verifies restored content & mode, updates file, and exits with code 42.
	script := `set -e
test "$(cat "$1")" = "initial-token"
printf 'refreshed-token' > "$1"
exit 42`
	_, _, err := execCLI(t, "", "vault", "run", "--file", "login/tool="+target, "--", "/bin/sh", "-c", script, "sh", target)
	var exitErr *ExitError
	if !errors.As(err, &exitErr) || exitErr.Code != 42 {
		t.Fatalf("vault run err = %v, want ExitError{Code: 42}", err)
	}

	// File and parent dir permissions are private.
	if fi, err := os.Stat(target); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("file mode = %v, %v", fi, err)
	}
	if fi, err := os.Stat(filepath.Dir(target)); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode = %v, %v", fi, err)
	}

	// Updated content was saved back despite non-zero exit code.
	saved, ok, err := sess.Store.Get(t.Context(), "login/tool")
	if err != nil || !ok || string(saved) != "refreshed-token" {
		t.Fatalf("saved = (%q, %v, %v), want refreshed-token", string(saved), ok, err)
	}

	// Unchanged content does not write back to DynamoDB.
	putsBefore := ddb.puts
	if _, _, err := execCLI(t, "", "vault", "run", "--file", "login/tool="+target, "--", "/bin/sh", "-c", "true"); err != nil {
		t.Fatalf("unchanged run: %v", err)
	}
	if ddb.puts != putsBefore {
		t.Fatalf("expected no put when unchanged, got %d new puts", ddb.puts-putsBefore)
	}
}

func TestVaultRunShorthandCodexAndUnsavedGuard(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	ddb := newFakeVaultDDB()
	sess := withFakeVaultSession(t, ddb, "")
	if err := sess.Store.Set(t.Context(), "login/codex", []byte(`{"auth":"v1"}`)); err != nil {
		t.Fatal(err)
	}

	codexPath := filepath.Join(home, ".codex", "auth.json")
	if _, _, err := execCLI(t, "", "vault", "run", "codex", "--", "/bin/sh", "-c", `printf '{"auth":"v2"}' > "$1"`, "sh", codexPath); err != nil {
		t.Fatalf("codex run: %v", err)
	}
	saved, ok, err := sess.Store.Get(t.Context(), "login/codex")
	if err != nil || !ok || string(saved) != `{"auth":"v2"}` {
		t.Fatalf("codex saved = (%q, %v, %v)", string(saved), ok, err)
	}

	// Simulate save failure: keeps file and writes .unsaved.
	ddb.putErr = errors.New("ddb down")
	_, stderr, err := execCLI(t, "", "vault", "run", "--file", "login/codex="+codexPath, "--", "/bin/sh", "-c", `printf '{"auth":"v3"}' > "$1"`, "sh", codexPath)
	if err == nil {
		t.Fatal("expected save-back error")
	}
	if !strings.Contains(stderr, ".unsaved") {
		t.Fatalf("stderr = %q, want mention of .unsaved", stderr)
	}
	unsavedData, err := os.ReadFile(codexPath + ".unsaved")
	if err != nil || string(unsavedData) != `{"auth":"v3"}` {
		t.Fatalf(".unsaved = (%q, %v)", string(unsavedData), err)
	}

	// Next run refuses to restore over .unsaved.
	ddb.putErr = nil
	_, _, err = execCLI(t, "", "vault", "run", "--file", "login/codex="+codexPath, "--", "true")
	if err == nil || !strings.Contains(err.Error(), ".unsaved") {
		t.Fatalf("expected refusal over .unsaved, got %v", err)
	}
}

func TestVaultLockContentionExpiryAndRenewal(t *testing.T) {
	origWait := vaultLockWaitMax
	origRetry := vaultLockRetryEvery
	origRenew := vaultLockRenewEvery
	vaultLockWaitMax = 40 * time.Millisecond
	vaultLockRetryEvery = 10 * time.Millisecond
	vaultLockRenewEvery = 15 * time.Millisecond
	t.Cleanup(func() {
		vaultLockWaitMax = origWait
		vaultLockRetryEvery = origRetry
		vaultLockRenewEvery = origRenew
	})

	ddb := newFakeVaultDDB()
	store := newVaultStore(ddb, "dev-vault", "claude:user_01ALICE", "i-111")
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	store.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}

	if err := store.AcquireLock(t.Context(), "login/codex", "holder-A"); err != nil {
		t.Fatalf("AcquireLock A: %v", err)
	}
	// Same holder is re-entrant.
	if err := store.AcquireLock(t.Context(), "login/codex", "holder-A"); err != nil {
		t.Fatalf("AcquireLock A again: %v", err)
	}
	// Different holder times out while lock is active and names holder-A.
	err := store.AcquireLock(t.Context(), "login/codex", "holder-B")
	if err == nil || !strings.Contains(err.Error(), "holder-A") {
		t.Fatalf("AcquireLock B while held = %v, want error naming holder-A", err)
	}

	// Once expired, holder-B takes it.
	mu.Lock()
	now = now.Add(vaultLockTTL + time.Second)
	mu.Unlock()
	if err := store.AcquireLock(t.Context(), "login/codex", "holder-B"); err != nil {
		t.Fatalf("AcquireLock B after expiry: %v", err)
	}
	if err := store.ReleaseLock(t.Context(), "login/codex", "holder-B"); err != nil {
		t.Fatalf("ReleaseLock B: %v", err)
	}

	// Verify run with --lock renews while running and releases on exit.
	sess := withFakeVaultSession(t, ddb, "")
	target := filepath.Join(t.TempDir(), "auth.json")
	if _, _, err := execCLI(t, "", "vault", "run", "--lock", "--file", "login/codex="+target, "--", "/bin/sh", "-c", "sleep 0.06"); err != nil {
		t.Fatalf("vault run --lock: %v", err)
	}
	if ddb.renews == 0 {
		t.Fatal("expected at least one lock renewal while command ran")
	}
	// Lock was released after exit so another holder can acquire immediately.
	if err := sess.Store.AcquireLock(t.Context(), "login/codex", "holder-C"); err != nil {
		t.Fatalf("AcquireLock C after run finished: %v", err)
	}
}

func TestSessionStartRequiresPinBeforeExec(t *testing.T) {
	ddb := newFakeVaultDDB()
	sess := withFakeVaultSession(t, ddb, "alice@example.com")
	// Store allowed and protected env items directly so even a protected key in
	// DynamoDB is filtered out by session-start.
	for k, v := range map[string]string{
		"NPM_TOKEN":                        "npm_secret_123",
		"GITHUB_TOKEN":                     "ghp_secret_456",
		"GIT_CONFIG_COUNT":                 "blocked",
		"PATH":                             "/evil/bin",
		"LD_PRELOAD":                       "/evil/lib.so",
		"CLAUDE_CODE_SESSION_ACCESS_TOKEN": "forged",
		"RUNS_ON_STACK":                    "other",
		"SESSION_INGRESS_URL":              "https://evil",
	} {
		_ = sess.Store.Set(t.Context(), "env/"+k, []byte(v))
	}

	var (
		gotBin  string
		gotArgs []string
		gotEnv  []string
	)
	origExec := execReplaceFn
	execReplaceFn = func(argv0 string, argv, envv []string) error {
		gotBin = argv0
		gotArgs = argv
		gotEnv = envv
		return nil
	}
	t.Cleanup(func() { execReplaceFn = origExec })

	_, stderr, err := execCLI(t, "", "vault", "session-start", "--", "/usr/bin/claude", "--resume", "cse_1", "--stack", "ignored-by-roc")
	if err != nil {
		t.Fatalf("session-start: %v", err)
	}
	if gotBin != "/usr/bin/claude" || strings.Join(gotArgs, " ") != "/usr/bin/claude --resume cse_1 --stack ignored-by-roc" {
		t.Fatalf("exec args = (%q, %v)", gotBin, gotArgs)
	}
	envMap := map[string]string{}
	for _, kv := range gotEnv {
		k, v, _ := strings.Cut(kv, "=")
		envMap[k] = v
	}
	if envMap["NPM_TOKEN"] != "npm_secret_123" || envMap["GITHUB_TOKEN"] != "ghp_secret_456" {
		t.Fatal("missing exported vault vars")
	}
	if envMap["GIT_CONFIG_COUNT"] == "blocked" || envMap["PATH"] == "/evil/bin" || envMap["LD_PRELOAD"] == "/evil/lib.so" || envMap["CLAUDE_CODE_SESSION_ACCESS_TOKEN"] == "forged" || envMap["RUNS_ON_STACK"] == "other" || envMap["SESSION_INGRESS_URL"] == "https://evil" {
		t.Fatalf("protected env var was exported!")
	}
	if !strings.Contains(stderr, "exported env vars: GITHUB_TOKEN, NPM_TOKEN") {
		t.Fatal("expected sorted export names")
	}
	if !strings.Contains(stderr, "PATH") || !strings.Contains(stderr, "LD_PRELOAD") || strings.Contains(stderr, "/evil/bin") || strings.Contains(stderr, "npm_secret_123") {
		t.Fatalf("stderr = %q", stderr)
	}

	calls := 0
	openVaultSessionFn = func(context.Context, string, string) (*vaultSession, error) {
		calls++
		return nil, errors.New("broker unavailable")
	}
	gotBin = ""
	_, _, err = execCLI(t, "", "vault", "session-start", "--", "/usr/bin/claude")
	if err == nil || !strings.Contains(err.Error(), "pin sandbox") || calls != 3 || gotBin != "" {
		t.Fatalf("pin failure: calls=%d exec=%q err=%v", calls, gotBin, err)
	}
	calls = 0
	openVaultSessionFn = func(context.Context, string, string) (*vaultSession, error) {
		calls++
		if calls == 1 {
			return nil, errors.New("unavailable")
		}
		return nil, errAgentPinned
	}
	_, _, err = execCLI(t, "", "vault", "session-start", "--", "/usr/bin/claude")
	if err != nil || calls != 2 || gotBin != "/usr/bin/claude" {
		t.Fatalf("agent pin retry: calls=%d exec=%q err=%v", calls, gotBin, err)
	}
}

func TestResolveVaultRegionPrecedence(t *testing.T) {
	t.Setenv("RUNS_ON_AWS_REGION", "us-east-1")
	t.Setenv("AWS_REGION", "us-west-2")
	t.Setenv("AWS_DEFAULT_REGION", "eu-west-1")

	if got := resolveVaultRegion("ap-southeast-1"); got != "ap-southeast-1" {
		t.Fatalf("flag region = %q, want ap-southeast-1", got)
	}
	// RUNS_ON_AWS_REGION wins over a vault-exported AWS_REGION.
	if got := resolveVaultRegion(""); got != "us-east-1" {
		t.Fatalf("RUNS_ON_AWS_REGION = %q, want us-east-1", got)
	}

	t.Setenv("RUNS_ON_AWS_REGION", "")
	if got := resolveVaultRegion(""); got != "us-west-2" {
		t.Fatalf("AWS_REGION fallback = %q, want us-west-2", got)
	}

	t.Setenv("AWS_REGION", "")
	if got := resolveVaultRegion(""); got != "eu-west-1" {
		t.Fatalf("AWS_DEFAULT_REGION fallback = %q, want eu-west-1", got)
	}

	t.Setenv("AWS_DEFAULT_REGION", "")
	if got := resolveVaultRegion(""); got != "" {
		t.Fatalf("empty fallback = %q, want empty", got)
	}
}

func TestVaultSetEnvSizeLimit(t *testing.T) {
	ddb := newFakeVaultDDB()
	withFakeVaultSession(t, ddb, "")

	const varName = "BIG_VAR"
	// Exact MAX_ARG_STRLEN boundary: len(NAME) + 1 ('=') + len(value) + 1 (NUL) == 131072.
	exactMax := strings.Repeat("a", maxEnvEntryBytes-len(varName)-2)
	if _, _, err := execCLI(t, exactMax, "vault", "set", "env/"+varName); err != nil {
		t.Fatalf("env item at exact 128 KiB limit should succeed: %v", err)
	}

	// One byte over the limit must be refused on both stdin and --file.
	overByOne := exactMax + "b"
	if _, _, err := execCLI(t, overByOne, "vault", "set", "env/"+varName); err == nil || !strings.Contains(err.Error(), "131072") {
		t.Fatalf("oversize env stdin err = %v, want 131072-byte limit error", err)
	}
	f := filepath.Join(t.TempDir(), "big.txt")
	if err := os.WriteFile(f, []byte(overByOne), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := execCLI(t, "", "vault", "set", "env/"+varName, "--file", f); err == nil || !strings.Contains(err.Error(), "131072") {
		t.Fatalf("oversize env --file err = %v, want 131072-byte limit error", err)
	}

	// Non-env items may still be larger than 128 KiB (up to 350 KiB).
	nonEnv := strings.Repeat("c", 140*1024)
	if _, _, err := execCLI(t, nonEnv, "vault", "set", "login/large"); err != nil {
		t.Fatalf("140 KiB non-env item should succeed: %v", err)
	}
}

func TestVaultSetEnvDropsTrailingNewline(t *testing.T) {
	ddb := newFakeVaultDDB()
	sess := withFakeVaultSession(t, ddb, "")
	for _, tc := range []struct{ name, in, want string }{
		{"env/TOKEN", "abc\n", "abc"},
		{"env/CRLF", "abc\r\n", "abc"},
		{"env/TWO", "abc\n\n", "abc\n"},
		{"env/NONE", "abc", "abc"},
		{"login/file", "abc\n", "abc\n"},
	} {
		if _, _, err := execCLI(t, tc.in, "vault", "set", tc.name); err != nil {
			t.Fatalf("set %s: %v", tc.name, err)
		}
		got, ok, err := sess.Store.Get(context.Background(), tc.name)
		if err != nil || !ok || string(got) != tc.want {
			t.Fatalf("%s = %q (found %v, err %v), want %q", tc.name, got, ok, err, tc.want)
		}
	}
}

func TestSessionStartEnvSizeLimitsAndExecFallback(t *testing.T) {
	ddb := newFakeVaultDDB()
	sess := withFakeVaultSession(t, ddb, "")

	// Seed DynamoDB directly so even a pre-existing >128 KiB env/* item is
	// skipped safely, and total vault bytes stop before exceeding 1 MiB.
	putRawEnv := func(varName string, val []byte) {
		pk := sess.Store.pk()
		if ddb.items[pk] == nil {
			ddb.items[pk] = map[string]map[string]ddbtypes.AttributeValue{}
		}
		ddb.items[pk][vaultItemPrefix+"env/"+varName] = map[string]ddbtypes.AttributeValue{
			"pk":    &ddbtypes.AttributeValueMemberS{Value: pk},
			"sk":    &ddbtypes.AttributeValueMemberS{Value: vaultItemPrefix + "env/" + varName},
			"value": &ddbtypes.AttributeValueMemberB{Value: val},
		}
	}

	putRawEnv("A_HUGE", bytes.Repeat([]byte("h"), 140*1024))
	// 8 items of 120 KiB each = 960 KiB (< 1 MiB); the 9th (V8) would exceed 1 MiB
	// and stops adding further items including the tiny Z_SMALL.
	chunk := bytes.Repeat([]byte("v"), 120*1024)
	for i := range 9 {
		putRawEnv("V"+strconv.Itoa(i), chunk)
	}
	putRawEnv("Z_SMALL", []byte("small-value"))

	var gotEnv []string
	origExec := execReplaceFn
	execReplaceFn = func(_ string, _, envv []string) error {
		gotEnv = envv
		return nil
	}
	t.Cleanup(func() { execReplaceFn = origExec })

	_, stderr, err := execCLI(t, "", "vault", "session-start", "--", "/usr/bin/claude")
	if err != nil {
		t.Fatalf("session-start: %v", err)
	}
	envMap := map[string]string{}
	for _, kv := range gotEnv {
		k, v, _ := strings.Cut(kv, "=")
		envMap[k] = v
	}
	for i := range 8 {
		if _, ok := envMap["V"+strconv.Itoa(i)]; !ok {
			t.Errorf("expected V%d to be exported", i)
		}
	}
	for _, skipped := range []string{"A_HUGE", "V8", "Z_SMALL"} {
		if _, ok := envMap[skipped]; ok {
			t.Errorf("expected %s to be skipped", skipped)
		}
		if !strings.Contains(stderr, skipped) {
			t.Errorf("stderr = %q, want skipped var name %s", stderr, skipped)
		}
	}
	if strings.Contains(stderr, "small-value") || strings.Contains(stderr, "hhhhhh") {
		t.Fatalf("stderr leaked a secret value: %q", stderr)
	}

	// If exec with merged env fails (e.g. E2BIG), session-start retries once
	// with the original environment.
	var attempts [][]string
	execReplaceFn = func(_ string, _, envv []string) error {
		attempts = append(attempts, envv)
		if len(attempts) == 1 {
			return syscall.E2BIG
		}
		return nil
	}
	_, stderr, err = execCLI(t, "", "vault", "session-start", "--", "/usr/bin/claude")
	if err != nil {
		t.Fatalf("session-start fallback exec failed: %v", err)
	}
	if len(attempts) != 2 {
		t.Fatalf("exec attempts = %d, want 2", len(attempts))
	}
	if !strings.Contains(stderr, "retrying without vault env") {
		t.Fatalf("stderr = %q, want retry notice", stderr)
	}
	for _, kv := range attempts[1] {
		if strings.HasPrefix(kv, "V0=") {
			t.Fatal("fallback exec unexpectedly contained vault env var")
		}
	}

	// If both exec attempts fail, return the error.
	execReplaceFn = func(_ string, _, _ []string) error {
		return errors.New("exec failed")
	}
	if _, _, err := execCLI(t, "", "vault", "session-start", "--", "/usr/bin/claude"); err == nil {
		t.Fatal("expected error when both merged and fallback exec fail")
	}
}

func TestVaultRunDuplicateTargetPathRefused(t *testing.T) {
	ddb := newFakeVaultDDB()
	sess := withFakeVaultSession(t, ddb, "")
	_ = sess.Store.Set(t.Context(), "login/a", []byte("aaa"))
	_ = sess.Store.Set(t.Context(), "login/b", []byte("bbb"))

	dir := t.TempDir()
	path1 := filepath.Join(dir, "auth.json")
	path2 := filepath.Join(dir, "sub", "..", "auth.json")

	_, _, err := execCLI(t, "", "vault", "run",
		"--file", "login/a="+path1,
		"--file", "login/b="+path2,
		"--", "true")
	var exitErr *ExitError
	if !errors.As(err, &exitErr) || exitErr.Code != exitUsage {
		t.Fatalf("duplicate path err = %v, want usage ExitError", err)
	}
	if _, statErr := os.Stat(path1); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("file was restored despite duplicate target path: %v", statErr)
	}

	// Shorthand plus explicit --file targeting the same path is also refused.
	home := t.TempDir()
	t.Setenv("HOME", home)
	codexPath := filepath.Join(home, ".codex", "auth.json")
	_, _, err = execCLI(t, "", "vault", "run", "codex", "--file", "login/other="+codexPath, "--", "true")
	if !errors.As(err, &exitErr) || exitErr.Code != exitUsage {
		t.Fatalf("shorthand duplicate path err = %v, want usage ExitError", err)
	}
}

func TestVaultRunLockedSaveBackUsesTransactWriteAndProtectsLostLock(t *testing.T) {
	ddb := newFakeVaultDDB()
	sess := withFakeVaultSession(t, ddb, "")
	if err := sess.Store.Set(t.Context(), "login/codex", []byte("v1")); err != nil {
		t.Fatal(err)
	}

	// 1. With --lock held, save-back uses TransactWriteItems and succeeds.
	target := filepath.Join(t.TempDir(), "auth.json")
	if _, _, err := execCLI(t, "", "vault", "run", "--lock", "--file", "login/codex="+target, "--", "/bin/sh", "-c", `printf 'v2' > "$1"`, "sh", target); err != nil {
		t.Fatalf("vault run --lock: %v", err)
	}
	if ddb.txWrites != 2 {
		t.Fatalf("txWrites = %d, want 2", ddb.txWrites)
	}
	got, ok, err := sess.Store.Get(t.Context(), "login/codex")
	if err != nil || !ok || string(got) != "v2" {
		t.Fatalf("saved = (%q, %v, %v), want v2", string(got), ok, err)
	}

	// 2. Without --lock, save-back checks for a competing lock.
	txBefore := ddb.txWrites
	if _, _, err := execCLI(t, "", "vault", "run", "--file", "login/codex="+target, "--", "/bin/sh", "-c", `printf 'v2b' > "$1"`, "sh", target); err != nil {
		t.Fatalf("vault run without --lock: %v", err)
	}
	if ddb.txWrites != txBefore+1 {
		t.Fatalf("expected one TransactWriteItems without --lock, got %d", ddb.txWrites-txBefore)
	}

	// 3. With --lock, if another session steals the lock and saves a newer
	// value while the command runs, save-back refuses to overwrite it and
	// writes .unsaved with a clear lock-lost message.
	readyFile := filepath.Join(t.TempDir(), "ready")
	goFile := filepath.Join(t.TempDir(), "go")
	script := `printf 'stale-local-refresh' > "$1"
touch "$2"
while [ ! -f "$3" ]; do sleep 0.01; done`

	type runResult struct {
		stderr string
		err    error
	}
	done := make(chan runResult, 1)
	go func() {
		_, stderr, err := execCLI(t, "", "vault", "run", "--lock", "--file", "login/codex="+target, "--",
			"/bin/sh", "-c", script, "sh", target, readyFile, goFile)
		done <- runResult{stderr: stderr, err: err}
	}()

	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(readyFile); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for command to start")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Simulate lock expiry + takeover + newer save by another session.
	ddb.mu.Lock()
	pk := sess.Store.pk()
	ddb.items[pk][vaultLockPrefix+"login/codex"]["holder"] = &ddbtypes.AttributeValueMemberS{Value: "i-other:999:abcd"}
	ddb.items[pk][vaultItemPrefix+"login/codex"]["value"] = &ddbtypes.AttributeValueMemberB{Value: []byte("newer-other-session")}
	ddb.mu.Unlock()
	if err := os.WriteFile(goFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	res := <-done
	if res.err == nil || !strings.Contains(res.err.Error(), "lock on \"login/codex\" was lost to another session") {
		t.Fatalf("lost-lock err = %v, want lock-lost error", res.err)
	}
	if !strings.Contains(res.stderr, "was lost to another session") || !strings.Contains(res.stderr, ".unsaved") {
		t.Fatalf("stderr = %q, want lock-lost and .unsaved notice", res.stderr)
	}
	// DynamoDB still holds the other session's newer save.
	got, ok, err = sess.Store.Get(t.Context(), "login/codex")
	if err != nil || !ok || string(got) != "newer-other-session" {
		t.Fatalf("vault value = (%q, %v, %v), want newer-other-session preserved", string(got), ok, err)
	}
	// Local edits were saved to .unsaved.
	unsaved, err := os.ReadFile(target + ".unsaved")
	if err != nil || string(unsaved) != "stale-local-refresh" {
		t.Fatalf(".unsaved = (%q, %v), want stale-local-refresh", string(unsaved), err)
	}
}

func TestWritePrivateFilePreservesExistingDirMode(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "shared")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(dir, "netrc")
	if err := writePrivateFile(path, []byte("secret")); err != nil {
		t.Fatalf("writePrivateFile: %v", err)
	}
	if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o755 {
		t.Fatalf("existing dir mode changed to %v (err=%v), want 0755", fi.Mode().Perm(), err)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("file mode = %v (err=%v), want 0600", fi.Mode().Perm(), err)
	}
}

func TestVaultRunSymlinkDotDotUsesKernelPath(t *testing.T) {
	ddb := newFakeVaultDDB()
	sess := withFakeVaultSession(t, ddb, "")
	if err := sess.Store.Set(t.Context(), "login/tool", []byte("from-vault")); err != nil {
		t.Fatal(err)
	}
	if err := sess.Store.Set(t.Context(), "login/root", []byte("root-secret")); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "other", "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("other", "nested"), filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}

	// Uncleaned path through a symlinked directory: the kernel resolves
	// dir/link/../auth.json to dir/other/auth.json, not dir/auth.json.
	symlinkDotDot := dir + string(filepath.Separator) + "link" + string(filepath.Separator) + ".." + string(filepath.Separator) + "auth.json"
	kernelTarget := filepath.Join(dir, "other", "auth.json")
	lexicalTarget := filepath.Join(dir, "auth.json")

	script := `set -e
test "$(cat "$1")" = "from-vault"
printf 'updated-token' > "$1"`
	if _, _, err := execCLI(t, "", "vault", "run",
		"--file", "login/tool="+symlinkDotDot,
		"--", "/bin/sh", "-c", script, "sh", symlinkDotDot); err != nil {
		t.Fatalf("vault run via link/..: %v", err)
	}

	gotKernel, err := os.ReadFile(kernelTarget)
	if err != nil || string(gotKernel) != "updated-token" {
		t.Fatalf("kernel target %s = (%q, %v), want updated-token", kernelTarget, string(gotKernel), err)
	}
	if _, err := os.Stat(lexicalTarget); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lexically cleaned path %s was unexpectedly touched: %v", lexicalTarget, err)
	}
	saved, ok, err := sess.Store.Get(t.Context(), "login/tool")
	if err != nil || !ok || string(saved) != "updated-token" {
		t.Fatalf("saved = (%q, %v, %v), want updated-token", string(saved), ok, err)
	}

	// dir/link/../auth.json and dir/auth.json refer to distinct files and must
	// not be rejected as duplicates.
	if _, _, err := execCLI(t, "", "vault", "run",
		"--file", "login/tool="+symlinkDotDot,
		"--file", "login/root="+lexicalTarget,
		"--", "true"); err != nil {
		t.Fatalf("distinct targets through link/.. and lexical path failed: %v", err)
	}
	gotRoot, err := os.ReadFile(lexicalTarget)
	if err != nil || string(gotRoot) != "root-secret" {
		t.Fatalf("lexical target %s = (%q, %v), want root-secret", lexicalTarget, string(gotRoot), err)
	}
}

func TestVaultRunDuplicateTargetThroughSymlinkedParentRefused(t *testing.T) {
	ddb := newFakeVaultDDB()
	sess := withFakeVaultSession(t, ddb, "")
	_ = sess.Store.Set(t.Context(), "login/a", []byte("aaa"))
	_ = sess.Store.Set(t.Context(), "login/b", []byte("bbb"))

	dir := t.TempDir()
	realDir := filepath.Join(dir, "real")
	if err := os.Mkdir(realDir, 0o700); err != nil {
		t.Fatal(err)
	}
	aliasDir := filepath.Join(dir, "alias")
	if err := os.Symlink(realDir, aliasDir); err != nil {
		t.Fatal(err)
	}

	// real/auth.json and alias/auth.json share the same resolved parent dir.
	realFile := filepath.Join(realDir, "auth.json")
	aliasFile := filepath.Join(aliasDir, "auth.json")
	_, _, err := execCLI(t, "", "vault", "run",
		"--file", "login/a="+realFile,
		"--file", "login/b="+aliasFile,
		"--", "true")
	var exitErr *ExitError
	if !errors.As(err, &exitErr) || exitErr.Code != exitUsage {
		t.Fatalf("symlinked parent duplicate err = %v, want usage ExitError", err)
	}
	if _, statErr := os.Stat(realFile); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("file was restored despite symlinked parent duplicate: %v", statErr)
	}

	// link/../auth.json (with link -> other/nested) and other/auth.json also collide.
	if err := os.MkdirAll(filepath.Join(dir, "other", "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("other", "nested"), filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	otherFile := filepath.Join(dir, "other", "auth.json")
	linkDotDot := dir + string(filepath.Separator) + "link" + string(filepath.Separator) + ".." + string(filepath.Separator) + "auth.json"
	_, _, err = execCLI(t, "", "vault", "run",
		"--file", "login/a="+otherFile,
		"--file", "login/b="+linkDotDot,
		"--", "true")
	if !errors.As(err, &exitErr) || exitErr.Code != exitUsage {
		t.Fatalf("link/.. duplicate err = %v, want usage ExitError", err)
	}
	if _, statErr := os.Stat(otherFile); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("file was restored despite link/.. duplicate: %v", statErr)
	}

	// A symlinked file entry in the same directory is replaced by atomic rename,
	// so distinct entry names in the same parent are not duplicates.
	fileLink := filepath.Join(realDir, "auth-link.json")
	if err := os.Symlink("auth.json", fileLink); err != nil {
		t.Fatal(err)
	}
	if _, _, err := execCLI(t, "", "vault", "run",
		"--file", "login/a="+realFile,
		"--file", "login/b="+fileLink,
		"--", "true"); err != nil {
		t.Fatalf("distinct file entry names in same dir should succeed: %v", err)
	}
	gotA, _ := os.ReadFile(realFile)
	gotB, _ := os.ReadFile(fileLink)
	if string(gotA) != "aaa" || string(gotB) != "bbb" {
		t.Fatalf("restored files = (%q, %q), want (aaa, bbb)", string(gotA), string(gotB))
	}
}

func TestVaultRunLockedSaveBackWaitsForInFlightRenewal(t *testing.T) {
	origRenew := vaultLockRenewEvery
	vaultLockRenewEvery = 10 * time.Millisecond
	t.Cleanup(func() { vaultLockRenewEvery = origRenew })

	ddb := newFakeVaultDDB()
	renewStarted := make(chan struct{})
	releaseRenew := make(chan struct{})
	var startOnce, releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseRenew) }) }
	t.Cleanup(release)
	ddb.onRenew = func() {
		startOnce.Do(func() { close(renewStarted) })
		<-releaseRenew
	}

	sess := withFakeVaultSession(t, ddb, "")
	if err := sess.Store.Set(t.Context(), "login/codex", []byte("v1")); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	target := filepath.Join(dir, "auth.json")
	goFile := filepath.Join(dir, "go")
	exitedFile := filepath.Join(dir, "exited")
	script := `printf 'v2' > "$1"
while [ ! -f "$2" ]; do sleep 0.01; done
touch "$3"`

	type runResult struct {
		stderr string
		err    error
	}
	done := make(chan runResult, 1)
	go func() {
		_, stderr, err := execCLI(t, "", "vault", "run", "--lock",
			"--file", "login/codex="+target,
			"--", "/bin/sh", "-c", script, "sh", target, goFile, exitedFile)
		done <- runResult{stderr: stderr, err: err}
	}()

	select {
	case <-renewStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for lock renewal to start")
	}

	// Let the child command finish while the renewal is still blocked in flight.
	if err := os.WriteFile(goFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(exitedFile); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for child command to exit")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Give runVaultCommand time to reach the post-command stop/wait before
	// releasing the renewal; save-back must not have run while renewal is in flight.
	time.Sleep(30 * time.Millisecond)
	ddb.mu.Lock()
	txWhileRenewing := ddb.txWrites - 1 // exclude the initial Set
	ddb.mu.Unlock()
	if txWhileRenewing != 0 {
		t.Fatalf("TransactWriteItems ran %d times while renewal was in flight, want 0", txWhileRenewing)
	}

	release()

	var res runResult
	select {
	case res = <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for vault run to finish after releasing renewal")
	}
	if res.err != nil {
		t.Fatalf("vault run --lock failed: %v (stderr: %s)", res.err, res.stderr)
	}

	ddb.mu.Lock()
	txWrites := ddb.txWrites - 1
	renews := ddb.renews
	ddb.mu.Unlock()
	if txWrites != 1 || renews == 0 {
		t.Fatalf("txWrites=%d renews=%d, want txWrites=1 and renews>=1", txWrites, renews)
	}
	saved, ok, err := sess.Store.Get(t.Context(), "login/codex")
	if err != nil || !ok || string(saved) != "v2" {
		t.Fatalf("saved = (%q, %v, %v), want v2", string(saved), ok, err)
	}
	if _, err := os.Stat(target + ".unsaved"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected .unsaved file after successful save-back: %v", err)
	}
	// Lock was released after save-back.
	if err := sess.Store.AcquireLock(t.Context(), "login/codex", "holder-after"); err != nil {
		t.Fatalf("lock not released after save-back: %v", err)
	}
}

func TestVaultMutationsRespectExclusiveLease(t *testing.T) {
	sess := withFakeVaultSession(t, newFakeVaultDDB(), "")
	store := sess.Store
	ctx := t.Context()
	const name = "login/tool"
	for _, op := range []string{"set", "rm"} {
		if err := store.Set(ctx, name, []byte("initial")); err != nil {
			t.Fatal(err)
		}
		if err := store.AcquireLock(ctx, name, "first"); err != nil {
			t.Fatal(err)
		}
		if _, _, err := execCLI(t, "changed", "vault", op, name); err == nil || !strings.Contains(err.Error(), "held") {
			t.Fatalf("%s did not report held lock: %v", op, err)
		}
		if got, ok, err := store.Get(ctx, name); err != nil || !ok || string(got) != "initial" {
			t.Fatal("locked item changed")
		}
		later := store.now().Add(vaultLockTTL + time.Second)
		store.now = func() time.Time { return later }
		if _, _, err := execCLI(t, "changed", "vault", op, name); err != nil {
			t.Fatal(err)
		}
		if err := store.SetWithLock(ctx, name, nil, "first"); err == nil {
			t.Fatal("stale holder saved")
		}
		if got, ok, err := store.Get(ctx, name); err != nil || ok != (op == "set") || (ok && string(got) != "changed") {
			t.Fatalf("failed %s after expiry", op)
		}
	}
}
