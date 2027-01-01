#!/usr/bin/env bash
# Peanut Home Server - installer for any stock Ubuntu server (22.04+).
# Idempotent: re-run upgrades the binary, never touches the store.
#
# On a machine that ALREADY runs a Shell, the installer asks first
# (interactively):
#   U (default) upgrade - keep backups, users and settings
#   C           clean   - wipe everything, fresh install
#   N           cancel  - change nothing and exit
# Non-interactive runs (the self-update re-runs this with
# stdin=/dev/null) and --yes default to upgrade. --clean forces a
# clean install without asking.
#
# The fresh-install questionnaire asks exactly one question: the name
# of this Shell (the server where all backups are held). Admin login
# + password and the storage pool are collected by the web setup
# wizard on first sign-in.
#
# Non-interactive: set PEANUT_SHELL_NAME / PEANUT_ADMIN_USER /
# PEANUT_ADMIN_PASS / PEANUT_DATA_DIR, or run with --yes (defaults).
set -euo pipefail

# The daemon's environment (s6/systemd units) often has no HOME at all;
# $HOME references under set -u kill the script mid-install - the
# self-updater hit exactly this ("install.sh: line 58/152: HOME:
# unbound variable"). Resolve it from the passwd database before
# anything uses it.
if [ -z "${HOME:-}" ]; then
  HOME="$(getent passwd "$(id -u)" 2>/dev/null | cut -d: -f6)"
fi
export HOME="${HOME:-/root}"

# git's dubious-ownership check rejects a repo whose owner is not the
# running user, trusting it only when SUDO_UID - whoever sudo'd into
# the shell - matches. The daemon, cron and the self-updater run as
# root without SUDO_UID, so every git call dies with exit 128 on a
# user-owned tree (this also killed go build's VCS stamping). Trust
# every repo for root globally: any git run as root reads this file no
# matter how it was started.
if [ "$(id -u)" = 0 ]; then
	touch /root/.gitconfig
	if ! grep -q '^\[safe\]' /root/.gitconfig; then
		printf '\n[safe]\n\tdirectory = *\n' >> /root/.gitconfig
	fi
fi

BIN_DIR=/opt/peanut
CONF_DIR=/etc/peanut
USER=peanut
SRC_DIR="$(cd "$(dirname "$0")" && pwd)"
# Run from the tree regardless of the caller's CWD. The daemon's
# self-update invokes this script with its own working directory (not
# the repo), and the repo-relative paths below - the mascot asset and
# the go build package paths - must resolve against the tree. Without
# this, a no-Go machine (which skips the in-branch cd) failed at the
# mascot asset install with "cannot stat internal/api/mascot.png".
cd "$SRC_DIR"

log() { echo "[peanut-install] $*"; }

# Product password policy, mirroring auth.CheckPasswordPolicy in the
# daemon: 12+ characters, at least one letter and one digit; mixed case
# and symbols allowed but never required. Echoes the first missing
# requirement and exits non-zero when the password is invalid.
pw_reason() {
  pw="$1"
  [ "${#pw}" -ge 12 ] || { echo "at least 12 characters"; return 1; }
  LC_ALL=C printf '%s' "$pw" | grep -q '[A-Za-z]' || { echo "a letter"; return 1; }
  LC_ALL=C printf '%s' "$pw" | grep -q '[0-9]' || { echo "a number"; return 1; }
  return 0
}

[ "$(id -u)" = 0 ] || { echo "run as root (sudo)"; exit 1; }

YES=0
CLEAN=0
for a in "$@"; do
  case "$a" in
    --yes)   YES=1 ;;
    --clean) CLEAN=1 ;;
  esac
done

# ---------------------------------------------------------------
# Existing Shell? Upgrade, clean install, or cancel.
#
# A machine that already runs a Peanut Shell should not be asked the
# first-install questions again. Interactively, offer the choice:
#   U (default) upgrade - keep backups, users, settings
#   C           clean   - wipe everything, fresh install
#   N           cancel  - change nothing and exit
# Non-interactive runs (the self-update re-runs this script with
# stdin=/dev/null) and --yes default to upgrade - the choice that
# never touches data. --clean forces a clean install without asking.
# ---------------------------------------------------------------
MODE=""
OLD_DATA_DIR=""
OLD_SHELL_NAME=""
OLD_VERSION=""
EXISTING=0
if [ -f "$CONF_DIR/peanut.toml" ]; then
  EXISTING=1
  OLD_DATA_DIR=$(sed -n 's/^data_dir *= *"\([^"]*\)".*/\1/p' "$CONF_DIR/peanut.toml" | head -1 || true)
  OLD_SHELL_NAME=$(sed -n 's/^shell_name *= *"\([^"]*\)".*/\1/p' "$CONF_DIR/peanut.toml" | head -1 || true)
fi
[ -d /var/lib/peanut/store ] && EXISTING=1
[ -x "$BIN_DIR/peanutd" ] && EXISTING=1

if [ "$EXISTING" = "0" ]; then
  MODE=fresh
elif [ "$CLEAN" = "1" ]; then
  MODE=clean
else
  MODE=upgrade
  # Interactive over an existing Shell: ask. (The self-update runs
  # this script with stdin=/dev/null and never reaches the prompt.)
  if [ "$YES" = "0" ] && [ -t 0 ]; then
    echo
    echo "=============================================================="
    echo " Existing Peanut Shell detected"
    echo "=============================================================="
    echo
    echo "  This machine already runs a Peanut Shell:"
    echo "    config : $CONF_DIR/peanut.toml"
    if [ -n "$OLD_DATA_DIR" ]; then
      echo "    data   : $OLD_DATA_DIR"
    fi
    echo
    echo "  [U] Upgrade   keep your backups, users and settings;"
    echo "                install this version (default)"
    echo "  [C] Clean     wipe everything - backups, users, settings -"
    echo "                and set up a fresh Shell"
    echo "  [N] Cancel    change nothing and exit"
    echo
    while true; do
      ans=""
      read -r -p "Upgrade, clean install, or cancel? [U/c/N] " ans || ans=n
      case "$ans" in
        ""|[Uu]|[Yy]|[Yy][Ee][Ss])      MODE=upgrade; break ;;
        [Cc]|[Cc][Ll][Ee][Aa][Nn])      MODE=clean;   break ;;
        [Nn]|[Nn][Oo])                  MODE=cancel;  break ;;
        *) echo "  please answer U (upgrade), C (clean) or N (cancel)" ;;
      esac
    done
    if [ "$MODE" = "cancel" ]; then
      log "cancelled - this machine is untouched"
      exit 0
    fi
  fi
fi

# Remember the version that is answering right now, so an upgrade can
# report "0.5.2 -> 0.5.3" instead of looking like a fresh install.
if [ "$MODE" = "upgrade" ]; then
  ST_JSON=""
  if command -v curl >/dev/null 2>&1; then
    ST_JSON=$(curl -s -m 3 http://127.0.0.1:9465/api/status 2>/dev/null || true)
  elif command -v wget >/dev/null 2>&1; then
    ST_JSON=$(wget -q -T 3 -O - http://127.0.0.1:9465/api/status 2>/dev/null || true)
  fi
  OLD_VERSION=$(printf '%s' "$ST_JSON" | sed -n 's/.*"version"[^0-9]*\([0-9][0-9.]*\).*/\1/p' | head -1 || true)
fi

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
# This package ships fully-static prebuilt binaries under dist/linux-<arch>/
# (built by build-dist.sh with CGO off). When no Go toolchain is on the box we
# install those directly - no toolchain download, no build, no internet.
ARCH=""
case "$(uname -m)" in
  x86_64)        ARCH=amd64 ;;
  aarch64|arm64) ARCH=arm64 ;;
  *)             ARCH="$(uname -m)" ;;
esac
PREBUILT="$SRC_DIR/dist/linux-$ARCH"

# A fresh box has no /opt/peanut yet - create it before either the
# prebuilt-copy or the source-build path writes $BIN_DIR/*.tmp into it.
install -d -m 0755 "$BIN_DIR"

if go_unusable && [ -x "$PREBUILT/peanutd" ] && [ -x "$PREBUILT/peanut" ] && [ -x "$PREBUILT/poolctl" ]; then
  log "no Go toolchain - installing bundled prebuilt binaries (linux/$ARCH)"
  install -m 0755 "$PREBUILT/peanutd" "$BIN_DIR/peanutd.tmp"
  install -m 0755 "$PREBUILT/peanut"  "$BIN_DIR/peanut.tmp"
  install -m 0755 "$PREBUILT/poolctl" "$BIN_DIR/poolctl.tmp"
else
  # Build from source. Fetch the official toolchain to a temp dir first when
  # no usable Go is present; vendor/ is committed so this also works offline.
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
  # Stamp the commit + source dir into the binaries: the web admin's
  # "Check for updates" button compares buildCommit against upstream's
  # head. Built outside git -> "unknown" -> the button says so.
  GIT_SHA="$(git -C "$SRC_DIR" rev-parse --short HEAD 2>/dev/null || echo unknown)"
  MOD="$(sed -n 's/^module //p' go.mod | head -1)"
  LDFLAGS="-s -w -X $MOD/internal/config.buildCommit=$GIT_SHA -X \"$MOD/internal/config.buildDir=$SRC_DIR\""
  # CGO off => a static binary, matching the bundled dist/ builds and free of
  # any libc-version dependency on the target (modernc sqlite is pure Go).
  export CGO_ENABLED=0
  go build -buildvcs=false -trimpath -ldflags "$LDFLAGS" -o "$BIN_DIR/peanutd.tmp" ./cmd/peanutd
  go build -buildvcs=false -trimpath -ldflags "$LDFLAGS" -o "$BIN_DIR/peanut.tmp"   ./cmd/peanut
  go build -buildvcs=false -trimpath -ldflags "$LDFLAGS" -o "$BIN_DIR/poolctl.tmp" ./cmd/poolctl
fi
mkdir -p /usr/local/bin
install -m 0755 "$BIN_DIR/peanutd.tmp" "$BIN_DIR/peanutd"
install -m 0755 "$BIN_DIR/peanut.tmp"  "$BIN_DIR/peanut"
install -m 0755 "$BIN_DIR/poolctl.tmp" "$BIN_DIR/poolctl"
install -m 0755 "$BIN_DIR/peanut" /usr/local/bin/peanut
rm -f "$BIN_DIR/peanutd.tmp" "$BIN_DIR/peanut.tmp" "$BIN_DIR/poolctl.tmp"
# Stamp the checkout's HEAD next to the binary. The update check
# compares THIS against upstream - not the binary's build-time stamp,
# which on dist/ prebuilts names the release machine's older commit.
# That mismatch made a fresh install look permanently "update
# available" on boxes without a Go toolchain, where reinstalling the
# same prebuilt can never re-stamp it.
git -C "$SRC_DIR" rev-parse --short HEAD >"$BIN_DIR/build_commit" 2>/dev/null \
  || echo unknown >"$BIN_DIR/build_commit"
# The plain-HTTP listener (:80) binds a privileged port - grant the
# capability on the binary so it can bind even unprivileged. Best
# effort: on filesystems without xattr support the daemon logs it and
# keeps serving the dashboard on :9465 regardless.
setcap 'cap_net_bind_service=+ep' "$BIN_DIR/peanutd" 2>/dev/null \
  || log "setcap unavailable - http://<server> (port 80) won't bind (dashboard: http://<server>:9465)"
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

# Record where this tree lives so the daemon's self-update (the admin
# panel's "update" button, POST /api/update) can find it later. The
# buildDir stamped into the binary is NOT trustworthy for this: dist/
# prebuilts are built on the release machine, so their stamp names that
# machine's path, not this one.
log "recording update source tree: $SRC_DIR"
echo "$SRC_DIR" > "$BIN_DIR/repo_dir"
chown $USER:$USER "$BIN_DIR/repo_dir" 2>/dev/null || true

# ---------------------------------------------------------------
# the questionnaire
# ---------------------------------------------------------------
SHELL_NAME="${PEANUT_SHELL_NAME:-PeanutServer2027}"
ADMIN_USER="${PEANUT_ADMIN_USER:-}"
ADMIN_PASS="${PEANUT_ADMIN_PASS:-}"
if [ -n "$ADMIN_PASS" ] && ! r="$(pw_reason "$ADMIN_PASS")"; then
  echo "[peanut-install] ERROR: PEANUT_ADMIN_PASS needs $r (policy: 12+ chars, letters and numbers)" >&2
  exit 1
fi
DATA_DIR="${PEANUT_DATA_DIR:-}"

if [ "$YES" = "0" ] && [ "$MODE" != "upgrade" ] && [ -t 0 ]; then
  echo
  echo "=============================================================="
  echo " Peanut Home Server 2027 - Shell setup"
  echo "=============================================================="
  echo
  echo "The Peanut Server works with a shell - this central server, and"
  echo "nuts - the clients that are backed up safely inside. You'll"
  echo "configure the nuts later, but after this install finishes you'll"
  echo "be able to configure the Shell via a nifty web page."
  echo
  read -r -p "What would you like to call this Shell, where all of your backups are held, and administration takes place? [$SHELL_NAME] " ans
  [ -n "$ans" ] && SHELL_NAME="$ans"
  echo
  echo "Next: open the address at the end of this install in a browser."
  echo "The web wizard asks for your admin login + password and where"
  echo "backups live, and finishes the setup."
fi

if [ -z "$DATA_DIR" ]; then
  if [ "$MODE" = "clean" ] && [ -n "$OLD_DATA_DIR" ]; then
    # A clean install keeps the data location, wipes its contents.
    DATA_DIR="$OLD_DATA_DIR"
  else
    DATA_DIR="/var/lib/peanut"
  fi
fi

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
# clean install: stop the Shell, wipe the data and the config
# ---------------------------------------------------------------
if [ "$MODE" = "clean" ]; then
  log "clean install - stopping the Shell, wiping $DATA_DIR + $CONF_DIR"
  # Stop first: a running daemon holds the store open and would keep
  # writing into the tree being wiped.
  if [ -d /run/systemd/system ]; then
    systemctl stop peanutd 2>/dev/null || true
  elif [ -x /command/s6-svc ] || command -v s6-svc >/dev/null 2>&1; then
    S6SVC=$(command -v s6-svc 2>/dev/null || echo /command/s6-svc)
    if [ -d /run/service/peanut ]; then
      "$S6SVC" -d /run/service/peanut 2>/dev/null || true
    fi
  else
    pid=$(pgrep -x peanutd | head -1 || true)
    [ -n "$pid" ] && kill "$pid" 2>/dev/null || true
  fi
  sleep 1
  # Wipe the contents, keep the directory itself (it may be a
  # mountpoint chosen in the wizard).
  if [ -d "$DATA_DIR" ]; then
    find "$DATA_DIR" -mindepth 1 -delete 2>/dev/null || true
  fi
  rm -f "$CONF_DIR/peanut.toml"
  rm -rf "$CONF_DIR/certs"
  MODE=fresh   # from here on, this IS a fresh install
fi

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
tls = false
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
# Root on purpose: the web folder browser must see every user's home
# (/home/*) and mapping network drives (mount) needs root.
ExecStart=/opt/peanut/peanutd --config /etc/peanut/peanut.toml
Restart=on-failure
RestartSec=5
NoNewPrivileges=true
AmbientCapabilities=CAP_NET_BIND_SERVICE
PrivateTmp=true

[Install]
WantedBy=multi-user.target
EOF
if [ "${PEANUT_SKIP_RESTART:-0}" = "1" ] && pgrep -x peanutd >/dev/null; then
  # Self-update (POST /api/update): everything is installed, but the
  # restart is left to the update script, which writes its result
  # marker first - under systemd a restart here would kill the update
  # script's own cgroup before it could report.
  log "PEANUT_SKIP_RESTART=1 and peanutd is running - restart left to the update script"
elif [ -d /run/systemd/system ]; then
  systemctl daemon-reload
  # enable --now is a no-op on an already-active service: restart so a
  # re-run picks up the new unit (root) and the freshly built binaries.
  if systemctl is-active --quiet peanutd; then
    systemctl restart peanutd
  else
    systemctl enable --now peanutd
  fi
  sleep 1
  systemctl is-active --quiet peanutd
elif [ -x /command/s6-svscanctl ] && [ -d /etc/s6-overlay/s6-rc.d/peanut ]; then
  # s6-overlay container: the service definition is baked into the image
  # (/etc/s6-overlay/s6-rc.d/peanut). Delegate to s6 instead of forking a
  # detached process - s6-rc owns the lifecycle from here on.
  log "s6-overlay detected - handing peanutd to s6-rc"
  touch /var/log/peanutd.log
  chown $USER:$USER /var/log/peanutd.log
  # The daemon must run as root: the web folder browser has to see every
  # user's home and mapping network drives (mount) needs root. The baked-in
  # run script drops to the "peanut" user - undo that (idempotent).
  # Both copies matter: the /etc source is what future container boots
  # scan, the /run/service copy is what the RUNNING s6-svscan executes.
  for RUNSVC in /etc/s6-overlay/s6-rc.d/peanut/run /run/service/peanut/run; do
    if [ -f "$RUNSVC" ] && grep -q "s6-setuidgid" "$RUNSVC"; then
      sed -i 's/exec s6-setuidgid [^ ]* /exec /' "$RUNSVC"
      log "run script ($RUNSVC) now runs peanutd as root"
    fi
  done
  /command/s6-svscanctl -a /run/service || true
  sleep 2
  if [ ! -e /run/service/peanut/supervise ]; then
    echo "s6 service did not come up - check /var/log/peanutd.log"
    exit 1
  fi
  # The binaries above were just swapped: make the RUNNING daemon pick
  # them up (restart) and revive an administratively-down service
  # (s6-svscanctl -a does not). Without this a re-run leaves the old
  # daemon running - or none at all - and the selftest fails on it.
  st=$(/command/s6-svstat /run/service/peanut 2>/dev/null || true)
  case "$st" in
    up*)
      log "restarting peanutd to pick up the new binaries"
      /command/s6-svc -r /run/service/peanut || true
      sleep 1
      st2=$(/command/s6-svstat /run/service/peanut 2>/dev/null || true)
      case "$st2" in
        up*) ;;
        *)  # "supervisor not listening" quirk: killing the pid makes
            # svscan respawn it with the new binary
            pid=$(pgrep -x peanutd | head -1 || true)
            [ -n "$pid" ] && kill "$pid" 2>/dev/null || true
            ;;
      esac
      ;;
    down*)
      log "peanutd is administratively down - starting it"
      /command/s6-svc -u /run/service/peanut || true
      ;;
  esac
  sleep 2
else
  log "no systemd, no s6 (plain container?) - starting peanutd directly"
  touch /var/log/peanutd.log
  chown $USER:$USER /var/log/peanutd.log
  # as root, like the systemd and s6 paths: browse /home/* and mount.
  setsid nohup $BIN_DIR/peanutd --config $CONF_DIR/peanut.toml </dev/null >>/var/log/peanutd.log 2>&1 &
  sleep 1
fi

log "selftest"
# The Shell can take a few seconds to answer its first health check. While
# we
# wait, show a visible progress bar - stars advancing across the screen -
# so the pause reads as "working", not "stuck". TTY-only: pipes and log
# files stay clean.
ok=""
TTY=0; [ -t 1 ] && TTY=1
for i in $(seq 1 15); do
  # Success = the health endpoint ANSWERS (exit 0 = HTTP 200). Before
  # the web wizard runs, health legitimately reports ok:false ("setup
  # not finished") - that is the expected state at this point, not an
  # install failure. The selftest watches for "the daemon is up".
  if "$BIN_DIR/peanut" health --server http://127.0.0.1:9465 >/dev/null 2>&1; then
    ok=1; break
  fi
  if [ "$TTY" = 1 ]; then
    stars=$(printf '%*s' $(( (i - 1) * 20 / 15 )) '' | tr ' ' '*')
    printf '\r  [%-20s] %2d/15 - the Shell is starting...' "$stars" "$i"
  fi
  sleep 1
done
if [ -n "$ok" ]; then
  if [ "$TTY" = 1 ]; then
    printf '\r  [%s] %2d/15 - the Shell is up and answering\n' \
      "$(printf '%*s' 20 '' | tr ' ' '*')" "$i"
  fi
else
  [ "$TTY" = 1 ] && printf '\n'
  echo "health check failed:"
  journalctl -u peanutd -n 20 --no-pager 2>/dev/null || tail -20 /var/log/peanutd.log; exit 1
fi

# What is now running, for the completion banner.
NEW_VERSION=""
SETUP_DONE=0
ST_JSON=""
if command -v curl >/dev/null 2>&1; then
  ST_JSON=$(curl -s -m 3 http://127.0.0.1:9465/api/status 2>/dev/null || true)
elif command -v wget >/dev/null 2>&1; then
  ST_JSON=$(wget -q -T 3 -O - http://127.0.0.1:9465/api/status 2>/dev/null || true)
fi
NEW_VERSION=$(printf '%s' "$ST_JSON" | sed -n 's/.*"version"[^0-9]*\([0-9][0-9.]*\).*/\1/p' | head -1 || true)
case "$(printf '%s' "$ST_JSON" | tr -d ' ')" in
  *'"setup":true'*) SETUP_DONE=1 ;;
esac

# The address a person at another machine will type. Nobody reaches the
# Shell from 127.0.0.1/"localhost", so every candidate is checked and
# loopback is refused. Chain: primary IPv4 of the default route -> any
# global IPv4 on a real interface -> hostname -I (non-loopback) -> the
# hostname as a last resort. The "|| true" guards matter: under
# set -euo pipefail a missing ip(8) under sudo's restricted secure_path
# would otherwise kill the script silently right here - the "installer
# just dies" moment. ip(8) lives in /sbin, which sudo's PATH may hide,
# so probe the usual locations explicitly as well.
not_loopback() { case "$1" in ""|127.*) return 1 ;; *) return 0 ;; esac; }
IPBIN="$(command -v ip 2>/dev/null || true)"
if [ -z "$IPBIN" ]; then
  for c in /sbin/ip /usr/sbin/ip /bin/ip; do
    if [ -x "$c" ]; then IPBIN="$c"; break; fi
  done
fi
IP=""
if [ -n "$IPBIN" ]; then
  cand="$("$IPBIN" -4 route get 1.1.1.1 2>/dev/null | awk '{for(i=1;i<=NF;i++) if($i=="src"){print $(i+1); exit}}' || true)"
  not_loopback "$cand" && IP="$cand"
  if [ -z "$IP" ]; then
    cand="$("$IPBIN" -4 -o addr show scope global 2>/dev/null \
      | awk '$2 !~ /^(docker|veth|br-|lo)/ {print $4}' | cut -d/ -f1 | head -1 || true)"
    not_loopback "$cand" && IP="$cand"
  fi
fi
if [ -z "$IP" ]; then
  cand="$(hostname -I 2>/dev/null | tr ' ' '\n' | grep -v '^127\.' | head -1 || true)"
  not_loopback "$cand" && IP="$cand"
fi
[ -n "$IP" ] || IP="$(hostname)"

URL="http://$IP:9465"
if "$BIN_DIR/peanut" health --server "http://$IP" 2>/dev/null | grep -q '"ok"'; then
  URL="http://$IP"
fi

if [ "$MODE" = "upgrade" ]; then
  echo
  echo "=============================================================="
  echo "  Peanut Home Server has been UPGRADED."
  echo "=============================================================="
  echo
  echo "  Shell name : ${OLD_SHELL_NAME:-$SHELL_NAME}"
  if [ -n "$OLD_VERSION" ] && [ -n "$NEW_VERSION" ] && [ "$OLD_VERSION" != "$NEW_VERSION" ]; then
    echo "  Version    : $OLD_VERSION -> $NEW_VERSION"
  elif [ -n "$NEW_VERSION" ]; then
    echo "  Version    : $NEW_VERSION"
  fi
  echo "  Backups, users and settings: untouched."
  echo
  echo "  Open it in a browser on your network:"
  echo
  echo "      $URL"
  echo
  if [ "$SETUP_DONE" = "0" ]; then
    echo "  This Shell has not finished its first-time setup yet:"
    echo "  the web wizard asks for your admin login + password and"
    echo "  where backups live (the storage pool)."
    echo
  fi
  echo "  Add a nut: on any machine, run  peanut enroll"
  echo
else
  echo
  echo "=============================================================="
  echo "  Peanut Home Server is installed and running."
  echo "=============================================================="
  echo
  echo "  Shell name : $SHELL_NAME"
  echo "  Login      : you will set it on first sign-in (web wizard)"
  echo
  echo "  TO BEGIN SETUP, open this address in a browser on your network:"
  echo
  echo "      $URL"
  echo
  echo "  - No certificate warnings - the Shell speaks plain HTTP on"
  echo "    your LAN. Sign in with the login you just created."
  echo "  - The web wizard then asks for your admin login + password"
  echo "    and where backups live (the storage pool), and finishes"
  echo "    the setup for you."
  echo
  echo "  Add a nut: on any machine, run  peanut enroll"
  echo
fi
