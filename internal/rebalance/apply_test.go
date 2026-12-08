package rebalance

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestApplyStalePlanAndForce(t *testing.T) {
	plan := testPlan(t)
	backend := newBackend()
	applyMove(backend.inventory, Move{Workspace: plan.Moves[0].Workspace, From: "a", To: "c"})
	var out bytes.Buffer
	err := ApplyPlan(context.Background(), backend, &out, plan, plan.ShardUIDs, false, time.Minute)
	if err == nil || !strings.Contains(err.Error(), "stale") ||
		!strings.Contains(out.String(), "DIFF workspace one") ||
		!strings.Contains(out.String(), "STALE root:one (one)") || len(backend.moves) != 0 {
		t.Fatalf("expected reported drift and no migrations: %v, %s, %+v", err, out.String(), backend.moves)
	}

	out.Reset()
	err = ApplyPlan(context.Background(), backend, &out, plan, plan.ShardUIDs, true, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(backend.moves, plan.Moves[1:]) ||
		!strings.Contains(out.String(), "skipping 1 stale moves") ||
		!strings.Contains(out.String(), "policy not checked") {
		t.Fatalf("expected remaining move only: %s, %+v", out.String(), backend.moves)
	}
	assessment, err := (CountPlanner{}).Assess(backend.inventory)
	if err != nil || assessment.Satisfied {
		t.Fatalf("expected an unsatisfied policy to be allowed: %+v, %v", assessment, err)
	}
}

func TestApplyForceSkipsRemovedDestination(t *testing.T) {
	plan := testPlan(t)
	backend := newBackend()
	delete(backend.inventory, "b")
	uids := map[string]string{"a": "uid-a", "c": "uid-c"}
	var out bytes.Buffer
	if err := ApplyPlan(context.Background(), backend, &out, plan, uids, true, time.Minute); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(backend.moves, plan.Moves[1:]) ||
		!strings.Contains(out.String(), "DIFF shard b: removed") ||
		!strings.Contains(out.String(), "destination shard b no longer exists") {
		t.Fatalf("unexpected result: %s, %+v", out.String(), backend.moves)
	}
}

func TestApplyRejectsWrongClusterEvenWithForce(t *testing.T) {
	plan := testPlan(t)
	for _, uids := range []map[string]string{
		{"a": "different", "b": "uid-b", "c": "uid-c"},
		{"other": "different"},
	} {
		backend := newBackend()
		err := ApplyPlan(context.Background(), backend, io.Discard, plan, uids, true, time.Minute)
		if err == nil || backend.reads != 0 || len(backend.moves) != 0 {
			t.Fatalf("wrong cluster not rejected: %v, %+v", err, backend)
		}
	}
}

func TestApplyRejectsInvalidSavedMoveEvenWithForce(t *testing.T) {
	plan := testPlan(t)
	plan.Moves[0].To = "missing"
	backend := newBackend()
	err := ApplyPlan(context.Background(), backend, io.Discard, plan, plan.ShardUIDs, true, time.Minute)
	if err == nil || !strings.Contains(err.Error(), "invalid move") || backend.reads != 0 || len(backend.moves) != 0 {
		t.Fatalf("invalid saved move not rejected: %v, %+v", err, backend)
	}
}

func TestApplyChecksSavedPolicyUnlessForced(t *testing.T) {
	plan := testPlan(t)
	plan.Moves = []Move{}
	backend := newBackend()
	err := ApplyPlan(context.Background(), backend, io.Discard, plan, plan.ShardUIDs, false, time.Minute)
	if err == nil || !strings.Contains(err.Error(), "does not satisfy the policy") {
		t.Fatalf("expected unsatisfied policy error, got %v", err)
	}
	if err := ApplyPlan(context.Background(), backend, io.Discard, plan, plan.ShardUIDs, true, time.Minute); err != nil {
		t.Fatalf("forced application should not assess the policy: %v", err)
	}
}

func TestApplyForcePreservesMovesWhenWorkspaceDetailsChange(t *testing.T) {
	plan := testPlan(t)
	backend := newBackend()
	for i := range backend.inventory["a"] {
		if backend.inventory["a"][i].Cluster == "one" {
			backend.inventory["a"][i].Path = "root:renamed"
		}
	}
	var out bytes.Buffer
	if err := ApplyPlan(context.Background(), backend, &out, plan, plan.ShardUIDs, true, time.Minute); err != nil {
		t.Fatal(err)
	}
	if len(backend.moves) != 2 || backend.moves[0].Workspace.Path != "root:renamed" ||
		!strings.Contains(out.String(), `path "root:one" -> "root:renamed"`) {
		t.Fatalf("expected both moves and updated workspace details: %s, %+v", out.String(), backend.moves)
	}
}

func TestLoadPlanRejectsInvalidFiles(t *testing.T) {
	plan := testPlan(t)
	data, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name string
		data []byte
	}{
		{"malformed", []byte("{")},
		{"trailing-json", append(append([]byte{}, data...), []byte(` {}`)...)},
		{"unknown-field", []byte(`{"version":1,"unexpected":true}`)},
		{"missing-data", []byte(`{"version":1}`)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "plan.json")
			if err := os.WriteFile(path, tt.data, 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := LoadPlan(path); err == nil {
				t.Fatal("expected invalid plan error")
			}
		})
	}
}
