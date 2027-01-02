#!/usr/bin/env bash
# Read-only preflight for rbac.localUserGroupReviewed. Pass each target context explicitly.
set -euo pipefail
if (( $# == 0 )); then
  echo "Usage: $0 LOCAL_CONTEXT [REMOTE_CONTEXT ...]" >&2
  exit 2
fi

printf 'Context\tNamespace\tBinding\tRole\n'
for context in "$@"; do
  [[ -n "$context" ]] || { echo "An explicit context is required" >&2; exit 2; }
  for resource in rolebindings.rbac.authorization.k8s.io clusterrolebindings.rbac.authorization.k8s.io; do
    kubectl --context="$context" --request-timeout=30s get "$resource" --all-namespaces -o json |
      jq -r --arg context "$context" '
        .items[] | select(any(.subjects[]?; .kind == "Group" and .name == "k8scenter:users")) |
        [$context, (.metadata.namespace // "(cluster)"), .metadata.name, (.roleRef.kind + "/" + .roleRef.name)] | @tsv'
  done
done
echo "Review complete. Inspect the referenced roles and any non-RBAC grants before opting in." >&2
