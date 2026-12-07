package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// The fixtures are the controller's too (cmd/runs-ond's TestConfigFixtures
// in the monorepo): it refuses invalid and controller-only, which roc
// cannot tell.
func TestCheckStackConfig(t *testing.T) {
	for dir, valid := range map[string]bool{"valid": true, "controller-only": true, "invalid": false} {
		files, err := filepath.Glob(filepath.Join("testdata", "stackconfig", dir, "*.yml"))
		if err != nil || len(files) == 0 {
			t.Fatalf("%s: no fixtures (%v)", dir, err)
		}
		for _, f := range files {
			doc, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			if _, problems, _ := checkStackConfig(context.Background(), doc); (len(problems) == 0) != valid {
				t.Errorf("%s: problems = %q, want valid = %v", f, problems, valid)
			}
		}
	}
	if _, problems, _ := checkStackConfig(context.Background(), []byte("github:\n  flex:\n    allow:\n      ec2: [\"*\"]\n    allowed_organizations:\n      - acme\n      - beta-org\n")); len(problems) != 0 {
		t.Errorf("valid allowed_organizations: problems = %q", problems)
	}
	for _, bad := range []string{"acme/evil", "acme.example", "-bad"} {
		if _, problems, _ := checkStackConfig(context.Background(), []byte("github:\n  flex:\n    allow:\n      ec2: [\"*\"]\n    allowed_organizations:\n      - "+bad+"\n")); len(problems) == 0 {
			t.Errorf("invalid allowed_organizations %q: expected problems", bad)
		}
	}
}

func TestCheckStackConfigRules(t *testing.T) {
	for _, tc := range []struct {
		name     string
		doc      string
		wantErr  string
		wantWarn string
	}{
		{
			name: "valid zone string and list",
			doc: `runners:
  z1: { family: [m7g], cpu: 2, zone: us-east-1a }
  z2: { family: [m7g], cpu: 2, zone: [us-east-1a, use1-az2] }
`,
		},
		{
			name:    "invalid empty zone",
			doc:     "runners:\n  z: { family: [m7g], zone: [\"\"] }\n",
			wantErr: "runners.z.zone",
		},
		{
			name: "valid inherit from lambda runner",
			doc: `runners:
  base-lambda:
    backend: lambda
    size: 512mb
  fast-py:
    inherit: base-lambda
    image: py
github:
  fleets:
    py:
      runner: fast-py
      schedule:
        - name: default
          hot: 2
`,
		},
		{
			name: "valid inherit chain of depth 4",
			doc: `runners:
  r1: { family: [m7g] }
  r2: { inherit: r1 }
  r3: { inherit: r2 }
  r4: { inherit: r3 }
  r5: { inherit: r4 }
`,
		},
		{
			name: "invalid inherit depth 5",
			doc: `runners:
  r1: { family: [m7g] }
  r2: { inherit: r1 }
  r3: { inherit: r2 }
  r4: { inherit: r3 }
  r5: { inherit: r4 }
  r6: { inherit: r5 }
`,
			wantErr: "exceeds maximum inheritance depth of 4",
		},
		{
			name: "invalid inherit cycle",
			doc: `runners:
  a: { inherit: b }
  b: { inherit: a }
`,
			wantErr: "inheritance cycle",
		},
		{
			name:    "invalid inherit unknown parent",
			doc:     "runners:\n  a: { inherit: does-not-exist }\n",
			wantErr: `inherits unknown runner "does-not-exist"`,
		},
		{
			name:    "reject debug on runner",
			doc:     "runners:\n  a: { family: [m7g], debug: true }\n",
			wantErr: "debug is not supported",
		},
		{
			name:    "reject policies on runner",
			doc:     "runners:\n  a: { family: [m7g], policies: [read] }\n",
			wantErr: "policies are not allowed on runners",
		},
		{
			name:    "reject float cpu",
			doc:     "runners:\n  a: { cpu: 2.5 }\n",
			wantErr: "whole number, not a float",
		},
		{
			name:    "reject float ram in list",
			doc:     "runners:\n  a: { ram: [4, 8.5] }\n",
			wantErr: "whole number, not a float",
		},
		{
			name:    "reject plus-separated family",
			doc:     "runners:\n  a: { family: m7g+c7g }\n",
			wantErr: "YAML list instead of '+'-separated",
		},
		{
			name:    "reject plus-separated extras",
			doc:     "runners:\n  a: { extras: s3-cache+tmpfs }\n",
			wantErr: "YAML list instead of '+'-separated",
		},
		{
			name:    "reject plus-separated zone",
			doc:     "runners:\n  a: { zone: us-east-1a+us-east-1b }\n",
			wantErr: "YAML list instead of '+'-separated",
		},
		{
			name:    "reject plus-separated retry",
			doc:     "runners:\n  a: { retry: always+on-failure }\n",
			wantErr: "YAML list instead of '+'-separated",
		},
		{
			name: "reject alias bomb",
			doc: `x-0: &a0 ["aaaaaaaaaa","aaaaaaaaaa","aaaaaaaaaa","aaaaaaaaaa","aaaaaaaaaa"]
x-1: &a1 [*a0,*a0,*a0,*a0,*a0]
x-2: &a2 [*a1,*a1,*a1,*a1,*a1]
x-3: &a3 [*a2,*a2,*a2,*a2,*a2]
x-4: &a4 [*a3,*a3,*a3,*a3,*a3]
x-5: &a5 [*a4,*a4,*a4,*a4,*a4]
x-6: &a6 [*a5,*a5,*a5,*a5,*a5]
runners:
  big:
    tags: *a6
`,
			wantErr: "YAML aliases expand",
		},
		{
			name: "duplicate fleet across two repos of same org",
			doc: `github:
  fleets:
    a:
      name: shared
      repo: acme/repo-a
      runner: 2cpu-linux-x64
    b:
      name: shared
      repo: acme/repo-b
      runner: 2cpu-linux-x64
`,
			wantErr: "declared twice for one owner",
		},
		{
			name: "invalid schedule weekday",
			doc: `github:
  fleets:
    p:
      runner: 2cpu-linux-x64
      schedule:
        - name: bad
          hot: 1
          match: { day: [funday] }
`,
			wantErr: `day "funday" is not a weekday name`,
		},
		{
			name: "invalid schedule time HH:MM",
			doc: `github:
  fleets:
    p:
      runner: 2cpu-linux-x64
      schedule:
        - name: bad
          hot: 1
          match: { time: ["25:00", "09:00"] }
`,
			wantErr: `time "25:00": want HH:MM`,
		},
		{
			name: "invalid schedule hot over 10000",
			doc: `github:
  fleets:
    p:
      runner: 2cpu-linux-x64
      schedule:
        - name: huge
          hot: 10001
`,
			wantErr: "between 0 and 10000",
		},
		{
			name: "reject stopped > 0 on Lambda MicroVM fleet",
			doc: `runners:
  mv: { backend: lambda, size: 2gb }
github:
  fleets:
    p:
      runner: mv
      schedule:
        - name: default
          stopped: 1
`,
			wantErr: "Lambda MicroVMs cannot have stopped standbys",
		},
		{
			name: "reject BYOC runner with extras efs",
			doc: `runners:
  g: { backend: byoc/nitro, platform: linux/arm64, cpu: 2, ram: 4, extras: [efs] }
`,
			wantErr: "extras=efs is not supported on BYOC",
		},
		{
			name: "reject macOS BYOC runner with extras",
			doc: `runners:
  g: { backend: byoc/mac, platform: macos/arm64, cpu: 2, ram: 4, extras: [s3-cache] }
`,
			wantErr: "extras are not supported on macos/* BYOC",
		},
		{
			name: "reject claude_code.fleets with unknown runner",
			doc: `claude_code:
  fleets:
    dev:
      runner: nope
`,
			wantErr: `runner "nope" is neither built in`,
		},
		{
			name: "reject claude_code.fleets with lambda runner",
			doc: `runners:
  mv: { backend: lambda, size: 2gb }
claude_code:
  fleets:
    dev:
      runner: mv
`,
			wantErr: "not Lambda MicroVMs",
		},
		{
			name: "reject claude_code.fleets with legacy min_idle",
			doc: `claude_code:
  fleets:
    dev:
      runner: 2cpu-linux-arm64
      min_idle: 2
`,
			wantErr: "min_idle is gone",
		},
		{
			name: "reject claude_code.fleets with a bad name",
			doc: `claude_code:
  fleets:
    Data_Team:
      runner: 2cpu-linux-arm64
`,
			wantErr: `"Data_Team": a name is lowercase letters`,
		},
		{
			name: "reject claude_code fleet with negative max_concurrency",
			doc: `claude_code:
  fleets:
    dev:
      runner: 2cpu-linux-x64
      max_concurrency: -1
`,
			wantErr: "max_concurrency must not be negative",
		},
		{
			name:    "reject legacy top-level agents",
			doc:     "agents:\n  claude_code:\n    dev:\n      runner: 2cpu-linux-x64\n",
			wantErr: "top-level agents is gone",
		},
		{
			name:     "surface schema deprecation warning without error",
			doc:      "runners:\n  old: { family: [m7g], disk: 80gb }\n",
			wantWarn: "disk",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, problems, warnings := checkStackConfig(context.Background(), []byte(tc.doc))
			if tc.wantErr == "" && len(problems) > 0 {
				t.Fatalf("unexpected problems: %q", problems)
			}
			if tc.wantErr != "" {
				joined := strings.Join(problems, "\n")
				if !strings.Contains(joined, tc.wantErr) {
					t.Fatalf("problems = %q, want substring %q", problems, tc.wantErr)
				}
			}
			if tc.wantWarn != "" {
				joined := strings.Join(warnings, "\n")
				if !strings.Contains(joined, tc.wantWarn) {
					t.Fatalf("warnings = %q, want substring %q", warnings, tc.wantWarn)
				}
			}
		})
	}
}

// memConfigStore holds the objects without S3's conditions: it records the
// ETag each write is conditional on, and fails the write a test names.
type memConfigStore struct {
	objects   map[string]string
	managedBy map[string]string
	writes    int
	conds     []string // the ETag each write was conditional on
	// onPut plays the controller: what it does with a config saved.
	onPut func(s *memConfigStore, doc string)
	// changed fails the write of this document as S3 does one whose
	// condition no longer holds.
	changed string
}

func (s *memConfigStore) etag(key string) string {
	if _, ok := s.objects[key]; !ok {
		return ""
	}
	return fmt.Sprintf("%s#%d", key, s.writes)
}

func (s *memConfigStore) get(_ context.Context, key string) (string, string, string, error) {
	return s.objects[key], s.etag(key), s.managedBy[key], nil
}

func (s *memConfigStore) put(_ context.Context, key, body, etag string) (string, error) {
	s.conds = append(s.conds, etag)
	if body == s.changed {
		return "", errConfigChanged
	}
	s.objects[key] = body
	delete(s.managedBy, key) // a write sets no metadata
	s.writes++
	tag := s.etag(key)
	if s.onPut != nil {
		s.onPut(s, body)
	}
	return tag, nil
}

func (s *memConfigStore) say(st map[string]any) {
	body, _ := json.Marshal(st)
	s.objects[stackConfigStatusKey] = string(body)
}

func TestApplyStackConfig(t *testing.T) {
	const before, after = "pools: {}\n", "pools:\n  default:\n    runner: 2cpu-linux-x64\n"
	running := func(doc string) map[string]any {
		return map[string]any{"running": stackConfigSHA(doc), "version": "v4"}
	}
	takes := func(s *memConfigStore, doc string) { s.say(running(doc)) }
	refuses := func(s *memConfigStore, doc string) {
		if doc == before {
			return
		}
		st := running(before)
		st["refused"] = map[string]string{"sha256": stackConfigSHA(doc), "error": `runner "nope" is neither built in nor one of the config's runners`}
		s.say(st)
	}
	for _, tc := range []struct {
		name       string
		status     map[string]any // nil: the controller never reported
		managedBy  string         // the config's managed-by before roc runs
		force      bool
		controller func(s *memConfigStore, doc string)
		changed    string   // the write that finds the config changed
		config     string   // the stack's config afterwards
		conds      []string // what roc's writes were conditional on
		out, err   string
		code       int
	}{
		{name: "taken", status: running(before), controller: takes, config: after, out: "runs on this config"},
		{name: "taken, a pool not listening", status: running(before), config: after, out: "  default: no such runner group",
			controller: func(s *memConfigStore, doc string) {
				st := running(doc)
				st["pools"] = []map[string]string{{"name": "default", "error": "no such runner group"}}
				s.say(st)
			}},
		// Each write is conditional: the first on the config roc read, the
		// one that puts it back on roc's own.
		{name: "refused: the previous config is back", status: running(before), controller: refuses, config: before,
			conds: []string{stackConfigKey + "#0", stackConfigKey + "#1"}, err: `refused this config: runner "nope"`},
		{name: "refused, and changed since: left as it is", status: running(before), controller: refuses, changed: before, config: after, err: "has changed again since"},
		{name: "changed while roc read it: nothing written", status: running(before), changed: after, config: before, err: "nothing was changed"},
		{name: "already running", status: running(after), config: after, out: "already runs on this config"},
		{name: "a controller that never reported: nothing changes", config: before, err: "has not reported"},
		{name: "replaced while roc waits: nothing to wait for", status: running(before), config: "pools: {} # another apply\n", err: "was replaced",
			controller: func(s *memConfigStore, _ string) {
				s.objects[stackConfigKey] = "pools: {} # another apply\n"
				s.writes++
			}},
		{name: "silence", status: running(before), config: after, err: "said nothing", code: exitTimeout},
		{name: "terraform's", status: running(before), managedBy: configManagedByTerraform,
			config: before, err: "managed by Terraform"},
		{name: "terraform's, already this config", status: running(after), managedBy: configManagedByTerraform,
			config: after, out: "already runs on this config"},
		{name: "terraform's, --force", status: running(before), managedBy: configManagedByTerraform, force: true,
			controller: takes, config: after, out: "was managed by Terraform"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &memConfigStore{
				objects:   map[string]string{stackConfigKey: before},
				managedBy: map[string]string{stackConfigKey: tc.managedBy},
				onPut:     tc.controller,
				changed:   tc.changed,
			}
			if tc.status != nil {
				store.say(tc.status)
				if tc.status["running"] == stackConfigSHA(after) {
					store.objects[stackConfigKey] = after
				}
			}
			var out bytes.Buffer
			err := applyStackConfig(context.Background(), store, "s", after, tc.force, 20*time.Millisecond, time.Millisecond, &out)
			if tc.err == "" && err != nil || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
				t.Fatalf("err = %v, want %q", err, tc.err)
			}
			if exit := new(ExitError); tc.code != 0 && (!errors.As(err, &exit) || exit.Code != tc.code) {
				t.Errorf("err = %v, want exit code %d", err, tc.code)
			}
			if !strings.Contains(out.String(), tc.out) {
				t.Errorf("out = %q, want %q", out.String(), tc.out)
			}
			if got := store.objects[stackConfigKey]; got != tc.config {
				t.Errorf("the stack's config = %q, want %q", got, tc.config)
			}
			want := tc.managedBy
			if len(store.conds) > 0 {
				want = "" // roc's write drops it: Terraform puts it back
			}
			if got := store.managedBy[stackConfigKey]; got != want {
				t.Errorf("managed-by = %q, want %q", got, want)
			}
			if tc.conds != nil && !slices.Equal(store.conds, tc.conds) {
				t.Errorf("the writes were conditional on %q, want %q", store.conds, tc.conds)
			}
		})
	}
}

func TestMigrateConfig(t *testing.T) {
	out, notes, err := migrateConfig([]byte(`_extends: other
admins: [crohr]
x-base: &base
  family: [m7g]
  spot: false
runners:
  big:
    <<: *base
    cpu: 8
    spot: true
  db: *base
pools:
  default:
    runner: big
    schedule: [{name: default, hot: 2}]
  staging:
    environment: staging
    runner: db
`), "production")
	if err != nil {
		t.Fatal(err)
	}
	want := `runners:
  big:
    family: [m7g]
    cpu: 8
    spot: true
  db:
    family: [m7g]
    spot: false
github:
  flex:
    allow:
      ec2: ["*"]
  fleets:
    default:
      runner: big
      schedule: [{name: default, hot: 2}]
`
	if string(out) != want {
		t.Errorf("config:\n%s\nwant:\n%s", out, want)
	}
	if _, problems, _ := checkStackConfig(context.Background(), out); len(problems) > 0 {
		t.Errorf("the config has problems: %q", problems)
	}
	if len(notes) != 4 { // _extends, admins, x-base, the staging pool
		t.Errorf("notes = %q, want 4", notes)
	}
}
