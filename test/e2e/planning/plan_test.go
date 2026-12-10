package planning

import (
	"bytes"
	"context"
	"flag"
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/simon-fredrich/kcp-rebalancer/internal/cli"
	"github.com/simon-fredrich/kcp-rebalancer/internal/kcp"
	"github.com/simon-fredrich/kcp-rebalancer/internal/rebalance"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

var (
	kcpKubeconfig       = flag.String("kcp-kubeconfig", "", "Front-proxy admin kubeconfig for workspace creation")
	rootShardKubeconfig = flag.String("root-shard-kubeconfig", "", "Root-shard admin kubeconfig; shard-client certificate and key must be alongside it")
)

func TestPlan(t *testing.T) {
	if *kcpKubeconfig == "" && *rootShardKubeconfig == "" {
		t.Skip("requires -kcp-kubeconfig and -root-shard-kubeconfig for a dedicated sharded test server")
	}
	if *kcpKubeconfig == "" || *rootShardKubeconfig == "" {
		t.Fatal("supply both -kcp-kubeconfig and -root-shard-kubeconfig")
	}
	rootShardPath, err := filepath.Abs(*rootShardKubeconfig)
	if err != nil {
		t.Fatal(err)
	}

	// The shard-client certificate is trusted by both shards for wildcard inventory.
	shardDir := filepath.Dir(rootShardPath)
	config, err := clientcmd.LoadFromFile(rootShardPath)
	if err != nil {
		t.Fatal(err)
	}
	currentContext := config.Contexts[config.CurrentContext]
	if currentContext == nil {
		t.Fatal("root shard kubeconfig has no current context")
	}
	config.AuthInfos = map[string]*clientcmdapi.AuthInfo{
		"rebalancer-test": {
			ClientCertificate: filepath.Join(shardDir, "shard-client-cert.crt"),
			ClientKey:         filepath.Join(shardDir, "shard-client-cert.key"),
		},
	}
	currentContext.AuthInfo = "rebalancer-test"
	if err := clientcmdapi.FlattenConfig(config); err != nil {
		t.Fatal(err)
	}
	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	if err := clientcmd.WriteToFile(*config, kubeconfig); err != nil {
		t.Fatal(err)
	}

	backend, err := kcp.Connect(t.Context(), kubeconfig, nil, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	initial, err := backend.Inventory(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(initial) != 2 || initial["root"] == nil || initial["shard-1"] == nil ||
		len(initial["root"]) != 0 || len(initial["shard-1"]) != 0 {
		t.Fatal("use a dedicated two-shard test server with no user workspaces")
	}

	// Create workspaces as kcp-admin; reserve the shard identity for inventory.
	rootConfig, err := clientcmd.BuildConfigFromFlags("", *kcpKubeconfig)
	if err != nil {
		t.Fatal(err)
	}
	rootConfig.Timeout = 10 * time.Second
	client, err := dynamic.NewForConfig(rootConfig)
	if err != nil {
		t.Fatal(err)
	}
	workspaces := client.Resource(schema.GroupVersionResource{
		Group: "tenancy.kcp.io", Version: "v1alpha1", Resource: "workspaces",
	})
	for range 4 {
		createWorkspace(t, workspaces)
	}

	// Run the same dry-run code as the CLI; no migration is started.
	planPath := filepath.Join(t.TempDir(), "plan.json")
	var output bytes.Buffer
	err = cli.Run(t.Context(), []string{
		"--kcp-kubeconfig=" + kubeconfig,
		"--rebalance-type=count",
		"--plan-out=" + planPath,
	}, &output, &output)
	if err != nil {
		t.Fatalf("create plan: %v\n%s", err, output.String())
	}
	t.Logf("Rebalancer output:\n%s", output.String())

	plan, err := rebalance.LoadPlan(planPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Inventory["root"]) != 4 || len(plan.Inventory["shard-1"]) != 0 {
		t.Fatalf("expected initial counts root=4, shard-1=0; got %v", plan.Inventory)
	}
	if len(plan.Moves) != 2 {
		t.Fatalf("expected two moves to balance four workspaces, got %d", len(plan.Moves))
	}
	for _, move := range plan.Moves {
		if move.From != "root" || move.To != "shard-1" {
			t.Fatalf("expected root -> shard-1, got %+v", move)
		}
	}
	t.Logf("Found %d shards and planned %d moves", len(plan.Inventory), len(plan.Moves))
}

func createWorkspace(t *testing.T, workspaces dynamic.ResourceInterface) {
	t.Helper()
	workspace, err := workspaces.Create(t.Context(), &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "tenancy.kcp.io/v1alpha1",
			"kind":       "Workspace",
			"metadata":   map[string]interface{}{"generateName": "rebalance-plan-test-"},
			"spec": map[string]interface{}{
				"type": map[string]interface{}{"path": "root", "name": "universal"},
				"location": map[string]interface{}{
					"selector": map[string]interface{}{
						"matchLabels": map[string]interface{}{"name": "root"},
					},
				},
			},
		},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	name := workspace.GetName()
	t.Cleanup(func() {
		// Test contexts are cancelled before cleanup, so deletion needs its own context.
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if err := workspaces.Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("delete workspace %s: %v", name, err)
			return
		}
		if err := wait.PollUntilContextCancel(ctx, time.Second, true, func(ctx context.Context) (bool, error) {
			_, err := workspaces.Get(ctx, name, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				return true, nil
			}
			return false, err
		}); err != nil {
			t.Errorf("wait for workspace %s deletion: %v", name, err)
		}
	})
	err = wait.PollUntilContextTimeout(t.Context(), time.Second, 2*time.Minute, true, func(ctx context.Context) (bool, error) {
		current, err := workspaces.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		workspace = current
		phase, _, err := unstructured.NestedString(workspace.Object, "status", "phase")
		return phase == "Ready", err
	})
	if err != nil {
		t.Fatalf("wait for workspace %s readiness: %v; last status: %v", name, err, workspace.Object["status"])
	}
	t.Logf("Created workspace root:%s on root shard", name)
}
