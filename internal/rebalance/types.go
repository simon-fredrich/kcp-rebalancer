package rebalance

import (
	"sort"
)

type Workspace struct {
	Cluster string `json:"cluster"`
	Path    string `json:"path"`
	Weight  int    `json:"weight"`
}

type Move struct {
	Workspace Workspace `json:"workspace"`
	From      string    `json:"from"`
	To        string    `json:"to"`
}

// Inventory maps shard names to the workspaces they host.
type Inventory map[string][]Workspace

type SubjectKind string

const (
	ShardSubject     SubjectKind = "shard"
	WorkspaceSubject SubjectKind = "workspace"
)

// supply shard names from inventory
func shardNames(inventory Inventory) []string {
	names := make([]string, 0, len(inventory))
	for name := range inventory {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
