#!/usr/bin/env bash
# Writes the shared trust configuration of the per-host agents into a
# directory, for a host on another machine than the cluster:
#   trust-bundle.sh OUT_DIR
# OUT_DIR gets host-ca.pem (the host-agent sub-CA), provider-ca.pem (the
# Provider identity CA), grant-anchors.pem (the operation signer's public
# anchors, derived from the signer key here), provider-sans and, on a
# fencing install, reset-pins and time-pins: the files
# host-provision.sh installs in /usr/share/virtrigaud/trust. The signer key
# itself never leaves this machine; the script fails if it would. Copy
# OUT_DIR to the host and run host-provision.sh (or host-runtime.sh) there
# with TRUST_DIR naming it.
# Run as root inside a disposable test VM only, after pki.sh.
set -euo pipefail

OUT=${1:?output directory}
LAB=${LAB:-/root/lab}
TRUST_DOMAIN=${TRUST_DOMAIN:-enrol.test}
PROVIDER_NS=${PROVIDER_NS:-infra}
PROVIDER_NAME=${PROVIDER_NAME:-ch}

install -d -m 0755 "$OUT"
install -m 0644 "$LAB/pki/subca.crt" "$OUT/host-ca.pem"
install -m 0644 "$LAB/pki/provider-ca.crt" "$OUT/provider-ca.pem"
# Under custody (install-virtrigaud.sh CUSTODY=yes) the grant anchor is the
# custody anchor's certificate; otherwise the development signer's.
if [ -s "$LAB/authority-anchor/anchor.crt" ]; then
  install -m 0644 "$LAB/authority-anchor/anchor.crt" "$OUT/grant-anchors.pem"
else
  "$LAB/bin/enrol-lab" anchor -signer-key "$LAB/pki/signer.pem" > "$OUT/grant-anchors.pem"
fi
chmod 0644 "$OUT/grant-anchors.pem"
echo "spiffe://$TRUST_DOMAIN/virtrigaud/provider/$PROVIDER_NS/$PROVIDER_NAME" > "$OUT/provider-sans"
chmod 0644 "$OUT/provider-sans"
# A fencing install (install-virtrigaud.sh FENCING=yes) adds the public pins
# of its clock-floor reset custody: reset-pins and time-pins, which a
# fencing-mode enrolment takes when it starts.
for f in reset-pins time-pins; do
  [ ! -s "$LAB/clock/$f" ] || install -m 0644 "$LAB/clock/$f" "$OUT/$f"
done
# Nothing private: certificates, public anchors and a name only.
if grep -lq 'PRIVATE KEY\|DEV INSTALL ID\|RESET ISSUER KEY' "$OUT"/*; then
  echo "a private key or the install id reached $OUT" >&2; exit 1
fi
ls -l "$OUT"
