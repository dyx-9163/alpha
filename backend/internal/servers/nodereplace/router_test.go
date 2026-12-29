package nodereplace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"aifar-deployment/backend/internal/adapter"
	"aifar-deployment/backend/internal/store"
)

func addRouter(t *testing.T, data *store.Store, node int, base int) store.AppInstance {
	t.Helper()
	server := fmt.Sprintf("s%d", node)
	meta, _ := json.Marshal(map[string]any{
		"clusterId": "mysql-cluster", "endpoint": fmt.Sprintf("10.0.0.%d:%d", node, base),
		"basePort": base, "readWritePort": base, "readOnlyPort": base + 1, "xReadWritePort": base + 2, "xReadOnlyPort": base + 3,
		"bindAddress": "0.0.0.0", "bootstrapEndpoint": "10.0.0.3:3306", "clusterEndpoint": "10.0.0.3:3306",
		"serviceName": routerUnit, "routerVersion": "26.10.0", "lastCheck": map[string]string{"status": "failed"},
	})
	instance, err := data.SaveAppInstance(store.AppInstance{ID: "router-" + server, App: "mysql-router", ServerID: server,
		Topology: "router", Version: "8.4.13", Status: "failed", Metadata: string(meta)})
	if err != nil {
		t.Fatal(err)
	}
	return instance
}

type routerRemote struct {
	*fakeRemote
	occupied, failInstall, stopped bool
	installs                       int
	stage, script, finalRoutes     string
}

func (r *routerRemote) UploadFile(ctx context.Context, server store.Server, local, remote string, mode os.FileMode) error {
	if strings.HasSuffix(remote, "/install-mysql-router.sh") {
		if server.ID != "s4" {
			return errors.New("wrong Router target")
		}
		content, err := os.ReadFile(local)
		if err != nil {
			return err
		}
		r.script = string(content)
	}
	return r.fakeRemote.UploadFile(ctx, server, local, remote, mode)
}

func (r *routerRemote) RunWithInput(ctx context.Context, server store.Server, command string, input []byte) (adapter.CommandResult, error) {
	if strings.Contains(command, "install-mysql-router.sh") {
		r.installs++
		if server.ID != "s4" || r.failInstall || string(input) != fakeSecret+"\n" || strings.Contains(command, fakeSecret) {
			return adapter.CommandResult{}, errRouter
		}
		r.active["mysql-router"] = true
		return adapter.CommandResult{}, nil
	}
	return r.fakeRemote.RunWithInput(ctx, server, command, input)
}

func (r *routerRemote) Run(ctx context.Context, server store.Server, command string) (adapter.CommandResult, error) {
	switch {
	case strings.Contains(command, "unit='aifar-mysql-router'"):
		r.stage = command
		if server.ID != "s4" || r.occupied {
			return adapter.CommandResult{}, errTargetInUse
		}
		if r.active["mysql-router"] {
			return adapter.CommandResult{Stdout: "active"}, nil
		}
	case strings.Contains(command, "systemctl disable --now") && strings.Contains(command, "'aifar-mysql-router'"):
		if server.ID != "s3" || !r.redisStopped || r.finalRoutes == "" {
			return adapter.CommandResult{}, errStop
		}
		r.stopped = true
	case strings.HasPrefix(command, "sh ") && strings.Contains(command, "/replace-secondary-cluster.sh"):
		script := r.mysqlScripts[strings.Trim(strings.TrimPrefix(command, "sh "), "'")]
		if strings.Contains(script, `const phase = "verify"`) {
			r.finalRoutes = script
		}
	}
	return r.fakeRemote.Run(ctx, server, command)
}

func TestRouterAbsentSkipsMigrationAndKeepsExistingRoutes(t *testing.T) {
	data := replacementFixture(t)
	addRouter(t, data, 1, 6446)
	remote := &routerRemote{fakeRemote: newFakeRemote()}
	service := New(data, remote)
	p, err := service.Plan("s3", "s4")
	if err != nil || !slices.Equal(p.StepNames(), []string{"preflight", "mysql", "nacos", "redis", "record"}) {
		t.Fatalf("unexpected plan: %v", err)
	}
	if task := runReplacement(t, service, p); task.Status != "success" {
		t.Fatal(task.Error)
	}
	if remote.stage != "" || remote.installs != 0 || remote.stopped || !strings.Contains(remote.finalRoutes, "10.0.0.1:6446") {
		t.Fatal("unexpected Router changes or skipped retained endpoint")
	}
}

func TestRouterMovesOnlyAfterVerificationAndResumesWithoutReinstall(t *testing.T) {
	data := replacementFixture(t)
	first, second := addRouter(t, data, 1, 6446), addRouter(t, data, 2, 6446)
	old := addRouter(t, data, 3, 7446)
	old.Metadata = strings.Replace(old.Metadata, "0.0.0.0", "10.0.0.3", 1)
	if _, err := data.SaveAppInstance(old); err != nil {
		t.Fatal(err)
	}
	snapshot := store.StatusSnapshot{Scope: "app.instance", ResourceID: old.ID, ServerID: "s3", Status: "failed"}
	if _, _, err := data.UpsertStatusSnapshot(snapshot); err != nil {
		t.Fatal(err)
	}
	remote := &routerRemote{fakeRemote: newFakeRemote(), occupied: true}
	service := New(data, remote)
	p, err := service.Plan("s3", "s4")
	if err != nil || len(p.Instances()) != 12 || !slices.Contains(p.StepNames(), "mysql-router") {
		t.Fatalf("missing Router in plan: %v", err)
	}
	if task := runReplacement(t, service, p); task.Status != "failed" || remote.mysqlMoved || remote.installs != 0 || !strings.Contains(remote.stage, "7446 7447 7448 7449") || !strings.Contains(remote.stage, "aifar-mysql-router-7446") {
		t.Fatal("occupied port not fenced before first change")
	}
	remote.occupied = false
	remote.failInstall = true
	if task := runReplacement(t, service, p); task.Status != "failed" || remote.mysqlMoved || remote.stopped {
		t.Fatal("Router install failure retired the old node")
	}
	remote.failInstall = false
	remote.failFinalMySQL = true
	if task := runReplacement(t, service, p); task.Status != "failed" || remote.stopped || !remote.active["mysql-router"] {
		t.Fatal("failed final SQL check must keep old Router")
	}
	if current, err := data.GetAppInstance(old.ID); err != nil || current.ServerID != "s3" {
		t.Fatal("early Router ownership change")
	}
	remote.failFinalMySQL = false
	task := runReplacement(t, service, p)
	if task.Status != "success" {
		t.Fatal(task.Error)
	}
	steps, err := data.ListTaskSteps(task.ID)
	if err != nil || len(steps) != 6 || steps[1].Name != "mysql-router" || steps[1].Status != "success" {
		t.Fatalf("missing Router task step: %+v %v", steps, err)
	}
	if !remote.stopped || remote.retainedStopped || remote.installs != 2 {
		t.Fatal("unexpected Router installation or retirement on retry")
	}
	for _, s := range []string{"BASE_PORT=7446", "BIND_ADDRESS='10.0.0.4'", "BOOTSTRAP_HOST='10.0.0.1'"} {
		if !strings.Contains(remote.script, s) || strings.Contains(remote.script, fakeSecret) {
			t.Fatalf("incorrect or unsafe bootstrap, want %s", s)
		}
	}
	for _, s := range []string{"10.0.0.1:6446", "10.0.0.2:6446", `"target":"10.0.0.4:7446"`} {
		if !strings.Contains(remote.finalRoutes, s) || strings.Contains(remote.finalRoutes, "10.0.0.3:7446") {
			t.Fatalf("incorrect final route verification: %s", s)
		}
	}
	for _, prior := range []store.AppInstance{first, second} {
		got, err := data.GetAppInstance(prior.ID)
		if err != nil || got.ServerID != prior.ServerID || got.Metadata != prior.Metadata || !got.UpdatedAt.Equal(prior.UpdatedAt) {
			t.Fatalf("retained Router changed: %s", prior.ID)
		}
	}
	if err := data.SaveAppInstanceObservation(old, store.AppInstanceObservation{Status: "failed"}); err != nil {
		t.Fatal(err)
	}
	got, err := data.GetAppInstance(old.ID)
	if err != nil || got.ServerID != "s4" || got.Status != "running" || got.Version != old.Version || strings.Contains(got.Metadata, "10.0.0.3") || strings.Contains(got.Metadata, "failed") {
		t.Fatalf("wrong Router record: %+v %v", got, err)
	}
	m, err := parseMember(got)
	if err != nil || m.text("endpoint") != "10.0.0.4:7446" || m.text("routerVersion") != "26.10.0" || m.text("clusterId") != "mysql-cluster" || m.port("xReadOnlyPort", 0) != 7449 {
		t.Fatal("lost Router metadata")
	}
	if current, err := data.GetStatusSnapshot(snapshot.Scope, old.ID); err != nil || current.ServerID != "s4" || current.Status != "running" || current.Version != 2 {
		t.Fatalf("missing new Router snapshot: %+v %v", current, err)
	}
	if _, _, err := data.UpsertStatusSnapshot(snapshot); !errors.Is(err, store.ErrAppInstanceConflict) {
		t.Fatal("late source snapshot was accepted")
	}
}

func TestRouterRejectsAmbiguousOrIncompatibleInventory(t *testing.T) {
	data := replacementFixture(t)
	original := addRouter(t, data, 3, 6446)
	s := New(data, newFakeRemote())
	for _, tc := range [][2]string{{"mysql-cluster", "other-cluster"}, {"10.0.0.3", "10.0.0.2"}, {"0.0.0.0", "10.0.0.1"}, {"6447", "6500"}, {"6446", "65534"}} {
		bad := original
		bad.Metadata = strings.ReplaceAll(original.Metadata, tc[0], tc[1])
		if _, err := data.SaveAppInstance(bad); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Plan("s3", "s4"); !errors.Is(err, ErrScope) {
			t.Errorf("accepted %v: %v", tc, err)
		}
	}
	addRouter(t, data, 3, 8846)
	if _, err := s.Plan("s3", "s4"); !errors.Is(err, ErrScope) {
		t.Fatal("Router ports overlap Nacos")
	}
	addRouter(t, data, 3, 6446)
	original.ID = "duplicate"
	if _, err := data.SaveAppInstance(original); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Plan("s3", "s4"); !errors.Is(err, ErrScope) {
		t.Fatal("duplicate Router accepted")
	}
}
