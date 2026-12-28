package nacos

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestBundledClientOnlyImportsEmptyDatabase(t *testing.T) {
	for _, state := range []string{"missing", "empty", "existing", "partial", "denied"} {
		t.Run(state, func(t *testing.T) {
			dir := t.TempDir()
			client := filepath.Join(dir, "mysql/mysql/bin/mysql")
			if err := os.MkdirAll(filepath.Dir(client), 0700); err != nil {
				t.Fatal(err)
			}
			fake := `#!/bin/sh
set -eu
test "$MYSQL_PWD" = fixture
case "$*" in
  *information_schema*) [ "$STATE" != denied ] || exit 1; if [ "$STATE" = missing ]; then echo 0; else echo 1; fi ;;
  *"CREATE DATABASE"*) echo create ;;
  *"SHOW TABLES"*) case "$STATE" in existing|partial) echo users;; esac ;;
  *"SELECT 1 FROM"*) [ "$STATE" != partial ] ;;
  *) cat ;;
esac`
			if err := os.WriteFile(client, []byte(fake), 0700); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("sh", "-c", "tar() { echo import; }\n"+schemaScript, "sh", "archive", dir, "host", "3306", "nacos", "user", "fixture")
			cmd.Env = append(os.Environ(), "STATE="+state)
			out, err := cmd.CombinedOutput()
			if (err != nil) != (state == "partial" || state == "denied") || strings.Contains(string(out), "import") != (state == "empty" || state == "missing") || strings.Contains(string(out), "create") != (state == "missing") {
				t.Fatalf("unexpected schema action: %s %v", out, err)
			}
		})
	}
}

func TestAdminBootstrapRequiresLogin(t *testing.T) {
	script, err := installNacosScript(InstallScriptRequest{})
	if err != nil {
		t.Fatal(err)
	}
	start, end := strings.Index(script, "nacos_is_ready()"), strings.Index(script, "echo \"checking Nacos install commands\"")
	if start < 0 || end <= start {
		t.Fatal("missing auth helpers")
	}
	for _, mode := range []string{"leader", "follower", "rejected", "existing"} {
		t.Run(mode, func(t *testing.T) {
			cmd := exec.Command("sh", "-c", script[start:end]+`
set -eu
PORT=8848 NACOS_USER=nacos NACOS_PASSWORD=fixture VERIFY_ONLY=0
if [ "$MODE" = follower ]; then VERIFY_ONLY=1; fi
sleep() { :; }
curl() {
  case "$*" in
    *users/admin*) touch initialized ;;
    *users/login*) if [ "$MODE" = existing ] || { [ "$MODE" = leader ] && [ -f initialized ]; }; then echo '{"accessToken":"ok"}'; else return 1; fi ;;
    *readiness*) return 0 ;;
    *) return 1 ;;
  esac
}
configure_nacos_admin_user`)
			cmd.Dir = t.TempDir()
			cmd.Env = append(os.Environ(), "MODE="+mode)
			out, err := cmd.CombinedOutput()
			_, statErr := os.Stat(filepath.Join(cmd.Dir, "initialized"))
			if (err == nil) != (mode == "leader" || mode == "existing") || (statErr == nil) != (mode == "leader" || mode == "rejected") {
				t.Fatalf("unexpected bootstrap: %s %v", out, err)
			}
		})
	}
}
