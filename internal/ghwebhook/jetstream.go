package ghwebhook

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "go.miloapis.com/feedback/pkg/apis/feedback/v1alpha1"
)

// JetStream publishes events to a JetStream stream, with the delivery GUID
// as the message ID so the stream drops redeliveries inside its duplicate
// window.
type JetStream struct {
	JS jetstream.JetStream
	// Stream is the stream that must store the events. Defaults to
	// DefaultStream.
	Stream string
}

// Publish implements Publisher.
func (j JetStream) Publish(ctx context.Context, subject, id string, data []byte) (bool, error) {
	stream := j.Stream
	if stream == "" {
		stream = DefaultStream
	}
	ack, err := j.JS.Publish(ctx, subject, data, jetstream.WithMsgID(id), jetstream.WithExpectStream(stream))
	if err != nil {
		return false, err
	}
	return ack.Duplicate, nil
}

// NATSOptions say how to reach NATS.
type NATSOptions struct {
	URL string
	// CAFile, CertFile and KeyFile are for mutual TLS. Empty skips each.
	CAFile, CertFile, KeyFile string
	// Name is the connection's name, shown in NATS monitoring.
	Name string
}

// Connect connects to NATS, retrying forever, from the start too: the
// connection may not be up yet when it returns.
func Connect(o NATSOptions) (*nats.Conn, error) {
	if o.URL == "" {
		return nil, errors.New("no NATS URL")
	}
	opts := []nats.Option{
		nats.Name(o.Name),
		// Keep trying when NATS is down at startup too; readiness waits for it.
		nats.RetryOnFailedConnect(true),
		nats.MaxReconnects(-1),
		nats.ReconnectWait(2 * time.Second),
		nats.Timeout(10 * time.Second),
	}
	if o.CAFile != "" {
		opts = append(opts, nats.RootCAs(o.CAFile))
	}
	if o.CertFile != "" || o.KeyFile != "" {
		opts = append(opts, nats.ClientCert(o.CertFile, o.KeyFile))
	}
	nc, err := nats.Connect(o.URL, opts...)
	if err != nil {
		return nil, fmt.Errorf("connecting to NATS at %s: %w", o.URL, err)
	}
	return nc, nil
}

// SourceInstallations knows the installations FeedbackSources name, reading
// them from Reader, usually an informer cache.
type SourceInstallations struct {
	Reader client.Reader
}

// Known implements Installations.
func (s SourceInstallations) Known(ctx context.Context, id int64) (bool, error) {
	if id == 0 {
		return false, nil
	}
	var list v1.FeedbackSourceList
	if err := s.Reader.List(ctx, &list); err != nil {
		return false, fmt.Errorf("listing FeedbackSources: %w", err)
	}
	for i := range list.Items {
		if list.Items[i].Spec.GitHub.InstallationID == id && list.Items[i].DeletionTimestamp == nil {
			return true, nil
		}
	}
	return false, nil
}

// DuplicateWindow is how long the stream remembers delivery GUIDs, so a
// redelivery inside it is dropped. Past it, a redelivery is queued again,
// which does no harm: feedback-sync re-reads the item.
const DuplicateWindow = time.Hour

// StreamConfig is the stream feedback-webhook publishes to, as
// config/nats-streams declares it for NACK. Tests use it; deployments use
// the manifest.
func StreamConfig(name, prefix string) jetstream.StreamConfig {
	return jetstream.StreamConfig{
		Name:     name,
		Subjects: []string{prefix + ".>"},
		// Each event is consumed once, by feedback-sync, and gone when acked.
		Retention:  jetstream.WorkQueuePolicy,
		Storage:    jetstream.FileStorage,
		MaxAge:     24 * time.Hour,
		Duplicates: DuplicateWindow,
		MaxMsgSize: 4096,
		Discard:    jetstream.DiscardOld,
	}
}
