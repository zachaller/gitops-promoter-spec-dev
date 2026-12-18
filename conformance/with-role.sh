#!/usr/bin/env bash
# Starts an implementation with only the Kubernetes permissions of deploy/base/role.yaml (specs/common.md C-85)
# instead of the suite's admin credentials: it binds that ClusterRole to a service account in the controller
# namespace, and hands the program a kubeconfig with that service account's token. run.sh uses it unless
# CONFORMANCE_ROLE=0.
#
# Usage: conformance/with-role.sh <command> [args...]   (with KUBECONFIG set, as the suite starts implementations)
# Env:   KUBECTL (default: kubectl from KUBEBUILDER_ASSETS, then PATH).
set -euo pipefail
root="$(cd "$(dirname "$0")/.." && pwd)"
kubectl="${KUBECTL:-}"
if [[ -z "$kubectl" ]]; then
  kubectl=kubectl
  [[ -x "${KUBEBUILDER_ASSETS:-}/kubectl" ]] && kubectl="$KUBEBUILDER_ASSETS/kubectl"
fi
k() { "$kubectl" "$@"; }
ns="$(k config view --minify -o jsonpath='{.contexts[0].context.namespace}')"
sa=promoter-conformance
{
  cat "$root/deploy/base/role.yaml"
  cat <<YAML
---
apiVersion: v1
kind: ServiceAccount
metadata:
  name: $sa
  namespace: $ns
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: $sa-$ns
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: manager-role
subjects:
  - kind: ServiceAccount
    name: $sa
    namespace: $ns
YAML
} | k apply --server-side --force-conflicts --field-manager=conformance-with-role -f - >/dev/null
token="$(k -n "$ns" create token "$sa" --duration=24h)"
server="$(k config view --minify -o jsonpath='{.clusters[0].cluster.server}')"
ca="$(k config view --minify --raw -o jsonpath='{.clusters[0].cluster.certificate-authority-data}')"
kubeconfig="$(mktemp "${CONFORMANCE_LOG_DIR:-${TMPDIR:-/tmp}}/role-kubeconfig.XXXXXX")"
cat > "$kubeconfig" <<YAML
apiVersion: v1
kind: Config
clusters:
  - name: cluster
    cluster:
      server: $server
      certificate-authority-data: $ca
users:
  - name: $sa
    user:
      token: $token
contexts:
  - name: role
    context:
      cluster: cluster
      user: $sa
      namespace: $ns
current-context: role
YAML
export KUBECONFIG="$kubeconfig"
exec "$@"
