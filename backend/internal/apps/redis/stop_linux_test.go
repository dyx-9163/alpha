package redis

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestRedisSystemctl(t *testing.T) {
	const old = "ExecStop=/aifar/apps/redis/bin/redis-cli -p 6379 shutdown"
	for _, tc := range []struct {
		name, unit, action, hook, expected string
		fail                               bool
	}{
		{"new", "aifar-redis", "disable", "", "disable --now aifar-redis", false},
		{"legacy", "aifar-redis", "disable", old, "daemon-reload\ndisable --now aifar-redis\ndaemon-reload", false},
		{"port", "aifar-redis-6379", "restart", old, "daemon-reload\nrestart aifar-redis-6379\ndaemon-reload", false},
		{"custom", "aifar-redis", "restart", "ExecStop=/custom", "restart aifar-redis", false},
		{"multiple", "aifar-redis", "restart", old + "\nExecStop=/custom", "restart aifar-redis", false},
		{"missing", "aifar-redis", "disable", "", "", false},
		{"sentinel", "aifar-redis-sentinel", "disable", old, "", true},
		{"failure", "aifar-redis", "disable", old, "daemon-reload\ndisable --now aifar-redis\ndaemon-reload", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			script := strings.ReplaceAll(StopHelper(), "/run/systemd/system", "./units") + `
SUDO=
systemctl() {
 case "$1" in
 show) if [ "$scenario" = missing ]; then echo not-found; else echo loaded; fi ;;
 cat) echo 'ExecStart=/aifar/apps/redis/bin/redis-server /etc/redis.conf'; echo "$hook" ;;
 daemon-reload) echo "$*" ;;
 disable|restart)
   if [ -d units ]; then
     grep -qx 'ExecStop=' units/*/*.conf && grep -qx 'KillMode=mixed' units/*/*.conf && grep -qx 'KillSignal=SIGTERM' units/*/*.conf || return 2
   fi
   echo "$*"
   [ "$scenario" != failure ] ;;
 *) return 3 ;;
 esac
}
redis_systemctl "$1" "$2"
`
			cmd := exec.Command("sh", "-euc", script, "test", tc.unit, tc.action)
			cmd.Dir = t.TempDir()
			cmd.Env = append(os.Environ(), "scenario="+tc.name, "hook="+tc.hook)
			out, err := cmd.CombinedOutput()
			if (err != nil) != tc.fail || strings.TrimSpace(string(out)) != tc.expected {
				t.Fatalf("calls %q, err %v", out, err)
			}
			if files, err := os.ReadDir(cmd.Dir + "/units/" + tc.unit + ".service.d"); len(files) != 0 || (err != nil && !os.IsNotExist(err)) {
				t.Fatalf("override cleanup: %v %v", files, err)
			}
		})
	}
}
