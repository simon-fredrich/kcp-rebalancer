package rebalance

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

type fakeBackend struct {
	inventory     Inventory
	reads, checks int
	moves         []Move
	readErr       error
	checkErr      error
	moveErr       error
	changeOnRead  int
	skipMove      bool
}

func (b *fakeBackend) Inventory(context.Context) (Inventory, error) {
	b.reads++
	if b.readErr != nil {
		return nil, b.readErr
	}
	result := cloneInventory(b.inventory)
	if b.reads == b.changeOnRead {
		result["a"] = append(result["a"], Workspace{Cluster: "unexpected", Path: "root:unexpected"})
	}
	return result, nil
}

func (b *fakeBackend) CheckMigrations(context.Context) error {
	b.checks++
	return b.checkErr
}

func (b *fakeBackend) Migrate(_ context.Context, m Move, timeout time.Duration) error {
	b.moves = append(b.moves, m)
	if timeout != time.Minute {
		return errors.New("incorrect migration timeout")
	}
	if b.moveErr != nil {
		return b.moveErr
	}
	if !b.skipMove {
		for i, w := range b.inventory[m.From] {
			if w == m.Workspace {
				b.inventory[m.From] = append(b.inventory[m.From][:i], b.inventory[m.From][i+1:]...)
				break
			}
		}
		b.inventory[m.To] = append(b.inventory[m.To], m.Workspace)
	}
	return nil
}

func newBackend() *fakeBackend {
	return &fakeBackend{inventory: Inventory{
		"a": {{"three", "root:three", 1}, {"one", "root:one", 1}, {"two", "root:two", 1}},
		"b": {},
		"c": {},
	}}
}

// fakePlanner returns fixed results so runner behavior can be tested
// independently of a real policy.
type fakePlanner struct {
	moves              []Move
	planErr, assessErr error
	assessment         Assessment
}

func (p fakePlanner) Plan(Inventory) ([]Move, error) { return p.moves, p.planErr }

func (p fakePlanner) Assess(Inventory) (Assessment, error) { return p.assessment, p.assessErr }

func (fakePlanner) PrintPlan(io.Writer, Inventory, Assessment, []Move) error { return nil }

func countOptions(_ bool) Options {
	return Options{Planner: CountPlanner{}}
}

func testPlan(t *testing.T) SavedPlan {
	t.Helper()
	inventory := newBackend().inventory
	moves, err := (CountPlanner{}).Plan(inventory)
	if err != nil {
		t.Fatal(err)
	}
	return SavedPlan{Version: 1, Policy: PlanPolicy{Type: "count"}, Inventory: inventory,
		ShardUIDs: map[string]string{"a": "uid-a", "b": "uid-b", "c": "uid-c"}, Moves: moves}
}

func TestRunDryRun(t *testing.T) {
	backend := newBackend()
	var out bytes.Buffer
	if err := Run(context.Background(), backend, &out, countOptions(false)); err != nil {
		t.Fatal(err)
	}
	want := "SHARD  CURRENT WORKSPACES  PLANNED WORKSPACES\n" +
		"a      3                   1\nb      0                   1\nc      0                   1\n" +
		"Current placement does not satisfy the policy: shard a has 3 workspaces and shard b has 0; counts may differ by at most one\n" +
		"MOVE root:one (one): a -> b\nMOVE root:three (three): a -> c\n" +
		"Dry-run: 2 migrations planned; no resources changed. Apply a saved plan with --apply --plan-in=FILE.\n"
	if out.String() != want {
		t.Fatalf("unexpected output:\n%s\nwant:\n%s", out.String(), want)
	}
	if backend.reads != 1 || backend.checks != 0 || len(backend.moves) != 0 {
		t.Fatalf("dry-run performed writes or extra checks: %+v", backend)
	}
}

func TestRunSavesPlan(t *testing.T) {
	backend := newBackend()
	original := cloneInventory(backend.inventory)
	path := filepath.Join(t.TempDir(), "plan.json")
	opts := countOptions(false)
	opts.PlanOutput = &PlanOutput{Path: path, Policy: PlanPolicy{Type: "count"}, ShardUIDs: map[string]string{
		"a": "uid-a", "b": "uid-b", "c": "uid-c",
	}}
	var out bytes.Buffer
	if err := Run(context.Background(), backend, &out, opts); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var plan SavedPlan
	if err := json.Unmarshal(data, &plan); err != nil {
		t.Fatal(err)
	}
	wantMoves, err := (CountPlanner{}).Plan(original)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Version != 1 || plan.Policy.Type != "count" || !reflect.DeepEqual(plan.ShardUIDs, opts.PlanOutput.ShardUIDs) ||
		!reflect.DeepEqual(plan.Inventory, original) || !reflect.DeepEqual(plan.Moves, wantMoves) {
		t.Fatalf("incorrect saved plan: %+v", plan)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0077 != 0 || backend.checks != 0 || len(backend.moves) != 0 ||
		!strings.Contains(out.String(), "--apply --plan-in=FILE") {
		t.Fatalf("unsafe dry-run: mode=%v backend=%+v output=%s", info.Mode(), backend, out.String())
	}
	if err := Run(context.Background(), backend, io.Discard, opts); err == nil {
		t.Fatal("expected error rather than overwriting an existing plan")
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(data, after) {
		t.Fatalf("existing plan changed: %v", err)
	}
}

func TestRunSavesEmptyPlan(t *testing.T) {
	backend := &fakeBackend{inventory: Inventory{"a": {}}}
	path := filepath.Join(t.TempDir(), "plan.json")
	opts := countOptions(false)
	opts.PlanOutput = &PlanOutput{Path: path, Policy: PlanPolicy{Type: "count"}, ShardUIDs: map[string]string{"a": "uid-a"}}
	if err := Run(context.Background(), backend, io.Discard, opts); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var plan SavedPlan
	if err := json.Unmarshal(data, &plan); err != nil {
		t.Fatal(err)
	}
	if plan.Moves == nil || len(plan.Moves) != 0 {
		t.Fatalf("expected empty moves array, got %s", data)
	}
}

func TestRunDoesNotSaveInvalidPlan(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plan.json")
	opts := Options{
		Planner:    fakePlanner{moves: []Move{{Workspace: Workspace{Cluster: "missing"}, From: "a", To: "b"}}},
		PlanOutput: &PlanOutput{Path: path, Policy: PlanPolicy{Type: "count"}},
	}
	if err := Run(context.Background(), newBackend(), io.Discard, opts); err == nil {
		t.Fatal("expected invalid move error")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("invalid plan file exists or cannot be checked: %v", err)
	}
}

func TestRunApply(t *testing.T) {
	backend := newBackend()
	plan := testPlan(t)
	var out bytes.Buffer
	if err := ApplyPlan(context.Background(), backend, &out, plan, plan.ShardUIDs, false, time.Minute); err != nil {
		t.Fatal(err)
	}
	if backend.reads != 4 || backend.checks != 1 || !reflect.DeepEqual(backend.moves, plan.Moves) {
		t.Fatalf("incorrect execution sequence: %+v", backend)
	}
	assessment, _ := CountPlanner{}.Assess(backend.inventory)
	if !assessment.Satisfied || !strings.Contains(out.String(), "Verified:") {
		t.Fatalf("not verified: %s", out.String())
	}
}

func TestRunStopsOnErrors(t *testing.T) {
	sentinel := errors.New("backend unavailable")
	for _, tt := range []struct {
		name      string
		configure func(*fakeBackend)
		want      string
		moves     int
	}{
		{"inventory", func(b *fakeBackend) { b.readErr = sentinel }, sentinel.Error(), 0},
		{"active-migration", func(b *fakeBackend) { b.checkErr = sentinel }, sentinel.Error(), 0},
		{"placement-drift", func(b *fakeBackend) { b.changeOnRead = 2 }, "placement changed", 0},
		{"migration", func(b *fakeBackend) { b.moveErr = sentinel }, sentinel.Error(), 1},
		{"final-verification", func(b *fakeBackend) { b.changeOnRead = 4 }, "final placement", 2},
		{"move-not-applied", func(b *fakeBackend) { b.skipMove = true }, "placement changed", 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			backend := newBackend()
			plan := testPlan(t)
			tt.configure(backend)
			var out bytes.Buffer
			err := ApplyPlan(context.Background(), backend, &out, plan, plan.ShardUIDs, false, time.Minute)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("expected %q, got %v", tt.want, err)
			}
			if len(backend.moves) != tt.moves || strings.Contains(out.String(), "Verified:") {
				t.Fatalf("continued after error: %+v; output: %s", backend, out.String())
			}
		})
	}
}

func TestRunRejectsPlannerResults(t *testing.T) {
	sentinel := errors.New("planner failed")
	one := Workspace{"one", "root:one", 1}
	for _, tt := range []struct {
		name    string
		planner fakePlanner
		want    string
	}{
		{"plan-error", fakePlanner{planErr: sentinel}, sentinel.Error()},
		{"assess-error", fakePlanner{assessErr: sentinel}, sentinel.Error()},
		{"wrong-source", fakePlanner{moves: []Move{{one, "b", "c"}}}, "not on source shard"},
		{"unknown-workspace", fakePlanner{moves: []Move{{Workspace{"x", "root:x", 1}, "a", "b"}}}, "not on source shard"},
		{"unknown-destination", fakePlanner{moves: []Move{{one, "a", "missing"}}}, "invalid destination"},
		{"same-shard", fakePlanner{moves: []Move{{one, "a", "a"}}}, "invalid destination"},
		{"moved-twice", fakePlanner{moves: []Move{{one, "a", "b"}, {one, "b", "c"}}}, "more than once"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			backend := newBackend()
			var out bytes.Buffer
			opts := Options{Planner: tt.planner}
			err := Run(context.Background(), backend, &out, opts)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("expected %q, got %v", tt.want, err)
			}
			if len(backend.moves) != 0 || strings.Contains(out.String(), "Verified:") {
				t.Fatalf("continued after error: %+v; output: %s", backend, out.String())
			}
		})
	}
}

func TestSameInventory(t *testing.T) {
	a := Inventory{"a": {{"one", "root:one", 1}, {"two", "root:two", 1}}, "b": {}}
	b := Inventory{"a": {{"two", "root:two", 1}, {"one", "root:one", 1}}, "b": {}}
	if !sameInventory(a, b) {
		t.Fatal("ordering should not affect comparison")
	}
	b["a"] = b["a"][:1]
	b["b"] = []Workspace{{"one", "root:one", 1}}
	if sameInventory(a, b) {
		t.Fatal("placement change was not detected")
	}
}
