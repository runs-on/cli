package cli

// roc stack fleets ls and roc sandbox fleets: a v4 stack's configured fleets
// and flex policies across github, sandbox, and claude_code.

import (
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
)

type fleetCountsView struct {
	Live   int `json:"live"`
	Warm   int `json:"warm"`
	Queued int `json:"queued"`
}

type fleetView struct {
	ID             string          `json:"id,omitempty"`
	Product        string          `json:"product"`
	Key            string          `json:"key,omitempty"`
	Name           string          `json:"name"`
	State          string          `json:"state"`
	Runner         string          `json:"runner"`
	Backend        string          `json:"backend"`
	MaxConcurrency int             `json:"max_concurrency"`
	MaxTTL         string          `json:"max_ttl"`
	DefaultTTL     string          `json:"default_ttl"`
	Counts         fleetCountsView `json:"counts"`
	Error          *string         `json:"error"`

	Target      string       `json:"target,omitempty"`
	URL         string       `json:"url,omitempty"`
	Label       string       `json:"label,omitempty"`
	RunnerGroup string       `json:"runner_group,omitempty"`
	ScaleSet    string       `json:"scale_set,omitempty"`
	ScaleSetID  int          `json:"scale_set_id,omitempty"`
	Since       *time.Time   `json:"since,omitempty"`
	DeletedAt   *time.Time   `json:"deleted_at,omitempty"`
	Waiting     *waitingView `json:"waiting,omitempty"`
}

type flexAllowView struct {
	EC2    []string `json:"ec2"`
	Lambda []string `json:"lambda"`
}

type flexCountsView struct {
	Live   int `json:"live"`
	Queued int `json:"queued"`
}

type flexView struct {
	Allow          flexAllowView  `json:"allow"`
	AllowedOrgs    []string       `json:"allowed_organizations,omitempty"`
	MaxConcurrency int            `json:"max_concurrency"`
	MaxTTL         string         `json:"max_ttl"`
	DefaultTTL     string         `json:"default_ttl"`
	Counts         flexCountsView `json:"counts"`
}

func (f fleetView) note() string {
	errMsg := ""
	if f.Error != nil {
		errMsg = *f.Error
	}
	since := ""
	if a := age(f.Since); a != "" {
		since = " for " + a
	}
	switch f.State {
	case "failing":
		return fmt.Sprintf("failing%s: %s", since, errMsg)
	case "broken":
		return "broken: " + errMsg
	case "retired":
		s := "retired" + since
		if f.DeletedAt != nil && !f.DeletedAt.IsZero() {
			s += "; scale set deleted on " + f.DeletedAt.Local().Format("Jan 2")
		}
		return s
	}
	if errMsg != "" {
		return errMsg
	}
	if f.Waiting != nil {
		return f.Waiting.String()
	}
	return ""
}

func (f fleetView) displayName() string {
	if f.Target != "" {
		return f.Target + "/" + f.Name
	}
	return f.Name
}

// NewFleetsCmd returns `roc stack fleets` (operator view across all products).
func NewFleetsCmd(stack *Stack) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "fleets",
		Short: "Inspect a v4 stack's configured fleets and flex status across products",
	}
	cmd.AddCommand(newStackFleetsLsCmd(stack))
	return cmd
}

func newStackFleetsLsCmd(stack *Stack) *cobra.Command {
	var product string
	cmd := &cobra.Command{
		Use:     "ls",
		Aliases: []string{"list"},
		Short:   "List configured fleets and flex status (optionally filtered by --product)",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if product != "" && !slices.Contains([]string{"github", "sandbox", "claude_code"}, product) {
				return usageError("--product %q: want github, sandbox, or claude_code", product)
			}
			v, err := operatorStack(stack, cmd)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			var (
				fleets  []fleetView
				flexMap map[string]*flexView
				at      *time.Time
			)
			if v.API != "" {
				q := "all"
				if product != "" {
					q = product
				}
				var raw struct {
					Fleets []fleetView     `json:"fleets"`
					Flex   json.RawMessage `json:"flex"`
				}
				if err := v.call(ctx, "GET", "/v1/fleets?product="+url.QueryEscape(q), nil, &raw); err != nil {
					return err
				}
				fleets = raw.Fleets
				flexMap = decodeFlexMap(product, raw.Flex)
			} else {
				res, err := v.resolve(ctx, map[string]any{"fleets": true})
				if err != nil {
					return err
				}
				at = res.At
				for _, f := range res.Fleets {
					if product == "" || f.Product == product {
						fleets = append(fleets, f)
					}
				}
				flexMap = map[string]*flexView{}
				for k, fx := range res.Flex {
					if product == "" || k == product {
						flexMap[k] = fx
					}
				}
			}
			if wantJSON(cmd) {
				if product != "" {
					return printJSON(cmd.OutOrStdout(), map[string]any{"fleets": nonNilFleets(fleets), "flex": flexMap[product]})
				}
				return printJSON(cmd.OutOrStdout(), map[string]any{"fleets": nonNilFleets(fleets), "flex": flexMap})
			}
			return printFleets(cmd.OutOrStdout(), cmd.ErrOrStderr(), at, fleets, flexMap, true)
		},
	}
	cmd.Flags().StringVar(&product, "product", "", "Filter to one product: github, sandbox, or claude_code")
	cmd.Flags().Bool("json", false, "Print JSON (the default when stdout is not a terminal)")
	return cmd
}

// newSandboxFleetsCmd returns `roc sandbox fleets` (user or operator view of sandbox fleets + flex).
func newSandboxFleetsCmd(stack *Stack) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "fleets",
		Short: "List available sandbox fleets and flex rules on this v4 stack",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			v, err := stack.v4(cmd, sandboxRef{})
			if err != nil {
				return err
			}
			var resp struct {
				Fleets []fleetView `json:"fleets"`
				Flex   *flexView   `json:"flex"`
			}
			if err := v.call(cmd.Context(), "GET", "/v1/fleets", nil, &resp); err != nil {
				return err
			}
			if wantJSON(cmd) {
				resp.Fleets = nonNilFleets(resp.Fleets)
				return printJSON(cmd.OutOrStdout(), resp)
			}
			flexMap := map[string]*flexView{}
			if resp.Flex != nil {
				flexMap["sandbox"] = resp.Flex
			}
			return printFleets(cmd.OutOrStdout(), cmd.ErrOrStderr(), nil, resp.Fleets, flexMap, false)
		},
	}
	cmd.Flags().Bool("json", false, "Print JSON (the default when stdout is not a terminal)")
	return cmd
}

func nonNilFleets(fs []fleetView) []fleetView {
	if fs == nil {
		return []fleetView{}
	}
	return fs
}

func decodeFlexMap(product string, raw json.RawMessage) map[string]*flexView {
	out := map[string]*flexView{}
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return out
	}
	if product == "" {
		_ = json.Unmarshal(raw, &out)
		return out
	}
	var one flexView
	if err := json.Unmarshal(raw, &one); err == nil {
		out[product] = &one
	}
	return out
}

func formatMax(n int) string {
	if n <= 0 {
		return "unlimited"
	}
	return strconv.Itoa(n)
}

func printFleets(out, errOut io.Writer, at *time.Time, fleets []fleetView, flexMap map[string]*flexView, showProduct bool) error {
	if at != nil && time.Since(*at) > 2*time.Minute {
		fmt.Fprintf(errOut, "As of %s ago: the controller has not published since (is it running?)\n", age(at))
	}
	flexKeys := make([]string, 0, len(flexMap))
	for k, fx := range flexMap {
		if fx != nil {
			flexKeys = append(flexKeys, k)
		}
	}
	slices.Sort(flexKeys)
	if len(fleets) == 0 && len(flexKeys) == 0 {
		fmt.Fprintln(errOut, "No fleets or flex mode configured (roc stack config get).")
		return nil
	}
	if len(fleets) > 0 {
		tw := tabwriter.NewWriter(out, 0, 0, 3, ' ', 0)
		if showProduct {
			fmt.Fprintln(tw, "PRODUCT\tFLEET\tSTATE\tBACKEND\tRUNNER\tLIVE\tWARM\tQUEUED\tMAX\tTTL")
		} else {
			fmt.Fprintln(tw, "FLEET\tSTATE\tBACKEND\tRUNNER\tLIVE\tWARM\tQUEUED\tMAX\tTTL")
		}
		for _, f := range fleets {
			if showProduct {
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\t%d\t%d\t%s\t%s\n",
					f.Product, f.displayName(), f.State, f.Backend, f.Runner,
					f.Counts.Live, f.Counts.Warm, f.Counts.Queued, formatMax(f.MaxConcurrency), f.MaxTTL)
			} else {
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%d\t%d\t%s\t%s\n",
					f.Name, f.State, f.Backend, f.Runner,
					f.Counts.Live, f.Counts.Warm, f.Counts.Queued, formatMax(f.MaxConcurrency), f.MaxTTL)
			}
		}
		if err := tw.Flush(); err != nil {
			return err
		}
		for _, f := range fleets {
			if n := f.note(); n != "" {
				fmt.Fprintf(errOut, "%s/%s: %s\n", f.Product, f.displayName(), n)
			}
		}
	}
	if len(flexKeys) > 0 {
		if len(fleets) > 0 {
			fmt.Fprintln(out)
		}
		tw := tabwriter.NewWriter(out, 0, 0, 3, ' ', 0)
		fmt.Fprintln(tw, "FLEX\tEC2 ALLOW\tLAMBDA ALLOW\tLIVE\tQUEUED\tMAX\tTTL")
		for _, k := range flexKeys {
			fx := flexMap[k]
			ec2Allow := "-"
			if len(fx.Allow.EC2) > 0 {
				ec2Allow = strings.Join(fx.Allow.EC2, ",")
			}
			lambdaAllow := "-"
			if len(fx.Allow.Lambda) > 0 {
				lambdaAllow = strings.Join(fx.Allow.Lambda, ",")
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%d\t%s\t%s\n",
				k, ec2Allow, lambdaAllow, fx.Counts.Live, fx.Counts.Queued, formatMax(fx.MaxConcurrency), fx.MaxTTL)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}
	return nil
}
