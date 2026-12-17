#!/usr/bin/env bash
# install-uiai.sh — idempotent, root-owned system install of UIAI Engine (#350).
#
# Installs the engine binary, CLI wrapper, a dedicated service user, config
# (seeded from config/config.example.yaml, never clobbered), data/log dirs,
# a systemd unit, and /etc/profile.d env for every account. Safe to run twice:
# repeated runs produce no duplicates and never overwrite operator config.
#
# Author: bear (simerson-ai-01) — 2026-12-15, 5:05 PM PST
set -euo pipefail

REPO_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

PREFIX="/usr/local"
SERVICE_USER="uiai"
PORT="7456"
CONFIG_DIR="/etc/uiai-engine"
DATA_DIR="/var/lib/uiai-engine"
LOG_DIR="/var/log/uiai"
DRY_RUN=0
SKIP_BUILD=0
NO_START=0

usage() {
  cat <<EOF
Usage: install-uiai.sh [flags]

  --prefix DIR        install prefix (default: /usr/local)
  --service-user USER dedicated service user (default: uiai; created if absent)
  --port N            engine port (default: 7456)
  --config-dir DIR    config directory (default: /etc/uiai-engine)
  --data-dir DIR      state directory (default: /var/lib/uiai-engine)
  --log-dir DIR       log directory (default: /var/log/uiai)
  --dry-run           print every action, change nothing
  --skip-build        install an existing build/build/uiai-engine
  --no-start          install but do not (re)start the service
  -h, --help          this help
EOF
}

die() { printf 'install-uiai: %s\n' "$*" >&2; exit 1; }
info() { printf 'install-uiai: %s\n' "$*"; }

while [ $# -gt 0 ]; do
  case "$1" in
    --prefix)       PREFIX="${2:?}"; shift 2 ;;
    --service-user) SERVICE_USER="${2:?}"; shift 2 ;;
    --port)         PORT="${2:?}"; shift 2 ;;
    --config-dir)   CONFIG_DIR="${2:?}"; shift 2 ;;
    --data-dir)     DATA_DIR="${2:?}"; shift 2 ;;
    --log-dir)      LOG_DIR="${2:?}"; shift 2 ;;
    --dry-run)      DRY_RUN=1; shift ;;
    --skip-build)   SKIP_BUILD=1; shift ;;
    --no-start)     NO_START=1; shift ;;
    -h|--help)      usage; exit 0 ;;
    *)              usage; die "unknown flag: $1" ;;
  esac
done

case "$PORT" in ''|*[!0-9]*) die "--port must be numeric" ;; esac

# run: execute (or, in dry-run, print) a command with proper quoting.
run() {
  if [ "$DRY_RUN" = 1 ]; then
    printf '[dry-run]'
    printf ' %q' "$@"
    printf '\n'
  else
    "$@"
  fi
}

# write_file PATH: read stdin into PATH (or print in dry-run).
write_file() {
  local dest="$1"
  if [ "$DRY_RUN" = 1 ]; then
    printf '[dry-run] write %s\n' "$dest"
    cat > /dev/null
  else
    cat > "$dest"
  fi
}

if [ "$(id -u)" -ne 0 ] && [ "$DRY_RUN" != 1 ]; then
  die "system install requires root (or use --dry-run)"
fi

# --- 1. Build ------------------------------------------------------------
BUILT="$REPO_DIR/build/uiai-engine"
if [ "$SKIP_BUILD" != 1 ]; then
  command -v go >/dev/null 2>&1 || die "go toolchain not found (use --skip-build with an existing build)"
  info "building from $REPO_DIR"
  run env -C "$REPO_DIR" go build -o "$BUILT" ./cmd/uiai-engine
elif [ ! -f "$BUILT" ]; then
  die "--skip-build but $BUILT does not exist"
fi

# --- 2. Binary + CLI -----------------------------------------------------
run install -Dm755 "$BUILT" "$PREFIX/bin/uiai-engine"
run mkdir -p "$PREFIX/lib/uiai"
if [ "$DRY_RUN" != 1 ]; then
  # Copy the full scripts tree so the CLI's ROOT_DIR-relative smoke
  # subcommands keep working from the installed location.
  mkdir -p "$PREFIX/lib/uiai/scripts"
  cp -a "$REPO_DIR/scripts/." "$PREFIX/lib/uiai/scripts/"
  chmod +x "$PREFIX/lib/uiai/scripts/uiai"
else
  info "install scripts tree to $PREFIX/lib/uiai/scripts/"
fi
run mkdir -p "$PREFIX/bin"
info "writing CLI wrapper $PREFIX/bin/uiai"
write_file "$PREFIX/bin/uiai" <<EOF
#!/usr/bin/env bash
# uiai — CLI wrapper for the UIAI Engine (system install, managed by install-uiai.sh).
export UIAI_ENGINE_URL="\${UIAI_ENGINE_URL:-http://127.0.0.1:$PORT}"
exec "$PREFIX/lib/uiai/scripts/uiai" "\$@"
EOF
if [ "$DRY_RUN" != 1 ]; then chmod 755 "$PREFIX/bin/uiai"; fi

# --- 3. Service user -----------------------------------------------------
if id "$SERVICE_USER" >/dev/null 2>&1; then
  info "service user $SERVICE_USER already exists"
else
  info "creating service user $SERVICE_USER"
  run useradd --system --home-dir "$DATA_DIR" --shell /usr/sbin/nologin "$SERVICE_USER"
fi

# --- 4. Directories ------------------------------------------------------
run mkdir -p "$CONFIG_DIR" "$DATA_DIR/data" "$DATA_DIR/shares" "$DATA_DIR/profiles" "$DATA_DIR/devices" "$LOG_DIR"

# --- 5. Config (seed only; never clobber) -------------------------------
CONFIG_SRC="$REPO_DIR/config/config.example.yaml"
CONFIG_DEST="$CONFIG_DIR/config.yaml"
if [ -f "$CONFIG_DEST" ]; then
  info "preserving existing config $CONFIG_DEST"
else
  info "seeding config from $CONFIG_SRC"
  if [ "$DRY_RUN" != 1 ]; then
    cp "$CONFIG_SRC" "$CONFIG_DEST"
    # Point the seeded config at this installation's actual dirs/port.
    perl -pi -e "s|port: 7456|port: $PORT|; s|/var/lib/uiai-engine|$DATA_DIR|g; s|/var/log/uiai|$LOG_DIR|g" "$CONFIG_DEST"
    chmod 644 "$CONFIG_DEST"
  else
    printf '[dry-run] seed + adapt %s (port %s, dirs %s/%s)\n' "$CONFIG_DEST" "$PORT" "$DATA_DIR" "$LOG_DIR"
  fi
fi
run chown root:root "$CONFIG_DIR"
run chmod 755 "$CONFIG_DIR"

# --- 6. Ownership --------------------------------------------------------
run chown -R "$SERVICE_USER:$SERVICE_USER" "$DATA_DIR" "$LOG_DIR"

# --- 7. profile.d env for every account ----------------------------------
info "writing /etc/profile.d/uiai.sh"
write_file "/etc/profile.d/uiai.sh" <<EOF
# UIAI Engine — engine URL for every account (managed by install-uiai.sh).
export UIAI_ENGINE_URL="http://127.0.0.1:$PORT"
if [ -r "$CONFIG_DIR/api-key" ]; then
  export UIAI_API_KEY="\$(cat "$CONFIG_DIR/api-key")"
fi
EOF
if [ "$DRY_RUN" != 1 ]; then chmod 644 /etc/profile.d/uiai.sh; fi

# --- 8. systemd unit -----------------------------------------------------
UNIT="/etc/systemd/system/uiai-engine.service"
if command -v systemctl >/dev/null 2>&1; then
  if [ -f "$UNIT" ] && ! grep -q 'Managed by install-uiai.sh' "$UNIT"; then
    info "existing $UNIT is not installer-managed; preserving it"
  else
    info "writing systemd unit $UNIT"
    write_file "$UNIT" <<EOF
# Managed by install-uiai.sh (regenerated on reinstall; edit with care).
[Unit]
Description=UIAI Engine — agent-first browser + proof backend
After=network.target
Wants=network-online.target
StartLimitBurst=5
StartLimitIntervalSec=60

[Service]
Type=simple
User=$SERVICE_USER
Group=$SERVICE_USER
WorkingDirectory=$DATA_DIR
ExecStart=$PREFIX/bin/uiai-engine -config $CONFIG_DEST
Restart=always
RestartSec=3
Environment=HOME=$DATA_DIR
Environment=UIAI_OPERATOR_PROFILE_DIR=$DATA_DIR/profiles/operator
Environment=PATH=/usr/local/bin:/usr/bin:/bin

# Resource limits — Chrome pool uses hundreds of MB RSS under session workflows.
MemoryMax=2G
MemoryHigh=1500M
CPUQuota=300%
TasksMax=200
OOMScoreAdjust=300

KillSignal=SIGTERM
TimeoutStopSec=15
KillMode=control-group

RuntimeDirectory=uiai-engine
RuntimeDirectoryMode=0700

LimitNOFILE=4096
LimitCORE=0

# Security hardening (Chrome-safe subset; no_sandbox profiles require this).
ProtectKernelTunables=true
ProtectControlGroups=true
ProtectKernelModules=true
RestrictSUIDSGID=true

StandardOutput=journal
StandardError=journal
SyslogIdentifier=uiai-engine

[Install]
WantedBy=multi-user.target
EOF
    run systemctl daemon-reload
    run systemctl enable uiai-engine
  fi
else
  info "systemd not found; skipping unit. Run manually:"
  info "  $PREFIX/bin/uiai-engine -config $CONFIG_DEST"
fi

# --- 9. Start + health gate ---------------------------------------------
if [ "$NO_START" = 1 ]; then
  info "--no-start: skipping service start"
elif command -v systemctl >/dev/null 2>&1 && [ "$DRY_RUN" != 1 ]; then
  info "restarting uiai-engine"
  systemctl restart uiai-engine
  info "waiting for health on 127.0.0.1:$PORT ..."
  healthy=0
  for _ in $(seq 1 30); do
    if curl -fsS -o /dev/null "http://127.0.0.1:$PORT/health" 2>/dev/null; then
      healthy=1
      break
    fi
    sleep 2
  done
  if [ "$healthy" != 1 ]; then
    info "engine did not become healthy in 60s; recent journal:"
    journalctl -u uiai-engine -n 20 --no-pager || true
    exit 1
  fi
  info "engine healthy."
else
  info "service start skipped (dry-run)"
fi

info "install complete."
info "  binary:  $PREFIX/bin/uiai-engine"
info "  cli:     $PREFIX/bin/uiai"
info "  config:  $CONFIG_DEST"
info "  state:   $DATA_DIR"
info "  logs:    $LOG_DIR"
info "next: run 'uiai doctor' to verify the installation."