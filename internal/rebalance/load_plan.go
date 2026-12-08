package rebalance

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
)

// LoadPlan reads and validates a previously saved plan.
func LoadPlan(path string) (SavedPlan, error) {
	file, err := os.Open(path)
	if err != nil {
		return SavedPlan{}, fmt.Errorf("open plan: %w", err)
	}
	defer file.Close()
	decoder := json.NewDecoder(file)
	decoder.DisallowUnknownFields()
	var plan SavedPlan
	if err := decoder.Decode(&plan); err != nil {
		return SavedPlan{}, fmt.Errorf("decode plan: %w", err)
	}
	var extra json.RawMessage
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return SavedPlan{}, fmt.Errorf("decode plan: unexpected trailing JSON")
		}
		return SavedPlan{}, fmt.Errorf("decode plan: %w", err)
	}
	if err := plan.validate(); err != nil {
		return SavedPlan{}, fmt.Errorf("invalid plan: %w", err)
	}
	return plan, nil
}

func (plan SavedPlan) validate() error {
	if plan.Version != 1 {
		return fmt.Errorf("unsupported version %d", plan.Version)
	}
	if len(plan.Inventory) == 0 || len(plan.ShardUIDs) != len(plan.Inventory) || plan.Moves == nil {
		return fmt.Errorf("missing inventory, shard identities, or moves")
	}
	seenUIDs, seenClusters := map[string]bool{}, map[string]bool{}
	for name, workspaces := range plan.Inventory {
		uid := plan.ShardUIDs[name]
		if name == "" || uid == "" || seenUIDs[uid] || workspaces == nil {
			return fmt.Errorf("invalid identity or inventory for shard %q", name)
		}
		seenUIDs[uid] = true
		for _, workspace := range workspaces {
			if workspace.Cluster == "" || workspace.Path == "" || workspace.Weight < 0 || seenClusters[workspace.Cluster] {
				return fmt.Errorf("invalid or duplicate workspace %q", workspace.Cluster)
			}
			seenClusters[workspace.Cluster] = true
		}
	}
	if _, err := plan.Policy.planner(); err != nil {
		return err
	}
	if err := validateMoves(plan.Inventory, plan.Moves); err != nil {
		return fmt.Errorf("invalid move: %w", err)
	}
	return nil
}

func (policy PlanPolicy) planner() (Planner, error) {
	switch policy.Type {
	case "count":
		if len(policy.Parameters) == 0 {
			return CountPlanner{}, nil
		}
	case "milp":
		if cost, ok := policy.Parameters["migrationCost"]; ok && len(policy.Parameters) == 1 &&
			cost > 0 && !math.IsInf(cost, 0) && !math.IsNaN(cost) {
			return MILPPlanner{MigrationCost: cost}, nil
		}
	}
	return nil, fmt.Errorf("unknown policy or invalid parameters for %q", policy.Type)
}
