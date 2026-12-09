package githubsync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"k8s.io/apimachinery/pkg/types"

	"go.miloapis.com/feedback/internal/ghwebhook"
	"go.miloapis.com/feedback/internal/github"
	"go.miloapis.com/feedback/internal/natstest"
	v1 "go.miloapis.com/feedback/pkg/apis/feedback/v1alpha1"
)

// eventStream starts JetStream with the webhook stream and feedback-sync's
// consumer, configured as config/nats-streams does, with a short ack wait.
func eventStream(t *testing.T, maxDeliver int) (jetstream.JetStream, jetstream.Consumer) {
	t.Helper()
	_, js := natstest.JetStream(t)
	ctx := context.Background()
	if _, err := js.CreateStream(ctx, ghwebhook.StreamConfig(ghwebhook.DefaultStream, ghwebhook.DefaultSubjectPrefix)); err != nil {
		t.Fatal(err)
	}
	cons, err := js.CreateConsumer(ctx, ghwebhook.DefaultStream, jetstream.ConsumerConfig{
		Durable:       DefaultConsumer,
		FilterSubject: ghwebhook.DefaultSubjectPrefix + ".>",
		AckPolicy:     jetstream.AckExplicitPolicy,
		AckWait:       5 * time.Second,
		MaxDeliver:    maxDeliver,
		MaxAckPending: 256,
	})
	if err != nil {
		t.Fatal(err)
	}
	return js, cons
}

// publish queues an event as feedback-webhook does.
func publish(t *testing.T, js jetstream.JetStream, ev *ghwebhook.Event) {
	t.Helper()
	data, err := json.Marshal(ev)
	if err != nil {
		t.Fatal(err)
	}
	p := ghwebhook.JetStream{JS: js}
	if _, err := p.Publish(context.Background(), ev.Subject(ghwebhook.DefaultSubjectPrefix), ev.Delivery, data); err != nil {
		t.Fatal(err)
	}
}

// recorder records the events it handles, by subject, and fails the ones
// fail says to.
type recorder struct {
	mu      sync.Mutex
	handled map[string][]string // subject to deliveries, in handling order
	calls   map[string]int      // delivery to times handled
	fail    func(ev *ghwebhook.Event, call int) error
	delay   time.Duration
}

func newRecorder() *recorder {
	return &recorder{handled: map[string][]string{}, calls: map[string]int{}}
}

func (r *recorder) Handle(_ context.Context, ev *ghwebhook.Event) (Outcome, error) {
	time.Sleep(r.delay)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls[ev.Delivery]++
	if r.fail != nil {
		if err := r.fail(ev, r.calls[ev.Delivery]); err != nil {
			return "", err
		}
	}
	subj := ev.Subject(ghwebhook.DefaultSubjectPrefix)
	r.handled[subj] = append(r.handled[subj], ev.Delivery)
	return OutcomeSynced, nil
}

func (r *recorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, d := range r.handled {
		n += len(d)
	}
	return n
}

func runConsumer(t *testing.T, c *Consumer, cons jetstream.Consumer) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx, cons) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run: %v", err)
		}
	})
}

func itemEvent(repo string, n int32, delivery string) *ghwebhook.Event {
	return &ghwebhook.Event{Delivery: delivery, Name: "issues", Action: "edited", InstallationID: 1,
		Kind: ghwebhook.KindIssue, Org: "datum-cloud", Repo: repo, Number: n, ReceivedAt: time.Now()}
}

// TestConsumerKeepsEachItemInOrder runs several workers over interleaved
// events for several items. Each item's events must be handled in the
// order they were published.
func TestConsumerKeepsEachItemInOrder(t *testing.T) {
	js, cons := eventStream(t, 5)
	rec := newRecorder()
	rec.delay = time.Millisecond
	want := map[string][]string{}
	for i := range 40 {
		ev := itemEvent("enhancements", int32(i%5+1), fmt.Sprintf("d-%02d", i))
		publish(t, js, ev)
		subj := ev.Subject(ghwebhook.DefaultSubjectPrefix)
		want[subj] = append(want[subj], ev.Delivery)
	}
	runConsumer(t, &Consumer{Handler: rec, Workers: 4}, cons)
	eventually(t, "every event is handled", func() error {
		if n := rec.count(); n != 40 {
			return fmt.Errorf("%d handled", n)
		}
		return nil
	})
	rec.mu.Lock()
	defer rec.mu.Unlock()
	for subj, deliveries := range want {
		if !slices.Equal(rec.handled[subj], deliveries) {
			t.Errorf("%s handled %v, want %v", subj, rec.handled[subj], deliveries)
		}
	}
}

// TestConsumerHandlesADeliveryOnce publishes one delivery three times, as
// when GitHub redelivers it: the stream keeps one.
func TestConsumerHandlesADeliveryOnce(t *testing.T) {
	js, cons := eventStream(t, 5)
	rec := newRecorder()
	ev := itemEvent("enhancements", 1, "same-guid")
	for range 3 {
		publish(t, js, ev)
	}
	publish(t, js, itemEvent("enhancements", 1, "after"))
	runConsumer(t, &Consumer{Handler: rec}, cons)
	eventually(t, "the events are handled", func() error {
		if n := rec.count(); n != 2 {
			return fmt.Errorf("%d handled", n)
		}
		return nil
	})
	time.Sleep(200 * time.Millisecond)
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if rec.calls["same-guid"] != 1 {
		t.Errorf("same-guid handled %d times", rec.calls["same-guid"])
	}
}

func TestConsumerRetriesFailures(t *testing.T) {
	js, cons := eventStream(t, 3)
	rec := newRecorder()
	rec.fail = func(ev *ghwebhook.Event, call int) error {
		switch ev.Delivery {
		case "flaky":
			if call == 1 {
				return errors.New("Milo unavailable")
			}
		case "broken":
			return errors.New("always")
		}
		return nil
	}
	before := testutil.ToFloat64(webhookEvents.WithLabelValues("issues", resultDropped))
	publish(t, js, itemEvent("enhancements", 1, "flaky"))
	publish(t, js, itemEvent("enhancements", 2, "broken"))
	runConsumer(t, &Consumer{Handler: rec, RetryDelay: 50 * time.Millisecond}, cons)
	eventually(t, "the flaky event succeeds on its second delivery", func() error {
		rec.mu.Lock()
		defer rec.mu.Unlock()
		if rec.calls["flaky"] != 2 || rec.count2("flaky") != 1 {
			return fmt.Errorf("flaky handled %d times", rec.calls["flaky"])
		}
		return nil
	})
	eventually(t, "the broken event is given up on after MaxDeliver", func() error {
		if got := testutil.ToFloat64(webhookEvents.WithLabelValues("issues", resultDropped)) - before; got != 1 {
			return fmt.Errorf("dropped %v", got)
		}
		return nil
	})
	time.Sleep(300 * time.Millisecond)
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if rec.calls["broken"] != 3 {
		t.Errorf("broken handled %d times, want MaxDeliver (3)", rec.calls["broken"])
	}
}

// count2 is how many times a delivery was handled successfully. The
// caller holds mu.
func (r *recorder) count2(delivery string) int {
	n := 0
	for _, ds := range r.handled {
		for _, d := range ds {
			if d == delivery {
				n++
			}
		}
	}
	return n
}

func TestConsumerDropsMessagesThatArentEvents(t *testing.T) {
	js, cons := eventStream(t, 5)
	rec := newRecorder()
	if _, err := js.Publish(context.Background(), ghwebhook.DefaultSubjectPrefix+".issue.x.y.1", []byte("not json")); err != nil {
		t.Fatal(err)
	}
	publish(t, js, itemEvent("enhancements", 1, "ok"))
	runConsumer(t, &Consumer{Handler: rec}, cons)
	eventually(t, "the event after it is handled", func() error {
		if rec.count() != 1 {
			return errors.New("not yet")
		}
		return nil
	})
	eventually(t, "nothing is left on the stream", func() error {
		info, err := cons.Info(context.Background())
		if err != nil {
			return err
		}
		if info.NumPending != 0 || info.NumAckPending != 0 {
			return fmt.Errorf("pending %d, ack pending %d", info.NumPending, info.NumAckPending)
		}
		return nil
	})
}

func TestRetryDelay(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	c := &Consumer{Now: func() time.Time { return now }}
	for delivered, want := range map[uint64]time.Duration{1: 15 * time.Second, 2: 30 * time.Second, 3: time.Minute, 6: 5 * time.Minute, 20: 5 * time.Minute} {
		if got := c.retryDelay(delivered, errors.New("x")); got != want {
			t.Errorf("retryDelay(%d) = %s, want %s", delivered, got, want)
		}
	}
	rl := &github.RateLimitError{RetryAt: now.Add(10 * time.Minute)}
	if got := c.retryDelay(1, fmt.Errorf("reading: %w", rl)); got != 10*time.Minute+5*time.Second {
		t.Errorf("rate limited retryDelay = %s", got)
	}
	rl.RetryAt = now.Add(3 * time.Hour)
	if got := c.retryDelay(1, rl); got != time.Hour {
		t.Errorf("long rate limit retryDelay = %s, want an hour", got)
	}
}

// TestConsumerWaitsForItsConsumer starts before the durable consumer
// exists, as when NACK hasn't created it yet.
func TestConsumerWaitsForItsConsumer(t *testing.T) {
	_, js := natstest.JetStream(t)
	ctx, cancel := context.WithCancel(context.Background())
	rec := newRecorder()
	done := make(chan error, 1)
	go func() { done <- (&Consumer{JS: js, Handler: rec, BindRetry: 50 * time.Millisecond}).Start(ctx) }()
	time.Sleep(150 * time.Millisecond)
	if _, err := js.CreateStream(ctx, ghwebhook.StreamConfig(ghwebhook.DefaultStream, ghwebhook.DefaultSubjectPrefix)); err != nil {
		t.Fatal(err)
	}
	if _, err := js.CreateConsumer(ctx, ghwebhook.DefaultStream, jetstream.ConsumerConfig{Durable: DefaultConsumer, AckPolicy: jetstream.AckExplicitPolicy}); err != nil {
		t.Fatal(err)
	}
	publish(t, js, itemEvent("enhancements", 1, "late"))
	eventually(t, "the event is handled", func() error {
		if rec.count() != 1 {
			return errors.New("not yet")
		}
		return nil
	})
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Start: %v", err)
	}
}

// TestConsumerSyncsPosts runs the whole consumer path: events on JetStream,
// handled by a WebhookHandler, writing posts to Milo.
func TestConsumerSyncsPosts(t *testing.T) {
	c := milo(t)
	gh := newFakeGitHub()
	src := sweepSource(t, c)
	is := sweepIssue(t, src, "enhancements", 1)
	gh.put(is)
	h, sweeps := newWebhookHandler(c, gh)
	js, cons := eventStream(t, 5)

	before := testutil.ToFloat64(webhookEvents.WithLabelValues("issues", string(OutcomeSynced)))
	ev := issueEvent(is, "opened")
	ev.ReceivedAt = time.Now()
	publish(t, js, ev)
	publish(t, js, &ghwebhook.Event{Delivery: "repo", Name: "repository", Action: "privatized", Kind: ghwebhook.KindRepository, Org: is.Org, Repo: is.Repo})
	runConsumer(t, &Consumer{Handler: h}, cons)

	name := v1.PostName(is.Org, is.Repo, is.Number)
	eventually(t, "the post is created", func() error {
		var p v1.Post
		return c.Get(context.Background(), types.NamespacedName{Name: name}, &p)
	})
	eventually(t, "the repository change asks for a sweep", func() error {
		if got := sweeps.got(); !slices.Equal(got, []string{src.Name}) {
			return fmt.Errorf("sweeps %v", got)
		}
		return nil
	})
	if got := testutil.ToFloat64(webhookEvents.WithLabelValues("issues", string(OutcomeSynced))) - before; got != 1 {
		t.Errorf("synced events = %v", got)
	}
	if got := getSource(t, c, src.Name); got.Status.LastWebhookAt == nil {
		t.Error("lastWebhookAt not set")
	}
}

// TestConsumerKeepsWaitingEventsInProgress queues events behind a slow
// handler for longer than AckWait: they are kept in progress, so none is
// redelivered and handled twice.
func TestConsumerKeepsWaitingEventsInProgress(t *testing.T) {
	_, js := natstest.JetStream(t)
	ctx := context.Background()
	if _, err := js.CreateStream(ctx, ghwebhook.StreamConfig(ghwebhook.DefaultStream, ghwebhook.DefaultSubjectPrefix)); err != nil {
		t.Fatal(err)
	}
	cons, err := js.CreateConsumer(ctx, ghwebhook.DefaultStream, jetstream.ConsumerConfig{
		Durable:       DefaultConsumer,
		AckPolicy:     jetstream.AckExplicitPolicy,
		AckWait:       time.Second,
		MaxDeliver:    5,
		MaxAckPending: 256,
	})
	if err != nil {
		t.Fatal(err)
	}
	var deliveries []string
	for i := range 5 {
		d := fmt.Sprintf("slow-%d", i)
		deliveries = append(deliveries, d)
		publish(t, js, itemEvent("enhancements", 1, d))
	}
	rec := newRecorder()
	// Each event takes most of AckWait, and the last waits for the other
	// four: about three AckWaits.
	rec.delay = 700 * time.Millisecond
	runConsumer(t, &Consumer{Handler: rec, Workers: 1}, cons)
	eventually(t, "the events are handled", func() error {
		if n := rec.count(); n != len(deliveries) {
			return fmt.Errorf("%d handled", n)
		}
		return nil
	})
	time.Sleep(1500 * time.Millisecond)
	rec.mu.Lock()
	defer rec.mu.Unlock()
	for _, d := range deliveries {
		if rec.calls[d] != 1 {
			t.Errorf("%s handled %d times", d, rec.calls[d])
		}
	}
	subj := itemEvent("enhancements", 1, "").Subject(ghwebhook.DefaultSubjectPrefix)
	if !slices.Equal(rec.handled[subj], deliveries) {
		t.Errorf("handled %v, want %v", rec.handled[subj], deliveries)
	}
	info, err := cons.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if info.NumRedelivered != 0 || info.NumAckPending != 0 {
		t.Errorf("%d redelivered, %d awaiting ack; want none", info.NumRedelivered, info.NumAckPending)
	}
}

// TestConsumerFindsARecreatedConsumer deletes and recreates the durable
// consumer, as NACK may: Start finds it again rather than stopping.
func TestConsumerFindsARecreatedConsumer(t *testing.T) {
	js, _ := eventStream(t, 5)
	ctx, cancel := context.WithCancel(context.Background())
	rec := newRecorder()
	done := make(chan error, 1)
	go func() { done <- (&Consumer{JS: js, Handler: rec, BindRetry: 50 * time.Millisecond}).Start(ctx) }()
	publish(t, js, itemEvent("enhancements", 1, "before"))
	eventually(t, "the first event is handled and acked", func() error {
		if rec.count() != 1 {
			return errors.New("not yet")
		}
		return allAcked(ctx, js)
	})

	if err := js.DeleteConsumer(ctx, ghwebhook.DefaultStream, DefaultConsumer); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if _, err := js.CreateConsumer(ctx, ghwebhook.DefaultStream, jetstream.ConsumerConfig{
		Durable: DefaultConsumer, AckPolicy: jetstream.AckExplicitPolicy,
	}); err != nil {
		t.Fatal(err)
	}
	publish(t, js, itemEvent("enhancements", 2, "after"))
	eventually(t, "the event after the consumer was recreated is handled", func() error {
		if rec.count() != 2 {
			return errors.New("not yet")
		}
		return nil
	})
	select {
	case err := <-done:
		t.Fatalf("Start returned before ctx ended: %v", err)
	default:
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Start: %v", err)
	}
}

// allAcked reports whether every event in the stream has been acked, which
// removes it from the work queue. The recorder counts an event before its
// ack reaches the server: a consumer deleted in between leaves the event in
// the stream, and the recreated consumer delivers it again.
func allAcked(ctx context.Context, js jetstream.JetStream) error {
	s, err := js.Stream(ctx, ghwebhook.DefaultStream)
	if err != nil {
		return err
	}
	info, err := s.Info(ctx)
	if err != nil {
		return err
	}
	if info.State.Msgs != 0 {
		return fmt.Errorf("%d events not acked", info.State.Msgs)
	}
	return nil
}

// consumerGoroutines counts the goroutines running in Consumer.Run or a
// function it started.
func consumerGoroutines() int {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	count := 0
	for g := range strings.SplitSeq(string(buf), "\n\n") {
		if strings.Contains(g, "githubsync.(*Consumer).Run") {
			count++
		}
	}
	return count
}

// TestConsumerRebindsWithoutLeaking recreates the durable consumer again
// and again under one Start: each rebind's Run leaves nothing running
// behind it.
func TestConsumerRebindsWithoutLeaking(t *testing.T) {
	js, _ := eventStream(t, 5)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rec := newRecorder()
	done := make(chan error, 1)
	go func() { done <- (&Consumer{JS: js, Handler: rec, BindRetry: 20 * time.Millisecond}).Start(ctx) }()
	// handled waits for n events to be handled and acked: see allAcked.
	handled := func(n int) {
		t.Helper()
		eventually(t, fmt.Sprintf("%d events handled and acked", n), func() error {
			if got := rec.count(); got != n {
				return fmt.Errorf("%d handled", got)
			}
			return allAcked(ctx, js)
		})
	}
	publish(t, js, itemEvent("enhancements", 1, "bind-0"))
	handled(1)
	base := consumerGoroutines()
	for i := 1; i <= 5; i++ {
		if err := js.DeleteConsumer(ctx, ghwebhook.DefaultStream, DefaultConsumer); err != nil {
			t.Fatal(err)
		}
		if _, err := js.CreateConsumer(ctx, ghwebhook.DefaultStream, jetstream.ConsumerConfig{
			Durable: DefaultConsumer, AckPolicy: jetstream.AckExplicitPolicy,
		}); err != nil {
			t.Fatal(err)
		}
		publish(t, js, itemEvent("enhancements", int32(i+1), fmt.Sprintf("bind-%d", i)))
		handled(i + 1)
	}
	eventually(t, "only the current Run's goroutines are left", func() error {
		if n := consumerGoroutines(); n != base {
			return fmt.Errorf("%d goroutines in Consumer.Run after 5 rebinds, %d after the first bind", n, base)
		}
		return nil
	})
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Start: %v", err)
	}
	eventually(t, "nothing is left after Start returns", func() error {
		if n := consumerGoroutines(); n != 0 {
			return fmt.Errorf("%d goroutines in Consumer.Run", n)
		}
		return nil
	})
}
