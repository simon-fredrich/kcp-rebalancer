#!/usr/bin/env bash

set -euo pipefail

source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/common.sh"
workspace_count=100
objects_min=""
objects_max=""
count_provided=false
populate=false

usage() {
  echo "Usage: $0 [positive-workspace-count] [--objects-min=N --objects-max=N]"
}

for arg in "$@"; do
  case "$arg" in
    --objects-min=*) objects_min="${arg#*=}"; populate=true ;;
    --objects-max=*) objects_max="${arg#*=}"; populate=true ;;
    -h|--help) usage; exit 0 ;;
    *)
      if [[ "$count_provided" == true || ! "$arg" =~ ^[1-9][0-9]*$ ]]; then
        usage >&2
        exit 2
      fi
      workspace_count="$arg"
      count_provided=true
      ;;
  esac
done

if [[ "$populate" == true ]]; then
  if [[ ! "$objects_min" =~ ^[1-9][0-9]{0,8}$ ||
        ! "$objects_max" =~ ^[1-9][0-9]{0,8}$ ]]; then
    log "ERROR: --objects-min and --objects-max must both be integers between 1 and 999999999."
    exit 2
  fi
  if ((objects_min > objects_max)); then
    log "ERROR: --objects-min must not exceed --objects-max."
    exit 2
  fi
fi
if [[ ! "$workspace_count" =~ ^[1-9][0-9]{0,8}$ ]]; then
  log "ERROR: workspace count must be an integer between 1 and 999999999."
  exit 2
fi

populate_workspace() {
  local name="$1"
  local object_count="$2"
  local workspace_url

  kubectl --kubeconfig="${ADMIN_KUBECONFIG}" wait "workspace.tenancy.kcp.io/${name}" \
    --for=jsonpath='{.status.phase}'=Ready --timeout="${DEPLOYMENT_TIMEOUT}"
  workspace_url="$(kubectl --kubeconfig="${ADMIN_KUBECONFIG}" get \
    "workspace.tenancy.kcp.io/${name}" -o jsonpath='{.spec.URL}')"
  if [[ -z "$workspace_url" ]]; then
    log "ERROR: workspace '${name}' is Ready but has no spec.URL."
    return 1
  fi

  log "Populating ${name} with ${object_count} ConfigMaps."
  kubectl --kubeconfig="${ADMIN_KUBECONFIG}" --server="${workspace_url}" \
    create namespace e2e-objects >/dev/null
  {
    printf 'apiVersion: v1\nkind: List\nitems:\n'
    local j
    for ((j = 1; j <= object_count; j++)); do
      printf -- '- apiVersion: v1
  kind: ConfigMap
  metadata:
    name: object-%s
    namespace: e2e-objects
    labels:
      app.kubernetes.io/part-of: kcp-rebalancer-e2e
  data:
    workspace: "%s"
    object: "%s"
' "$j" "$name" "$j"
    done
  } | kubectl --kubeconfig="${ADMIN_KUBECONFIG}" --server="${workspace_url}" \
    create -f - >/dev/null
}

require_commands kubectl
existing_workspaces="$(kubectl get --kubeconfig="${ADMIN_KUBECONFIG}" workspaces.tenancy.kcp.io \
  -o 'jsonpath={range .items[*]}{.metadata.name}{"\n"}{end}')"
existing_workspaces=$'\n'"${existing_workspaces}"$'\n'
created=0
for ((i = 1; created < 10#$workspace_count; i++)); do
  case "$existing_workspaces" in
    *$'\n'"team-${i}"$'\n'*) continue ;;
  esac
  kubectl ws create --kubeconfig="${ADMIN_KUBECONFIG}" "team-${i}"
  if [[ "$populate" == true ]]; then
    object_count=$((objects_min + (RANDOM * 32768 + RANDOM) % (objects_max - objects_min + 1)))
    populate_workspace "team-${i}" "$object_count"
  fi
  ((created += 1))
done
