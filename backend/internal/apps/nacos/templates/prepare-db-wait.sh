#!/usr/bin/env sh
# Run as the Nacos service user, using only the installed JDK and Nacos bundle.
set -eu
root=$1
jdk="$root/jdk/bin"
home="$root/nacos"
jarfile="$home/target/nacos-server.jar"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
(
  cd "$tmp"
  driver=$("$jdk/jar" tf "$jarfile" | grep -E '^BOOT-INF/lib/mysql-connector-(j|java)-[0-9][A-Za-z0-9.-]*\.jar$')
  [ "$(printf '%s\n' "$driver" | wc -l)" -eq 1 ] && [ -n "$driver" ] || exit 1
  "$jdk/jar" xf "$jarfile" "$driver"
  cat > WaitDatabase.java <<'JAVA'
import java.io.*;
import java.util.Properties;
import java.sql.*;

public class WaitDatabase {
    public static void main(String[] args) throws Exception {
        Properties p = new Properties();
        try (InputStream in = new FileInputStream(args[0])) {
            p.load(in);
        }
        String url = p.getProperty("db.url.0", "");
        if (!url.startsWith("jdbc:mysql:")) throw new IOException("Missing Nacos MySQL URL");
        DriverManager.setLoginTimeout(5);
        for (int attempt = 0; attempt < 60; attempt++) {
            try (Connection db = DriverManager.getConnection(url, p.getProperty("db.user.0", p.getProperty("db.user")),
                        p.getProperty("db.password.0", p.getProperty("db.password")));
                 Statement stmt = db.createStatement()) {
                stmt.setQueryTimeout(5);
                try (ResultSet rs = stmt.executeQuery("SELECT @@global.read_only, @@global.super_read_only")) {
                    if (rs.next() && !rs.getBoolean(1) && !rs.getBoolean(2)) {
                        stmt.execute("SELECT 1 FROM config_info LIMIT 0");
                        System.out.println("Nacos database ready");
                        return;
                    }
                }
            } catch (SQLException unavailable) {
                // JDBC errors can include the connection URL or credentials.
            }
            if (attempt % 10 == 0) System.out.println("Waiting for writable Nacos database");
            Thread.sleep(3000);
        }
        throw new SQLException("Nacos database is not ready");
    }
}
JAVA
  "$jdk/javac" -J-Xmx64m -proc:none WaitDatabase.java
  dest="$home/bin/aifar-db-wait"
  mkdir -p "$dest"
  install -m 0644 "$driver" "$dest/mysql.jar"
  install -m 0644 WaitDatabase.class "$dest/WaitDatabase.class"
  cat > aifar-start.sh <<'LAUNCH'
#!/bin/bash
# Keep $0 in the vendor bin directory so startup.sh resolves BASE_DIR.
: "${RUNTIME_DIRECTORY:?}" "${JAVA_HOME:?}"
aifar_java="$JAVA_HOME/bin/java"
source "$(dirname "$0")/startup.sh" "$@" || exit 1
# The vendor script backgrounds both a log write and nohup java, in that order.
pid=$!
[[ "$pid" =~ ^[1-9][0-9]*$ ]] || exit 1
for ((i=0; i<100; i++)); do
    if [[ /proc/$pid/exe -ef "$aifar_java" ]]; then
        printf '%s\n' "$pid" > "$RUNTIME_DIRECTORY/main.pid" || exit 1
        exit 0
    fi
    kill -0 "$pid" 2>/dev/null || break
    sleep 0.1
done
exit 1
LAUNCH
  install -m 0644 aifar-start.sh "$home/bin/aifar-start.sh"
)
