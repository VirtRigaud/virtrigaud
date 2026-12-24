#!/usr/bin/env bash
# Declares the host's components the way the manager's host readiness
# requires (docs/per-host-agent-development.md#component-manifests and
# docs/host-inventory-manager.md), and gives the manager an allow-list of
# exactly what is installed:
#   components.sh HOST
# - a manifest per component in /etc/virtrigaud/host-components.d/, with the
#   digests of the files host-runtime.sh installed, at the paths the launcher
#   and the units run them from. An earlier version of this script put copies
#   in directory system extensions; they are removed;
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
# On a host installed from a host bundle (BUNDLE=yes for the scripts before
# this one) the manifests are the bundle's and the allow-list is the one
# hack/verify-host-bundle.sh --allow-list prints: use PART=manager with
# ALLOW_LISTS naming it.
#
# ACCEPTED_ORIGINS sets the manager's --host-inventory-accepted-origins (for
# example read-only, which a host of this script's PART=host or all, whose
# manifests are in /etc, does not pass). Unset, the manager's flag is kept.
# Run as root INSIDE A DISPOSABLE TEST VM only, after host-runtime.sh and the
# enrolment.
set -euo pipefail

H=${1:?host}
LAB=${LAB:-/root/lab}
PROVIDER_NS=${PROVIDER_NS:-infra}
PART=${PART:-all}
K="kubectl --kubeconfig ${LAB_KUBECONFIG:-/etc/rancher/k3s/k3s.yaml}"
RT=/usr/lib/virtrigaud/runtimes/cloud-hypervisor
MAN=/etc/virtrigaud/host-components.d
# Must match host-runtime.sh and profile.CloudHypervisorVersion.
CH_VERSION=55.0
DEV_VERSION=${DEV_VERSION:-0.4.2}
log() { printf '%s %s\n' "$(date -u +%FT%TZ)" "$*"; }
digest() { echo "sha256:$(sha256sum "$1" | cut -d' ' -f1)"; }
CH_BIN=$RT/$CH_VERSION/cloud-hypervisor
CH_FW=$RT/firmware/ch-13b4963ec4/CLOUDHV.fd
AL=$LAB/run/component-allow-list.json
mkdir -p "$LAB/run"
# shellcheck source=../enrolment/host-names.sh
. "$(cd "$(dirname "$0")" && pwd)/../enrolment/host-names.sh"
host_names "$H"
case "$PART" in all|host|manager) ;; *) echo "PART must be all, host or manager" >&2; exit 2 ;; esac
# On a host installed from a bundle the manifests are the bundle's: this script
# writes none, and only the manager part, with the allow-list the verifier
# printed, is allowed.
if [ "${BUNDLE:-no}" = yes ]; then
  [ "$PART" = manager ] || { echo "BUNDLE=yes needs PART=manager" >&2; exit 2; }
  [ -n "${ALLOW_LISTS:-}" ] || { echo "BUNDLE=yes needs ALLOW_LISTS (the allow-list hack/verify-host-bundle.sh --allow-list printed)" >&2; exit 2; }
fi
case "${ACCEPTED_ORIGINS:-}" in
  ''|read-only|writable|read-only,writable|writable,read-only) ;;
  *) echo "ACCEPTED_ORIGINS must be read-only, writable or both, comma separated" >&2; exit 2 ;;
esac

if [ "$PART" != manager ]; then

# 1. The extensions of an earlier version of this script hid the installed
#    files under copies of them. Every step runs every time, so a run after an
#    interrupted one completes it: refresh merges what other extensions there
#    are again. Both commands succeed when there is nothing to do, so a failure
#    is a real one and ends the script.
systemd-sysext unmerge
rm -rf /var/lib/extensions/cloud-hypervisor /var/lib/extensions/virtrigaud-helper /var/lib/extensions/virtrigaud-launcher
systemd-sysext refresh
# A helper refuses the launcher once its own binary changed on disk. Stop the
# helpers: their sockets start them again at the next request.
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
CH=$(digest "$CH_BIN"); FW=$(digest "$CH_FW")
HLP=$(digest /usr/lib/virtrigaud/vrtg-helper); LCH=$(digest /usr/lib/virtrigaud/vrtg-launcher)
AGT=$(digest /usr/lib/virtrigaud/vrtg-agent)
cat > "$MAN/cloud-hypervisor.json" <<EOF
{"schemaVersion": 1, "component": "cloud-hypervisor", "version": "$CH_VERSION", "source": "package", "files": {"cloud-hypervisor": "$CH", "CLOUDHV.fd": "$FW"}}
EOF
cat > "$MAN/virtrigaud-helper.json" <<EOF
{"schemaVersion": 1, "component": "virtrigaud-helper", "version": "$DEV_VERSION", "source": "package", "files": {"vrtg-helper": "$HLP"}}
EOF
cat > "$MAN/virtrigaud-launcher.json" <<EOF
{"schemaVersion": 1, "component": "virtrigaud-launcher", "version": "$DEV_VERSION", "source": "package", "files": {"vrtg-launcher": "$LCH"}}
EOF
cat > "$MAN/virtrigaud-agent.json" <<EOF
{"schemaVersion": 1, "component": "virtrigaud-agent", "version": "$AGENT_VERSION", "source": "package", "files": {"vrtg-agent": "$AGT"}}
EOF
chmod 0644 "$MAN"/*.json

# 3. The allow-list (pinned in the manager's flags below).
cat > "$AL" <<EOF
{
  "version": 1,
  "required": ["cloud-hypervisor", "virtrigaud-agent", "virtrigaud-helper", "virtrigaud-launcher"],
  "components": [
    {"name": "cloud-hypervisor", "version": "$CH_VERSION", "alternatives": [{"artifactDigest": "none", "files": [{"name": "cloud-hypervisor", "digest": "$CH"}, {"name": "CLOUDHV.fd", "digest": "$FW"}]}]},
    {"name": "virtrigaud-helper", "version": "$DEV_VERSION", "alternatives": [{"artifactDigest": "none", "files": [{"name": "vrtg-helper", "digest": "$HLP"}]}]},
    {"name": "virtrigaud-launcher", "version": "$DEV_VERSION", "alternatives": [{"artifactDigest": "none", "files": [{"name": "vrtg-launcher", "digest": "$LCH"}]}]},
    {"name": "virtrigaud-agent", "version": "$AGENT_VERSION", "alternatives": [{"artifactDigest": "none", "files": [{"name": "vrtg-agent", "digest": "$AGT"}]}]}
  ]
}
EOF
chmod 0644 "$AL"
if [ "$PART" = host ]; then
  # A new collection, with the helpers' new answer.
  systemctl restart "$AGENT_UNIT"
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
  if [ -n "${ACCEPTED_ORIGINS:-}" ]; then
    sed -i -e 's| --host-inventory-accepted-origins=[^ ]*||' "$U"
    sed -i -e "s|^\(ExecStart=[^ ]*/manager\) |\1 --host-inventory-accepted-origins=$ACCEPTED_ORIGINS |" "$U"
    grep -q -- "--host-inventory-accepted-origins=$ACCEPTED_ORIGINS " "$U"
  fi
done
systemctl daemon-reload
# shellcheck disable=SC2086
systemctl restart $units
# A new collection, with the helpers' new answer.
[ "$PART" = manager ] || systemctl restart "$AGENT_UNIT"
SINCE=$(date +%s)
log "components declared; allow-list sha256 $PIN"

# judged HOST: ComponentsReady is True with this allow-list ($PIN), on an
# inventory the agent collected after the restarts above ($SINCE). A re-run with
# the same files has the same pin, and the condition of before the restarts
# stays until the next heartbeat. All the fields come from one read of the
# Host, and the manager writes them together. observedTime is the manager's
# clock, this machine's, when it verified the answer; the collection ended
# snapshotAgeSeconds before the answer was made. The manager gives the call 30 s
# and both numbers are cut to whole seconds, hence the 32.
# STATE says what the Host has.
judged() {
  local status observed age message collected
  STATE="the Host cannot be read"
  IFS='|' read -r status observed age message < <($K -n "$PROVIDER_NS" get host "$1" \
    -o jsonpath='{.status.conditions[?(@.type=="ComponentsReady")].status}|{.status.agentInventory.observedTime}|{.status.agentInventory.snapshotAgeSeconds}|{.status.conditions[?(@.type=="ComponentsReady")].message}{"\n"}') || return 1
  STATE="ComponentsReady=${status:-unset}, inventory verified ${observed:-never}, ${age:-0} s old then: $message"
  [ "$status" = True ] && [ -n "$observed" ] || return 1
  case "$message" in *"allow-list sha256 $PIN"*) ;; *) return 1 ;; esac
  collected=$(( $(date -d "$observed" +%s) - ${age:-0} )) || return 1
  [ "$collected" -ge $((SINCE + 32)) ]
}

hosts=$H
[ "$PART" = manager ] && hosts="$*"
rc=0
for h in $hosts; do
  ok=
  for _ in $(seq 1 60); do
    if judged "$h"; then ok=yes; break; fi
    sleep 5
  done
  if [ -n "$ok" ]; then
    log "$h $STATE"
  else
    log "$h: not ready within 5 minutes with the allow-list $PIN and an inventory collected after $(date -u -d "@$SINCE" +%FT%TZ); last seen: $STATE" >&2
    rc=1
  fi
done
exit $rc
