package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/simon-fredrich/kcp-rebalancer/internal/rebalance"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

func TestParseDefaults(t *testing.T) {
	opts, err := parse(nil, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if opts.apply || opts.timeout != 10*time.Minute || opts.rebalanceType != "count" ||
		opts.kcp != "/tmp/kcp-admin.kubeconfig" || len(opts.shards) != 0 {
		t.Fatalf("unexpected defaults: %+v", opts)
	}
}

func TestParseOverrides(t *testing.T) {
	opts, err := parse([]string{"--apply", "--plan-in=plan.json", "--migration-timeout=2m",
		"--kcp-kubeconfig=kcp.yaml",
		"--shard-server=root=https://localhost:8443/", "--shard-server=shard-1=https://localhost:8444"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if !opts.apply || opts.timeout != 2*time.Minute || opts.kcp != "kcp.yaml" ||
		opts.shards["root"] != "https://localhost:8443" || opts.shards["shard-1"] != "https://localhost:8444" {
		t.Fatalf("unexpected options: %+v", opts)
	}
}

func TestParseRejectsUnknownRebalanceType(t *testing.T) {
	_, err := parse([]string{"--rebalance-type=cpu-magic"}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), `unknown --rebalance-type "cpu-magic"; available: count`) {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestRunRejectsArgumentsBeforeConnecting(t *testing.T) {
	for _, args := range [][]string{
		{"positional"}, {"--migration-timeout=0"}, {"--migration-timeout=-1m"},
		{"--migration-timeout=invalid"}, {"--unknown"}, {"--rebalance-type=unknown"}, {"--rebalance-type="},
		{"--apply"}, {"--apply", "--plan-out=plan.json"}, {"--plan-out="},
		{"--force"}, {"--apply", "--plan-in="}, {"--plan-in=plan.json", "--plan-out=plan.json", "--rebalance-type=count"},
		{"--plan-in=plan.json", "--plan-out=plan.json"}, {"--plan-in=plan.json", "--rebalance-type=count"},
		{"--apply", "--plan-in=plan.json", "--rebalance-type=count"},
		{"--hosting-kubeconfig=hosting.yaml"}, {"--namespace=kcp"},
		{"--shard-server=root=http://localhost:8443"}, {"--shard-server=root=https://localhost:8443/clusters/root"},
		{"--shard-server=https://localhost:8443"}, {"--shard-server==https://localhost:8443"},
		{"--shard-server=root=https://localhost:8443?query"}, {"--shard-server=root=https://user@localhost:8443"},
	} {
		if _, err := parse(args, io.Discard); err == nil {
			t.Fatalf("expected error for %v", args)
		}
	}
}

func TestHelp(t *testing.T) {
	var stderr bytes.Buffer
	if err := Run(context.Background(), []string{"--help"}, io.Discard, &stderr); !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("expected help, got %v", err)
	}
	if !strings.Contains(stderr.String(), "Usage of rebalance:") || !strings.Contains(stderr.String(), "-apply") ||
		!strings.Contains(stderr.String(), "-rebalance-type") ||
		!strings.Contains(stderr.String(), "-plan-out") || !strings.Contains(stderr.String(), "-plan-in") ||
		!strings.Contains(stderr.String(), "-force") {
		t.Fatalf("unexpected help: %s", stderr.String())
	}
}

func TestRunWritesPlanFile(t *testing.T) {
	var moved atomic.Bool
	shard := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/clusters/*/apis/core.kcp.io/v1alpha1/logicalclusters" {
			t.Errorf("unexpected shard request: %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		if moved.Load() {
			fmt.Fprint(w, `{"kind":"LogicalClusterList","items":[
				{"metadata":{"annotations":{"kcp.io/cluster":"one","kcp.io/path":"root:one"}},"status":{"phase":"Ready"}}
			]}`)
		} else {
			fmt.Fprint(w, `{"kind":"LogicalClusterList","items":[]}`)
		}
	}))
	defer shard.Close()
	root := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/services/admin/apis/core.kcp.io/v1alpha1/shards":
			fmt.Fprintf(w, `{"apiVersion":"core.kcp.io/v1alpha1","kind":"ShardList","items":[
					{"metadata":{"name":"root","uid":"root-uid"},"spec":{"baseURL":%q}},
					{"metadata":{"name":"other","uid":"other-uid"},"spec":{"baseURL":%q}}
				]}`, "https://unused-root", shard.URL)
		case "/clusters/*/apis/core.kcp.io/v1alpha1/logicalclusters":
			if moved.Load() {
				fmt.Fprint(w, `{"kind":"LogicalClusterList","items":[
					{"metadata":{"annotations":{"kcp.io/cluster":"two","kcp.io/path":"root:two"}},"status":{"phase":"Ready"}}
				]}`)
			} else {
				fmt.Fprint(w, `{"kind":"LogicalClusterList","items":[
					{"metadata":{"annotations":{"kcp.io/cluster":"one","kcp.io/path":"root:one"}},"status":{"phase":"Ready"}},
					{"metadata":{"annotations":{"kcp.io/cluster":"two","kcp.io/path":"root:two"}},"status":{"phase":"Ready"}}
				]}`)
			}
		case "/clusters/root/apis/migration.kcp.io/v1alpha1/logicalclustermigrations":
			if r.Method == http.MethodGet {
				fmt.Fprint(w, `{"apiVersion":"migration.kcp.io/v1alpha1","kind":"LogicalClusterMigrationList","items":[]}`)
			} else if r.Method == http.MethodPost {
				var request struct {
					Spec struct {
						Cluster     string `json:"logicalCluster"`
						Destination string `json:"destinationShard"`
					} `json:"spec"`
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil ||
					request.Spec.Cluster != "one" || request.Spec.Destination != "other" || moved.Load() {
					t.Errorf("unexpected migration request: %+v, %v", request, err)
				}
				moved.Store(true)
				fmt.Fprint(w, `{"apiVersion":"migration.kcp.io/v1alpha1","kind":"LogicalClusterMigration","metadata":{"name":"rebalance-test"}}`)
			} else {
				t.Errorf("unexpected migration method: %s", r.Method)
			}
		case "/clusters/root/apis/migration.kcp.io/v1alpha1/logicalclustermigrations/rebalance-test":
			fmt.Fprint(w, `{"apiVersion":"migration.kcp.io/v1alpha1","kind":"LogicalClusterMigration","metadata":{"name":"rebalance-test"},"status":{"phase":"Completed"}}`)
		default:
			t.Errorf("unexpected root request: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer root.Close()
	config := clientcmdapi.Config{
		Clusters:       map[string]*clientcmdapi.Cluster{"kcp": {Server: root.URL, InsecureSkipTLSVerify: true}},
		AuthInfos:      map[string]*clientcmdapi.AuthInfo{"admin": {Token: "test-token"}},
		Contexts:       map[string]*clientcmdapi.Context{"admin": {Cluster: "kcp", AuthInfo: "admin"}},
		CurrentContext: "admin",
	}
	dir := t.TempDir()
	kubeconfig := filepath.Join(dir, "kubeconfig")
	if err := clientcmd.WriteToFile(config, kubeconfig); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "plan.json")
	var out bytes.Buffer
	if err := Run(context.Background(), []string{
		"--kcp-kubeconfig=" + kubeconfig, "--shard-server=root=" + root.URL, "--plan-out=" + path,
	}, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var plan struct {
		Version   int                  `json:"version"`
		Policy    rebalance.PlanPolicy `json:"policy"`
		ShardUIDs map[string]string    `json:"shardUIDs"`
		Inventory rebalance.Inventory  `json:"inventory"`
		Moves     []rebalance.Move     `json:"moves"`
	}
	if err := json.Unmarshal(data, &plan); err != nil {
		t.Fatal(err)
	}
	if plan.Version != 1 || plan.Policy.Type != "count" || plan.ShardUIDs["root"] != "root-uid" ||
		plan.ShardUIDs["other"] != "other-uid" || len(plan.Inventory["root"]) != 2 ||
		len(plan.Moves) != 1 || plan.Moves[0].Workspace.Cluster != "one" ||
		plan.Moves[0].From != "root" || plan.Moves[0].To != "other" {
		t.Fatalf("unexpected plan: %+v", plan)
	}
	if !strings.Contains(out.String(), "MOVE root:one (one): root -> other") ||
		!strings.Contains(out.String(), "--apply --plan-in=FILE") {
		t.Fatalf("unexpected output: %s", out.String())
	}
	milpPath := filepath.Join(dir, "milp.json")
	if err := Run(context.Background(), []string{
		"--kcp-kubeconfig=" + kubeconfig, "--shard-server=root=" + root.URL,
		"--rebalance-type=milp", "--plan-out=" + milpPath,
	}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	data, err = os.ReadFile(milpPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &plan); err != nil {
		t.Fatal(err)
	}
	if plan.Policy.Type != "milp" || plan.Policy.Parameters["migrationCost"] != 1 {
		t.Fatalf("incorrect MILP policy: %+v", plan.Policy)
	}
	args := []string{"--kcp-kubeconfig=" + kubeconfig, "--shard-server=root=" + root.URL,
		"--apply", "--plan-in=" + path}
	out.Reset()
	if err := Run(context.Background(), args, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	if !moved.Load() || !strings.Contains(out.String(), "Verified: final placement satisfies the policy") {
		t.Fatalf("saved plan not applied: %s", out.String())
	}
	out.Reset()
	if err := Run(context.Background(), args, &out, io.Discard); err == nil ||
		!strings.Contains(out.String(), "STALE root:one (one)") {
		t.Fatalf("expected stale plan on retry: %v, %s", err, out.String())
	}
	out.Reset()
	if err := Run(context.Background(), append(args, "--force"), &out, io.Discard); err != nil ||
		!strings.Contains(out.String(), "skipping 1 stale moves") {
		t.Fatalf("expected forced retry to skip stale move: %v, %s", err, out.String())
	}
}

func TestRunPrintsSavedPlanWithoutConnecting(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "plan.json")

	one := rebalance.Workspace{Cluster: "one", Path: "root:one", Weight: 1}
	two := rebalance.Workspace{Cluster: "two", Path: "root:two", Weight: 1}
	plan := rebalance.SavedPlan{
		Version:   1,
		Policy:    rebalance.PlanPolicy{Type: "count"},
		ShardUIDs: map[string]string{"a": "uid-a", "b": "uid-b"},
		Inventory: rebalance.Inventory{
			"a": {one, two},
			"b": {},
		},
		Moves: []rebalance.Move{
			{Workspace: two, From: "a", To: "b"},
		},
	}

	data, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	err = Run(context.Background(), []string{
		"--plan-in=" + path,
		"--kcp-kubeconfig=" + filepath.Join(dir, "does-not-exist"),
	}, &out, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "MOVE root:two (two): a -> b") {
		t.Fatalf("saved move missing from output: %s", out.String())
	}
}
