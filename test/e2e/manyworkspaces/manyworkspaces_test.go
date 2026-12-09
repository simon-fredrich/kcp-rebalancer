//go:build e2e && (linux || darwin)

package manyworkspaces

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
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
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

var (
	runE2E             = flag.Bool("run-manyworkspaces", false, "Allow creating workspaces, shards and migrations in a dedicated deployment")
	workspaceCount     = flag.Int("workspaces", 3000, "Number of new workspaces")
	objectsMin         = flag.Int("objects-min", 36, "Minimum ConfigMaps per workspace, inclusive")
	objectsMax         = flag.Int("objects-max", 97, "Maximum ConfigMaps per workspace, inclusive")
	hostingKubeconfig  = flag.String("hosting-kubeconfig", ".kube/kind.kubeconfig", "Hosting Kubernetes kubeconfig, relative to repository root or absolute")
	adminKubeconfig    = flag.String("admin-kubeconfig", ".kube/admin.kubeconfig", "Root workspace administration kubeconfig")
	wildcardKubeconfig = flag.String("kcp-kubeconfig", "/tmp/kcp-admin.kubeconfig", "KCP wildcard administrator kubeconfig trusted by all shards")
	kcpNamespace       = flag.String("kcp-namespace", "kcp", "Dedicated operator-managed KCP namespace")
	tlsServerName      = flag.String("shard-tls-server-name", "localhost", "TLS server name for direct local shard forwards")
	readinessTimeout   = flag.Duration("readiness-timeout", 10*time.Minute, "Maximum wait for a deployment or API to become ready")
	migrationTimeout   = flag.Duration("migration-timeout", 10*time.Minute, "Maximum wait per migration")
	outputDirectory    = flag.String("e2e-output", "", "Persistent output directory; defaults to a new directory under the OS temporary directory")
)

var (
	workspacesGVR = schema.GroupVersionResource{Group: "tenancy.kcp.io", Version: "v1alpha1", Resource: "workspaces"}
	shardsGVR     = schema.GroupVersionResource{Group: "core.kcp.io", Version: "v1alpha1", Resource: "shards"}
	bindingsGVR   = schema.GroupVersionResource{Group: "apis.kcp.io", Version: "v1alpha2", Resource: "apibindings"}
	configMapsGVR = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
)

type placement struct {
	Shard     string
	Workspace rebalance.Workspace
}

type workspaceContents struct {
	Path    string
	Objects map[string]map[string]string
}

func TestManyWorkspaces(t *testing.T) {
	// A build tag alone must not accidentally mutate a cluster during a broad test run.
	if !*runE2E {
		t.Skip("requires -run-manyworkspaces and a dedicated, fresh root-only KCP deployment")
	}
	if *workspaceCount < 1 || *workspaceCount > 999999999 ||
		*objectsMin < 1 || *objectsMax < *objectsMin || *objectsMax > 999999999 ||
		*readinessTimeout <= 0 || *migrationTimeout <= 0 || *kcpNamespace == "" {
		t.Fatal("invalid workspace count, population range, namespace or timeout")
	}
	ctx := t.Context()
	if deadline, ok := t.Deadline(); ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline.Add(-5*time.Second))
		t.Cleanup(cancel)
	}
	root, err := filepath.Abs("../../..")
	must(t, err)
	resolve := func(path string) string {
		if filepath.IsAbs(path) {
			return path
		}
		return filepath.Join(root, path)
	}
	hosting, admin, wildcard := resolve(*hostingKubeconfig), resolve(*adminKubeconfig), resolve(*wildcardKubeconfig)
	for _, path := range []string{hosting, admin, wildcard} {
		_, err := os.Stat(path)
		must(t, err)
	}
	for _, command := range []string{"bash", "kubectl", "kubectl-ws"} {
		_, err := exec.LookPath(command)
		must(t, err)
	}
	out := *outputDirectory
	if out == "" {
		out, err = os.MkdirTemp("", "kcp-manyworkspaces-")
	} else {
		out, err = filepath.Abs(out)
		if err == nil {
			// Refuse to overwrite diagnostics or a saved plan from an earlier run.
			err = os.Mkdir(out, 0700)
		}
	}
	must(t, err)
	t.Logf("Persistent diagnostics: %s; cluster resources will NOT be deleted", out)

	adminConfig, err := clientcmd.BuildConfigFromFlags("", admin)
	must(t, err)
	adminURL, err := url.Parse(adminConfig.Host)
	must(t, err)
	if strings.TrimRight(adminURL.Path, "/") != "/clusters/root" {
		t.Fatal("admin-kubeconfig must target /clusters/root, not a user home or child workspace")
	}
	adminConfig.Timeout = 30 * time.Second
	adminClient, err := dynamic.NewForConfig(adminConfig)
	must(t, err)
	existing, err := adminClient.Resource(workspacesGVR).List(ctx, metav1.ListOptions{})
	must(t, err)
	if len(existing.Items) != 0 {
		t.Fatal("root already contains workspaces; use a fresh dedicated deployment")
	}
	hostConfig, err := clientcmd.BuildConfigFromFlags("", hosting)
	must(t, err)
	hostConfig.Timeout = 30 * time.Second
	hostClient, err := dynamic.NewForConfig(hostConfig)
	must(t, err)
	rootShard, err := hostClient.Resource(schema.GroupVersionResource{
		Group: "operator.kcp.io", Version: "v1alpha1", Resource: "rootshards",
	}).Namespace(*kcpNamespace).Get(ctx, "root", metav1.GetOptions{})
	must(t, err)
	kcpVersion, _, err := unstructured.NestedString(rootShard.Object, "spec", "image", "tag")
	must(t, err)
	if kcpVersion == "" {
		t.Fatal("RootShard root must specify spec.image.tag so additional shards use the same KCP version")
	}
	operatorShards, err := hostClient.Resource(schema.GroupVersionResource{
		Group: "operator.kcp.io", Version: "v1alpha1", Resource: "shards",
	}).Namespace(*kcpNamespace).List(ctx, metav1.ListOptions{})
	must(t, err)
	if len(operatorShards.Items) != 0 {
		t.Fatal("hosting namespace already contains non-root shards; use a fresh dedicated deployment")
	}
	registered, err := adminClient.Resource(shardsGVR).List(ctx, metav1.ListOptions{})
	must(t, err)
	if len(registered.Items) != 1 || registered.Items[0].GetName() != "root" {
		t.Fatal("expected exactly one registered KCP shard named root")
	}

	// Forward directly to shard APIs: the front proxy cannot serve wildcard inventory.
	// Credentials stay in a temporary directory, separate from retained diagnostics.
	shardConfig, err := clientcmd.BuildConfigFromFlags("", wildcard)
	must(t, err)
	shardConfig.Timeout = 30 * time.Second
	shardConfig.TLSClientConfig.ServerName = *tlsServerName
	rootEndpoint := forwardShard(t, ctx, hosting, "root-kcp", out, shardConfig)
	overrides := map[string]string{"root": rootEndpoint}
	shardConfig.Host = rootEndpoint + "/clusters/root"
	privateConfig := filepath.Join(t.TempDir(), "kcp.kubeconfig")
	rawConfig, err := clientcmd.LoadFromFile(wildcard)
	must(t, err)
	currentContext := rawConfig.Contexts[rawConfig.CurrentContext]
	if currentContext == nil || rawConfig.Clusters[currentContext.Cluster] == nil {
		t.Fatal("wildcard kubeconfig has no current cluster")
	}
	cluster := rawConfig.Clusters[currentContext.Cluster]
	cluster.Server = shardConfig.Host
	cluster.TLSServerName = *tlsServerName
	// Flatten relative certificate/key paths before writing the private copy elsewhere.
	must(t, clientcmdapi.FlattenConfig(rawConfig))
	must(t, clientcmd.WriteToFile(*rawConfig, privateConfig))
	client, err := kcp.Connect(ctx, privateConfig, overrides, io.Discard)
	must(t, err)
	uids, err := client.ShardUIDs()
	must(t, err)
	// Refuse mismatched hosting/admin kubeconfigs before creating anything.
	if len(uids) != 1 || uids["root"] != string(registered.Items[0].GetUID()) {
		t.Fatal("hosting and admin kubeconfigs do not refer to the same root-only KCP deployment")
	}
	initial, err := client.Inventory(ctx)
	must(t, err)
	if len(placements(t, initial)) != 0 {
		t.Fatal("initial inventory contains user logical clusters outside root's Workspace list")
	}
	rootClient, err := dynamic.NewForConfig(shardConfig)
	must(t, err)
	bindMigrations(t, ctx, rootClient)
	must(t, client.CheckMigrations(ctx))

	runScript := func(name string, args ...string) {
		t.Helper()
		start := time.Now()
		logName := name
		if len(args) > 0 {
			logName += "-" + args[0]
		}
		log := createLog(t, filepath.Join(out, logName+".log"))
		cmd := exec.CommandContext(ctx, "bash", append([]string{filepath.Join(root, "hack", name+".sh")}, args...)...)
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "KIND_CONFIG="+hosting, "ADMIN_KUBECONFIG="+admin,
			"KCP_NAMESPACE="+*kcpNamespace, "DEPLOYMENT_TIMEOUT="+readinessTimeout.String(), "KCP_VERSION="+kcpVersion)
		cmd.Stdout, cmd.Stderr = log, log
		// Kill only this script's process group on cancellation, including its kubectl children.
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error {
			err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			if errors.Is(err, syscall.ESRCH) {
				return os.ErrProcessDone
			}
			return err
		}
		t.Logf("Starting %s; output: %s", name, log.Name())
		if err := cmd.Run(); err != nil {
			t.Fatalf("%s failed: %v; see %s", name, err, log.Name())
		}
		t.Logf("%s finished in %s", name, time.Since(start))
	}

	runScript("create-workspaces", strconv.Itoa(*workspaceCount),
		fmt.Sprintf("--objects-min=%d", *objectsMin), fmt.Sprintf("--objects-max=%d", *objectsMax))
	initial, err = client.Inventory(ctx)
	must(t, err)
	if len(initial["root"]) != *workspaceCount {
		t.Fatalf("expected %d workspaces on root, got %d", *workspaceCount, len(initial["root"]))
	}
	start := time.Now()
	// Counts are random, so retain the observed payloads rather than guessing them later.
	baseline := snapshot(t, ctx, initial, overrides, shardConfig)
	writeJSON(t, filepath.Join(out, "baseline.json"), baseline)
	t.Logf("Verified initial payloads in %s", time.Since(start))

	// Shards are introduced only after every workspace and payload has been verified.
	shardNames := []string{"shard-01", "shard-02"}
	for _, name := range shardNames {
		runScript("add-shard", name)
	}
	services := make(map[string]string, len(shardNames))
	for _, name := range shardNames {
		var shard *unstructured.Unstructured
		err := wait.PollUntilContextTimeout(ctx, time.Second, *readinessTimeout, true, func(ctx context.Context) (bool, error) {
			var err error
			shard, err = rootClient.Resource(shardsGVR).Get(ctx, name, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				return false, nil
			}
			return err == nil, err
		})
		must(t, err)
		baseURL, _, err := unstructured.NestedString(shard.Object, "spec", "baseURL")
		must(t, err)
		u, err := url.Parse(baseURL)
		must(t, err)
		service := strings.Split(u.Hostname(), ".")[0]
		if service == "" {
			t.Fatalf("shard %s has no usable spec.baseURL: %q", name, baseURL)
		}
		services[name] = service
		cmd := exec.CommandContext(ctx, "kubectl", "--kubeconfig="+hosting, "-n", *kcpNamespace,
			"rollout", "status", "deployment/"+service, "--timeout="+readinessTimeout.String())
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("wait for shard %s rollout: %v: %s", name, err, output)
		}
	}
	// Adding a shard can roll previously added shard pods, invalidating their forwards.
	for _, name := range shardNames {
		overrides[name] = forwardShard(t, ctx, hosting, services[name], out, shardConfig)
	}

	// Exercise the real CLI entry point, including saved-policy and stale-plan checks.
	args := []string{"--kcp-kubeconfig=" + privateConfig}
	for _, name := range []string{"root", "shard-01", "shard-02"} {
		args = append(args, "--shard-server="+name+"="+overrides[name])
	}
	runCLI := func(name string, extra ...string) {
		t.Helper()
		start := time.Now()
		log := createLog(t, filepath.Join(out, name+".log"))
		t.Logf("Starting %s; output: %s", name, log.Name())
		if err := cli.Run(ctx, append(slices.Clone(args), extra...), log, log); err != nil {
			t.Fatalf("%s failed: %v; see %s", name, err, log.Name())
		}
		t.Logf("%s finished in %s", name, time.Since(start))
	}
	planPath := filepath.Join(out, "plan.json")
	runCLI("plan", "--rebalance-type=milp", "--plan-out="+planPath)
	plan, err := rebalance.LoadPlan(planPath)
	must(t, err)
	if plan.Policy.Type != "milp" || plan.Policy.Parameters["migrationCost"] != 1 || len(plan.Inventory) != 3 {
		t.Fatal("saved plan must use MILP with migration cost 1 across exactly three shards")
	}
	expected := placements(t, plan.Inventory)
	if !reflect.DeepEqual(expected, placements(t, initial)) {
		t.Fatal("workspace placement changed while adding shards")
	}
	for _, move := range plan.Moves {
		expected[move.Workspace.Cluster] = placement{Shard: move.To, Workspace: move.Workspace}
	}
	if *workspaceCount > 1 && len(plan.Moves) == 0 {
		t.Fatal("MILP proposed no migrations from the initial single-shard placement")
	}
	t.Logf("Applying %d migrations; inventory currently assigns weight 1 to every workspace", len(plan.Moves))
	runCLI("apply", "--apply", "--plan-in="+planPath, "--migration-timeout="+migrationTimeout.String())

	client, err = kcp.Connect(ctx, privateConfig, overrides, io.Discard)
	must(t, err)
	final, err := client.Inventory(ctx)
	must(t, err)
	writeJSON(t, filepath.Join(out, "final-inventory.json"), final)
	if !reflect.DeepEqual(expected, placements(t, final)) {
		t.Fatal("final workspace identities or placement differ from the saved plan")
	}
	start = time.Now()
	actual := snapshot(t, ctx, final, overrides, shardConfig)
	for cluster, before := range baseline {
		if !reflect.DeepEqual(before, actual[cluster]) {
			t.Fatalf("workspace %s (%s) lost or changed ConfigMaps after migration", before.Path, cluster)
		}
	}
	t.Logf("Verified all migrated and unmigrated payloads in %s", time.Since(start))
	for name, workspaces := range final {
		t.Logf("Final shard %s: %d workspaces", name, len(workspaces))
	}
	finalPlanPath := filepath.Join(out, "final-plan.json")
	runCLI("final-plan", "--rebalance-type=milp", "--plan-out="+finalPlanPath)
	finalPlan, err := rebalance.LoadPlan(finalPlanPath)
	must(t, err)
	if len(finalPlan.Moves) != 0 {
		t.Fatalf("final placement still needs %d MILP migrations", len(finalPlan.Moves))
	}
	if !reflect.DeepEqual(expected, placements(t, finalPlan.Inventory)) {
		t.Fatal("workspace placement changed during final payload verification")
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func createLog(t *testing.T, path string) *os.File {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	must(t, err)
	t.Cleanup(func() {
		if err := f.Close(); err != nil {
			t.Errorf("close %s: %v", path, err)
		}
	})
	return f
}

func writeJSON(t *testing.T, path string, value any) {
	t.Helper()
	data, err := json.MarshalIndent(value, "", "  ")
	must(t, err)
	must(t, os.WriteFile(path, append(data, '\n'), 0600))
}

func placements(t *testing.T, inventory rebalance.Inventory) map[string]placement {
	t.Helper()
	result := make(map[string]placement)
	for shard, workspaces := range inventory {
		for _, workspace := range workspaces {
			if _, duplicate := result[workspace.Cluster]; duplicate {
				t.Fatalf("logical cluster %s appears more than once", workspace.Cluster)
			}
			result[workspace.Cluster] = placement{Shard: shard, Workspace: workspace}
		}
	}
	return result
}

func snapshot(t *testing.T, ctx context.Context, inventory rebalance.Inventory, endpoints map[string]string, credentials *rest.Config) map[string]workspaceContents {
	t.Helper()
	result := make(map[string]workspaceContents)
	for shard, workspaces := range inventory {
		for _, workspace := range workspaces {
			config := rest.CopyConfig(credentials)
			config.Host = endpoints[shard] + "/clusters/" + workspace.Cluster
			client, err := dynamic.NewForConfig(config)
			must(t, err)
			// Read directly from the inventoried shard, not through potentially stale proxy routing.
			objects, err := client.Resource(configMapsGVR).Namespace("e2e-objects").List(ctx, metav1.ListOptions{
				LabelSelector: "app.kubernetes.io/part-of=kcp-rebalancer-e2e",
			})
			must(t, err)
			contents, err := checkContents(workspace.Path, objects.Items, *objectsMin, *objectsMax)
			must(t, err)
			result[workspace.Cluster] = contents
			if len(result)%100 == 0 {
				t.Logf("Verified payloads in %d workspaces", len(result))
			}
		}
	}
	return result
}

func checkContents(path string, objects []unstructured.Unstructured, min, max int) (workspaceContents, error) {
	contents := workspaceContents{Path: path, Objects: make(map[string]map[string]string)}
	if len(objects) < min || len(objects) > max {
		return contents, fmt.Errorf("%s has %d ConfigMaps, expected %d..%d", path, len(objects), min, max)
	}
	workspaceName, ok := strings.CutPrefix(path, "root:")
	if !ok || !strings.HasPrefix(workspaceName, "team-") {
		return contents, fmt.Errorf("unexpected workspace path %q", path)
	}
	for _, object := range objects {
		number, err := strconv.Atoi(strings.TrimPrefix(object.GetName(), "object-"))
		if err != nil || object.GetName() != fmt.Sprintf("object-%d", number) || number < 1 || number > len(objects) {
			return contents, fmt.Errorf("%s has unexpected ConfigMap %q", path, object.GetName())
		}
		if _, duplicate := contents.Objects[object.GetName()]; duplicate {
			return contents, fmt.Errorf("%s has duplicate ConfigMap %q", path, object.GetName())
		}
		data, _, err := unstructured.NestedStringMap(object.Object, "data")
		if err != nil {
			return contents, fmt.Errorf("%s ConfigMap %s: %w", path, object.GetName(), err)
		}
		expected := map[string]string{"workspace": workspaceName, "object": strconv.Itoa(number)}
		if !reflect.DeepEqual(data, expected) ||
			object.GetLabels()["app.kubernetes.io/part-of"] != "kcp-rebalancer-e2e" {
			return contents, fmt.Errorf("%s ConfigMap %s has unexpected data or label", path, object.GetName())
		}
		contents.Objects[object.GetName()] = data
	}
	return contents, nil
}

func TestCheckContents(t *testing.T) {
	configMap := func(number int) unstructured.Unstructured {
		return unstructured.Unstructured{Object: map[string]any{
			"metadata": map[string]any{
				"name":   fmt.Sprintf("object-%d", number),
				"labels": map[string]any{"app.kubernetes.io/part-of": "kcp-rebalancer-e2e"},
			},
			"data": map[string]any{"workspace": "team-1", "object": strconv.Itoa(number)},
		}}
	}
	t.Run("random counts within inclusive bounds", func(t *testing.T) {
		for count := 1; count <= 3; count++ {
			var objects []unstructured.Unstructured
			for i := 1; i <= count; i++ {
				objects = append(objects, configMap(i))
			}
			got, err := checkContents("root:team-1", objects, 1, 3)
			must(t, err)
			if len(got.Objects) != count || got.Objects["object-1"]["workspace"] != "team-1" {
				t.Fatal("snapshot did not retain the observed payload")
			}
		}
	})
	for _, test := range []struct {
		name   string
		change func([]unstructured.Unstructured) []unstructured.Unstructured
	}{
		{"missing payload", func(objects []unstructured.Unstructured) []unstructured.Unstructured { return nil }},
		{"excess payload", func(objects []unstructured.Unstructured) []unstructured.Unstructured {
			return append(objects, configMap(3), configMap(4))
		}},
		{"missing object in sequence", func(objects []unstructured.Unstructured) []unstructured.Unstructured {
			objects[1].SetName("object-3")
			return objects
		}},
		{"duplicate object", func(objects []unstructured.Unstructured) []unstructured.Unstructured {
			objects[1] = *objects[0].DeepCopy()
			return objects
		}},
		{"changed data", func(objects []unstructured.Unstructured) []unstructured.Unstructured {
			objects[0].Object["data"] = map[string]any{"workspace": "team-2", "object": "1"}
			return objects
		}},
		{"missing label", func(objects []unstructured.Unstructured) []unstructured.Unstructured {
			objects[0].SetLabels(nil)
			return objects
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			objects := test.change([]unstructured.Unstructured{configMap(1), configMap(2)})
			if _, err := checkContents("root:team-1", objects, 1, 3); err == nil {
				t.Fatal("invalid fixture was accepted")
			}
		})
	}
}

func bindMigrations(t *testing.T, ctx context.Context, client dynamic.Interface) {
	t.Helper()
	resource := client.Resource(bindingsGVR)
	binding, err := resource.Get(ctx, "migration", metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		binding, err = resource.Create(ctx, &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "apis.kcp.io/v1alpha2", "kind": "APIBinding",
			"metadata": map[string]any{"name": "migration"},
			"spec": map[string]any{"reference": map[string]any{"export": map[string]any{
				"path": "root", "name": "migration.kcp.io",
			}}},
		}}, metav1.CreateOptions{})
	}
	must(t, err)
	path, _, err := unstructured.NestedString(binding.Object, "spec", "reference", "export", "path")
	must(t, err)
	name, _, err := unstructured.NestedString(binding.Object, "spec", "reference", "export", "name")
	must(t, err)
	if path != "root" || name != "migration.kcp.io" {
		t.Fatal("existing migration APIBinding references an unexpected APIExport")
	}
	must(t, wait.PollUntilContextTimeout(ctx, time.Second, *readinessTimeout, true, func(ctx context.Context) (bool, error) {
		obj, err := resource.Get(ctx, "migration", metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		phase, _, err := unstructured.NestedString(obj.Object, "status", "phase")
		return phase == "Bound", err
	}))
}

func forwardShard(t *testing.T, ctx context.Context, hosting, service, out string, credentials *rest.Config) string {
	t.Helper()
	log := createLog(t, filepath.Join(out, "forward-"+service+".log"))
	forwardCtx, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(forwardCtx, "kubectl", "--kubeconfig="+hosting, "-n", *kcpNamespace,
		"port-forward", "--address=127.0.0.1", "svc/"+service, ":6443")
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatalf("start port-forward for %s: %v", service, err)
	}
	done := make(chan struct{})
	var processErr error
	go func() {
		processErr = cmd.Wait()
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	address := regexp.MustCompile(`Forwarding from 127\.0\.0\.1:([0-9]+) -> 6443`)
	var endpoint string
	must(t, wait.PollUntilContextTimeout(ctx, 200*time.Millisecond, *readinessTimeout, true, func(ctx context.Context) (bool, error) {
		select {
		case <-done:
			return false, fmt.Errorf("port-forward %s exited: %v (see %s)", service, processErr, log.Name())
		default:
		}
		data, err := os.ReadFile(log.Name())
		if err != nil {
			return false, err
		}
		match := address.FindSubmatch(data)
		if match == nil {
			return false, nil
		}
		endpoint = "https://127.0.0.1:" + string(match[1])
		return true, nil
	}))
	config := rest.CopyConfig(credentials)
	config.Host = endpoint
	httpClient, err := rest.HTTPClientFor(config)
	must(t, err)
	defer httpClient.CloseIdleConnections()
	var lastFailure error
	err = wait.PollUntilContextTimeout(ctx, time.Second, *readinessTimeout, true, func(ctx context.Context) (bool, error) {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"/readyz", nil)
		if err != nil {
			return false, err
		}
		response, err := httpClient.Do(request)
		if err != nil {
			lastFailure = err
			return false, nil
		}
		defer response.Body.Close()
		if response.StatusCode != http.StatusOK {
			lastFailure = fmt.Errorf("readyz: HTTP %s", response.Status)
			return false, nil
		}
		return true, nil
	})
	if err != nil {
		t.Fatalf("shard service %s did not become ready: %v; last response: %v", service, err, lastFailure)
	}
	return endpoint
}

func TestForwardShard(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/readyz" {
			http.NotFound(w, r)
			return
		}
		if requests.Add(1) == 1 {
			http.Error(w, "starting", http.StatusServiceUnavailable)
		}
	}))
	defer server.Close()
	address, err := url.Parse(server.URL)
	must(t, err)
	bin := t.TempDir()
	// Emulate kubectl's dynamic-port announcement while probing a real local TLS API.
	script := fmt.Sprintf("#!/bin/sh\nprintf 'Forwarding from 127.0.0.1:%s -> 6443\\n'\nexec /bin/sleep 60\n", address.Port())
	must(t, os.WriteFile(filepath.Join(bin, "kubectl"), []byte(script), 0700))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	endpoint := forwardShard(t, t.Context(), "unused.kubeconfig", "test-kcp", t.TempDir(), &rest.Config{
		Timeout:         time.Second,
		TLSClientConfig: rest.TLSClientConfig{Insecure: true},
	})
	if endpoint != server.URL || requests.Load() < 2 {
		t.Fatal("forward must use the announced port and wait until the API becomes ready")
	}
}
