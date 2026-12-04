#!/usr/bin/env bash
# Build the bridge and install it as a systemd --user service.
# Env: LISTEN (:8902), UPSTREAM (https://api.ccode.si), DASH_PASS, BINDIR (~/.local/bin)
set -euo pipefail

BINDIR=${BINDIR:-$HOME/.local/bin}
LISTEN=${LISTEN:-:8902}
UPSTREAM=${UPSTREAM:-https://api.ccode.si}
DASH_PASS=${DASH_PASS:-}
UNIT_DIR=$HOME/.config/systemd/user
UNIT=$UNIT_DIR/ccode-si-bridge.service

cd "$(dirname "$0")"

command -v go >/dev/null || { echo "Go not found. Install Go 1.22+ first." >&2; exit 1; }
go build -o ccode-proxy .
mkdir -p "$BINDIR"
install -m 0755 ccode-proxy "$BINDIR/ccode-proxy"

mkdir -p "$UNIT_DIR"
env_line="Environment=LISTEN=$LISTEN"
[ -n "$DASH_PASS" ] && env_line="$env_line"$'\n'"Environment=DASH_PASS=$DASH_PASS"

cat >"$UNIT" <<EOF
[Unit]
Description=ccode.si bridge (User-Agent rewrite + model list for OpenAI-compatible clients)
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
ExecStart=$BINDIR/ccode-proxy
Environment=UPSTREAM=$UPSTREAM
$env_line
Restart=always
RestartSec=3

[Install]
WantedBy=default.target
EOF

systemctl --user daemon-reload
systemctl --user enable --now ccode-si-bridge.service

echo
echo "installed: $BINDIR/ccode-proxy"
echo "unit:      $UNIT"
echo "listening: $LISTEN"
echo "dashboard: http://127.0.0.1:${LISTEN##*:}/"
systemctl --user --no-pager --lines=0 status ccode-si-bridge.service || true
