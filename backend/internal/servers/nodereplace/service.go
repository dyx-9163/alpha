// Package nodereplace replaces one registered middleware host in place.
package nodereplace

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"aifar-deployment/backend/internal/adapter"
	"aifar-deployment/backend/internal/apps/mysql"
	"aifar-deployment/backend/internal/apps/nacos"
	"aifar-deployment/backend/internal/apps/redis"
	"aifar-deployment/backend/internal/i18n"
	"aifar-deployment/backend/internal/installer/installerkit"
	"aifar-deployment/backend/internal/store"
	"aifar-deployment/backend/internal/taskmeta"
	"aifar-deployment/backend/internal/worker"
)

const (
	TaskType = taskmeta.ServerNodeReplacement
)

var (
	validHost = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,252}$`)
	ErrTarget = errors.New("servers.replace.invalidTarget")
	ErrScope  = errors.New("servers.replace.unsupportedScope")
	ErrBundle = errors.New("servers.replace.bundleUnavailable")
)

type Remote interface {
	installerkit.Remote
	RunWithInput(context.Context, store.Server, string, []byte) (adapter.CommandResult, error)
}

type Service struct {
	data   *store.Store
	remote Remote
}

func New(data *store.Store, remote Remote) Service {
	return Service{data: data, remote: remote}
}

type member struct {
	instance store.AppInstance
	meta     map[string]any
}

type group struct {
	old      member
	retained []member
}

type Plan struct {
	source, target store.Server
	mysql          group
	nacos          group
	redis          group
	routers        []member
	movingRouter   *routerMove
	servers        map[string]store.Server
}

func (p Plan) Instances() []store.AppInstance {
	var out []store.AppInstance
	for _, group := range []group{p.mysql, p.nacos, p.redis} {
		out = append(out, group.old.instance)
		for _, peer := range group.retained {
			out = append(out, peer.instance)
		}
	}
	for _, router := range p.routers {
		out = append(out, router.instance)
	}
	if p.movingRouter != nil {
		out = append(out, p.movingRouter.instance)
	}
	return out
}

func (p Plan) ServerIDs() []string {
	out := make([]string, 0, len(p.servers))
	for id := range p.servers {
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}

func (p Plan) sameInventory(fresh Plan) bool {
	if (p.movingRouter == nil) != (fresh.movingRouter == nil) {
		return false
	}
	if p.movingRouter != nil && (p.movingRouter.bind != fresh.movingRouter.bind || p.movingRouter.base != fresh.movingRouter.base) {
		return false
	}
	if !slices.Equal(p.ServerIDs(), fresh.ServerIDs()) {
		return false
	}
	for id, expected := range p.servers {
		actual := fresh.servers[id]
		if expected.Host != actual.Host || expected.Port != actual.Port || expected.DeployDir != actual.DeployDir ||
			expected.Username != actual.Username || expected.AuthType != actual.AuthType {
			return false
		}
	}
	return slices.EqualFunc(p.Instances(), fresh.Instances(), func(expected, actual store.AppInstance) bool {
		return expected.ID == actual.ID && expected.Version == actual.Version && expected.ServerID == actual.ServerID
	})
}

func (s Service) Plan(sourceID, targetID string) (Plan, error) {
	p := Plan{servers: make(map[string]store.Server)}
	if sourceID == "" || targetID == "" || sourceID == targetID {
		return p, ErrTarget
	}
	if err := s.data.CheckNodeReplacement(sourceID, targetID); err != nil {
		return p, err
	}
	instances, err := s.data.ListAppInstances()
	if err != nil {
		return p, err
	}
	for _, instance := range instances {
		if instance.ServerID == targetID {
			return p, ErrTarget
		}
		if instance.ServerID != sourceID {
			continue
		}
		var dst *group
		switch instance.App {
		case "mysql":
			dst = &p.mysql
		case "nacos":
			dst = &p.nacos
		case "redis":
			dst = &p.redis
		default:
			continue
		}
		if dst.old.instance.ID != "" {
			return p, ErrScope
		}
		dst.old, err = parseMember(instance)
		if err != nil {
			return p, err
		}
	}
	groups := []*group{&p.mysql, &p.nacos, &p.redis}
	topologies := []string{"innodb-cluster", "cluster", "sentinel"}
	for index, group := range groups {
		id := group.old.text("clusterId")
		if id == "" || group.old.instance.Topology != topologies[index] || group.old.instance.Version == "" {
			return p, ErrScope
		}
		for _, instance := range instances {
			if instance.App != group.old.instance.App || instance.ID == group.old.instance.ID {
				continue
			}
			peer, err := parseMember(instance)
			if err != nil {
				return p, err
			}
			if peer.text("clusterId") != id {
				continue
			}
			if instance.Topology != topologies[index] || instance.Version != group.old.instance.Version {
				return p, ErrScope
			}
			group.retained = append(group.retained, peer)
		}
		slices.SortFunc(group.retained, func(a, b member) int {
			return strings.Compare(a.instance.ServerID, b.instance.ServerID)
		})
		if len(group.retained) != 2 || group.retained[0].instance.ServerID == group.retained[1].instance.ServerID {
			return p, ErrScope
		}
		if index > 0 && (group.retained[0].instance.ServerID != p.mysql.retained[0].instance.ServerID ||
			group.retained[1].instance.ServerID != p.mysql.retained[1].instance.ServerID) {
			return p, ErrScope
		}
	}
	members, err := s.data.ListAppClusterMembers(p.mysql.old.text("clusterId"))
	if err != nil {
		return p, err
	}
	if len(members) != 3 {
		return p, ErrScope
	}
	for _, desired := range append([]member{p.mysql.old}, p.mysql.retained...) {
		if !slices.ContainsFunc(members, func(actual store.AppClusterMember) bool {
			return actual.InstanceID == desired.instance.ID && actual.ServerID == desired.instance.ServerID
		}) {
			return p, ErrScope
		}
	}
	hosts := make(map[string]bool)
	for _, id := range []string{sourceID, targetID, p.mysql.retained[0].instance.ServerID, p.mysql.retained[1].instance.ServerID} {
		server, err := s.data.GetServer(id, false)
		if errors.Is(err, sql.ErrNoRows) {
			return p, ErrTarget
		}
		if err != nil {
			return p, err
		}
		server.Host = strings.ToLower(strings.TrimSpace(server.Host))
		if !validHost.MatchString(server.Host) || hosts[server.Host] {
			return p, ErrTarget
		}
		hosts[server.Host] = true
		p.servers[id] = server
	}
	p.source, p.target = p.servers[sourceID], p.servers[targetID]
	if err := p.planRouters(instances); err != nil {
		return p, err
	}
	if p.nacos.old.meta["dbEnabled"] != true || strings.EqualFold(p.nacos.old.text("dbHost"), p.source.Host) ||
		p.nacos.old.text("dbInstanceId") == p.mysql.old.instance.ID {
		return p, ErrScope
	}
	for _, redis := range append([]member{p.redis.old}, p.redis.retained...) {
		if redis.meta["sentinel"] != true || redis.text("masterName") != p.redis.old.text("masterName") ||
			redis.port("port", 6379) != p.redis.old.port("port", 6379) ||
			redis.port("sentinelPort", 26379) != p.redis.old.port("sentinelPort", 26379) ||
			redis.port("sentinelQuorum", 2) != 2 {
			return p, ErrScope
		}
	}
	return p, nil
}

func parseMember(instance store.AppInstance) (member, error) {
	value := member{instance: instance}
	if err := json.Unmarshal([]byte(instance.Metadata), &value.meta); err != nil || value.meta == nil {
		return value, ErrScope
	}
	return value, nil
}

func (m member) text(key string) string {
	value, _ := m.meta[key].(string)
	return strings.TrimSpace(value)
}

func (m member) port(key string, fallback int) int {
	value, ok := m.meta[key].(float64)
	if !ok || value < 1 || value > 65535 || value != float64(int(value)) {
		return fallback
	}
	return int(value)
}

func (p Plan) mysqlMember(member member) mysql.ReplacementMember {
	return mysql.ReplacementMember{Server: p.servers[member.instance.ServerID], Instance: member.instance}
}

func (p Plan) MovesRouter() bool { return p.movingRouter != nil }

func (p Plan) StepNames() []string {
	steps := []string{"preflight"}
	if p.MovesRouter() {
		steps = append(steps, "mysql-router")
	}
	return append(steps, "mysql", "nacos", "redis", "record")
}

func (s Service) Run(ctx context.Context, expected Plan, lang string, log worker.Logger) error {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Hour)
	defer cancel()
	sourceID, targetID := expected.source.ID, expected.target.ID
	log.StartTarget(targetID)
	var p Plan
	var prepared replacement
	work := map[string]func() error{
		"preflight": func() error {
			var err error
			p, err = s.Plan(sourceID, targetID)
			if err != nil {
				return err
			}
			if !expected.sameInventory(p) {
				return ErrScope
			}
			for id, entry := range p.servers {
				full, err := s.data.GetServer(id, true)
				if err != nil || !strings.EqualFold(entry.Host, strings.TrimSpace(full.Host)) ||
					entry.Port != full.Port || entry.DeployDir != full.DeployDir {
					return ErrTarget
				}
				full.Host = entry.Host
				p.servers[id] = full
			}
			p.source, p.target = p.servers[sourceID], p.servers[targetID]
			prepared, err = s.preflight(ctx, p, lang, log)
			return err
		},
		"mysql-router": func() error { return prepared.prepareRouter(ctx, log) },
		"mysql":        func() error { return prepared.replaceMySQL(ctx, log) },
		"nacos":        func() error { return prepared.replaceNacos(ctx, log) },
		"redis":        func() error { return prepared.replaceRedis(ctx, log) },
		"record": func() error {
			// Earlier checks can be minutes old by the time Sentinel converges.
			// Recheck the final topology before retiring the old Router or publishing health.
			if err := prepared.verifyNacos(ctx, false); err != nil {
				return err
			}
			if err := prepared.verifyRedis(ctx); err != nil {
				return err
			}
			if err := prepared.mysql(ctx, "verify", log); err != nil {
				return errMySQL
			}
			for _, app := range []string{"mysql", "redis", "sentinel", "nacos"} {
				if err := prepared.verifyConfig(ctx, app); err != nil {
					return err
				}
			}
			if !log.TryEnterCommit() {
				return context.Canceled
			}
			if router := p.movingRouter; router != nil {
				if err := prepared.stopOld(ctx, routerUnit, router.legacyUnit()); err != nil {
					return err
				}
			}
			return prepared.record(ctx)
		},
	}
	for index, step := range expected.StepNames() {
		title := i18n.Text(lang, TaskType+"."+step)
		log.StartStep(targetID, step, title, index+1)
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := work[step](); err != nil {
			if ctx.Err() != nil {
				log.FinishStep(targetID, step, "cancelled", "")
				log.FinishTarget(targetID, "cancelled", "")
				return ctx.Err()
			}
			message := replacementError(lang, err)
			log.FinishStep(targetID, step, "failed", message)
			log.FinishTarget(targetID, "failed", message)
			return errors.New(message)
		}
		log.FinishStep(targetID, step, "success", "")
	}
	log.FinishTarget(targetID, "success", "")
	return nil
}

func replacementError(lang string, err error) string {
	for _, known := range []error{ErrTarget, ErrScope, ErrBundle, errTargetInUse, errDatabase, errMySQL, errRouter, errNacos, errRedis, errStop, errIdentity, errConfig} {
		if errors.Is(err, known) {
			return i18n.Text(lang, known.Error())
		}
	}
	if errors.Is(err, store.ErrNodeReplacementConflict) {
		return i18n.Text(lang, "servers.replace.conflict")
	}
	return i18n.Text(lang, "servers.replace.failed")
}

var (
	errTargetInUse = errors.New("servers.replace.targetInUse")
	errDatabase    = errors.New("servers.replace.nacosDatabase")
	errMySQL       = errors.New("servers.replace.mysqlFailed")
	errRouter      = errors.New("servers.replace.routerFailed")
	errNacos       = errors.New("servers.replace.nacosFailed")
	errRedis       = errors.New("servers.replace.redisFailed")
	errStop        = errors.New("servers.replace.retireFailed")
	errIdentity    = errors.New("servers.replace.sameMachine")
)

type replacement struct {
	Service
	plan        Plan
	mysqlBundle mysql.Bundle
	nacosBundle nacos.Bundle
	redisBundle redis.Bundle
	properties  []byte
	nacosAccess store.Credential
	nacosJVM    [3]string
	redisSecret string
	redisMaster string
	config      inheritance
}

func (s Service) preflight(ctx context.Context, p Plan, lang string, log worker.Logger) (replacement, error) {
	work := replacement{Service: s, plan: p, config: inheritance{log: log, lang: lang}}
	resources, err := s.data.ListResources()
	if err != nil {
		return work, err
	}
	work.mysqlBundle, err = mysql.SelectBundle(resources, p.mysql.old.instance.Version)
	if err != nil || mysql.VerifyBundle(work.mysqlBundle) != nil {
		return work, ErrBundle
	}
	work.nacosBundle, err = nacos.SelectBundle(resources, p.nacos.old.instance.Version)
	if err != nil || nacos.VerifyBundle(work.nacosBundle) != nil {
		return work, ErrBundle
	}
	work.redisBundle, err = redis.SelectBundle(resources, p.redis.old.instance.Version)
	if err != nil || redis.VerifyBundle(work.redisBundle) != nil {
		return work, ErrBundle
	}
	if err := work.checkMachines(ctx); err != nil {
		return work, err
	}
	for _, target := range p.targetServices() {
		if _, err := work.stage(ctx, target.app, target.unit, false, target.ports...); err != nil {
			return work, err
		}
	}
	if err := work.mysql(ctx, "check", log); err != nil {
		return work, errMySQL
	}
	if work.properties, err = work.nacosProperties(ctx); err != nil {
		return work, err
	}
	if err := work.checkNacosFiles(ctx); err != nil {
		return work, err
	}
	work.nacosAccess, err = s.data.GetBoundCredential(p.nacos.old.instance.ID, "nacos", true)
	if err != nil || work.nacosAccess.Kind != "nacos" || work.nacosAccess.Username == "" || work.nacosAccess.Secret["password"] == "" {
		return work, errNacos
	}
	if err := work.checkNacosHealth(ctx); err != nil {
		return work, err
	}
	if work.nacosJVM, err = work.nacosMemory(ctx, p.source); err != nil {
		return work, err
	}
	credential, err := s.data.GetBoundCredential(p.redis.old.instance.ID, "redis", true)
	if err != nil || credential.Kind != "redis" || credential.Secret["password"] == "" {
		return work, errRedis
	}
	work.redisSecret = credential.Secret["password"]
	primary, err := work.redisPrimary(ctx)
	if err != nil {
		return work, err
	}
	if err := work.collectSettings(ctx); err != nil {
		return work, err
	}
	work.redisMaster = primary.Host
	return work, s.data.ReserveNodeReplacement(p.source.ID, p.target.ID)
}

func (work replacement) record(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p := work.plan
	var records []store.NodeReplacementRecord
	checkedAt := time.Now().UTC().Format(time.RFC3339Nano)
	appendRecord := func(m member, serverID string) error {
		if m.instance.ServerID != serverID {
			// Checks from the source belong to its retired processes, even on resume.
			delete(m.meta, "details")
			check := map[string]any{"status": "running", "checkedAt": checkedAt}
			m.meta["lastCheck"] = check
			if m.instance.App == "redis" {
				m.meta["sentinelLastCheck"] = check
			}
		}
		metadata, err := json.Marshal(m.meta)
		if err != nil {
			return err
		}
		records = append(records, store.NodeReplacementRecord{
			InstanceID: m.instance.ID, ExpectedServerID: m.instance.ServerID, ServerID: serverID, Metadata: string(metadata),
			Endpoint: m.text("endpoint"),
		})
		return nil
	}
	p.mysql.old.meta["endpoint"] = net.JoinHostPort(p.target.Host, strconv.Itoa(p.mysql.old.port("port", 3306)))
	p.mysql.old.meta["role"] = "secondary"
	if err := appendRecord(p.mysql.old, p.target.ID); err != nil {
		return err
	}
	if router := p.movingRouter; router != nil {
		if err := appendRecord(p.routerRecord(), p.target.ID); err != nil {
			return err
		}
	}
	p.redis.old.meta["role"] = "replica"
	p.redis.old.meta["masterHost"] = work.redisMaster
	p.redis.old.meta["endpoint"] = net.JoinHostPort(p.target.Host, strconv.Itoa(p.redis.old.port("port", 6379)))
	if err := appendRecord(p.redis.old, p.target.ID); err != nil {
		return err
	}
	p.nacos.old.meta["endpoint"] = (&url.URL{Scheme: "http", Host: net.JoinHostPort(p.target.Host, strconv.Itoa(p.nacos.old.port("port", 8848))), Path: "/nacos"}).String()
	for _, m := range append([]member{p.nacos.old}, p.nacos.retained...) {
		id := m.instance.ServerID
		if id == p.source.ID {
			id = p.target.ID
		}
		m.meta["clusterNodes"] = work.nacosNodes(false)
		if err := appendRecord(m, id); err != nil {
			return err
		}
	}
	return work.data.CompleteNodeReplacement(p.source.ID, p.target.ID, p.mysql.old.text("clusterId"), records)
}

var machineID = regexp.MustCompile(`^[0-9a-f]{32}$`)

func (work replacement) checkMachines(ctx context.Context) error {
	seen := map[string]bool{}
	for _, id := range work.plan.ServerIDs() {
		server := work.plan.servers[id]
		identity, err := work.run(ctx, server, "cat /etc/machine-id", errIdentity)
		if err != nil {
			return err
		}
		identity = strings.TrimSpace(identity)
		if !machineID.MatchString(identity) || seen[identity] {
			return errIdentity
		}
		seen[identity] = true
	}
	sourceArch, err := work.run(ctx, work.plan.source, "uname -m", errIdentity)
	if err != nil {
		return err
	}
	targetArch, err := work.run(ctx, work.plan.target, "uname -m", errIdentity)
	if err != nil || strings.TrimSpace(sourceArch) == "" || strings.TrimSpace(sourceArch) != strings.TrimSpace(targetArch) {
		return errIdentity
	}
	return nil
}

func (work replacement) run(ctx context.Context, server store.Server, command string, failure error) (string, error) {
	result, err := work.remote.Run(ctx, server, command)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", failure
	}
	return result.Stdout, nil
}

func (work replacement) stage(ctx context.Context, app, unit string, claim bool, ports ...int) (bool, error) {
	target := work.plan.target
	workDir := path.Join(installerkit.RemoteDeployDir(target.DeployDir), "_work", "panel-node-replacement")
	marker := path.Join(workDir, app)
	pair := work.plan.source.ID + "/" + target.ID
	portChecks := make([]string, 0, len(ports))
	for _, port := range ports {
		portChecks = append(portChecks, strconv.Itoa(port))
	}
	deployDir := installerkit.RemoteDeployDir(target.DeployDir)
	var extraCheck string
	if app == "mysql-router" {
		extraCheck = `test "$(systemctl show -p LoadState --value ` + quote(work.plan.movingRouter.legacyUnit()) + `)" = not-found`
	}
	cmd := fmt.Sprintf(`set -eu
marker=%s; pair=%s; unit=%s; dir=%s; legacy=%s
%s
if [ -f "$marker" ]; then
  test ! -L "$marker"
  test "$(cat "$marker")" = "$pair"
  if systemctl is-active --quiet "$unit"; then printf 'active'; exit 0; fi
fi
test "$(systemctl show -p LoadState --value "$unit")" = not-found
test ! -e "$dir" && test ! -L "$dir"
test ! -e "$legacy" && test ! -L "$legacy"
listeners="$(ss -H -ltn)"
for port in %s; do
  if printf '%%s\n' "$listeners" | awk -v port="$port" '$4 ~ (":" port "$") { found=1 } END { exit !found }'; then exit 1; fi
done
if [ %s = false ]; then printf 'fresh'; exit 0; fi
install -d -m 0700 %s
test ! -L %s
(umask 077; set -C; printf '%%s\n' "$pair" > "$marker") || test "$(cat "$marker")" = "$pair"
printf 'fresh'
`, quote(marker), quote(pair), quote(unit), quote(installerkit.InstallRoot(deployDir, app)),
		quote(path.Join(deployDir, app, work.appVersion(app))), extraCheck, strings.Join(portChecks, " "), strconv.FormatBool(claim), quote(workDir), quote(workDir))
	output, err := work.run(ctx, target, cmd, errTargetInUse)
	return output == "active", err
}

func (work replacement) appVersion(app string) string {
	switch app {
	case "mysql", "mysql-router":
		return work.plan.mysql.old.instance.Version
	case "nacos":
		return work.plan.nacos.old.instance.Version
	default:
		return work.plan.redis.old.instance.Version
	}
}

func (work replacement) stopOld(ctx context.Context, units ...string) error {
	var helpers string
	stop := `$sudo systemctl disable --now "$unit"`
	if len(units) > 0 && units[0] == "aifar-redis" {
		helpers = "SUDO=$sudo\n" + redis.StopHelper()
		stop = `redis_systemctl "$unit" disable`
	}
	var args []string
	for _, unit := range units {
		args = append(args, quote(unit))
	}
	_, err := work.run(ctx, work.plan.source, `set -eu
sudo=
if [ "$(id -u)" != 0 ]; then sudo="sudo -n"; fi
`+helpers+`
found=0
for unit in `+strings.Join(args, " ")+`; do
  if [ "$(systemctl show -p LoadState --value "$unit")" = not-found ]; then continue; fi
  found=1
  if [ "$unit" = aifar-nacos ]; then
    # Older installs run shutdown.sh (pgrep -f) and treat JVM exit 143 as failure.
    # Override only for this stop, leaving the installed unit intact for rollback.
    dir=/run/systemd/system/aifar-nacos.service.d
    $sudo mkdir -p "$dir"
    override=$($sudo mktemp "$dir/zz-aifar-retire-XXXXXX.conf")
    cleanup() {
      $sudo rm -f "$override"
      $sudo systemctl daemon-reload
    }
    trap cleanup EXIT
    printf '%s\n' '[Service]' 'ExecStop=' 'SuccessExitStatus=143' | $sudo tee "$override" >/dev/null
    $sudo systemctl daemon-reload
  fi
  `+stop+`
  test "$(systemctl show -p ActiveState --value "$unit")" = inactive
  test "$(systemctl show -p MainPID --value "$unit")" = 0
done
test "$found" = 1`, errStop)
	return err
}

var quote = installerkit.ShellQuote
