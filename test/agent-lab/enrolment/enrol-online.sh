#!/usr/bin/env bash
# Online enrolment of one host, step by step as docs/host-agent-enrolment.md
# and docs/per-host-agent-development.md#enrolment describe it:
#   enrol-online.sh HOST PORT [DURATION]
# The host must be provisioned (host-provision.sh). The administrator steps
# use the enrolment administrator's kubeconfig; the host steps run as the
# signer's and the agent's users. Prints a timestamped line per step.
#
# STEP runs one part only, for a host on another machine than the cluster
# (default all: every part, on one machine, as before). The parts, in order,
# and the files each hands to the next through HANDOFF
# (default /run/vrtg-enrol-HOST, the same path on both machines):
#   ctl-host      cluster  the Host (endpoint grpc://NODE_IP:PORT; NODE_IP is
#                          required here), writes request-uris
#   host-csr      host     needs request-uris, writes host.csr
#   ctl-sign      cluster  needs host.csr, writes host-cert.pem
#   host-install  host     needs host.csr, host-cert.pem, request-uris;
#                          (re)starts the signer and the agent
#   ctl-wait      cluster  waits for the signed host answer
# NODE_IP (all): the address the Provider dials; by default the address of
# this machine's default route.
# BUNDLE=yes: the host was installed from a host bundle and runs the packaged
# units (host-names.sh).
# Run as root inside a disposable test VM only.
set -euo pipefail

H=${1:?host}; P=${2:-}; DURATION=${3:-720h}
STEP=${STEP:-all}
case "$STEP" in all|ctl-host|host-csr|ctl-sign|host-install|ctl-wait) ;; *) echo "unknown STEP $STEP" >&2; exit 2 ;; esac
LAB=${LAB:-/root/lab}
PROVIDER_NS=${PROVIDER_NS:-infra}
PROVIDER_NAME=${PROVIDER_NAME:-ch}
ENROL_NS=${ENROL_NS:-host-agent-pki}
ISSUER=${ISSUER:-host-agent-ca}
ADMIN="--kubeconfig $LAB/kube/admin.kubeconfig"
K="kubectl --kubeconfig /etc/rancher/k3s/k3s.yaml"
# shellcheck source=host-names.sh
. "$(cd "$(dirname "$0")" && pwd)/host-names.sh"
host_names "$H"
SOCK=$SOCKDIR/signer.sock
HANDOFF=${HANDOFF:-/run/vrtg-enrol-$H}
BIN=/usr/lib/virtrigaud/vrtg-agent
log() { printf '%s [%s] %s\n' "$(date -u +%FT%T.%3NZ)" "$H" "$*"; }
step() { [ "$STEP" = all ] || [ "$STEP" = "$1" ]; }
need() { for f in "$@"; do [ -s "$HANDOFF/$f" ] || { log "missing hand-off file $HANDOFF/$f"; exit 1; }; done; }

# 1. The Host is prepared on the manager (an administrator-assigned UUID as
#    its identity anchor).
if step ctl-host; then
[ -n "$P" ] || { echo "port required" >&2; exit 2; }
if [ "$STEP" = ctl-host ] && [ -z "${NODE_IP:-}" ]; then echo "NODE_IP is required with STEP=ctl-host" >&2; exit 2; fi
nodeip=${NODE_IP:-$(ip -4 route get 1.1.1.1 | sed -n 's/.* src \([0-9.]*\).*/\1/p')}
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
log "Host created"
for _ in $(seq 1 120); do
  n=$($K -n "$PROVIDER_NS" get host "$H" -o jsonpath='{.status.agent.requestURIs}' | tr -cd ',' | wc -c)
  [ "$n" -ge 4 ] && break; sleep 0.5
done
install -d -m 0755 -o root -g root "$HANDOFF"
$K -n "$PROVIDER_NS" get host "$H" -o jsonpath='{range .status.agent.requestURIs[*]}{@}{"\n"}{end}' > "$HANDOFF/request-uris"
chmod 0644 "$HANDOFF/request-uris"
log "requestURIs published: $(wc -l < "$HANDOFF/request-uris") URIs"
fi

# 2. enroll csr as the signer's user (key created; request to stdout).
if step host-csr; then
install -d -m 0755 -o root -g root "$HANDOFF"
need request-uris
( cd /tmp && sudo -u virtrigaud-signer "$BIN" enroll csr --uris-file "$HANDOFF/request-uris" --key-file "$SG/host.key" --out - ) > "$HANDOFF/host.csr"
chmod 0644 "$HANDOFF/host.csr"
log "CSR written"
fi

# 3. The administrator submits it.
if step ctl-sign; then
need host.csr
out=$("$LAB/bin/vrtg" $ADMIN -n "$PROVIDER_NS" host enroll --host "$H" --csr "$HANDOFF/host.csr" \
  --issuer-namespace "$ENROL_NS" --issuer "ClusterIssuer/$ISSUER" --duration "$DURATION")
echo "$out"
CR=$(echo "$out" | sed -n "s|^Created CertificateRequest $ENROL_NS/\([^ ]*\) .*|\1|p")
echo "$CR" > "$HANDOFF/request-name"
log "CertificateRequest $CR created"
for _ in $(seq 1 240); do
  if "$LAB/bin/vrtg" $ADMIN -n "$PROVIDER_NS" host enroll --host "$H" --issuer-namespace "$ENROL_NS" \
      --request "$CR" --certificate-out "$HANDOFF/host-cert.pem" >/dev/null 2>"$HANDOFF/cert-out.err"; then break; fi
  sleep 0.5
done
[ -s "$HANDOFF/host-cert.pem" ] || { cat "$HANDOFF/cert-out.err"; exit 1; }
chmod 0644 "$HANDOFF/host-cert.pem"
log "pinned certificate written ($(openssl x509 -in "$HANDOFF/host-cert.pem" -noout -enddate))"
fi

# 4. The signer is (re)started so it loads the key.
if step host-install; then
need host.csr host-cert.pem request-uris
systemctl restart "$SIGNER_UNIT"
log "signer started"

# 5. enroll install as the agent's user.
( cd /tmp && sudo -u virtrigaud-agent "$BIN" enroll install --csr "$HANDOFF/host.csr" --certificate "$HANDOFF/host-cert.pem" \
    --uris-file "$HANDOFF/request-uris" --state-dir "$AG" --signer-socket "$SOCK" --signer-key-file "$SG/host.key" )
log "certificate installed"

# 6. The agent starts.
systemctl restart "$AGENT_UNIT"
log "agent started: $(systemctl show -p StatusText --value "$AGENT_UNIT")"
fi

if step ctl-wait; then
for _ in $(seq 1 200); do
  v=$($K -n "$PROVIDER_NS" get host "$H" -o jsonpath='{.status.conditions[?(@.type=="AgentAnswerVerified")].status}')
  [ "$v" = True ] && break; sleep 1
done
log "AgentEnrolled=$($K -n "$PROVIDER_NS" get host "$H" -o jsonpath='{.status.conditions[?(@.type=="AgentEnrolled")].reason}') AgentAnswerVerified=$v"
if [ "$v" = True ]; then log "PASS online enrolment: a signed host answer verified"; else
  log "FAIL online enrolment: AgentAnswerVerified=$v"; exit 1; fi
fi
