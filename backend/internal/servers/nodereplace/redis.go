package nodereplace

import (
	"context"
	"fmt"
	"maps"
	"net"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"aifar-deployment/backend/internal/apps/redis"
	"aifar-deployment/backend/internal/installer/installerkit"
	"aifar-deployment/backend/internal/store"
)

var validMasterName = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

func validRedisAuth(value string) bool {
	return value != "" && strings.IndexFunc(value, func(r rune) bool {
		return r <= ' ' || r == 127 || strings.ContainsRune("\\\"'", r)
	}) < 0
}

func (work replacement) redisCLI(ctx context.Context, server store.Server, port int, arguments ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	binary := path.Join(installerkit.InstallRoot(server.DeployDir, "redis"), "bin", "redis-cli")
	cmd := "set -eu; IFS= read -r REDISCLI_AUTH; export REDISCLI_AUTH; exec " + quote(binary) +
		" --raw -h 127.0.0.1 -p " + strconv.Itoa(port)
	for _, arg := range arguments {
		cmd += " " + quote(arg)
	}
	result, err := work.remote.RunWithInput(ctx, server, cmd, []byte(work.redisSecret+"\n"))
	if err != nil {
		return "", errRedis
	}
	output := strings.TrimSpace(result.Stdout)
	if output == "" || strings.HasPrefix(output, "ERR ") || strings.HasPrefix(output, "NOAUTH ") {
		return "", errRedis
	}
	return output, nil
}

func (work replacement) redisPrimary(ctx context.Context) (store.Server, error) {
	p := work.plan
	old := p.redis.old
	masterName := old.text("masterName")
	if !validMasterName.MatchString(masterName) || !validRedisAuth(work.redisSecret) {
		return store.Server{}, errRedis
	}
	port := old.port("port", 6379)
	sentinelPort := old.port("sentinelPort", 26379)
	var primary store.Server
	for _, peer := range p.redis.retained {
		server := p.servers[peer.instance.ServerID]
		quorum, err := work.redisCLI(ctx, server, sentinelPort, "SENTINEL", "CKQUORUM", masterName)
		if err != nil || !strings.HasPrefix(quorum, "OK ") {
			return primary, errRedis
		}
		endpoint, err := work.redisCLI(ctx, server, sentinelPort, "SENTINEL", "get-master-addr-by-name", masterName)
		fields := strings.Fields(endpoint)
		if err != nil || len(fields) != 2 || fields[1] != strconv.Itoa(port) || (primary.ID != "" && primary.Host != fields[0]) {
			return primary, errRedis
		}
		primary = store.Server{}
		for _, candidate := range p.redis.retained {
			retained := p.servers[candidate.instance.ServerID]
			if retained.Host == fields[0] {
				primary = retained
			}
		}
		if primary.ID == "" {
			return primary, errRedis
		}
	}
	info, err := work.redisCLI(ctx, primary, port, "INFO", "replication")
	if err != nil || parseRedisInfo(info)["role"] != "master" {
		return primary, errRedis
	}
	return primary, nil
}

func parseRedisInfo(info string) map[string]string {
	fields := make(map[string]string)
	for _, line := range strings.Split(info, "\n") {
		if key, value, ok := strings.Cut(strings.TrimSpace(line), ":"); ok {
			fields[key] = value
		}
	}
	return fields
}

func redisOffset(fields map[string]string, key string) int64 {
	offset, err := strconv.ParseInt(fields[key], 10, 64)
	if err != nil || offset < 0 {
		return -1
	}
	return offset
}

func redisReplicaCaughtUp(primary, replica map[string]string, host string, port int) bool {
	offset := redisOffset(primary, "master_repl_offset")
	return offset >= 0 && primary["role"] == "master" && primary["master_replid"] != "" &&
		replica["role"] == "slave" && replica["master_host"] == host && replica["master_port"] == strconv.Itoa(port) &&
		replica["master_link_status"] == "up" && replica["master_sync_in_progress"] == "0" &&
		replica["master_replid"] == primary["master_replid"] && redisOffset(replica, "slave_repl_offset") >= offset
}

func (work replacement) replaceRedis(ctx context.Context, log installerkit.Logger) error {
	p := work.plan
	old := p.redis.old
	port, sentinelPort := old.port("port", 6379), old.port("sentinelPort", 26379)
	primary, err := work.redisPrimary(ctx)
	if err != nil {
		return err
	}
	active, err := work.stage(ctx, "redis", "aifar-redis", true, port, sentinelPort)
	if err != nil {
		return err
	}
	if !active {
		info, err := work.redisCLI(ctx, p.source, port, "INFO", "replication")
		if err != nil || parseRedisInfo(info)["role"] != "slave" || parseRedisInfo(info)["master_host"] != primary.Host {
			return errRedis
		}
		installer := redis.NewInstaller(work.remote)
		safeLog := maskedLogger{base: log, secret: work.redisSecret}
		// The replica configuration edits redis.conf and restarts the data unit.
		if err := installer.Install(ctx, p.target, work.redisBundle, port, work.redisSecret, safeLog); err != nil {
			return errRedis
		}
		if err := work.applySettings(ctx, "redis"); err != nil {
			return err
		}
		if err := installer.ConfigureSentinelNode(ctx, p.target, redis.SentinelNodeConfig{
			Version: work.redisBundle.Version, InstallRoot: installerkit.InstallRoot(p.target.DeployDir, "redis"),
			RedisPort: port, SentinelPort: sentinelPort, Password: work.redisSecret, MasterName: old.text("masterName"),
			MasterHost: primary.Host, MasterPort: port, Quorum: 2, Role: "replica",
		}, safeLog); err != nil {
			return errRedis
		}
		if err := work.configureSentinel(ctx, sentinelPort, old.text("masterName")); err != nil {
			return err
		}
	}
	if err := work.waitRedisReplica(ctx, primary, port, time.Hour); err != nil {
		return err
	}
	servers := []store.Server{p.servers[p.redis.retained[0].instance.ServerID], p.servers[p.redis.retained[1].instance.ServerID], p.target}
	masterName := old.text("masterName")
	if err := waitReady(ctx, 2*time.Minute, errRedis, func(check context.Context) bool {
		return work.redisSentinelsReady(check, servers, sentinelPort, masterName, primary, port, false)
	}); err != nil {
		return err
	}
	for _, app := range []string{"redis", "sentinel"} {
		if err := work.verifyConfig(ctx, app); err != nil {
			return err
		}
	}
	current, err := work.redisPrimary(ctx)
	if err != nil || current.ID != primary.ID {
		return errRedis
	}
	oldInfo, oldErr := work.redisCLI(ctx, p.source, port, "INFO", "replication")
	if oldErr != nil {
		// During resume the old service may already have been stopped.
		// An active service must still prove its role before retirement.
		_, err := work.run(ctx, p.source, "test \"$(systemctl is-active aifar-redis)\" = inactive && "+
			"! systemctl is-active --quiet "+quote("aifar-redis-"+strconv.Itoa(port)), errRedis)
		if err != nil {
			return err
		}
	} else {
		if err := work.verifyRedisSettings(ctx, port); err != nil {
			return err
		}
		oldRole := parseRedisInfo(oldInfo)
		if oldRole["role"] != "slave" || oldRole["master_host"] != primary.Host {
			return errRedis
		}
	}
	if err := work.stopOld(ctx, "aifar-redis-sentinel", "aifar-redis-sentinel-"+strconv.Itoa(sentinelPort)); err != nil {
		return err
	}
	if err := work.stopOld(ctx, "aifar-redis", "aifar-redis-"+strconv.Itoa(port)); err != nil {
		return err
	}
	for _, server := range servers {
		if work.redisSentinelsReady(ctx, []store.Server{server}, sentinelPort, masterName, primary, port, true) {
			continue
		}
		output, err := work.redisCLI(ctx, server, sentinelPort, "SENTINEL", "RESET", masterName)
		if err != nil || output != "1" {
			return errRedis
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(30 * time.Second):
		}
		if err := waitReady(ctx, time.Minute, errRedis, func(check context.Context) bool {
			return work.redisSentinelsReady(check, []store.Server{server}, sentinelPort, masterName, primary, port, true)
		}); err != nil {
			return err
		}
	}
	return nil
}

// CONFIG GET normalizes byte units and compound save schedules. Check only
// explicitly portable settings, never request passwords or ACLs.
func (work replacement) verifyRedisSettings(ctx context.Context, port int) error {
	args := []string{"CONFIG", "GET"}
	for _, key := range slices.Sorted(maps.Keys(work.config.redis)) {
		name, _, _ := strings.Cut(key, " ")
		if args[len(args)-1] != name {
			args = append(args, name)
		}
	}
	var reference map[string]string
	for _, s := range []store.Server{work.plan.source, work.plan.target} {
		output, err := work.redisCLI(ctx, s, port, args...)
		if err != nil {
			return work.mismatch("redis", "CONFIG GET")
		}
		// redisCLI trims the trailing newline of an empty final value.
		fields := strings.Split(output, "\n")
		if len(fields)%2 != 0 {
			fields = append(fields, "")
		}
		values := make(map[string]string)
		for i := 0; i < len(fields); i += 2 {
			values[fields[i]] = fields[i+1]
		}
		for _, k := range args[2:] {
			value, ok := values[k]
			if !ok || reference != nil && reference[k] != value {
				return work.mismatch("redis", k)
			}
		}
		reference = values
	}
	return nil
}

func (work replacement) verifyRedis(ctx context.Context) error {
	p := work.plan
	old := p.redis.old
	port := old.port("port", 6379)
	primary, err := work.redisPrimary(ctx)
	if err != nil || primary.Host != work.redisMaster {
		return errRedis
	}
	servers := []store.Server{p.servers[p.redis.retained[0].instance.ServerID], p.servers[p.redis.retained[1].instance.ServerID], p.target}
	if !work.redisSentinelsReady(ctx, servers, old.port("sentinelPort", 26379), old.text("masterName"), primary, port, true) {
		return errRedis
	}
	return work.waitRedisReplica(ctx, primary, port, 30*time.Second)
}

func (work replacement) waitRedisReplica(ctx context.Context, primary store.Server, port int, timeout time.Duration) error {
	// Compare with one fixed offset. The primary may continue receiving writes.
	barrier, err := work.redisCLI(ctx, primary, port, "INFO", "replication")
	if err != nil {
		return err
	}
	offset := parseRedisInfo(barrier)
	return waitReady(ctx, timeout, errRedis, func(check context.Context) bool {
		info, err := work.redisCLI(check, work.plan.target, port, "INFO", "replication")
		return err == nil && redisReplicaCaughtUp(offset, parseRedisInfo(info), primary.Host, port)
	})
}

func (work replacement) redisSentinelsReady(ctx context.Context, checkServers []store.Server, sentinelPort int, masterName string, primary store.Server, redisPort int, isFinal bool) bool {
	p := work.plan
	expected := []string{p.servers[p.redis.retained[0].instance.ServerID].Host, p.servers[p.redis.retained[1].instance.ServerID].Host, p.target.Host}
	for _, server := range checkServers {
		addr, err := work.redisCLI(ctx, server, sentinelPort, "SENTINEL", "get-master-addr-by-name", masterName)
		if err != nil || strings.Join(strings.Fields(addr), ":") != net.JoinHostPort(primary.Host, strconv.Itoa(redisPort)) {
			return false
		}
		view, err := work.redisCLI(ctx, server, sentinelPort, "SENTINEL", "sentinels", masterName)
		if err != nil || !redisSentinelViewMatches(view, expected, server.Host, p.source.Host, sentinelPort, isFinal) {
			return false
		}
		quorum, err := work.redisCLI(ctx, server, sentinelPort, "SENTINEL", "CKQUORUM", masterName)
		if err != nil || !strings.HasPrefix(quorum, "OK ") {
			return false
		}
		replicas, err := work.redisCLI(ctx, server, sentinelPort, "SENTINEL", "replicas", masterName)
		if err != nil || !redisReplicaViewMatches(replicas, p.target.Host, p.source.Host, redisPort, isFinal) {
			return false
		}
	}
	return true
}

func redisSentinelViewMatches(output string, expected []string, local, old string, port int, isFinal bool) bool {
	rows := redisViewRows(output)
	seen := map[string]bool{}
	for _, row := range rows {
		host := row["ip"]
		if host == old && !isFinal {
			continue
		}
		if host == local || seen[host] || !slices.Contains(expected, host) || row["port"] != strconv.Itoa(port) ||
			!healthySentinelFlags(row["flags"], "sentinel") {
			return false
		}
		seen[host] = true
	}
	return len(seen) == len(expected)-1
}

func redisReplicaViewMatches(output, target, old string, port int, isFinal bool) bool {
	var healthyTarget bool
	for _, row := range redisViewRows(output) {
		if isFinal && row["ip"] == old {
			return false
		}
		if row["ip"] == target && row["port"] == strconv.Itoa(port) && healthySentinelFlags(row["flags"], "slave") {
			healthyTarget = true
		}
	}
	return healthyTarget
}

func healthySentinelFlags(value, role string) bool {
	flags := strings.Split(value, ",")
	return slices.Contains(flags, role) && !slices.Contains(flags, "s_down") &&
		!slices.Contains(flags, "o_down") && !slices.Contains(flags, "disconnected")
}

func redisViewRows(output string) []map[string]string {
	fields := strings.Split(output, "\n")
	if len(fields)%2 != 0 {
		return nil
	}
	var rows []map[string]string
	row := map[string]string{}
	for i := 0; i < len(fields); i += 2 {
		key := strings.TrimSpace(fields[i])
		if key == "name" && len(row) != 0 {
			rows = append(rows, row)
			row = map[string]string{}
		}
		row[key] = strings.TrimSpace(fields[i+1])
	}
	return append(rows, row)
}

type maskedLogger struct {
	base   installerkit.Logger
	secret string
}

func (l maskedLogger) Info(format string, args ...any) {
	l.base.Info("%s", strings.ReplaceAll(fmt.Sprintf(format, args...), l.secret, "[REDACTED]"))
}

func (l maskedLogger) Error(format string, args ...any) {
	l.base.Error("%s", strings.ReplaceAll(fmt.Sprintf(format, args...), l.secret, "[REDACTED]"))
}

func waitReady(ctx context.Context, timeout time.Duration, failure error, ready func(context.Context) bool) error {
	check, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for check.Err() == nil {
		if ready(check) {
			return nil
		}
		select {
		case <-check.Done():
		case <-time.After(2 * time.Second):
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return failure
}
