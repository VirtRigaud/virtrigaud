#!/usr/bin/env bash
# A disposable external authority log store for a development manager with
# the fencing authority (docs/fencing-authority-log.md): a single-node MinIO
# bound to 127.0.0.1 inside this test VM, one bucket with object lock and
# versioning, and a store identity limited to what the log needs (the allow
# and deny lists of "Credentials and store permissions").
#   authority-log.sh            install, start, create the bucket and the
#                               identity; print the manager's log flags
#   authority-log.sh flags      print the manager's log flags only
#
# SIDE EFFECTS: the manager writes WORM records under COMPLIANCE retention
# (at least a year and a day): nobody, the store's administrator included,
# can delete them before then. Destroying the test VM is the way out. Never
# point this at a store that holds anything else.
#
# The store is built from source here: MinIO's open-source project is
# archived and its release binaries are no longer published. The Go
# toolchain is pinned by version and checked against go.dev's published
# sha256; the MinIO server and client are pinned by module version and
# verified by the Go checksum database. The sha256 of the toolchain and of
# both built binaries are appended to $LAB/versions.txt.
# Run as root INSIDE A DISPOSABLE TEST VM only.
set -euo pipefail

what=${1:-install}
LAB=${LAB:-/root/lab}
GO_VERSION=${GO_VERSION:-1.25.5}
MINIO_VERSION=${MINIO_VERSION:-v0.0.0-20260212201848-7aac2a2c5b7c}
MC_VERSION=${MC_VERSION:-v0.0.0-20251106162529-77f82e18b540}
AUTHLOG_PORT=${AUTHLOG_PORT:-9000}
AUTHLOG_BUCKET=${AUTHLOG_BUCKET:-virtrigaud-authority-log}
AUTHLOG_USER=${AUTHLOG_USER:-virtrigaud-authority-log}
DATA=/var/lib/vrtg-lab-authlog
ETC=/etc/vrtg-lab-authlog
CREDS=$LAB/authority-log/creds
ENDPOINT=http://127.0.0.1:$AUTHLOG_PORT
log() { printf '%s [authlog] %s\n' "$(date -u +%FT%TZ)" "$*" >&2; }
record() { printf '%s  %s  %s\n' "$(sha256sum "$2" | cut -d' ' -f1)" "$1" "$2" >> "$LAB/versions.txt"; }

flags() {
  echo "--dev-authority-log-s3-bucket=$AUTHLOG_BUCKET --dev-authority-log-s3-endpoint=$ENDPOINT" \
    "--dev-authority-log-s3-path-style --dev-authority-log-credentials-dir=$CREDS"
}
[ "$what" = flags ] && { flags; exit 0; }
[ "$what" = install ] || { echo "usage: authority-log.sh [install|flags]" >&2; exit 2; }
systemd-detect-virt --vm -q || { echo "not inside a virtual machine: refused" >&2; exit 1; }

# 1. The binaries, built with a pinned toolchain from pinned module versions.
mkdir -p "$LAB/dl" "$LAB/run"
if [ ! -x /usr/local/bin/minio ] || [ ! -x /usr/local/bin/mc ]; then
  tgz=go$GO_VERSION.linux-amd64.tar.gz
  if [ ! -x "$LAB/go/bin/go" ]; then
    curl -fsSLo "$LAB/dl/$tgz" "https://go.dev/dl/$tgz"
    curl -fsSL 'https://go.dev/dl/?mode=json&include=all' | python3 -I -c '
import json, sys
want = sys.argv[1]
for r in json.load(sys.stdin):
    for f in r["files"]:
        if f["filename"] == want:
            print(f["sha256"]); sys.exit(0)
sys.exit("no published sha256 for " + want)' "$tgz" > "$LAB/dl/$tgz.sha256"
    echo "$(cat "$LAB/dl/$tgz.sha256")  $LAB/dl/$tgz" | sha256sum -c - >&2
    record "go $GO_VERSION" "$LAB/dl/$tgz"
    rm -rf "$LAB/go"; tar -C "$LAB" -xzf "$LAB/dl/$tgz"
  fi
  log "building minio $MINIO_VERSION and mc $MC_VERSION"
  for m in "github.com/minio/minio@$MINIO_VERSION" "github.com/minio/mc@$MC_VERSION"; do
    GOBIN=/usr/local/bin GOTOOLCHAIN=local CGO_ENABLED=0 GOPATH=$LAB/gopath GOCACHE=$LAB/gopath/cache GOFLAGS=-trimpath \
      "$LAB/go/bin/go" install "$m" >&2
  done
  record "minio $MINIO_VERSION (built)" /usr/local/bin/minio
  record "mc $MC_VERSION (built)" /usr/local/bin/mc
fi

# 2. The server, loopback only, its administrator credentials root-only.
install -d -m 0700 "$DATA" "$ETC"
if [ ! -s "$ETC/root.env" ]; then
  ( umask 077; printf 'MINIO_ROOT_USER=lab-admin-%s\nMINIO_ROOT_PASSWORD=%s\n' "$(openssl rand -hex 4)" "$(openssl rand -hex 24)" > "$ETC/root.env" )
fi
cat > /etc/systemd/system/vrtg-lab-authlog.service <<EOF
[Unit]
Description=Lab external authority log store (disposable MinIO, loopback only)
After=network-online.target
[Service]
EnvironmentFile=$ETC/root.env
Environment=MINIO_BROWSER=off
ExecStart=/usr/local/bin/minio server --quiet --address 127.0.0.1:$AUTHLOG_PORT $DATA
Restart=always
RestartSec=2
[Install]
WantedBy=multi-user.target
EOF
systemctl daemon-reload
systemctl enable --now vrtg-lab-authlog.service >&2
for _ in $(seq 1 60); do curl -fs "$ENDPOINT/minio/health/live" >/dev/null && break; sleep 1; done
curl -fs "$ENDPOINT/minio/health/live" >/dev/null || { echo "the store did not come up" >&2; exit 1; }

# mc reads the alias from MC_HOST_<alias>: credentials never on a command line.
# shellcheck disable=SC1091
. "$ETC/root.env"
export MC_CONFIG_DIR
MC_CONFIG_DIR=$(mktemp -d)
trap 'rm -rf -- "$MC_CONFIG_DIR"' EXIT
export MC_HOST_lab="http://$MINIO_ROOT_USER:$MINIO_ROOT_PASSWORD@127.0.0.1:$AUTHLOG_PORT"

# 3. The bucket: object lock (which enables versioning) and no default
#    retention (the manager sets COMPLIANCE on every write).
if ! mc stat "lab/$AUTHLOG_BUCKET" >/dev/null 2>&1; then
  mc mb --with-lock "lab/$AUTHLOG_BUCKET" >&2
fi
mc version enable "lab/$AUTHLOG_BUCKET" >&2
mc version info "lab/$AUTHLOG_BUCKET" >&2

# 4. The manager's store identity: the log's allow list, every delete and
#    every bucket configuration change denied.
cat > "$LAB/run/authority-log-policy.json" <<EOF
{
  "Version": "2012-10-17",
  "Statement": [
    {"Effect": "Allow",
     "Action": ["s3:PutObject", "s3:GetObject", "s3:GetObjectVersion", "s3:GetObjectRetention", "s3:PutObjectRetention"],
     "Resource": ["arn:aws:s3:::$AUTHLOG_BUCKET/*"]},
    {"Effect": "Allow",
     "Action": ["s3:ListBucket", "s3:ListBucketVersions", "s3:GetBucketObjectLockConfiguration", "s3:GetBucketVersioning",
                "s3:GetLifecycleConfiguration", "s3:GetBucketLocation"],
     "Resource": ["arn:aws:s3:::$AUTHLOG_BUCKET"]},
    {"Effect": "Deny",
     "Action": ["s3:DeleteObject", "s3:DeleteObjectVersion", "s3:BypassGovernanceRetention", "s3:PutBucketVersioning",
                "s3:PutLifecycleConfiguration", "s3:PutBucketObjectLockConfiguration", "s3:PutBucketPolicy",
                "s3:DeleteBucketPolicy", "s3:DeleteBucket"],
     "Resource": ["arn:aws:s3:::$AUTHLOG_BUCKET", "arn:aws:s3:::$AUTHLOG_BUCKET/*"]}
  ]
}
EOF
mc admin policy create lab virtrigaud-authority-log "$LAB/run/authority-log-policy.json" >&2
install -d -m 0700 "$LAB/authority-log" "$CREDS"
if [ ! -s "$CREDS/secretAccessKey" ]; then
  ( umask 077; printf '%s' "$AUTHLOG_USER" > "$CREDS/accessKeyID"; openssl rand -hex 24 | tr -d '\n' > "$CREDS/secretAccessKey" )
fi
chmod 0400 "$CREDS/accessKeyID" "$CREDS/secretAccessKey"
# mc takes the identity's secret as an argument (visible in this VM's
# process list for the call's duration; a disposable test VM only).
mc admin user add lab "$AUTHLOG_USER" "$(cat "$CREDS/secretAccessKey")" >&2
mc admin policy attach lab virtrigaud-authority-log --user "$AUTHLOG_USER" >&2 2>&1 || true
mc admin user info lab "$AUTHLOG_USER" >&2
log "store at $ENDPOINT, bucket $AUTHLOG_BUCKET (object lock, versioning), identity $AUTHLOG_USER"
flags
