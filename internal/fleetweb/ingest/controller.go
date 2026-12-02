package ingest

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/SUSE/bedrock-toolkit/internal/fleetweb/store"
)

// Mode is how the store is kept up to date.
type Mode string

// Modes.
const (
	ModeStarting Mode = "starting"
	ModeEvent    Mode = "event"
	ModePull     Mode = "pull"
)

// Status is the ingest state, for the health endpoint.
type Status struct {
	Mode Mode `json:"mode"`
	// Queue is the queue in use, or the one that failed.
	Queue string `json:"queue,omitempty"`
	// Reason is why the app pulls instead of using events.
	Reason string `json:"reason,omitempty"`
	// Leader is whether this replica syncs the bucket (pull mode and the safety re-sync).
	Leader        bool      `json:"leader"`
	LastSync      time.Time `json:"last_sync,omitzero"`
	LastSyncError string    `json:"last_sync_error,omitempty"`
	LastReceive   time.Time `json:"last_receive,omitzero"`
	// NextQueueTry is when the app looks for or retries the queue again.
	NextQueueTry time.Time `json:"next_queue_try,omitzero"`
}

// Controller picks the mode and runs it: event mode when a queue is configured or discovered and
// works, pull mode otherwise; it falls back to pulling when the queue fails and retries the queue
// with exponential backoff.
type Controller struct {
	In *Ingester
	// SQS is nil when the app can't use SQS at all: pull mode only.
	SQS SQS
	// QueueURL is the configured queue; when empty and Discover is set, the queue is found by tag.
	QueueURL string
	Discover bool

	PullInterval     time.Duration // default 5m
	ResyncInterval   time.Duration // event mode's safety re-sync, default 1h
	RetryMin         time.Duration // first retry of a failed queue, default 30s
	RetryMax         time.Duration // longest retry, default 15m
	DiscoverInterval time.Duration // how often to look for a queue that isn't there, default 15m
	ProbeTimeout     time.Duration // bounds finding and checking the queue, default 30s
	// LeaseRetry is how soon a replica that doesn't lead tries the lease again, default 15s, so a
	// rolling update (the old replica still holds the lease) doesn't leave the bucket unsynced for
	// a whole PullInterval.
	LeaseRetry time.Duration

	ConsumerWorkers int
	Wait            time.Duration // the consumer's long poll
	ReceiveRetry    time.Duration // the consumer's pause after a failed receive
	Log             *slog.Logger

	mu    sync.Mutex
	st    Status
	lease store.Lease
}

func orDefault(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

// Status returns the current state.
func (c *Controller) Status() Status {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.st
}

func (c *Controller) update(f func(*Status)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f(&c.st)
}

func (c *Controller) log() *slog.Logger {
	if c.Log != nil {
		return c.Log
	}
	return slog.Default()
}

// Run keeps the store in step with the bucket until ctx ends.
func (c *Controller) Run(ctx context.Context) {
	c.update(func(s *Status) { s.Mode = ModeStarting })
	defer c.release()
	retryMin, retryMax := orDefault(c.RetryMin, 30*time.Second), orDefault(c.RetryMax, 15*time.Minute)
	backoff := retryMin
	for ctx.Err() == nil {
		queue, err := c.queue(ctx)
		var reason error
		var wait time.Duration
		switch {
		case err != nil:
			reason, wait = err, backoff
			backoff = min(2*backoff, retryMax)
		case queue != "":
			received, err := c.runEvents(ctx, queue)
			if ctx.Err() != nil {
				return
			}
			if received {
				backoff = retryMin
			}
			reason, wait = err, backoff
			backoff = min(2*backoff, retryMax)
		case c.SQS == nil || !c.Discover:
			reason = errors.New("no event queue configured")
		default:
			reason, wait = errors.New("no event queue found"), orDefault(c.DiscoverInterval, 15*time.Minute)
		}
		c.runPull(ctx, queue, reason, wait)
	}
}

// queue returns the queue to use, or "" for none; on error, the queue that failed.
func (c *Controller) queue(ctx context.Context) (string, error) {
	if c.SQS == nil {
		return "", nil
	}
	// A queue that doesn't answer must not hold up pulling.
	ctx, cancel := context.WithTimeout(ctx, orDefault(c.ProbeTimeout, 30*time.Second))
	defer cancel()
	q := c.QueueURL
	if q == "" && c.Discover {
		found, err := Discover(ctx, c.SQS, c.In.Bucket)
		if err != nil {
			return "", err
		}
		q = found
	}
	if q == "" {
		return "", nil
	}
	if err := Probe(ctx, c.SQS, q); err != nil {
		return q, err
	}
	return q, nil
}

// runEvents consumes queue, with a safety re-sync by the leader at the start and every
// ResyncInterval, until the consumer fails or ctx ends. received says whether any receive worked.
func (c *Controller) runEvents(ctx context.Context, queue string) (received bool, err error) {
	c.update(func(s *Status) { s.Mode, s.Queue, s.Reason, s.NextQueueTry = ModeEvent, queue, "", time.Time{} })
	c.log().Info("ingest mode", "mode", ModeEvent, "queue", queue)
	var wg sync.WaitGroup
	defer wg.Wait()
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	wg.Go(func() { c.every(rctx, orDefault(c.ResyncInterval, time.Hour)) })
	var got atomic.Bool
	cons := &Consumer{SQS: c.SQS, QueueURL: queue, In: c.In, Workers: c.ConsumerWorkers, Wait: c.Wait, RetryDelay: c.ReceiveRetry, Log: c.Log,
		OnReceive: func() {
			got.Store(true)
			c.update(func(s *Status) { s.LastReceive = time.Now().UTC() })
		}}
	err = cons.Run(ctx)
	return got.Load(), err
}

// runPull syncs every PullInterval (leader only) for wait, or until ctx ends when wait is 0.
func (c *Controller) runPull(ctx context.Context, queue string, reason error, wait time.Duration) {
	why := ""
	if reason != nil {
		why = reason.Error()
	}
	var next time.Time
	if wait > 0 {
		next = time.Now().Add(wait).UTC()
	}
	c.update(func(s *Status) { s.Mode, s.Queue, s.Reason, s.NextQueueTry = ModePull, queue, why, next })
	if next.IsZero() {
		c.log().Info("ingest mode", "mode", ModePull, "reason", why)
	} else {
		c.log().Info("ingest mode", "mode", ModePull, "reason", why, "next_queue_try", next)
	}
	pctx := ctx
	if wait > 0 {
		var cancel context.CancelFunc
		pctx, cancel = context.WithTimeout(ctx, wait)
		defer cancel()
	}
	c.every(pctx, orDefault(c.PullInterval, 5*time.Minute))
}

// every syncs now and then every interval while this replica leads, until ctx ends. A replica
// that doesn't lead tries the lease again every LeaseRetry (at most interval), and syncs as soon
// as it takes it.
func (c *Controller) every(ctx context.Context, interval time.Duration) {
	retry := min(orDefault(c.LeaseRetry, 15*time.Second), interval)
	next := time.Now()
	for {
		wait := retry
		if time.Now().Before(next) {
			wait = min(retry, time.Until(next))
		} else if c.lead(ctx) {
			c.sync(ctx)
			next = time.Now().Add(interval)
			wait = interval
		}
		t := time.NewTimer(wait)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return
		}
		if !c.leading() {
			next = time.Now()
		}
	}
}

func (c *Controller) leading() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lease != nil
}

func (c *Controller) sync(ctx context.Context) {
	start := time.Now()
	res, err := c.In.Sync(ctx)
	if ctx.Err() != nil {
		return
	}
	msg := ""
	if err != nil {
		msg = err.Error()
		c.log().Warn("sync", "listed", res.Listed, "fetched", res.Fetched, "deleted", res.Deleted, "failed", res.Failed, "error", err)
	} else if res.Fetched > 0 || res.Deleted > 0 {
		c.log().Info("sync", "listed", res.Listed, "fetched", res.Fetched, "deleted", res.Deleted, "took", time.Since(start).Round(time.Millisecond))
	}
	c.update(func(s *Status) {
		s.LastSyncError = msg
		if err == nil || res.Listed > 0 {
			s.LastSync = start.UTC()
		}
	})
}

// lead keeps or takes the leader lease.
func (c *Controller) lead(ctx context.Context) bool {
	c.mu.Lock()
	l := c.lease
	c.mu.Unlock()
	if l != nil {
		if l.Alive(ctx) {
			return true
		}
		l.Release()
		l = nil
	}
	nl, ok, err := c.In.Store.TryLead(ctx)
	if err != nil && ctx.Err() == nil {
		c.log().Warn("can't take the leader lease", "error", err)
	}
	if ok {
		l = nl
	}
	c.mu.Lock()
	c.lease = l
	c.st.Leader = l != nil
	c.mu.Unlock()
	return l != nil
}

func (c *Controller) release() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lease != nil {
		c.lease.Release()
		c.lease = nil
	}
	c.st.Leader = false
}
