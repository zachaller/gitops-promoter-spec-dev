#!/usr/bin/env bash
# Starts the controller built by build.sh. It reads KUBECONFIG, PROMOTER_WEBHOOK_RECEIVER_ADDR, SSL_CERT_FILE and
# GIT_SSL_CAINFO from the environment (specs/common.md C-1, C-7, C-8; specs/git.md GIT-2). Logging: PROMOTER_LOG
# (an env-filter, default info).
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
exec "$here/bin/promoter" "$@"
