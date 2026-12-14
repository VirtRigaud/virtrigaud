#!/usr/bin/env bash
# Offline enrolment of one host by file copy, as docs/host-agent-enrolment.md
# (CLI, --manifest-out) describes it:
#   enrol-offline.sh HOST PORT
# Three roles, each with its own directory; files move between them only by
# copying (each copy is checked by sha256):
#   host         the agent machine: no cluster access. Its steps run in an
#                empty network namespace (unshare -n), so they cannot reach
#                anything.
#   workstation  the administrator's offline workstation: renders the
#                CertificateRequest with --manifest-out, also under unshare -n
#                and with no kubeconfig.
#   kubectl      wherever "kubectl create -f" runs (the administrator's
#                cluster access); also reads requestURIs and, once pinned,
#                writes the certificate with --certificate-out.
# The host must be provisioned (host-provision.sh). Run as root inside a
# disposable test VM only.
#
# STEP runs one part only, for a host on another machine than the cluster
# (default all: every part, on one machine, as before). The host's hand-off
# directory /run/vrtg-enrol-HOST is the same path on both machines; copy the
# named file between them after each part (the next part checks it is there):
#   ctl-host     cluster  the Host (NODE_IP required); writes request-uris
#   host-csr     host     needs request-uris; writes host.csr (offline)
#   ws-manifest  cluster  needs host.csr; the workstation renders the
#                         CertificateRequest (offline, no kubeconfig)
#   ctl-request  cluster  creates it as the administrator; writes host-cert.pem
#   host-install host     needs host.csr, host-cert.pem, request-uris;
#                         installs offline, (re)starts the signer and the agent
#   ctl-wait     cluster  waits for the signed host answer
set -euo pipefail

H=${1:?host}; P=${2:-}
STEP=${STEP:-all}
case "$STEP" in all|ctl-host|host-csr|ws-manifest|ctl-request|host-install|ctl-wait) ;; *) echo "unknown STEP $STEP" >&2; exit 2 ;; esac
step() { [ "$STEP" = all ] || [ "$STEP" = "$1" ]; }
need() { for f in "$@"; do [ -s "$HOSTDIR/$f" ] || { log "missing hand-off file $HOSTDIR/$f"; exit 1; }; done; }
LAB=${LAB:-/root/lab}
PROVIDER_NS=${PROVIDER_NS:-infra}
PROVIDER_NAME=${PROVIDER_NAME:-ch}
ENROL_NS=${ENROL_NS:-host-agent-pki}
ISSUER=${ISSUER:-host-agent-ca}
AK="$LAB/kube/admin.kubeconfig"
K="kubectl --kubeconfig /etc/rancher/k3s/k3s.yaml"
AG=/var/lib/vrtg-agent-$H
SG=/var/lib/vrtg-signer-$H
SOCK=/run/vrtg-signer-$H/signer.sock
BIN=/usr/lib/virtrigaud/vrtg-agent
HOSTDIR=/run/vrtg-enrol-$H            # host hand-off directory
WS=$LAB/offline/$H/workstation        # administrator workstation
KC=$LAB/offline/$H/kubectl            # cluster-access machine
log() { printf '%s [%s] %s\n' "$(date -u +%FT%T.%3NZ)" "$H" "$*"; }
copy() { install -m 0644 -o root -g root "$1" "$2"; [ "$(sha256sum < "$1")" = "$(sha256sum < "$2")" ]; log "copied $(basename "$1") -> $2 ($(sha256sum < "$2" | cut -c1-16))"; }
offline() { unshare -n -- "$@"; }
install -d -m 0755 -o root -g root "$HOSTDIR"

# kubectl machine: the Host and its request URIs.
if step ctl-host; then
[ -n "$P" ] || { echo "port required" >&2; exit 2; }
if [ "$STEP" = ctl-host ] && [ -z "${NODE_IP:-}" ]; then echo "NODE_IP is required with STEP=ctl-host" >&2; exit 2; fi
# NODE_IP: the address the Provider dials the agent on (Host.spec.endpoint);
# by default the address of this machine's default route.
nodeip=${NODE_IP:-$(ip -4 route get 1.1.1.1 | sed -n 's/.* src \([0-9.]*\).*/\1/p')}
install -d -m 0700 "$WS" "$KC"
$K apply -f - <<EOF
apiVersion: infra.virtrigaud.io/v1beta1
kind: Host
metadata: {name: $H, namespace: $PROVIDER_NS}
spec:
  providerRef: {name: $PROVIDER_NAME}
  poolRef: {name: pool}
  endpoint: grpc://$nodeip:$P
  identity: uuid:$(cat /proc/sys/kernel/random/uuid)
  schedulable: true
EOF
for _ in $(seq 1 120); do
  n=$(kubectl --kubeconfig "$AK" -n "$PROVIDER_NS" get host "$H" -o jsonpath='{.status.agent.requestURIs}' | tr -cd ',' | wc -c)
  [ "$n" -ge 4 ] && break; sleep 0.5
done
kubectl --kubeconfig "$AK" -n "$PROVIDER_NS" get host "$H" -o jsonpath='{range .status.agent.requestURIs[*]}{@}{"\n"}{end}' > "$KC/request-uris"
log "kubectl: request URIs read"
copy "$KC/request-uris" "$HOSTDIR/request-uris"
fi

# host (no network): key and request.
if step host-csr; then
need request-uris
( cd /tmp && offline sudo -u virtrigaud-signer "$BIN" enroll csr --uris-file "$HOSTDIR/request-uris" --key-file "$SG/host.key" --out - ) > "$HOSTDIR/host.csr"
chmod 0644 "$HOSTDIR/host.csr"
log "host: CSR written offline"
fi

# workstation (no network, no kubeconfig): render the request.
if step ws-manifest; then
need host.csr
install -d -m 0700 "$WS" "$KC"
copy "$HOSTDIR/host.csr" "$WS/host.csr"
rm -f "$WS/certificaterequest.yaml"
( cd "$WS" && HOME=$WS KUBECONFIG=/nonexistent offline "$LAB/bin/vrtg" -n "$PROVIDER_NS" host enroll --host "$H" --csr "$WS/host.csr" \
    --issuer-namespace "$ENROL_NS" --issuer "ClusterIssuer/$ISSUER" --manifest-out "$WS/certificaterequest.yaml" )
log "workstation: manifest written offline"
copy "$WS/certificaterequest.yaml" "$KC/certificaterequest.yaml"
fi

# kubectl machine: create it as the administrator.
if step ctl-request; then
[ -s "$KC/certificaterequest.yaml" ] || { log "missing $KC/certificaterequest.yaml (STEP=ws-manifest)"; exit 1; }
out=$(kubectl --kubeconfig "$AK" create -f "$KC/certificaterequest.yaml")
echo "$out"
CR=$(echo "$out" | sed -n 's|^certificaterequest.cert-manager.io/\([^ ]*\) created|\1|p')
echo "$CR" > "$KC/request-name"
log "kubectl: CertificateRequest $CR created"
for _ in $(seq 1 240); do
  if "$LAB/bin/vrtg" --kubeconfig "$AK" -n "$PROVIDER_NS" host enroll --host "$H" --issuer-namespace "$ENROL_NS" \
      --request "$CR" --certificate-out "$KC/host-cert.pem" >/dev/null 2>"$KC/cert-out.err"; then break; fi
  sleep 0.5
done
[ -s "$KC/host-cert.pem" ] || { cat "$KC/cert-out.err"; exit 1; }
log "kubectl: pinned certificate written"
copy "$KC/host-cert.pem" "$HOSTDIR/host-cert.pem"
fi

# host (no network for the install itself): signer, install, agent.
if step host-install; then
need host.csr host-cert.pem request-uris
systemctl restart "vrtg-agent-signer-$H"
( cd /tmp && offline sudo -u virtrigaud-agent "$BIN" enroll install --csr "$HOSTDIR/host.csr" --certificate "$HOSTDIR/host-cert.pem" \
    --uris-file "$HOSTDIR/request-uris" --state-dir "$AG" --signer-socket "$SOCK" --signer-key-file "$SG/host.key" )
log "host: certificate installed offline"
systemctl restart "vrtg-agent-$H"
log "host: agent started"
fi

if step ctl-wait; then
for _ in $(seq 1 200); do
  v=$($K -n "$PROVIDER_NS" get host "$H" -o jsonpath='{.status.conditions[?(@.type=="AgentAnswerVerified")].status}')
  [ "$v" = True ] && break; sleep 1
done
log "AgentEnrolled=$($K -n "$PROVIDER_NS" get host "$H" -o jsonpath='{.status.conditions[?(@.type=="AgentEnrolled")].reason}') AgentAnswerVerified=$v"
if [ "$v" = True ]; then log "PASS offline enrolment: a signed host answer verified"; else
  log "FAIL offline enrolment: AgentAnswerVerified=$v"; exit 1; fi
fi
