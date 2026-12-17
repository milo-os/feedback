package mcpserver

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// Results a tool call ends with.
const (
	resultOK = "ok"
	// resultDraft: the first call of a two-step tool, which writes nothing.
	resultDraft = "draft"
	// resultRefused: the caller's input or state, e.g. a post that isn't
	// there, a vote that exists already or a draft that changed.
	resultRefused = "refused"
	// resultError: Milo or search failed, or the request carried no identity.
	resultError = "error"
)

var toolResults = []string{resultOK, resultDraft, resultRefused, resultError}

// Metrics records what feedback-mcp does. A nil *Metrics records nothing.
type Metrics struct {
	calls    *prometheus.CounterVec
	duration *prometheus.HistogramVec
}

// NewMetrics registers the server's metrics with reg.
func NewMetrics(reg prometheus.Registerer) *Metrics {
	m := &Metrics{
		calls: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "feedback_mcp_tool_calls_total",
			Help: "Tool calls, by tool and result: ok, draft (the first call of submit or report, which writes nothing), refused (the caller's input or state) or error (Milo or search failed, or the request carried no identity).",
		}, []string{"tool", "result"}),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "feedback_mcp_tool_call_duration_seconds",
			Help:    "Time to answer a tool call, including its requests to Milo.",
			Buckets: prometheus.ExponentialBuckets(0.025, 2.5, 9),
		}, []string{"tool"}),
	}
	reg.MustRegister(m.calls, m.duration)
	// Start every series at zero, so rates and alerts see the first event.
	for _, tool := range AllTools {
		for _, result := range toolResults {
			m.calls.WithLabelValues(tool, result)
		}
		m.duration.WithLabelValues(tool)
	}
	return m
}

func (m *Metrics) observe(tool, result string, took time.Duration) {
	if m == nil {
		return
	}
	m.calls.WithLabelValues(tool, result).Inc()
	m.duration.WithLabelValues(tool).Observe(took.Seconds())
}
