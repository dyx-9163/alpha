package mysql

import (
	"strings"
	"testing"
)

func TestFinalReplacementCheckCannotReconfigureCluster(t *testing.T) {
	for _, required := range []string{
		"if (phase === 'finish' && !members[target])",
		"if (phase === 'finish' && members[old])",
		"if (phase === 'verify')",
		"WHERE MEMBER_ID = @@GLOBAL.server_uuid",
		"local[0] !== 'SECONDARY' || local[1] !== 'ONLINE'",
		"if (!members[target] || members[old])",
	} {
		if !strings.Contains(mysqlReplacementShell, required) {
			t.Errorf("missing final verification guard %q", required)
		}
	}
}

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
