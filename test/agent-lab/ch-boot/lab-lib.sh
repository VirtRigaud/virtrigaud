# Shared helpers of the ch-boot lab scripts (sourced, not run). Test tooling
# only, for a disposable test VM.

# cached_sha256 FILE prints FILE's sha256. It is kept in FILE.sha256 (the
# format sha256sum writes) and reused while that file is newer than FILE and
# names the same size, so the lab does not rehash a multi-GiB image at every
# phase. lab-image.sh writes the same file.
cached_sha256() {
  local f=$1 c=$1.sha256 size sum
  size=$(stat -c %s "$f")
  if [ -f "$c" ] && [ "$c" -nt "$f" ] && [ "$(awk 'NR == 2 && $1 == "size" {print $2}' "$c")" = "$size" ]; then
    awk 'NR == 1 {print $1}' "$c"
    return
  fi
  sum=$(sha256sum "$f" | cut -d' ' -f1)
  printf '%s  %s\nsize %s\n' "$sum" "$(basename "$f")" "$size" > "$c"
  echo "$sum"
}

# serial_file VM_UID is the VM's serial output in the agent's runtime
# directory.
serial_file() { echo "${RT:-/run/virtrigaud-agent/ch}/$1/serial.log"; }

# wait_marker VM_UID PATTERN TIMEOUT [INTERVAL] polls the VM's serial output
# for PATTERN (a fixed string) every INTERVAL seconds (default 0.25) and
# prints the first matching line. It returns 1 after TIMEOUT seconds.
wait_marker() {
  local f end line
  f=$(serial_file "$1")
  end=$(($(date +%s) + $3))
  while [ "$(date +%s)" -lt "$end" ]; do
    if [ -f "$f" ] && line=$(grep -a -m1 -F -- "$2" "$f" 2>/dev/null); then
      printf '%s\n' "$line"
      return 0
    fi
    sleep "${4:-0.25}"
  done
  return 1
}

# pin_ref HOST applies the VMPlacementPolicy pin-HOST, whose hard constraint
# admits HOST only, in PROVIDER_NS (default infra) through $K, and prints the
# VirtualMachine spec line that references it (two-space indent). It prints
# nothing for an empty HOST: the scheduler then chooses. It fails when the
# policy cannot be applied; callers check its status.
pin_ref() {
  [ -n "$1" ] || return 0
  $K apply -f - >/dev/null <<EOF || { echo "cannot apply VMPlacementPolicy pin-$1" >&2; return 1; }
apiVersion: infra.virtrigaud.io/v1beta1
kind: VMPlacementPolicy
metadata: {name: pin-$1, namespace: ${PROVIDER_NS:-infra}}
spec:
  hard:
    hosts: ["$1"]
EOF
  printf '  placementRef: {name: pin-%s}\n' "$1"
}
