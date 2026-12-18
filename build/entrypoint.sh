#!/bin/sh
# Container entrypoint. The implementations read their cluster connection only from KUBECONFIG and take the
# controller namespace from its current context (specs/common.md C-1, C-2). Inside a pod with no KUBECONFIG set,
# write one for the pod's service account: API server from KUBERNETES_SERVICE_HOST/PORT, the service account's
# CA, a token file (re-read by the client as the kubelet rotates it) and the pod's namespace.
set -eu
sa="${PROMOTER_SERVICEACCOUNT_DIR:-/var/run/secrets/kubernetes.io/serviceaccount}"
if [ -z "${KUBECONFIG:-}" ] && [ -r "$sa/token" ] && [ -n "${KUBERNETES_SERVICE_HOST:-}" ]; then
  host="$KUBERNETES_SERVICE_HOST"
  case "$host" in *:*) host="[$host]" ;; esac # IPv6
  KUBECONFIG="${TMPDIR:-/tmp}/promoter-kubeconfig"
  cat > "$KUBECONFIG" <<KUBECONFIG
apiVersion: v1
kind: Config
clusters:
  - name: in-cluster
    cluster:
      server: https://$host:${KUBERNETES_SERVICE_PORT:-443}
      certificate-authority: $sa/ca.crt
users:
  - name: service-account
    user:
      tokenFile: $sa/token
contexts:
  - name: in-cluster
    context:
      cluster: in-cluster
      user: service-account
      namespace: $(cat "$sa/namespace")
current-context: in-cluster
KUBECONFIG
  export KUBECONFIG
fi
# Trust the system CAs for SCM APIs and git unless told otherwise (C-8; git.md GIT-2).
: "${SSL_CERT_FILE:=/etc/ssl/certs/ca-certificates.crt}"
export SSL_CERT_FILE
exec /usr/local/bin/promoter "$@"
