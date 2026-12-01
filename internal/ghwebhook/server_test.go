package ghwebhook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/yaml"

	"go.miloapis.com/feedback/internal/natstest"
	v1 "go.miloapis.com/feedback/pkg/apis/feedback/v1alpha1"
)

var secret = []byte("It's a Secret to Everybody")

type installations map[int64]bool

func (i installations) Known(_ context.Context, id int64) (bool, error) {
	if i == nil {
		return false, errors.New("cache not ready")
	}
	return i[id], nil
}

type published struct{ subject, id, data string }

// memPublisher keeps what was published and drops repeated IDs, as the
// stream's duplicate window does.
type memPublisher struct {
	mu   sync.Mutex
	msgs []published
	err  error
}

func (p *memPublisher) Publish(_ context.Context, subject, id string, data []byte) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return false, p.err
	}
	for _, m := range p.msgs {
		if m.id == id {
			return true, nil
		}
	}
	p.msgs = append(p.msgs, published{subject, id, string(data)})
	return false, nil
}

func issueBody(installationID int64, owner, name string, number int, private bool) string {
	return fmt.Sprintf(`{"action": "edited", "issue": {"number": %d}, "repository": %s, "installation": {"id": %d}}`,
		number, repo(owner, name, private), installationID)
}

type delivery struct {
	event, id, body string
	// signature overrides the right one; "-" sends none.
	signature string
	method    string
}

func send(t *testing.T, h http.Handler, d delivery) (*httptest.ResponseRecorder, reply) {
	t.Helper()
	method := d.method
	if method == "" {
		method = http.MethodPost
	}
	r := httptest.NewRequest(method, "/webhook", strings.NewReader(d.body))
	if d.event != "" {
		r.Header.Set("X-GitHub-Event", d.event)
	}
	if d.id != "" {
		r.Header.Set("X-GitHub-Delivery", d.id)
	}
	switch d.signature {
	case "":
		r.Header.Set("X-Hub-Signature-256", Sign(secret, []byte(d.body)))
	case "-":
	default:
		r.Header.Set("X-Hub-Signature-256", d.signature)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	var rep reply
	_ = json.Unmarshal(w.Body.Bytes(), &rep)
	return w, rep
}

// uid is a delivery ID, a UUID as GitHub sends, for test delivery n.
func uid(n int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", n) }

func newServer(t *testing.T, p Publisher, inst Installations) (*Server, *prometheus.Registry) {
	reg := prometheus.NewRegistry()
	return &Server{
		Secret:        secret,
		Installations: inst,
		Publisher:     p,
		Metrics:       NewMetrics(reg),
		Now:           func() time.Time { return time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC) },
	}, reg
}

func delivered(t *testing.T, s *Server, event string, r Result) float64 {
	t.Helper()
	return testutil.ToFloat64(s.Metrics.deliveries.WithLabelValues(event, string(r)))
}

func TestSignatures(t *testing.T) {
	p := &memPublisher{}
	s, _ := newServer(t, p, installations{185055315: true})
	h := s.Handler()
	body := issueBody(185055315, "datum-cloud", "enhancements", 1, false)
	for name, sig := range map[string]string{
		"missing":             "-",
		"wrong secret":        Sign([]byte("not it"), []byte(body)),
		"another body":        Sign(secret, []byte(body+" ")),
		"sha1 only":           "sha1=" + strings.TrimPrefix(Sign(secret, []byte(body)), "sha256="),
		"not hex":             "sha256=zz",
		"truncated":           Sign(secret, []byte(body))[:20],
		"empty sha256":        "sha256=",
		"upper-case prefix":   strings.Replace(Sign(secret, []byte(body)), "sha256", "SHA256", 1),
		"signature of empty":  Sign(secret, nil),
		"extra bytes in hash": Sign(secret, []byte(body)) + "00",
	} {
		t.Run(name, func(t *testing.T) {
			w, rep := send(t, h, delivery{event: "issues", id: uid(1), body: body, signature: sig})
			if w.Code != http.StatusUnauthorized || rep.Result != ResultRejected {
				t.Errorf("got %d %+v, want 401 rejected", w.Code, rep)
			}
		})
	}
	if len(p.msgs) != 0 {
		t.Errorf("published %d events from unsigned deliveries", len(p.msgs))
	}
	if got := delivered(t, s, "issues", ResultRejected); got != 10 {
		t.Errorf("rejected count = %v, want 10", got)
	}
	// Invalid signatures are rejected before the payload is looked at, so
	// even a garbled one is a rejection, not a bad request.
	if w, _ := send(t, h, delivery{event: "issues", id: uid(1), body: "garbage", signature: "sha256=00"}); w.Code != http.StatusUnauthorized {
		t.Errorf("garbage with a bad signature: %d, want 401", w.Code)
	}

	w, rep := send(t, h, delivery{event: "issues", id: uid(1), body: body})
	if w.Code != http.StatusAccepted || rep.Result != ResultQueued {
		t.Fatalf("signed delivery: %d %+v", w.Code, rep)
	}

	// No secret configured accepts nothing, not everything.
	s.Secret = nil
	if w, _ := send(t, s.Handler(), delivery{event: "issues", id: uid(2), body: body, signature: Sign(nil, []byte(body))}); w.Code != http.StatusUnauthorized {
		t.Errorf("empty secret: %d, want 401", w.Code)
	}
}

func TestDrops(t *testing.T) {
	p := &memPublisher{}
	s, _ := newServer(t, p, installations{185055315: true, 185055366: true})
	h := s.Handler()
	tests := []struct {
		name   string
		d      delivery
		code   int
		result Result
	}{
		{"unknown installation", delivery{event: "issues", body: issueBody(4242, "someone-else", "repo", 1, false)}, http.StatusOK, ResultUnknownInstallation},
		{"no installation", delivery{event: "issues", body: `{"action": "opened", "issue": {"number": 1}, "repository": ` + repo("datum-cloud", "x", false) + `}`}, http.StatusOK, ResultUnknownInstallation},
		{"private repository", delivery{event: "issues", body: issueBody(185055366, "milo-os", "private", 1, true)}, http.StatusOK, ResultPrivate},
		{"unknown installation, private repository", delivery{event: "issues", body: issueBody(4242, "someone-else", "private", 1, true)}, http.StatusOK, ResultUnknownInstallation},
		{"unsubscribed event", delivery{event: "push", body: `{"installation": {"id": 185055315}}`}, http.StatusOK, ResultUnsupported},
		{"ping", delivery{event: "ping", body: `{"zen": "Keep it logically awesome.", "hook_id": 1}`}, http.StatusOK, ResultPing},
		{"malformed", delivery{event: "issues", body: `{"issue": "nope"}`}, http.StatusBadRequest, ResultInvalid},
		{"no event header", delivery{body: issueBody(185055315, "datum-cloud", "x", 1, false)}, http.StatusBadRequest, ResultInvalid},
		{"GET", delivery{event: "issues", method: http.MethodGet}, http.StatusMethodNotAllowed, ResultInvalid},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.d.id = uid(i)
			w, rep := send(t, h, tt.d)
			if w.Code != tt.code || rep.Result != tt.result {
				t.Errorf("got %d %+v, want %d %s", w.Code, rep, tt.code, tt.result)
			}
		})
	}
	if len(p.msgs) != 0 {
		t.Errorf("published %v", p.msgs)
	}
	if got := delivered(t, s, "issues", ResultUnknownInstallation); got != 3 {
		t.Errorf("unknown installation count = %v, want 3", got)
	}
	if got := delivered(t, s, "other", ResultUnsupported); got != 1 {
		t.Errorf("push should count as other: %v", got)
	}

	// Until FeedbackSources are read, deliveries fail rather than being
	// dropped as unknown.
	s.Installations = installations(nil)
	w, rep := send(t, h, delivery{event: "issues", id: uid(100), body: issueBody(185055315, "datum-cloud", "x", 1, false)})
	if w.Code != http.StatusServiceUnavailable || rep.Result != ResultFailed {
		t.Errorf("before the cache syncs: %d %+v", w.Code, rep)
	}
}

func TestTooLarge(t *testing.T) {
	s, _ := newServer(t, &memPublisher{}, installations{185055315: true})
	body := `{"pad": "` + strings.Repeat("x", MaxBody) + `"}`
	w, rep := send(t, s.Handler(), delivery{event: "issues", id: uid(1), body: body})
	if w.Code != http.StatusRequestEntityTooLarge || rep.Result != ResultInvalid {
		t.Errorf("got %d %+v", w.Code, rep)
	}

	// The largest delivery the app gets: an edited comment carries three
	// bodies of 65,536 characters, here all JSON-escaped control characters.
	text := strings.Repeat(`\u0001`, 65536)
	big := `{"action": "edited", "issue": {"number": 1, "body": "` + text + `"}, "comment": {"body": "` + text +
		`"}, "changes": {"body": {"from": "` + text + `"}}, "repository": ` + repo("datum-cloud", "x", false) +
		`, "installation": {"id": 185055315}}`
	if w, rep := send(t, s.Handler(), delivery{event: "issue_comment", id: uid(2), body: big}); w.Code != http.StatusAccepted {
		t.Errorf("a %d byte comment edit: got %d %+v, want 202", len(big), w.Code, rep)
	}
}

// countingReader counts the bytes read from it.
type countingReader struct {
	r io.Reader
	n int
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += n
	return n, err
}

// TestUnsignedPayloadsArentRead sends deliveries without a well-formed
// signature: they are refused before their payloads are read.
func TestUnsignedPayloadsArentRead(t *testing.T) {
	s, _ := newServer(t, &memPublisher{}, installations{185055315: true})
	h := s.Handler()
	for name, sig := range map[string]string{
		"missing":   "",
		"sha1":      "sha1=" + strings.Repeat("0", 40),
		"short":     "sha256=" + strings.Repeat("0", 62),
		"not hex":   "sha256=" + strings.Repeat("z", 64),
		"long":      "sha256=" + strings.Repeat("0", 66),
		"no prefix": strings.Repeat("0", 64),
	} {
		t.Run(name, func(t *testing.T) {
			body := &countingReader{r: strings.NewReader(strings.Repeat("x", 1<<20))}
			r := httptest.NewRequest(http.MethodPost, "/webhook", body)
			r.Header.Set("X-GitHub-Event", "issues")
			r.Header.Set("X-GitHub-Delivery", uid(1))
			if sig != "" {
				r.Header.Set("X-Hub-Signature-256", sig)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != http.StatusUnauthorized {
				t.Errorf("got %d, want 401", w.Code)
			}
			if body.n != 0 {
				t.Errorf("read %d bytes of the payload", body.n)
			}
		})
	}

	// A declared length over the limit isn't read either.
	body := &countingReader{r: strings.NewReader("{}")}
	r := httptest.NewRequest(http.MethodPost, "/webhook", body)
	r.ContentLength = MaxBody + 1
	r.Header.Set("X-GitHub-Event", "issues")
	r.Header.Set("X-GitHub-Delivery", uid(1))
	r.Header.Set("X-Hub-Signature-256", Sign(secret, []byte("{}")))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusRequestEntityTooLarge || body.n != 0 {
		t.Errorf("declared too large: got %d after reading %d bytes", w.Code, body.n)
	}
}

// TestDeliveryIDs requires X-GitHub-Delivery to be a UUID: the signature
// doesn't cover it.
func TestDeliveryIDs(t *testing.T) {
	p := &memPublisher{}
	s, _ := newServer(t, p, installations{185055315: true})
	h := s.Handler()
	body := issueBody(185055315, "datum-cloud", "enhancements", 1, false)
	for _, id := range []string{
		"d-1",
		strings.Repeat("a", 5000),
		uid(1) + "0",
		"{" + uid(1)[1:] + "}",
		"00000000000040008000000000000001",
		"0000000g-0000-4000-8000-000000000001",
		"00000000-0000-4000-8000_000000000001",
	} {
		if w, rep := send(t, h, delivery{event: "issues", id: id, body: body}); w.Code != http.StatusBadRequest || rep.Result != ResultInvalid {
			t.Errorf("X-GitHub-Delivery %.40q: got %d %+v, want 400 invalid", id, w.Code, rep)
		}
	}
	if len(p.msgs) != 0 {
		t.Errorf("published %v", p.msgs)
	}
	for i, id := range []string{"72d3162e-cc78-11e3-81ab-4c9367dc0958", "72D3162E-CC78-11E3-81AB-4C9367DC0958"} {
		b := issueBody(185055315, "datum-cloud", "enhancements", 10+i, false)
		if w, rep := send(t, h, delivery{event: "issues", id: id, body: b}); w.Code != http.StatusAccepted {
			t.Errorf("X-GitHub-Delivery %s: got %d %+v, want 202", id, w.Code, rep)
		}
	}
}

func TestPublishFailureIsAnError(t *testing.T) {
	p := &memPublisher{err: errors.New("nats: no responders available for request")}
	s, _ := newServer(t, p, installations{185055315: true})
	w, rep := send(t, s.Handler(), delivery{event: "issues", id: uid(1), body: issueBody(185055315, "datum-cloud", "x", 1, false)})
	if w.Code != http.StatusServiceUnavailable || rep.Result != ResultFailed {
		t.Errorf("got %d %+v, want 503 failed", w.Code, rep)
	}
	if got := delivered(t, s, "issues", ResultFailed); got != 1 {
		t.Errorf("failed count = %v, want 1", got)
	}
}

func TestEventCarriesOnlyTheItem(t *testing.T) {
	p := &memPublisher{}
	s, _ := newServer(t, p, installations{185055315: true})
	body := `{"action": "edited", "issue": {"number": 912, "title": "Secret plans", "body": "Don't tell", "user": {"login": "someone"}},
		"repository": ` + repo("datum-cloud", "enhancements", false) + `, "installation": {"id": 185055315}, "sender": {"login": "someone"}}`
	if w, _ := send(t, s.Handler(), delivery{event: "issues", id: uid(912), body: body}); w.Code != http.StatusAccepted {
		t.Fatalf("got %d", w.Code)
	}
	if len(p.msgs) != 1 {
		t.Fatalf("published %d", len(p.msgs))
	}
	m := p.msgs[0]
	for _, leak := range []string{"Secret plans", "Don't tell", "someone"} {
		if strings.Contains(m.data, leak) {
			t.Errorf("event carries %q: %s", leak, m.data)
		}
	}
	var ev Event
	if err := json.Unmarshal([]byte(m.data), &ev); err != nil {
		t.Fatal(err)
	}
	want := Event{
		Delivery: uid(912), Name: "issues", Action: "edited", InstallationID: 185055315, Kind: KindIssue,
		Org: "datum-cloud", Repo: "enhancements", Number: 912, ReceivedAt: time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC),
	}
	if ev != want || m.id != uid(912) || m.subject != "feedback.github.issue.datum-cloud.enhancements.912" {
		t.Errorf("published %+v on %s with id %s", ev, m.subject, m.id)
	}
}

// TestJetStream publishes through a real JetStream: redeliveries of one
// delivery are stored once, and one item's events are stored on its
// subject in the order they came.
func TestJetStream(t *testing.T) {
	_, js := natstest.JetStream(t)
	ctx := context.Background()
	if _, err := js.CreateStream(ctx, StreamConfig(DefaultStream, DefaultSubjectPrefix)); err != nil {
		t.Fatal(err)
	}
	s, _ := newServer(t, JetStream{JS: js}, installations{185055315: true, 185055366: true})
	h := s.Handler()

	ids := map[string]string{"a": uid(1), "b": uid(2), "c": uid(3), "d": uid(4)}
	sendOK := func(id, body string, want int) {
		t.Helper()
		if w, rep := send(t, h, delivery{event: "issues", id: ids[id], body: body}); w.Code != want {
			t.Fatalf("%s: got %d %+v, want %d", id, w.Code, rep, want)
		}
	}
	first := issueBody(185055315, "datum-cloud", "enhancements", 912, false)
	sendOK("a", first, http.StatusAccepted)
	sendOK("b", issueBody(185055366, "milo-os", "milo", 1, false), http.StatusAccepted)
	sendOK("c", strings.Replace(first, `"edited"`, `"labeled"`, 1), http.StatusAccepted)
	// GitHub redelivers "a".
	w, rep := send(t, h, delivery{event: "issues", id: ids["a"], body: first})
	if w.Code != http.StatusOK || rep.Result != ResultDuplicate {
		t.Fatalf("redelivery: %d %+v, want 200 duplicate", w.Code, rep)
	}
	sendOK("d", strings.Replace(first, `"edited"`, `"closed"`, 1), http.StatusAccepted)

	stream, err := js.Stream(ctx, DefaultStream)
	if err != nil {
		t.Fatal(err)
	}
	info, err := stream.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if info.State.Msgs != 4 {
		t.Errorf("stream has %d messages, want 4", info.State.Msgs)
	}
	cons, err := stream.CreateConsumer(ctx, jetstream.ConsumerConfig{
		Durable: "test", AckPolicy: jetstream.AckExplicitPolicy, FilterSubject: "feedback.github.issue.datum-cloud.enhancements.912",
	})
	if err != nil {
		t.Fatal(err)
	}
	var actions []string
	for range 3 {
		msg, err := cons.Next(jetstream.FetchMaxWait(5 * time.Second))
		if err != nil {
			t.Fatal(err)
		}
		var ev Event
		if err := json.Unmarshal(msg.Data(), &ev); err != nil {
			t.Fatal(err)
		}
		actions = append(actions, ev.Delivery+":"+ev.Action)
	}
	if got, want := strings.Join(actions, ","), ids["a"]+":edited,"+ids["c"]+":labeled,"+ids["d"]+":closed"; got != want {
		t.Errorf("events for the item = %s", got)
	}
	if got := delivered(t, s, "issues", ResultDuplicate); got != 1 {
		t.Errorf("duplicate count = %v", got)
	}
}

func TestSourceInstallations(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := v1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	now := metav1.Now()
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&v1.FeedbackSource{ObjectMeta: metav1.ObjectMeta{Name: "datum-cloud"}, Spec: v1.FeedbackSourceSpec{GitHub: v1.GitHubSource{Org: "datum-cloud", InstallationID: 185055315}}},
		&v1.FeedbackSource{ObjectMeta: metav1.ObjectMeta{Name: "gone", DeletionTimestamp: &now, Finalizers: []string{"x"}}, Spec: v1.FeedbackSourceSpec{GitHub: v1.GitHubSource{Org: "gone", InstallationID: 7}}},
	).Build()
	inst := SourceInstallations{Reader: c}
	for id, want := range map[int64]bool{185055315: true, 185055366: false, 7: false, 0: false} {
		if got, err := inst.Known(context.Background(), id); err != nil || got != want {
			t.Errorf("Known(%d) = %v, %v; want %v", id, got, err, want)
		}
	}
}

// TestStreamManifest keeps StreamConfig, which the tests use, in step with
// the stream config/nats-streams declares.
func TestStreamManifest(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "config", "nats-streams", "stream.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		Spec struct {
			Name            string   `json:"name"`
			Subjects        []string `json:"subjects"`
			Retention       string   `json:"retention"`
			Storage         string   `json:"storage"`
			MaxAge          string   `json:"maxAge"`
			DuplicateWindow string   `json:"duplicateWindow"`
			MaxMsgSize      int32    `json:"maxMsgSize"`
			Discard         string   `json:"discard"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	want := StreamConfig(DefaultStream, DefaultSubjectPrefix)
	age, _ := time.ParseDuration(m.Spec.MaxAge)
	dup, _ := time.ParseDuration(m.Spec.DuplicateWindow)
	if m.Spec.Name != want.Name || len(m.Spec.Subjects) != 1 || m.Spec.Subjects[0] != want.Subjects[0] ||
		m.Spec.Retention != "workqueue" || m.Spec.Storage != "file" || age != want.MaxAge || dup != want.Duplicates ||
		m.Spec.MaxMsgSize != want.MaxMsgSize || m.Spec.Discard != "old" {
		t.Errorf("config/nats-streams/stream.yaml = %+v, want %+v", m.Spec, want)
	}
}
