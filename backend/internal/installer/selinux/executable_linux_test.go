package selinux

import (
	"os"
	"os/exec"
	"testing"
)

func TestServiceExecutableLabelsOnlyDefaultType(t *testing.T) {
	for _, mode := range []string{"Disabled", "custom", "minimal", "policy", "failed"} {
		t.Run(mode, func(t *testing.T) {
			cmd := exec.Command("sh", "-c", ServiceExecutable()+`
set -eu
SUDO=''
getenforce() { echo "$MODE"; }
label=default_t
if [ "$MODE" = custom ]; then label=site_exec_t; fi
stat() { echo "system_u:object_r:$label:s0"; }
chcon() {
  [ "$*" = "-t bin_t -- ./app.test" ] || exit 2
  [ "$MODE" != failed ] || return 1
  label=bin_t
  echo changed
}
if [ "$MODE" = policy ]; then
  semanage() { [ "$*" = 'fcontext -a -f f -t bin_t \./app\.test' ] || exit 2; }
  matchpathcon() { echo system_u:object_r:default_t:s0; }
  restorecon() { label=bin_t; echo restored; }
else
  PATH=/nonexistent
fi
: > ./app.test
label_service_executable ./app.test
label_service_executable ./app.test
`)
			cmd.Dir = t.TempDir()
			cmd.Env = append(os.Environ(), "MODE="+mode)
			out, err := cmd.CombinedOutput()
			want := map[string]string{"minimal": "changed\n", "policy": "restored\n"}[mode]
			if (err != nil) != (mode == "failed") || string(out) != want {
				t.Fatalf("%s %v", out, err)
			}
		})
	}
}
