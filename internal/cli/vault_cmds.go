package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
)

const (
	sessionStartTimeout = 15 * time.Second

	// AnnotationNoAWSConfig marks commands (and their subcommands) that build
	// their own AWS clients and must not fail when shared AWS config loading
	// fails (for example, an unset AWS_PROFILE in a sandbox).
	AnnotationNoAWSConfig = "runs-on/no-aws-config"
)

// SkipsAWSConfig reports whether args resolve to a command that does not use
// the default AWS SDK config (roc vault and roc whoami).
func SkipsAWSConfig(root *cobra.Command, args []string) bool {
	cmd, _, err := root.Find(args)
	if err != nil || cmd == nil {
		return false
	}
	for c := cmd; c != nil; c = c.Parent() {
		if c.Annotations[AnnotationNoAWSConfig] == "true" {
			return true
		}
	}
	return false
}

// execReplaceFn is swapped in unit tests so session-start can be tested without
// replacing the test process.
var execReplaceFn = execReplace

type vaultFileSpec struct {
	Item string
	Path string
}

type vaultShorthand struct {
	Files []vaultFileSpec
	Lock  bool
}

var vaultShorthands = map[string]vaultShorthand{
	"codex": {
		Files: []vaultFileSpec{{Item: "login/codex", Path: "~/.codex/auth.json"}},
		Lock:  true,
	},
	"agy": {
		Files: []vaultFileSpec{{Item: "login/agy", Path: "~/.gemini/antigravity-cli/antigravity-oauth-token"}},
		Lock:  false,
	},
}

func vaultStackAndRegion(cmd *cobra.Command) (string, string) {
	stackName, _ := cmd.Flags().GetString("stack")
	region, _ := cmd.Flags().GetString("region")
	return stackName, region
}

// NewWhoamiCmd prints the authenticated vault identity for the current session.
func NewWhoamiCmd(_ *Stack) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:         "whoami",
		Short:       "Show who this session is signed in as for the RunsOn vault",
		Annotations: map[string]string{AnnotationNoAWSConfig: "true"},
		Args:        cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			stackName, region := vaultStackAndRegion(cmd)
			sess, err := openVaultSessionFn(cmd.Context(), stackName, region)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if asJSON {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				return enc.Encode(struct {
					User   string `json:"user"`
					Email  string `json:"email,omitempty"`
					Stack  string `json:"stack"`
					Source string `json:"source"`
				}{
					User:   sess.User,
					Email:  sess.Email,
					Stack:  sess.Stack,
					Source: "claude-session",
				})
			}
			person := sess.User
			if sess.Email != "" {
				person = sess.Email
			}
			fmt.Fprintf(out, "%s (stack: %s)\n", person, sess.Stack)
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "output as JSON")
	return cmd
}

// NewVaultCmd manages the current person's RunsOn vault items.
func NewVaultCmd(stack *Stack) *cobra.Command {
	cmd := &cobra.Command{
		Use:         "vault",
		Short:       "Manage your personal RunsOn vault items",
		Annotations: map[string]string{AnnotationNoAWSConfig: "true"},
		Long: `Store and use personal environment variables and login files across your
Claude Code sessions on a RunsOn v4 stack.

Each session lists and exports allowed env/<VAR> items. Protected names are refused.
Other items (such as login/codex) can be restored around a command with
roc vault run.`,
	}
	cmd.AddCommand(
		newVaultListCmd(stack),
		newVaultGetCmd(stack),
		newVaultSetCmd(stack),
		newVaultRmCmd(stack),
		newVaultRunCmd(stack),
		newVaultSessionStartCmd(stack),
	)
	return cmd
}

func newVaultListCmd(_ *Stack) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:     "ls",
		Aliases: []string{"list"},
		Short:   "List vault item names, sizes and update times (never values)",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			stackName, region := vaultStackAndRegion(cmd)
			sess, err := openVaultSessionFn(cmd.Context(), stackName, region)
			if err != nil {
				return err
			}
			items, err := sess.Store.List(cmd.Context())
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if asJSON {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				return enc.Encode(items)
			}
			tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "NAME\tSIZE\tUPDATED\tUPDATED BY")
			for _, item := range items {
				updated := item.UpdatedAt
				if updated == "" {
					updated = "-"
				}
				by := item.UpdatedBy
				if by == "" {
					by = "-"
				}
				fmt.Fprintf(tw, "%s\t%d\t%s\t%s\n", item.Name, item.Size, updated, by)
			}
			return tw.Flush()
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "output as JSON")
	return cmd
}

func newVaultGetCmd(_ *Stack) *cobra.Command {
	return &cobra.Command{
		Use:   "get NAME",
		Short: "Print a vault item's raw value to stdout",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateVaultName(args[0]); err != nil {
				return usageError("%v", err)
			}
			stackName, region := vaultStackAndRegion(cmd)
			sess, err := openVaultSessionFn(cmd.Context(), stackName, region)
			if err != nil {
				return err
			}
			val, ok, err := sess.Store.Get(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("vault item %q not found", args[0])
			}
			_, err = cmd.OutOrStdout().Write(val)
			return err
		},
	}
}

func newVaultSetCmd(_ *Stack) *cobra.Command {
	var filePath string
	cmd := &cobra.Command{
		Use:   "set NAME",
		Short: "Store a vault item from --file or stdin",
		Long: `Store a vault item without passing the secret on the command line.
Reads raw bytes from --file PATH or stdin. Maximum size is 350 KiB.
An env/ item drops one trailing newline, so that echo and <<< store the
value itself.`,
		Example: `  echo "$TOKEN" | roc vault set env/NPM_TOKEN
  roc vault set login/codex --file ~/.codex/auth.json`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			if err := validateVaultName(name); err != nil {
				return usageError("%v", err)
			}
			if variable, ok := strings.CutPrefix(name, "env/"); ok && isProtectedEnvVar(variable) {
				return usageError("cannot set protected environment variable %q", variable)
			}
			stackName, region := vaultStackAndRegion(cmd)
			sess, err := openVaultSessionFn(cmd.Context(), stackName, region)
			if err != nil {
				return err
			}
			var data []byte
			if filePath != "" {
				expanded, err := expandHomePath(filePath)
				if err != nil {
					return err
				}
				data, err = readBoundedVaultFile(expanded, name)
				if err != nil {
					return err
				}
			} else {
				data, err = readBoundedVaultValue(cmd.InOrStdin(), name)
				if err != nil {
					return err
				}
			}
			if strings.HasPrefix(name, "env/") {
				// A variable holds the value, not the line that carried it.
				data = bytes.TrimSuffix(bytes.TrimSuffix(data, []byte("\n")), []byte("\r"))
			}
			if err := sess.Store.Set(cmd.Context(), name, data); err != nil {
				return err
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "Saved %s (%d bytes).\n", name, len(data))
			return nil
		},
	}
	cmd.Flags().StringVar(&filePath, "file", "", "read the item's value from this file")
	return cmd
}

func newVaultRmCmd(_ *Stack) *cobra.Command {
	return &cobra.Command{
		Use:     "rm NAME",
		Aliases: []string{"delete", "unset"},
		Short:   "Delete a vault item",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateVaultName(args[0]); err != nil {
				return usageError("%v", err)
			}
			stackName, region := vaultStackAndRegion(cmd)
			sess, err := openVaultSessionFn(cmd.Context(), stackName, region)
			if err != nil {
				return err
			}
			if err := sess.Store.Delete(cmd.Context(), args[0]); err != nil {
				return err
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "Deleted %s.\n", args[0])
			return nil
		},
	}
}

func newVaultRunCmd(_ *Stack) *cobra.Command {
	var (
		fileFlags []string
		lock      bool
	)
	cmd := &cobra.Command{
		Use:   "run [--file NAME=PATH]... [--lock] [SHORTHAND] -- CMD [ARGS...]",
		Short: "Restore vault files, run a command, and save changes back",
		Long: `Restore vault items to local files (0600, parent dirs 0700), run CMD with
stdin/stdout/stderr attached and signals forwarded, then save back any restored
file whose content changed (even if CMD fails or is interrupted).

Built-in shorthands:
  codex   --file login/codex=~/.codex/auth.json --lock
  agy     --file login/agy=~/.gemini/antigravity-cli/antigravity-oauth-token`,
		Example: `  roc vault run codex -- codex exec "fix the build"
  roc vault run agy -- agy --help
  roc vault run --file login/gh=~/.config/gh/hosts.yml -- gh pr status`,
		RunE: func(cmd *cobra.Command, args []string) error {
			dash := cmd.ArgsLenAtDash()
			if dash < 0 || dash >= len(args) {
				return usageError("specify the command to run after --")
			}
			beforeDash := args[:dash]
			cmdArgs := args[dash:]

			var specs []vaultFileSpec
			useLock := lock
			switch len(beforeDash) {
			case 0:
			case 1:
				sh, ok := vaultShorthands[beforeDash[0]]
				if !ok {
					return usageError("unknown vault run shorthand %q (known: codex, agy)", beforeDash[0])
				}
				specs = append(specs, sh.Files...)
				if sh.Lock {
					useLock = true
				}
			default:
				return usageError("expected at most one shorthand before --, got %d arguments", len(beforeDash))
			}

			for _, raw := range fileFlags {
				spec, err := parseVaultFileFlag(raw)
				if err != nil {
					return usageError("%v", err)
				}
				specs = append(specs, spec)
			}
			if len(specs) == 0 {
				return usageError("specify at least one --file NAME=PATH or a shorthand (codex, agy)")
			}

			resolved := make([]resolvedVaultFile, 0, len(specs))
			seenPaths := make(map[string]string, len(specs))
			for _, sp := range specs {
				if err := validateVaultName(sp.Item); err != nil {
					return usageError("%v", err)
				}
				expanded, err := expandHomePath(sp.Path)
				if err != nil {
					return err
				}
				pathKey, err := vaultTargetPathKey(expanded)
				if err != nil {
					return fmt.Errorf("resolve path %q: %w", sp.Path, err)
				}
				if prevItem, dup := seenPaths[pathKey]; dup {
					return usageError("duplicate target path %s for vault items %q and %q", pathKey, prevItem, sp.Item)
				}
				seenPaths[pathKey] = sp.Item
				resolved = append(resolved, resolvedVaultFile{Item: sp.Item, Path: expanded})
			}

			// Refuse to overwrite an unresolved .unsaved recovery file.
			for _, f := range resolved {
				unsaved := f.Path + ".unsaved"
				if _, err := os.Stat(unsaved); err == nil {
					return fmt.Errorf("refusing to restore %s: %s exists from an earlier failed save (run `roc vault set %s --file %s` then remove it)", f.Path, unsaved, f.Item, unsaved)
				}
			}

			stackName, region := vaultStackAndRegion(cmd)
			sess, err := openVaultSessionFn(cmd.Context(), stackName, region)
			if err != nil {
				return err
			}

			return runVaultCommand(cmd, sess, resolved, useLock, cmdArgs)
		},
	}
	cmd.Flags().StringArrayVar(&fileFlags, "file", nil, "restore and save back NAME=PATH (repeatable)")
	cmd.Flags().BoolVar(&lock, "lock", false, "hold an exclusive per-item lock while the command runs")
	return cmd
}

type resolvedVaultFile struct {
	Item           string
	Path           string
	InitialExisted bool
	InitialHash    [32]byte
}

func runVaultCommand(cmd *cobra.Command, sess *vaultSession, files []resolvedVaultFile, useLock bool, cmdArgs []string) error {
	ctx := cmd.Context()
	stderr := cmd.ErrOrStderr()

	// Acquire locks in sorted item-name order to prevent deadlocks.
	var (
		holder          string
		stopLockRenewal func()
	)
	if useLock {
		holder = makeLockHolder(sess.InstanceID)
		names := make([]string, 0, len(files))
		seen := map[string]bool{}
		for _, f := range files {
			if !seen[f.Item] {
				seen[f.Item] = true
				names = append(names, f.Item)
			}
		}
		slices.Sort(names)
		var lockedItems []string
		defer func() {
			relCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			for _, name := range lockedItems {
				if err := sess.Store.ReleaseLock(relCtx, name, holder); err != nil {
					fmt.Fprintf(stderr, "RunsOn vault: failed to release lock on %s: %v\n", name, err)
				}
			}
		}()
		for _, name := range names {
			if err := sess.Store.AcquireLock(ctx, name, holder); err != nil {
				return err
			}
			lockedItems = append(lockedItems, name)
		}
		renewCtx, stopRenew := context.WithCancel(ctx)
		renewDone := make(chan struct{})
		stopLockRenewal = func() {
			stopRenew()
			<-renewDone
		}
		defer stopLockRenewal()
		go func() {
			defer close(renewDone)
			t := time.NewTicker(vaultLockRenewEvery)
			defer t.Stop()
			for {
				select {
				case <-renewCtx.Done():
					return
				case <-t.C:
					for _, name := range lockedItems {
						if renewCtx.Err() != nil {
							return
						}
						rctx, cancel := context.WithTimeout(renewCtx, 15*time.Second)
						err := sess.Store.RenewLock(rctx, name, holder)
						cancel()
						if err != nil && renewCtx.Err() == nil {
							fmt.Fprintf(stderr, "RunsOn vault: failed to renew lock on %s: %v\n", name, err)
						}
					}
				}
			}
		}()
	}

	// Restore each item from the vault.
	for i := range files {
		val, found, err := sess.Store.Get(ctx, files[i].Item)
		if err != nil {
			return err
		}
		if found {
			if err := writePrivateFile(files[i].Path, val); err != nil {
				return fmt.Errorf("restore %s to %s: %w", files[i].Item, files[i].Path, err)
			}
			files[i].InitialExisted = true
			files[i].InitialHash = sha256.Sum256(val)
		} else if existing, err := os.ReadFile(files[i].Path); err == nil {
			files[i].InitialExisted = true
			files[i].InitialHash = sha256.Sum256(existing)
		}
	}

	exitCode, runErr := runAttachedCommand(cmd, cmdArgs)

	// Stop lease renewal before transactional save-back so an in-flight renewal
	// PutItem on lock#<name> cannot trigger a DynamoDB TransactionConflict.
	if stopLockRenewal != nil {
		stopLockRenewal()
	}

	// Save back every file whose content changed, even if the command failed or
	// was interrupted.
	saveCtx, saveCancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer saveCancel()
	var saveErr error
	for _, f := range files {
		data, err := os.ReadFile(f.Path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			fmt.Fprintf(stderr, "RunsOn vault: could not read %s for save-back: %v\n", f.Path, err)
			if saveErr == nil {
				saveErr = err
			}
			continue
		}
		hash := sha256.Sum256(data)
		if f.InitialExisted && hash == f.InitialHash {
			continue
		}
		var setErr error
		if useLock {
			setErr = sess.Store.SetWithLock(saveCtx, f.Item, data, holder)
		} else {
			setErr = sess.Store.Set(saveCtx, f.Item, data)
		}
		if setErr != nil {
			unsaved := f.Path + ".unsaved"
			if werr := writePrivateFile(unsaved, data); werr != nil {
				fmt.Fprintf(stderr, "RunsOn vault: failed to save %s (%v) and failed to write %s (%v); keeping %s in place\n", f.Item, setErr, unsaved, werr, f.Path)
			} else {
				fmt.Fprintf(stderr, "RunsOn vault: failed to save %s (%v); kept %s and wrote %s\n", f.Item, setErr, f.Path, unsaved)
			}
			if saveErr == nil {
				saveErr = setErr
			}
		}
	}

	if runErr != nil {
		return runErr
	}
	if exitCode != 0 {
		return &ExitError{Code: exitCode}
	}
	return saveErr
}

func runAttachedCommand(cmd *cobra.Command, cmdArgs []string) (int, error) {
	child := exec.Command(cmdArgs[0], cmdArgs[1:]...)
	child.Stdin = cmd.InOrStdin()
	child.Stdout = cmd.OutOrStdout()
	child.Stderr = cmd.ErrOrStderr()
	if err := child.Start(); err != nil {
		return 0, err
	}

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	done := make(chan struct{})
	go func() {
		for {
			select {
			case sig := <-sigCh:
				if child.Process != nil {
					_ = child.Process.Signal(sig)
				}
			case <-done:
				return
			}
		}
	}()

	err := child.Wait()
	close(done)
	signal.Stop(sigCh)

	if err == nil {
		return 0, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if code := exitErr.ExitCode(); code >= 0 {
			return code, nil
		}
		if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal()), nil
		}
		return 1, nil
	}
	return 0, err
}

func newVaultSessionStartCmd(_ *Stack) *cobra.Command {
	return &cobra.Command{
		Use:    "session-start -- CMD [ARGS...]",
		Short:  "Pin the sandbox, load env/* vault items, and exec CMD",
		Hidden: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			dash := cmd.ArgsLenAtDash()
			var cmdArgs []string
			if dash >= 0 {
				cmdArgs = args[dash:]
			} else {
				cmdArgs = args
			}
			if len(cmdArgs) == 0 {
				return usageError("session-start requires CMD after --")
			}

			baseEnv := os.Environ()
			stackName, region := vaultStackAndRegion(cmd)
			sess, err := pinSession(cmd.Context(), stackName, region)
			if err != nil {
				return err
			}
			mergedEnv, changed := loadSessionVaultEnv(cmd.Context(), sess, baseEnv, cmd.ErrOrStderr())
			err = execReplaceFn(cmdArgs[0], cmdArgs, mergedEnv)
			if err != nil && changed {
				fmt.Fprintf(cmd.ErrOrStderr(), "RunsOn vault: exec with vault env failed (%v); retrying without vault env\n", err)
				return execReplaceFn(cmdArgs[0], cmdArgs, baseEnv)
			}
			return err
		},
	}
}

// pinSession runs in sandboxd's exec wrapper, where the session token
// first becomes available. An agent gets a pin but no vault credentials.
func pinSession(ctx context.Context, stackName, region string) (*vaultSession, error) {
	for attempt := range 3 {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Second << (attempt - 1)):
			}
		}
		try, cancel := context.WithTimeout(ctx, sessionStartTimeout)
		sess, err := openVaultSessionFn(try, stackName, region)
		cancel()
		if errors.Is(err, errAgentPinned) {
			return nil, nil
		}
		if err == nil && sess != nil {
			return sess, nil
		}
		if errors.Is(err, errNotInClaudeSession) {
			return nil, fmt.Errorf("RunsOn vault: %w, refusing to start session", err)
		}
	}
	return nil, errors.New("RunsOn vault: could not pin sandbox after three attempts, refusing to start session")
}

// Vault exports are optional once the broker has confirmed the pin.
func loadSessionVaultEnv(ctx context.Context, sess *vaultSession, baseEnv []string, stderr io.Writer) ([]string, bool) {
	if sess == nil {
		return baseEnv, false
	}
	ctx, cancel := context.WithTimeout(ctx, sessionStartTimeout)
	defer cancel()
	items, err := sess.Store.ListEnv(ctx)
	if err != nil {
		fmt.Fprintf(stderr, "RunsOn vault: %v\n", err)
		return baseEnv, false
	}

	names := make([]string, 0, len(items))
	for name := range items {
		names = append(names, name)
	}
	slices.Sort(names)

	var (
		exported         []string
		skippedProtected []string
		skippedOversize  []string
		addedBytes       int
		budgetExhausted  bool
	)
	allowed := map[string]string{}
	for _, name := range names {
		raw := items[name]
		if !envVarNameRe.MatchString(name) || isProtectedEnvVar(name) || bytes.IndexByte(raw, 0) >= 0 {
			skippedProtected = append(skippedProtected, sandboxText(name))
			continue
		}
		entrySize := envEntryBytes(name, len(raw))
		if entrySize > maxEnvEntryBytes {
			skippedOversize = append(skippedOversize, name)
			continue
		}
		if budgetExhausted || addedBytes+entrySize > maxSessionVaultEnvBytes {
			budgetExhausted = true
			skippedOversize = append(skippedOversize, name)
			continue
		}
		addedBytes += entrySize
		allowed[name] = string(raw)
		exported = append(exported, name)
	}
	if len(skippedProtected) > 0 {
		fmt.Fprintf(stderr, "RunsOn vault: skipped protected env vars: %s\n", strings.Join(skippedProtected, ", "))
	}
	if len(skippedOversize) > 0 {
		fmt.Fprintf(stderr, "RunsOn vault: skipped oversized env vars: %s\n", strings.Join(skippedOversize, ", "))
	}
	if len(allowed) == 0 {
		return baseEnv, false
	}
	fmt.Fprintf(stderr, "RunsOn vault: exported env vars: %s\n", strings.Join(exported, ", "))
	return mergeEnv(baseEnv, allowed), true
}

func mergeEnv(base []string, overrides map[string]string) []string {
	out := make([]string, 0, len(base)+len(overrides))
	seen := make(map[string]bool, len(overrides))
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		if v, ok := overrides[k]; ok {
			out = append(out, k+"="+v)
			seen[k] = true
			continue
		}
		out = append(out, kv)
	}
	extra := make([]string, 0, len(overrides))
	for k := range overrides {
		if !seen[k] {
			extra = append(extra, k)
		}
	}
	slices.Sort(extra)
	for _, k := range extra {
		out = append(out, k+"="+overrides[k])
	}
	return out
}

func parseVaultFileFlag(raw string) (vaultFileSpec, error) {
	item, path, ok := strings.Cut(raw, "=")
	item, path = strings.TrimSpace(item), strings.TrimSpace(path)
	if !ok || item == "" || path == "" {
		return vaultFileSpec{}, fmt.Errorf("invalid --file %q: want NAME=PATH", raw)
	}
	return vaultFileSpec{Item: item, Path: path}, nil
}

func expandHomePath(p string) (string, error) {
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("expand %q: %w", p, err)
		}
		if p == "~" {
			return home, nil
		}
		// Avoid filepath.Join so ".." segments after symlinks are not lexically collapsed.
		return strings.TrimRight(home, string(filepath.Separator)) + string(filepath.Separator) + p[2:], nil
	}
	return p, nil
}

// splitRawPath splits path into its uncleaned parent directory and final name
// without collapsing ".." across symlink components.
func splitRawPath(path string) (dir, base string) {
	dir, base = filepath.Split(path)
	if dir == "" {
		return ".", base
	}
	trimmed := strings.TrimRight(dir, string(filepath.Separator))
	if trimmed == "" {
		return string(filepath.Separator), base
	}
	return trimmed, base
}

// vaultTargetPathKey returns a comparison key for duplicate-target detection.
// It resolves symlinks in the target's parent directory while keeping the final
// file name as given (atomic rename replaces that directory entry). If the
// parent does not exist yet, it falls back to the absolute, cleaned path.
func vaultTargetPathKey(expanded string) (string, error) {
	dir, base := splitRawPath(expanded)
	if base != "" && base != "." && base != ".." {
		rawDir := dir
		if !filepath.IsAbs(rawDir) {
			wd, err := os.Getwd()
			if err != nil {
				return "", err
			}
			if rawDir == "." {
				rawDir = wd
			} else {
				rawDir = strings.TrimRight(wd, string(filepath.Separator)) + string(filepath.Separator) + rawDir
			}
		}
		if resolvedDir, err := filepath.EvalSymlinks(rawDir); err == nil {
			return filepath.Join(resolvedDir, base), nil
		}
	}
	absPath, err := filepath.Abs(expanded)
	if err != nil {
		return "", err
	}
	return filepath.Clean(absPath), nil
}

func readBoundedVaultFile(path, name string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return readBoundedVaultValue(f, name)
}

func readBoundedVaultValue(r io.Reader, name string) ([]byte, error) {
	limit := maxVaultValueBytes
	if varName, ok := strings.CutPrefix(name, "env/"); ok {
		limit = maxEnvEntryBytes - len(varName) - 2
	}
	data, err := io.ReadAll(io.LimitReader(r, int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if len(data) > limit {
		if _, ok := strings.CutPrefix(name, "env/"); ok {
			return nil, fmt.Errorf("vault item %q exceeds the %d-byte environment variable limit (including name, '=', and NUL)", name, maxEnvEntryBytes)
		}
		return nil, fmt.Errorf("value exceeds maximum size of %d bytes", maxVaultValueBytes)
	}
	return data, nil
}

// writePrivateFile creates missing parent dirs with mode 0700 and atomically
// writes data with mode 0600 so secrets are never momentarily world-readable,
// without altering permissions of existing parent directories.
func writePrivateFile(path string, data []byte) error {
	dir, _ := splitRawPath(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".roc-vault-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func makeLockHolder(instanceID string) string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%s:%d:%s", instanceID, os.Getpid(), hex.EncodeToString(b[:]))
}
