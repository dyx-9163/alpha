package mysql

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"aifar-deployment/backend/internal/adapter"
	"aifar-deployment/backend/internal/apps/registry"
	"aifar-deployment/backend/internal/store"
)

type fakeStore struct {
	servers     map[string]store.Server
	instances   []store.AppInstance
	credentials map[string]store.Credential
	cluster     store.AppCluster
	members     []store.AppClusterMember
}

func (f *fakeStore) GetBoundCredential(appInstanceID, purpose string, includeSecret bool) (store.Credential, error) {
	credential, ok := f.credentials[appInstanceID]
	if !ok || purpose != "admin" || credential.Status != "active" {
		return store.Credential{}, store.ErrBoundCredentialNotFound
	}
	if !includeSecret {
		credential.Secret = nil
	}
	return credential, nil
}

func (f *fakeStore) GetServer(id string, includeSecret bool) (store.Server, error) {
	return f.servers[id], nil
}

func (f *fakeStore) SaveAppInstance(v store.AppInstance) (store.AppInstance, error) {
	now := time.Now()
	if v.ID == "" {
		v.ID = store.NewID("app")
		v.CreatedAt = now
	}
	for idx, existing := range f.instances {
		if existing.ID == v.ID {
			if v.CreatedAt.IsZero() {
				v.CreatedAt = existing.CreatedAt
			}
			v.UpdatedAt = now
			f.instances[idx] = v
			return v, nil
		}
	}
	if v.CreatedAt.IsZero() {
		v.CreatedAt = now
	}
	v.UpdatedAt = now
	f.instances = append(f.instances, v)
	return v, nil
}

func (f *fakeStore) ListAppInstances() ([]store.AppInstance, error) {
	out := make([]store.AppInstance, len(f.instances))
	copy(out, f.instances)
	return out, nil
}

func (f *fakeStore) SaveAppInstanceObservation(instance store.AppInstance, observation store.AppInstanceObservation) error {
	for index, current := range f.instances {
		if current.ID != instance.ID || !current.UpdatedAt.Equal(instance.UpdatedAt) {
			continue
		}
		metadata := appMetadata(current)
		maps.Copy(metadata, observation.Metadata)
		if observation.ClearInstallFailure {
			clearRecoveredInstallFailure(metadata, observation.Status)
		}
		encoded, err := json.Marshal(metadata)
		if err != nil {
			return err
		}
		current.Metadata = string(encoded)
		if observation.Status != "" {
			current.Status = observation.Status
		}
		if current.Topology == "" {
			current.Topology = observation.DefaultTopology
		}
		f.instances[index] = current
	}
	return nil
}

func (f *fakeStore) DeleteAppInstance(id string) error {
	next := f.instances[:0]
	for _, instance := range f.instances {
		if instance.ID != id {
			next = append(next, instance)
		}
	}
	f.instances = next
	return nil
}

func (f *fakeStore) SaveAppClusterDeployment(cluster store.AppCluster, instances []store.AppInstance, members []store.AppClusterMember) ([]store.AppInstance, error) {
	f.cluster = cluster
	f.members = append([]store.AppClusterMember(nil), members...)
	saved := make([]store.AppInstance, 0, len(instances))
	for _, instance := range instances {
		item, err := f.SaveAppInstance(instance)
		if err != nil {
			return nil, err
		}
		saved = append(saved, item)
	}
	return saved, nil
}

type fakeRemote struct {
	mu             sync.Mutex
	commands       []string
	blockInstall   bool
	installStarted chan string
	releaseInstall chan struct{}
	primaryOutput  string
	runtimeOutput  string
	uploads        []credentialTransportUpload
}

type credentialTransportUpload struct {
	serverID   string
	remotePath string
	mode       os.FileMode
	content    string
}

func (f *fakeRemote) Run(ctx context.Context, server store.Server, command string) (adapter.CommandResult, error) {
	if f.blockInstall && strings.Contains(command, "install-mysql.sh") {
		f.installStarted <- server.ID
		select {
		case <-ctx.Done():
			return adapter.CommandResult{}, ctx.Err()
		case <-f.releaseInstall:
		}
	}
	f.mu.Lock()
	f.commands = append(f.commands, command)
	f.mu.Unlock()
	if strings.Contains(command, "AIFAR_MYSQL_RUNTIME_PROBE=1") {
		output := f.runtimeOutput
		if strings.TrimSpace(output) == "" {
			output = "runtimeStatus=running\nmysqlPingStatus=running\nmysqlServiceStatus=running\nmysqlPortStatus=running\nmysqlRuntimeSource=mysqladmin\n"
		}
		return adapter.CommandResult{Stdout: output}, nil
	}
	if strings.Contains(command, "replication_group_members") {
		return adapter.CommandResult{Stdout: f.primaryOutput}, nil
	}
	return adapter.CommandResult{Stdout: "ok"}, nil
}

func (f *fakeRemote) UploadFile(ctx context.Context, server store.Server, localPath, remotePath string, mode os.FileMode) error {
	content, err := os.ReadFile(localPath)
	if err != nil {
		return err
	}
	f.mu.Lock()
	f.uploads = append(f.uploads, credentialTransportUpload{serverID: server.ID, remotePath: remotePath, mode: mode, content: string(content)})
	f.mu.Unlock()
	return nil
}

type fakeLogger struct{}

func (fakeLogger) Info(format string, args ...any)  {}
func (fakeLogger) Error(format string, args ...any) {}

type recordingLogger struct {
	mu    sync.Mutex
	lines []string
}

func (r *recordingLogger) Info(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lines = append(r.lines, fmt.Sprintf(format, args...))
}

func (r *recordingLogger) Error(format string, args ...any) {
	r.Info(format, args...)
}

func (r *recordingLogger) joined() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.lines, "\n")
}

func (f *fakeRemote) joinedCommands() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.commands, "\n")
}

func (f *fakeRemote) joinedExecutableEvidence() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	parts := append([]string(nil), f.commands...)
	for _, upload := range f.uploads {
		if strings.HasSuffix(upload.remotePath, ".sh") {
			parts = append(parts, upload.content)
		}
	}
	return strings.Join(parts, "\n")
}

func TestServiceInstallsStandaloneMySQLAndRecordsInstalledInstance(t *testing.T) {
	root := t.TempDir()
	archive := filepath.Join(root, "mysql-aifar-8.0.36-official-bundle.tar")
	if err := os.WriteFile(archive, []byte("mysql"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := &fakeStore{servers: map[string]store.Server{
		"srv-1": {ID: "srv-1", Name: "db-1", Host: "10.0.0.4", Username: "root", DeployDir: "/aifar/apps"},
	}}
	remote := &fakeRemote{}
	service := NewService(s, remote)
	err := service.Install(context.Background(), InstallRequest{
		Version:         "8.0.36",
		ServerID:        "srv-1",
		Topology:        "single",
		Language:        "en",
		DefaultPassword: "Oversea.123",
		Parameters:      map[string]any{"port": 3307, "rootUser": "root", "rootPassword": "explicit-install-secret"},
	}, []store.Resource{{App: "mysql", Part: "backend", Version: "8.0.36", Path: archive}}, fakeLogger{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.instances) != 1 {
		t.Fatalf("expected one mysql instance, got %d", len(s.instances))
	}
	instance := s.instances[0]
	if instance.Status != "installed" || instance.Topology != "standalone" || instance.App != "mysql" {
		t.Fatalf("expected installed standalone mysql instance: %+v", instance)
	}
	if strings.Contains(instance.Metadata, "Oversea.123") {
		t.Fatalf("metadata must not store root password: %s", instance.Metadata)
	}
	if !strings.Contains(instance.Metadata, `"port":3307`) || !strings.Contains(instance.Metadata, `"endpoint":"10.0.0.4:3307"`) {
		t.Fatalf("metadata should include endpoint and port: %s", instance.Metadata)
	}
	joinedCommands := remote.joinedCommands()
	if !strings.Contains(joinedCommands, "install-mysql.sh") {
		t.Fatalf("expected mysql install script to run: %s", joinedCommands)
	}
}

func TestServiceInstallsInnoDBClusterAndRecordsEachNode(t *testing.T) {
	root := t.TempDir()
	archive := filepath.Join(root, "mysql-aifar-8.0.36-official-bundle.tar")
	if err := os.WriteFile(archive, []byte("mysql"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := &fakeStore{servers: map[string]store.Server{
		"srv-1": {ID: "srv-1", Name: "mysql-1", Host: "10.0.0.1", DeployDir: "/aifar/apps"},
		"srv-2": {ID: "srv-2", Name: "mysql-2", Host: "10.0.0.2", DeployDir: "/aifar/apps"},
		"srv-3": {ID: "srv-3", Name: "mysql-3", Host: "10.0.0.3", DeployDir: "/aifar/apps"},
	}}
	remote := &fakeRemote{}
	service := NewService(s, remote)
	err := service.Install(context.Background(), InstallRequest{
		Version:         "8.0.36",
		Topology:        "innodb-cluster",
		Language:        "en",
		DefaultPassword: "Oversea.123",
		ServerIDs:       []string{"srv-1", "srv-2", "srv-3"},
		Parameters:      map[string]any{"port": 3306, "rootUser": "root", "rootPassword": "explicit-install-secret", "clusterName": "aifarCluster"},
	}, []store.Resource{{App: "mysql", Part: "backend", Version: "8.0.36", Path: archive}}, fakeLogger{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.instances) != 3 {
		t.Fatalf("expected three mysql cluster instances, got %d", len(s.instances))
	}
	if !strings.HasPrefix(s.cluster.ID, "cluster_") || s.cluster.Name != "aifarCluster" || len(s.members) != 3 {
		t.Fatalf("expected authoritative cluster topology, cluster=%+v members=%+v", s.cluster, s.members)
	}
	for _, instance := range s.instances {
		if !strings.Contains(instance.Metadata, `"clusterId":"`+s.cluster.ID+`"`) {
			t.Fatalf("instance %s does not reference authoritative cluster %s: %s", instance.ID, s.cluster.ID, instance.Metadata)
		}
	}
	if s.instances[0].Topology != "innodb-cluster" || strings.Contains(s.instances[0].Metadata, "Oversea.123") {
		t.Fatalf("expected safe cluster metadata: %+v", s.instances[0])
	}
	executableEvidence := remote.joinedExecutableEvidence()
	if strings.Count(executableEvidence, `"$MYSQLSH" --js --file`) != 1 || !strings.Contains(executableEvidence, `MYSQLSH="$INSTALL_ROOT/mysql-shell/bin/mysqlsh"`) {
		t.Fatalf("expected one innodb cluster bootstrap action: %s", executableEvidence)
	}
}

func TestServiceInstallsInnoDBClusterWithIntegratedRouterTargets(t *testing.T) {
	root := t.TempDir()
	archive := filepath.Join(root, "mysql-aifar-8.0.36-official-bundle.tar")
	if err := os.WriteFile(archive, []byte("mysql"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := &fakeStore{servers: map[string]store.Server{
		"srv-1":    {ID: "srv-1", Name: "mysql-1", Host: "10.0.0.1", DeployDir: "/aifar/apps"},
		"srv-2":    {ID: "srv-2", Name: "mysql-2", Host: "10.0.0.2", DeployDir: "/aifar/apps"},
		"srv-3":    {ID: "srv-3", Name: "mysql-3", Host: "10.0.0.3", DeployDir: "/aifar/apps"},
		"router-1": {ID: "router-1", Name: "router-1", Host: "10.0.0.9", DeployDir: "/aifar/apps"},
	}}
	remote := &fakeRemote{}
	service := NewService(s, remote)
	err := service.Install(context.Background(), InstallRequest{
		Version:         "8.0.36",
		Topology:        "innodb-cluster",
		Language:        "en",
		DefaultPassword: "Oversea.123",
		ServerIDs:       []string{"srv-1", "srv-2", "srv-3", "router-1"},
		Parameters: map[string]any{
			"port":            3306,
			"rootUser":        "root",
			"rootPassword":    "Oversea.123",
			"clusterName":     "aifarCluster",
			"mysqlServerIds":  []any{"srv-1", "srv-2", "srv-3"},
			"installRouter":   true,
			"routerServerIds": []any{"router-1"},
			"routerBasePort":  6446,
		},
	}, []store.Resource{{App: "mysql", Part: "backend", Version: "8.0.36", Path: archive}}, fakeLogger{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var mysqlInstances, routerInstances []store.AppInstance
	for _, instance := range s.instances {
		switch instance.App {
		case "mysql":
			mysqlInstances = append(mysqlInstances, instance)
		case "mysql-router":
			routerInstances = append(routerInstances, instance)
		}
	}
	if len(mysqlInstances) != 3 || len(routerInstances) != 1 {
		t.Fatalf("expected 3 mysql instances and 1 router instance, got mysql=%d router=%d all=%+v", len(mysqlInstances), len(routerInstances), s.instances)
	}
	router := routerInstances[0]
	if router.ServerID != "router-1" || router.Topology != "router" || router.Status != "installed" {
		t.Fatalf("expected installed router instance on router-1, got %+v", router)
	}
	metadata := map[string]any{}
	if err := json.Unmarshal([]byte(router.Metadata), &metadata); err != nil {
		t.Fatal(err)
	}
	if metadata["clusterId"] == "" || metadata["clusterName"] != "aifarCluster" || metadata["endpoint"] != "10.0.0.9:6446" {
		t.Fatalf("unexpected router metadata: %s", router.Metadata)
	}
	if int(metadata["basePort"].(float64)) != 6446 || metadata["bootstrapEndpoint"] != "10.0.0.1:3306" {
		t.Fatalf("unexpected router port/bootstrap metadata: %s", router.Metadata)
	}
	if strings.Contains(router.Metadata, "Oversea.123") {
		t.Fatalf("metadata must not store mysql password: %s", router.Metadata)
	}
	if !strings.Contains(remote.joinedCommands(), "install-mysql-router.sh") {
		t.Fatalf("expected integrated router installer to run: %s", remote.joinedCommands())
	}
}

func TestServiceLogsClusterNodeCompletionForInnoDBCluster(t *testing.T) {
	root := t.TempDir()
	archive := filepath.Join(root, "mysql-aifar-8.0.36-official-bundle.tar")
	if err := os.WriteFile(archive, []byte("mysql"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := &fakeStore{servers: map[string]store.Server{
		"srv-1": {ID: "srv-1", Name: "mysql-1", Host: "10.0.0.1", DeployDir: "/aifar/apps"},
		"srv-2": {ID: "srv-2", Name: "mysql-2", Host: "10.0.0.2", DeployDir: "/aifar/apps"},
		"srv-3": {ID: "srv-3", Name: "mysql-3", Host: "10.0.0.3", DeployDir: "/aifar/apps"},
	}}
	remote := &fakeRemote{}
	log := &recordingLogger{}
	service := NewService(s, remote)
	err := service.Install(context.Background(), InstallRequest{
		Version:         "8.0.36",
		Topology:        "innodb-cluster",
		Language:        "en",
		DefaultPassword: "Oversea.123",
		ServerIDs:       []string{"srv-1", "srv-2", "srv-3"},
		Parameters:      map[string]any{"port": 3306, "rootUser": "root", "rootPassword": "explicit-install-secret", "clusterName": "aifarCluster"},
	}, []store.Resource{{App: "mysql", Part: "backend", Version: "8.0.36", Path: archive}}, log, nil)
	if err != nil {
		t.Fatal(err)
	}
	lines := log.joined()
	if !strings.Contains(lines, "MySQL InnoDB Cluster node installed") {
		t.Fatalf("expected cluster node completion log, got:\n%s", lines)
	}
	if strings.Contains(lines, "MySQL standalone installed") {
		t.Fatalf("cluster install should not log standalone completion:\n%s", lines)
	}
}

func TestCollectorMySQLProbeDoesNotInvalidatePeerHealth(t *testing.T) {
	now := time.Now()
	primary := mysqlClusterInstance("app-1", "srv-1", "cluster", "10.0.0.1:3306", now)
	peer := mysqlClusterInstance("app-2", "srv-2", "cluster", "10.0.0.2:3306", now)
	peer.Status = "failed"
	instances := []store.AppInstance{primary, peer}
	s := &fakeStore{instances: instances, credentials: testMySQLCredentials(instances)}
	module := NewModule(s, &fakeRemote{primaryOutput: "10.0.0.1:3306\n"})
	for i, instance := range []store.AppInstance{primary, peer} {
		result, err := module.Check(context.Background(), registry.CheckRequest{
			Actor: "collector", Instance: instance,
			Server: store.Server{ID: instance.ServerID, Host: fmt.Sprintf("10.0.0.%d", i+1), DeployDir: "/aifar/apps"},
		}, registry.RunContext{Log: fakeLogger{}})
		if err != nil || result.Status != "running" || s.instances[i].Status != "running" {
			t.Fatalf("member %d did not publish its own health: %v %v", i, result.Status, err)
		}
		if i == 0 && s.instances[1] != peer {
			t.Fatal("primary probe advanced the peer's version before its own probe finished")
		}
	}
}

func TestServiceCheckInnoDBClusterRecordsCurrentPrimary(t *testing.T) {
	clusterID := "mysql_cluster_test"
	now := time.Now()
	instances := []store.AppInstance{
		mysqlClusterInstance("app-1", "srv-1", clusterID, "10.0.0.1:3306", now),
		mysqlClusterInstance("app-2", "srv-2", clusterID, "10.0.0.2:3306", now),
		mysqlClusterInstance("app-3", "srv-3", clusterID, "10.0.0.3:3306", now),
	}
	s := &fakeStore{
		servers: map[string]store.Server{
			"srv-1": {ID: "srv-1", Name: "mysql-1", Host: "10.0.0.1", DeployDir: "/aifar/apps"},
			"srv-2": {ID: "srv-2", Name: "mysql-2", Host: "10.0.0.2", DeployDir: "/aifar/apps"},
			"srv-3": {ID: "srv-3", Name: "mysql-3", Host: "10.0.0.3", DeployDir: "/aifar/apps"},
		},
		instances:   instances,
		credentials: testMySQLCredentials(instances),
	}
	remote := &fakeRemote{primaryOutput: "10.0.0.2:3306\n"}
	service := NewService(s, remote)

	result, err := service.Check(context.Background(), CheckRequest{
		Instance:        instances[0],
		Server:          s.servers["srv-1"],
		Language:        "en",
		DefaultPassword: "Oversea.123",
	}, fakeLogger{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != "running" {
		t.Fatalf("expected running check result, got %+v", result)
	}
	for _, instance := range s.instances {
		metadata := map[string]any{}
		if err := json.Unmarshal([]byte(instance.Metadata), &metadata); err != nil {
			t.Fatal(err)
		}
		if got := metadata["currentPrimaryEndpoint"]; got != "10.0.0.2:3306" {
			t.Fatalf("expected current primary to be recorded for %s, got %v", instance.ID, got)
		}
		expectedStatus := "installed"
		if instance.ID == "app-1" {
			expectedStatus = "running"
		}
		if instance.Status != expectedStatus {
			t.Fatalf("expected instance %s status %s, got %s", instance.ID, expectedStatus, instance.Status)
		}
		expectedRole := "secondary"
		if metadata["endpoint"] == "10.0.0.2:3306" {
			expectedRole = "primary"
		}
		if got := metadata["role"]; got != expectedRole {
			t.Fatalf("expected %s role %s, got %v", instance.ID, expectedRole, got)
		}
	}
	if !strings.Contains(remote.joinedCommands(), "replication_group_members") {
		t.Fatal("expected check to query InnoDB Cluster replication group members")
	}
}

func TestServiceCheckInnoDBClusterRecordsRuntimeWhenPrimaryMissing(t *testing.T) {
	clusterID := "mysql_cluster_test"
	now := time.Now()
	instances := []store.AppInstance{
		mysqlClusterInstance("app-1", "srv-1", clusterID, "10.0.0.1:3306", now),
		mysqlClusterInstance("app-2", "srv-2", clusterID, "10.0.0.2:3306", now),
		mysqlClusterInstance("app-3", "srv-3", clusterID, "10.0.0.3:3306", now),
	}
	s := &fakeStore{
		servers: map[string]store.Server{
			"srv-1": {ID: "srv-1", Name: "mysql-1", Host: "10.0.0.1", DeployDir: "/aifar/apps"},
			"srv-2": {ID: "srv-2", Name: "mysql-2", Host: "10.0.0.2", DeployDir: "/aifar/apps"},
			"srv-3": {ID: "srv-3", Name: "mysql-3", Host: "10.0.0.3", DeployDir: "/aifar/apps"},
		},
		instances:   instances,
		credentials: testMySQLCredentials(instances),
	}
	remote := &fakeRemote{}
	service := NewService(s, remote)

	_, err := service.Check(context.Background(), CheckRequest{
		Instance:        instances[0],
		Server:          s.servers["srv-1"],
		Language:        "en",
		DefaultPassword: "Oversea.123",
	}, fakeLogger{}, nil)
	if err == nil {
		t.Fatal("expected missing primary to fail cluster check")
	}
	metadata := map[string]any{}
	if err := json.Unmarshal([]byte(s.instances[0].Metadata), &metadata); err != nil {
		t.Fatal(err)
	}
	lastCheck, _ := metadata["lastCheck"].(map[string]any)
	details, _ := lastCheck["details"].(map[string]any)
	if got := details["runtimeStatus"]; got != "running" {
		t.Fatalf("expected runtimeStatus running after mysqladmin ping succeeded, got %v", got)
	}
	if s.instances[0].Status != "failed" {
		t.Fatalf("expected cluster check status failed, got %s", s.instances[0].Status)
	}
}

func TestServiceCheckInnoDBClusterUsesSystemdRuntimeWhenPrimaryMissing(t *testing.T) {
	clusterID := "mysql_cluster_test"
	now := time.Now()
	instances := []store.AppInstance{
		mysqlClusterInstance("app-1", "srv-1", clusterID, "10.0.0.1:3306", now),
		mysqlClusterInstance("app-2", "srv-2", clusterID, "10.0.0.2:3306", now),
		mysqlClusterInstance("app-3", "srv-3", clusterID, "10.0.0.3:3306", now),
	}
	s := &fakeStore{
		servers: map[string]store.Server{
			"srv-1": {ID: "srv-1", Name: "mysql-1", Host: "10.0.0.1", DeployDir: "/aifar/apps"},
			"srv-2": {ID: "srv-2", Name: "mysql-2", Host: "10.0.0.2", DeployDir: "/aifar/apps"},
			"srv-3": {ID: "srv-3", Name: "mysql-3", Host: "10.0.0.3", DeployDir: "/aifar/apps"},
		},
		instances:   instances,
		credentials: testMySQLCredentials(instances),
	}
	remote := &fakeRemote{runtimeOutput: "runtimeStatus=offline\nmysqlPingStatus=offline\nmysqlServiceStatus=running\nmysqlPortStatus=offline\nmysqlRuntimeSource=none\n"}
	service := NewService(s, remote)

	_, err := service.Check(context.Background(), CheckRequest{
		Instance:        instances[0],
		Server:          s.servers["srv-1"],
		Language:        "en",
		DefaultPassword: "Oversea.123",
	}, fakeLogger{}, nil)
	if err == nil {
		t.Fatal("expected missing primary to fail cluster check")
	}
	metadata := map[string]any{}
	if err := json.Unmarshal([]byte(s.instances[0].Metadata), &metadata); err != nil {
		t.Fatal(err)
	}
	lastCheck, _ := metadata["lastCheck"].(map[string]any)
	details, _ := lastCheck["details"].(map[string]any)
	if got := details["runtimeStatus"]; got != "offline" {
		t.Fatalf("expected authenticated runtimeStatus offline, got %v", got)
	}
	if got := details["mysqlPingStatus"]; got != "offline" {
		t.Fatalf("expected mysqlPingStatus offline, got %v", got)
	}
	if got := details["mysqlServiceStatus"]; got != "running" {
		t.Fatalf("expected mysqlServiceStatus running, got %v", got)
	}
	if got := details["mysqlRuntimeSource"]; got != "none" {
		t.Fatalf("expected no authenticated runtime source, got %v", got)
	}
	if s.instances[0].Status != "failed" {
		t.Fatalf("expected cluster check status failed, got %s", s.instances[0].Status)
	}
}

func TestCompleteOutageStartsInnoDBClusterWithoutBackupMutation(t *testing.T) {
	clusterID := "mysql_cluster_test"
	now := time.Now()
	instances := []store.AppInstance{
		mysqlClusterInstance("app-1", "srv-1", clusterID, "10.0.0.1:3306", now),
		mysqlClusterInstance("app-2", "srv-2", clusterID, "10.0.0.2:3306", now),
		mysqlClusterInstance("app-3", "srv-3", clusterID, "10.0.0.3:3306", now),
	}
	for idx := range instances {
		instances[idx].Status = "failed"
	}
	s := &fakeStore{
		servers: map[string]store.Server{
			"srv-1": {ID: "srv-1", Name: "mysql-1", Host: "10.0.0.1", DeployDir: "/aifar/apps"},
			"srv-2": {ID: "srv-2", Name: "mysql-2", Host: "10.0.0.2", DeployDir: "/aifar/apps"},
			"srv-3": {ID: "srv-3", Name: "mysql-3", Host: "10.0.0.3", DeployDir: "/aifar/apps"},
		},
		instances:   instances,
		credentials: testMySQLCredentials(instances),
	}
	remote := &fakeRemote{primaryOutput: "10.0.0.2:3306\n"}
	service := NewService(s, remote)

	err := service.StartInnoDBCluster(context.Background(), StartClusterRequest{
		Instances:       instances,
		Servers:         []store.Server{s.servers["srv-1"], s.servers["srv-2"], s.servers["srv-3"]},
		Language:        "en",
		DefaultPassword: "Oversea.123",
	}, fakeLogger{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	executableEvidence := remote.joinedExecutableEvidence()
	if !strings.Contains(executableEvidence, "rebootClusterFromCompleteOutage") || !strings.Contains(executableEvidence, "replication_group_members") || strings.Contains(executableEvidence, "rejoinInstance") {
		t.Fatalf("expected InnoDB Cluster start script to run, got: %s", executableEvidence)
	}
	for _, forbidden := range []string{"loadDump", "DROP DATABASE", "quarantine", "backup-manifest"} {
		if strings.Contains(executableEvidence, forbidden) {
			t.Fatalf("complete-outage start crossed into disaster restore via %q: %s", forbidden, executableEvidence)
		}
	}
	for _, instance := range s.instances {
		if instance.Status != "running" {
			t.Fatalf("expected instance %s to be running, got %s", instance.ID, instance.Status)
		}
		metadata := map[string]any{}
		if err := json.Unmarshal([]byte(instance.Metadata), &metadata); err != nil {
			t.Fatal(err)
		}
		if got := metadata["currentPrimaryEndpoint"]; got != "10.0.0.2:3306" {
			t.Fatalf("expected primary endpoint on %s, got %v", instance.ID, got)
		}
		expectedRole := "secondary"
		if metadata["endpoint"] == "10.0.0.2:3306" {
			expectedRole = "primary"
		}
		if got := metadata["role"]; got != expectedRole {
			t.Fatalf("expected %s role %s, got %v", instance.ID, expectedRole, got)
		}
	}
}

func TestServiceInstallsInnoDBClusterBaseConcurrently(t *testing.T) {
	root := t.TempDir()
	archive := filepath.Join(root, "mysql-aifar-8.0.36-official-bundle.tar")
	if err := os.WriteFile(archive, []byte("mysql"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := &fakeStore{servers: map[string]store.Server{
		"srv-1": {ID: "srv-1", Name: "mysql-1", Host: "10.0.0.1", DeployDir: "/aifar/apps"},
		"srv-2": {ID: "srv-2", Name: "mysql-2", Host: "10.0.0.2", DeployDir: "/aifar/apps"},
		"srv-3": {ID: "srv-3", Name: "mysql-3", Host: "10.0.0.3", DeployDir: "/aifar/apps"},
	}}
	remote := &fakeRemote{
		blockInstall:   true,
		installStarted: make(chan string, 3),
		releaseInstall: make(chan struct{}),
	}
	service := NewService(s, remote)
	errCh := make(chan error, 1)
	go func() {
		errCh <- service.Install(context.Background(), InstallRequest{
			Version:         "8.0.36",
			Topology:        "innodb-cluster",
			Language:        "en",
			DefaultPassword: "Oversea.123",
			ServerIDs:       []string{"srv-1", "srv-2", "srv-3"},
			Concurrency:     3,
			Parameters:      map[string]any{"port": 3306, "rootUser": "root", "rootPassword": "explicit-install-secret", "clusterName": "aifarCluster"},
		}, []store.Resource{{App: "mysql", Part: "backend", Version: "8.0.36", Path: archive}}, fakeLogger{}, nil)
	}()

	seen := map[string]bool{}
	for len(seen) < 3 {
		select {
		case target := <-remote.installStarted:
			seen[target] = true
		case <-time.After(2 * time.Second):
			t.Fatalf("expected all MySQL base installs to start concurrently, got %v", seen)
		}
	}
	close(remote.releaseInstall)
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cluster install did not finish after releasing concurrent installs")
	}
}

func TestMySQLPasswordRequiresExplicitOrResolvedRequestCredential(t *testing.T) {
	if got := passwordParam(nil, "forbidden-default"); got != "" {
		t.Fatalf("missing MySQL install credential resolved to %q, want empty", got)
	}
	if got := passwordParam(map[string]any{"rootPassword": "custom-password"}, "forbidden-default"); got != "custom-password" {
		t.Fatalf("expected explicit mysql password, got %q", got)
	}
}

func TestServiceInstallMissingExplicitCredentialFailsBeforeRemoteWork(t *testing.T) {
	for _, topology := range []string{"standalone", "innodb-cluster"} {
		t.Run(topology, func(t *testing.T) {
			serverIDs := []string{"srv-1"}
			servers := map[string]store.Server{"srv-1": {ID: "srv-1", Host: "10.0.0.1", DeployDir: "/aifar/apps"}}
			if topology == "innodb-cluster" {
				serverIDs = []string{"srv-1", "srv-2", "srv-3"}
				servers["srv-2"] = store.Server{ID: "srv-2", Host: "10.0.0.2", DeployDir: "/aifar/apps"}
				servers["srv-3"] = store.Server{ID: "srv-3", Host: "10.0.0.3", DeployDir: "/aifar/apps"}
			}
			root := t.TempDir()
			archive := filepath.Join(root, "mysql-aifar-8.0.36-official-bundle.tar")
			if err := os.WriteFile(archive, []byte("mysql"), 0o644); err != nil {
				t.Fatal(err)
			}
			data := &fakeStore{servers: servers}
			remote := &fakeRemote{}
			err := NewService(data, remote).Install(context.Background(), InstallRequest{
				Version: "8.0.36", Topology: topology, ServerIDs: serverIDs, DefaultPassword: "forbidden-default",
				Parameters: map[string]any{"rootUser": "root"}, Language: "en",
			}, []store.Resource{{App: "mysql", Part: "backend", Version: "8.0.36", Path: archive}}, fakeLogger{}, nil)
			if err == nil {
				t.Fatal("missing explicit/resolved MySQL credential must fail")
			}
			if len(remote.commands) != 0 || len(remote.uploads) != 0 || len(data.instances) != 0 {
				t.Fatalf("missing credential crossed the remote/record boundary: commands=%d uploads=%d instances=%d", len(remote.commands), len(remote.uploads), len(data.instances))
			}
		})
	}
}

func TestServiceCheckClearsRecoveredInstallFailure(t *testing.T) {
	instance := store.AppInstance{
		ID:       "app-1",
		App:      "mysql",
		Version:  "8.0.36",
		ServerID: "srv-1",
		Status:   "failed",
		Metadata: `{"port":3306,"installFailed":true,"failedAt":"2026-07-07T00:00:00Z","taskId":"tsk_failed","error":"partial install"}`,
	}
	s := &fakeStore{
		servers:     map[string]store.Server{"srv-1": {ID: "srv-1", Name: "db-1", Host: "10.0.0.1", DeployDir: "/aifar/apps"}},
		instances:   []store.AppInstance{instance},
		credentials: testMySQLCredentials([]store.AppInstance{instance}),
	}
	service := NewService(s, &fakeRemote{})
	if _, err := service.Check(context.Background(), CheckRequest{
		Instance:        instance,
		Server:          s.servers["srv-1"],
		DefaultPassword: "Oversea.123",
		Language:        "en",
	}, fakeLogger{}, nil); err != nil {
		t.Fatal(err)
	}
	if got := s.instances[0].Status; got != "running" {
		t.Fatalf("expected recovered mysql instance to be running, got %q", got)
	}
	var metadata map[string]any
	if err := json.Unmarshal([]byte(s.instances[0].Metadata), &metadata); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"installFailed", "failedAt", "taskId", "error"} {
		if _, ok := metadata[key]; ok {
			t.Fatalf("expected recovered mysql metadata to clear %q: %+v", key, metadata)
		}
	}
	lastCheck, _ := metadata["lastCheck"].(map[string]any)
	if got := lastCheck["status"]; got != "running" {
		t.Fatalf("expected lastCheck running, got %v", got)
	}
}

func TestServiceDeletesMySQLRemotelyBeforeRemovingInstance(t *testing.T) {
	instance := store.AppInstance{ID: "app-1", App: "mysql", Version: "8.0.36", ServerID: "srv-1", Status: "installed", Metadata: `{"port":3307}`}
	s := &fakeStore{
		servers:   map[string]store.Server{"srv-1": {ID: "srv-1", Name: "db-1", DeployDir: "/aifar/apps"}},
		instances: []store.AppInstance{instance},
	}
	remote := &fakeRemote{}
	service := NewService(s, remote)
	err := service.Delete(context.Background(), DeleteRequest{Instance: instance, Server: s.servers["srv-1"], Language: "en"}, fakeLogger{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.instances) != 0 {
		t.Fatalf("expected mysql instance to be deleted: %+v", s.instances)
	}
	joinedCommands := remote.joinedCommands()
	if !strings.Contains(joinedCommands, `systemctl disable --now "$SERVICE_NAME"`) {
		t.Fatalf("expected remote command to stop mysql service: %s", joinedCommands)
	}
	if !strings.Contains(joinedCommands, `INSTALL_ROOT='/aifar/apps/mysql'`) || !strings.Contains(joinedCommands, `rm -rf "$ROOT"`) {
		t.Fatalf("expected remote command to remove mysql install root: %s", joinedCommands)
	}
}

func mysqlClusterInstance(id, serverID, clusterID, endpoint string, createdAt time.Time) store.AppInstance {
	metadata, _ := json.Marshal(map[string]any{
		"clusterId":   clusterID,
		"clusterName": "aifarCluster",
		"endpoint":    endpoint,
		"port":        3306,
		"rootUser":    "root",
		"topology":    "innodb-cluster",
	})
	return store.AppInstance{
		ID:        id,
		App:       "mysql",
		Version:   "8.0.36",
		ServerID:  serverID,
		Status:    "installed",
		Topology:  "innodb-cluster",
		Metadata:  string(metadata),
		CreatedAt: createdAt,
		UpdatedAt: createdAt,
	}
}

func testMySQLCredentials(instances []store.AppInstance) map[string]store.Credential {
	credentials := make(map[string]store.Credential, len(instances))
	for _, instance := range instances {
		credentials[instance.ID] = store.Credential{Kind: "mysql", Status: "active", Username: "root", Secret: map[string]string{"password": "test-bound-password"}}
	}
	return credentials
}
