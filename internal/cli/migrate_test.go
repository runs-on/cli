package cli

import (
	"bytes"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// The guide's rules, on rows as the stack's log gives them: a job that
// names its image or runs another one is left alone (a Windows job too,
// whatever its options: v4 runs it as v3 did), and a pool job's new label
// carries its env.
func TestMigrateCheck(t *testing.T) {
	row := func(kv ...string) migrateShape {
		r := map[string]string{"org_name": "acme", "repo_name": "app", "jobs": "10", "example": "https://github.com/acme/app/actions/runs/1/job/2"}
		for i := 0; i < len(kv); i += 2 {
			r[kv[i]] = kv[i+1]
		}
		return migrateShapeOf(r)
	}
	launched := []migrateShape{
		row("l_runner", "2cpu-linux-x64", "runner_spec.image", "ubuntu24-full-x64"),
		row("l_runner", "2cpu-linux-x64", "runner_spec.image", "ubuntu24-full-x64", "jobs", "5"),
		row("l_runner", "big", "runner_spec.image", "ubuntu24-full-arm64", "repo_name", "api"),
		row("runner_spec.image", "ubuntu24-full-x64"),
		row("l_runner", "2cpu-linux-x64", "l_image", "image", "runner_spec.image", "ubuntu24-full-x64"), // names its image
		row("l_runner", "legacy", "runner_spec.image", "ubuntu22-full-x64"),                             // runs-on.yml's image
		row("l_image", "image", "runner_spec.image", "windows25-full-x64", "jobs", "22"),
		row("l_image", "image", "runner_spec.image", "ubuntu26-full-x64", "l_ssh", "true", "runner_spec.ssh", "true"),
		row("l_image", "image", "runner_spec.image", "ubuntu26-full-x64", "l_ssh", "false"),
		row("l_image", "image", "runner_spec.image", "ubuntu26-full-x64", "runner_spec.ssh", "true", "repo_name", "api"),
	}
	pooled := []migrateShape{
		row("l_pool", "small", "jobs", "7"),
		row("l_pool", "small", "l_env", "staging", "jobs", "3"),
	}
	r := migrateCheck(launched, pooled)
	if r.Guide != "https://runs-on.com/v4/docs/maintenance/v4-migration/" {
		t.Errorf("migration report links to %q, want the v4 migration guide", r.Guide)
	}
	if r.Jobs != 117 || r.PoolJobs != 10 || r.Repos != 2 {
		t.Errorf("%d jobs, %d from pools, %d repositories; want 117, 10, 2", r.Jobs, r.PoolJobs, r.Repos)
	}
	type group struct {
		repo, what string
		jobs       int
	}
	want := []struct {
		id, severity string
		jobs, repos  int
		groups       []group
	}{
		{"pool-labels", migrateFails, 10, 1, []group{
			{"acme/app", "pool=small: runs-on/fleet=small/env=production", 7},
			{"acme/app", "pool=small: runs-on/fleet=small/env=staging", 3},
		}},
		{"default-image", migrateChanges, 35, 2, []group{
			{"acme/app", "runner=2cpu-linux-x64", 15},
			{"acme/api", "runner=big (runs-on.yml): only if it names no image", 10},
			{"acme/app", "no runner and no image in the label", 10},
		}},
		{"ssh", migrateNote, 20, 1, []group{
			{"acme/app", "ssh=true in the label: a warning on each job", 10},
			{"", "SSH was open, with no ssh= label", 10},
		}},
	}
	if len(r.Findings) != len(want) {
		t.Fatalf("%d findings, want %d: %+v", len(r.Findings), len(want), r.Findings)
	}
	for i, w := range want {
		f := r.Findings[i]
		if f.ID != w.id || f.Severity != w.severity || f.Jobs != w.jobs || f.Repos != w.repos {
			t.Errorf("finding %d: %s (%s), %d jobs in %d repositories; want %s (%s), %d in %d", i, f.ID, f.Severity, f.Jobs, f.Repos, w.id, w.severity, w.jobs, w.repos)
		}
		var got []group
		for _, g := range f.Groups {
			got = append(got, group{g.Repo, g.What, g.Jobs})
		}
		if len(got) != len(w.groups) {
			t.Errorf("%s: groups %+v, want %+v", w.id, got, w.groups)
			continue
		}
		for j := range got {
			if got[j] != w.groups[j] {
				t.Errorf("%s: group %d is %+v, want %+v", w.id, j, got[j], w.groups[j])
			}
		}
	}

	var out bytes.Buffer
	r.Stack, r.Since = "runs-on", "7d"
	if err := r.write(&out); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	fails := strings.Index(text, "FAILS ON V4")
	changes := strings.Index(text, "CHANGES ON V4")
	note := strings.Index(text, "NOTE")
	if fails < 0 || changes < fails || note < changes {
		t.Errorf("the report does not order FAILS ON V4 before CHANGES ON V4 before NOTE:\n%s", text)
	}
	if strings.Contains(strings.ToLower(text), "cold") {
		t.Errorf("pool-labels finding should not claim cold fallback:\n%s", text)
	}
}

func TestMigrateConfigStdinLimitAndAliases(t *testing.T) {
	t.Run("stdin over maxStackConfig returns error instead of truncating", func(t *testing.T) {
		cmd := newMigrateConfigCmd()
		cmd.SetIn(strings.NewReader(strings.Repeat("a", maxStackConfig+1)))
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetArgs([]string{"-"})
		err := cmd.Execute()
		if err == nil || !strings.Contains(err.Error(), "larger than") {
			t.Fatalf("err = %v, want size limit error", err)
		}
	})

	t.Run("alias bomb rejected", func(t *testing.T) {
		bomb := `x-0: &a0 ["aaaaaaaaaa","aaaaaaaaaa","aaaaaaaaaa","aaaaaaaaaa","aaaaaaaaaa"]
x-1: &a1 [*a0,*a0,*a0,*a0,*a0]
x-2: &a2 [*a1,*a1,*a1,*a1,*a1]
x-3: &a3 [*a2,*a2,*a2,*a2,*a2]
x-4: &a4 [*a3,*a3,*a3,*a3,*a3]
x-5: &a5 [*a4,*a4,*a4,*a4,*a4]
x-6: &a6 [*a5,*a5,*a5,*a5,*a5]
runners:
  big:
    tags: *a6
`
		if _, _, err := migrateConfig([]byte(bomb), "production"); err == nil {
			t.Fatal("expected alias bomb error")
		}
	})

	t.Run("alias cycle rejected", func(t *testing.T) {
		// Direct self-referential node tree (even if yaml.Unmarshal handles or passes a cycle).
		n := &yaml.Node{Kind: yaml.MappingNode}
		alias := &yaml.Node{Kind: yaml.AliasNode, Alias: n}
		n.Content = []*yaml.Node{
			{Kind: yaml.ScalarNode, Value: "self"},
			alias,
		}
		if _, err := expandAliases(n); err == nil || !strings.Contains(err.Error(), "cycle") {
			t.Fatalf("expandAliases(cycle) err = %v, want cycle error", err)
		}
	})
}

func TestParseDays(t *testing.T) {
	for in, want := range map[string]string{"7d": "168h0m0s", "36h": "36h0m0s", "0d": "", "-1h": "", "week": ""} {
		got, err := parseDays(in)
		if (err != nil) != (want == "") || (err == nil && got.String() != want) {
			t.Errorf("parseDays(%q) = %v, %v; want %q", in, got, err, want)
		}
	}
}
