#!/usr/bin/env bash
# Peanut Home Server - installer for any stock Ubuntu server (22.04+).
# Idempotent: re-run upgrades the binary, never touches the store.
set -euo pipefail

BIN_DIR=/opt/peanut
CONF_DIR=/etc/peanut
DATA_DIR=/var/lib/peanut
USER=peanut
SRC_DIR="$(cd "$(dirname "$0")" && pwd)"

log() { echo "[peanut-install] $*"; }

[ "$(id -u)" = 0 ] || { echo "run as root (sudo)"; exit 1; }

log "user/group"
id -u $USER &>/dev/null || useradd --system --home "$DATA_DIR" --shell /usr/sbin/nologin $USER

log "binary"
if [ -f "$SRC_DIR/peanutd" ]; then
  install -m 0755 -o root -g root "$SRC_DIR/peanutd" "$BIN_DIR/peanutd"
  install -m 0755 -o root -g root "$SRC_DIR/peanut"   "$BIN_DIR/peanut"
elif [ -d "$SRC_DIR/bin" ]; then
  install -m 0755 "$SRC_DIR/bin/peanutd" "$BIN_DIR/peanutd"
  install -m 0755 "$SRC_DIR/bin/peanut"  "$BIN_DIR/peanut"
else
  log "building from source (needs go)"
  (cd "$SRC_DIR" && go build -o "$BIN_DIR/peanutd" ./cmd/peanutd && go build -o "$BIN_DIR/peanut" ./cmd/peanut)
fi
chown root:root "$BIN_DIR/peanutd" "$BIN_DIR/peanut"

log "config"
mkdir -p "$CONF_DIR" "$DATA_DIR"
if [ ! -f "$CONF_DIR/peanut.toml" ]; then
  cat > "$CONF_DIR/peanut.toml" <<EOF
# Peanut Home Server configuration
listen = ":9465"
data_dir = "$DATA_DIR"
hostname = "$(hostname)"
tls = true
high_water_mark = 0.9
EOF
  log "wrote $CONF_DIR/peanut.toml"
else
  log "kept existing $CONF_DIR/peanut.toml"
fi

log "storage pool"
# ZFS recommended (checksums + snapshots); LVM/fallback = plain dir.
# The engine only needs the mounted POSIX dir under DATA_DIR.
if zfs list -H -o name 2>/dev/null | grep -q '^rpool/peanut$'; then
  log "using existing zfs dataset rpool/peanut"
elif command -v zfs &>/dev/null; then
  if zfs create -o quota=0 rpool/peanut 2>/dev/null; then
    log "created zfs dataset rpool/peanut (set quota: zfs set quota=2T rpool/peanut)"
    # mount it under DATA_DIR if not already
    zfs mount rpool/peanut 2>/dev/null || true
  fi
else
  log "no zfs on this box - using plain directory $DATA_DIR (LVM/md underneath optional)"
fi
mkdir -p "$DATA_DIR/store" "$DATA_DIR/work" "$CONF_DIR/certs"
chown -R $USER:$USER "$DATA_DIR"
install -m 0640 -o root -g $USER /dev/null "$CONF_DIR/certs/.keep" 2>/dev/null || true
chmod 0750 "$CONF_DIR/certs"; chown root:$USER "$CONF_DIR/certs"

log "systemd"
install -m 0644 "$SRC_DIR/peanutd.service" /etc/systemd/system/peanutd.service
install -m 0644 "$SRC_DIR/peanut-health.service" /etc/systemd/system/peanut-health.service
install -m 0644 "$SRC_DIR/peanut-health.timer" /etc/systemd/system/peanut-health.timer
systemctl daemon-reload

log "selftest"
systemctl restart peanutd
sleep 1
systemctl --no-pager --lines=5 status peanutd || { log "FAILED - see journalctl -u peanutd"; exit 1; }
"$BIN_DIR/peanut" health --server https://127.0.0.1:9465 --ca "$DATA_DIR/certs/ca.crt"   || "$BIN_DIR/peanut" health --server https://127.0.0.1:9465 --insecure

systemctl enable --now peanutd
systemctl enable --now peanut-health.timer

IP=$(hostname -I 2>/dev/null | awk '{print $1}')
log "DONE"
log "  service : peanutd (active)"
log "  store   : $DATA_DIR"
log "  endpoint: https://$IP:9465/  (CA: $DATA_DIR/certs/ca.crt)"
log "  next    : peanut enroll <your-pc-name>  from a client machine"
