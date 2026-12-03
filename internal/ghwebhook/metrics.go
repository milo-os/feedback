package ghwebhook

import (
	"slices"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// Result is what became of a delivery, the result label of
// feedback_webhook_deliveries_total.
type Result string

const (
	// ResultQueued means the event was published (202).
	ResultQueued Result = "queued"
	// ResultDuplicate means the stream already had this delivery: GitHub
	// sent it again (200).
	ResultDuplicate Result = "duplicate"
	// ResultPing is GitHub's ping when the webhook is set up (200).
	ResultPing Result = "ping"
	// ResultUnsupported is an event feedback-sync has no use for (200).
	ResultUnsupported Result = "unsupported"
	// ResultUnknownInstallation is a delivery from an installation no
	// FeedbackSource names (200).
	ResultUnknownInstallation Result = "unknown_installation"
	// ResultPrivate is an event in a repository that isn't public (200).
	ResultPrivate Result = "private_repository"
	// ResultRejected means the signature didn't match (401).
	ResultRejected Result = "rejected_signature"
	// ResultInvalid is a malformed request (400, 405 or 413).
	ResultInvalid Result = "invalid"
	// ResultFailed means the event couldn't be checked or queued (5xx).
	// GitHub doesn't retry; the next sweep catches up.
	ResultFailed Result = "failed"
)

var results = []Result{
	ResultQueued, ResultDuplicate, ResultPing, ResultUnsupported, ResultUnknownInstallation,
	ResultPrivate, ResultRejected, ResultInvalid, ResultFailed,
}

// otherEvent is the event label of events not in Events, so a flood of
// made-up names can't grow the label set.
const otherEvent = "other"

// Metrics records what feedback-webhook does. A nil *Metrics records
// nothing.
type Metrics struct {
	deliveries *prometheus.CounterVec
	duration   prometheus.Histogram
	publish    *prometheus.HistogramVec
}

// NewMetrics registers the service's metrics with reg.
func NewMetrics(reg prometheus.Registerer) *Metrics {
	m := &Metrics{
		deliveries: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "feedback_webhook_deliveries_total",
			Help: "GitHub webhook deliveries, by event (\"other\" for events feedback-sync doesn't use) and result: queued, duplicate, ping, unsupported, unknown_installation, private_repository, rejected_signature, invalid or failed.",
		}, []string{"event", "result"}),
		duration: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "feedback_webhook_request_duration_seconds",
			Help:    "Time to answer a webhook delivery. GitHub gives up after 10 seconds.",
			Buckets: []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10},
		}),
		publish: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "feedback_webhook_publish_duration_seconds",
			Help:    "Time to publish an event to JetStream and get its ack, by outcome (ok or error).",
			Buckets: []float64{0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5},
		}, []string{"outcome"}),
	}
	reg.MustRegister(m.deliveries, m.duration, m.publish)
	// Start every series at zero, so rates and alerts see the first event.
	for _, e := range append(slices.Clone(Events), "ping", otherEvent) {
		for _, r := range results {
			m.deliveries.WithLabelValues(e, string(r))
		}
	}
	m.publish.WithLabelValues("ok")
	m.publish.WithLabelValues("error")
	return m
}

func eventLabel(name string) string {
	if name == "ping" || slices.Contains(Events, name) {
		return name
	}
	return otherEvent
}

func (m *Metrics) observe(name string, r Result, took time.Duration) {
	if m == nil {
		return
	}
	m.deliveries.WithLabelValues(eventLabel(name), string(r)).Inc()
	m.duration.Observe(took.Seconds())
}

func (m *Metrics) observePublish(took time.Duration, err error) {
	if m == nil {
		return
	}
	outcome := "ok"
	if err != nil {
		outcome = "error"
	}
	m.publish.WithLabelValues(outcome).Observe(took.Seconds())
}
