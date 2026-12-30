#!/usr/bin/env sh
set -eu

VERSION={{shq .Version}}
MODE={{shq .Mode}}
WORK_DIR={{shq .WorkDir}}
ARCHIVE={{shq .ArchivePath}}
JDK_ARCHIVE={{shq .JDKPath}}
INSTALL_ROOT={{shq .InstallRoot}}
PORT={{.Port}}
GRPC_PORT={{.GRPCPort}}
GRPC_RAFT_PORT={{.GRPCRaftPort}}
RAFT_PORT={{.RaftPort}}
JVM_XMS={{shq .JVMXMS}}
JVM_XMX={{shq .JVMXMX}}
JVM_XMN={{shq .JVMXMN}}
NACOS_USER={{shq .AdminUser}}
NACOS_PASSWORD={{shq .AdminPassword}}
DB_ENABLED={{if .Database.Enabled}}1{{else}}0{{end}}
DB_HOST={{shq .Database.Host}}
DB_PORT={{.Database.Port}}
DB_NAME={{shq .Database.Name}}
DB_USER={{shq .Database.User}}
DB_PASSWORD={{shq .Database.Password}}
VERIFY_ONLY={{if .VerifyOnly}}1{{else}}0{{end}}
EXISTING_PROPERTIES={{shq .ExistingProperties}}
SERVICE_USER="aifar-nacos"
SERVICE_NAME="aifar-nacos"
NACOS_HOME="$INSTALL_ROOT/nacos"
JDK_HOME="$INSTALL_ROOT/jdk"
SUDO=""
if [ "$(id -u)" != "0" ]; then
  SUDO="sudo -n"
fi

open_firewall_port() {
  PORT_VALUE="$1"
  if command -v firewall-cmd >/dev/null 2>&1 && $SUDO firewall-cmd --state >/dev/null 2>&1; then
    $SUDO firewall-cmd --add-port="${PORT_VALUE}/tcp" --permanent >/dev/null 2>&1 || true
    $SUDO firewall-cmd --reload >/dev/null 2>&1 || true
  fi
}

dump_nacos_diagnostics() {
  echo "Nacos systemd status"
  $SUDO systemctl --no-pager --full status "$SERVICE_NAME" || true
  $SUDO journalctl -u "$SERVICE_NAME" -n 120 --no-pager || true
  for LOG_FILE in "$NACOS_HOME/logs/start.out" "$NACOS_HOME/logs/nacos.log" "$NACOS_HOME/logs/config.log" "$NACOS_HOME/logs/naming-server.log"; do
    if [ -f "$LOG_FILE" ]; then
      echo "----- $LOG_FILE -----"
      $SUDO tail -n 120 "$LOG_FILE" || true
    fi
  done
}

nacos_is_ready() {
  curl -fsS --max-time 3 "http://127.0.0.1:$PORT/nacos/v1/console/health/readiness" >/dev/null 2>&1
}

nacos_access_token() {
  USERNAME="$1"
  PASSWORD="$2"
  RESPONSE="$(printf %s "$PASSWORD" | curl -fsS --max-time 5 -X POST "http://127.0.0.1:$PORT/nacos/v1/auth/users/login" \
    --data-urlencode "username=$USERNAME" \
    --data-urlencode 'password@-' 2>/dev/null || true)"
  printf "%s" "$RESPONSE" | sed -n 's/.*"accessToken"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p'
}

nacos_user_url() {
  TOKEN="$1"
  URL="http://127.0.0.1:$PORT/nacos/v1/auth/users"
  if [ -n "$TOKEN" ]; then
    URL="$URL?accessToken=$TOKEN"
  fi
  printf "%s" "$URL"
}

nacos_create_user() {
  TOKEN="$1"
  printf %s "$NACOS_PASSWORD" | curl -fsS --max-time 5 -X POST "$(nacos_user_url "$TOKEN")" \
    --data-urlencode "username=$NACOS_USER" \
    --data-urlencode 'password@-' >/dev/null 2>&1
}

nacos_update_user() {
  TOKEN="$1"
  printf %s "$NACOS_PASSWORD" | curl -fsS --max-time 5 -X PUT "$(nacos_user_url "$TOKEN")" \
    --data-urlencode "username=$NACOS_USER" \
    --data-urlencode 'newPassword@-' >/dev/null 2>&1
}

nacos_try_configure_admin_user() {
  TOKEN="$(nacos_access_token "$NACOS_USER" "$NACOS_PASSWORD")"
  [ -n "$TOKEN" ] && return 0
  [ "$VERIFY_ONLY" = 0 ] || return 1

  # 2.4+ ships with no admin row. This endpoint only initializes a new admin.
  if [ "$ADMIN_INITIALIZED" = 0 ] && printf %s "$NACOS_PASSWORD" | curl -fsS --max-time 5 \
      -X POST "http://127.0.0.1:$PORT/nacos/v1/auth/users/admin" \
      --data-urlencode 'password@-' >/dev/null 2>&1; then
    ADMIN_INITIALIZED=1
    return 1
  fi
  if [ "$ADMIN_INITIALIZED" = 1 ]; then
    [ "$NACOS_USER" != nacos ] || return 1
    TOKEN="$(nacos_access_token nacos "$NACOS_PASSWORD")"
    [ -n "$TOKEN" ] && nacos_create_user "$TOKEN" || true
    return 1
  fi

  TOKEN="$(nacos_access_token nacos nacos)"
  if [ -z "$TOKEN" ]; then
    nacos_create_user "" || return 1
  elif [ "$NACOS_USER" = "nacos" ]; then
    nacos_update_user "$TOKEN" || true
  else
    nacos_create_user "$TOKEN" || nacos_update_user "$TOKEN" || true
  fi

  TOKEN="$(nacos_access_token "$NACOS_USER" "$NACOS_PASSWORD")"
  [ -n "$TOKEN" ]
}

configure_nacos_admin_user() {
  ADMIN_INITIALIZED=0
  [ -n "$NACOS_USER" ] || { echo "Nacos admin user is required"; exit 1; }
  [ -n "$NACOS_PASSWORD" ] || { echo "Nacos admin password is required"; exit 1; }
  command -v curl >/dev/null 2>&1 || { echo "curl is required to configure Nacos credentials"; exit 1; }

  for i in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19 20 21 22 23 24 25 26 27 28 29 30 31 32 33 34 35 36 37 38 39 40 41 42 43 44 45 46 47 48 49 50 51 52 53 54 55 56 57 58 59 60; do
    if nacos_try_configure_admin_user; then
      return 0
    fi
    case "$i" in
      1|10|20|30|40|50|60)
        echo "waiting for Nacos auth API to accept credential configuration ($i/60)"
        ;;
    esac
    sleep 2
  done

  echo "unable to authenticate to Nacos for credential configuration"
  exit 1
}

echo "checking Nacos install commands"
command -v tar >/dev/null 2>&1 || { echo "tar is required"; exit 1; }
command -v find >/dev/null 2>&1 || { echo "find is required"; exit 1; }
command -v curl >/dev/null 2>&1 || { echo "curl is required"; exit 1; }
if [ "$MODE" = "cluster" ] && [ "$DB_ENABLED" != "1" ]; then
  echo "Nacos cluster mode requires MySQL database configuration"
  exit 1
fi

echo "preparing Nacos install directories"
$SUDO systemctl disable --now "$SERVICE_NAME" >/dev/null 2>&1 || true
$SUDO mkdir -p "$INSTALL_ROOT" "$WORK_DIR/unpacked-nacos" "$WORK_DIR/unpacked-jdk" /etc/systemd/system

echo "extracting JDK archive"
rm -rf "$WORK_DIR/unpacked-jdk"/*
tar -xzf "$JDK_ARCHIVE" -C "$WORK_DIR/unpacked-jdk"
JDK_SRC="$(find "$WORK_DIR/unpacked-jdk" -mindepth 1 -maxdepth 1 -type d | sort | head -n 1)"
if [ -z "$JDK_SRC" ] || [ ! -x "$JDK_SRC/bin/java" ]; then
  echo "JDK java binary not found after extraction"
  exit 1
fi

echo "extracting Nacos archive"
rm -rf "$WORK_DIR/unpacked-nacos"/*
tar -xzf "$ARCHIVE" -C "$WORK_DIR/unpacked-nacos"
NACOS_SRC="$(find "$WORK_DIR/unpacked-nacos" -type d -name nacos | sort | head -n 1)"
if [ -z "$NACOS_SRC" ] || [ ! -x "$NACOS_SRC/bin/startup.sh" ]; then
  echo "Nacos startup script not found after extraction"
  exit 1
fi

echo "installing Nacos files"
$SUDO rm -rf "$NACOS_HOME" "$JDK_HOME"
$SUDO mkdir -p "$NACOS_HOME" "$JDK_HOME"
$SUDO cp -a "$NACOS_SRC"/. "$NACOS_HOME"/
$SUDO cp -a "$JDK_SRC"/. "$JDK_HOME"/
{{ serviceExecutable }}
label_service_executable "$NACOS_HOME/bin/startup.sh" "$JDK_HOME/bin/java"

NOLOGIN="/sbin/nologin"
if [ -x "/usr/sbin/nologin" ]; then
  NOLOGIN="/usr/sbin/nologin"
fi
if ! id "$SERVICE_USER" >/dev/null 2>&1; then
  $SUDO useradd --system --home-dir "$INSTALL_ROOT" --shell "$NOLOGIN" "$SERVICE_USER"
fi

echo "writing Nacos application properties"
APP_PROPS="$NACOS_HOME/conf/application.properties"
if [ -n "$EXISTING_PROPERTIES" ]; then
  $SUDO install -m 0600 "$EXISTING_PROPERTIES" "$APP_PROPS"
else
TMP_PROPS="$WORK_DIR/application.properties"
if [ -f "$APP_PROPS" ]; then
  sed '/^# AIFAR BEGIN$/,/^# AIFAR END$/d' "$APP_PROPS" > "$TMP_PROPS"
else
  : > "$TMP_PROPS"
fi
cat >> "$TMP_PROPS" <<CONF
# AIFAR BEGIN
server.port=$PORT
nacos.core.auth.enabled=true
nacos.core.auth.server.identity.key=aifar
nacos.core.auth.server.identity.value=aifar
nacos.core.auth.plugin.nacos.token.secret.key=Rm9yQWlmYXJPZmZsaW5lRGVwbG95bWVudE9ubHkzMkJ5dGVz
CONF
if [ "$DB_ENABLED" = "1" ]; then
  cat >> "$TMP_PROPS" <<CONF
spring.sql.init.platform=mysql
db.num=1
db.url.0=jdbc:mysql://$DB_HOST:$DB_PORT/$DB_NAME?characterEncoding=utf8&connectTimeout=1000&socketTimeout=3000&autoReconnect=true&useSSL=false&allowPublicKeyRetrieval=true&serverTimezone=Asia/Shanghai
db.user.0=$DB_USER
db.password.0=$DB_PASSWORD
CONF
fi
cat >> "$TMP_PROPS" <<CONF
# AIFAR END
CONF
$SUDO install -m 0644 "$TMP_PROPS" "$APP_PROPS"
fi

if [ "$MODE" = "cluster" ]; then
  echo "writing Nacos cluster.conf"
  cat > "$WORK_DIR/cluster.conf" <<CONF
{{range .ClusterNodes}}{{.Host}}:{{.Port}}
{{end}}CONF
  $SUDO install -m 0644 "$WORK_DIR/cluster.conf" "$NACOS_HOME/conf/cluster.conf"
else
  $SUDO rm -f "$NACOS_HOME/conf/cluster.conf"
fi

echo "writing Nacos systemd unit"
$SUDO chown -R "$SERVICE_USER:$SERVICE_USER" "$INSTALL_ROOT"
{{if .Database.Enabled}}
$SUDO runuser -u "$SERVICE_USER" -- sh -s -- "$INSTALL_ROOT" <<'PREPARE_DB_WAIT'
{{prepareDBWait}}
PREPARE_DB_WAIT
{{end}}
cat > "$WORK_DIR/$SERVICE_NAME.service" <<SERVICE
[Unit]
Description=AIFAR Nacos service
After=network-online.target
{{if .Database.Enabled}}After=aifar-mysql.service aifar-mysql-router.service
{{end}}Wants=network-online.target

[Service]
Type=forking
User=$SERVICE_USER
Group=$SERVICE_USER
WorkingDirectory=$NACOS_HOME
Environment=JAVA_HOME=$JDK_HOME
Environment=JVM_XMS=$JVM_XMS
Environment=JVM_XMX=$JVM_XMX
Environment=JVM_XMN=$JVM_XMN
Environment="CUSTOM_NACOS_MEMORY=-Xms$JVM_XMS -Xmx$JVM_XMX -Xmn$JVM_XMN"
{{if .Database.Enabled}}TimeoutStartSec=240
ExecStartPre=$JDK_HOME/bin/java -Xmx48m -cp $NACOS_HOME/bin/aifar-db-wait:$NACOS_HOME/bin/aifar-db-wait/mysql.jar WaitDatabase $APP_PROPS
RuntimeDirectory=aifar-nacos
RuntimeDirectoryMode=0750
PIDFile=/run/aifar-nacos/main.pid
ExecStart=/bin/bash $NACOS_HOME/bin/aifar-start.sh -m $MODE
{{else}}ExecStart=$NACOS_HOME/bin/startup.sh -m $MODE
{{end}}# Let systemd send SIGTERM only to this unit. The JVM can exit with 128 + SIGTERM.
SuccessExitStatus=143
Restart={{if .Database.Enabled}}always{{else}}on-failure{{end}}
RestartSec=5
LimitNOFILE=65536

[Install]
WantedBy=multi-user.target
SERVICE
$SUDO install -m 0644 "$WORK_DIR/$SERVICE_NAME.service" "/etc/systemd/system/$SERVICE_NAME.service"

echo "enabling and starting Nacos"
$SUDO systemctl daemon-reload
if ! $SUDO systemctl enable "$SERVICE_NAME"; then
  echo "Nacos service failed to enable"
  dump_nacos_diagnostics
  exit 1
fi
START_FAILED=0
if ! $SUDO systemctl restart "$SERVICE_NAME"; then
  START_FAILED=1
  echo "Nacos service start command returned non-zero; waiting for readiness before failing"
fi

echo "waiting for Nacos readiness"
READY=0
PORT_LISTENING=0
for i in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19 20 21 22 23 24 25 26 27 28 29 30; do
  if nacos_is_ready; then
    READY=1
    break
  fi
  if command -v ss >/dev/null 2>&1 && ss -lnt | awk '{print $4}' | grep -Eq "(:|\\.)$PORT$"; then
    PORT_LISTENING=1
  fi
  sleep 2
done
if [ "$READY" != "1" ] && [ "$PORT_LISTENING" = "1" ]; then
  echo "Nacos readiness endpoint is not healthy yet, but port $PORT is listening; continuing to credential retries"
  READY=1
fi
if [ "$READY" != "1" ]; then
  echo "Nacos is not reachable after installation"
  if [ "$START_FAILED" = "1" ]; then
    echo "Nacos service start command also returned non-zero"
  fi
  dump_nacos_diagnostics
  exit 1
fi

if [ -z "$EXISTING_PROPERTIES" ]; then
  configure_nacos_admin_user
fi

open_firewall_port "$PORT"
open_firewall_port "$GRPC_PORT"
open_firewall_port "$GRPC_RAFT_PORT"
open_firewall_port "$RAFT_PORT"
"$JDK_HOME/bin/java" -version 2>&1 | head -n 1
echo "Nacos $VERSION installed in $MODE mode on port $PORT"
