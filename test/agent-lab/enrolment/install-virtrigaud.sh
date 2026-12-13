#!/usr/bin/env bash
# Installs a development-built VirtRigaud manager with per-host agent
# enrolment into the disposable lab cluster (setup-cluster.sh), following
# docs/host-agent-enrolment.md and docs/clustered-agent-provider-development.md.
# Run as root INSIDE A DISPOSABLE TEST VM only, after pki.sh.
#
# Layout expected under $LAB:
#   repo/config/...   the repository's config/ directory (CRDs and RBAC)
#   bin/              manager, provider-cloudhypervisor, vrtg, vrtg-agent,
#                     enrol-lab (all built with -tags virtrigaud_dev)
#   pki/              from pki.sh
#
# The manager runs as a systemd service on the node, out of cluster, with a
# kubeconfig holding a token of its own ServiceAccount (so the cluster
# authorises it exactly as the RBAC below says). The CH Provider runs as the
# Deployment the manager renders, from a local image built from the
# development binary.
set -euo pipefail

LAB=${LAB:-/root/lab}
TRUST_DOMAIN=${TRUST_DOMAIN:-enrol.test}
ENROL_NS=${ENROL_NS:-host-agent-pki}
ISSUER=${ISSUER:-host-agent-ca}
PROVIDER_NS=${PROVIDER_NS:-infra}
PROVIDER_NAME=${PROVIDER_NAME:-ch}
ADMIN_USER=${ADMIN_USER:-enrol-admin}
ADMIN_GROUP=${ADMIN_GROUP:-virtrigaud-enrolment-admins}
MANAGER_NS=virtrigaud-system
MANAGER_SA=virtrigaud-controller-manager
PROVIDER_IMAGE=${PROVIDER_IMAGE:-example.invalid/virtrigaud/provider-cloudhypervisor:lab}
# ADMISSION: the optional control on the manager's own requests, from the
# repository's samples (admission.sh): approver-policy, admission or none.
ADMISSION=${ADMISSION:-approver-policy}
# HOST_LEDGER_KEYS=yes gives the manager host ledger keys, so it attests the
# agents and they run operations (an agent that is never attested runs none).
HOST_LEDGER_KEYS=${HOST_LEDGER_KEYS:-no}
# FENCING=yes runs the manager with the host-scoped fencing authority
# (docs/fencing-authority.md, docs/fencing-activation.md): leader election
# on, MANAGER_REPLICAS replicas (default 2), an external authority log on a
# disposable store in this VM (authority-log.sh), a development clock-floor
# reset custody with RESET_SOURCES reset time sources and PROOF_SOURCES time
# proof sources (enrol-lab clock-keys; one reset source adds the
# development single-source flag), the chart's fencing RBAC and admission
# policies, and the Provider's grant to follow the election Lease. Hosts
# enrolled then are in fencing mode. Needs HOST_LEDGER_KEYS=yes.
FENCING=${FENCING:-no}
# CUSTODY=yes (default with FENCING=yes) moves the operation signing keys
# out of the manager (docs/authority-custody.md): an authority anchor and a
# generation 1 issuer drawn here by vrtg-authority-signer, the signer
# sidecar as a unit of its own user holding the issuer key, and the manager
# started with the custody flags instead of the development signer key. The
# hosts then pin the custody anchor (trust-bundle.sh). The restore and the
# clock-floor reset executors run only under custody.
CUSTODY=${CUSTODY:-$FENCING}
RESET_SOURCES=${RESET_SOURCES:-reset-a,reset-b}
PROOF_SOURCES=${PROOF_SOURCES:-proof-a}
if [ "$FENCING" = yes ]; then MANAGER_REPLICAS=${MANAGER_REPLICAS:-2}; else MANAGER_REPLICAS=${MANAGER_REPLICAS:-1}; fi
[ "$FENCING" != yes ] || [ "$HOST_LEDGER_KEYS" = yes ] || { echo "FENCING=yes needs HOST_LEDGER_KEYS=yes" >&2; exit 2; }
[ "$CUSTODY" != yes ] || [ "$FENCING" = yes ] || { echo "CUSTODY=yes is wired here for FENCING=yes only" >&2; exit 2; }
[ "$FENCING" = yes ] || [ "$MANAGER_REPLICAS" = 1 ] || { echo "several manager replicas need FENCING=yes (leader election)" >&2; exit 2; }

export KUBECONFIG=/etc/rancher/k3s/k3s.yaml
K="kubectl"
log() { printf '%s %s\n' "$(date -u +%FT%TZ)" "$*"; }
mkdir -p "$LAB/kube" "$LAB/run"

for ns in "$MANAGER_NS" "$PROVIDER_NS" "$ENROL_NS"; do $K create ns "$ns" --dry-run=client -o yaml | $K apply -f -; done

# CRDs (generated; never edited).
$K apply --server-side --force-conflicts -f "$LAB/repo/config/crd/bases/"
$K wait --for=condition=Established crd --all --timeout=120s >/dev/null

# Manager RBAC: config/rbac with the prefix and namespace config/default uses.
mkdir -p "$LAB/overlay/rbac"
cat > "$LAB/overlay/rbac/kustomization.yaml" <<EOF
namespace: $MANAGER_NS
namePrefix: virtrigaud-
resources:
- ../../repo/config/rbac
EOF
$K apply -k "$LAB/overlay/rbac"
# Per-host agent enrolment needs the manager's Secret access namespaced
# (docs/manager-secret-access.md#kustomize): the ClusterRole loses its
# secrets rule, the Provider namespace gets a Role, and the manager runs with
# --secret-cache-namespaces (below).
$K get clusterrole virtrigaud-manager-role -o json | python3 -I -c '
import json, sys
r = json.load(sys.stdin)
r["rules"] = [x for x in r["rules"] if not ("secrets" in x.get("resources", []) and x.get("apiGroups") == [""])]
for k in ("resourceVersion", "uid", "creationTimestamp", "managedFields"):
    r["metadata"].pop(k, None)
r["metadata"].get("annotations", {}).pop("kubectl.kubernetes.io/last-applied-configuration", None)
json.dump(r, sys.stdout)' | $K replace -f -
$K apply -f - <<EOF
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata: {name: virtrigaud-manager-secrets, namespace: $PROVIDER_NS}
rules:
- apiGroups: [""]
  resources: ["secrets"]
  verbs: ["get", "list", "watch", "create", "update", "delete"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: {name: virtrigaud-manager-secrets, namespace: $PROVIDER_NS}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: virtrigaud-manager-secrets}
subjects:
- {kind: ServiceAccount, name: $MANAGER_SA, namespace: $MANAGER_NS}
EOF
# Enrolment RBAC: config/rbac/host-enrolment; its placeholders already name
# this run's namespace, ClusterIssuer and ServiceAccount (checked here).
grep -q "namespace: $ENROL_NS" "$LAB/repo/config/rbac/host-enrolment/role.yaml"
grep -q "clusterissuers.cert-manager.io/$ISSUER" "$LAB/repo/config/rbac/host-enrolment/role.yaml"
$K apply -k "$LAB/repo/config/rbac/host-enrolment"

# The CH Provider's inventory Secret watch (what the chart renders for
# experimental.agentProviderInventoryWatch; written out here because the
# manager is not installed with the chart).
$K apply -f - <<EOF
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata: {name: virtrigaud-provider-inventory-$PROVIDER_NAME, namespace: $PROVIDER_NS}
rules:
- apiGroups: [""]
  resources: ["secrets"]
  verbs: ["get", "watch"]
  resourceNames: ["$PROVIDER_NAME-hosts"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: {name: virtrigaud-provider-inventory-$PROVIDER_NAME, namespace: $PROVIDER_NS}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: virtrigaud-provider-inventory-$PROVIDER_NAME}
subjects:
- kind: ServiceAccount
  name: virtrigaud-provider-$PROVIDER_NS-$PROVIDER_NAME
  namespace: $PROVIDER_NS
EOF

# Host-agent sub-CA as a ClusterIssuer; its key Secret lives in cert-manager's
# cluster resource namespace (cert-manager), not in the enrolment namespace.
$K -n cert-manager create secret tls "$ISSUER" --cert="$LAB/pki/subca.crt" --key="$LAB/pki/subca.key" \
  --dry-run=client -o yaml | $K apply -f -
$K apply -f - <<EOF
apiVersion: cert-manager.io/v1
kind: ClusterIssuer
metadata: {name: $ISSUER}
spec:
  ca: {secretName: $ISSUER}
EOF
$K wait --for=condition=Ready clusterissuer/"$ISSUER" --timeout=60s

# The optional control on the manager's own CertificateRequests: one of the
# repository's samples (config/rbac/host-enrolment/admission/).
bash "$(dirname "$0")/admission.sh" "$ADMISSION"

# The Provider identity issuer (a second ClusterIssuer, its own CA, whose
# certificate the agents pin in provider-ca.pem), used by the cert-manager
# Certificate of docs/clustered-agent-provider-development.md. cert-manager's
# default approver is disabled, so its requests are approved by the
# repository's sample config/rbac/host-enrolment/admission/
# provider-identity-approver-policy.yaml (placeholders replaced).
$K -n cert-manager create secret tls provider-identity-ca --cert="$LAB/pki/provider-ca.crt" --key="$LAB/pki/provider-ca.key" \
  --dry-run=client -o yaml | $K apply -f -
$K apply -f - <<EOF
apiVersion: cert-manager.io/v1
kind: ClusterIssuer
metadata: {name: provider-identity-ca}
spec:
  ca: {secretName: provider-identity-ca}
EOF
sed -e "s|example.test|$TRUST_DOMAIN|g" -e "s|/provider/infra/ch/|/provider/$PROVIDER_NS/$PROVIDER_NAME/|" \
  -e "s|provider-identity-infra-ch|provider-identity-$PROVIDER_NS-$PROVIDER_NAME|" \
  "$LAB/repo/config/rbac/host-enrolment/admission/provider-identity-approver-policy.yaml" > "$LAB/run/provider-identity-approver-policy.yaml"
grep -q "matchNames:" "$LAB/run/provider-identity-approver-policy.yaml"
$K apply -f "$LAB/run/provider-identity-approver-policy.yaml"
$K wait --for=condition=Ready clusterissuer/provider-identity-ca --timeout=60s

# Enrolment administrator: create requests in the enrolment namespace, the
# enrol and rekey verbs on Hosts, patch Hosts (revoke, rekey window).
$K apply -f - <<EOF
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata: {name: virtrigaud-enrolment-admin, namespace: $ENROL_NS}
rules:
- apiGroups: ["cert-manager.io"]
  resources: ["certificaterequests"]
  verbs: ["create", "get", "list", "watch"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: {name: virtrigaud-enrolment-admin, namespace: $ENROL_NS}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: virtrigaud-enrolment-admin}
subjects:
- {kind: User, name: $ADMIN_USER, apiGroup: rbac.authorization.k8s.io}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata: {name: virtrigaud-host-admin, namespace: $PROVIDER_NS}
rules:
- apiGroups: ["infra.virtrigaud.io"]
  resources: ["hosts"]
  verbs: ["get", "list", "watch", "patch", "enrol", "rekey"]
- apiGroups: [""]
  resources: ["secrets"]
  resourceNames: ["$PROVIDER_NAME-hosts"]
  verbs: ["get", "watch"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: {name: virtrigaud-host-admin, namespace: $PROVIDER_NS}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: virtrigaud-host-admin}
subjects:
- {kind: User, name: $ADMIN_USER, apiGroup: rbac.authorization.k8s.io}
EOF

server=$($K config view --raw -o jsonpath='{.clusters[0].cluster.server}')
$K config view --raw -o jsonpath='{.clusters[0].cluster.certificate-authority-data}' | base64 -d > "$LAB/kube/cluster-ca.crt"
mkkubeconfig() { # file user [token|cert key]
  local f=$1 u=$2; shift 2
  KUBECONFIG=$f $K config set-cluster lab --server="$server" --certificate-authority="$LAB/kube/cluster-ca.crt" --embed-certs >/dev/null
  if [ "$#" = 1 ]; then KUBECONFIG=$f $K config set-credentials "$u" --token="$1" >/dev/null
  else KUBECONFIG=$f $K config set-credentials "$u" --client-certificate="$1" --client-key="$2" --embed-certs >/dev/null; fi
  KUBECONFIG=$f $K config set-context lab --cluster=lab --user="$u" >/dev/null
  KUBECONFIG=$f $K config use-context lab >/dev/null
  chmod 0600 "$f"
}
mkkubeconfig "$LAB/kube/admin.kubeconfig" "$ADMIN_USER" "$LAB/pki/admin.crt" "$LAB/pki/admin.key"
mkkubeconfig "$LAB/kube/manager.kubeconfig" manager "$($K -n "$MANAGER_NS" create token "$MANAGER_SA" --duration=48h)"
KUBECONFIG=$LAB/kube/admin.kubeconfig $K auth whoami

# Provider image: the development binary as its entrypoint, nothing else (the
# Deployment the manager renders passes every flag).
"$LAB/bin/enrol-lab" image -binary "$LAB/bin/provider-cloudhypervisor" -name "$PROVIDER_IMAGE" -out "$LAB/run/provider-image.tar"
k3s ctr -n k8s.io images import "$LAB/run/provider-image.tar"
sha256sum "$LAB/run/provider-image.tar" >> "$LAB/versions.txt"

$K -n "$PROVIDER_NS" create secret generic "$PROVIDER_NAME-tls" --from-file=tls.crt="$LAB/pki/mtls.crt" \
  --from-file=tls.key="$LAB/pki/mtls.key" --from-file=ca.crt="$LAB/pki/mtls-ca.crt" --dry-run=client -o yaml | $K apply -f -

# Host ledger keys (docs/host-agent-enrolment.md#host-ledger-keys): the
# manager reads them from a root-only directory; the Secret of the same keys
# exists in the manager's namespace, which the manager may not read.
LEDGER_FLAGS=
if [ "$HOST_LEDGER_KEYS" = yes ]; then
  if [ ! -f "$LAB/ledger-key/current" ]; then
    install -d -m 0700 "$LAB/ledger-key"
    ( umask 077; openssl rand -hex 32 | tr -d '\n' > "$LAB/ledger-key/current"; openssl rand -hex 32 | tr -d '\n' > "$LAB/ledger-key/identity" )
  fi
  $K -n "$MANAGER_NS" create secret generic host-ledger-key --from-file=current="$LAB/ledger-key/current" \
    --from-file=identity="$LAB/ledger-key/identity" --dry-run=client -o yaml | $K apply -f -
  LEDGER_FLAGS="--dev-host-ledger-key-dir=$LAB/ledger-key --dev-host-ledger-key-secret=$MANAGER_NS/host-ledger-key"
fi

# The fencing authority (FENCING=yes): the store of the external authority
# log, the reset custody's keys, and what the chart renders for
# experimental.fencing (the authority objects' Role and admission policy,
# the recovery request kinds) and for the Provider's Lease gate
# (experimental.agentProviderInventoryWatch.fencingLease), rendered from
# the repository's chart because the manager is not installed with it.
LE_FLAGS=--leader-elect=false
SIGNER_FLAGS="--dev-operation-signer-key-file=$LAB/pki/signer.pem"
if [ "$CUSTODY" = yes ]; then
  # The anchor and its key stay in $LAB/authority-anchor (an offline
  # workstation's role, played by this VM); the custody key directory (the
  # custody key Secret's content) belongs to the sidecar's user alone.
  CU=/var/lib/vrtg-custody
  id vrtg-custody >/dev/null 2>&1 || useradd --system --no-create-home --home-dir /nonexistent --shell /usr/sbin/nologin vrtg-custody
  install -D -m 0755 "$LAB/bin/vrtg-authority-signer" /usr/local/lib/virtrigaud/vrtg-authority-signer
  if [ ! -f "$LAB/authority-anchor/anchor.crt" ]; then
    /usr/local/lib/virtrigaud/vrtg-authority-signer init-anchor --out-dir "$LAB/authority-anchor"
  fi
  if [ ! -f "$CU/keys/issuer-g1.key" ]; then
    install -d -m 0700 "$CU"
    rm -rf "$LAB/run/custody-keys"
    /usr/local/lib/virtrigaud/vrtg-authority-signer issue --anchor-dir "$LAB/authority-anchor" --trust-domain "$TRUST_DOMAIN" \
      --generation 1 --out-dir "$LAB/run/custody-keys"
    install -d -m 0500 -o vrtg-custody -g vrtg-custody "$CU/keys"
    for f in "$LAB/run/custody-keys"/*; do install -m 0400 -o vrtg-custody -g vrtg-custody "$f" "$CU/keys/$(basename "$f")"; done
    rm -rf "$LAB/run/custody-keys"
    chown vrtg-custody:vrtg-custody "$CU"
  fi
  if [ ! -s "$LAB/intent-key" ]; then ( umask 077; openssl rand -hex 32 | tr -d '\n' > "$LAB/intent-key" ); fi
  cat > /etc/systemd/system/vrtg-authority-signer.service <<EOF
[Unit]
Description=VirtRigaud authority signer (development custody sidecar, lab)
[Service]
User=vrtg-custody
Group=vrtg-custody
RuntimeDirectory=vrtg-custody
RuntimeDirectoryMode=0755
ExecStart=/usr/local/lib/virtrigaud/vrtg-authority-signer serve --socket /run/vrtg-custody/signer.sock --key-dir $CU/keys --allowed-peer-uid 0
NoNewPrivileges=yes
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
Restart=on-failure
RestartSec=2
[Install]
WantedBy=multi-user.target
EOF
  systemctl daemon-reload
  systemctl enable --now vrtg-authority-signer.service
  for _ in $(seq 1 30); do [ -S /run/vrtg-custody/signer.sock ] && break; sleep 1; done
  [ -S /run/vrtg-custody/signer.sock ] || { echo "the authority signer did not start" >&2; exit 1; }
  SIGNER_FLAGS="--dev-authority-custody-socket=/run/vrtg-custody/signer.sock --dev-authority-custody-key-secret=$MANAGER_NS/authority-custody --dev-operation-intent-key-file=$LAB/intent-key"
fi
if [ "$FENCING" = yes ]; then
  AUTHLOG_FLAGS=$(bash "$(dirname "$0")/authority-log.sh")
  if [ ! -s "$LAB/run/clock-flags" ]; then
    "$LAB/bin/enrol-lab" clock-keys -out "$LAB/clock" -reset-sources "$RESET_SOURCES" -proof-sources "$PROOF_SOURCES" > "$LAB/run/clock-flags.tmp"
    mv "$LAB/run/clock-flags.tmp" "$LAB/run/clock-flags"
  fi
  kv=$($K version -o json | python3 -I -c 'import json, sys; print(json.load(sys.stdin)["serverVersion"]["gitVersion"])')
  helm template virtrigaud "$LAB/repo/charts/virtrigaud" -n "$MANAGER_NS" --kube-version "$kv" \
    --set manager.serviceAccount.name="$MANAGER_SA" \
    --set experimental.fencing.enabled=true --set experimental.fencing.developmentBuild=true \
    --set experimental.agentProviderInventoryWatch.enabled=true --set experimental.agentProviderInventoryWatch.developmentBuild=true \
    --set experimental.agentProviderInventoryWatch.fencingLease=true \
    --set "experimental.agentProviderInventoryWatch.providers[0].namespace=$PROVIDER_NS" \
    --set "experimental.agentProviderInventoryWatch.providers[0].name=$PROVIDER_NAME" \
    --show-only templates/fencing-authority.yaml --show-only templates/fencing-recovery.yaml \
    --show-only templates/agent-provider-inventory-rbac.yaml > "$LAB/run/fencing-chart.yaml"
  $K apply --server-side --force-conflicts -f "$LAB/run/fencing-chart.yaml"
  $K get validatingadmissionpolicy,validatingadmissionpolicybinding virtrigaud-authority-objects
  LE_FLAGS="--leader-elect --dev-fencing-authority --dev-fencing-namespace=$MANAGER_NS $AUTHLOG_FLAGS $(cat "$LAB/run/clock-flags")"
fi

# Manager: replica 1 is virtrigaud-manager.service (metrics 127.0.0.1:18080,
# probes :18081), replica N virtrigaud-manager-N.service (ports 10 x (N-1)
# higher). Every replica runs the same flags; with one replica leader
# election is off, as before. $LAB/run/manager-units lists the units.
manager_unit() { # replica -> unit name
  if [ "$1" = 1 ]; then echo virtrigaud-manager; else echo "virtrigaud-manager-$1"; fi
}
units=
for i in $(seq 1 "$MANAGER_REPLICAS"); do
  u=$(manager_unit "$i"); mp=$((18080 + 10 * (i - 1)))
  units="$units $u"
  cat > "/etc/systemd/system/$u.service" <<EOF
[Unit]
Description=VirtRigaud manager (development build, lab, replica $i)
After=k3s.service
[Service]
Environment=KUBECONFIG=$LAB/kube/manager.kubeconfig
ExecStart=$LAB/bin/manager $LE_FLAGS \\
  --metrics-bind-address=127.0.0.1:$mp --health-probe-bind-address=127.0.0.1:$((mp + 1)) \\
  --enable-dev-provider-types=cloudhypervisor \\
  --secret-cache-namespaces=$PROVIDER_NS \\
  $SIGNER_FLAGS \\
  --dev-host-enrolment-namespace=$ENROL_NS \\
  --dev-host-enrolment-issuer=ClusterIssuer/$ISSUER \\
  --dev-host-enrolment-ca-key-secret=cert-manager/$ISSUER \\
  --dev-host-enrolment-admin-group=$ADMIN_GROUP \\
  --dev-host-enrolment-trust-domain=$TRUST_DOMAIN \\
  --dev-host-enrolment-ca-bundle-file=$LAB/pki/subca.crt \\
  --dev-agent-provider-inventory-watch=$PROVIDER_NS/$PROVIDER_NAME $LEDGER_FLAGS
Restart=on-failure
RestartSec=5
[Install]
WantedBy=multi-user.target
EOF
done
# Replicas beyond MANAGER_REPLICAS (left by an earlier install with more,
# e.g. the fencing profile) are stopped, disabled and removed: they would
# otherwise keep running with that install's flags.
for f in /etc/systemd/system/virtrigaud-manager-*.service; do
  [ -e "$f" ] || continue
  n=${f##*/virtrigaud-manager-}; n=${n%.service}
  case "$n" in ''|*[!0-9]*) continue ;; esac
  [ "$n" -gt "$MANAGER_REPLICAS" ] || continue
  log "removing manager replica $n (this install runs $MANAGER_REPLICAS)"
  systemctl disable --now "virtrigaud-manager-$n.service" || true
  rm -f "$f"
done
# Without custody the authority signer sidecar of an earlier custody install
# signs nothing for this manager: stop it.
if [ "$CUSTODY" != yes ] && [ -e /etc/systemd/system/vrtg-authority-signer.service ]; then
  systemctl disable --now vrtg-authority-signer.service || true
  rm -f /etc/systemd/system/vrtg-authority-signer.service
fi
echo "$units" > "$LAB/run/manager-units"
# The profile this install runs, for trust-bundle.sh (which hands the hosts
# the custody anchor and the clock-floor pins only for a fencing profile).
printf 'FENCING=%s\nCUSTODY=%s\n' "$FENCING" "$CUSTODY" > "$LAB/run/profile.tmp"
mv "$LAB/run/profile.tmp" "$LAB/run/profile"
systemctl daemon-reload
# shellcheck disable=SC2086
systemctl restart $units
sleep 5
# shellcheck disable=SC2086
systemctl is-active $units

# The clustered CH Provider and its pool.
$K apply -f - <<EOF
apiVersion: infra.virtrigaud.io/v1beta1
kind: Provider
metadata: {name: $PROVIDER_NAME, namespace: $PROVIDER_NS}
spec:
  type: cloudhypervisor
  topology: cluster
  endpoint: grpc://agents.invalid:9460
  credentialSecretRef: {name: $PROVIDER_NAME-credentials}
  runtime:
    mode: Remote
    image: $PROVIDER_IMAGE
    imagePullPolicy: Never
    service: {tls: {enabled: true, secretRef: {name: $PROVIDER_NAME-tls}}}
---
apiVersion: infra.virtrigaud.io/v1beta1
kind: HostPool
metadata: {name: pool, namespace: $PROVIDER_NS}
spec:
  providerRef: {name: $PROVIDER_NAME}
EOF
# The Provider identity certificate names the Provider's UID: once the
# Provider exists, a cert-manager Certificate issues it into the Secret its
# credentialSecretRef names (docs/clustered-agent-provider-development.md,
# "Provider identity certificate"); the rendered pod waits for the Secret.
uid=$($K -n "$PROVIDER_NS" get provider "$PROVIDER_NAME" -o jsonpath='{.metadata.uid}')
PROVIDER_URI_SUFFIX=${PROVIDER_URI_SUFFIX-/$uid}
$K apply -f - <<EOF
apiVersion: cert-manager.io/v1
kind: Certificate
metadata: {name: $PROVIDER_NAME-provider-identity, namespace: $PROVIDER_NS}
spec:
  secretName: $PROVIDER_NAME-credentials
  duration: 720h
  privateKey: {algorithm: ECDSA, size: 256}
  usages: ["digital signature", "client auth"]
  uris: ["spiffe://$TRUST_DOMAIN/virtrigaud/provider/$PROVIDER_NS/$PROVIDER_NAME$PROVIDER_URI_SUFFIX"]
  issuerRef: {kind: ClusterIssuer, name: provider-identity-ca}
EOF
$K -n "$PROVIDER_NS" wait --for=condition=Ready certificate/"$PROVIDER_NAME-provider-identity" --timeout=120s
log "virtrigaud installed"

# The manager runs out of cluster: let it resolve the Provider Service name
# it records in Provider.status.runtime.endpoint (<svc>.<ns>.svc.cluster.local).
svc=virtrigaud-provider-$PROVIDER_NS-$PROVIDER_NAME
for _ in $(seq 1 60); do ip=$($K -n "$PROVIDER_NS" get svc "$svc" -o jsonpath='{.spec.clusterIP}' 2>/dev/null || true); [ -n "$ip" ] && break; sleep 2; done
sed -i "/ $svc.$PROVIDER_NS.svc.cluster.local\$/d" /etc/hosts
echo "$ip $svc.$PROVIDER_NS.svc.cluster.local" >> /etc/hosts
$K -n "$PROVIDER_NS" rollout status deploy/"$svc" --timeout=180s
log "Provider $svc at $ip"
