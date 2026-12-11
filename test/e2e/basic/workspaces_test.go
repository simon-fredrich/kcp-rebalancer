package basic

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/simon-fredrich/kcp-rebalancer/test/pkg/kubeconfig"
	"github.com/simon-fredrich/kcp-rebalancer/test/pkg/portforward"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/clientcmd"
)

func TestCreateAndDeleteWorkspaces(t *testing.T) {
	repoRoot := getRepoRoot(t)
	ctx := context.Background()

	kindKubeconfigPath := filepath.Join(repoRoot, ".kube", "kind.kubeconfig")

	if _, err := os.Stat(kindKubeconfigPath); err != nil {
		t.Skipf("kind kubeconfig not found at %s", kindKubeconfigPath)
	}

	// Start port-forwards for all shards
	t.Log("Starting port-forwards for shards...")
	manager, _, err := portforward.Forward(kindKubeconfigPath, "kcp", 8443)
	if err != nil {
		t.Fatalf("failed to start port-forwards: %v", err)
	}
	defer manager.Stop()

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

	// Load kubeconfig for the root shard
	// We use the root shard kubeconfig directly to access the workspace API
	rootShardConfig, err := clientcmd.BuildConfigFromFlags("", rootShardKubeconfig)
	if err != nil {
		t.Fatalf("failed to build kubernetes config: %v", err)
	}

	// Create a dynamic client for workspace operations on the root shard
	rootShardClient, err := dynamic.NewForConfig(rootShardConfig)
	if err != nil {
		t.Fatalf("failed to create dynamic client: %v", err)
	}

	workspacesResource := rootShardClient.Resource(schema.GroupVersionResource{
		Group: "tenancy.kcp.io", Version: "v1alpha1", Resource: "workspaces",
	})

	// Create 5 workspaces
	const numWorkspaces = 5
	workspaceNames := make([]string, numWorkspaces)

	t.Logf("Creating %d workspaces...", numWorkspaces)
	for i := 0; i < numWorkspaces; i++ {
		workspace, err := workspacesResource.Create(ctx, &unstructured.Unstructured{
			Object: map[string]interface{}{
				"apiVersion": "tenancy.kcp.io/v1alpha1",
				"kind":       "Workspace",
				"metadata":   map[string]interface{}{"generateName": "test-workspace-"},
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
			t.Fatalf("failed to create workspace %d: %v", i, err)
		}
		workspaceNames[i] = workspace.GetName()
		t.Logf("Created workspace %d: %s", i+1, workspaceNames[i])
	}

	// Check workspace status (don't wait for Ready since scheduler may not be running)
	t.Log("Checking workspace status...")
	for _, name := range workspaceNames {
		ws, err := workspacesResource.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			t.Logf("Could not get workspace status for %s: %v", name, err)
			continue
		}

		phase, found, _ := unstructured.NestedString(ws.Object, "status", "phase")
		if found {
			t.Logf("Workspace %s phase: %s", name, phase)
		}

		conditions, found, _ := unstructured.NestedSlice(ws.Object, "status", "conditions")
		if found && conditions != nil {
			for _, cond := range conditions {
				if condMap, ok := cond.(map[string]interface{}); ok {
					condType, _, _ := unstructured.NestedString(condMap, "type")
					status, _, _ := unstructured.NestedString(condMap, "status")
					message, _, _ := unstructured.NestedString(condMap, "message")
					t.Logf("  Condition %s=%s: %s", condType, status, message)
				}
			}
		}
	}

	// Delete all workspaces right after they are created
	t.Log("Deleting workspaces...")
	for _, name := range workspaceNames {
		err := workspacesResource.Delete(ctx, name, metav1.DeleteOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			t.Fatalf("failed to delete workspace %s: %v", name, err)
		}
		t.Logf("Deleted workspace: %s", name)
	}

	// Wait for all workspaces to be fully deleted
	t.Log("Waiting for workspaces to be fully deleted...")
	for _, name := range workspaceNames {
		err := wait.PollUntilContextTimeout(ctx, 500*time.Millisecond, 30*time.Second, true, func(ctx context.Context) (bool, error) {
			_, err := workspacesResource.Get(ctx, name, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				return true, nil
			}
			if err != nil {
				return false, nil
			}
			return false, nil
		})
		if err != nil {
			t.Fatalf("workspace %s was not deleted: %v", name, err)
		}
		t.Logf("Workspace %s is fully deleted", name)
	}

	t.Logf("Successfully created and deleted %d workspaces", numWorkspaces)
}
