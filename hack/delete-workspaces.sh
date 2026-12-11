#!/usr/bin/env bash
#
# Delete all user workspaces from the root shard.
#
# Usage:
#   bash delete-workspaces.sh
#   bash delete-workspaces.sh --kubeconfig=/path/to/admin.kubeconfig
#
# Options:
#   --kubeconfig=PATH   Admin kubeconfig for the root shard (default: .kube/admin.kubeconfig)
#   --dry-run           Show what would be deleted without actually deleting
#   --force             Remove finalizers before deletion for faster cleanup
#   -h, --help          Show this help message

set -euo pipefail

source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/common.sh"

dry_run=false
force=false
kubeconfig_override=""

usage() {
  sed -n '2,/^$/p' "$0" | sed 's/^# \{0,1\}//'
}

for arg in "$@"; do
  case "$arg" in
    --kubeconfig=*) kubeconfig_override="${arg#*=}" ;;
    --dry-run) dry_run=true ;;
    --force) force=true ;;
    -h|--help) usage; exit 0 ;;
    *)
      log "ERROR: unexpected argument: $arg"
      usage >&2
      exit 1
      ;;
  esac
done

# Use override or default
if [[ -n "$kubeconfig_override" ]]; then
  ADMIN_KUBECONFIG="$(kubeconfig_path "$kubeconfig_override")"
fi

if [[ ! -f "$ADMIN_KUBECONFIG" ]]; then
  log "ERROR: kubeconfig not found at $ADMIN_KUBECONFIG"
  exit 1
fi

require_commands kubectl

log "Fetching workspaces from ${ADMIN_KUBECONFIG}..."
workspaces=$(kubectl get --kubeconfig="${ADMIN_KUBECONFIG}" \
  workspaces.tenancy.kcp.io \
  -o 'jsonpath={range .items[*]}{.metadata.name}{"\n"}{end}')

if [[ -z "$workspaces" ]]; then
  log "No workspaces found."
  exit 0
fi

workspace_count=$(echo "$workspaces" | wc -l)
log "Found ${workspace_count} workspace(s):"
echo "$workspaces" | sed 's/^/  - /'

if [[ "$dry_run" == true ]]; then
  log "DRY RUN: would delete ${workspace_count} workspace(s)"
  exit 0
fi

log "Deleting ${workspace_count} workspace(s)..."

# If force flag is set, remove finalizers from workspaces stuck in Scheduling/Initializing
if [[ "$force" == true ]]; then
  log "Force mode: removing finalizers from workspaces..."
  while IFS= read -r workspace_name; do
    if [[ -n "$workspace_name" ]]; then
      kubectl patch --kubeconfig="${ADMIN_KUBECONFIG}" \
        "workspace.tenancy.kcp.io/${workspace_name}" \
        -p '{"metadata":{"finalizers":[]}}' \
        --type=merge 2>/dev/null || true
    fi
  done <<< "$workspaces"
fi

# Build delete command with all workspaces
delete_opts=(--kubeconfig="${ADMIN_KUBECONFIG}")

# Delete all workspaces in one command
while IFS= read -r workspace_name; do
  if [[ -n "$workspace_name" ]]; then
    delete_opts+=("workspace.tenancy.kcp.io/${workspace_name}")
  fi
done <<< "$workspaces"

# Perform deletion and capture output
if kubectl delete "${delete_opts[@]}" 2>&1 | tee /tmp/delete-workspaces.log; then
  log "Successfully deleted ${workspace_count} workspace(s)"
  exit 0
else
  # Check if the only errors were NotFound (already deleted), which is acceptable
  if grep -q "Error from server (NotFound)" /tmp/delete-workspaces.log; then
    deleted_count=$(grep -c "deleted" /tmp/delete-workspaces.log || true)
    not_found_count=$(grep -c "NotFound" /tmp/delete-workspaces.log || true)
    log "Deletion status: ${deleted_count} deleted, ${not_found_count} not found (already deleted or in finalization)"
    exit 0
  fi
  log "ERROR: Deletion failed (see log above)"
  exit 1
fi
