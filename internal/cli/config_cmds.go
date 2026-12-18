package cli

// roc stack config: a v4 stack's config, the object config/stack.yml of its
// bucket: its images, runners, and product sections (github, sandbox,
// claude_code). Terraform writes it for a stack it manages (the module's
// config); roc stack config apply does for the others.
//
// The controller watches the object (cmd/runs-ond/config.go in the
// monorepo): it restarts on a config it could start with and refuses the
// others, and says which in config/status.json, which apply waits for.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/runs-on/config/pkg/validate"
	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"
)

const (
	stackConfigKey       = "config/stack.yml"
	stackConfigStatusKey = "config/status.json"
	maxStackConfig       = 1 << 20
)

// stackConfig is the document: a copy of daemonConfig and its types in the
// monorepo's cmd/runs-ond/github.go, which roc cannot import. Keep both in
// step; cmd/runs-ond's TestConfigFixtures runs roc's fixtures
// (testdata/stackconfig) through the controller's parser.
type stackConfig struct {
	Images     map[string]any     `yaml:"images"`
	Runners    map[string]any     `yaml:"runners"`
	GitHub     *stackGitHubConfig `yaml:"github"`
	Sandbox    *stackSandboxCfg   `yaml:"sandbox"`
	ClaudeCode *stackClaudeCode   `yaml:"claude_code"`
}

type stackFlexAllow struct {
	EC2    []string `yaml:"ec2"`
	Lambda []string `yaml:"lambda"`
}

func (a stackFlexAllow) check() error {
	if len(a.EC2) == 0 && len(a.Lambda) == 0 {
		return errors.New("allow requires at least one non-empty ec2 or lambda list")
	}
	for _, p := range a.EC2 {
		if strings.TrimSpace(p) == "" {
			return errors.New("allow.ec2: pattern must not be empty")
		}
		if _, err := path.Match(p, ""); err != nil {
			return fmt.Errorf("allow.ec2: %q: %w", p, err)
		}
	}
	for _, p := range a.Lambda {
		p = strings.TrimSpace(p)
		if p == "" {
			return errors.New("allow.lambda: size must not be empty")
		}
		if p != "*" && !validLambdaSizes[p] {
			return fmt.Errorf("allow.lambda: %q: want *, 512mb, 1gb, 2gb, 4gb, or 8gb", p)
		}
	}
	return nil
}

type stackScheduleEntry struct {
	Name    string `yaml:"name"`
	Stopped int    `yaml:"stopped"`
	Hot     int    `yaml:"hot"`
	Match   *struct {
		Day  []string `yaml:"day"`
		Time []string `yaml:"time"`
	} `yaml:"match"`
}

type stackGitHubConfig struct {
	Flex *struct {
		AllowedOrganizations []string       `yaml:"allowed_organizations"`
		Allow                stackFlexAllow `yaml:"allow"`
		AMIOwners            *[]string      `yaml:"ami_owners"`
		Policies             []string       `yaml:"policies"`
		Egress               egressConfig   `yaml:"egress,omitempty"`
		MaxConcurrency       int            `yaml:"max_concurrency"`
		MaxTTL               string         `yaml:"max_ttl"`
	} `yaml:"flex"`
	Fleets map[string]*stackGitHubFleet `yaml:"fleets"`
}

type stackGitHubFleet struct {
	Name           string               `yaml:"name"`
	Org            string               `yaml:"org"`
	Repo           string               `yaml:"repo"`
	Enterprise     string               `yaml:"enterprise"`
	Runner         string               `yaml:"runner"`
	RunnerGroup    string               `yaml:"runner_group"`
	Policies       []string             `yaml:"policies"`
	Egress         egressConfig         `yaml:"egress,omitempty"`
	MaxConcurrency int                  `yaml:"max_concurrency"`
	MaxTTL         string               `yaml:"max_ttl"`
	Timezone       string               `yaml:"timezone"`
	Schedule       []stackScheduleEntry `yaml:"schedule"`
}

type stackSandboxCfg struct {
	Flex *struct {
		Allow          stackFlexAllow `yaml:"allow"`
		Policies       []string       `yaml:"policies"`
		Egress         egressConfig   `yaml:"egress,omitempty"`
		MaxConcurrency int            `yaml:"max_concurrency"`
		MaxTTL         string         `yaml:"max_ttl"`
	} `yaml:"flex"`
	Fleets map[string]*stackSandboxFleet `yaml:"fleets"`
}

type stackSandboxFleet struct {
	Runner         string               `yaml:"runner"`
	Policies       []string             `yaml:"policies"`
	Egress         egressConfig         `yaml:"egress,omitempty"`
	MaxConcurrency int                  `yaml:"max_concurrency"`
	MaxTTL         string               `yaml:"max_ttl"`
	Timezone       string               `yaml:"timezone"`
	Schedule       []stackScheduleEntry `yaml:"schedule"`
}

type stackClaudeCode struct {
	Fleets map[string]*stackClaudeCodeFleet `yaml:"fleets"`
}

type stackClaudeCodeFleet struct {
	Runner               string               `yaml:"runner"`
	Policies             []string             `yaml:"policies"`
	Egress               egressConfig         `yaml:"egress,omitempty"`
	MaxConcurrency       int                  `yaml:"max_concurrency"`
	MaxTTL               string               `yaml:"max_ttl"`
	IdleTimeout          string               `yaml:"idle_timeout"`
	ExitIfUnused         string               `yaml:"exit_if_unused"`
	PushOutcomeOnRelease bool                 `yaml:"push_outcome_on_release"`
	Timezone             string               `yaml:"timezone"`
	Schedule             []stackScheduleEntry `yaml:"schedule"`
}

// maxPoolStandby bounds a schedule window's hot and stopped standbys each
// (jobspec.maxStandby).
const (
	maxPoolStandby       = 10000
	maxSessionScriptSize = 16 << 10
	maxLambdaTTL         = 8 * time.Hour
)

var poolWeekdays = map[string]bool{
	"sunday": true, "monday": true, "tuesday": true, "wednesday": true,
	"thursday": true, "friday": true, "saturday": true,
}

func checkStandardTTL(raw string, isLambda bool) error {
	if raw == "" {
		return nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < time.Minute || d > 7*24*time.Hour {
		return fmt.Errorf("max_ttl %q: a Go duration between 1m and 168h", raw)
	}
	if isLambda && d > maxLambdaTTL {
		return fmt.Errorf("max_ttl %q exceeds Lambda MicroVM 8h maximum", raw)
	}
	return nil
}

func checkFleetPolicies(section, key string, policies []string) error {
	if len(policies) == 0 {
		return nil
	}
	if slices.ContainsFunc(policies, func(p string) bool { return strings.TrimSpace(p) == "" }) {
		return fmt.Errorf("%s: policies: an IAM policy's name or ARN each", section)
	}
	if key != "" && !roleNameRunner.MatchString(key) {
		return fmt.Errorf("%s: with policies, a fleet key is letters, digits and +=,.@_-, as an IAM role's", section)
	}
	return nil
}

func checkFleetSchedule(tz string, sched []stackScheduleEntry, maxConc int, r resolvedStackRunner, isClaudeCode bool) error {
	if tz != "" {
		if _, err := time.LoadLocation(tz); err != nil {
			return fmt.Errorf("timezone: %w", err)
		}
	}
	for _, s := range sched {
		switch {
		case s.Hot < 0 || s.Stopped < 0 || s.Hot > maxPoolStandby || s.Stopped > maxPoolStandby:
			return fmt.Errorf("schedule %q: hot and stopped must be between 0 and %d", s.Name, maxPoolStandby)
		case (s.Hot > 0 || s.Stopped > 0) && r.microvm:
			return fmt.Errorf("schedule %q: Lambda MicroVMs keep no standbys (a MicroVM starts in seconds; use an EC2 runner for standbys): hot and stopped must be 0", s.Name)
		case s.Stopped > 0 && r.byoc:
			return fmt.Errorf("schedule %q: BYOC runners cannot have stopped standbys: stopped must be 0", s.Name)
		case s.Stopped > 0 && r.spotOnly && !isClaudeCode:
			return fmt.Errorf("schedule %q: spot: only runners cannot have stopped standbys: stopped must be 0", s.Name)
		case maxConc > 0 && s.Hot+s.Stopped > maxConc:
			return fmt.Errorf("schedule %q: %d standbys exceed max %d", s.Name, s.Hot+s.Stopped, maxConc)
		}
		if m := s.Match; m != nil {
			for _, d := range m.Day {
				if !poolWeekdays[strings.ToLower(d)] {
					return fmt.Errorf("schedule %q: day %q is not a weekday name", s.Name, d)
				}
			}
			switch len(m.Time) {
			case 0:
			case 2:
				for _, hhmm := range m.Time {
					if _, err := time.Parse("15:04", hhmm); err != nil {
						return fmt.Errorf("schedule %q: time %q: want HH:MM", s.Name, hhmm)
					}
				}
			default:
				return fmt.Errorf("schedule %q: time takes a [from, to] pair", s.Name)
			}
		}
	}
	return nil
}

func checkCaseInsensitiveFleetKeys[T any](section string, m map[string]T) string {
	seen := map[string]string{}
	for _, k := range slices.Sorted(maps.Keys(m)) {
		low := strings.ToLower(k)
		if prev, dup := seen[low]; dup {
			return fmt.Sprintf("%s: fleet keys %q and %q collide (IAM role names are case-insensitive)", section, prev, k)
		}
		seen[low] = k
	}
	return ""
}

func fleetTargetOwner(f *stackGitHubFleet) (string, error) {
	set := 0
	if f.Org != "" {
		set++
	}
	if f.Repo != "" {
		set++
	}
	if f.Enterprise != "" {
		set++
	}
	if set > 1 {
		return "", errors.New("org, repo, and enterprise are mutually exclusive: set at most one")
	}
	switch {
	case f.Org != "":
		o := strings.TrimSpace(f.Org)
		if !githubLogin.MatchString(o) {
			return "", fmt.Errorf("org %q must be a GitHub organization login", f.Org)
		}
		return strings.ToLower(o), nil
	case f.Repo != "":
		owner, repo, ok := strings.Cut(strings.TrimSpace(f.Repo), "/")
		if !ok || !githubLogin.MatchString(owner) || !repoName.MatchString(repo) || repo == "." || repo == ".." {
			return "", fmt.Errorf("repo %q must be owner/name", f.Repo)
		}
		return strings.ToLower(owner), nil
	case f.Enterprise != "":
		e := strings.TrimSpace(f.Enterprise)
		if !githubLogin.MatchString(e) {
			return "", fmt.Errorf("enterprise %q must be a GitHub enterprise slug", f.Enterprise)
		}
		return "enterprises/" + strings.ToLower(e), nil
	default:
		return "", nil
	}
}

// Built-in runner names copied from pkg/catalog/data/runners.yaml
// (the CLI module cannot import root-module packages).
var builtinEC2Runners = map[string]bool{
	"1cpu-linux-x64": true, "2cpu-linux-x64": true, "4cpu-linux-x64": true, "8cpu-linux-x64": true,
	"16cpu-linux-x64": true, "32cpu-linux-x64": true, "48cpu-linux-x64": true, "64cpu-linux-x64": true,
	"1cpu-linux-arm64": true, "2cpu-linux-arm64": true, "4cpu-linux-arm64": true, "8cpu-linux-arm64": true,
	"16cpu-linux-arm64": true, "32cpu-linux-arm64": true, "48cpu-linux-arm64": true, "64cpu-linux-arm64": true,
}

const maxRunnerInheritDepth = 4 // pkg/specs/inherit.go maxInheritDepth

var (
	stackPoolName    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`) // jobspec.PoolName
	byocGroupPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)       // specs.byocGroupPattern
	githubLogin      = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,37}[A-Za-z0-9])?$`)
	repoName         = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`) // cmd/runs-ond's repoName
	yamlTypeName     = regexp.MustCompile(` in type [\w.*]+`)
	claudeCodeName   = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,30}[a-z0-9])?$`)
	awsAccountID     = regexp.MustCompile(`^[0-9]{12}$`)
)

func checkAMIOwners(owners *[]string) error {
	if owners == nil {
		return nil
	}
	list := *owners
	for _, entry := range list {
		if entry == "*" {
			if len(list) != 1 {
				return errors.New(`"*" must be the only entry`)
			}
			return nil
		}
		if entry == "self" || awsAccountID.MatchString(entry) {
			continue
		}
		return fmt.Errorf(`%q: want "self", a 12-digit AWS account ID, or "*" alone`, entry)
	}
	return nil
}

// checkRunnerKeys refuses what a runner of runs-on.yml may set and a
// stack's runner may not (checkRunnerKeys in cmd/runs-ond/github.go).
func checkRunnerKeys(raw map[string]yaml.Node) string {
	if rn, ok := raw["runners"]; ok && rn.Kind == yaml.MappingNode {
		var runners map[string]map[string]yaml.Node
		if rn.Decode(&runners) == nil {
			for _, name := range slices.Sorted(maps.Keys(runners)) {
				if _, has := runners[name]["policies"]; has {
					return fmt.Sprintf("runners.%s.policies: policies are not allowed on runners; move policies onto fleets.<name> or flex", name)
				}
				if _, has := runners[name]["egress"]; has {
					return fmt.Sprintf("runners.%s.egress: set egress on a fleet or flex block", name)
				}
				if _, has := runners[name]["debug"]; has {
					return fmt.Sprintf("runners.%s: debug is not supported in runner config (use the debug=true workflow label instead)", name)
				}
			}
		}
	}
	return ""
}

// roleNameRunner is what a fleet with policies may be named: what IAM takes in
// a role's name (cmd/runs-ond/roles.go).
var roleNameRunner = regexp.MustCompile(`^[A-Za-z0-9+=,.@_-]+$`)

// runnersForSchema strips fields validated explicitly in Go (backend, size,
// platform, zone, inherit, debug) before calling the pinned
// github.com/runs-on/config schema validator.
func runnersForSchema(runners map[string]any) map[string]any {
	out := maps.Clone(runners)
	for name, v := range runners {
		if r, ok := v.(map[string]any); ok {
			r = maps.Clone(r)
			delete(r, "backend")
			delete(r, "size")
			delete(r, "platform")
			delete(r, "zone")
			delete(r, "inherit")
			delete(r, "debug")
			out[name] = r
		}
	}
	return out
}

func stringSliceField(v any) ([]string, bool) {
	switch val := v.(type) {
	case string:
		if strings.TrimSpace(val) == "" {
			return nil, false
		}
		return []string{val}, true
	case []any:
		if len(val) == 0 {
			return nil, false
		}
		out := make([]string, 0, len(val))
		for _, item := range val {
			s, ok := item.(string)
			if !ok || strings.TrimSpace(s) == "" {
				return nil, false
			}
			out = append(out, s)
		}
		return out, true
	default:
		return nil, false
	}
}

func hasPlusString(v any) bool {
	switch val := v.(type) {
	case string:
		return strings.Contains(val, "+")
	case []any:
		for _, item := range val {
			if s, ok := item.(string); ok && strings.Contains(s, "+") {
				return true
			}
		}
	}
	return false
}

func hasFloatValue(v any) bool {
	switch val := v.(type) {
	case float64, float32:
		return true
	case []any:
		for _, item := range val {
			switch item.(type) {
			case float64, float32:
				return true
			}
		}
	}
	return false
}

func singlePositiveInt(v any) bool {
	switch val := v.(type) {
	case int:
		return val > 0
	case int64:
		return val > 0
	case uint64:
		return val > 0
	case []any:
		return len(val) == 1 && singlePositiveInt(val[0])
	}
	return false
}

func hasPositiveInt(v any) bool {
	switch val := v.(type) {
	case int:
		return val > 0
	case int64:
		return val > 0
	case uint64:
		return val > 0
	case []any:
		for _, item := range val {
			if hasPositiveInt(item) {
				return true
			}
		}
	}
	return false
}

func boolStringValue(v any) (bool, bool) {
	switch val := v.(type) {
	case bool:
		return val, true
	case string:
		if strings.EqualFold(val, "true") {
			return true, true
		}
		if strings.EqualFold(val, "false") {
			return false, true
		}
	}
	return false, false
}

func isKnownRunner(cfg stackConfig, name string) bool {
	if _, ok := cfg.Runners[name]; ok {
		return true
	}
	return builtinEC2Runners[name]
}

var (
	validLambdaSizes   = map[string]bool{"512mb": true, "1gb": true, "2gb": true, "4gb": true, "8gb": true}
	validBYOCPlatforms = map[string]bool{"linux/x64": true, "linux/arm64": true, "macos/arm64": true, "windows/x64": true}
)

func cliBackendKind(b string) string {
	switch {
	case b == "" || b == "ec2":
		return "ec2"
	case b == "lambda":
		return "lambda"
	case b == "byoc" || strings.HasPrefix(b, "byoc/"):
		return "byoc"
	default:
		return b
	}
}

func nonEmptyField(m map[string]any, k string) bool {
	v, ok := m[k]
	if !ok || v == nil {
		return false
	}
	if s, isStr := v.(string); isStr {
		return s != ""
	}
	if sl, isSlice := v.([]any); isSlice {
		return len(sl) > 0
	}
	if mp, isMap := v.(map[string]any); isMap {
		return len(mp) > 0
	}
	return true
}

// validateRunners checks runner rules across ec2, lambda, and byoc/<group>.
func validateRunners(cfg stackConfig) (problems []string) {
	for _, name := range slices.Sorted(maps.Keys(cfg.Runners)) {
		r, ok := cfg.Runners[name].(map[string]any)
		if !ok {
			continue
		}
		if _, exists := r["debug"]; exists {
			problems = append(problems, fmt.Sprintf("runners.%s: debug is not supported in runner config (use the debug=true workflow label instead)", name))
		}
		if _, exists := r["policies"]; exists {
			problems = append(problems, fmt.Sprintf("runners.%s.policies: policies are not allowed on runners; move policies onto fleets.<name> or flex", name))
		}
		if bv, exists := r["backend"]; exists && bv != nil {
			bs, ok := bv.(string)
			if !ok {
				problems = append(problems, fmt.Sprintf("runners.%s.backend: must be ec2, lambda, or byoc/<group>", name))
			} else if bs != "ec2" && bs != "lambda" {
				group, isBYOC := strings.CutPrefix(bs, "byoc/")
				if !isBYOC || !byocGroupPattern.MatchString(group) {
					problems = append(problems, fmt.Sprintf("runners.%s.backend: %q: want ec2, lambda, or byoc/<group> (matching ^[a-z0-9][a-z0-9._-]{0,62}$)", name, bs))
				}
			}
		}
		if sv, exists := r["size"]; exists && sv != nil {
			ss, ok := sv.(string)
			if !ok || !validLambdaSizes[ss] {
				problems = append(problems, fmt.Sprintf("runners.%s.size: want 512mb, 1gb, 2gb, 4gb, or 8gb", name))
			}
		}
		if pv, exists := r["platform"]; exists && pv != nil {
			ps, ok := pv.(string)
			if !ok || !validBYOCPlatforms[ps] {
				problems = append(problems, fmt.Sprintf("runners.%s.platform: want linux/x64, linux/arm64, macos/arm64, or windows/x64", name))
			}
		}
		for _, field := range []string{"cpu", "ram"} {
			if v, exists := r[field]; exists && v != nil {
				if hasFloatValue(v) {
					problems = append(problems, fmt.Sprintf("runners.%s.%s: must be a whole number, not a float", name, field))
				}
			}
		}
		for _, field := range []string{"cpu", "ram", "family", "extras", "zone", "retry"} {
			if v, exists := r[field]; exists && v != nil && hasPlusString(v) {
				problems = append(problems, fmt.Sprintf("runners.%s.%s: use a YAML list instead of '+'-separated values", name, field))
			}
		}
		if zv, exists := r["zone"]; exists && zv != nil {
			if _, ok := stringSliceField(zv); !ok {
				problems = append(problems, fmt.Sprintf("runners.%s.zone: must be a non-empty string or list of non-empty strings", name))
			}
		}
		if iv, exists := r["inherit"]; exists && iv != nil {
			parent, ok := iv.(string)
			if !ok || strings.TrimSpace(parent) == "" {
				problems = append(problems, fmt.Sprintf("runners.%s.inherit: must be a non-empty runner name", name))
				continue
			}
			if err := checkInheritChain(cfg, name); err != nil {
				problems = append(problems, err.Error())
				continue
			}
		}
		resolved := resolveStackRunner(cfg, name)
		switch {
		case resolved.microvm:
			var bad []string
			if resolved.hasCPU {
				bad = append(bad, "cpu")
			}
			if resolved.hasRAM {
				bad = append(bad, "ram")
			}
			for _, f := range []string{"family", "platform", "volume", "disk", "sticky", "zone", "nested-virt", "spot", "ssh", "tags", "extras"} {
				if nonEmptyField(resolved.merged, f) {
					bad = append(bad, f)
				}
			}
			if pv, ok := resolved.merged["private"]; ok && pv != nil {
				if b, valid := boolStringValue(pv); valid && b {
					bad = append(bad, "private=true")
				}
			}
			if len(bad) > 0 {
				problems = append(problems, fmt.Sprintf("runners.%s: %s not supported on Lambda MicroVMs", name, strings.Join(bad, ", ")))
			}
		case resolved.byoc:
			var bad []string
			for _, f := range []string{"size", "family", "spot", "volume", "disk", "sticky", "private", "nested-virt", "zone", "tags", "ssh"} {
				if nonEmptyField(resolved.merged, f) {
					bad = append(bad, f)
				}
			}
			if len(bad) > 0 {
				problems = append(problems, fmt.Sprintf("runners.%s: %s not supported on BYOC runners", name, strings.Join(bad, ", ")))
			}
			if !validBYOCPlatforms[resolved.platform] {
				problems = append(problems, fmt.Sprintf("runners.%s: BYOC runners require platform (linux/x64, linux/arm64, macos/arm64, or windows/x64)", name))
			}
			if !singlePositiveInt(resolved.merged["cpu"]) {
				problems = append(problems, fmt.Sprintf("runners.%s: cpu must be a single exact integer above 0 on BYOC runners", name))
			}
			if !singlePositiveInt(resolved.merged["ram"]) {
				problems = append(problems, fmt.Sprintf("runners.%s: ram must be a single exact integer (GiB) above 0 on BYOC runners", name))
			}
			if slices.ContainsFunc(resolved.extras, func(e string) bool { return strings.EqualFold(e, "efs") }) {
				problems = append(problems, fmt.Sprintf("runners.%s: extras=efs is not supported on BYOC runners (EFS requires the stack's VPC)", name))
			}
			if strings.HasPrefix(resolved.platform, "macos/") && len(resolved.extras) > 0 {
				problems = append(problems, fmt.Sprintf("runners.%s: extras are not supported on macos/* BYOC runners", name))
			}
		default:
			if nonEmptyField(resolved.merged, "size") {
				problems = append(problems, fmt.Sprintf("runners.%s: size is not supported on EC2 runners (use cpu and ram, or set backend: lambda)", name))
			}
			if nonEmptyField(resolved.merged, "platform") {
				problems = append(problems, fmt.Sprintf("runners.%s: platform is not supported on EC2 runners (platform comes from image, or set backend: byoc/<group>)", name))
			}
		}
	}
	return problems
}

func checkInheritChain(cfg stackConfig, name string) error {
	visited := map[string]bool{name: true}
	path := []string{name}
	cur := name
	for hops := 0; ; hops++ {
		r, ok := cfg.Runners[cur].(map[string]any)
		if !ok {
			break
		}
		iv, exists := r["inherit"]
		if !exists || iv == nil {
			break
		}
		parent, ok := iv.(string)
		if !ok || parent == "" {
			break
		}
		if visited[parent] {
			cycle := append(slices.Clone(path), parent)
			return fmt.Errorf("runner inheritance cycle: %s", strings.Join(cycle, " -> "))
		}
		if hops >= maxRunnerInheritDepth {
			return fmt.Errorf("runner %q exceeds maximum inheritance depth of %d", name, maxRunnerInheritDepth)
		}
		if !isKnownRunner(cfg, parent) {
			return fmt.Errorf("runner %q inherits unknown runner %q", cur, parent)
		}
		visited[parent] = true
		path = append(path, parent)
		cur = parent
	}
	rootBackend := ""
	if r, ok := cfg.Runners[path[len(path)-1]].(map[string]any); ok {
		rootBackend, _ = r["backend"].(string)
	}
	for i := len(path) - 2; i >= 0; i-- {
		r, ok := cfg.Runners[path[i]].(map[string]any)
		if !ok {
			continue
		}
		childBackend, _ := r["backend"].(string)
		if childBackend != "" && cliBackendKind(rootBackend) != cliBackendKind(childBackend) {
			return fmt.Errorf("runner %q (backend %q) cannot inherit from %s runner %q", path[i], childBackend, cliBackendKind(rootBackend), path[i+1])
		}
		if childBackend != "" {
			rootBackend = childBackend
		}
	}
	return nil
}

type resolvedStackRunner struct {
	known      bool
	microvm    bool
	byoc       bool
	windows    bool
	spotOnly   bool
	platform   string
	hasCPU     bool
	hasRAM     bool
	extras     []string
	hasSticky  bool
	hasRetry   bool
	scriptSize int
	merged     map[string]any
}

func resolveStackRunner(cfg stackConfig, name string) resolvedStackRunner {
	if !isKnownRunner(cfg, name) {
		return resolvedStackRunner{}
	}
	var chain []string
	visited := map[string]bool{}
	cur := name
	for cur != "" && !visited[cur] && len(chain) <= maxRunnerInheritDepth+1 {
		visited[cur] = true
		chain = append(chain, cur)
		r, ok := cfg.Runners[cur].(map[string]any)
		if !ok {
			break
		}
		parent, _ := r["inherit"].(string)
		cur = parent
	}
	merged := map[string]any{}
	res := resolvedStackRunner{known: true, merged: merged}
	for i := len(chain) - 1; i >= 0; i-- {
		n := chain[i]
		if _, custom := cfg.Runners[n]; !custom && builtinEC2Runners[n] {
			merged["family"] = []any{"builtin"}
			merged["image"] = "ubuntu26-full"
			merged["cpu"] = 2
			continue
		}
		if r, ok := cfg.Runners[n].(map[string]any); ok {
			for k, v := range r {
				if k == "inherit" || v == nil {
					continue
				}
				merged[k] = v
			}
		}
	}
	if b, _ := merged["backend"].(string); b == "lambda" {
		res.microvm = true
	} else if b == "byoc" || strings.HasPrefix(b, "byoc/") {
		res.byoc = true
	}
	res.platform, _ = merged["platform"].(string)
	res.hasCPU = hasPositiveInt(merged["cpu"])
	res.hasRAM = hasPositiveInt(merged["ram"])
	if ex, ok := stringSliceField(merged["extras"]); ok {
		res.extras = ex
	}
	res.hasSticky = nonEmptyField(merged, "sticky")
	res.hasRetry = nonEmptyField(merged, "retry")
	if s, ok := merged["spot"].(string); ok && strings.EqualFold(s, "only") {
		res.spotOnly = true
	}
	if pre, ok := merged["preinstall"].(string); ok {
		res.scriptSize += len(pre)
	}
	if pre, ok := merged["prerun"].(string); ok {
		res.scriptSize += len(pre)
	}
	if img, ok := merged["image"].(string); ok && img != "" && !res.byoc {
		if strings.HasPrefix(strings.ToLower(img), "windows") {
			res.windows = true
		} else if imgDef, ok := cfg.Images[img].(map[string]any); ok {
			if plat, _ := imgDef["platform"].(string); strings.EqualFold(plat, "windows") {
				res.windows = true
			}
		}
	}
	if strings.HasPrefix(res.platform, "windows/") {
		res.windows = true
	}
	return res
}

// checkStackConfig says what is wrong with a config, without a stack: its
// syntax, its keys, its runners and images (roc lint's schema), and its
// github, sandbox, and claude_code sections.
func checkStackConfig(ctx context.Context, doc []byte) (cfg stackConfig, problems, warnings []string) {
	var node yaml.Node
	if err := yaml.Unmarshal(doc, &node); err != nil {
		return cfg, []string{err.Error()}, nil
	}
	if err := validate.CheckAliasExpansion(&node); err != nil {
		return cfg, []string{err.Error()}, nil
	}
	var raw map[string]yaml.Node
	if node.Kind != 0 {
		if err := node.Decode(&raw); err != nil {
			return cfg, []string{err.Error()}, nil
		}
	}
	if msg := checkRunnerKeys(raw); msg != "" {
		return cfg, []string{msg}, nil
	}
	dec := yaml.NewDecoder(bytes.NewReader(doc))
	dec.KnownFields(true)
	err := dec.Decode(&cfg)
	if err != nil && !errors.Is(err, io.EOF) {
		return cfg, []string{yamlTypeName.ReplaceAllString(err.Error(), "")}, nil
	}
	if err == nil {
		var extra yaml.Node
		if extraErr := dec.Decode(&extra); !errors.Is(extraErr, io.EOF) {
			if extraErr != nil {
				return cfg, []string{yamlTypeName.ReplaceAllString(extraErr.Error(), "")}, nil
			}
			return cfg, []string{"stack config must contain a single YAML document (remove extra '---' document separators)"}, nil
		}
	}
	problems = append(problems, validateRunners(cfg)...)
	if len(cfg.Runners)+len(cfg.Images) > 0 {
		file, err := yaml.Marshal(map[string]any{"runners": runnersForSchema(cfg.Runners), "images": cfg.Images})
		if err == nil {
			var diags []validate.Diagnostic
			if diags, err = validate.ValidateReader(ctx, bytes.NewReader(file), "config"); err == nil {
				for _, d := range diags {
					msg := strings.TrimPrefix(d.Message, "#Config.")
					switch d.Severity {
					case validate.SeverityError:
						problems = append(problems, msg)
					case validate.SeverityWarning:
						warnings = append(warnings, msg)
					}
				}
			}
		}
		if err != nil {
			problems = append(problems, err.Error())
		}
	}

	if g := cfg.GitHub; g != nil {
		if g.Flex == nil && len(g.Fleets) == 0 {
			problems = append(problems, "github: specify flex or at least one fleet in fleets")
		}
		if fx := g.Flex; fx != nil {
			for _, o := range fx.AllowedOrganizations {
				o = strings.TrimSpace(o)
				if !githubLogin.MatchString(o) {
					problems = append(problems, fmt.Sprintf("github.flex.allowed_organizations: %q must be a GitHub organization login", o))
				}
			}
			if err := fx.Allow.check(); err != nil {
				problems = append(problems, fmt.Sprintf("github.flex: %v", err))
			}
			if err := checkAMIOwners(fx.AMIOwners); err != nil {
				problems = append(problems, fmt.Sprintf("github.flex.ami_owners: %v", err))
			}
			if fx.MaxConcurrency < 0 {
				problems = append(problems, "github.flex: max_concurrency must not be negative")
			}
			if err := checkStandardTTL(fx.MaxTTL, false); err != nil {
				problems = append(problems, fmt.Sprintf("github.flex: %v", err))
			}
			if err := fx.Egress.checkFlex(fx.Allow.Lambda); err != nil {
				problems = append(problems, fmt.Sprintf("github.flex: %v", err))
			}
			if err := checkFleetPolicies("github.flex", "", fx.Policies); err != nil {
				problems = append(problems, err.Error())
			}
		}
		if msg := checkCaseInsensitiveFleetKeys("github.fleets", g.Fleets); msg != "" {
			problems = append(problems, msg)
		}
		seen := map[string]string{}
		seenScaleSet := map[string]string{}
		for _, key := range slices.Sorted(maps.Keys(g.Fleets)) {
			f := g.Fleets[key]
			if f == nil {
				problems = append(problems, fmt.Sprintf("github.fleets.%s: empty", key))
				continue
			}
			if !stackPoolName.MatchString(key) {
				problems = append(problems, fmt.Sprintf("github.fleets.%s: fleet key takes letters, digits and . _ -, starting with a letter or digit, at most 64", key))
			}
			name := f.Name
			if name == "" {
				name = key
			}
			if !stackPoolName.MatchString(name) {
				problems = append(problems, fmt.Sprintf("github.fleets.%s: name %q takes letters, digits and . _ -, starting with a letter or digit, at most 64", key, name))
			}
			owner, err := fleetTargetOwner(f)
			if err != nil {
				problems = append(problems, fmt.Sprintf("github.fleets.%s: %v", key, err))
			}
			if f.Runner == "" {
				problems = append(problems, fmt.Sprintf("github.fleets.%s: runner is required", key))
			} else if !isKnownRunner(cfg, f.Runner) {
				problems = append(problems, fmt.Sprintf("github.fleets.%s: runner %q is neither built in nor one of the config's runners", key, f.Runner))
			}
			if f.MaxConcurrency < 0 {
				problems = append(problems, fmt.Sprintf("github.fleets.%s: max_concurrency must not be negative", key))
			}
			if err := checkFleetPolicies("github.fleets."+key, key, f.Policies); err != nil {
				problems = append(problems, err.Error())
			}
			if len(f.Policies) > 0 && f.Repo == "" {
				if rg := strings.TrimSpace(f.RunnerGroup); rg == "" || strings.EqualFold(rg, "Default") {
					problems = append(problems, fmt.Sprintf("github.fleets.%s: policies require a runner_group other than Default", key))
				}
			}
			r := resolveStackRunner(cfg, f.Runner)
			backend, _ := r.merged["backend"].(string)
			if err := f.Egress.check(backend, r.windows); err != nil {
				problems = append(problems, fmt.Sprintf("github.fleets.%s: %v", key, err))
			}
			if err := checkStandardTTL(f.MaxTTL, r.microvm); err != nil {
				problems = append(problems, fmt.Sprintf("github.fleets.%s: %v", key, err))
			}
			if err := checkFleetSchedule(f.Timezone, f.Schedule, f.MaxConcurrency, r, false); err != nil {
				problems = append(problems, fmt.Sprintf("github.fleets.%s: %v", key, err))
			}
			ownerKey := owner + " " + strings.ToLower(name)
			if other, dup := seen[ownerKey]; dup {
				problems = append(problems, fmt.Sprintf("github.fleets.%s: %s is declared twice for one owner (github.fleets.%s)", key, name, other))
			} else {
				seen[ownerKey] = key
				ss := fleetScaleSetName("stack", name)
				if ss == "" {
					problems = append(problems, fmt.Sprintf("github.fleets.%s: name %q produces an empty GitHub scale set name", key, name))
				} else {
					ssKey := owner + " " + strings.ToLower(ss)
					if other, dup := seenScaleSet[ssKey]; dup {
						problems = append(problems, fmt.Sprintf("github.fleets.%s: %q maps to the same GitHub scale set as github.fleets.%s for one owner", key, name, other))
					} else {
						seenScaleSet[ssKey] = key
					}
				}
			}
		}
	}

	if sb := cfg.Sandbox; sb != nil {
		if sb.Flex == nil && len(sb.Fleets) == 0 {
			problems = append(problems, "sandbox: specify flex or at least one fleet in fleets")
		}
		if fx := sb.Flex; fx != nil {
			if err := fx.Allow.check(); err != nil {
				problems = append(problems, fmt.Sprintf("sandbox.flex: %v", err))
			}
			if fx.MaxConcurrency < 0 {
				problems = append(problems, "sandbox.flex: max_concurrency must not be negative")
			}
			if err := checkStandardTTL(fx.MaxTTL, false); err != nil {
				problems = append(problems, fmt.Sprintf("sandbox.flex: %v", err))
			}
			if err := fx.Egress.checkFlex(fx.Allow.Lambda); err != nil {
				problems = append(problems, fmt.Sprintf("sandbox.flex: %v", err))
			}
			if err := checkFleetPolicies("sandbox.flex", "", fx.Policies); err != nil {
				problems = append(problems, err.Error())
			}
		}
		if msg := checkCaseInsensitiveFleetKeys("sandbox.fleets", sb.Fleets); msg != "" {
			problems = append(problems, msg)
		}
		for _, key := range slices.Sorted(maps.Keys(sb.Fleets)) {
			f := sb.Fleets[key]
			if f == nil {
				problems = append(problems, fmt.Sprintf("sandbox.fleets.%s: empty", key))
				continue
			}
			if !stackPoolName.MatchString(key) {
				problems = append(problems, fmt.Sprintf("sandbox.fleets.%s: fleet key takes letters, digits and . _ -, starting with a letter or digit, at most 64", key))
			}
			if f.Runner == "" {
				problems = append(problems, fmt.Sprintf("sandbox.fleets.%s: runner is required", key))
			} else if !isKnownRunner(cfg, f.Runner) {
				problems = append(problems, fmt.Sprintf("sandbox.fleets.%s: runner %q is neither built in nor one of the config's runners", key, f.Runner))
			}
			if f.MaxConcurrency < 0 {
				problems = append(problems, fmt.Sprintf("sandbox.fleets.%s: max_concurrency must not be negative", key))
			}
			if err := checkFleetPolicies("sandbox.fleets."+key, key, f.Policies); err != nil {
				problems = append(problems, err.Error())
			}
			r := resolveStackRunner(cfg, f.Runner)
			backend, _ := r.merged["backend"].(string)
			if err := f.Egress.check(backend, r.windows); err != nil {
				problems = append(problems, fmt.Sprintf("sandbox.fleets.%s: %v", key, err))
			}
			if r.known {
				var bad []string
				if slices.ContainsFunc(r.extras, func(e string) bool { return e != "" && e != "efs" }) {
					bad = append(bad, "extras other than efs")
				}
				if (r.microvm || r.byoc) && len(r.extras) > 0 {
					bad = append(bad, "extras")
				}
				if r.hasSticky {
					bad = append(bad, "sticky")
				}
				if r.hasRetry {
					bad = append(bad, "retry")
				}
				if len(bad) > 0 {
					problems = append(problems, fmt.Sprintf("sandbox.fleets.%s: runner %q: %s not supported on sandbox fleets' runners", key, f.Runner, strings.Join(bad, ", ")))
				}
				if r.windows {
					problems = append(problems, fmt.Sprintf("sandbox.fleets.%s: runner %q: sandbox fleets run Linux (or macOS BYOC) images, not Windows", key, f.Runner))
				}
			}
			if err := checkStandardTTL(f.MaxTTL, r.microvm); err != nil {
				problems = append(problems, fmt.Sprintf("sandbox.fleets.%s: %v", key, err))
			}
			if err := checkFleetSchedule(f.Timezone, f.Schedule, f.MaxConcurrency, r, false); err != nil {
				problems = append(problems, fmt.Sprintf("sandbox.fleets.%s: %v", key, err))
			}
		}
	}

	if cc := cfg.ClaudeCode; cc != nil {
		if len(cc.Fleets) == 0 {
			problems = append(problems, "claude_code: name at least one fleet (fleets: {<name>: {runner: ...}})")
		}
		if msg := checkCaseInsensitiveFleetKeys("claude_code.fleets", cc.Fleets); msg != "" {
			problems = append(problems, msg)
		}
		for _, key := range slices.Sorted(maps.Keys(cc.Fleets)) {
			if !claudeCodeName.MatchString(key) {
				problems = append(problems, fmt.Sprintf("claude_code.fleets: %q: a name is lowercase letters, digits and dashes, up to 32, as in its key claude_code/%s/environment-key", key, key))
			}
			f := cc.Fleets[key]
			if f == nil {
				problems = append(problems, fmt.Sprintf("claude_code.fleets.%s: runner is required", key))
				continue
			}
			if f.Runner == "" {
				problems = append(problems, fmt.Sprintf("claude_code.fleets.%s: runner is required", key))
			} else if !isKnownRunner(cfg, f.Runner) {
				problems = append(problems, fmt.Sprintf("claude_code.fleets.%s: runner %q is neither built in nor one of the config's runners", key, f.Runner))
			}
			if f.MaxConcurrency < 0 {
				problems = append(problems, fmt.Sprintf("claude_code.fleets.%s: max_concurrency must not be negative", key))
			}
			if err := checkFleetPolicies("claude_code.fleets."+key, key, f.Policies); err != nil {
				problems = append(problems, err.Error())
			}
			for _, dur := range []struct {
				field, val string
				least      time.Duration
			}{
				{"idle_timeout", f.IdleTimeout, 0},
				{"max_ttl", f.MaxTTL, time.Minute},
				{"exit_if_unused", f.ExitIfUnused, time.Minute},
			} {
				if dur.val == "" {
					continue
				}
				if d, err := time.ParseDuration(dur.val); err != nil || d%time.Minute != 0 || d < dur.least || d > 168*time.Hour {
					problems = append(problems, fmt.Sprintf("claude_code.fleets.%s: %s %q: a Go duration of whole minutes, from %v to 168h", key, dur.field, dur.val, dur.least))
				}
			}
			r := resolveStackRunner(cfg, f.Runner)
			backend, _ := r.merged["backend"].(string)
			if err := f.Egress.check(backend, r.windows); err != nil {
				problems = append(problems, fmt.Sprintf("claude_code.fleets.%s: %v", key, err))
			}
			if r.known {
				switch {
				case r.microvm:
					problems = append(problems, fmt.Sprintf("claude_code.fleets.%s: runner %q: Claude Code sessions run on Linux EC2 or Linux BYOC runners, not Lambda MicroVMs", key, f.Runner))
				case r.byoc && !strings.HasPrefix(r.platform, "linux/"):
					problems = append(problems, fmt.Sprintf("claude_code.fleets.%s: runner %q: platform %q: Claude Code sessions run on Linux EC2 or Linux BYOC runners only", key, f.Runner, r.platform))
				case !r.byoc && r.windows:
					problems = append(problems, fmt.Sprintf("claude_code.fleets.%s: runner %q: Claude Code sessions run on Linux EC2 or Linux BYOC runners, not Windows", key, f.Runner))
				}
				if r.scriptSize > maxSessionScriptSize {
					problems = append(problems, fmt.Sprintf("claude_code.fleets.%s: runner %q: preinstall and prerun are %d bytes, at most %d", key, f.Runner, r.scriptSize, maxSessionScriptSize))
				}
				var bad []string
				if r.byoc && len(r.extras) > 0 {
					bad = append(bad, "extras")
				} else if slices.ContainsFunc(r.extras, func(e string) bool { return e != "" && e != "efs" }) {
					bad = append(bad, "extras other than efs")
				}
				if r.hasSticky {
					bad = append(bad, "sticky")
				}
				if r.hasRetry {
					bad = append(bad, "retry")
				}
				if len(bad) > 0 {
					problems = append(problems, fmt.Sprintf("claude_code.fleets.%s: runner %q: %s not supported on claude_code fleets' runners", key, f.Runner, strings.Join(bad, ", ")))
				}
			}
			if err := checkFleetSchedule(f.Timezone, f.Schedule, f.MaxConcurrency, r, true); err != nil {
				problems = append(problems, fmt.Sprintf("claude_code.fleets.%s: %v", key, err))
			}
		}
	}
	return cfg, problems, warnings
}

// summary counts what a config holds: "2 fleets, 1 runner, no images".
func (c stackConfig) summary() string {
	count := func(n int, what string) string {
		switch n {
		case 0:
			return "no " + what + "s"
		case 1:
			return "1 " + what
		}
		return fmt.Sprintf("%d %ss", n, what)
	}
	fleets := 0
	if c.GitHub != nil {
		fleets += len(c.GitHub.Fleets)
	}
	if c.Sandbox != nil {
		fleets += len(c.Sandbox.Fleets)
	}
	if c.ClaudeCode != nil {
		fleets += len(c.ClaudeCode.Fleets)
	}
	return count(fleets, "fleet") + ", " + count(len(c.Runners), "runner") + ", " + count(len(c.Images), "image")
}

// errConfigInvalid ends roc stack config check and apply on a config with
// problems, which they have printed.
var errConfigInvalid = &ExitError{Code: 1}

// readStackConfig reads and checks a config file ("-" is stdin), printing
// its problems.
func readStackConfig(cmd *cobra.Command, path string) (doc []byte, cfg stackConfig, err error) {
	if doc, err = readConfigFile(cmd, path); err != nil {
		return nil, cfg, err
	}
	cfg, problems, warnings := checkStackConfig(cmd.Context(), doc)
	errOut := cmd.ErrOrStderr()
	for _, w := range warnings {
		fmt.Fprintf(errOut, "warning: %s\n", w)
	}
	if len(problems) > 0 {
		fmt.Fprintf(errOut, "%s is not a valid stack config:\n", path)
		for _, p := range problems {
			fmt.Fprintf(errOut, "  %s\n", p)
		}
		return nil, cfg, errConfigInvalid
	}
	return doc, cfg, nil
}

func readConfigFile(cmd *cobra.Command, path string) (doc []byte, err error) {
	if path == "-" {
		doc, err = io.ReadAll(io.LimitReader(cmd.InOrStdin(), maxStackConfig+1))
	} else {
		doc, err = os.ReadFile(path)
	}
	switch {
	case err != nil:
		return nil, err
	case len(doc) > maxStackConfig:
		return nil, fmt.Errorf("%s: larger than %d bytes", path, maxStackConfig)
	}
	return doc, nil
}

// stackConfigStatus is the controller's word on the stack's config
// (configStatus in cmd/runs-ond/config.go).
type stackConfigStatus struct {
	Running string    `json:"running"` // the SHA-256 of the config it runs on
	Since   time.Time `json:"since"`
	Refused *struct {
		SHA256 string    `json:"sha256"`
		Error  string    `json:"error"`
		At     time.Time `json:"at"`
	} `json:"refused,omitempty"`
	Pools []struct {
		Name  string `json:"name"`
		Error string `json:"error"`
	} `json:"pools,omitempty"`
	Version string `json:"version"`
}

func stackConfigSHA(doc string) string {
	sum := sha256.Sum256([]byte(doc))
	return hex.EncodeToString(sum[:])
}

// fleetScaleSetName mirrors pkg/fleet/target.FleetTarget.ScaleSetName so
// offline validation catches the same normalized and truncated collisions as
// runs-ond.
func fleetScaleSetName(stack, fleet string) string {
	const (
		prefix    = "runs-on-"
		maxLength = 63
		hashLen   = 8
	)
	s := strings.TrimPrefix(strings.TrimSpace(stack), prefix)
	f := strings.TrimPrefix(strings.TrimSpace(fleet), prefix)
	if s == "" || f == "" {
		return ""
	}
	name := prefix + s + "-" + f
	if len(name) <= maxLength {
		return name
	}
	sum := sha256.Sum256([]byte(name))
	suffix := hex.EncodeToString(sum[:])[:hashLen]
	p := strings.TrimRight(name[:maxLength-hashLen-1], "-")
	return p + "-" + suffix
}

// The Terraform module marks the config it owns with this S3 user metadata.
const (
	configManagedByKey       = "managed-by"
	configManagedByTerraform = "terraform"
)

// configStore is the config's objects in the stack's bucket.
type configStore interface {
	// get returns an object, its ETag and its user metadata. An empty ETag means missing.
	get(ctx context.Context, key string) (body, etag string, metadata map[string]string, err error)
	// put writes an object that still has etag ("": that still does not
	// exist), and returns its new ETag, or
	// errConfigChanged: two applies at once never write over each other.
	put(ctx context.Context, key, body, etag string, metadata map[string]string) (string, error)
}

var errConfigChanged = errors.New("the object changed since it was read")

type s3ConfigStore struct {
	api    *s3.Client
	bucket string
}

func (o s3ConfigStore) get(ctx context.Context, key string) (string, string, map[string]string, error) {
	out, err := o.api.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(o.bucket), Key: aws.String(key)})
	var ae interface{ ErrorCode() string }
	if errors.As(err, &ae) && (ae.ErrorCode() == "NoSuchKey" || ae.ErrorCode() == "NotFound") {
		return "", "", nil, nil
	}
	if err != nil {
		return "", "", nil, fmt.Errorf("s3://%s/%s: %w", o.bucket, key, err)
	}
	defer out.Body.Close()
	body, err := io.ReadAll(io.LimitReader(out.Body, maxStackConfig+1))
	if err != nil {
		return "", "", nil, fmt.Errorf("s3://%s/%s: %w", o.bucket, key, err)
	}
	return string(body), aws.ToString(out.ETag), out.Metadata, nil
}

func (o s3ConfigStore) put(ctx context.Context, key, body, etag string, metadata map[string]string) (string, error) {
	in := &s3.PutObjectInput{Bucket: aws.String(o.bucket), Key: aws.String(key), Body: strings.NewReader(body), Metadata: metadata, ContentType: aws.String("application/yaml")}
	if etag == "" {
		in.IfNoneMatch = aws.String("*")
	} else {
		in.IfMatch = aws.String(etag)
	}
	out, err := o.api.PutObject(ctx, in)
	var ae interface{ ErrorCode() string }
	if errors.As(err, &ae) && (ae.ErrorCode() == "PreconditionFailed" || ae.ErrorCode() == "ConditionalRequestConflict") {
		return "", errConfigChanged
	}
	if err != nil {
		return "", fmt.Errorf("s3://%s/%s: %w", o.bucket, key, err)
	}
	return aws.ToString(out.ETag), nil
}

// readConfigStatus reads the controller's word, nil when it has given none.
func readConfigStatus(ctx context.Context, store configStore) (*stackConfigStatus, error) {
	body, etag, _, err := store.get(ctx, stackConfigStatusKey)
	if err != nil || etag == "" {
		return nil, err
	}
	var st stackConfigStatus
	if err := json.Unmarshal([]byte(body), &st); err != nil {
		return nil, fmt.Errorf("%s: %w", stackConfigStatusKey, err)
	}
	return &st, nil
}

func NewConfigCmd(stack *Stack) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "config",
		Short: "Read, check and change a v4 stack's config: its images, runners, and products",
		Long: `A v4 stack's config is one YAML file: its images, runners (the hardware
templates every product shares), and product sections (github, sandbox,
claude_code).

  runners:
    arm-large:
      family: [m8g, c8g]
      cpu: [8, 16]
      image: ubuntu26-full-arm64
  github:
    flex:
      allowed_organizations: [acme, acme-labs]
      allow:
        ec2: ["*"]
    fleets:
      default:
        runner: 2cpu-linux-x64
        max_concurrency: 50
        schedule:
          - name: default
            hot: 2

When github.flex.allowed_organizations is omitted, Flex serves only the stack's
GitHubOrganization (fail-closed).

When the Terraform module's config variable is set, Terraform owns the config:
roc stack config apply refuses to change it without --force, and the next
terraform apply puts the module's back. Leave the variable empty to manage the
config with roc. Secrets (the license key, tokens) are not in it: they are the
stack's SecureString parameters.`,
	}
	cmd.AddCommand(newConfigGetCmd(stack), newConfigCheckCmd(), newConfigApplyCmd(stack))
	return cmd
}

func newConfigCheckCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "check FILE",
		Short: "Validate a stack config file, without a stack (- reads stdin)",
		Long: `Validate a stack config file: its syntax, its keys, its runners and images
(as roc lint does a runs-on.yml), and its github, sandbox, and claude_code
sections. It reads no stack and needs no AWS access.

The stack's controller has the last word, when the config is applied: only it
knows the built-in images, the products the stack serves, and what GitHub and
EC2 answer. roc stack config apply reports what it refuses.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			_, cfg, err := readStackConfig(cmd, args[0])
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s is valid: %s.\n", args[0], cfg.summary())
			return nil
		},
	}
}

func newConfigGetCmd(stack *Stack) *cobra.Command {
	return &cobra.Command{
		Use:   "get",
		Short: "Print the stack's config",
		Long: `Print the stack's config (config/stack.yml in its bucket), and say on stderr
when the stack does not run on it: the controller refused it, or has not taken
it yet.`,
		Example: `  roc stack config get --stack runs-on-v4 > stack.yml`,
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			v, err := operatorStack(stack, cmd)
			if err != nil {
				return err
			}
			store := s3ConfigStore{s3.NewFromConfig(v.cfg), v.Bucket}
			doc, etag, metadata, err := store.get(cmd.Context(), stackConfigKey)
			if err != nil {
				return err
			}
			errOut := cmd.ErrOrStderr()
			if etag == "" {
				fmt.Fprintf(errOut, "Stack %s has no config: no fleets, and the built-in runners and images.\n", v.Name)
			}
			if metadata[configManagedByKey] == configManagedByTerraform {
				fmt.Fprintf(errOut, "Stack %s's config is managed by Terraform: change the module's config variable.\n", v.Name)
			}
			fmt.Fprint(cmd.OutOrStdout(), doc)
			st, err := readConfigStatus(cmd.Context(), store)
			switch sha := stackConfigSHA(doc); {
			case err != nil:
				return err
			case st == nil:
				fmt.Fprintln(errOut, "The stack's controller has not reported on its config: it is not running yet, or the stack predates the config file.")
			case st.Refused != nil && st.Refused.SHA256 == sha:
				fmt.Fprintf(errOut, "The stack does not run on this config: its controller refused it (%s). It runs on the config before.\n", st.Refused.Error)
			case st.Running != sha:
				fmt.Fprintln(errOut, "The stack does not run on this config yet: its controller takes a change within a minute.")
			}
			return nil
		},
	}
}

func newConfigApplyCmd(stack *Stack) *cobra.Command {
	var timeout time.Duration
	var noCheck bool
	var force bool
	cmd := &cobra.Command{
		Use:   "apply FILE",
		Short: "Validate a config file, save it as the stack's and wait until the stack runs on it",
		Long: `Validate FILE (as roc stack config check), save it as the stack's config,
and wait for the stack's controller, which starts the next controller on it
and hands over: a little over a minute, and seconds for a config it refuses.

  - The controller runs on it: roc says so, and names the fleets that do not
    listen for jobs yet, and why.
  - The controller refuses it (a runner or an image it does not know, a fleet
    the stack's products leave out), or cannot get ready on it in two starts
    (a few minutes): roc prints why, puts the previous config back and exits
    1. The stack ran on the previous config all along.
  - Another config is saved over it meanwhile (another roc stack config apply,
    Terraform): roc says so and exits 1. Two applies never write over each
    other unseen.
  - Neither within --timeout: roc exits 124 and leaves FILE as the stack's
    config. roc stack config get says where it stands.

When Terraform owns the stack's config (the module's config variable is set),
roc refuses to change it unless --force: the next terraform apply then puts
the module's back, unless aws_s3_object.config was removed from its state.

Jobs keep running across the handover, and the stack is without a controller
for a few seconds of it: new jobs wait that long.
roc assumes the stack's operator role unless --role says otherwise: --role
config assumes the stack's role for its config alone, and --no-assume-role uses
your credentials as they are, for a CI job whose own role holds the stack's
ConfigOperatorPolicy.`,
		Example: `  roc stack config apply stack.yml --stack runs-on-v4
  roc stack config get --stack runs-on-v4 > stack.yml   # then edit it and apply
  roc stack config apply stack.yml --stack runs-on-v4 --no-assume-role   # in CI, as the job's own role`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			out := cmd.OutOrStdout()
			var doc []byte
			if noCheck {
				var err error
				if doc, err = readConfigFile(cmd, args[0]); err != nil {
					return err
				}
			} else {
				d, cfg, err := readStackConfig(cmd, args[0])
				if err != nil {
					if errors.Is(err, errConfigInvalid) {
						fmt.Fprintln(cmd.ErrOrStderr(), "Nothing was changed. If this roc is older than the stack and the key is a newer one, --no-check leaves the validation to the stack's controller.")
					}
					return err
				}
				doc = d
				fmt.Fprintf(out, "%s is valid: %s.\n", args[0], cfg.summary())
			}
			v, err := operatorStack(stack, cmd)
			if err != nil {
				return err
			}
			return applyStackConfig(cmd.Context(), s3ConfigStore{s3.NewFromConfig(v.cfg), v.Bucket}, v.Name, string(doc), force, timeout, 3*time.Second, out)
		},
	}
	cmd.Flags().DurationVar(&timeout, "timeout", 5*time.Minute, "How long to wait for the stack's controller")
	cmd.Flags().BoolVar(&noCheck, "no-check", false, "Skip roc's own validation and leave it to the stack's controller: for a roc older than the stack")
	cmd.Flags().BoolVar(&force, "force", false, "Change the stack's config even when Terraform manages it")
	return cmd
}

// applyStackConfig saves doc as the stack's config and waits for the
// controller's word on it, every poll.
func applyStackConfig(ctx context.Context, store configStore, stackName, doc string, force bool, timeout, poll time.Duration, out io.Writer) error {
	sha := stackConfigSHA(doc)
	st, err := readConfigStatus(ctx, store)
	switch {
	case err != nil:
		return err
	case st == nil:
		// A controller that reads the config says so at each start: without
		// its word, nothing would take the file.
		return fmt.Errorf("stack %s's controller has not reported on its config (%s in its bucket): it is not running yet, or the stack predates the config file and needs an upgrade. Nothing was changed", stackName, stackConfigStatusKey)
	}
	prev, etag, metadata, err := store.get(ctx, stackConfigKey)
	if err != nil {
		return err
	}
	if prev == doc && st.Running == sha {
		fmt.Fprintf(out, "Stack %s already runs on this config.\n", stackName)
		return reportConfigPools(out, st)
	}
	changed := prev != doc
	if changed {
		if metadata[configManagedByKey] == configManagedByTerraform {
			if !force {
				return fmt.Errorf("stack %s's config is managed by Terraform: change the module's config variable, or pass --force (the next terraform apply puts the module's back). Nothing was changed", stackName)
			}
			fmt.Fprintf(out, "Stack %s's config was managed by Terraform: the next terraform apply puts the module's back.\n", stackName)
		}
		switch etag, err = store.put(ctx, stackConfigKey, doc, etag, nil); {
		case errors.Is(err, errConfigChanged):
			return fmt.Errorf("stack %s's config changed while roc was reading it (another roc stack config apply, or Terraform): nothing was changed, run roc stack config apply again", stackName)
		case err != nil:
			return err
		}
	}
	fmt.Fprintf(out, "Waiting for stack %s's controller...\n", stackName)
	deadline := time.Now().Add(timeout)
	for {
		st, err := readConfigStatus(ctx, store)
		switch {
		case err != nil:
			return err
		case st != nil && st.Running == sha:
			fmt.Fprintf(out, "Stack %s runs on this config (controller %s).\n", stackName, st.Version)
			return reportConfigPools(out, st)
		case st != nil && st.Refused != nil && st.Refused.SHA256 == sha:
			if !changed {
				return fmt.Errorf("the stack's controller refused this config: %s\nNothing was changed", st.Refused.Error)
			}
			// An empty config is no config: the role cannot delete. Only
			// over roc's own write: someone else's stays.
			switch _, err := store.put(ctx, stackConfigKey, prev, etag, metadata); {
			case errors.Is(err, errConfigChanged):
				return fmt.Errorf("the stack's controller refused this config: %s\nThe stack's config has changed again since (another roc stack config apply, or Terraform), so roc left it as it is", st.Refused.Error)
			case err != nil:
				return fmt.Errorf("the stack's controller refused this config (%s), and the previous one could not be put back: %w. The stack runs on the previous one until the file is fixed", st.Refused.Error, err)
			}
			return fmt.Errorf("the stack's controller refused this config: %s\nThe previous config is back in place; the stack ran on it all along", st.Refused.Error)
		}
		// The controller only speaks of the bucket's config: once another
		// was saved over this one, there is nothing left to wait for.
		if _, now, _, err := store.get(ctx, stackConfigKey); err != nil {
			return err
		} else if now != etag {
			return fmt.Errorf("stack %s's config was replaced while roc waited (another roc stack config apply, or Terraform): the stack follows that one, not this file. roc stack config get shows it", stackName)
		}
		if !time.Now().Before(deadline) {
			return &ExitError{Code: exitTimeout, Err: fmt.Errorf("stack %s's controller said nothing of this config within %s: it stays the stack's config. roc stack config get says where it stands, and the controller's log (roc stack logs) why", stackName, timeout)}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(poll):
		}
	}
}

// reportConfigPools names the fleets that do not listen for jobs.
func reportConfigPools(out io.Writer, st *stackConfigStatus) error {
	if len(st.Pools) == 0 {
		return nil
	}
	fmt.Fprintln(out, "These fleets do not listen for jobs (roc stack fleets ls follows them):")
	for _, p := range st.Pools {
		fmt.Fprintf(out, "  %s: %s\n", p.Name, p.Error)
	}
	return nil
}
