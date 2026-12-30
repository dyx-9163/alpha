package nacos

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestInstallNacosScriptRendersClusterConfig(t *testing.T) {
	script, err := installNacosScript(InstallScriptRequest{
		Version:       "2.4.3",
		Mode:          "cluster",
		WorkDir:       "/aifar/apps/_work/nacos",
		ArchivePath:   "/aifar/apps/_work/nacos/nacos-server-2.4.3.tar.gz",
		JDKPath:       "/aifar/apps/_work/nacos/jdk.tar.gz",
		InstallRoot:   "/aifar/apps/nacos",
		Port:          8848,
		GRPCPort:      9848,
		GRPCRaftPort:  9849,
		RaftPort:      7848,
		JVMXMS:        "512m",
		JVMXMX:        "512m",
		JVMXMN:        "256m",
		AdminUser:     "nacos",
		AdminPassword: "nacos",
		Database:      DatabaseOptions{Enabled: true, Host: "192.168.1.10", Port: 3306, Name: "nacos_config", User: "nacos", Password: "secret"},
		ClusterNodes:  []NacosClusterNode{{Host: "10.0.0.1", Port: 8848}, {Host: "10.0.0.2", Port: 8848}, {Host: "10.0.0.3", Port: 8848}},
	})
	if err != nil {
		t.Fatalf("installNacosScript returned error: %v", err)
	}
	for _, want := range []string{
		"10.0.0.1:8848",
		"nacos.core.auth.enabled=true",
		"spring.sql.init.platform=mysql",
		"allowPublicKeyRetrieval=true",
		"configure_nacos_admin_user",
		"nacos_try_configure_admin_user",
		"nacos_create_user",
		"nacos_update_user",
		"waiting for Nacos auth API to accept credential configuration",
		"/v1/auth/users/admin",
		"label_service_executable",
		"Environment=\"CUSTOM_NACOS_MEMORY=-Xms$JVM_XMS -Xmx$JVM_XMX -Xmn$JVM_XMN\"",
		"ExecStart=/bin/bash $NACOS_HOME/bin/aifar-start.sh -m $MODE",
		"RuntimeDirectory=aifar-nacos",
		"PIDFile=/run/aifar-nacos/main.pid",
		"After=aifar-mysql.service aifar-mysql-router.service",
		"ExecStartPre=$JDK_HOME/bin/java",
		"WaitDatabase $APP_PROPS",
		"SELECT @@global.read_only, @@global.super_read_only",
		"SELECT 1 FROM config_info LIMIT 0",
		"Restart=always",
		"SuccessExitStatus=143",
		"Nacos cluster mode requires MySQL database configuration",
		"systemctl restart \"$SERVICE_NAME\"",
		"dump_nacos_diagnostics",
		"Nacos readiness endpoint is not healthy yet, but port $PORT is listening; continuing to credential retries",
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("rendered script missing %q", want)
		}
	}
	if strings.Contains(script, "ExecStop=") {
		t.Fatal("systemd must stop only its own Nacos processes")
	}
	if strings.Index(script, "ExecStartPre=") > strings.Index(script, "ExecStart=") || strings.Contains(script[strings.Index(script, "[Service]"):], "secret") {
		t.Fatal("unit must wait for the configured DB without embedding credentials")
	}
	if strings.Contains(script, `if [ "$NACOS_USER" = "nacos" ] && [ "$NACOS_PASSWORD" = "nacos" ]; then`) {
		t.Fatalf("default Nacos credentials must still be verified after install")
	}
	if strings.Contains(script, "Nacos readiness is OK, continuing") || strings.Contains(script, "mysql-schema.sql") {
		t.Fatal("a node must not replay schema or ignore an authentication failure")
	}
}

func TestInstallNacosScriptAllowsLocalStandaloneStorage(t *testing.T) {
	script, err := installNacosScript(InstallScriptRequest{
		Version:       "2.4.3",
		Mode:          "standalone",
		WorkDir:       "/aifar/apps/_work/nacos",
		ArchivePath:   "/aifar/apps/_work/nacos/nacos-server-2.4.3.tar.gz",
		JDKPath:       "/aifar/apps/_work/nacos/jdk.tar.gz",
		InstallRoot:   "/aifar/apps/nacos",
		Port:          8848,
		GRPCPort:      9848,
		GRPCRaftPort:  9849,
		RaftPort:      7848,
		JVMXMS:        "512m",
		JVMXMX:        "512m",
		JVMXMN:        "256m",
		AdminUser:     "ops",
		AdminPassword: "Nacos.123",
		Database:      DatabaseOptions{Enabled: false, Source: databaseSourceLocal},
		ClusterNodes:  []NacosClusterNode{{Host: "10.0.0.1", Port: 8848}, {Host: "10.0.0.2", Port: 8848}, {Host: "10.0.0.3", Port: 8848}},
	})
	if err != nil {
		t.Fatalf("installNacosScript returned error: %v", err)
	}
	for _, expected := range []string{
		"MODE='standalone'",
		"DB_ENABLED=0",
		"VERIFY_ONLY=0",
		`if [ "$DB_ENABLED" = "1" ]; then`,
		`$SUDO rm -f "$NACOS_HOME/conf/cluster.conf"`,
	} {
		if !strings.Contains(script, expected) {
			t.Fatalf("standalone local storage script should contain %q", expected)
		}
	}
	if !strings.Contains(script, "ExecStart=$NACOS_HOME/bin/startup.sh -m $MODE") || strings.Contains(script, "PIDFile=") || strings.Contains(script, "WaitDatabase") || strings.Contains(script, "ExecStartPre=") || !strings.Contains(script, "Restart=on-failure") {
		t.Fatal("local storage must not depend on MySQL or JDBC")
	}
	if !strings.Contains(script, "NACOS_USER='ops'") || !strings.Contains(script, "NACOS_PASSWORD='Nacos.123'") {
		t.Fatalf("script should render custom Nacos credentials")
	}
}

func TestCheckNacosScriptPrefersReachabilityBeforeSystemd(t *testing.T) {
	script, err := checkNacosScript(CheckScriptRequest{
		InstallRoot: "/aifar/apps/nacos",
		Port:        8848,
	})
	if err != nil {
		t.Fatalf("checkNacosScript returned error: %v", err)
	}
	readinessIndex := strings.Index(script, "/nacos/v1/console/health/readiness")
	portIndex := strings.Index(script, "Nacos port is listening")
	systemdIndex := strings.Index(script, "systemctl is-active")
	if readinessIndex < 0 || portIndex < 0 || systemdIndex < 0 {
		t.Fatalf("check script missing readiness, port, or systemd checks:\n%s", script)
	}
	if readinessIndex > systemdIndex || portIndex > systemdIndex {
		t.Fatalf("check script should verify HTTP/port reachability before systemd status:\n%s", script)
	}
}

func TestNacosLauncherTracksOnlyJava(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux procfs")
	}
	_, body, ok := strings.Cut(prepareDBWait, "<<'LAUNCH'\n")
	wrapper, _, end := strings.Cut(body, "\nLAUNCH\n")
	if !ok || !end {
		t.Fatal("missing launcher")
	}
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	if err := os.Mkdir(bin, 0700); err != nil {
		t.Fatal(err)
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(python, filepath.Join(bin, "java")); err != nil {
		t.Fatal(err)
	}
	launch := filepath.Join(bin, "aifar-start.sh")
	if err = os.WriteFile(launch, []byte(wrapper), 0600); err != nil {
		t.Fatal(err)
	}
	run := func(startup string) error {
		if err := os.WriteFile(filepath.Join(bin, "startup.sh"), []byte(startup), 0600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("bash", launch, "-m", "cluster")
		cmd.Env = append(os.Environ(), "JAVA_HOME="+root, "RUNTIME_DIRECTORY="+root)
		return cmd.Run()
	}
	if run("true") == nil || run("/bin/true &\n") == nil {
		t.Fatal("accepted missing JVM")
	}
	if _, err := os.Stat(filepath.Join(root, "main.pid")); !os.IsNotExist(err) {
		t.Fatal("published invalid pid")
	}
	if err := run(`[[ "$1" == -m && "$2" == cluster ]] || exit 1
echo starting &
nohup "$JAVA_HOME/bin/java" -c 'import time; time.sleep(2)' >/dev/null 2>&1 &
echo "$!" > "$RUNTIME_DIRECTORY/expected"
`); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(root, "main.pid"))
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(filepath.Join(root, "expected"))
	if err != nil || len(want) == 0 || string(got) != string(want) {
		t.Fatalf("pid %q, want %q (%v)", got, want, err)
	}
}
