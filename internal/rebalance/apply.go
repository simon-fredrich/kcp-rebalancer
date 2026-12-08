package rebalance

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"
)

// ApplyPlan executes saved moves without recalculating them.
func ApplyPlan(ctx context.Context, backend Backend, out io.Writer, plan SavedPlan, shardUIDs map[string]string, force bool, timeout time.Duration) error {
	if err := plan.validate(); err != nil {
		return fmt.Errorf("invalid plan: %w", err)
	}
	if timeout <= 0 {
		return fmt.Errorf("migration timeout must be positive")
	}
	matching := 0
	for name, uid := range plan.ShardUIDs {
		if current, exists := shardUIDs[name]; exists {
			if current != uid {
				return fmt.Errorf("shard %q has a different UID; refusing to apply plan", name)
			}
			matching++
		}
	}
	if matching == 0 {
		return fmt.Errorf("no saved shard identities match the current cluster")
	}

	inventory, err := backend.Inventory(ctx)
	if err != nil {
		return err
	}
	differences := inventoryDifferences(plan.Inventory, inventory)
	var moves []Move
	var stale []string
	for _, move := range plan.Moves {
		current, found := workspaceOnShard(inventory[move.From], move.Workspace.Cluster)
		_, destinationExists := inventory[move.To]
		switch {
		case !found:
			stale = append(stale, fmt.Sprintf("STALE %s (%s): no longer on source shard %s",
				move.Workspace.Path, move.Workspace.Cluster, move.From))
		case !destinationExists:
			stale = append(stale, fmt.Sprintf("STALE %s (%s): destination shard %s no longer exists",
				move.Workspace.Path, move.Workspace.Cluster, move.To))
		default:
			move.Workspace = current
			moves = append(moves, move)
		}
	}
	if len(differences) != 0 || len(stale) != 0 {
		for _, line := range append(differences, stale...) {
			if _, err := fmt.Fprintln(out, line); err != nil {
				return fmt.Errorf("report stale plan: %w", err)
			}
		}
		if !force {
			return fmt.Errorf("plan is stale; review differences and use --force to skip stale moves")
		}
		if _, err := fmt.Fprintf(out, "Force: skipping %d stale moves; remaining moves may not satisfy the saved policy.\n", len(stale)); err != nil {
			return fmt.Errorf("report forced plan: %w", err)
		}
	} else if force {
		if _, err := fmt.Fprintln(out, "Force: policy satisfaction will not be checked."); err != nil {
			return fmt.Errorf("report forced plan: %w", err)
		}
	}
	if err := backend.CheckMigrations(ctx); err != nil {
		return err
	}
	for _, move := range moves {
		current, err := backend.Inventory(ctx)
		if err != nil {
			return err
		}
		if !sameInventory(inventory, current) {
			return fmt.Errorf("placement changed during execution; inspect completed migrations and generate a new plan")
		}
		if err := backend.Migrate(ctx, move, timeout); err != nil {
			return err
		}
		applyMove(inventory, move)
	}
	final, err := backend.Inventory(ctx)
	if err != nil {
		return err
	}
	if !sameInventory(inventory, final) {
		return fmt.Errorf("final placement does not match the plan; inspect the cluster")
	}
	if !force {
		planner, err := plan.Policy.planner()
		if err != nil {
			return err
		}
		assessment, err := planner.Assess(final)
		if err != nil {
			return fmt.Errorf("assess final placement: %w", err)
		}
		if !assessment.Satisfied {
			return fmt.Errorf("final placement does not satisfy the policy: %s; inspect the cluster",
				strings.Join(assessment.Reasons, "; "))
		}
		_, err = fmt.Fprintln(out, "Verified: final placement satisfies the policy.")
		return err
	}
	_, err = fmt.Fprintln(out, "Verified: final placement matches the remaining moves; policy not checked.")
	return err
}

func workspaceOnShard(workspaces []Workspace, cluster string) (Workspace, bool) {
	for _, workspace := range workspaces {
		if workspace.Cluster == cluster {
			return workspace, true
		}
	}
	return Workspace{}, false
}

func inventoryDifferences(saved, current Inventory) []string {
	type placement struct {
		shard     string
		workspace Workspace
	}
	old, now := map[string]placement{}, map[string]placement{}
	shards, clusters := map[string]bool{}, map[string]bool{}
	for name, items := range saved {
		shards[name] = true
		for _, workspace := range items {
			old[workspace.Cluster] = placement{name, workspace}
			clusters[workspace.Cluster] = true
		}
	}
	for name, items := range current {
		shards[name] = true
		for _, workspace := range items {
			now[workspace.Cluster] = placement{name, workspace}
			clusters[workspace.Cluster] = true
		}
	}
	var result []string
	names := make([]string, 0, len(shards))
	for name := range shards {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		_, was := saved[name]
		_, is := current[name]
		if was && !is {
			result = append(result, fmt.Sprintf("DIFF shard %s: removed", name))
		} else if !was && is {
			result = append(result, fmt.Sprintf("DIFF shard %s: added", name))
		}
	}
	names = names[:0]
	for cluster := range clusters {
		names = append(names, cluster)
	}
	sort.Strings(names)
	for _, cluster := range names {
		before, was := old[cluster]
		after, is := now[cluster]
		switch {
		case !was:
			result = append(result, fmt.Sprintf("DIFF workspace %s (%s): added on %s", after.workspace.Path, cluster, after.shard))
		case !is:
			result = append(result, fmt.Sprintf("DIFF workspace %s (%s): removed from %s", before.workspace.Path, cluster, before.shard))
		case before != after:
			result = append(result, fmt.Sprintf("DIFF workspace %s: shard %s -> %s, path %q -> %q, weight %d -> %d",
				cluster, before.shard, after.shard, before.workspace.Path, after.workspace.Path, before.workspace.Weight, after.workspace.Weight))
		}
	}
	return result
}
