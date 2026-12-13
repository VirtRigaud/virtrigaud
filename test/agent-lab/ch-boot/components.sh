#!/usr/bin/env bash
# Declares the host's components the way the manager's host readiness
# requires (docs/per-host-agent-development.md#component-manifests and
# docs/host-inventory-manager.md), and gives the manager an allow-list of
# exactly what is installed:
#   components.sh HOST
# - Cloud Hypervisor (the pinned static binary and ch-remote), the host
#   helper and the launcher are delivered as directory system extensions
#   under /var/lib/extensions, each with an extension-release file that
#   carries its version, and merged (systemd-sysext merge);
# - a manifest per component in /etc/virtrigaud/host-components.d/;
# - an allow-list of their versions and file digests, pinned by its SHA-256
#   in the manager's flags; the manager and the agent are restarted.
#
# PART splits the script for a host on another machine than the manager
# (default all: both parts on one machine, as before):
#   PART=host components.sh HOST        on the host: steps 1 and 2, the
#        allow-list written to $LAB/run/component-allow-list.json (copy it to
#        the manager's machine), the agent restarted. The agent's version is
#        AGENT_VERSION, or read from the Host through LAB_KUBECONFIG.
#   PART=manager components.sh HOST...  on the manager's machine: the
#        allow-list(s) named by ALLOW_LISTS (default
#        $LAB/run/component-allow-list.json; several hosts' lists must be
#        identical, the hosts running the same build) pinned in the manager's
#        flags, the manager restarted, ComponentsReady awaited on each HOST.
# Run as root INSIDE A DISPOSABLE TEST VM only, after host-runtime.sh and the
# enrolment.
set -euo pipefail

H=${1:?host}
LAB=${LAB:-/root/lab}
PROVIDER_NS=${PROVIDER_NS:-infra}
PART=${PART:-all}
K="kubectl --kubeconfig ${LAB_KUBECONFIG:-/etc/rancher/k3s/k3s.yaml}"
EXT=/var/lib/extensions
MAN=/etc/virtrigaud/host-components.d
# Must match host-runtime.sh and profile.CloudHypervisorVersion.
CH_VERSION=55.0
DEV_VERSION=${DEV_VERSION:-0.4.2}
log() { printf '%s %s\n' "$(date -u +%FT%TZ)" "$*"; }
digest() { echo "sha256:$(sha256sum "$1" | cut -d' ' -f1)"; }
AL=$LAB/run/component-allow-list.json
mkdir -p "$LAB/run"
case "$PART" in all|host|manager) ;; *) echo "PART must be all, host or manager" >&2; exit 2 ;; esac

if [ "$PART" != manager ]; then

# 1. Directory extensions. A merged extension makes /usr read-only: unmerge
#    first, so that a re-run can change them.
systemd-sysext unmerge >/dev/null 2>&1 || true
mkext() { # name version file:dest...
  local name=$1 version=$2 d=$EXT/$1; shift 2
  rm -rf "$d"
  install -d -m 0755 "$d/usr/lib/extension-release.d"
  printf 'ID=_any\nSYSEXT_VERSION_ID=%s\n' "$version" > "$d/usr/lib/extension-release.d/extension-release.$name"
  for fd in "$@"; do
    install -D -m 0755 -o root -g root "${fd%%:*}" "$d/${fd#*:}"
  done
}
install -d -m 0755 "$EXT"
mkext cloud-hypervisor "$CH_VERSION" "$LAB/dl/cloud-hypervisor-static:usr/bin/cloud-hypervisor" "$LAB/dl/ch-remote-static:usr/bin/ch-remote"
mkext virtrigaud-helper "$DEV_VERSION" "/usr/lib/virtrigaud/vrtg-helper:usr/lib/virtrigaud/vrtg-helper"
mkext virtrigaud-launcher "$DEV_VERSION" "/usr/lib/virtrigaud/vrtg-launcher:usr/lib/virtrigaud/vrtg-launcher"
systemd-sysext merge
systemd-sysext status --no-pager || true
# The helpers verified their own binary and the launcher at start; the merge
# put other files (the same content, other inodes) at those paths, and a
# helper refuses to spawn once its binary changed on disk. Stop them: their
# sockets start them again, on the merged files, at the next request.
systemctl stop vrtg-helper-scope.service vrtg-helper-vmm.service vrtg-helper-fs.service

# 2. Manifests.
install -d -m 0755 "$MAN"
# The agent's version as it reports it (its own build version).
# (The inventory arrives with the agent's first attested answer after the
# enrolment: wait for it, up to two minutes.)
for _ in $(seq 1 60); do
  [ -n "${AGENT_VERSION:-}" ] && break
  AGENT_VERSION=$($K -n "$PROVIDER_NS" get host "$H" -o jsonpath='{.status.agentInventory.components[?(@.name=="virtrigaud-agent")].observedVersion}')
  [ -n "$AGENT_VERSION" ] || sleep 2
done
[ -n "$AGENT_VERSION" ] || { echo "the Host reports no agent version" >&2; exit 1; }
CH=$(digest /usr/bin/cloud-hypervisor); CHR=$(digest /usr/bin/ch-remote)
HLP=$(digest /usr/lib/virtrigaud/vrtg-helper); LCH=$(digest /usr/lib/virtrigaud/vrtg-launcher)
AGT=$(digest /usr/lib/virtrigaud/vrtg-agent)
cat > "$MAN/cloud-hypervisor.json" <<EOF
{"schemaVersion": 1, "component": "cloud-hypervisor", "version": "$CH_VERSION", "source": "sysext", "artifact": {"name": "cloud-hypervisor"}, "files": {"cloud-hypervisor": "$CH", "ch-remote": "$CHR"}}
EOF
cat > "$MAN/virtrigaud-helper.json" <<EOF
{"schemaVersion": 1, "component": "virtrigaud-helper", "version": "$DEV_VERSION", "source": "sysext", "artifact": {"name": "virtrigaud-helper"}, "files": {"vrtg-helper": "$HLP"}}
EOF
cat > "$MAN/virtrigaud-launcher.json" <<EOF
{"schemaVersion": 1, "component": "virtrigaud-launcher", "version": "$DEV_VERSION", "source": "sysext", "artifact": {"name": "virtrigaud-launcher"}, "files": {"vrtg-launcher": "$LCH"}}
EOF
cat > "$MAN/virtrigaud-agent.json" <<EOF
{"schemaVersion": 1, "component": "virtrigaud-agent", "version": "$AGENT_VERSION", "source": "package", "files": {"vrtg-agent": "$AGT"}}
EOF
chmod 0644 "$MAN"/*.json

# 3. The allow-list (pinned in the manager's flags below).
cat > "$AL" <<EOF
{
  "version": 1,
  "required": ["cloud-hypervisor", "virtrigaud-agent"],
  "components": [
    {"name": "cloud-hypervisor", "version": "$CH_VERSION", "alternatives": [{"artifactDigest": "none", "files": [{"name": "cloud-hypervisor", "digest": "$CH"}, {"name": "ch-remote", "digest": "$CHR"}]}]},
    {"name": "virtrigaud-helper", "version": "$DEV_VERSION", "alternatives": [{"artifactDigest": "none", "files": [{"name": "vrtg-helper", "digest": "$HLP"}]}]},
    {"name": "virtrigaud-launcher", "version": "$DEV_VERSION", "alternatives": [{"artifactDigest": "none", "files": [{"name": "vrtg-launcher", "digest": "$LCH"}]}]},
    {"name": "virtrigaud-agent", "version": "$AGENT_VERSION", "alternatives": [{"artifactDigest": "none", "files": [{"name": "vrtg-agent", "digest": "$AGT"}]}]}
  ]
}
EOF
chmod 0644 "$AL"
if [ "$PART" = host ]; then
  # The agent's namespace was made before the merge: restart it to see /usr.
  systemctl restart "vrtg-agent-$H"
  log "host part done for $H; allow-list $AL sha256 $(sha256sum "$AL" | cut -d' ' -f1)"
  exit 0
fi
fi

if [ "$PART" = manager ]; then
  first=
  for f in ${ALLOW_LISTS:-$AL}; do
    [ -s "$f" ] || { echo "allow-list $f is missing" >&2; exit 1; }
    if [ -z "$first" ]; then first=$f; elif ! cmp -s "$first" "$f"; then
      echo "allow-lists $first and $f differ: the hosts run different builds" >&2; exit 1; fi
  done
  [ "$first" = "$AL" ] || install -m 0644 "$first" "$AL"
fi
PIN=$(sha256sum "$AL" | cut -d' ' -f1)
# Every manager replica (install-virtrigaud.sh lists their units).
units=$(cat "$LAB/run/manager-units" 2>/dev/null || echo virtrigaud-manager)
for u in $units; do
  U=/etc/systemd/system/$u.service
  sed -i -e 's| --component-allow-list-file=[^ ]*||; s| --component-allow-list-sha256=[^ ]*||' "$U"
  sed -i -e "s|^\(ExecStart=[^ ]*/manager\) |\1 --component-allow-list-file=$AL --component-allow-list-sha256=$PIN |" "$U"
  grep -q -- "--component-allow-list-sha256=$PIN" "$U"
done
systemctl daemon-reload
# shellcheck disable=SC2086
systemctl restart $units
# The agent's namespace was made before the merge: restart it to see /usr.
[ "$PART" = manager ] || systemctl restart "vrtg-agent-$H"
log "components declared; allow-list sha256 $PIN"
hosts=$H
[ "$PART" = manager ] && hosts="$*"
rc=0
for h in $hosts; do
  for _ in $(seq 1 60); do
    r=$($K -n "$PROVIDER_NS" get host "$h" -o jsonpath='{.status.conditions[?(@.type=="ComponentsReady")].status}')
    [ "$r" = True ] && break; sleep 5
  done
  log "$h ComponentsReady=$r: $($K -n "$PROVIDER_NS" get host "$h" -o jsonpath='{.status.conditions[?(@.type=="ComponentsReady")].message}')"
  [ "$r" = True ] || rc=1
done
exit $rc
