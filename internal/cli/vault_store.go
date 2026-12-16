package cli

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	ddbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

const (
	maxVaultValueBytes      = 350 * 1024 // 350 KiB (leaves headroom below DynamoDB's 400 KiB item limit)
	maxEnvEntryBytes        = 131072     // Linux MAX_ARG_STRLEN (128 KiB, including NAME= and NUL)
	maxSessionVaultEnvBytes = 1 << 20    // 1 MiB cap on total bytes added by session-start to avoid E2BIG
	vaultItemPrefix         = "item#"
	vaultLockPrefix         = "lock#"
)

var (
	vaultLockTTL        = 30 * time.Minute
	vaultLockRenewEvery = 5 * time.Minute
	vaultLockWaitMax    = 20 * time.Minute
	vaultLockRetryEvery = 5 * time.Second

	vaultNameRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.@/-]{0,199}$`)
	envVarNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

	protectedEnvExact = map[string]bool{
		"BASH_ENV":                     true,
		"ENV":                          true,
		"PROMPT_COMMAND":               true,
		"SHELLOPTS":                    true,
		"BASHOPTS":                     true,
		"PS4":                          true,
		"GOFLAGS":                      true,
		"GOSUMDB":                      true,
		"GONOSUMDB":                    true,
		"GONOSUMCHECK":                 true,
		"GOINSECURE":                   true,
		"NODE_TLS_REJECT_UNAUTHORIZED": true,
		"NODE_OPTIONS":                 true,
		"NODE_EXTRA_CA_CERTS":          true,
		"JAVA_TOOL_OPTIONS":            true,
		"PATH":                         true,
		"HOME":                         true,
		"USER":                         true,
		"SHELL":                        true,
		"PWD":                          true,
		"SESSION_INGRESS_URL":          true,
	}
	protectedEnvPrefixes = []string{
		"LD_",
		"GIT_",
		"SSL_CERT_",
		"PYTHON",
		"PERL5",
		"RUBY",
		"CLAUDE_",
		"CCR_",
		"ANTHROPIC_",
		"SELF_HOSTED_",
		"RUNS_ON_",
	}
)

// validateVaultName enforces item key rules: safe characters, no ".." path
// segments, and valid POSIX identifiers under env/<VAR>.
func validateVaultName(name string) error {
	if !vaultNameRe.MatchString(name) {
		return fmt.Errorf("invalid vault item name %q: must match %s", name, vaultNameRe.String())
	}
	if slices.Contains(strings.Split(name, "/"), "..") {
		return fmt.Errorf("invalid vault item name %q: must not contain '..' segments", name)
	}
	if varName, ok := strings.CutPrefix(name, "env/"); ok {
		if !envVarNameRe.MatchString(varName) {
			return fmt.Errorf("invalid env variable name %q in %q: must match %s", varName, name, envVarNameRe.String())
		}
	}
	return nil
}

// isProtectedEnvVar reports whether session-start must refuse to export varName
// from the user's vault.
func isProtectedEnvVar(varName string) bool {
	if protectedEnvExact[varName] || strings.HasSuffix(varName, "_PROXY") || strings.HasSuffix(varName, "_proxy") || strings.HasSuffix(varName, "_CA_BUNDLE") {
		return true
	}
	for _, prefix := range protectedEnvPrefixes {
		if strings.HasPrefix(varName, prefix) {
			return true
		}
	}
	return false
}

// envEntryBytes returns the byte size of "NAME=value\0" as counted by Linux
// execve's MAX_ARG_STRLEN check.
func envEntryBytes(varName string, valueLen int) int {
	return len(varName) + 1 + valueLen + 1
}

// validateVaultValueSize enforces both the general 350 KiB item cap and the
// 128 KiB Linux execve per-variable cap for env/<VAR> items.
func validateVaultValueSize(name string, valueLen int) error {
	if varName, ok := strings.CutPrefix(name, "env/"); ok {
		if total := envEntryBytes(varName, valueLen); total > maxEnvEntryBytes {
			return fmt.Errorf("vault item %q is %d bytes as NAME=value\\0 (maximum for an environment variable is %d bytes)", name, total, maxEnvEntryBytes)
		}
	}
	if valueLen > maxVaultValueBytes {
		return fmt.Errorf("vault item %q is %d bytes (maximum is %d bytes)", name, valueLen, maxVaultValueBytes)
	}
	return nil
}

type vaultDDBAPI interface {
	GetItem(context.Context, *dynamodb.GetItemInput, ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error)
	PutItem(context.Context, *dynamodb.PutItemInput, ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error)
	DeleteItem(context.Context, *dynamodb.DeleteItemInput, ...func(*dynamodb.Options)) (*dynamodb.DeleteItemOutput, error)
	Query(context.Context, *dynamodb.QueryInput, ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error)
	TransactWriteItems(context.Context, *dynamodb.TransactWriteItemsInput, ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error)
}

type vaultItemMeta struct {
	Name      string `json:"name"`
	Size      int    `json:"size"`
	UpdatedAt string `json:"updated_at"`
	UpdatedBy string `json:"updated_by,omitempty"`
}

type vaultStore struct {
	ddb        vaultDDBAPI
	table      string
	user       string
	instanceID string
	now        func() time.Time
}

func newVaultStore(ddb vaultDDBAPI, table, user, instanceID string) *vaultStore {
	return &vaultStore{
		ddb:        ddb,
		table:      table,
		user:       user,
		instanceID: instanceID,
		now:        time.Now,
	}
}

func (s *vaultStore) pk() string { return "user#" + s.user }

func (s *vaultStore) List(ctx context.Context) ([]vaultItemMeta, error) {
	items, err := s.queryPrefix(ctx, vaultItemPrefix)
	if err != nil {
		return nil, err
	}
	out := make([]vaultItemMeta, 0, len(items))
	for _, item := range items {
		sk := attrString(item["sk"])
		name, ok := strings.CutPrefix(sk, vaultItemPrefix)
		if !ok {
			continue
		}
		out = append(out, vaultItemMeta{
			Name:      name,
			Size:      len(attrBytes(item["value"])),
			UpdatedAt: attrString(item["updated_at"]),
			UpdatedBy: attrString(item["updated_by"]),
		})
	}
	slices.SortFunc(out, func(a, b vaultItemMeta) int {
		return strings.Compare(a.Name, b.Name)
	})
	return out, nil
}

func (s *vaultStore) ListEnv(ctx context.Context) (map[string][]byte, error) {
	items, err := s.queryPrefix(ctx, vaultItemPrefix+"env/")
	if err != nil {
		return nil, err
	}
	out := make(map[string][]byte, len(items))
	for _, item := range items {
		sk := attrString(item["sk"])
		varName, ok := strings.CutPrefix(sk, vaultItemPrefix+"env/")
		if !ok || varName == "" {
			continue
		}
		out[varName] = attrBytes(item["value"])
	}
	return out, nil
}

func (s *vaultStore) queryPrefix(ctx context.Context, skPrefix string) ([]map[string]ddbtypes.AttributeValue, error) {
	var (
		items    []map[string]ddbtypes.AttributeValue
		startKey map[string]ddbtypes.AttributeValue
	)
	for {
		out, err := s.ddb.Query(ctx, &dynamodb.QueryInput{
			TableName:              aws.String(s.table),
			KeyConditionExpression: aws.String("pk = :pk AND begins_with(sk, :prefix)"),
			ExpressionAttributeValues: map[string]ddbtypes.AttributeValue{
				":pk":     &ddbtypes.AttributeValueMemberS{Value: s.pk()},
				":prefix": &ddbtypes.AttributeValueMemberS{Value: skPrefix},
			},
			ExclusiveStartKey: startKey,
		})
		if err != nil {
			return nil, fmt.Errorf("list vault items: %w", err)
		}
		items = append(items, out.Items...)
		if len(out.LastEvaluatedKey) == 0 {
			break
		}
		startKey = out.LastEvaluatedKey
	}
	return items, nil
}

func (s *vaultStore) Get(ctx context.Context, name string) ([]byte, bool, error) {
	if err := validateVaultName(name); err != nil {
		return nil, false, err
	}
	out, err := s.ddb.GetItem(ctx, &dynamodb.GetItemInput{
		TableName: aws.String(s.table),
		Key: map[string]ddbtypes.AttributeValue{
			"pk": &ddbtypes.AttributeValueMemberS{Value: s.pk()},
			"sk": &ddbtypes.AttributeValueMemberS{Value: vaultItemPrefix + name},
		},
		ConsistentRead: aws.Bool(true),
	})
	if err != nil {
		return nil, false, fmt.Errorf("get vault item %q: %w", name, err)
	}
	if len(out.Item) == 0 {
		return nil, false, nil
	}
	return attrBytes(out.Item["value"]), true, nil
}

func (s *vaultStore) buildVaultItem(name string, value []byte) map[string]ddbtypes.AttributeValue {
	return map[string]ddbtypes.AttributeValue{
		"pk":         &ddbtypes.AttributeValueMemberS{Value: s.pk()},
		"sk":         &ddbtypes.AttributeValueMemberS{Value: vaultItemPrefix + name},
		"value":      &ddbtypes.AttributeValueMemberB{Value: value},
		"updated_at": &ddbtypes.AttributeValueMemberS{Value: s.now().UTC().Format(time.RFC3339)},
		"updated_by": &ddbtypes.AttributeValueMemberS{Value: s.instanceID},
	}
}

func (s *vaultStore) Set(ctx context.Context, name string, value []byte) error {
	return s.SetWithLock(ctx, name, value, "")
}

func (s *vaultStore) SetWithLock(ctx context.Context, name string, value []byte, holder string) error {
	if err := validateVaultName(name); err != nil {
		return err
	}
	if err := validateVaultValueSize(name, len(value)); err != nil {
		return err
	}
	return s.mutate(ctx, name, holder, ddbtypes.TransactWriteItem{Put: &ddbtypes.Put{
		TableName: aws.String(s.table),
		Item:      s.buildVaultItem(name, value),
	}})
}

func (s *vaultStore) Delete(ctx context.Context, name string) error {
	if err := validateVaultName(name); err != nil {
		return err
	}
	return s.mutate(ctx, name, "", ddbtypes.TransactWriteItem{Delete: &ddbtypes.Delete{
		TableName: aws.String(s.table),
		Key: map[string]ddbtypes.AttributeValue{
			"pk": &ddbtypes.AttributeValueMemberS{Value: s.pk()},
			"sk": &ddbtypes.AttributeValueMemberS{Value: vaultItemPrefix + name},
		},
	}})
}

func (s *vaultStore) mutate(ctx context.Context, name, holder string, write ddbtypes.TransactWriteItem) error {
	key := map[string]ddbtypes.AttributeValue{
		"pk": &ddbtypes.AttributeValueMemberS{Value: s.pk()},
		"sk": &ddbtypes.AttributeValueMemberS{Value: vaultLockPrefix + name},
	}
	var lock ddbtypes.TransactWriteItem
	if holder == "" {
		// Clear an expired lease atomically so its holder cannot renew or save over us.
		lock.Delete = &ddbtypes.Delete{
			TableName: aws.String(s.table), Key: key,
			ConditionExpression: aws.String("attribute_not_exists(pk) OR expires_at < :now"),
			ExpressionAttributeValues: map[string]ddbtypes.AttributeValue{
				":now": &ddbtypes.AttributeValueMemberN{Value: strconv.FormatInt(s.now().Unix(), 10)},
			},
		}
	} else {
		lock.ConditionCheck = &ddbtypes.ConditionCheck{
			TableName: aws.String(s.table), Key: key,
			ConditionExpression: aws.String("holder = :holder"),
			ExpressionAttributeValues: map[string]ddbtypes.AttributeValue{
				":holder": &ddbtypes.AttributeValueMemberS{Value: holder},
			},
		}
	}
	_, err := s.ddb.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{
		TransactItems: []ddbtypes.TransactWriteItem{lock, write},
	})
	if err != nil {
		var txErr *ddbtypes.TransactionCanceledException
		if errors.As(err, &txErr) && len(txErr.CancellationReasons) > 0 && aws.ToString(txErr.CancellationReasons[0].Code) == "ConditionalCheckFailed" {
			if holder == "" {
				return fmt.Errorf("lock on %q is held by another session", name)
			}
			return fmt.Errorf("lock on %q was lost to another session", name)
		}
		return fmt.Errorf("update vault item %q: %w", name, err)
	}
	return nil
}

// AcquireLock takes an exclusive per-item lock (free, expired, or already ours),
// retrying for up to vaultLockWaitMax before failing.
func (s *vaultStore) AcquireLock(ctx context.Context, name, holder string) error {
	if err := validateVaultName(name); err != nil {
		return err
	}
	waitDeadline := time.Now().Add(vaultLockWaitMax)
	for {
		nowSec := s.now().Unix()
		expiresAt := nowSec + int64(vaultLockTTL/time.Second)
		ttl := expiresAt + 3600
		_, err := s.ddb.PutItem(ctx, &dynamodb.PutItemInput{
			TableName: aws.String(s.table),
			Item: map[string]ddbtypes.AttributeValue{
				"pk":         &ddbtypes.AttributeValueMemberS{Value: s.pk()},
				"sk":         &ddbtypes.AttributeValueMemberS{Value: vaultLockPrefix + name},
				"holder":     &ddbtypes.AttributeValueMemberS{Value: holder},
				"expires_at": &ddbtypes.AttributeValueMemberN{Value: strconv.FormatInt(expiresAt, 10)},
				"ttl":        &ddbtypes.AttributeValueMemberN{Value: strconv.FormatInt(ttl, 10)},
			},
			ConditionExpression: aws.String("attribute_not_exists(pk) OR expires_at < :now OR holder = :holder"),
			ExpressionAttributeValues: map[string]ddbtypes.AttributeValue{
				":now":    &ddbtypes.AttributeValueMemberN{Value: strconv.FormatInt(nowSec, 10)},
				":holder": &ddbtypes.AttributeValueMemberS{Value: holder},
			},
		})
		if err == nil {
			return nil
		}
		var condErr *ddbtypes.ConditionalCheckFailedException
		if !errors.As(err, &condErr) {
			return fmt.Errorf("acquire lock on %q: %w", name, err)
		}
		remaining := time.Until(waitDeadline)
		if remaining <= 0 {
			return s.lockHeldError(ctx, name)
		}
		wait := min(vaultLockRetryEvery, remaining)
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return fmt.Errorf("waiting for lock on %q: %w", name, ctx.Err())
		case <-t.C:
		}
	}
}

func (s *vaultStore) lockHeldError(ctx context.Context, name string) error {
	out, err := s.ddb.GetItem(ctx, &dynamodb.GetItemInput{
		TableName: aws.String(s.table),
		Key: map[string]ddbtypes.AttributeValue{
			"pk": &ddbtypes.AttributeValueMemberS{Value: s.pk()},
			"sk": &ddbtypes.AttributeValueMemberS{Value: vaultLockPrefix + name},
		},
		ConsistentRead: aws.Bool(true),
	})
	if err == nil && len(out.Item) > 0 {
		if holder := attrString(out.Item["holder"]); holder != "" {
			return fmt.Errorf("lock on %q is held by %s", name, holder)
		}
	}
	return fmt.Errorf("lock on %q is held by another session", name)
}

func (s *vaultStore) RenewLock(ctx context.Context, name, holder string) error {
	nowSec := s.now().Unix()
	expiresAt := nowSec + int64(vaultLockTTL/time.Second)
	ttl := expiresAt + 3600
	_, err := s.ddb.PutItem(ctx, &dynamodb.PutItemInput{
		TableName: aws.String(s.table),
		Item: map[string]ddbtypes.AttributeValue{
			"pk":         &ddbtypes.AttributeValueMemberS{Value: s.pk()},
			"sk":         &ddbtypes.AttributeValueMemberS{Value: vaultLockPrefix + name},
			"holder":     &ddbtypes.AttributeValueMemberS{Value: holder},
			"expires_at": &ddbtypes.AttributeValueMemberN{Value: strconv.FormatInt(expiresAt, 10)},
			"ttl":        &ddbtypes.AttributeValueMemberN{Value: strconv.FormatInt(ttl, 10)},
		},
		ConditionExpression: aws.String("holder = :holder"),
		ExpressionAttributeValues: map[string]ddbtypes.AttributeValue{
			":holder": &ddbtypes.AttributeValueMemberS{Value: holder},
		},
	})
	if err != nil {
		return fmt.Errorf("renew lock on %q: %w", name, err)
	}
	return nil
}

func (s *vaultStore) ReleaseLock(ctx context.Context, name, holder string) error {
	_, err := s.ddb.DeleteItem(ctx, &dynamodb.DeleteItemInput{
		TableName: aws.String(s.table),
		Key: map[string]ddbtypes.AttributeValue{
			"pk": &ddbtypes.AttributeValueMemberS{Value: s.pk()},
			"sk": &ddbtypes.AttributeValueMemberS{Value: vaultLockPrefix + name},
		},
		ConditionExpression: aws.String("holder = :holder"),
		ExpressionAttributeValues: map[string]ddbtypes.AttributeValue{
			":holder": &ddbtypes.AttributeValueMemberS{Value: holder},
		},
	})
	var condErr *ddbtypes.ConditionalCheckFailedException
	if errors.As(err, &condErr) {
		return nil
	}
	return err
}

func attrString(av ddbtypes.AttributeValue) string {
	if s, ok := av.(*ddbtypes.AttributeValueMemberS); ok {
		return s.Value
	}
	return ""
}

func attrBytes(av ddbtypes.AttributeValue) []byte {
	if b, ok := av.(*ddbtypes.AttributeValueMemberB); ok {
		return b.Value
	}
	return nil
}
