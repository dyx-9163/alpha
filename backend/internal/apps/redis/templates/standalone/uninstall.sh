#!/usr/bin/env sh
set -eu

VERSION={{shq .Version}}
INSTALL_ROOT={{shq .InstallRoot}}
LEGACY_INSTALL_ROOT={{shq .LegacyInstallRoot}}
PORT={{.Port}}
SERVICE_NAME="aifar-redis"
LEGACY_SERVICE_NAME="aifar-redis-$PORT"
SUDO=""
if [ "$(id -u)" != "0" ]; then
  SUDO="sudo -n"
fi

echo "stopping Redis service"
{{ redisStopHelper }}
redis_systemctl "$SERVICE_NAME" disable
redis_systemctl "$LEGACY_SERVICE_NAME" disable

echo "removing Redis systemd unit"
$SUDO rm -f "/etc/systemd/system/$SERVICE_NAME.service"
$SUDO rm -f "/etc/systemd/system/$LEGACY_SERVICE_NAME.service"
$SUDO systemctl daemon-reload >/dev/null 2>&1 || true

for ROOT in "$INSTALL_ROOT" "$LEGACY_INSTALL_ROOT"; do
  echo "removing Redis install root: $ROOT"
  if [ -n "$ROOT" ] && [ "$ROOT" != "/" ] && [ -d "$ROOT" ]; then
    $SUDO rm -rf "$ROOT"
  else
    echo "Redis install root does not exist, skip"
  fi
done

REDIS_ROOT="$(dirname "$INSTALL_ROOT")"
rmdir "$REDIS_ROOT" >/dev/null 2>&1 || true

echo "Redis deployed service removed: $VERSION on port $PORT"
