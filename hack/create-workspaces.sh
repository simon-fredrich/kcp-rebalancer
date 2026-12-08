#!/usr/bin/env bash

set -euo pipefail

source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/common.sh"
workspace_count="${1:-100}"
if [[ "$#" -gt 1 || ! "$workspace_count" =~ ^[1-9][0-9]*$ ]]; then
  log "ERROR: usage: $0 [positive-workspace-count]"
  exit 2
fi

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
  ((created += 1))
done
