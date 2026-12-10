# KCP workspace rebalancer

A standalone Go CLI that rebalances non-system logical clusters across
operator-managed KCP shards. The balancing policy is selected with
`--rebalance-type`; the default `count` policy balances workspace counts.
It previews a deterministic plan by default and executes a saved plan only with
`--apply --plan-in`.

## Requirements

- Go 1.26.0 or newer.
- `kubectl` on `PATH` for cluster-management scripts; the Go CLI does not open port-forwards.
- For local cluster management: `kind`, Podman (or Docker), `helm`, and `git`.
- For administrator credential generation: `jq`, `openssl`, and `base64`.
- For workspace creation with `make create-workspaces`: the `kubectl ws` plugin.
- KCP administrator credentials trusted by every shard, with access to list
  Shards in `root` and reachable shard endpoints.
- `LogicalClusterMigration=true` enabled on all shards and the cache.
- Migration API bound in `root`, as described in the
  [KCP migration guide](https://docs.kcp.io/kcp/v0.33/concepts/sharding/migration/).

The program discovers Shards through KCP's `/clusters/root` endpoint and uses their
`spec.baseURL` endpoints. For externally forwarded endpoints, pass repeatable
`--shard-server=shard-name=https://host:port` overrides.
Inventory includes Ready workspaces with a `kcp.io/path` annotation, including
both root paths such as `root:org-1` and user-home paths such as `user:kcp-admin:org-1`.
The `root` and `system:*` logical clusters are excluded.

## Run

From this project directory:

```sh
go run . --help
go run .
```

Generate local cluster credentials using the cluster-management workflow below.
No kubeconfigs, certificates, or keys are copied from the original project.

The default KCP kubeconfig is `/tmp/kcp-admin.kubeconfig`; override it with
`--kcp-kubeconfig`. The Go CLI needs no hosting-cluster kubeconfig or namespace.
It preserves the kubeconfig's credentials and TLS settings for shard requests.

Save a dry-run plan for review:

```sh
go run . --plan-out=plan.json
```

The JSON file records the initial inventory, shard UIDs, policy and ordered
moves; it contains no credentials. It is created with owner-only permissions,
and an existing file is never overwritten. `--plan-out` cannot be combined
with `--apply`.

Review the file and apply its saved moves:

```sh
go run . --apply --plan-in=plan.json
```

Apply never recalculates the moves and does not accept `--rebalance-type`.
If the inventory has changed, it reports the differences and stale moves and
stops without migrating. After reviewing those differences, `--force` skips
impossible moves and executes the remaining saved moves. Forced application
does not check whether the final placement satisfies the saved policy:

```sh
go run . --apply --plan-in=plan.json --force
```

At least one saved shard identity must match, and any same-named shard must
retain its UID, even with `--force`. Added or removed shards are reported as
drift. The file is not signed; protect it against changes after review.

### Balancing policies

`--rebalance-type` selects the policy used to plan moves. Normal apply verifies
the result using the policy saved in the plan. Available policies:

| Type | Policy |
| --- | --- |
| `count` (default) | Shard workspace counts differ by at most one. Workspace size and load are ignored. |
| `milp` | Minimize total absolute deviation from average shard load plus migration cost; prefer fewer migrations when objective values tie. |

The MILP objective is `sum(abs(shard load - average load)) + MigrationCost * moves`.
`MILPPlanner.MigrationCost` defaults to `1` when unset (zero); set a positive,
finite value when constructing the planner to change the trade-off. Higher costs
tolerate more imbalance to avoid migrations. There is no CLI flag for this yet.
Assessment is satisfied when no move improves this objective; it does not
necessarily mean all shard loads are equal.

Each policy implements the `Planner` interface in
[internal/rebalance/plan.go](internal/rebalance/plan.go) and is registered in
[internal/cli/cli.go](internal/cli/cli.go).

## Manage the local cluster

```sh
make up                                   # Create kind, install cert-manager, then deploy KCP
export KUBECONFIG=.kube/kind.kubeconfig   # Show hosting contexts and the shell export command
export KUBECONFIG=.kube/admin.kubeconfig  # Show KCP admin contexts and the shell export command
make add-shard ARGS=shard-03
make create-workspaces                    # Create 100 additional workspaces (requires kubectl ws)
make create-workspaces ARGS=10            # Create 10 additional workspaces
make create-workspaces ARGS="3000 --objects-min=36 --objects-max=97"
```

Workspace names use the first available `team-<number>` names, starting at
`team-1`; existing workspaces are skipped.

Optionally supply both `--objects-min` and `--objects-max` to populate each
new workspace with a randomly selected number of ConfigMaps in the inclusive
range. A new count is picked for each workspace. Each
ConfigMap has a deterministic name and data identifying its workspace and object
number, plus the label `app.kubernetes.io/part-of=kcp-rebalancer-e2e`.
The script waits for each workspace to become Ready using `DEPLOYMENT_TIMEOUT`,
then creates an `e2e-objects` namespace and its ConfigMaps through the workspace's
URL without switching kubeconfig contexts. The namespace and KCP-created
resources are additional objects, not included in the requested ConfigMap count.
The workspace must serve the Namespace and ConfigMap APIs.
Without these flags, workspaces are created without payload objects, as before.
Existing workspaces are never populated or modified. A population failure stops
the command; a later run skips the already-created workspace rather than
repairing its contents. Numeric arguments must be between 1 and 999999999.

KCP's RootShard, Shards, front proxy, certificates, kubeconfig resources, and
etcd instances live in namespace **`kcp`**. The etcd-druid Helm release also
lives there. The KCP operator lives in **`kcp-operator`**, and cert-manager
uses **`cert-manager`**. Prometheus is not installed.

The front proxy is exposed at `https://localhost:8443` through kind's NodePort
mapping.

`make up` creates `.kube/kind.kubeconfig` and `.kube/admin.kubeconfig`.
The latter is for ordinary KCP administration through the front proxy, not the
unrestricted cross-shard inventory used by the rebalancer.

To generate the rebalancer's separate KCP credentials and forward all shard
endpoints, keep this running in another terminal with the hosting Kubernetes
context selected:

```sh
KUBECONFIG=.kube/kind.kubeconfig hack/generate-kcp-admin-kubeconfig.sh -p
```

The script writes `/tmp/kcp-admin.kubeconfig` and prints `--shard-server`
arguments. Pass all printed arguments to the rebalancer, for example:

```sh
make enable-migrations     # Enables migration gates and binds migration.kcp.io
go run . --shard-server=root=https://127.0.0.1:8443 \
  --shard-server=shard-01=https://127.0.0.1:8444
```

Use the actual shard names and ports printed by the script. Keep the script
running while the rebalancer runs; Ctrl+C stops its forwards. Without overrides,
the advertised shard endpoints must be directly reachable. The migration helper
still manages its own temporary root-shard port-forward.

Use `127.0.0.1`, not `localhost`, for these IPv4-only forwards: `localhost` may
resolve to `::1` and reach the kind/Podman front proxy on port 8443 instead.

Fresh deployments enable `LogicalClusterMigration=true` on the root, embedded
cache, and initial shards. For an existing cluster, run `make enable-migrations`
to enable it on the root and every shard and bind the migration API in `root`.
Run this before applying migrations.

### Configuration

All scripts resolve paths from the project directory, even when called from
another working directory. Credentials are generated with restrictive file
permissions and are ignored by Git.

| Environment variable | Default | Purpose |
| --- | --- | --- |
| `CLUSTER_NAME` | `kcp` | kind cluster name |
| `KIND_EXPERIMENTAL_PROVIDER` | `podman` | kind container provider; `docker` is also supported |
| `KCP_NAMESPACE` | `kcp` | KCP resources and etcd-druid namespace |
| `OPERATOR_NAMESPACE` | `kcp-operator` | KCP operator Helm namespace |
| `KIND_CONFIG` | `kind.kubeconfig` | Hosting kubeconfig filename under `.kube`, or an absolute path |
| `ADMIN_KUBECONFIG` | `admin.kubeconfig` | KCP admin kubeconfig filename under `.kube`, or an absolute path |
| `KCP_KUBECONFIG` | `kcp-wildcard.kubeconfig` | Rebalancer credential filename under `.kube`, or an absolute path |
| `DEPLOYMENT_TIMEOUT` | `600s` | Deployment and teardown wait timeout |
| `CERT_MANAGER_VERSION` | `v1.21.2` | cert-manager release |
| `KCP_VERSION` | `v0.33.1` | KCP image version |
| `ETCD_DRUID_VERSION` | `v0.39.0` | etcd-druid OCI Helm chart release |

`ETCD_IMAGE` and `ETCD_BACKUP_IMAGE` can override the images used by etcd.
The etcd-druid chart is installed from Gardener's OCI Helm registry, without
cloning its source repository. Operators are installed or updated with Helm.
cert-manager is applied from the versioned upstream release manifest; no
duplicated vendored manifest is needed in this project.

For example:

```sh
KIND_EXPERIMENTAL_PROVIDER=docker make deploy-infra
KCP_NAMESPACE=custom make deploy-kcp
KCP_NAMESPACE=custom make add-shard ARGS=shard-03
KUBECONFIG=.kube/kind.kubeconfig hack/generate-kcp-admin-kubeconfig.sh -n custom -p
```

Environment variables configure scripts; use `--kcp-kubeconfig` and
`--shard-server` to configure the Go program's credentials and endpoints.

### Teardown and existing installations

```sh
make reset-kcp             # Delete KCP data and redeploy the initial root-only setup
make teardown-kcp          # Delete KCP resources, etcd data, and both operators
make down                  # Delete the entire kind cluster and generated kubeconfigs
```

`make reset-kcp` runs `teardown-kcp` followed by `deploy-kcp` against the
existing hosting cluster. **It deletes the KCP workspaces, migrations, added
shards, and their etcd PVCs.** It does not delete the kind cluster. The
redeployment uses the current environment configuration; regenerate any
separate rebalancer credentials afterward.

`make teardown-kcp` treats `KCP_NAMESPACE` as a dedicated environment: it deletes
all KCP operator resources, cert-manager Certificates/Issuers, and etcd resources
there, including added shards. It also deletes all PVCs labeled
`app.kubernetes.io/managed-by=etcd-druid` in that namespace, including claims
left by earlier teardowns. **This permanently removes the KCP workspaces and
migrations from the deployment.** Namespaces and unrelated PVCs are retained.
The storage class's reclaim policy determines whether the underlying volumes
and their data are deleted or retained. Do not point it at a namespace shared
with unrelated installations.
Infrastructure teardown removes only the three configured kubeconfig files,
not unrelated files under `.kube`.

These scripts do not migrate an existing installation from `default` to `kcp`,
or uninstall an existing Prometheus release. The original project is untouched.
For a separate environment, use a different `CLUSTER_NAME`; concurrent local
clusters also need distinct host-port mappings (the provided kind setup uses
port 8443). For a clean replacement, explicitly tear down the old environment
first; that deletes its data. No cluster changes occur until you run a
deployment or teardown target.

## Build and test

```sh
make build
./bin/rebalance --help
make test
make vet
bash hack/create-workspaces_test.sh       # Workspace script tests; no cluster required
```

### Sharded-server planning test

This opt-in Go test connects to an already-running kcp sharded test server:

1. Check that the dedicated server has exactly `root` and `shard-1`, with no
   user workspaces.
2. Create four `universal` workspaces, pinned to the root shard using
   `spec.location.selector`.
3. Save a count-policy plan and check that it proposes two moves to `shard-1`.
4. Delete the four workspaces during test cleanup, including on failure.

It does not execute migrations, populate objects, import the kcp testing
framework, or call scripts in `hack/`. Workspace creation and readiness polling
use Go clients directly. Do not target a shared deployment or run other
workspace-creating tests concurrently.

In the kcp checkout, run `make build` and `make test-run-sharded-server`. Once
it prints `Server started`, run this from the rebalancer checkout:

```sh
go test ./test/e2e/planning -run '^TestPlan$' -count=1 -v -timeout=10m \
  -args \
  -kcp-kubeconfig=/absolute/path/to/kcp/.kcp/admin.kubeconfig \
  -root-shard-kubeconfig=/absolute/path/to/kcp/.kcp-0/admin.kubeconfig
```

The test uses the root shard's generated `admin.kubeconfig` and
`shard-client-cert.crt`/`shard-client-cert.key` to create a temporary kubeconfig
with credentials trusted by both shards for inventory and planning.
The certificate and key must be alongside the root-shard kubeconfig.
Workspace creation uses the front-proxy kubeconfig's `kcp-admin` context, so
workspace initialization receives the ordinary workspace administrator identity
rather than a shard identity. The default `kcp-admin` context cannot list logical
clusters across shards. The temporary kubeconfig and plan are deleted when the
test finishes; no generated credentials are committed.
With neither kubeconfig flag supplied the test skips; supplying only one is an error.
Relative paths are resolved from the test package directory; use absolute paths
to avoid ambiguity. No shard-1 kubeconfig is needed: its endpoint is discovered,
and the shard-client certificate is trusted by both shards.
Ordinary `go test ./...` does not connect to or mutate a cluster.
No Go workspace or new dependencies are needed.

### Many-workspaces MILP e2e test

This opt-in test runs on Linux or macOS against a **dedicated, fresh,
operator-managed root-only KCP deployment**. Provision it separately using
`make up` (or the equivalent staging deployment). Re-running deployment scripts
does not remove old shards or workspaces: the test refuses existing user
workspaces or additional shards. Never target a shared or production deployment.
Stop other workspace creation and migration activity during the test.

The test needs `bash`, `kubectl` with the `ws` plugin, hosting Kubernetes access,
the ordinary root admin kubeconfig, and separate wildcard administrator
credentials trusted by all shards. Enable `LogicalClusterMigration=true` on root
and its cache before running; newly added shards already enable it.
For the local deployment, generate wildcard credentials without leaving a
separate port-forward process running:

```sh
KUBECONFIG="$PWD/.kube/kind.kubeconfig" \
  bash hack/generate-kcp-admin-kubeconfig.sh \
  -s https://localhost:8443 -i -o /tmp/kcp-admin.kubeconfig
```

Here `-i` disables server certificate verification only for the trusted local
endpoint; use properly trusted credentials for staging environments.

```sh
go test -tags=e2e ./test/e2e/manyworkspaces \
  -run '^TestManyWorkspaces$' -count=1 -v -timeout=6h \
  -args -run-manyworkspaces \
  -workspaces=3000 -objects-min=36 -objects-max=97
```

Start with `-workspaces=6` to validate your deployment and credentials on a fresh
installation. Each run creates a new fixture; it does not reuse an existing one.
The ConfigMap and Namespace APIs must be served in newly created workspaces.
Counts are randomly picked in the inclusive configured range; the namespace is
additional to the ConfigMap count.

The test verifies the initial payloads, adds `shard-01` and `shard-02` using the
existing shard script, generates and applies a saved **MILP** plan, and checks
placement and every workspace's original ConfigMap names and data. A second
MILP plan must contain no moves. The RootShard must be named `root` and specify
`spec.image.tag`; new shards use that same KCP version.
Inventory currently assigns weight `1` to every
workspace, so object counts exercise migration integrity and scale, not weighted
object-count balancing.

Connection and runtime flags:

| Flag | Default |
| --- | --- |
| `-hosting-kubeconfig` | `.kube/kind.kubeconfig` |
| `-admin-kubeconfig` | `.kube/admin.kubeconfig`, targeting `/clusters/root` |
| `-kcp-kubeconfig` | `/tmp/kcp-admin.kubeconfig` |
| `-kcp-namespace` | `kcp` |
| `-shard-tls-server-name` | `localhost`, used for direct shard port-forwards |
| `-readiness-timeout` | `10m` |
| `-migration-timeout` | `10m` per migration |
| `-e2e-output` | A new persistent directory under the OS temporary directory |

Relative kubeconfig paths resolve from the repository root. An explicit output
directory must not already exist. Script/CLI logs, initial payloads, final
inventory and saved plans remain there for inspection. Credentials use a
separate temporary directory and are removed after the test. The test stops its
own port-forwards but **does not delete any cluster resources**, even on failure.
Inspect active migrations before manually tearing down or preparing another run.
Migrations execute sequentially, so a large run can take hours; tune the overall
Go test timeout separately from the per-migration timeout.

Without `-run-manyworkspaces`, the mutating test skips. Its payload-verification
and local port-forward helper checks can be run without cluster access:

```sh
go test -tags=e2e ./test/e2e/manyworkspaces -count=1
```

## Safety and behavior

- `root` and `system:*` logical clusters are excluded.
- Every discovered shard, including the root shard, can receive ordinary
  workspaces. Empty shards remain available as destinations.
- Nested workspaces count individually and migrate individually. Counts
  describe backing logical clusters, not Workspace objects in their parents.
- With the `count` policy, target counts differ by at most one.
- Planned moves are rejected before printing if a workspace is not on the stated
  source shard, the destination is unknown or equal to the source, or a
  workspace is moved more than once.
- Non-Ready clusters, incomplete inventory entries, and duplicate identities
  stop the run.
- Apply mode checks shard identities and active migrations in root and verifies
  placement before each move. Migrations execute sequentially. Finally, the
  placement must match the executed moves and, unless `--force` was used,
  satisfy the saved policy.
- The default per-migration timeout is 10 minutes; override it with
  `--migration-timeout`.

Migration temporarily makes a workspace unavailable. Run only one rebalancer
and stop other placement-changing automation and workspace creation/deletion
during execution. There is no distributed lock or atomic cross-shard snapshot;
the checks cannot eliminate concurrent-change races.

On failure or timeout the CLI stops. Completed migrations are not rolled back,
and a submitted migration can continue after the CLI exits. Inspect it before
retrying. Completed migration objects are retained for audit.

## Kubernetes deployment status

This extraction preserves the local CLI's connection behavior. It does **not**
yet add in-cluster authentication, direct Service connections, a container image,
or deployment manifests.

The next step is to add hosting-cluster ServiceAccount authentication and direct
shard connectivity while retaining separate KCP credentials and TLS verification.

## Future features

Ideas to implement later, in no particular order.

- [ ] Protected shards and workspaces