package collector

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"aifar-deployment/backend/internal/adapter"
	"aifar-deployment/backend/internal/apps/registry"
	"aifar-deployment/backend/internal/logmask"
	"aifar-deployment/backend/internal/realtime"
	"aifar-deployment/backend/internal/store"
)

type Publisher interface {
	Publish(realtime.Event)
}

type AlertEvaluator interface {
	Evaluate(context.Context) error
}

var errCollectorFamilyInFlight = errors.New("collector family has in-flight work")

type Manager struct {
	store                  *store.Store
	events                 Publisher
	alerts                 AlertEvaluator
	apps                   *registry.Registry
	interval               time.Duration
	dockerSummaryTimeout   time.Duration
	appInstanceTimeout     time.Duration
	serverProbe            func(context.Context, store.Server) error
	serverProbeTimeout     time.Duration
	serverProbeWorkers     int
	dockerSummaryForServer func(context.Context, store.Server) (adapter.DockerSummary, error)
	dockerSummaryWorkers   int
	startedCh              chan struct{}
	activeMu               sync.Mutex
	active                 map[string]struct{}
}

func NewManager(s *store.Store, events Publisher, interval time.Duration) *Manager {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	return &Manager{
		store:                  s,
		events:                 events,
		interval:               interval,
		dockerSummaryTimeout:   5 * time.Second,
		appInstanceTimeout:     30 * time.Second,
		serverProbe:            adapter.ProbeSSH,
		serverProbeTimeout:     5 * time.Second,
		serverProbeWorkers:     8,
		dockerSummaryForServer: adapter.DockerSummaryForServer,
		dockerSummaryWorkers:   8,
		startedCh:              make(chan struct{}),
		active:                 map[string]struct{}{},
	}
}

func (m *Manager) SetAlertEvaluator(alerts AlertEvaluator) {
	if m != nil {
		m.alerts = alerts
	}
}

func (m *Manager) SetAppRegistry(apps *registry.Registry) {
	if m != nil {
		m.apps = apps
	}
}

func (m *Manager) Start(ctx context.Context) {
	if m == nil {
		return
	}
	go func() {
		close(m.startedCh)
		go m.RunOnce(ctx)
		ticker := time.NewTicker(m.interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				go m.RunOnce(ctx)
			}
		}
	}()
}

func (m *Manager) RunOnce(ctx context.Context) {
	if m == nil || m.store == nil {
		return
	}
	var wg sync.WaitGroup
	for _, item := range []struct {
		name string
		fn   func(context.Context) error
	}{
		{name: "servers", fn: m.collectServers},
		{name: "docker.summary", fn: m.collectDockerSummaries},
		{name: "app.instances", fn: m.collectAppInstances},
		{name: "aifar.runtime", fn: m.collectAIFARRuntime},
	} {
		wg.Add(1)
		go func(name string, fn func(context.Context) error) {
			defer wg.Done()
			m.run(ctx, name, fn)
		}(item.name, item.fn)
	}
	wg.Wait()
	if m.alerts != nil {
		_ = m.alerts.Evaluate(ctx)
	}
}

func (m *Manager) tryStart(key string) bool {
	if m == nil {
		return false
	}
	m.activeMu.Lock()
	defer m.activeMu.Unlock()
	if m.active == nil {
		m.active = map[string]struct{}{}
	}
	if _, exists := m.active[key]; exists {
		return false
	}
	m.active[key] = struct{}{}
	return true
}

func (m *Manager) finish(key string) {
	if m == nil {
		return
	}
	m.activeMu.Lock()
	delete(m.active, key)
	m.activeMu.Unlock()
}

func (m *Manager) run(ctx context.Context, name string, fn func(context.Context) error) error {
	startedAt := time.Now()
	_ = m.store.UpsertCollectorRun(store.CollectorRun{Name: name, Status: "running", StartedAt: startedAt, UpdatedAt: startedAt})
	if m.events != nil {
		m.events.Publish(realtime.Event{Type: "collector.run.started", Resource: name, Status: "running"})
	}
	err := fn(ctx)
	if errors.Is(err, errCollectorFamilyInFlight) {
		if m.events != nil {
			m.events.Publish(realtime.Event{Type: "collector.run.skipped", Resource: name, Status: "running", Payload: map[string]any{"reason": "in-flight"}})
		}
		return nil
	}
	finishedAt := time.Now()
	status := "success"
	errText := ""
	if err != nil {
		status = "failed"
		errText = err.Error()
	}
	_ = m.store.UpsertCollectorRun(store.CollectorRun{
		Name:       name,
		Status:     status,
		LastError:  errText,
		StartedAt:  startedAt,
		FinishedAt: finishedAt,
		DurationMS: finishedAt.Sub(startedAt).Milliseconds(),
		UpdatedAt:  finishedAt,
	})
	if m.events != nil {
		eventType := "collector.run.finished"
		if err != nil {
			eventType = "collector.run.failed"
		}
		m.events.Publish(realtime.Event{Type: eventType, Resource: name, Status: status, Payload: map[string]any{"durationMs": finishedAt.Sub(startedAt).Milliseconds(), "error": errText}})
	}
	return err
}

func (m *Manager) collectServers(ctx context.Context) error {
	return m.collectLiveServers(ctx)
}

func (m *Manager) runCollectServers(ctx context.Context) error {
	return m.run(ctx, "servers", m.collectServers)
}

func (m *Manager) runCollectDockerSummaries(ctx context.Context) error {
	return m.run(ctx, "docker.summary", m.collectDockerSummaries)
}

func (m *Manager) runCollectAppInstances(ctx context.Context) error {
	return m.run(ctx, "app.instances", m.collectAppInstances)
}

func (m *Manager) runCollectAIFARRuntime(ctx context.Context) error {
	return m.run(ctx, "aifar.runtime", m.collectAIFARRuntime)
}

func (m *Manager) collectDockerSummaries(ctx context.Context) error {
	servers, err := m.store.ListServers()
	if err != nil {
		return err
	}
	targets := make([]store.Server, 0, len(servers))
	for _, publicServer := range servers {
		if strings.TrimSpace(publicServer.DockerHost) == "" {
			continue
		}
		server, err := m.store.GetServer(publicServer.ID, true)
		if err != nil {
			targets = append(targets, store.Server{ID: publicServer.ID, DockerHost: publicServer.DockerHost, LastError: err.Error()})
			continue
		}
		targets = append(targets, server)
	}
	if len(targets) == 0 {
		return nil
	}
	workers := m.dockerSummaryWorkers
	if workers <= 0 {
		workers = 1
	}
	sem := make(chan struct{}, workers)
	results := make(chan string, len(targets))
	var wg sync.WaitGroup
	scheduled := 0
	for _, server := range targets {
		if !m.tryStart("docker.summary:" + server.ID) {
			continue
		}
		scheduled++
		wg.Add(1)
		go func(server store.Server) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if strings.TrimSpace(server.LastError) != "" && strings.TrimSpace(server.Host) == "" {
				results <- server.ID + ": " + server.LastError
				return
			}
			results <- m.collectOneDockerSummary(ctx, server)
		}(server)
	}
	wg.Wait()
	close(results)
	if scheduled == 0 {
		return errCollectorFamilyInFlight
	}
	var failures []string
	for failure := range results {
		if failure != "" {
			failures = append(failures, failure)
		}
	}
	if len(failures) > 0 {
		return errors.New(strings.Join(failures, "; "))
	}
	return nil
}

func (m *Manager) collectOneDockerSummary(ctx context.Context, server store.Server) string {
	defer m.finish("docker.summary:" + server.ID)
	child, cancel := context.WithTimeout(ctx, m.dockerSummaryTimeout)
	summary, err := m.dockerSummaryForServer(child, server)
	cancel()
	status := "available"
	errText := ""
	payload := map[string]any{
		"available": false,
		"endpoint":  server.DockerHost,
	}
	if err != nil {
		status = "failed"
		errText = err.Error()
	} else {
		payload["available"] = true
		payload["summary"] = summary
	}
	if saveErr := m.saveSnapshot(ctx, store.StatusSnapshot{
		Scope:       "docker.summary",
		ResourceID:  server.ID,
		ServerID:    server.ID,
		Status:      status,
		LastError:   errText,
		Payload:     marshalPayload(payload),
		CollectedAt: time.Now(),
	}); saveErr != nil {
		return server.ID + ": " + saveErr.Error()
	}
	if err != nil {
		return server.ID + ": " + err.Error()
	}
	return ""
}

func (m *Manager) collectAppInstances(ctx context.Context) error {
	if m.apps == nil {
		return nil
	}
	instances, err := m.store.ListAppInstances()
	if err != nil {
		return err
	}
	errCh := make(chan string, len(instances))
	var wg sync.WaitGroup
	candidates := 0
	scheduled := 0
	for _, instance := range instances {
		app := strings.ToLower(strings.TrimSpace(instance.App))
		if app == "" || strings.TrimSpace(instance.ServerID) == "" {
			continue
		}
		module, ok := m.apps.Get(app)
		if !ok {
			continue
		}
		checkModule, ok := module.(registry.CheckModule)
		if !ok {
			continue
		}
		candidates++
		if !m.tryStart("app.instance:" + instance.ID) {
			continue
		}
		scheduled++
		wg.Add(1)
		go func(instance store.AppInstance, checkModule registry.CheckModule) {
			defer wg.Done()
			if err := m.collectOneAppInstance(ctx, instance, checkModule); err != nil {
				errCh <- err.Error()
			}
		}(instance, checkModule)
	}
	wg.Wait()
	close(errCh)
	if candidates > 0 && scheduled == 0 {
		return errCollectorFamilyInFlight
	}
	var failures []string
	for failure := range errCh {
		failures = append(failures, failure)
	}
	if len(failures) > 0 {
		return errors.New(strings.Join(failures, "; "))
	}
	return nil
}

type appInstanceCheckResult struct {
	status registry.InstanceStatus
	err    error
}

func (m *Manager) collectOneAppInstance(ctx context.Context, instance store.AppInstance, checkModule registry.CheckModule) error {
	defer m.finish("app.instance:" + instance.ID)
	server, err := m.store.GetServer(instance.ServerID, true)
	if err != nil {
		errText := logmask.Mask(err.Error())
		if saveErr := m.saveAppInstanceSnapshot(ctx, instance, registry.InstanceStatus{Status: "failed", Message: errText}, errText); saveErr != nil {
			return fmt.Errorf("%s: %s", instance.ID, saveErr.Error())
		}
		return fmt.Errorf("%s: %s", instance.ID, errText)
	}
	child, cancel := context.WithTimeout(ctx, m.appInstanceTimeout)
	defer cancel()
	resultCh := make(chan appInstanceCheckResult, 1)
	go func() {
		status, checkErr := checkModule.Check(child, registry.CheckRequest{
			Instance: instance,
			Server:   server,
			Language: "zh",
			Actor:    "collector",
		}, registry.RunContext{
			Log:       silentLogger{},
			TargetLog: func(string) registry.Logger { return silentLogger{} },
		})
		resultCh <- appInstanceCheckResult{status: status, err: checkErr}
	}()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-child.Done():
		if errors.Is(child.Err(), context.DeadlineExceeded) {
			return m.saveAppInstanceTimeoutSnapshot(ctx, instance)
		}
		return child.Err()
	case result := <-resultCh:
		if errors.Is(result.err, context.DeadlineExceeded) || errors.Is(child.Err(), context.DeadlineExceeded) {
			return m.saveAppInstanceTimeoutSnapshot(ctx, instance)
		}
		errText := ""
		if result.err != nil {
			errText = logmask.Mask(result.err.Error())
		}
		status := result.status
		if errText != "" {
			return m.saveAppInstanceCheckSnapshot(ctx, instance, status, errText)
		}
		if err := m.saveAppInstanceCheckSnapshot(ctx, instance, status, ""); err != nil {
			return err
		}
		return nil
	}
}

func (m *Manager) saveAppInstanceCheckSnapshot(ctx context.Context, instance store.AppInstance, status registry.InstanceStatus, errText string) error {
	if errText != "" {
		if strings.TrimSpace(status.Status) == "" {
			status.Status = "failed"
		}
	} else if strings.TrimSpace(status.Status) == "" {
		status.Status = instance.Status
	}
	if strings.TrimSpace(status.Message) != "" {
		status.Message = logmask.Mask(status.Message)
	}
	if err := m.saveAppInstanceSnapshot(ctx, instance, status, errText); err != nil {
		return fmt.Errorf("%s: %s", instance.ID, err.Error())
	}
	if errText != "" {
		return fmt.Errorf("%s: %s", instance.ID, errText)
	}
	return nil
}

func (m *Manager) saveAppInstanceTimeoutSnapshot(ctx context.Context, instance store.AppInstance) error {
	errText := logmask.Mask("collector timeout after " + m.appInstanceTimeout.String())
	status := registry.InstanceStatus{
		Status:  "unavailable",
		Message: errText,
		Details: map[string]any{
			"checkedAt": time.Now().UTC().Format(time.RFC3339),
			"timeout":   m.appInstanceTimeout.String(),
		},
	}
	if err := m.saveAppInstanceSnapshot(ctx, instance, status, errText); err != nil {
		return fmt.Errorf("%s: %s", instance.ID, err.Error())
	}
	return fmt.Errorf("%s: %s", instance.ID, errText)
}

func (m *Manager) saveAppInstanceSnapshot(ctx context.Context, instance store.AppInstance, status registry.InstanceStatus, errText string) error {
	snapshotStatus := strings.ToLower(strings.TrimSpace(status.Status))
	if snapshotStatus == "" {
		snapshotStatus = "unknown"
	}
	payload := map[string]any{
		"app":        instance.App,
		"instanceId": instance.ID,
		"serverId":   instance.ServerID,
		"version":    instance.Version,
		"topology":   instance.Topology,
		"status":     snapshotStatus,
		"message":    strings.TrimSpace(status.Message),
		"details":    status.Details,
		"updatedAt":  time.Now().UTC().Format(time.RFC3339),
	}
	return m.saveSnapshot(ctx, store.StatusSnapshot{
		Scope:       "app.instance",
		ResourceID:  instance.ID,
		ServerID:    instance.ServerID,
		Status:      snapshotStatus,
		LastError:   errText,
		Payload:     marshalPayload(payload),
		CollectedAt: time.Now(),
	})
}

func (m *Manager) collectAIFARRuntime(ctx context.Context) error {
	instances, err := m.store.ListAppInstances()
	if err != nil {
		return err
	}
	candidates := 0
	scheduled := 0
	for _, instance := range instances {
		if strings.TrimSpace(instance.App) != "aifar" {
			continue
		}
		candidates++
		if !m.tryStart("aifar.runtime:" + instance.ID) {
			continue
		}
		scheduled++
		if err := m.collectOneAIFARRuntime(ctx, instance); err != nil {
			return err
		}
	}
	if candidates > 0 && scheduled == 0 {
		return errCollectorFamilyInFlight
	}
	return nil
}

func (m *Manager) collectOneAIFARRuntime(ctx context.Context, instance store.AppInstance) error {
	defer m.finish("aifar.runtime:" + instance.ID)
	deployments, _ := m.store.ListAIFARDeployments(instance.ID)
	pods, _ := m.store.ListAIFARPods(instance.ID)
	endpoints, _ := m.store.ListAIFARServiceEndpoints(instance.ID)
	status := summarizeAIFARStatus(instance.Status, deployments, pods, endpoints)
	desiredReplicas := countDesiredReplicas(deployments)
	if desiredReplicas > 0 {
		if dockerSnapshot, err := m.store.GetStatusSnapshot("docker.summary", instance.ServerID); err == nil && strings.EqualFold(dockerSnapshot.Status, "failed") {
			status = "no-endpoints"
		}
	}
	payload := map[string]any{
		"instanceId":      instance.ID,
		"serverId":        instance.ServerID,
		"version":         instance.Version,
		"status":          status,
		"appStatus":       instance.Status,
		"deployments":     len(deployments),
		"pods":            len(pods),
		"readyPods":       countReadyPods(pods),
		"activeEndpoints": countActiveEndpoints(endpoints),
		"desiredReplicas": desiredReplicas,
		"updatedAt":       instance.UpdatedAt,
	}
	if err := m.saveSnapshot(ctx, store.StatusSnapshot{
		Scope:       "aifar.runtime",
		ResourceID:  instance.ID,
		ServerID:    instance.ServerID,
		Status:      status,
		Payload:     marshalPayload(payload),
		CollectedAt: time.Now(),
	}); err != nil {
		return err
	}
	return nil
}

type silentLogger struct{}

func (silentLogger) Info(string, ...any)  {}
func (silentLogger) Error(string, ...any) {}

func (m *Manager) saveSnapshot(ctx context.Context, snapshot store.StatusSnapshot) error {
	return m.saveSnapshotWithPolicy(ctx, snapshot, true)
}

func (m *Manager) saveSnapshotWithPolicy(ctx context.Context, snapshot store.StatusSnapshot, publishUnchanged bool) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	saved, changed, err := m.store.UpsertStatusSnapshot(snapshot)
	if errors.Is(err, store.ErrAppInstanceConflict) {
		// A replacement retired this check's target. Do not publish it.
		return nil
	}
	if err != nil {
		return err
	}
	if m.events != nil && (changed || publishUnchanged) {
		payload := snapshotEventPayload(saved)
		payload["changed"] = changed
		m.events.Publish(realtime.Event{
			Type:        "status." + saved.Scope + ".updated",
			Resource:    saved.Scope,
			ResourceID:  saved.ResourceID,
			ServerID:    saved.ServerID,
			InstanceID:  instanceIDForSnapshot(saved),
			Status:      saved.Status,
			Version:     saved.Version,
			CollectedAt: saved.CollectedAt,
			Payload:     payload,
		})
	}
	return nil
}

func snapshotEventPayload(snapshot store.StatusSnapshot) map[string]any {
	payload := map[string]any{}
	if strings.TrimSpace(snapshot.Payload) != "" {
		_ = json.Unmarshal([]byte(snapshot.Payload), &payload)
	}
	return map[string]any{
		"scope":       snapshot.Scope,
		"resourceId":  snapshot.ResourceID,
		"serverId":    snapshot.ServerID,
		"status":      snapshot.Status,
		"payload":     payload,
		"lastError":   snapshot.LastError,
		"version":     snapshot.Version,
		"collectedAt": snapshot.CollectedAt,
		"updatedAt":   snapshot.UpdatedAt,
	}
}

func marshalPayload(value any) string {
	data, err := json.Marshal(value)
	if err != nil {
		return "{}"
	}
	return string(data)
}

func summarizeAIFARStatus(instanceStatus string, deployments []store.AIFARDeployment, pods []store.AIFARPod, endpoints []store.AIFARServiceEndpoint) string {
	status := strings.ToLower(strings.TrimSpace(instanceStatus))
	if status == "failed" || status == "error" {
		return "failed"
	}
	if len(deployments) == 0 {
		if status != "" {
			return status
		}
		return "unknown"
	}
	readyPods := countReadyPods(pods)
	desired := countDesiredReplicas(deployments)
	if desired == 0 {
		return "offline"
	}
	if readyPods == 0 && countActiveEndpoints(endpoints) == 0 {
		return "no-endpoints"
	}
	if readyPods < desired {
		return "degraded"
	}
	return "running"
}

func countReadyPods(pods []store.AIFARPod) int {
	total := 0
	for _, pod := range pods {
		if pod.Ready {
			total++
		}
	}
	return total
}

func countActiveEndpoints(endpoints []store.AIFARServiceEndpoint) int {
	total := 0
	for _, endpoint := range endpoints {
		if endpoint.Ready && strings.EqualFold(endpoint.State, "active") {
			total++
		}
	}
	return total
}

func countDesiredReplicas(deployments []store.AIFARDeployment) int {
	total := 0
	for _, deployment := range deployments {
		if deployment.DesiredReplicas > 0 {
			total += deployment.DesiredReplicas
		}
	}
	return total
}

func instanceIDForSnapshot(snapshot store.StatusSnapshot) string {
	if snapshot.Scope == "aifar.runtime" || snapshot.Scope == "app.instance" {
		return snapshot.ResourceID
	}
	return ""
}
