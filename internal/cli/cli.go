package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/simon-fredrich/kcp-rebalancer/internal/kcp"
	"github.com/simon-fredrich/kcp-rebalancer/internal/rebalance"
)

// planners lists the policies selectable with --rebalance-type.
var planners = map[string]func() rebalance.Planner{
	"count": func() rebalance.Planner { return rebalance.CountPlanner{} },
	"milp":  func() rebalance.Planner { return rebalance.MILPPlanner{MigrationCost: 1} },
}

type shardOverrides map[string]string

func (s shardOverrides) String() string { return fmt.Sprint(map[string]string(s)) }
func (s shardOverrides) Set(value string) error {
	name, endpoint, ok := strings.Cut(value, "=")
	u, err := url.Parse(endpoint)
	if !ok || name == "" || err != nil || u.Scheme != "https" || u.Host == "" ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return fmt.Errorf("expected shard-name=https://host:port, without a path")
	}
	s[name] = strings.TrimRight(endpoint, "/")
	return nil
}

type options struct {
	kcp           string
	rebalanceType string
	apply         bool
	planOut       string
	planIn        string
	force         bool
	timeout       time.Duration
	shards        shardOverrides
}

func parse(args []string, stderr io.Writer) (options, error) {
	opts := options{shards: shardOverrides{}}
	flags := flag.NewFlagSet("rebalance", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.StringVar(&opts.kcp, "kcp-kubeconfig", "/tmp/kcp-admin.kubeconfig", "KCP system:masters kubeconfig")
	flags.StringVar(&opts.rebalanceType, "rebalance-type", "count",
		"Balancing policy: "+strings.Join(plannerNames(), ", "))
	flags.Var(opts.shards, "shard-server", "repeatable shard-name=https://host:port override")
	flags.BoolVar(&opts.apply, "apply", false, "Execute a saved plan (requires --plan-in)")
	flags.StringVar(&opts.planOut, "plan-out", "", "Write the dry-run plan to a new JSON file")
	flags.StringVar(&opts.planIn, "plan-in", "", "Read a saved plan to apply")
	flags.BoolVar(&opts.force, "force", false, "Apply a stale plan, skipping impossible moves without checking policy")
	flags.DurationVar(&opts.timeout, "migration-timeout", 10*time.Minute, "Maximum wait for each migration")
	if err := flags.Parse(args); err != nil {
		return opts, err
	}
	var planOutProvided, planInProvided, policyProvided bool
	flags.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "plan-out":
			planOutProvided = true
		case "plan-in":
			planInProvided = true
		case "rebalance-type":
			policyProvided = true
		}
	})
	if planOutProvided && opts.planOut == "" {
		return opts, fmt.Errorf("--plan-out requires a non-empty path")
	}
	if planInProvided && opts.planIn == "" {
		return opts, fmt.Errorf("--plan-in requires a non-empty path")
	}
	if flags.NArg() != 0 || opts.timeout <= 0 {
		return opts, fmt.Errorf("unexpected positional arguments or non-positive migration timeout")
	}
	if opts.apply && opts.planOut != "" {
		return opts, fmt.Errorf("--plan-out cannot be used with --apply")
	}
	if opts.apply && opts.planIn == "" {
		return opts, fmt.Errorf("--apply requires --plan-in")
	}
	if !(opts.apply && planInProvided) && opts.force {
		return opts, fmt.Errorf("--force requires --apply and --plan-in")
	}
	if opts.apply && policyProvided {
		return opts, fmt.Errorf("--rebalance-type cannot be used with --apply; the plan specifies the policy")
	}
	if planInProvided && (planOutProvided || policyProvided) {
		return opts, fmt.Errorf("--plan-in not compatible with --plan-out or --rebalance-type")
	}
	if _, exists := planners[opts.rebalanceType]; !exists {
		return opts, fmt.Errorf("unknown --rebalance-type %q; available: %s",
			opts.rebalanceType, strings.Join(plannerNames(), ", "))
	}
	return opts, nil
}

func plannerNames() []string {
	names := make([]string, 0, len(planners))
	for name := range planners {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func Run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	opts, err := parse(args, stderr)
	if err != nil {
		return err
	}
	var plan rebalance.SavedPlan
	if opts.apply {
		plan, err = rebalance.LoadPlan(opts.planIn)
		if err != nil {
			return err
		}
	}
	if !opts.apply && opts.planIn != "" {
		plan, err = rebalance.LoadPlan(opts.planIn)
		if err != nil {
			return err
		}
		planner := planners[opts.rebalanceType]()
		inventory := plan.Inventory
		assessment, err := planner.Assess(inventory)
		if err != nil {
			return err
		}
		return planner.PrintPlan(stdout, plan.Inventory, assessment, plan.Moves)
	}
	client, err := kcp.Connect(ctx, opts.kcp, opts.shards, stdout)
	if err != nil {
		return err
	}
	if opts.apply {
		uids, err := client.ShardUIDs()
		if err != nil {
			return fmt.Errorf("identify shards for plan: %w", err)
		}
		return rebalance.ApplyPlan(ctx, client, stdout, plan, uids, opts.force, opts.timeout)
	}
	runOpts := rebalance.Options{
		Planner: planners[opts.rebalanceType](),
	}
	if opts.planOut != "" {
		uids, err := client.ShardUIDs()
		if err != nil {
			return fmt.Errorf("identify shards for plan: %w", err)
		}
		policy := rebalance.PlanPolicy{Type: opts.rebalanceType}
		if planner, ok := runOpts.Planner.(rebalance.MILPPlanner); ok {
			policy.Parameters = map[string]float64{"migrationCost": planner.MigrationCost}
		}
		runOpts.PlanOutput = &rebalance.PlanOutput{
			Path: opts.planOut, Policy: policy, ShardUIDs: uids,
		}
	}
	return rebalance.Run(ctx, client, stdout, runOpts)
}
