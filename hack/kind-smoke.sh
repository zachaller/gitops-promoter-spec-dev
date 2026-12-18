#!/usr/bin/env bash
# Smoke-test an implementation's image in a real cluster: install the CRDs, RBAC and controller with the deploy/
# manifests into a kind cluster, wait until the webhook port is open (common.md C-9: start-up is done), and check
# that the controller reconciles an object through its in-cluster service account.
#
# Usage: hack/kind-smoke.sh <impl> <image> [kustomize]
# Env:   KIND_CLUSTER (default promoter-smoke; created if missing, kept afterwards), KIND_NODE_IMAGE (node image
#        for a new cluster, default kind's), KIND (default kind), KUBECTL (default kubectl).
set -euo pipefail
impl="${1:?usage: hack/kind-smoke.sh <impl> <image> [kustomize]}"
image="${2:?usage: hack/kind-smoke.sh <impl> <image> [kustomize]}"
kustomize="${3:-kustomize}"
cluster="${KIND_CLUSTER:-promoter-smoke}"
kind="${KIND:-kind}"
kubectl="${KUBECTL:-kubectl}"
root="$(cd "$(dirname "$0")/.." && pwd)"
ns=promoter-system

if ! "$kind" get clusters | grep -qx "$cluster"; then
  "$kind" create cluster --name "$cluster" --wait 120s ${KIND_NODE_IMAGE:+--image "$KIND_NODE_IMAGE"}
fi
"$kind" load docker-image "$image" --name "$cluster"
export KUBECONFIG="${KUBECONFIG:-$(mktemp)}"
"$kind" export kubeconfig --name "$cluster" --kubeconfig "$KUBECONFIG"

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
cp -r "$root/deploy" "$root/specs" "$tmp/"
(cd "$tmp/deploy/overlays/$impl" && "$kustomize" edit set image "promoter=$image")
"$kustomize" build "$tmp/deploy/overlays/$impl" > "$tmp/install.yaml"
# Never pull: the image only exists in the kind node.
sed -i 's/^\(\s*\)image: \(.*\)$/\1image: \2\n\1imagePullPolicy: Never/' "$tmp/install.yaml"
# CRDs first: a custom resource in the same apply fails until its CRD is established.
"$kustomize" build "$tmp/specs/crds" | "$kubectl" apply --server-side -f -
"$kubectl" wait --for=condition=Established crd --all --timeout=60s
"$kubectl" apply --server-side -f "$tmp/install.yaml"

dump() {
  "$kubectl" -n "$ns" get pods -o wide || true
  "$kubectl" -n "$ns" describe pods || true
  "$kubectl" -n "$ns" logs deploy/promoter-controller --tail=200 || true
}
trap 'dump; rm -rf "$tmp"' ERR
"$kubectl" -n "$ns" rollout status deploy/promoter-controller --timeout=180s

# Reconciles through the service account (scm-provider.md): the ScmProvider becomes Ready=True and its Secret
# gets the Secret finalizer; deleting the provider releases the Secret again.
"$kubectl" apply -f - <<YAML
apiVersion: v1
kind: Secret
metadata:
  name: smoke-github
  namespace: default
stringData:
  githubAppPrivateKey: not-a-real-key
---
apiVersion: promoter.argoproj.io/v1alpha1
kind: ScmProvider
metadata:
  name: smoke
  namespace: default
spec:
  secretRef:
    name: smoke-github
  github:
    appID: 1
YAML
"$kubectl" -n default wait scmprovider/smoke --for=jsonpath='{.status.conditions[?(@.type=="Ready")].status}'=True --timeout=60s
for _ in $(seq 60); do
  [[ -n "$("$kubectl" -n default get secret smoke-github -o jsonpath='{.metadata.finalizers}')" ]] && break
  sleep 1
done
[[ -n "$("$kubectl" -n default get secret smoke-github -o jsonpath='{.metadata.finalizers}')" ]] || { echo "no Secret finalizer"; false; }
"$kubectl" -n default delete scmprovider smoke --wait --timeout=60s
"$kubectl" -n default delete secret smoke-github --wait --timeout=60s
echo "smoke test passed: $impl ($image)"
