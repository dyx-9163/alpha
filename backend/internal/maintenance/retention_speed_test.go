package maintenance

import (
	"context"
	"testing"
	"time"

	"aifar-deployment/backend/internal/store"
	"aifar-deployment/backend/internal/worker"
)

func TestRetentionAdaptiveLimits(t *testing.T) {
	p := RetentionPolicy{Mode: "smart", BatchSize: 500, IntervalMS: 5}
	b := throttle{limit: 100}
	b.sample.Transaction = 3 * time.Millisecond
	for range 20 {
		if d := b.tune(p, time.Second, false); d != 5*time.Millisecond {
			t.Fatalf("idle delay %v", d)
		}
	}
	if b.limit != 500 || b.slow != 0 {
		t.Fatalf("did not reach cap: %+v", b)
	}
	b.sample.Contended = true
	for range 30 {
		b.tune(p, 0, false)
	}
	if b.limit != 64 || b.reason != "database" {
		t.Fatalf("brief contention: %+v", b)
	}
	b.sample = store.RetentionTiming{Queue: 6 * time.Millisecond, Transaction: 4 * time.Millisecond}
	if d := b.tune(p, 0, false); d < 40*time.Millisecond || b.limit != 32 || b.reason != "latency" {
		t.Fatalf("queue pressure: %+v", b)
	}
	b.sample.Queue = 0
	b.slowAPI = true
	b.tune(p, 0, false)
	if b.limit != 16 || b.reason != "latency" {
		t.Fatalf("API pressure: %+v", b)
	}
	b.slowAPI = false
	b.tune(p, 0, true)
	if b.limit != 100 || b.cost != 0 {
		t.Fatalf("table reset: %+v", b)
	}
	b.sample.Transaction = 20 * time.Millisecond
	b.tune(p, 0, false)
	if b.limit != 100 {
		t.Fatalf("smart target: %+v", b)
	}
	p.Mode, p.IntervalMS = "fast", 0
	if d := b.tune(p, 0, false); d != 0 || b.limit <= 100 {
		t.Fatalf("fast target: %+v", b)
	}
	b.sample.Transaction = 250 * time.Millisecond
	for range 3 {
		if d := b.tune(p, 0, false); d < time.Second || b.reason != "backoff" {
			t.Fatalf("slow storage: %+v", b)
		}
	}
	if b.slow != 3 {
		t.Fatalf("pause threshold: %+v", b)
	}
}

func TestRetentionForegroundPressure(t *testing.T) {
	var f foreground
	var b throttle
	at := time.Unix(100, 0)
	ms := time.Millisecond
	for range 3 {
		f.enter(at)
		if d := f.pressure(at.Add(time.Second), &b); d <= 0 {
			t.Fatal("did not yield to in-flight read")
		}
		f.leave(at, at.Add(ms), false)
		at = at.Add(200 * ms)
	}
	b.cost = 18 * ms
	if d := f.pressure(at.Add(-20*ms), &b); d <= 0 || b.slowAPI || !b.interactive {
		t.Fatal("did not reserve time before recurring poll")
	}
	if d := f.pressure(at.Add(10*ms), &b); d != 0 {
		t.Fatal("kept waiting after polling stopped")
	}
	f.enter(at)
	f.leave(at, at.Add(20*ms), true)
	if d := f.pressure(at.Add(50*ms), &b); d <= 0 || b.slowAPI {
		t.Fatal("write grace period")
	}
	f.enter(at.Add(55 * ms))
	f.leave(at.Add(55*ms), at.Add(56*ms), false)
	if f.period != 200*ms {
		t.Fatal("follow-up request disrupted the poll interval")
	}
	f.enter(at.Add(100 * ms))
	f.leave(at.Add(100*ms), at.Add(160*ms), false)
	if d := f.pressure(at.Add(300*ms), &b); d != 0 || !b.slowAPI {
		t.Fatal("expected reduced speed after slow read")
	}
	if d := f.pressure(at.Add(2*time.Second), &b); d != 0 || b.slowAPI || b.interactive {
		t.Fatal("did not recover")
	}
}

func TestRetentionLeavesTimeForIrregularTraffic(t *testing.T) {
	p := RetentionPolicy{Mode: "smart", BatchSize: 500, IntervalMS: 5}
	b := throttle{limit: 100, interactive: true}
	b.sample.Transaction = 20 * time.Millisecond
	if d := b.tune(p, 0, false); d != b.sample.Transaction || b.reason != "foreground" {
		t.Fatalf("no room for requests: %+v", b)
	}
	b.sample = store.RetentionTiming{Transaction: 150 * time.Millisecond, Contended: true}
	b.tune(p, 0, false)
	b.sample = store.RetentionTiming{Transaction: 20 * time.Millisecond}
	if d := b.tune(p, 0, false); d < 2*b.sample.Transaction {
		t.Fatalf("did not protect foreground after a stall: %v", d)
	}
	b.interactive = false
	if d := b.tune(p, 0, true); d != 5*time.Millisecond {
		t.Fatalf("did not accelerate on idle: %v", d)
	}
}

func TestRetentionYieldsWithoutTakingDeploymentSlot(t *testing.T) {
	c, _ := retentionFixture(t)
	release := c.Foreground(true)
	cleanup, err := c.Start("owner", "en", false)
	if err != nil {
		t.Fatal(err)
	}
	waitReason := func(reason string) {
		t.Helper()
		until := time.Now().Add(5 * time.Second)
		for time.Now().Before(until) {
			v := retentionView(t, c)
			if v.State.Scanned != 0 {
				t.Fatalf("advanced while blocked: %+v", v)
			}
			if v.Live != nil && v.Live.Reason == reason {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatalf("not yielding to %s", reason)
	}
	waitReason("foreground")
	started, block := make(chan struct{}), make(chan struct{})
	job, err := c.tasks.Start("test", "local", "owner", func(ctx context.Context, _ worker.Logger) error {
		close(started)
		select {
		case <-block:
		case <-ctx.Done():
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("cleanup blocked deployment with concurrency one")
	}
	release()
	waitReason("job")
	close(block)
	awaitWorker(t, c, job.ID, "success")
	if s := awaitWorker(t, c, cleanup.ID, "success"); s.Status != "success" || retentionView(t, c).Live != nil {
		t.Fatalf("completed: %+v", s)
	}
}

func TestRetentionLegacySpeedSurvivesResume(t *testing.T) {
	c, p := retentionFixture(t)
	const old = `{"enabled":false,"time":"02:00","auditDays":180,"taskDays":90,"batchSize":200,"intervalMs":25,"maxMinutes":30}`
	if err := c.db.SetSetting(policyKey, old); err != nil {
		t.Fatal(err)
	}
	v := retentionView(t, c)
	if v.Policy.dynamic() || v.Policy.BatchSize != 200 || v.Policy.IntervalMS != 25 || c.db.GetSetting(policyKey, "") != old {
		t.Fatalf("changed saved policy %+v", v)
	}
	release := c.Foreground(false)
	task, err := c.Start("owner", "en", false)
	if err != nil {
		t.Fatal(err)
	}
	if err = c.Pause(); err != nil {
		t.Fatal(err)
	}
	awaitWorker(t, c, task.ID, "cancelled")
	if err = c.SavePolicy(p); err != nil {
		t.Fatal(err)
	}
	task, err = c.Start("owner", "en", true)
	if err != nil {
		t.Fatal(err)
	}
	release()
	if s := awaitWorker(t, c, task.ID, "success"); s.RunPolicy != v.Policy {
		t.Fatalf("changed frozen policy %+v", s)
	}
}
