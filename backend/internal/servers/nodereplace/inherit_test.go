package nodereplace

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"aifar-deployment/backend/internal/adapter"
	"aifar-deployment/backend/internal/store"
)

func TestMySQLInheritPortableOnly(t *testing.T) {
	raw := `[mysqld]
report_host=old
server-id=13
socket=/old/socket
datadir=/old
group_replication_local_address=old:33061
max-connections=511
max_connections = 621 # last one wins
innodb_buffer_pool_size=256M
sql_mode="STRICT_TRANS_TABLES,NO_ENGINE_SUBSTITUTION"
[client]
password=excluded
`
	cfg, err := parseMySQL(raw)
	if err != nil {
		t.Fatal(err)
	}
	if cfg["max_connections"] != "621" {
		t.Fatal("last setting lost")
	}
	if err = cfg.persisted(`{"Version":2,"mysql_dynamic_variables":{"max_connections":{"Value":"700","Metadata":{"Host":"old"}},"group_replication_group_seeds":{"Value":"old"}}}`); err != nil {
		t.Fatal(err)
	}
	if len(cfg) != 3 || cfg["max_connections"] != "700" {
		t.Fatal("persisted settings or local exclusions")
	}
	target := "[mysqld]\nserver-id=14\nreport_host=new\nmax_connections=500\n[client]\nport=3306\n"
	merged, keys, err := cfg.merge("mysql", target)
	if err != nil || len(keys) != 3 || strings.Contains(merged, "old") || strings.Contains(merged, "excluded") || !strings.Contains(merged, "server-id=14") {
		t.Fatal("unsafe merge")
	}
	again, keys, err := cfg.merge("mysql", merged)
	if err != nil || again != merged || len(keys) != 0 {
		t.Fatal("merge must be idempotent")
	}
	for _, bad := range []string{"!includedir /etc/mysql", "init-file=/tmp/local", "plugin-load=unsafe", "max_connections=\"10\"\\", "unknown_setting=x"} {
		if _, err := parseMySQL("[mysqld]\n" + bad); !errors.Is(err, errConfig) {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestRedisInheritScheduleAndSentinel(t *testing.T) {
	cfg, err := parseRedis("bind 10.1.1.3\nport 6379\nrequirepass old\nmasterauth old\nreplicaof old 6379\nmaxmemory 256mb\nmaxmemory-policy volatile-lru\nappendonly no\nsave 100 1\nsave 10 5\n")
	if err != nil || len(cfg) != 4 {
		t.Fatal(err)
	}
	target := "requirepass target\nbind 0.0.0.0\nappendonly yes\nsave 900 1\nsave 30 5\n"
	merged, keys, err := cfg.merge("redis", target)
	if err != nil || len(keys) != 4 || strings.Contains(merged, "old") || !strings.Contains(merged, "requirepass target") || strings.Count(merged, "save ") != 1 || !strings.Contains(merged, "save 100 1 10 5") {
		t.Fatal("unsafe redis merge")
	}
	empty, err := parseRedis("save 20 1\nsave \"\"\n")
	if err != nil || empty["save"] != `""` {
		t.Fatal("disabled saves lost")
	}
	for _, bad := range []string{"include /tmp/other", "loadmodule /tmp/local", "user extra on", "maxmemory 1\x00", "save 100", "client-output-buffer-limit private 0 0 0"} {
		if _, err := parseRedis(bad); !errors.Is(err, errConfig) {
			t.Errorf("accepted %q", bad)
		}
	}
	sent, err := parseSentinel("sentinel monitor m old 6379 2\nsentinel down-after-milliseconds m 6789\nsentinel myid old\nsentinel auth-pass m pass", "m")
	if err != nil || len(sent) != 3 || sent["down-after-milliseconds"] != "6789" || sent["parallel-syncs"] != "1" {
		t.Fatal("sentinel knobs")
	}
	if _, err := parseSentinel("sentinel monitor m old 6379 2\nsentinel failover-timeout wrong 3000", "m"); err == nil {
		t.Fatal("different group")
	}
}

func TestNacosRebuildAddressesOnly(t *testing.T) {
	keep := "db.num=1\r\ndb.url.0=jdbc:mysql://db:3306/nacos\r\ncustom.a=42\r\n"
	got := portableProperties("nacos.member.list=old,\\\n  old2\nserver.address: old\nnacos.server.ip=old\n nacos.inetutils.ip-address = old\n" + keep)
	if got != keep || !validNacosProperties(got, "old", "db", 3306, "nacos") {
		t.Fatal("lost Nacos customization")
	}
	if validNacosProperties(got, "db", "db", 3306, "nacos") {
		t.Fatal("accepted retiring database host")
	}
}

type configRemote struct {
	*fakeRemote
	files  map[string]string
	drift  string
	writes []string
}

func (r *configRemote) Run(ctx context.Context, s store.Server, cmd string) (adapter.CommandResult, error) {
	if strings.Contains(cmd, "stat -c") {
		for _, file := range []string{"my.cnf", "redis.conf"} {
			if strings.Contains(cmd, "/conf/"+file) {
				content := r.files[s.ID+file]
				if r.drift == "source" && s.ID == "s3" && r.active["mysql"] && file == "my.cnf" {
					content += "max_connections=601\n"
				}
				if r.drift == "late" && s.ID == "s4" && r.redisStopped && file == "redis.conf" {
					content += "maxmemory 1gb\n"
				}
				return adapter.CommandResult{Stdout: content}, nil
			}
		}
	}
	res, err := r.fakeRemote.Run(ctx, s, cmd)
	if r.drift == "nacos" && s.ID == "s4" && strings.Contains(cmd, "application.properties") {
		res.Stdout += "extra=changed\n"
	}
	return res, err
}
func (r *configRemote) RunWithInput(ctx context.Context, s store.Server, cmd string, in []byte) (adapter.CommandResult, error) {
	if strings.Contains(cmd, "sha256sum") {
		if s.ID != "s4" || !strings.Contains(cmd, "chown --reference") || !strings.Contains(cmd, "mv -fT") || strings.Contains(cmd, fakeSecret) {
			return adapter.CommandResult{}, errConfig
		}
		file := "redis.conf"
		if strings.Contains(cmd, "/my.cnf") {
			file = "my.cnf"
			if !strings.Contains(cmd, "--validate-config") || !strings.Contains(cmd, "restart aifar-mysql") {
				return adapter.CommandResult{}, errConfig
			}
		}
		r.files[s.ID+file] = string(in)
		r.writes = append(r.writes, file)
		return adapter.CommandResult{}, nil
	}
	if r.drift == "live" && s.ID == "s4" && strings.Contains(cmd, "'CONFIG' 'GET'") {
		return adapter.CommandResult{Stdout: "maxmemory\n1\n"}, nil
	}
	return r.fakeRemote.RunWithInput(ctx, s, cmd, in)
}

func TestWorkerInheritsAndBlocksConfigurationDrift(t *testing.T) {
	for _, drift := range []string{"", "source", "nacos", "live", "late", "unknown"} {
		t.Run("case-"+drift, func(t *testing.T) {
			db := replacementFixture(t)
			r := &configRemote{fakeRemote: newFakeRemote(), drift: drift, files: map[string]string{
				"s3my.cnf":     "[mysqld]\nmax_connections=630\nserver-id=3\n",
				"s4my.cnf":     "[mysqld]\nmax_connections=500\nserver-id=4\n",
				"s3redis.conf": "requirepass " + fakeSecret + "\nmaxmemory 256mb\nreplicaof primary 6379\n",
				"s4redis.conf": "requirepass " + fakeSecret + "\nmaxmemory 0\n",
			}}
			if drift == "unknown" {
				r.files["s3redis.conf"] += "include /private/" + fakeSecret
			}
			old := maps.Clone(r.files)
			service := New(db, r)
			plan, err := service.Plan("s3", "s4")
			if err != nil {
				t.Fatal(err)
			}
			task := runReplacement(t, service, plan)
			if old["s3my.cnf"] != r.files["s3my.cnf"] || old["s3redis.conf"] != r.files["s3redis.conf"] || r.retainedStopped {
				t.Fatal("modified original host")
			}
			if drift == "" {
				if task.Status != "success" || !slices.Equal(r.writes, []string{"my.cnf", "redis.conf"}) || !strings.Contains(r.files["s4my.cnf"], "server-id=4") || strings.Contains(r.files["s4redis.conf"], "replicaof primary") {
					t.Fatalf("bad migration: %s", task.Error)
				}
				return
			}
			if task.Status != "failed" || drift == "unknown" && len(r.active) > 0 || drift == "source" && r.mysqlMoved || drift == "nacos" && r.nacosStopped || drift == "live" && r.redisStopped || drift == "late" && !r.redisStopped {
				t.Fatalf("incorrect failure boundary: %s %s", task.Status, task.Error)
			}
			for _, id := range []string{"mysql-s3", "nacos-s3", "redis-s3"} {
				v, err := db.GetAppInstance(id)
				if err != nil || v.ServerID != "s3" {
					t.Fatal("published incomplete replacement")
				}
			}
		})
	}
}
