package mysql

import (
	"strings"
	"testing"
)

func TestReplacementShellCompatibility(t *testing.T) {
	for _, unsupported := range []string{"Object.entries(set.topology)", "interactive:", "waitRecovery:"} {
		if strings.Contains(mysqlReplacementShell, unsupported) {
			t.Errorf("replacement uses incompatible MySQL Shell syntax %q", unsupported)
		}
	}
	for _, required := range []string{"Object.keys(set.topology)", "set.topology[label]", "shell.options.useWizards = false", "recoveryMethod: 'clone'", "WAIT_FOR_EXECUTED_GTID_SET"} {
		if !strings.Contains(mysqlReplacementShell, required) {
			t.Errorf("missing replacement behavior %q", required)
		}
	}
}
