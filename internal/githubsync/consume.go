package githubsync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"slices"
	"sync"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/prometheus/client_golang/prometheus"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"go.miloapis.com/feedback/internal/ghwebhook"
	"go.miloapis.com/feedback/internal/github"
)

// Defaults for Consumer.
const (
	DefaultConsumer       = "feedback-sync"
	DefaultWorkers        = 4
	DefaultEventTimeout   = 90 * time.Second
	DefaultRetryDelay     = 15 * time.Second
	DefaultMaxRetryDelay  = 5 * time.Minute
	maxRateLimitRetryWait = time.Hour
)

// Consumer results, beyond the Outcomes of handled events.
const (
	// resultRetry means the event failed and was handed back for a later
	// delivery.
	resultRetry = "retry"
	// resultDropped means the event failed on its last delivery. The next
	// sweep syncs its item.
	resultDropped = "dropped"
	// resultInvalid is a message that isn't an event. It is never
	// redelivered.
	resultInvalid = "invalid"
)

var (
	webhookEvents = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "feedback_sync_webhook_events_total",
		Help: "Webhook events taken from JetStream, by event and result: synced, sweep, ignored, retry (failed, redelivered later), dropped (failed on its last delivery) or invalid.",
	}, []string{"event", "result"})
	webhookLag = prometheus.NewHistogram(prometheus.HistogramOpts{
		Name:    "feedback_sync_webhook_lag_seconds",
		Help:    "Time from feedback-webhook receiving a delivery to feedback-sync finishing with it.",
		Buckets: []float64{0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300, 600},
	})
)

func init() {
	metrics.Registry.MustRegister(webhookEvents, webhookLag)
	for _, e := range append(slices.Clone(ghwebhook.Events), "other") {
		for _, r := range []string{string(OutcomeSynced), string(OutcomeSweep), string(OutcomeIgnored), resultRetry, resultDropped, resultInvalid} {
			webhookEvents.WithLabelValues(e, r)
		}
	}
}

func eventLabel(name string) string {
	if slices.Contains(ghwebhook.Events, name) {
		return name
	}
	return "other"
}

// EventHandler handles one webhook event. An error hands the event back
// for a later delivery; a *github.RateLimitError says when.
type EventHandler interface {
	Handle(ctx context.Context, ev *ghwebhook.Event) (Outcome, error)
}

// Consumer takes the events feedback-webhook queues from a JetStream
// durable consumer and hands them to a WebhookHandler. Events on one
// subject (one item) go to the same worker, so they are handled in the
// order they arrived. A failed event is redelivered after a delay; since
// every event re-reads its item, a later event overtaking it does no harm.
//
// It implements manager.Runnable and runs only on the elected leader.
type Consumer struct {
	JS jetstream.JetStream
	// Stream defaults to ghwebhook.DefaultStream and Name to
	// DefaultConsumer. The durable consumer must exist: it is managed with
	// the stream, not here.
	Stream, Name string
	Handler      EventHandler
	// Workers defaults to DefaultWorkers.
	Workers int
	// EventTimeout bounds handling one event. Events are kept in progress
	// while they wait and while they are handled, so it may exceed the
	// consumer's AckWait. Defaults to DefaultEventTimeout.
	EventTimeout time.Duration
	// RetryDelay is the delay before the first redelivery of a failed
	// event, doubling each time up to MaxRetryDelay.
	RetryDelay, MaxRetryDelay time.Duration
	// BindRetry is how long to wait before looking for the consumer again
	// when it doesn't exist yet. Defaults to 30 seconds.
	BindRetry time.Duration
	// Now defaults to time.Now.
	Now func() time.Time
}

func (c *Consumer) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// NeedLeaderElection implements manager.LeaderElectionRunnable.
func (c *Consumer) NeedLeaderElection() bool { return true }

func (c *Consumer) workers() int {
	if c.Workers > 0 {
		return c.Workers
	}
	return DefaultWorkers
}

func orDefault(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

// Start implements manager.Runnable. It waits for the durable consumer to
// exist, then handles events until ctx ends. If the consumer stops
// delivering, as when it is deleted or recreated, it finds it again.
func (c *Consumer) Start(ctx context.Context) error {
	log := logf.FromContext(ctx).WithName("webhook-consumer")
	stream, name := c.Stream, c.Name
	if stream == "" {
		stream = ghwebhook.DefaultStream
	}
	if name == "" {
		name = DefaultConsumer
	}
	retry := orDefault(c.BindRetry, 30*time.Second)
	wait := func() bool {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(retry):
			return true
		}
	}
	for {
		cons, err := c.JS.Consumer(ctx, stream, name)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			log.Error(err, "Can't find the webhook event consumer; sweeps still run", "stream", stream, "consumer", name)
			if !wait() {
				return nil
			}
			continue
		}
		log.Info("Consuming webhook events", "stream", stream, "consumer", name, "workers", c.workers())
		err = c.Run(logf.IntoContext(ctx, log), cons)
		if ctx.Err() != nil {
			return nil
		}
		log.Error(err, "Stopped consuming webhook events; looking for the consumer again", "stream", stream, "consumer", name)
		if !wait() {
			return nil
		}
	}
}

// inflight holds the messages a Consumer has taken but not yet acknowledged,
// so it can tell JetStream they are in progress while they wait for or are
// with a worker, rather than having them redelivered under AckWait.
type inflight struct {
	mu   sync.Mutex
	msgs map[jetstream.Msg]struct{}
}

func (f *inflight) add(m jetstream.Msg) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.msgs[m] = struct{}{}
}

// done stops progress for m. Call it before acknowledging m: progress
// after a NakWithDelay would restart its AckWait and cut the delay short.
func (f *inflight) done(m jetstream.Msg) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.msgs, m)
}

// progress tells JetStream every held message is in progress. It holds the
// lock while it does, so no progress follows done.
func (f *inflight) progress() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for m := range f.msgs {
		_ = m.InProgress()
	}
}

// errStopped is Run's error when the consumer stops delivering without one.
var errStopped = errors.New("the consumer stopped delivering messages")

// Run handles events from cons until ctx ends, or cons stops delivering
// them, as when it is deleted; then it returns an error.
func (c *Consumer) Run(ctx context.Context, cons jetstream.Consumer) error {
	log := logf.FromContext(ctx)
	n := c.workers()
	it, err := cons.Messages(jetstream.PullMaxMessages(2 * n))
	if err != nil {
		return err
	}
	stop := sync.OnceFunc(it.Stop)
	defer stop()
	// Stop the iterator when ctx ends, and no longer once this Run has:
	// Start calls Run again for each rebind under the same ctx.
	defer context.AfterFunc(ctx, stop)()
	maxDeliver, maxAckPending, ackWait := 0, 0, 30*time.Second
	if info := cons.CachedInfo(); info != nil {
		maxDeliver, maxAckPending = info.Config.MaxDeliver, info.Config.MaxAckPending
		ackWait = orDefault(info.Config.AckWait, ackWait)
	}
	// JetStream holds back messages past MaxAckPending, so queues this
	// long never fill and reading never waits on a slow worker: a message
	// is read, and kept in progress, as soon as it arrives.
	if maxAckPending <= 0 {
		maxAckPending = 1000
	}

	held := &inflight{msgs: map[jetstream.Msg]struct{}{}}
	var wg sync.WaitGroup
	beat := make(chan struct{})
	wg.Go(func() {
		t := time.NewTicker(max(ackWait/3, 100*time.Millisecond))
		defer t.Stop()
		for {
			select {
			case <-beat:
				return
			case <-t.C:
				held.progress()
			}
		}
	})
	work := make([]chan jetstream.Msg, n)
	for i := range work {
		work[i] = make(chan jetstream.Msg, maxAckPending)
		wg.Go(func() {
			for msg := range work[i] {
				_ = msg.InProgress()
				c.process(ctx, msg, maxDeliver, held.done)
			}
		})
	}
	defer func() {
		for _, w := range work {
			close(w)
		}
		close(beat)
		wg.Wait()
	}()
	var lastErr error
	for {
		msg, err := it.Next()
		if ctx.Err() != nil {
			return nil
		}
		if errors.Is(err, jetstream.ErrMsgIteratorClosed) {
			if lastErr != nil {
				return fmt.Errorf("%w: %w", errStopped, lastErr)
			}
			return fmt.Errorf("%w: %w", errStopped, err)
		}
		if err != nil {
			log.Error(err, "Reading webhook events")
			lastErr = err
			continue
		}
		held.add(msg)
		h := fnv.New32a()
		_, _ = h.Write([]byte(msg.Subject()))
		select {
		case work[h.Sum32()%uint32(n)] <- msg:
		case <-ctx.Done():
			return nil
		}
	}
}

// process handles one message and acknowledges it, or hands it back for a
// later delivery when handling it failed. It calls release just before it
// acknowledges, hands back or terminates the message.
func (c *Consumer) process(ctx context.Context, msg jetstream.Msg, maxDeliver int, release func(jetstream.Msg)) {
	log := logf.FromContext(ctx).WithValues("subject", msg.Subject())
	var ev ghwebhook.Event
	if err := json.Unmarshal(msg.Data(), &ev); err != nil {
		log.Error(err, "Dropping a message that isn't a webhook event")
		webhookEvents.WithLabelValues("other", resultInvalid).Inc()
		release(msg)
		_ = msg.Term()
		return
	}
	log = log.WithValues("delivery", ev.Delivery, "event", ev.Name, "action", ev.Action)
	evCtx, cancel := context.WithTimeout(logf.IntoContext(ctx, log), orDefault(c.EventTimeout, DefaultEventTimeout))
	outcome, err := c.Handler.Handle(evCtx, &ev)
	cancel()
	release(msg)
	if err == nil {
		if err := msg.Ack(); err != nil {
			log.Error(err, "Acknowledging a webhook event")
		}
		webhookEvents.WithLabelValues(eventLabel(ev.Name), string(outcome)).Inc()
		if !ev.ReceivedAt.IsZero() {
			webhookLag.Observe(c.now().Sub(ev.ReceivedAt).Seconds())
		}
		return
	}
	if ctx.Err() != nil {
		// Shutting down: hand it straight back for the next leader.
		_ = msg.Nak()
		return
	}
	delivered := uint64(1)
	if md, mdErr := msg.Metadata(); mdErr == nil {
		delivered = md.NumDelivered
	}
	if maxDeliver > 0 && delivered >= uint64(maxDeliver) {
		log.Error(err, "Giving up on a webhook event; the next sweep syncs its item", "deliveries", delivered)
		webhookEvents.WithLabelValues(eventLabel(ev.Name), resultDropped).Inc()
		_ = msg.Term()
		return
	}
	delay := c.retryDelay(delivered, err)
	log.Error(err, "Handling a webhook event failed; it is redelivered later", "deliveries", delivered, "retryIn", delay)
	webhookEvents.WithLabelValues(eventLabel(ev.Name), resultRetry).Inc()
	if err := msg.NakWithDelay(delay); err != nil {
		log.Error(err, "Handing back a webhook event")
	}
}

// retryDelay is how long to wait before delivering a failed event again:
// until a rate limit resets, or a delay that doubles with each delivery.
func (c *Consumer) retryDelay(delivered uint64, err error) time.Duration {
	if rl, ok := errors.AsType[*github.RateLimitError](err); ok {
		return min(max(rl.RetryAt.Sub(c.now())+5*time.Second, time.Second), maxRateLimitRetryWait)
	}
	d := orDefault(c.RetryDelay, DefaultRetryDelay)
	maxDelay := orDefault(c.MaxRetryDelay, DefaultMaxRetryDelay)
	for i := uint64(1); i < delivered && d < maxDelay; i++ {
		d *= 2
	}
	return min(d, maxDelay)
}
