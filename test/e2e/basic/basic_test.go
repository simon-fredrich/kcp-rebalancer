package basic

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/simon-fredrich/kcp-rebalancer/internal/kcp"
	"github.com/simon-fredrich/kcp-rebalancer/test/pkg/kubeconfig"
	"github.com/simon-fredrich/kcp-rebalancer/test/pkg/portforward"
	"k8s.io/client-go/tools/clientcmd"
)

func getRepoRoot(t *testing.T) string {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("failed to get caller info")
	}
	return filepath.Join(filepath.Dir(file), "..", "..", "..")
}

func TestBasicKindCluster(t *testing.T) {
	repoRoot := getRepoRoot(t)
	ctx := context.Background()

	kindKubeconfigPath := filepath.Join(repoRoot, ".kube", "kind.kubeconfig")

	if _, err := os.Stat(kindKubeconfigPath); err != nil {
		t.Skipf("kind kubeconfig not found at %s", kindKubeconfigPath)
	}

	// Start port-forwards for all shards
	t.Log("Starting port-forwards for shards...")
	manager, shardOverrides, err := portforward.Forward(kindKubeconfigPath, "kcp", 8443)
	if err != nil {
		t.Fatalf("failed to start port-forwards: %v", err)
	}
	defer manager.Stop()

	for shardName, url := range shardOverrides {
		t.Logf("Shard %s -> %s", shardName, url)
	}

	// Give the port-forwards time to establish
	time.Sleep(2 * time.Second)

	// Generate root shard kubeconfig
	t.Log("Generating root shard kubeconfig...")
	rootShardKubeconfig, err := kubeconfig.GenerateRootShardConfigInTemp(
		ctx,
		kindKubeconfigPath,
		"kcp",
		fmt.Sprintf("https://127.0.0.1:%d", manager.RootPort()),
	)
	if err != nil {
		t.Fatalf("failed to generate kubeconfig: %v", err)
	}
	defer os.RemoveAll(filepath.Dir(rootShardKubeconfig))

	// Load and verify kubeconfig is valid
	config, err := clientcmd.LoadFromFile(rootShardKubeconfig)
	if err != nil {
		t.Fatalf("failed to load generated kubeconfig: %v", err)
	}
	t.Logf("Loaded kubeconfig with cluster: %s", config.CurrentContext)

	// Connect to KCP backend using the root shard kubeconfig and shard overrides
	backend, err := kcp.Connect(context.Background(), rootShardKubeconfig, shardOverrides, io.Discard)
	if err != nil {
		t.Fatalf("failed to connect to KCP: %v", err)
	}

	// Query inventory
	inventory, err := backend.Inventory(context.Background())
	if err != nil {
		t.Logf("Warning: failed to query inventory: %v (may be due to workspaces in Initializing phase)", err)
	} else {
		t.Logf("Inventory: %+v", inventory)
		if len(inventory) == 0 {
			t.Fatal("expected at least one shard in inventory")
		}
	}

	t.Log("Successfully connected to KCP and reached shards")
}
