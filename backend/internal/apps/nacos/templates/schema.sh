#!/usr/bin/env sh
set -eu
archive=$1
client="$2/mysql/mysql/bin/mysql"
host=$3 port=$4 database=$5 user=$6
password=$7
case "$database" in ''|*[!A-Za-z0-9_]*) exit 1 ;; esac
if [ ! -x "$client" ]; then
  client="$(command -v mysql)"
fi
sql() {
  MYSQL_PWD="$password" "$client" --no-defaults --protocol=TCP --connect-timeout=10 --batch --skip-column-names \
    --host="$host" --port="$port" --user="$user" "$@"
}

# Never replay the archive's DDL over a populated or partially initialized database.
exists="$(sql -e "SELECT COUNT(*) FROM information_schema.schemata WHERE schema_name='$database'")"
if [ "$exists" = 0 ]; then
  sql -e "CREATE DATABASE IF NOT EXISTS \`$database\` DEFAULT CHARACTER SET utf8mb4 COLLATE utf8mb4_general_ci"
fi
tables="$(sql "$database" -e 'SHOW TABLES')"
if [ -z "$tables" ]; then
  umask 077
  schema="$(mktemp)"
  trap 'rm -f -- "$schema"' EXIT
  tar -xOzf "$archive" nacos/conf/mysql-schema.sql > "$schema"
  test -s "$schema"
  sql "$database" < "$schema"
fi
sql "$database" -e 'SELECT 1 FROM config_info LIMIT 0; SELECT 1 FROM users LIMIT 0; SELECT 1 FROM roles LIMIT 0; SELECT 1 FROM permissions LIMIT 0;'
