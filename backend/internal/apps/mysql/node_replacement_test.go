package mysql

import (
	"strings"
	"testing"
)

func TestRouterReadinessAndFinalChecksVerifyBothRoutes(t *testing.T) {
	for _, check := range []string{
		"actual[0] !== primaryId || Number(actual[1]) !== 0",
		"phase === 'router' || phase === 'verify'",
		"port: Number(port) + 1",
		"MEMBER_ID = ? AND MEMBER_STATE = 'ONLINE' AND MEMBER_ROLE = 'SECONDARY'",
		"Number(actual[1]) !== 1 || Number(online[0]) !== 1",
		"if (phase === 'finish' || phase === 'verify')",
	} {
		if !strings.Contains(mysqlReplacementShell, check) {
			t.Errorf("missing Router verification guard %q", check)
		}
	}
}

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

func TestReplacementComparesEffectiveTuningBeforeRetiringSource(t *testing.T) {
	check := strings.Index(mysqlReplacementShell, "String(a[0]) !== String(b[0])")
	if check < 0 || check > strings.Index(mysqlReplacementShell, "cluster.removeInstance(") || check < strings.Index(mysqlReplacementShell, "cluster.addInstance(") {
		t.Fatal("effective tuning must be verified between clone and retirement")
	}
	for _, part := range []string{"VARIABLE_NAME = ?", "source.runSql(sql, [variable])", "replica.runSql(sql, [variable])", "source.close()"} {
		if !strings.Contains(mysqlReplacementShell, part) {
			t.Fatalf("missing tuning guard %q", part)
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
