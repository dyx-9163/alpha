package maintenance

import (
	"sync"
	"time"
)

// Foreground requests never acquire the cleanup mutex or wait for a timer.
// Keep only timing information, independent of the authenticated user.
type foreground struct {
	mu                          sync.Mutex
	active                      int
	last, quietUntil, slowUntil time.Time
	gap, period                 time.Duration
}

func (c *RetentionController) Foreground(write bool) func() {
	f := &c.traffic
	start := time.Now()
	f.enter(start)
	return func() { f.leave(start, time.Now(), write) }
}

func (f *foreground) enter(now time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	// Requests from one page often arrive in a burst. Reserve time before
	// recurring bursts only when consecutive intervals agree within 10%.
	// A follow-up request just after a slow response (e.g. login) is
	// part of that burst. It must not reset an established poll interval.
	if f.active == 0 && !now.Before(f.quietUntil) && now.Sub(f.last) >= 50*time.Millisecond {
		d := now.Sub(f.last)
		f.period = 0
		if d <= 5*time.Second && d >= f.gap-f.gap/10 && d <= f.gap+f.gap/10 {
			f.period = min(d, f.gap)
		}
		f.gap = d
		f.last = now
	}
	f.active++
}

func (f *foreground) leave(start, now time.Time, write bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.active--
	grace, slow := 8*time.Millisecond, 40*time.Millisecond
	if write {
		grace, slow = 40*time.Millisecond, 150*time.Millisecond
	}
	if now.Sub(start) > slow {
		f.slowUntil = now.Add(time.Second)
		grace = max(grace, 100*time.Millisecond)
	}
	if until := now.Add(grace); until.After(f.quietUntil) {
		f.quietUntil = until
	}
}

func (f *foreground) pressure(now time.Time, t *throttle) time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	t.slowAPI = now.Before(f.slowUntil)
	t.interactive = now.Sub(f.last) < time.Second
	if f.active > 0 {
		return 5 * time.Millisecond
	}
	if d := f.quietUntil.Sub(now); d > 0 {
		return d
	}
	if f.period > 0 {
		// Do not wait indefinitely if polling stops or changes cadence.
		lead := min(f.period/3, max(20*time.Millisecond, 2*t.cost))
		until := f.last.Add(f.period).Sub(now)
		if until <= lead && until > -5*time.Millisecond {
			return until + 5*time.Millisecond
		}
	}
	return 0
}

type RetentionMetrics struct {
	Reason        string `json:"reason,omitempty"`
	Limit         int    `json:"limit"`
	SleepMS       int64  `json:"sleepMs"`
	QueueMS       int64  `json:"queueMs"`
	TransactionMS int64  `json:"transactionMs"`
	RowsPerSecond int64  `json:"rowsPerSecond"`
	ETASeconds    int64  `json:"etaSeconds,omitempty"`
}

func (p RetentionPolicy) dynamic() bool { return p.Mode == "smart" || p.Mode == "fast" }

// An ordinary worker must always be able to run even with concurrency one.
func (c *RetentionController) yield(t *throttle, s *RetentionState) (time.Duration, string) {
	if c.tasks.HasOtherJobs(s.TaskID) {
		return 250 * time.Millisecond, "job"
	}
	if d := c.traffic.pressure(time.Now(), t); d > 0 {
		return d, "foreground"
	}
	if c.db.RetentionBusy() {
		return 5 * time.Millisecond, "database"
	}
	return 0, ""
}

func (t *throttle) tune(p RetentionPolicy, elapsed time.Duration, tableChanged bool) time.Duration {
	if !p.dynamic() {
		return t.adjust(p, elapsed)
	}
	cost := t.sample.Transaction
	if cost >= 250*time.Millisecond {
		t.slow++
	} else {
		t.slow = 0
	}
	if tableChanged {
		// Reset the estimate for a different row size and set of indexes.
		t.limit = min(100, p.BatchSize)
		t.cost = 0
	} else {
		if t.cost == 0 {
			t.cost = cost
		} else {
			t.cost = (3*t.cost + cost) / 4
		}
	}
	target := 18 * time.Millisecond
	if p.Mode == "fast" {
		target = 25 * time.Millisecond
	}
	delay := time.Duration(p.IntervalMS) * time.Millisecond
	t.reason = ""
	switch {
	case cost >= 100*time.Millisecond:
		t.limit = max(1, t.limit/2)
		delay = max(delay, min(2*time.Second, 4*cost))
		t.reason = "backoff"
	case t.slowAPI || t.sample.Queue >= 5*time.Millisecond:
		t.limit = max(min(t.limit, 16), t.limit/2)
		delay = max(delay, 40*time.Millisecond)
		t.reason = "latency"
	case t.sample.Contended:
		// Even a sub-millisecond wait increments WaitCount. Leave room for
		// readers without shrinking a fast transaction to one row.
		t.limit = max(min(t.limit, 64), t.limit*3/4)
		delay = max(delay, min(40*time.Millisecond, max(10*time.Millisecond, cost)))
		t.reason = "database"
	case t.cost > target*3/2:
		// Keep the batch useful even on volumes with a high fsync floor.
		t.limit = max(min(t.limit, 16), t.limit*3/4)
		delay = max(delay, cost/2)
		t.reason = "backoff"
	case !tableChanged && t.cost < target:
		t.limit = min(p.BatchSize, t.limit+max(8, t.limit/4))
	}
	// Reducing row count cannot prevent storage flush stalls. Leave time
	// for unpredicted requests too, even with no observed connection wait.
	// On sustained traffic aim for at most half the time on the connection,
	// or a third while recovering from a stall that affected a caller.
	if t.interactive {
		rest := cost
		if t.slowAPI || (t.sample.Contended && cost >= 80*time.Millisecond) {
			t.recoverUntil = time.Now().Add(8 * time.Second)
		}
		if time.Now().Before(t.recoverUntil) {
			rest *= 2
		}
		if rest > delay {
			delay = rest
			if t.reason == "" {
				t.reason = "foreground"
			}
		}
	}
	return delay
}

func (c *RetentionController) publish(t *throttle, s RetentionState, delay time.Duration, reason string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	m := &c.live
	m.Limit = t.limit
	m.SleepMS = delay.Milliseconds()
	m.QueueMS = t.sample.Queue.Milliseconds()
	m.TransactionMS = t.sample.Transaction.Milliseconds()
	m.Reason = reason
	if elapsed := time.Since(t.since); elapsed >= time.Second {
		deleted := deletedRows(s)
		m.RowsPerSecond = int64(float64(deleted-t.removed) / elapsed.Seconds())
		m.ETASeconds = 0
		if scanned := s.Scanned - t.scanned; scanned > 0 {
			remaining := s.RemainingSpan(!s.AuditCutoff.IsZero(), !s.TaskCutoff.IsZero())
			m.ETASeconds = int64(float64(remaining) * elapsed.Seconds() / float64(scanned))
		}
		t.since = time.Now()
		t.removed, t.scanned = deleted, s.Scanned
	}
}

func deletedRows(s RetentionState) int64 {
	var n int64
	for _, count := range s.Deleted {
		n += count
	}
	return n
}
