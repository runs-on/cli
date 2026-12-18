package cli

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/runs-on/config/pkg/validate"
	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"
)

// roc stack migrate config turns the runs-on.yml of a v3 organization's
// .github-private repository into a v4 stack's config (config_cmds.go): v4
// reads no pools, runners or images from GitHub but a repository's own
// runs-on.yml. Runners and images keep their format; a pool keeps its
// runner, timezone, schedule and runner group, and loses its env, which is
// the stack's.

func newMigrateConfigCmd() *cobra.Command {
	var env string
	cmd := &cobra.Command{
		Use:   "config FILE",
		Short: "Convert a v3 .github-private runs-on.yml into a v4 stack's config",
		Long: `Convert the runs-on.yml of a v3 organization's .github-private repository
(its pools, and the runners and images every repository extends) into a v4
stack's config, printed on stdout. v4 reads none of it from GitHub: the config
is the stack's, set with the Terraform module's config variable or with
roc stack config apply.

  - runners and images are kept as they are: v4 jobs and fleets name them, and
    a repository's own .github/runs-on.yml still adds to them or overrides
    them by name.
  - github.flex is set to serve every EC2 instance type and Lambda size, as a
    new stack's default config does: v3 served any runs-on label.
  - pools of --env (a v3 pool without an env is production's) are converted
    into github.fleets entries, keeping their runner, timezone, schedule and
    runner group. Their env is the v4 stack's Env; pools of another env belong
    to another stack.
  - github.flex allows every EC2 instance type, as v3 Flex did: without it,
    the stack would run fleet jobs only. Narrow its allow list as you like.
  - _extends and admins are left out: v4 has neither.

What is left out is listed on stderr. It reads no stack and needs no AWS
access (- reads stdin). roc stack config apply replaces the stack's whole
config: merge the result into it when the stack serves other products.`,
		Example: `  roc stack migrate config .github-private/.github/runs-on.yml > stack.yml
  roc stack config apply stack.yml --stack runs-on-v4`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			doc, err := readConfigFile(cmd, args[0])
			if err != nil {
				return err
			}
			out, notes, err := migrateConfig(doc, env)
			if err != nil {
				return fmt.Errorf("%s: %w", args[0], err)
			}
			errOut := cmd.ErrOrStderr()
			for _, n := range notes {
				fmt.Fprintln(errOut, n)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "# Converted from a v3 runs-on.yml by roc stack migrate config (env %s).\n%s", env, out)
			if _, problems, warnings := checkStackConfig(cmd.Context(), out); len(problems) > 0 || len(warnings) > 0 {
				for _, w := range warnings {
					fmt.Fprintf(errOut, "warning: %s\n", w)
				}
				if len(problems) > 0 {
					fmt.Fprintln(errOut, "The result is not a valid stack config yet (roc stack config check):")
					for _, p := range problems {
						fmt.Fprintf(errOut, "  %s\n", p)
					}
					return errConfigInvalid
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&env, "env", "production", "The v3 env whose pools to convert: the v4 stack's Env")
	return cmd
}

// migrateConfig converts a v3 runs-on.yml into a stack config, with a note
// for each thing it leaves out.
func migrateConfig(doc []byte, env string) (out []byte, notes []string, err error) {
	var file yaml.Node
	if err := yaml.Unmarshal(doc, &file); err != nil {
		return nil, nil, err
	}
	if err := validate.CheckAliasExpansion(&file); err != nil {
		return nil, nil, err
	}
	root := &yaml.Node{Kind: yaml.MappingNode} // an empty file
	if len(file.Content) > 0 {
		if root, err = expandAliases(file.Content[0]); err != nil {
			return nil, nil, err
		}
	}
	if root.Kind != yaml.MappingNode {
		return nil, nil, errors.New("not a runs-on.yml: its top level is not a mapping")
	}
	config := &yaml.Node{Kind: yaml.MappingNode}
	keep := func(to *yaml.Node, key, value *yaml.Node) { to.Content = append(to.Content, key, value) }
	sections := map[string][2]*yaml.Node{}
	for i := 0; i+1 < len(root.Content); i += 2 {
		key, value := root.Content[i], root.Content[i+1]
		switch key.Value {
		case "runners", "images", "pools":
			sections[key.Value] = [2]*yaml.Node{key, value}
		case "_extends":
			notes = append(notes, "_extends: left out. v4 reads no other repository: the stack's runners and images are every repository's base.")
		case "admins":
			notes = append(notes, "admins: left out. v4 opens no SSH access to runners.")
		default:
			notes = append(notes, key.Value+": left out, a stack's config has no such key.")
		}
	}
	for _, name := range []string{"runners", "images"} {
		if s, ok := sections[name]; ok {
			keep(config, s[0], s[1])
		}
	}
	scalar := func(v string) *yaml.Node { return &yaml.Node{Kind: yaml.ScalarNode, Value: v} }
	var fleets *yaml.Node
	if s, ok := sections["pools"]; ok && s[1].Kind == yaml.MappingNode {
		pools := &yaml.Node{Kind: yaml.MappingNode}
		for i := 0; i+1 < len(s[1].Content); i += 2 {
			name, v3 := s[1].Content[i], s[1].Content[i+1]
			if v3.Kind != yaml.MappingNode {
				notes = append(notes, fmt.Sprintf("pool %s: left out, not a mapping.", name.Value))
				continue
			}
			pool := &yaml.Node{Kind: yaml.MappingNode, HeadComment: v3.HeadComment}
			poolEnv := ""
			for j := 0; j+1 < len(v3.Content); j += 2 {
				switch key, value := v3.Content[j], v3.Content[j+1]; key.Value {
				case "env":
					poolEnv = value.Value
				case "environment": // v3's older name: env wins
					if poolEnv == "" {
						poolEnv = value.Value
					}
				case "runner", "timezone", "schedule", "runner_group":
					keep(pool, key, value)
				case "version":
				default:
					notes = append(notes, fmt.Sprintf("pool %s: %s left out, a v4 pool has no such key.", name.Value, key.Value))
				}
			}
			if poolEnv == "" {
				poolEnv = "production"
			}
			if poolEnv != env {
				notes = append(notes, fmt.Sprintf("pool %s: left out, it is env %s's (--env %s converts that env's pools, for its stack).", name.Value, poolEnv, poolEnv))
				continue
			}
			keep(pools, name, pool)
		}
		if len(pools.Content) > 0 {
			fleets = pools
		}
	}
	// v3 Flex took every label-shaped job, on any instance type: a stack's
	// config without github.flex runs fleet jobs only.
	ghNode := &yaml.Node{Kind: yaml.MappingNode}
	keep(ghNode, scalar("flex"), &yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{
		scalar("allow"), {Kind: yaml.MappingNode, Content: []*yaml.Node{
			scalar("ec2"), {Kind: yaml.SequenceNode, Style: yaml.FlowStyle, Content: []*yaml.Node{{Kind: yaml.ScalarNode, Value: "*", Style: yaml.DoubleQuotedStyle}}},
		}},
	}})
	if fleets != nil {
		keep(ghNode, scalar("fleets"), fleets)
	}
	keep(config, scalar("github"), ghNode)
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(config); err != nil {
		return nil, nil, err
	}
	return buf.Bytes(), notes, enc.Close()
}

// expandAliases returns n with each alias replaced by a copy of what it
// names, merge keys (<<) folded into their mapping and no anchors: a part
// of the file is kept, and an anchor may be in the rest. It rejects alias
// cycles and bounds total expanded nodes/bytes against alias bombs.
func expandAliases(n *yaml.Node) (*yaml.Node, error) {
	exp := aliasExpander{budget: validate.MaxAliasExpansion, active: map[*yaml.Node]bool{}}
	return exp.expand(n)
}

type aliasExpander struct {
	budget int
	active map[*yaml.Node]bool
}

const expandNodeCost = 32

func (e *aliasExpander) charge(cost int) error {
	e.budget -= cost
	if e.budget < 0 {
		return fmt.Errorf("YAML aliases expand this document by more than %d MiB; use fewer or smaller aliases", validate.MaxAliasExpansion>>20)
	}
	return nil
}

func (e *aliasExpander) expand(n *yaml.Node) (*yaml.Node, error) {
	if n == nil {
		return nil, nil
	}
	if err := e.charge(len(n.Value) + expandNodeCost); err != nil {
		return nil, err
	}
	if n.Kind == yaml.AliasNode {
		target := n.Alias
		if target == nil {
			return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!null"}, nil
		}
		if e.active[target] {
			return nil, errors.New("YAML alias cycle detected")
		}
		e.active[target] = true
		out, err := e.expand(target)
		delete(e.active, target)
		return out, err
	}
	c := *n
	c.Anchor, c.Alias = "", nil
	c.Content = make([]*yaml.Node, len(n.Content))
	for i, child := range n.Content {
		var err error
		if c.Content[i], err = e.expand(child); err != nil {
			return nil, err
		}
	}
	if c.Kind != yaml.MappingNode {
		return &c, nil
	}
	has := map[string]bool{} // a mapping's own keys win over a merged one's
	for i := 0; i+1 < len(c.Content); i += 2 {
		if key := c.Content[i]; key.Tag != "!!merge" {
			has[key.Value] = true
		}
	}
	var folded []*yaml.Node
	for i := 0; i+1 < len(c.Content); i += 2 {
		key, value := c.Content[i], c.Content[i+1]
		if key.Tag != "!!merge" {
			folded = append(folded, key, value)
			continue
		}
		sources := []*yaml.Node{value}
		if value.Kind == yaml.SequenceNode {
			sources = value.Content
		}
		for _, src := range sources {
			if src == nil || src.Kind != yaml.MappingNode {
				continue
			}
			for j := 0; j+1 < len(src.Content); j += 2 {
				if k := src.Content[j]; !has[k.Value] {
					if err := e.charge(2 * expandNodeCost); err != nil {
						return nil, err
					}
					has[k.Value] = true
					folded = append(folded, k, src.Content[j+1])
				}
			}
		}
	}
	c.Content = folded
	return &c, nil
}
