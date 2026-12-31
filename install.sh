#!/usr/bin/env bash
# Peanut Home Server - installer for any stock Ubuntu server (22.04+).
# Idempotent: re-run upgrades the binary, never touches the store.
#
# The installer is a short questionnaire:
#   1. name this Shell (the server where all backups are held)
#   2. admin login + password (for the web dashboard)
#   3. where backups are stored (local disk, SMB share, USB, VM folder)
#
# Non-interactive: set PEANUT_SHELL_NAME / PEANUT_ADMIN_USER /
# PEANUT_ADMIN_PASS / PEANUT_DATA_DIR, or run with --yes (defaults).
set -euo pipefail

BIN_DIR=/opt/peanut
CONF_DIR=/etc/peanut
USER=peanut
SRC_DIR="$(cd "$(dirname "$0")" && pwd)"

log() { echo "[peanut-install] $*"; }

# Product password policy, mirroring auth.CheckPasswordPolicy in the
# daemon: 12+ characters, mixed case, at least one letter and one digit;
# symbols allowed but never required. Echoes the first missing requirement
# and exits non-zero when the password is invalid.
pw_reason() {
  pw="$1"
  [ "${#pw}" -ge 12 ] || { echo "at least 12 characters"; return 1; }
  LC_ALL=C printf '%s' "$pw" | grep -q '[A-Z]' || { echo "an uppercase letter"; return 1; }
  LC_ALL=C printf '%s' "$pw" | grep -q '[a-z]' || { echo "a lowercase letter"; return 1; }
  LC_ALL=C printf '%s' "$pw" | grep -q '[0-9]' || { echo "a number"; return 1; }
  return 0
}

[ "$(id -u)" = 0 ] || { echo "run as root (sudo)"; exit 1; }

YES=0
[ "${1:-}" = "--yes" ] && YES=1

log "user/group"
id -u $USER &>/dev/null || useradd --system --home /var/lib/peanut --shell /usr/sbin/nologin $USER

log "binary"
# go may live outside the sudo-restricted PATH
command -v go &>/dev/null || PATH="$PATH:/usr/local/go/bin:$HOME/go/bin"

# The tree needs the Go version named in go.mod; stock Ubuntu's golang-go
# (1.18 on 22.04, 1.22 on 24.04) is older. When no usable Go is on the
# box, fetch the official toolchain to a temp dir, build with it, discard.
NEED_GO=$(sed -n 's/^go \([0-9][0-9]*\.[0-9][0-9]*\).*/\1/p' "$SRC_DIR/go.mod" | head -1)
[ -n "$NEED_GO" ] || NEED_GO="1.27"
go_unusable() { # true when no go >= NEED_GO is on PATH
  command -v go &>/dev/null || return 0
  have=$(go version 2>/dev/null | sed -n 's/.*go\([0-9][0-9]*\.[0-9][0-9]*\).*/\1/p' | head -1)
  [ -n "$have" ] || return 0
  [ "${have%%.*}" -gt "${NEED_GO%%.*}" ] && return 1
  [ "${have##*.}" -ge "${NEED_GO##*.}" ] && return 1
  return 0
}
if go_unusable; then
  case "$(uname -m)" in
    x86_64)        GO_TARCH=amd64 ;;
    aarch64|arm64) GO_TARCH=arm64 ;;
    *) echo "unsupported architecture $(uname -m): install Go ${NEED_GO}+ manually"; exit 1 ;;
  esac
  fetch() { if command -v curl &>/dev/null; then curl -fsSL "$1"; else wget -qO- "$1"; fi; }
  GOVER=$(fetch "https://go.dev/VERSION?m=text" 2>/dev/null | head -1 | tr -d '[:space:]' || true)
  case "$GOVER" in
    go[0-9]*) ;;
    *) echo "could not determine the latest Go release (go.dev unreachable?) - install Go ${NEED_GO}+ manually"; exit 1 ;;
  esac
  TMPGO=$(mktemp -d /tmp/peanut-go.XXXXXX)
  log "downloading Go toolchain ${GOVER} (linux-${GO_TARCH})"
  fetch "https://dl.google.com/go/${GOVER}.linux-${GO_TARCH}.tar.gz" | tar -xz -C "$TMPGO" \
    || { echo "toolchain download failed - check internet access"; rm -rf "$TMPGO"; exit 1; }
  PATH="$TMPGO/go/bin:$PATH"
  trap 'rm -rf "$TMPGO"' EXIT
fi
cd "$SRC_DIR"
go build -trimpath -ldflags "-s -w" -o "$BIN_DIR/peanutd.tmp" ./cmd/peanutd
go build -trimpath -ldflags "-s -w" -o "$BIN_DIR/peanut.tmp"   ./cmd/peanut
go build -trimpath -ldflags "-s -w" -o "$BIN_DIR/poolctl.tmp" ./cmd/poolctl
mkdir -p /usr/local/bin
install -m 0755 "$BIN_DIR/peanutd.tmp" "$BIN_DIR/peanutd"
install -m 0755 "$BIN_DIR/peanut.tmp"  "$BIN_DIR/peanut"
install -m 0755 "$BIN_DIR/poolctl.tmp" "$BIN_DIR/poolctl"
install -m 0755 "$BIN_DIR/peanut" /usr/local/bin/peanut
rm -f "$BIN_DIR/peanutd.tmp" "$BIN_DIR/peanut.tmp" "$BIN_DIR/poolctl.tmp"
# the daemon (user $USER) may invoke the privileged helper without a
# password - it is the wizard's root-only step (map a network drive)
cat > /etc/sudoers.d/peanut <<EOF
$USER ALL=(root) NOPASSWD: /opt/peanut/poolctl *
EOF
chmod 0440 /etc/sudoers.d/peanut
# mapping a network share needs cifs-utils (optional: local pool only)
command -v mount.cifs &>/dev/null || log "cifs-utils not installed - 'apt install cifs-utils' to map a network drive"
# mascot thumbnail for the web admin UI and desktop client
install -d -m 0755 "$BIN_DIR/assets"
install -m 0644 internal/api/mascot.png "$BIN_DIR/assets/mascot.png"

# ---------------------------------------------------------------
# storage candidates: local disk, network shares, USB, VM folders
# ---------------------------------------------------------------
declare -a CAND_PATH=()
declare -a CAND_LABEL=()
add_cand() { # path label
  local p
  for p in ${CAND_PATH[@]+"${CAND_PATH[@]}"}; do [ "$p" = "$1" ] && return; done
  CAND_PATH+=("$1"); CAND_LABEL+=("$2")
}

add_cand "/var/lib/peanut" "system disk (default)"

# mounted, non-system filesystems
while read -r dev mnt fstype; do
  case "$mnt" in
    /|/boot|/boot/*|/snap*|/var/snap*|/dev/*|/sys/*|/proc/*|/run/lock|/run/credentials*|/var/lib/snapd*) continue ;;
  esac
  case "$fstype" in
    squashfs|tmpfs|devtmpfs|overlay|proc|sysfs|cgroup*|mqueue|hugetlbfs|debugfs|tracefs|securityfs|pstore|autofs|binfmt_misc|rpc_pipefs|nsfs) continue ;;
  esac
  [ -d "$mnt" ] || continue # skip bind-mounted files (/etc/hosts etc.)
  label="disk ($fstype)"
  case "$fstype" in
    cifs|smb*)     label="network share ($fstype)" ;;
    nfs4|nfs3|nfs) label="network share ($fstype)" ;;
    vboxsf|vmhgfs) label="VM shared folder" ;;
    ntfs3|ntfs|exfat) label="Windows-formatted (USB?)" ;;
    vfat)          label="FAT32 (USB?)" ;;
  esac
  add_cand "$mnt" "$label"
done < <(awk 'NF>=3 {print $1" "$2" "$3}' /proc/mounts)

# unmounted disks with a filesystem
if command -v lsblk &>/dev/null; then
  while read -r name size fstype; do
    [ -n "${fstype:-}" ] || continue
    [ "$fstype" = "iso9660" ] && continue
    add_cand "/dev/$name" "$size $fstype (unmounted)"
  done < <(lsblk -dnbo NAME,SIZE,FSTYPE 2>/dev/null)
fi

# ZFS: use rpool/peanut if it exists, create it if ZFS is on the host
if command -v zfs &>/dev/null; then
  if zfs list -H -o name 2>/dev/null | grep -q '^rpool/peanut$'; then
    add_cand "$(zfs get -H -o value mountpoint rpool/peanut)" "ZFS dataset rpool/peanut (checksums + snapshots)"
  elif zfs create -o quota=0 rpool/peanut 2>/dev/null; then
    add_cand "$(zfs get -H -o value mountpoint rpool/peanut)" "ZFS dataset rpool/peanut (checksums + snapshots, just created)"
  fi
fi

# ---------------------------------------------------------------
# the questionnaire
# ---------------------------------------------------------------
SHELL_NAME="${PEANUT_SHELL_NAME:-PeanutServer2027}"
ADMIN_USER="${PEANUT_ADMIN_USER:-Admin}"
ADMIN_PASS="${PEANUT_ADMIN_PASS:-}"
if [ -n "$ADMIN_PASS" ] && ! r="$(pw_reason "$ADMIN_PASS")"; then
  echo "[peanut-install] ERROR: PEANUT_ADMIN_PASS needs $r (policy: 12+ chars, mixed case, letters and numbers)" >&2
  exit 1
fi
DATA_DIR="${PEANUT_DATA_DIR:-}"

if [ "$YES" = "0" ] && [ -t 0 ]; then
  echo
  echo "=============================================================="
  echo " Peanut Home Server 2027 - Shell setup"
  echo "=============================================================="
  echo
  echo "A Shell is this server: it is where all of your backups are held"
  echo "and where administration takes place. Each backed-up machine is a"
  echo "nut - later, on that machine you run 'peanut enroll', name the nut,"
  echo "and it joins this Shell."
  echo
  read -r -p "What would you like to call this Shell, where all of your backups are held, and administration takes place? [$SHELL_NAME] " ans
  [ -n "$ans" ] && SHELL_NAME="$ans"
  read -r -p "Admin login (for the web dashboard on this server): [$ADMIN_USER] " ans
  [ -n "$ans" ] && ADMIN_USER="$ans"
  while :; do
    read -r -s -p "Admin password (12+ chars, mixed case, letters and numbers; symbols ok): " ans; echo
    P1="$ans"
    read -r -s -p "Admin password (again): " ans; echo
    if [ "$P1" != "$ans" ]; then echo "  passwords do not match - try again"; continue; fi
    if ! r="$(pw_reason "$P1")"; then echo "  password needs $r - try again"; continue; fi
    break
  done
  ADMIN_PASS="$P1"
  echo
  echo "Where should this Shell hold backups? Storage is independent - a"
  echo "local disk, an SMB share, a USB drive, or a VM shared folder all"
  echo "work; the engine adapts to the filesystem underneath."
  echo
  for i in "${!CAND_PATH[@]}"; do
    printf "  %d. %-30s %s\n" "$((i+1))" "${CAND_PATH[$i]}" "${CAND_LABEL[$i]}"
  done
  echo
  read -r -p "Pick a number (or type any path): [1] " ans
  if [ -n "$ans" ]; then
    if [[ "$ans" =~ ^[0-9]+$ ]] && [ "$ans" -ge 1 ] && [ "$ans" -le ${#CAND_PATH[@]} ]; then
      DATA_DIR="${CAND_PATH[$((ans-1))]}"
    else
      DATA_DIR="$ans"
    fi
  fi
fi

[ -n "$DATA_DIR" ] || DATA_DIR="/var/lib/peanut"

# a raw device was picked: mount it (persistently) and use the mountpoint
if [[ "$DATA_DIR" == /dev/* ]]; then
  MNT="/mnt/peanut-$(basename "$DATA_DIR")"
  log "mounting $DATA_DIR at $MNT"
  mkdir -p "$MNT"
  mount "$DATA_DIR" "$MNT" || { echo "mount failed"; exit 1; }
  UUID=$(blkid -s UUID -o value "$DATA_DIR" 2>/dev/null || true)
  if [ -n "$UUID" ] && ! grep -q " $MNT " /etc/fstab; then
    echo "UUID=$UUID $MNT auto defaults 0 2" >> /etc/fstab
    log "added $MNT to /etc/fstab"
  fi
  DATA_DIR="$MNT"
fi
[ -d "$DATA_DIR" ] || mkdir -p "$DATA_DIR"

# ---------------------------------------------------------------
# config
# ---------------------------------------------------------------
log "config"
mkdir -p "$CONF_DIR" "$DATA_DIR"
if [ -n "$ADMIN_PASS" ]; then
  ADMIN_HASH=$(printf '%s' "$ADMIN_PASS" | "$BIN_DIR/peanutd" admin-hash)
else
  ADMIN_HASH=""
fi
if [ ! -f "$CONF_DIR/peanut.toml" ]; then
  cat > "$CONF_DIR/peanut.toml" <<EOF
# Peanut Home Server configuration
listen = ":9465"
data_dir = "$DATA_DIR"
hostname = "$(hostname)"
shell_name = "$SHELL_NAME"
admin_user = "$ADMIN_USER"
admin_hash = "$ADMIN_HASH"
tls = true
high_water_mark = 0.9
beacon = true
EOF
  log "wrote $CONF_DIR/peanut.toml (shell: $SHELL_NAME)"
else
  log "kept existing $CONF_DIR/peanut.toml (edit shell_name/admin_* there if needed)"
fi
# the daemon (user peanut) persists its own config (setup-wizard pool
# pick, browser pairing code) - it must be able to write the file
chown $USER:$USER "$CONF_DIR/peanut.toml"

# ---------------------------------------------------------------
# storage pool: data_dir is the pool location; the dashboard's folder
# browser (/api/pool/browse) can add/point at folders later
# ---------------------------------------------------------------
log "storage pool"
mkdir -p "$DATA_DIR/work" "$CONF_DIR/certs"   # store/ is created under the pool the wizard picks
chown -R $USER:$USER "$DATA_DIR"
chmod 0750 "$CONF_DIR/certs"; chown root:$USER "$CONF_DIR/certs"

# ---------------------------------------------------------------
# systemd
# ---------------------------------------------------------------
log "systemd"
cat > /etc/systemd/system/peanutd.service <<'EOF'
[Unit]
Description=Peanut Home Server (Shell)
After=network-online.target
Wants=network-online.target

[Service]
User=peanut
Group=peanut
ExecStart=/opt/peanut/peanutd --config /etc/peanut/peanut.toml
Restart=on-failure
RestartSec=5
NoNewPrivileges=true
PrivateTmp=true

[Install]
WantedBy=multi-user.target
EOF
if [ -d /run/systemd/system ]; then
  systemctl daemon-reload
  systemctl enable --now peanutd
  sleep 1
  systemctl is-active --quiet peanutd
elif [ -x /command/s6-svscanctl ] && [ -d /etc/s6-overlay/s6-rc.d/peanut ]; then
  # s6-overlay container: the service definition is baked into the image
  # (/etc/s6-overlay/s6-rc.d/peanut). Delegate to s6 instead of forking a
  # detached process - s6-rc owns the lifecycle from here on.
  log "s6-overlay detected - handing peanutd to s6-rc"
  touch /var/log/peanutd.log
  chown $USER:$USER /var/log/peanutd.log
  /command/s6-svscanctl -a /run/service || true
  sleep 2
  if [ ! -e /run/service/peanut/supervise ]; then
    echo "s6 service did not come up - check /var/log/peanutd.log"
    exit 1
  fi
else
  log "no systemd, no s6 (plain container?) - starting peanutd directly"
  touch /var/log/peanutd.log
  chown $USER:$USER /var/log/peanutd.log
  su -s /bin/sh $USER -c "cd / && setsid nohup $BIN_DIR/peanutd --config $CONF_DIR/peanut.toml </dev/null >>/var/log/peanutd.log 2>&1 &"
  sleep 1
fi

log "selftest"
ok=""
for _ in $(seq 1 15); do
  out=$("$BIN_DIR/peanut" health --server https://127.0.0.1:9465 --insecure 2>/dev/null || true)
  case "$out" in
    *'"ok": true'*|*'"ok":true'*) ok=1; break ;;
  esac
  sleep 1
done
[ -n "$ok" ] || { echo "health check failed:"
  journalctl -u peanutd -n 20 --no-pager 2>/dev/null || tail -20 /var/log/peanutd.log; exit 1; }

echo
echo "Shell \"$SHELL_NAME\" is up."
echo "  dashboard : https://$(hostname):9465  (login: $ADMIN_USER)"
echo "  pool at   : $DATA_DIR  (dashboard has a folder browser to add more)"
echo "  add a nut : on any machine, run  peanut enroll"
