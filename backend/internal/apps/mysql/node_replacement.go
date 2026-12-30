package mysql

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"path"
	"strconv"

	"aifar-deployment/backend/internal/installer/installerkit"
	"aifar-deployment/backend/internal/store"
)

type ReplacementMember struct {
	Server   store.Server
	Instance store.AppInstance
}

type ReplacementRoutes struct {
	Retained   []string `json:"retained"`
	Target     string   `json:"target"`
	TuningKeys []string `json:"tuningKeys,omitempty"`
}

// ReplaceSecondary joins and verifies the replacement before removing the old
// secondary. The two retained members are queried and retain their identities.
func (s Service) ReplaceSecondary(ctx context.Context, old ReplacementMember, retained [2]ReplacementMember, target store.Server, bundle Bundle, routers ReplacementRoutes, phase string, log Logger) error {
	if err := s.requireNoMySQLMaintenance(old.Instance, ""); err != nil {
		return err
	}
	connections := make([]mysqlConnectionCredential, 0, 4)
	for _, member := range []ReplacementMember{retained[0], retained[1], old} {
		credential, err := resolveMySQLAdminCredential(s.store, member.Instance)
		if err != nil {
			return err
		}
		connections = append(connections, mysqlConnectionCredential{
			Host: member.Server.Host, Port: instancePort(member.Instance),
			User: credential.Username, Password: credential.Secret["password"],
		})
	}
	next := connections[2]
	next.Host = target.Host
	connections = append(connections, next)
	if phase == "install" {
		return NewInstaller(s.remote).Install(ctx, target, bundle, InstallOptions{
			Port: next.Port, RootUser: next.User, RootPassword: next.Password,
		}, log)
	}
	endpoints := make([]string, len(connections))
	for i, connection := range connections {
		endpoints[i] = net.JoinHostPort(connection.Host, strconv.Itoa(connection.Port))
	}
	endpointJSON, _ := json.Marshal(endpoints)
	routerJSON, _ := json.Marshal(routers)
	return NewInstaller(s.remote).runClusterCredentialScript(ctx, retained[0].Server, "replace-secondary", connections, log, func(work, credentialPath string) (string, error) {
		script := fmt.Sprintf(mysqlReplacementShell,
			installerkit.ShellQuote(path.Join(remoteInstallRoot(retained[0].Server, "mysql", retained[0].Instance.Version), "mysql-shell/bin/mysqlsh")),
			installerkit.ShellQuote(path.Join(remoteLegacyInstallRoot(retained[0].Server, "mysql", retained[0].Instance.Version), "mysql-shell/bin/mysqlsh")),
			installerkit.ShellQuote(path.Join(work, "replace.js")),
			strconv.Quote(credentialPath), strconv.Quote(clusterNameFromInstance(old.Instance)), endpointJSON, routerJSON, strconv.Quote(phase),
		)
		return script, nil
	})
}

const mysqlReplacementShell = `set -eu
MYSQLSH=%s
if [ ! -x "$MYSQLSH" ]; then MYSQLSH=%s; fi
if [ ! -x "$MYSQLSH" ]; then MYSQLSH="$(command -v mysqlsh)"; fi
JS=%s
umask 077
trap 'rm -f -- "$JS"' EXIT
cat > "$JS" <<'AIFAR_REPLACE_MYSQL_JS'
const credentialPath = %s;
const clusterName = %s;
const endpoints = %s;
const routers = %s;
const phase = %s;
const classic = require('mysql');
const options = JSON.parse(os.loadTextFile(credentialPath)).connections.map((connection) => ({
  scheme: 'mysql', host: connection.host, port: connection.port, user: connection.user, password: connection.password
}));
const [peerOne, peerTwo, old, target] = endpoints;
function inspect() {
  const set = cluster.status().defaultReplicaSet;
  const members = {};
  // Shell 8.0.36 exposes native dictionaries whose entries() can be empty.
  for (const label of Object.keys(set.topology)) {
    const member = set.topology[label];
    const key = (member.address || label).toLowerCase();
    if (members[key] || !endpoints.includes(key) || member.status !== 'ONLINE') throw new Error('Unexpected or unhealthy MySQL member: ' + key);
    members[key] = member;
  }
  if (set.topologyMode !== 'Single-Primary' || !members[peerOne] || !members[peerTwo] ||
      ![peerOne, peerTwo].includes(set.primary) ||
      ![old, target].some((endpoint) => Boolean(members[endpoint])) ||
      [old, target].some((endpoint) => members[endpoint] && members[endpoint].memberRole !== 'SECONDARY')) {
    throw new Error('MySQL requires both retained members online and a retained primary');
  }
  return members;
}
// Shell 8.4 removed the per-operation interactive option.
shell.options.useWizards = false;
shell.connect(options[0]);
let cluster = dba.getCluster(clusterName);
let members = inspect();
let primary = cluster.status().defaultReplicaSet.primary;
shell.connect(options[endpoints.indexOf(primary)]);
cluster = dba.getCluster(clusterName);
members = inspect();
function verifyRouter() {
  const primaryId = session.runSql('SELECT @@GLOBAL.server_uuid').fetchOne()[0];
  const endpointsToCheck = (routers.retained || []).slice();
  if (routers.target) endpointsToCheck.push(routers.target);
  for (const endpoint of endpointsToCheck) {
    const [host, port] = endpoint.split(':');
    const route = Object.assign({}, options[endpoints.indexOf(primary)], {
      host, port: Number(port), 'connect-timeout': 5000
    });
    const connection = classic.getSession(route);
    try {
      const actual = connection.runSql('SELECT @@GLOBAL.server_uuid, @@GLOBAL.super_read_only').fetchOne();
      if (actual[0] !== primaryId || Number(actual[1]) !== 0) throw new Error('Router read/write route does not reach the retained primary');
    } finally { connection.close(); }
    if (endpoint === routers.target && (phase === 'router' || phase === 'verify')) {
      const readOnly = classic.getSession(Object.assign({}, route, {port: Number(port) + 1}));
      try {
        const actual = readOnly.runSql('SELECT @@GLOBAL.server_uuid, @@GLOBAL.super_read_only').fetchOne();
        const online = session.runSql("SELECT COUNT(*) FROM performance_schema.replication_group_members WHERE MEMBER_ID = ? AND MEMBER_STATE = 'ONLINE' AND MEMBER_ROLE = 'SECONDARY'", [actual[0]]).fetchOne();
        if (Number(actual[1]) !== 1 || Number(online[0]) !== 1) throw new Error('Router read-only route does not reach an online secondary');
      } finally { readOnly.close(); }
    }
  }
}
verifyRouter();
if (phase === 'finish' && !members[target]) {
  const config = { clusterAdmin: options[3].user, restart: true };
  try {
    dba.configureInstance(options[3], Object.assign({}, config, { clusterAdminPassword: options[3].password }));
  } catch (error) {
    if (!/already exists|clusterAdminPassword is not allowed/.test(String(error.message))) throw error;
    dba.configureInstance(options[3], config);
  }
  cluster.addInstance(options[3], { recoveryMethod: 'clone' });
  members = inspect();
}
if (phase === 'finish' || phase === 'verify') {
  if (!members[target]) throw new Error('MySQL replacement did not join');
  const gtid = session.runSql('SELECT @@GLOBAL.gtid_executed').fetchOne()[0];
  const replica = classic.getSession(options[3]);
  try {
    if (phase === 'verify') {
      const local = replica.runSql('SELECT MEMBER_ROLE, MEMBER_STATE FROM performance_schema.replication_group_members WHERE MEMBER_ID = @@GLOBAL.server_uuid').fetchOne();
      if (!local || local[0] !== 'SECONDARY' || local[1] !== 'ONLINE') throw new Error('Replacement is not an online secondary');
    }
    // Compare effective values after clone/restart, before removing the old
    // secondary. Never interpolate a setting name or log a setting value.
    if (phase === 'finish' && members[old] && routers.tuningKeys) {
      const source = classic.getSession(options[2]);
      try {
        const sql = 'SELECT VARIABLE_VALUE FROM performance_schema.global_variables WHERE VARIABLE_NAME = ?';
        for (const key of routers.tuningKeys) {
          const variable = key === 'default_time_zone' ? 'time_zone' : key;
          const a = source.runSql(sql, [variable]).fetchOne();
          const b = replica.runSql(sql, [variable]).fetchOne();
          if (!a || !b || String(a[0]) !== String(b[0])) throw new Error('MySQL tuning mismatch: ' + key);
        }
      } finally { source.close(); }
    }
    if (Number(replica.runSql('SELECT WAIT_FOR_EXECUTED_GTID_SET(?, 120)', [gtid]).fetchOne()[0]) !== 0) {
      throw new Error('MySQL replacement has not caught up');
    }
  } finally { replica.close(); }
  members = inspect();
  if (phase === 'finish' && members[old]) {
    cluster.removeInstance(options[2]);
    members = inspect();
    verifyRouter();
  }
  if (!members[target] || members[old]) throw new Error('MySQL membership verification failed');
}
print('MySQL membership verified');
AIFAR_REPLACE_MYSQL_JS
"$MYSQLSH" --js --file "$JS"
`
