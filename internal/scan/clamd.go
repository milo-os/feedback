// Package scan checks uploaded files for malware before they are stored.
package scan

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"
)

// Verdict is what a scanner made of a file.
type Verdict struct {
	// Infected is set when the scanner recognised the file as malware.
	Infected bool
	// Signature names what it recognised, e.g. "Win.Test.EICAR_HDB-1".
	Signature string
}

// Scanner scans a file. An error means the file wasn't scanned, which says
// nothing about it: callers must not treat it as clean.
type Scanner interface {
	Scan(ctx context.Context, data []byte) (Verdict, error)
}

// Clamd scans with a ClamAV daemon. The file is streamed to it, so clamd
// needs no access to the bucket or the service's disk, and nothing leaves the
// pod when clamd runs beside the service.
type Clamd struct {
	network, address string
	// Timeout bounds one scan, connecting included.
	Timeout time.Duration
}

// DefaultTimeout is how long one scan may take. clamd scans a 10 MiB file in
// well under a second once its signatures are loaded.
const DefaultTimeout = 30 * time.Second

// chunkSize is how much of the file goes in one INSTREAM chunk.
const chunkSize = 64 << 10

// NewClamd returns a scanner for the clamd at address: tcp://HOST:PORT or
// unix:///PATH/TO/clamd.sock.
func NewClamd(address string) (*Clamd, error) {
	u, err := url.Parse(address)
	if err != nil {
		return nil, fmt.Errorf("clamd address %q: %w", address, err)
	}
	switch {
	case u.Scheme == "tcp" && u.Host != "":
		return &Clamd{network: "tcp", address: u.Host, Timeout: DefaultTimeout}, nil
	case u.Scheme == "unix" && u.Path != "":
		return &Clamd{network: "unix", address: u.Path, Timeout: DefaultTimeout}, nil
	}
	return nil, fmt.Errorf("clamd address %q: want tcp://HOST:PORT or unix:///PATH", address)
}

// Scan streams data to clamd with INSTREAM and reads its verdict.
func (c *Clamd) Scan(ctx context.Context, data []byte) (Verdict, error) {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, c.network, c.address)
	if err != nil {
		return Verdict{}, fmt.Errorf("connecting to clamd: %w", err)
	}
	defer func() { _ = conn.Close() }()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	// Closing the connection is what stops a blocked read or write when ctx
	// is cancelled before the deadline.
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	// The z prefix makes commands and replies end with a NUL, so a reply
	// can't be confused with a line of anything else.
	w := bufio.NewWriterSize(conn, chunkSize+4)
	if _, err := w.WriteString("zINSTREAM\x00"); err != nil {
		return Verdict{}, fmt.Errorf("sending to clamd: %w", err)
	}
	var size [4]byte
	for len(data) > 0 {
		n := min(len(data), chunkSize)
		binary.BigEndian.PutUint32(size[:], uint32(n))
		if _, err := w.Write(size[:]); err != nil {
			return Verdict{}, fmt.Errorf("sending to clamd: %w", err)
		}
		if _, err := w.Write(data[:n]); err != nil {
			return Verdict{}, fmt.Errorf("sending to clamd: %w", err)
		}
		data = data[n:]
	}
	// A zero-length chunk ends the stream.
	if _, err := w.Write([]byte{0, 0, 0, 0}); err != nil {
		return Verdict{}, fmt.Errorf("sending to clamd: %w", err)
	}
	if err := w.Flush(); err != nil {
		// clamd closes the connection when the stream passes its
		// StreamMaxLength, after replying; the reply says why.
		if v, replyErr := readVerdict(conn); replyErr != nil && !errors.Is(replyErr, errNoReply) {
			return v, replyErr
		}
		return Verdict{}, fmt.Errorf("sending to clamd: %w", err)
	}
	return readVerdict(conn)
}

var errNoReply = errors.New("clamd closed the connection without a verdict")

// readVerdict reads clamd's reply: "stream: OK", "stream: NAME FOUND" or
// something ending in ERROR.
func readVerdict(conn net.Conn) (Verdict, error) {
	reply, err := bufio.NewReader(conn).ReadString(0)
	reply = strings.TrimSpace(strings.TrimRight(reply, "\x00"))
	if reply == "" {
		if err != nil {
			return Verdict{}, fmt.Errorf("%w: %w", errNoReply, err)
		}
		return Verdict{}, errNoReply
	}
	answer := strings.TrimSpace(strings.TrimPrefix(reply, "stream:"))
	switch {
	case answer == "OK":
		return Verdict{}, nil
	case strings.HasSuffix(answer, " FOUND"):
		return Verdict{Infected: true, Signature: strings.TrimSuffix(answer, " FOUND")}, nil
	}
	// Anything else, an ERROR included, means the file wasn't scanned.
	return Verdict{}, fmt.Errorf("clamd: %s", reply)
}
