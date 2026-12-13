#!/usr/bin/env bash
# Registers the storage pool that host-runtime.sh prepared with the running,
# enrolled agent, and waits until the Host reports its storage ready:
#   register-pool.sh HOST
# PART=host registers only (on the host); PART=wait only waits for
# StorageReady (wherever the cluster is reachable); default all, both.
# LAB_KUBECONFIG names the kubeconfig (default the cluster node's own).
# Run as root INSIDE A DISPOSABLE TEST VM only.
set -euo pipefail

H=${1:?host}
POOL=${POOL:-pool-a}
PROVIDER_NS=${PROVIDER_NS:-infra}
PART=${PART:-all}
K="kubectl --kubeconfig ${LAB_KUBECONFIG:-/etc/rancher/k3s/k3s.yaml}"
log() { printf '%s %s\n' "$(date -u +%FT%TZ)" "$*"; }

if [ "$PART" != wait ]; then
  /usr/lib/virtrigaud/vrtg-agent pool register --name "$POOL" --path "/srv/vrtg/$POOL"
  /usr/lib/virtrigaud/vrtg-agent pool status
fi
[ "$PART" != host ] || exit 0
for _ in $(seq 1 120); do
  r=$($K -n "$PROVIDER_NS" get host "$H" -o jsonpath='{.status.conditions[?(@.type=="StorageReady")].status}')
  [ "$r" = True ] && break; sleep 2
done
log "StorageReady=$r ($($K -n "$PROVIDER_NS" get host "$H" -o jsonpath='{.status.conditions[?(@.type=="StorageReady")].reason}'))"
[ "$r" = True ]
