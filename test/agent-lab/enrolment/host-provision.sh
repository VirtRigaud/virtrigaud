#!/usr/bin/env bash
# Provisions one per-host agent instance on this (disposable) machine, from
# the repository's packaged units (packaging/systemd), unchanged except for
# the per-instance places, without enrolling it:
#   host-provision.sh HOST PORT
# Several instances can share one test VM: each gets its own state, signer
# key directory, signer socket directory, listen port and pair of units
# (vrtg-agent-signer-HOST.service, vrtg-agent-HOST.service), generated from
# the packaged units with the documented flags naming those places. The
# development fake executor is used. The signer is NOT started: per the
# enrolment steps it is (re)started once `enroll csr` made the host key.
# BUNDLE=yes: the host was installed from a host bundle
# (packaging/host-bundle/README). Nothing is installed: the packaged units and
# directories are used as they are, and only the trust configuration and the
# provisioning marker are written.
# Run as root inside a disposable test VM only.
set -euo pipefail

H=${1:?host}; P=${2:?port}
LAB=${LAB:-/root/lab}
TRUST_DOMAIN=${TRUST_DOMAIN:-enrol.test}
PROVIDER_NS=${PROVIDER_NS:-infra}
PROVIDER_NAME=${PROVIDER_NAME:-ch}
PKG=${PKG:-$LAB/repo/packaging/systemd}
TRUST=/usr/share/virtrigaud/trust
BIN=/usr/lib/virtrigaud/vrtg-agent

# shellcheck source=host-names.sh
. "$(cd "$(dirname "$0")" && pwd)/host-names.sh"
host_names "$H"
BUNDLE=${BUNDLE:-no}

# Packaged sysusers/tmpfiles fragments and the setup unit that applies them
# (the agent and signer units want it), binary, shared trust configuration.
if [ "$BUNDLE" = yes ]; then
  [ -x "$BIN" ] || { echo "$BIN is missing: install the host bundle first" >&2; exit 1; }
else
  install -D -m 0644 "$PKG/virtrigaud-agent.sysusers.conf" /usr/lib/sysusers.d/virtrigaud-agent.conf
  install -D -m 0644 "$PKG/virtrigaud-agent.tmpfiles.conf" /usr/lib/tmpfiles.d/virtrigaud-agent.conf
  install -m 0644 "$PKG/vrtg-agent-setup.service" /etc/systemd/system/vrtg-agent-setup.service
fi
systemctl daemon-reload
systemctl start vrtg-agent-setup.service
id virtrigaud-agent >/dev/null && id virtrigaud-signer >/dev/null
[ "$BUNDLE" = yes ] || install -D -m 0755 -o root -g root "$LAB/bin/vrtg-agent" "$BIN"
# TRUST_DIR: a host on another machine than the cluster gets the shared trust
# configuration made there (host-ca.pem, provider-ca.pem, grant-anchors.pem,
# provider-sans; see trust-bundle.sh) instead of deriving it here, and never
# the operation signer key: a directory that holds one is refused.
if [ -n "${TRUST_DIR:-}" ]; then
  [ ! -e "$TRUST_DIR/signer.pem" ] || { echo "$TRUST_DIR holds signer.pem: refused" >&2; exit 1; }
  [ ! -e "$LAB/pki/signer.pem" ] || { echo "$LAB/pki/signer.pem exists on a host given TRUST_DIR: refused" >&2; exit 1; }
  install -d -m 0755 -o root -g root "$TRUST"
  for f in host-ca.pem provider-ca.pem grant-anchors.pem provider-sans; do
    [ -s "$TRUST_DIR/$f" ] || { echo "$TRUST_DIR/$f is missing" >&2; exit 1; }
    install -m 0644 -o root -g root "$TRUST_DIR/$f" "$TRUST/$f"
  done
  # Optional (fencing mode): the clock-floor reset pins.
  for f in reset-pins time-pins; do
    if [ -s "$TRUST_DIR/$f" ]; then install -m 0644 -o root -g root "$TRUST_DIR/$f" "$TRUST/$f"; else rm -f "$TRUST/$f"; fi
  done
  echo "trust configuration installed from $TRUST_DIR"
elif [ ! -f "$TRUST/provider-sans" ]; then
  install -d -m 0755 -o root -g root "$TRUST"
  install -m 0644 -o root -g root "$LAB/pki/subca.crt" "$TRUST/host-ca.pem"
  install -m 0644 -o root -g root "$LAB/pki/provider-ca.crt" "$TRUST/provider-ca.pem"
  "$LAB/bin/enrol-lab" anchor -signer-key "$LAB/pki/signer.pem" > "$LAB/run/grant-anchors.pem"
  install -m 0644 -o root -g root "$LAB/run/grant-anchors.pem" "$TRUST/grant-anchors.pem"
  echo "spiffe://$TRUST_DOMAIN/virtrigaud/provider/$PROVIDER_NS/$PROVIDER_NAME" > "$LAB/run/provider-sans"
  install -m 0644 -o root -g root "$LAB/run/provider-sans" "$TRUST/provider-sans"
fi

# Directories (the packaged tmpfiles layout, per instance; the bundle's own
# fragment made them already).
if [ "$BUNDLE" != yes ]; then
  install -d -m 0700 -o virtrigaud-agent -g virtrigaud-agent "$AG" "$AG/pki"
  install -d -m 0700 -o virtrigaud-signer -g virtrigaud-signer "$SG"
  install -d -m 2750 -o virtrigaud-signer -g virtrigaud-agent "$SOCKDIR"
  # The signer socket directory is on /run: recreate it at every boot (a
  # test VM that is power-cycled keeps its instance).
  echo "d $SOCKDIR 2750 virtrigaud-signer virtrigaud-agent -" > "/etc/tmpfiles.d/vrtg-signer-$H.conf"
fi
# Provisioning marker: the host's URI identity.
echo "spiffe://$TRUST_DOMAIN/virtrigaud/host/$PROVIDER_NS/$H" > "$AG/host-id.tmp"
install -m 0600 -o virtrigaud-agent -g virtrigaud-agent "$AG/host-id.tmp" "$AG/host-id"
rm -f "$AG/host-id.tmp"

if [ "$BUNDLE" = yes ]; then
  echo "provisioned $H on the bundle's units (host-runtime.sh writes the agent's drop-in for :$P)"
  exit 0
fi

# Units: the packaged ones, with the instance's places as flags.
sed -e "s|^ExecStart=$BIN signer$|ExecStart=$BIN signer --socket $SOCKDIR/signer.sock --key-file $SG/host.key|" \
    -e "s|^ReadWritePaths=/var/lib/virtrigaud-signer /run/virtrigaud-signer$|ReadWritePaths=$SG $SOCKDIR|" \
    "$PKG/vrtg-agent-signer.service" > "/etc/systemd/system/vrtg-agent-signer-$H.service"
sed -e "s|^ExecStart=$BIN run$|ExecStart=$BIN run --state-dir $AG --listen-address :$P --signer-socket $SOCKDIR/signer.sock --signer-key-file $SG/host.key --executor fake|" \
    -e "s|vrtg-agent-signer.service|vrtg-agent-signer-$H.service|g" \
    -e "s|^StateDirectory=virtrigaud-agent$|StateDirectory=vrtg-agent-$H|" \
    "$PKG/vrtg-agent.service" > "/etc/systemd/system/vrtg-agent-$H.service"
grep -q -- "--key-file $SG/host.key" "/etc/systemd/system/vrtg-agent-signer-$H.service"
grep -q "^ReadWritePaths=$SG $SOCKDIR$" "/etc/systemd/system/vrtg-agent-signer-$H.service"
grep -q -- "--state-dir $AG" "/etc/systemd/system/vrtg-agent-$H.service"
systemctl daemon-reload
echo "provisioned $H on :$P"
