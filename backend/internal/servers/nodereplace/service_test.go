package nodereplace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"aifar-deployment/backend/internal/adapter"
	"aifar-deployment/backend/internal/apps/nacos"
	"aifar-deployment/backend/internal/apps/redis"
	"aifar-deployment/backend/internal/store"
	"aifar-deployment/backend/internal/worker"
)

const fakeSecret = "test-secret.123"

type stoppedRemote struct{ *fakeRemote }

func (stoppedRemote) Run(context.Context, store.Server, string) (adapter.CommandResult, error) {
	return adapter.CommandResult{}, errors.New("retired service is stopped")
}

type checkLog struct{}

func (checkLog) Info(string, ...any)  {}
func (checkLog) Error(string, ...any) {}

func TestReplacementRejectsLateCollectorWrites(t *testing.T) {
	data := replacementFixture(t)
	service := New(data, newFakeRemote())
	plan, err := service.Plan("s3", "s4")
	if err != nil {
		t.Fatal(err)
	}
	// The collector lists instances before scheduling its remote checks.
	// Commit between the list and the checks to force the stale interleaving.
	old, err := data.ListAppInstances()
	if err != nil {
		t.Fatal(err)
	}
	snapshot := store.StatusSnapshot{Scope: "app.instance", ResourceID: "redis-s3", ServerID: "s3", Status: "failed"}
	if _, _, err := data.UpsertStatusSnapshot(snapshot); err != nil {
		t.Fatal(err)
	}
	if task := runReplacement(t, service, plan); task.Status != "success" {
		t.Fatal(task.Error)
	}
	remote := stoppedRemote{newFakeRemote()}
	for _, prior := range old {
		if prior.App != "nacos" && prior.ID != "redis-s3" {
			continue
		}
		server, err := data.GetServer(prior.ServerID, true)
		if err != nil {
			t.Fatal(err)
		}
		want, err := data.GetAppInstance(prior.ID)
		if err != nil {
			t.Fatal(err)
		}
		if prior.App == "nacos" {
			_, err = nacos.NewService(data, remote).Check(context.Background(), nacos.CheckRequest{Instance: prior, Server: server}, checkLog{}, nil)
		} else {
			_, err = redis.NewService(data, remote).Check(context.Background(), redis.CheckRequest{Instance: prior, Server: server, Actor: "collector"}, checkLog{}, nil)
		}
		if err == nil {
			t.Fatal("expected stopped-service probe to fail")
		}
		got, err := data.GetAppInstance(prior.ID)
		if err != nil || got.ServerID != want.ServerID || got.Metadata != want.Metadata || got.Status != want.Status {
			t.Errorf("%s stale check changed committed record: server=%s want=%s err=%v", prior.ID, got.ServerID, want.ServerID, err)
		}
	}
	if got, err := data.GetStatusSnapshot(snapshot.Scope, snapshot.ResourceID); err != nil || got.ServerID != "s4" || got.Status != "running" || got.Version != 2 {
		t.Errorf("missing verified replacement snapshot: %+v %v", got, err)
	}
	if _, _, err := data.UpsertStatusSnapshot(snapshot); !errors.Is(err, store.ErrAppInstanceConflict) {
		t.Errorf("late snapshot not rejected: %v", err)
	}
}

func TestReplacementPublishesVerifiedHealthBeforeFirstPoll(t *testing.T) {
	data := replacementFixture(t)
	fake := newFakeRemote()
	service := New(data, fake)
	// Reproduce a resumed task whose source already has stale component checks.
	for app, status := range map[string]string{"nacos": "unavailable", "redis": "failed"} {
		old, err := data.GetAppInstance(app + "-s3")
		if err != nil {
			t.Fatal(err)
		}
		old.Status = status
		old.Metadata = strings.TrimSuffix(old.Metadata, "}") + `,"lastCheck":{"status":"failed","message":"retired"},"details":{"error":"retired"}}`
		if app == "redis" {
			old.Metadata = strings.TrimSuffix(old.Metadata, "}") + `,"sentinelLastCheck":{"status":"failed","error":"retired"}}`
		}
		if _, err := data.SaveAppInstance(old); err != nil {
			t.Fatal(err)
		}
		for _, state := range []string{"running", status} {
			if _, _, err := data.UpsertStatusSnapshot(store.StatusSnapshot{
				Scope: "app.instance", ResourceID: old.ID, ServerID: "s3", Status: state, LastError: "retired",
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	plan, err := service.Plan("s3", "s4")
	if err != nil {
		t.Fatal(err)
	}
	if task := runReplacement(t, service, plan); task.Status != "success" {
		t.Fatal(task.Error)
	}
	for _, app := range []string{"mysql", "nacos", "redis"} {
		id := app + "-s3"
		got, err := data.GetAppInstance(id)
		if err != nil || got.ServerID != "s4" || got.Status != "running" || strings.Contains(got.Metadata, "retired") {
			t.Errorf("%s inherited source health: %s %v", app, got.Status, err)
		}
		var meta struct {
			LastCheck, SentinelLastCheck struct{ Status, CheckedAt string }
		}
		if err := json.Unmarshal([]byte(got.Metadata), &meta); err != nil || meta.LastCheck.Status != "running" || meta.LastCheck.CheckedAt == "" ||
			(app == "redis" && meta.SentinelLastCheck != meta.LastCheck) {
			t.Errorf("%s missing fresh component checks: %+v", app, meta)
		}
		snap, err := data.GetStatusSnapshot("app.instance", id)
		var payload struct{ ServerID, InstanceID, App, Status string }
		if err != nil || snap.ServerID != "s4" || snap.Status != "running" || snap.LastError != "" ||
			(app != "mysql" && snap.Version != 3) || json.Unmarshal([]byte(snap.Payload), &payload) != nil ||
			payload.ServerID != "s4" || payload.InstanceID != id || payload.App != app || payload.Status != "running" {
			t.Errorf("%s incorrect first snapshot: %+v %v", app, snap, err)
		}
		if app != "mysql" {
			history, err := data.ListStatusSnapshotHistory("app.instance", id, 3)
			if err != nil || len(history) != 3 || history[0].ServerID != "s4" || history[0].Version != 3 || history[1].ServerID != "s3" {
				t.Errorf("missing transition in %s history: %+v %v", app, history, err)
			}
		}
	}
}

func TestReplacementRollsBackHealthOnOwnershipConflict(t *testing.T) {
	data := replacementFixture(t)
	if err := data.ReserveNodeReplacement("s3", "s4"); err != nil {
		t.Fatal(err)
	}
	old := store.StatusSnapshot{Scope: "app.instance", ResourceID: "mysql-s3", ServerID: "s3", Status: "failed"}
	if _, _, err := data.UpsertStatusSnapshot(old); err != nil {
		t.Fatal(err)
	}
	records := []store.NodeReplacementRecord{
		{InstanceID: old.ResourceID, ExpectedServerID: "s3", ServerID: "s4", Metadata: "{}"},
		{InstanceID: "redis-s1", ExpectedServerID: "s3", ServerID: "s4", Metadata: "{}"},
	}
	if err := data.CompleteNodeReplacement("s3", "s4", "mysql-cluster", records); !errors.Is(err, store.ErrNodeReplacementConflict) {
		t.Fatalf("expected ownership conflict: %v", err)
	}
	if got, err := data.GetAppInstance(old.ResourceID); err != nil || got.ServerID != old.ServerID || got.Status != "installed" {
		t.Fatalf("partial move: %+v %v", got, err)
	}
	if got, err := data.GetStatusSnapshot(old.Scope, old.ResourceID); err != nil || got.ServerID != old.ServerID || got.Status != old.Status || got.Version != 1 {
		t.Fatalf("partial snapshot: %+v %v", got, err)
	}
	if history, err := data.ListStatusSnapshotHistory(old.Scope, old.ResourceID, 2); err != nil || len(history) != 1 {
		t.Fatalf("partial history: %+v %v", history, err)
	}
}

func TestReplacementRejectsLostTargetHealthBeforeCommit(t *testing.T) {
	for _, app := range []string{"nacos", "redis"} {
		t.Run(app, func(t *testing.T) {
			data := replacementFixture(t)
			fake := newFakeRemote()
			fake.failFinalComponent = app
			service := New(data, fake)
			plan, err := service.Plan("s3", "s4")
			if err != nil {
				t.Fatal(err)
			}
			if task := runReplacement(t, service, plan); task.Status != "failed" || !fake.redisStopped {
				t.Fatalf("verification did not block publication: %s %s", task.Status, task.Error)
			}
			for _, id := range []string{"mysql-s3", "nacos-s3", "redis-s3"} {
				if got, err := data.GetAppInstance(id); err != nil || got.ServerID != "s3" {
					t.Fatalf("published %s without successful verification", id)
				}
			}
		})
	}
}

func TestReplacementVerifiesMySQLBeforePublishingHealth(t *testing.T) {
	data := replacementFixture(t)
	fake := newFakeRemote()
	service := New(data, fake)
	// A collector can record a failed probe on the retired source while
	// Nacos and Redis are still moving. A resumed plan also sees this metadata.
	old, err := data.GetAppInstance("mysql-s3")
	if err != nil {
		t.Fatal(err)
	}
	old.Status = "failed"
	old.Metadata = strings.TrimSuffix(old.Metadata, "}") + `,"lastCheck":{"status":"failed","details":{"error":"source stopped"}}}`
	if _, err := data.SaveAppInstance(old); err != nil {
		t.Fatal(err)
	}
	plan, err := service.Plan("s3", "s4")
	if err != nil {
		t.Fatal(err)
	}
	fake.failFinalMySQL = true
	if task := runReplacement(t, service, plan); task.Status != "failed" || !fake.redisStopped {
		t.Fatalf("missing final health gate: %s %s", task.Status, task.Error)
	}
	got, err := data.GetAppInstance(old.ID)
	if err != nil || got.ServerID != "s3" || got.Status != "failed" {
		t.Fatalf("published an unverified target: %s %s %v", got.ServerID, got.Status, err)
	}
	fake.failFinalMySQL = false
	if task := runReplacement(t, service, plan); task.Status != "success" {
		t.Fatal(task.Error)
	}
	got, err = data.GetAppInstance(old.ID)
	if err != nil || got.ServerID != "s4" || got.Status != "running" || strings.Contains(got.Metadata, "source stopped") {
		t.Fatalf("target inherited source health: %s %s %v", got.ServerID, got.Status, err)
	}
	got.Status = "failed"
	if err := data.UpdateAppInstanceStatus(got); err != nil {
		t.Fatal(err)
	}
	if fresh, err := data.GetAppInstance(old.ID); err != nil || fresh.Status != "failed" {
		t.Fatalf("real target failure suppressed: %s %v", fresh.Status, err)
	}
}

func TestReplaceWorkerCommitsOnlyAfterAllComponentsAndCanResume(t *testing.T) {
	data := replacementFixture(t)
	fake := newFakeRemote()
	service := New(data, fake)
	plan, err := service.Plan("s3", "s4")
	if err != nil {
		t.Fatal(err)
	}
	fake.failRedisRetire = true
	first := runReplacement(t, service, plan)
	if first.Status != "failed" {
		t.Fatalf("first run: %s (%s)", first.Status, first.Error)
	}
	if !fake.mysqlMoved || !fake.nacosStopped || fake.redisStopped || fake.retainedStopped {
		t.Fatalf("unexpected changes after failure: %+v", fake)
	}
	for _, app := range []string{"mysql", "nacos", "redis"} {
		instance, err := data.GetAppInstance(app + "-s3")
		if err != nil || instance.ServerID != "s3" {
			t.Fatalf("%s recorded before verification: %+v %v", app, instance, err)
		}
	}
	if !errors.Is(data.CheckNodeReplacement("s3", "different"), store.ErrNodeReplacementConflict) {
		t.Fatal("retry could switch to a different target")
	}
	fake.failRedisRetire = false
	last := runReplacement(t, service, plan)
	if last.Status != "success" || !fake.redisStopped || fake.retainedStopped {
		t.Fatalf("retry: %s (%s) stopped=%v retained=%v", last.Status, last.Error, fake.redisStopped, fake.retainedStopped)
	}
	for _, app := range []string{"mysql", "nacos", "redis"} {
		for i := 1; i <= 3; i++ {
			old := fmt.Sprintf("s%d", i)
			expected := old
			if i == 3 {
				expected = "s4"
			}
			instance, err := data.GetAppInstance(app + "-" + old)
			if err != nil || instance.ServerID != expected {
				t.Fatalf("%s instance: %+v %v, want %s", app, instance, err, expected)
			}
		}
		members, err := data.ListAppClusterMembers(app + "-cluster")
		if err != nil || len(members) != 3 || !slices.ContainsFunc(members, func(m store.AppClusterMember) bool {
			return m.InstanceID == app+"-s3" && m.ServerID == "s4"
		}) {
			t.Fatalf("%s registered membership: %+v %v", app, members, err)
		}
	}
	members, err := data.ListAppClusterMembers("mysql-cluster")
	if err != nil || !slices.ContainsFunc(members, func(m store.AppClusterMember) bool {
		return m.InstanceID == "mysql-s3" && m.ServerID == "s4" && m.Role == "SECONDARY"
	}) {
		t.Fatalf("MySQL authoritative membership: %+v %v", members, err)
	}
	if _, err := data.GetBoundCredential("mysql-s3", "admin", false); err != nil {
		t.Fatalf("original credential binding lost: %v", err)
	}
}

func TestReplacementRejectsOccupiedTargetAndLeavesUnrelatedSourceApps(t *testing.T) {
	data := replacementFixture(t)
	service := New(data, newFakeRemote())
	instance, err := data.SaveAppInstance(store.AppInstance{App: "minio", ServerID: "s4", Metadata: "{}"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Plan("s3", "s4"); !errors.Is(err, ErrTarget) {
		t.Fatalf("occupied target: %v", err)
	}
	instance.ServerID = "s3"
	if _, err := data.SaveAppInstance(instance); err != nil {
		t.Fatal(err)
	}
	plan, err := service.Plan("s3", "s4")
	if err != nil || len(plan.Instances()) != 9 {
		t.Fatalf("unrelated source app should not be migrated: %v", err)
	}
}

func TestNacosMembershipAndRedisReplicationRequireLivePeers(t *testing.T) {
	nacos := `{"code":200,"data":[{"address":"10.0.0.1:8848","state":"UP"},{"address":"10.0.0.2:8848","state":"UP"}]}`
	expected := []string{"10.0.0.1:8848", "10.0.0.2:8848"}
	if !nacosViewMatches(nacos, expected) || nacosViewMatches(strings.Replace(nacos, "UP", "DOWN", 1), expected) {
		t.Fatal("Nacos membership did not distinguish healthy and degraded nodes")
	}
	master := parseRedisInfo("role:master\nmaster_replid:same\nmaster_repl_offset:100")
	replica := parseRedisInfo("role:slave\nmaster_replid:same\nmaster_host:10.0.0.1\nmaster_port:6379\nmaster_link_status:up\nmaster_sync_in_progress:0\nslave_repl_offset:100")
	if !redisReplicaCaughtUp(master, replica, "10.0.0.1", 6379) {
		t.Fatal("healthy replica rejected")
	}
	replica["slave_repl_offset"] = "99"
	if redisReplicaCaughtUp(master, replica, "10.0.0.1", 6379) {
		t.Fatal("lagging replica accepted")
	}
}

func replacementFixture(t *testing.T) *store.Store {
	t.Helper()
	dir := t.TempDir()
	data, err := store.OpenWithSecret(filepath.Join(dir, "test.db"), fakeSecret)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = data.Close() })
	for i := 1; i <= 4; i++ {
		id := fmt.Sprintf("s%d", i)
		if _, err := data.SaveServer(store.Server{ID: id, Host: fmt.Sprintf("10.0.0.%d", i), Name: id, Port: 22, Username: "root", Password: fakeSecret, AuthType: "password"}); err != nil {
			t.Fatal(err)
		}
	}
	for _, definition := range []struct {
		app, version, topology, purpose, archive, meta string
	}{
		{"mysql", "8.4.13", "innodb-cluster", "admin", "mysql-test.tar", `{"clusterId":"mysql-cluster","clusterName":"cluster","port":3306}`},
		{"nacos", "2.4.3", "cluster", "nacos", "nacos-server-test.tar.gz", `{"clusterId":"nacos-cluster","port":8848,"dbEnabled":true,"dbHost":"10.0.0.1","dbPort":3306,"dbName":"nacos"}`},
		{"redis", "7.2.14", "sentinel", "redis", "redis-test.tar.gz", `{"clusterId":"redis-cluster","masterName":"mymaster","sentinel":true,"sentinelQuorum":2}`},
	} {
		resource := filepath.Join(dir, definition.archive)
		if err := os.WriteFile(resource, []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := data.UpsertResource(store.Resource{App: definition.app, Version: definition.version, Part: "backend", Path: resource}); err != nil {
			t.Fatal(err)
		}
		var instances []store.AppInstance
		var members []store.AppClusterMember
		for i := 1; i <= 3; i++ {
			serverID := fmt.Sprintf("s%d", i)
			id := definition.app + "-" + serverID
			instances = append(instances, store.AppInstance{
				ID: id, ServerID: serverID, App: definition.app, Version: definition.version,
				Status: "installed", Topology: definition.topology, Metadata: definition.meta,
			})
			members = append(members, store.AppClusterMember{InstanceID: id, ServerID: serverID,
				ClusterID: definition.app + "-cluster", Role: "SECONDARY", Status: "ONLINE"})
		}
		if _, err := data.SaveAppClusterDeployment(store.AppCluster{
			ID: definition.app + "-cluster", Name: definition.app + "-cluster", App: definition.app,
			Topology: definition.topology, Status: "active",
		}, instances, members); err != nil {
			t.Fatal(err)
		}
		credential, err := data.SaveCredential(store.Credential{
			Name: definition.app, Kind: definition.app, Username: "testuser", Status: "active", Secret: map[string]string{"password": fakeSecret},
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, instance := range instances {
			if _, err := data.BindCredential(store.CredentialBinding{CredentialID: credential.ID, AppInstanceID: instance.ID, Purpose: definition.purpose}); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, name := range []string{"jdk-x64-linux.tar.gz", "jdk-aarch64-linux.tar.gz"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return data
}

func runReplacement(t *testing.T, service Service, plan Plan) store.Task {
	t.Helper()
	manager := worker.NewManager(service.data)
	task, err := manager.Start(TaskType, "s3", "owner", func(ctx context.Context, log worker.Logger) error {
		return service.Run(ctx, plan, "en", log)
	})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		task, logs, err := service.data.GetTask(task.ID)
		if err == nil && (task.Status == "success" || task.Status == "failed") {
			for _, entry := range logs {
				if strings.Contains(entry.Message, fakeSecret) {
					t.Fatal("credential was written to task log")
				}
			}
			return task
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("replacement task did not finish")
	return store.Task{}
}

type fakeRemote struct {
	active             map[string]bool
	nacosFiles         map[string]string
	mysqlScripts       map[string]string
	mysqlMoved         bool
	nacosStopped       bool
	redisStopped       bool
	retainedStopped    bool
	failRedisRetire    bool
	failFinalMySQL     bool
	failFinalComponent string
}

func newFakeRemote() *fakeRemote {
	baseline := "10.0.0.1:8848\n10.0.0.2:8848\n10.0.0.3:8848\n"
	return &fakeRemote{active: map[string]bool{}, mysqlScripts: map[string]string{},
		nacosFiles: map[string]string{"s1": baseline, "s2": baseline, "s3": baseline}}
}

func (f *fakeRemote) UploadFile(_ context.Context, server store.Server, local, remote string, _ os.FileMode) error {
	if strings.HasSuffix(remote, "/install-redis.sh") {
		script, err := os.ReadFile(local)
		if err != nil {
			return err
		}
		if !strings.Contains(string(script), "writing Redis configuration") || !strings.Contains(string(script), "writing Redis systemd unit") {
			return errRedis
		}
	}
	if strings.HasSuffix(remote, "replace-secondary-cluster.sh") {
		bytes, err := os.ReadFile(local)
		if err != nil {
			return err
		}
		f.mysqlScripts[remote] = string(bytes)
	}
	return nil
}

func (f *fakeRemote) Run(_ context.Context, server store.Server, command string) (adapter.CommandResult, error) {
	result := adapter.CommandResult{}
	switch {
	case command == "cat /etc/machine-id":
		result.Stdout = strings.Repeat(strings.TrimPrefix(server.ID, "s"), 32)
	case command == "uname -m":
		result.Stdout = "x86_64"
	case command == "systemctl show -p Environment --value aifar-nacos":
		result.Stdout = "JAVA_HOME=/aifar/jdk JVM_XMS=512m JVM_XMX=768m JVM_XMN=256m"
	case strings.HasPrefix(command, "cat ") && strings.Contains(command, "cluster.conf"):
		result.Stdout = f.nacosFiles[server.ID]
	case strings.Contains(command, "/conf/my.cnf"):
		result.Stdout = "[mysqld]\nmax_connections=500\n"
	case strings.Contains(command, "/conf/redis.conf"):
		result.Stdout = "maxmemory 256mb\n"
	case strings.Contains(command, "/conf/sentinel.conf"):
		result.Stdout = "sentinel monitor mymaster 10.0.0.1 6379 2\n"
	case strings.Contains(command, "stat -c") && strings.Contains(command, "application.properties"):
		result.Stdout = "db.num=1\ndb.url.0=jdbc:mysql://10.0.0.1:3306/nacos\ndb.password.0=" + fakeSecret + "\n"
	case strings.Contains(command, "marker="):
		result.Stdout = "fresh"
		for _, app := range []string{"mysql", "nacos", "redis"} {
			if strings.Contains(command, "unit='aifar-"+app+"'") && f.active[app] {
				result.Stdout = "active"
			}
		}
	case strings.HasPrefix(command, "sh ") && strings.Contains(command, "/replace-secondary-cluster.sh"):
		script := f.mysqlScripts[strings.Trim(strings.TrimPrefix(command, "sh "), "'")]
		if strings.Contains(script, `const phase = "verify"`) && f.failFinalMySQL {
			return result, errMySQL
		}
		if strings.Contains(script, `const phase = "finish"`) {
			f.mysqlMoved = true
		}
	case strings.HasPrefix(command, "sh ") && strings.Contains(command, "install-mysql.sh"):
		f.active["mysql"] = true
	case strings.HasPrefix(command, "sh ") && strings.Contains(command, "install-nacos.sh"):
		f.active["nacos"] = true
		f.nacosFiles["s4"] = strings.TrimSpace(f.nacosFiles["s3"]) + "\n10.0.0.4:8848\n"
	case strings.Contains(command, "AIFAR_REDIS_SENTINEL_CONFIGURE"):
		f.active["redis"] = true
	case strings.Contains(command, "systemctl disable --now"):
		if f.failRedisRetire && strings.Contains(command, "'aifar-redis-sentinel'") {
			return result, errRedis
		}
		if server.ID != "s3" {
			f.retainedStopped = true
		}
		if strings.Contains(command, "'aifar-nacos'") {
			for _, required := range []string{"aifar-nacos.service.d", "trap cleanup EXIT", "ExecStop=", "SuccessExitStatus=143", "systemctl daemon-reload"} {
				if pos := strings.Index(command, required); pos < 0 || pos > strings.Index(command, "systemctl disable --now") {
					return result, fmt.Errorf("missing legacy Nacos stop preparation: %s", required)
				}
			}
			if strings.Contains(command, "reset-failed") || !strings.Contains(command, `ActiveState --value "$unit")" = inactive`) ||
				!strings.Contains(command, `MainPID --value "$unit")" = 0`) {
				return result, errors.New("retirement must verify a clean stop")
			}
			f.nacosStopped = true
		}
		if strings.Contains(command, "'aifar-redis'") {
			if !strings.Contains(command, `redis_systemctl "$unit" disable`) || !strings.Contains(command, "trap cleanup_redis_stop EXIT") {
				return result, errors.New("retiring legacy Redis must bypass unauthenticated shutdown")
			}
			f.redisStopped = true
		}
	}
	return result, nil
}

func (f *fakeRemote) RunWithInput(_ context.Context, server store.Server, command string, input []byte) (adapter.CommandResult, error) {
	result := adapter.CommandResult{}
	switch {
	case strings.Contains(command, "v1/auth/users/login"):
		result.Stdout = `{"accessToken":"fake-token"}`
	case strings.Contains(string(input), "v1/core/cluster/nodes"):
		if f.redisStopped && server.ID == "s4" && f.failFinalComponent == "nacos" {
			return result, errNacos
		}
		nodes := []map[string]string{}
		for _, address := range strings.Fields(f.nacosFiles[server.ID]) {
			nodes = append(nodes, map[string]string{"address": address, "state": "UP"})
		}
		data, _ := json.Marshal(map[string]any{"code": 200, "data": nodes})
		result.Stdout = string(data)
	case strings.Contains(command, "cluster.conf"):
		f.nacosFiles[server.ID] = string(input)
	case strings.Contains(command, "'CONFIG' 'GET'"):
		result.Stdout = "maxmemory\n268435456\n"
	case strings.Contains(command, "'INFO' 'replication'"):
		if f.redisStopped && server.ID == "s1" && f.failFinalComponent == "redis" {
			return result, errRedis
		}
		if server.ID == "s1" {
			result.Stdout = "role:master\nmaster_replid:current\nmaster_repl_offset:100"
		} else {
			result.Stdout = "role:slave\nmaster_host:10.0.0.1\nmaster_port:6379\nmaster_link_status:up\nmaster_sync_in_progress:0\nmaster_replid:current\nslave_repl_offset:100"
		}
	case strings.Contains(command, "'CKQUORUM'"):
		result.Stdout = "OK 3 usable Sentinels"
	case strings.Contains(command, "'get-master-addr-by-name'"):
		result.Stdout = "10.0.0.1\n6379"
	case strings.Contains(command, "'sentinels'"):
		for i := 1; i <= 4; i++ {
			if server.ID == fmt.Sprintf("s%d", i) || (i == 3 && f.redisStopped) {
				continue
			}
			result.Stdout += fmt.Sprintf("name\nsentinel%d\nip\n10.0.0.%d\nport\n26379\nflags\nsentinel\n", i, i)
		}
	case strings.Contains(command, "'replicas'"):
		result.Stdout = "name\nnew\nip\n10.0.0.4\nport\n6379\nflags\nslave"
	default:
		return result, fmt.Errorf("unexpected fake input operation: %s", command)
	}
	return result, nil
}
