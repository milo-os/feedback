package scan

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// largestChunk is the biggest INSTREAM chunk any fakeClamd was sent.
var largestChunk atomic.Uint32

// fakeClamd speaks enough of clamd's protocol to check what the client
// sends. reply decides the answer from the bytes it was streamed.
func fakeClamd(t *testing.T, network, address string, reply func(streamed []byte) string) net.Addr {
	t.Helper()
	l, err := net.Listen(network, address)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = conn.Close() }()
				r := bufio.NewReader(conn)
				cmd, err := r.ReadString(0)
				if err != nil || cmd != "zINSTREAM\x00" {
					_, _ = conn.Write([]byte("UNKNOWN COMMAND\x00"))
					return
				}
				var streamed []byte
				for {
					var size [4]byte
					if _, err := io.ReadFull(r, size[:]); err != nil {
						return
					}
					n := binary.BigEndian.Uint32(size[:])
					if n == 0 {
						break
					}
					if n > largestChunk.Load() {
						largestChunk.Store(n)
					}
					chunk := make([]byte, n)
					if _, err := io.ReadFull(r, chunk); err != nil {
						return
					}
					streamed = append(streamed, chunk...)
				}
				if answer := reply(streamed); answer != "" {
					_, _ = conn.Write([]byte(answer + "\x00"))
				}
			}()
		}
	}()
	return l.Addr()
}

func TestClamd(t *testing.T) {
	var (
		mu  sync.Mutex
		got []byte
	)
	addr := fakeClamd(t, "tcp", "127.0.0.1:0", func(streamed []byte) string {
		mu.Lock()
		got = streamed
		mu.Unlock()
		switch {
		case strings.Contains(string(streamed), "EICAR"):
			return "stream: Win.Test.EICAR_HDB-1 FOUND"
		case strings.Contains(string(streamed), "too big"):
			return "INSTREAM size limit exceeded. ERROR"
		case strings.Contains(string(streamed), "silence"):
			return ""
		case strings.Contains(string(streamed), "blank"):
			return " "
		}
		return "stream: OK"
	})
	c, err := NewClamd("tcp://" + addr.String())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	t.Run("a clean file, sent whole across several chunks", func(t *testing.T) {
		data := []byte(strings.Repeat("0123456789", 20_000)) // 200 KB, four chunks
		v, err := c.Scan(ctx, data)
		if err != nil || v.Infected {
			t.Fatalf("Scan = %+v, %v", v, err)
		}
		mu.Lock()
		streamed := got
		mu.Unlock()
		if string(streamed) != string(data) {
			t.Errorf("clamd was streamed %d bytes, want the file's %d unchanged", len(streamed), len(data))
		}
		// In pieces, so a large file isn't one write clamd has to take whole.
		if n := largestChunk.Load(); n == 0 || n > chunkSize {
			t.Errorf("largest chunk was %d bytes, want at most %d", n, chunkSize)
		}
	})

	t.Run("an infected file names what was found", func(t *testing.T) {
		v, err := c.Scan(ctx, []byte("X5O!...EICAR-STANDARD-ANTIVIRUS-TEST-FILE"))
		if err != nil || !v.Infected || v.Signature != "Win.Test.EICAR_HDB-1" {
			t.Fatalf("Scan = %+v, %v", v, err)
		}
	})

	t.Run("an empty file is still scanned", func(t *testing.T) {
		if v, err := c.Scan(ctx, nil); err != nil || v.Infected {
			t.Fatalf("Scan = %+v, %v", v, err)
		}
	})

	t.Run("an error from clamd is not a clean verdict", func(t *testing.T) {
		v, err := c.Scan(ctx, []byte("too big"))
		if err == nil || v.Infected || !strings.Contains(err.Error(), "size limit exceeded") {
			t.Fatalf("Scan = %+v, %v; want clamd's error", v, err)
		}
	})

	t.Run("no reply is not a clean verdict", func(t *testing.T) {
		if v, err := c.Scan(ctx, []byte("silence")); err == nil {
			t.Fatalf("Scan = %+v, nil; want an error", v)
		}
	})

	t.Run("an empty reply is not a clean verdict", func(t *testing.T) {
		if v, err := c.Scan(ctx, []byte("blank")); err == nil {
			t.Fatalf("Scan = %+v, nil; want an error", v)
		}
	})

	t.Run("a clamd that never answers is given up on", func(t *testing.T) {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = l.Close() }()
		slow, _ := NewClamd("tcp://" + l.Addr().String())
		slow.Timeout = 150 * time.Millisecond
		start := time.Now()
		if _, err := slow.Scan(ctx, []byte("hello")); err == nil {
			t.Fatal("Scan = nil; want a timeout")
		}
		if took := time.Since(start); took > 3*time.Second {
			t.Errorf("gave up after %v, want about the timeout", took)
		}
	})

	t.Run("a cancelled request stops the scan", func(t *testing.T) {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = l.Close() }()
		slow, _ := NewClamd("tcp://" + l.Addr().String())
		cctx, cancel := context.WithCancel(ctx)
		time.AfterFunc(100*time.Millisecond, cancel)
		start := time.Now()
		if _, err := slow.Scan(cctx, []byte("hello")); err == nil {
			t.Fatal("Scan = nil; want an error")
		}
		if took := time.Since(start); took > 3*time.Second {
			t.Errorf("stopped after %v, want soon after the cancel", took)
		}
	})

	t.Run("no clamd is an error", func(t *testing.T) {
		gone, _ := NewClamd("tcp://127.0.0.1:1")
		if _, err := gone.Scan(ctx, []byte("hello")); err == nil {
			t.Fatal("Scan = nil; want a connection error")
		}
	})
}

func TestClamdUnixSocket(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "clamd.sock")
	fakeClamd(t, "unix", sock, func([]byte) string { return "stream: OK" })
	c, err := NewClamd("unix://" + sock)
	if err != nil {
		t.Fatal(err)
	}
	if v, err := c.Scan(context.Background(), []byte("hello")); err != nil || v.Infected {
		t.Fatalf("Scan = %+v, %v", v, err)
	}
}

func TestNewClamdAddress(t *testing.T) {
	for _, bad := range []string{"", "127.0.0.1:3310", "http://clamd:3310", "tcp://", "unix://"} {
		if c, err := NewClamd(bad); err == nil {
			t.Errorf("NewClamd(%q) = %+v, want an error", bad, c)
		}
	}
}

// TestRealClamd scans with a real clamd when CLAMD_ADDRESS names one, e.g.
// tcp://127.0.0.1:3310. It is skipped otherwise.
func TestRealClamd(t *testing.T) {
	address := os.Getenv("CLAMD_ADDRESS")
	if address == "" {
		t.Skip("CLAMD_ADDRESS not set")
	}
	c, err := NewClamd(address)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	// The EICAR test file: harmless, and every scanner reports it. Split so
	// this source file isn't one itself.
	eicar := `X5O!P%@AP[4\PZX54(P^)7CC)7}$` + `EICAR-STANDARD-ANTIVIRUS-TEST-FILE!$H+H*`
	if v, err := c.Scan(ctx, []byte(eicar)); err != nil || !v.Infected || !strings.Contains(strings.ToUpper(v.Signature), "EICAR") {
		t.Errorf("EICAR: %+v, %v; want it found", v, err)
	}
	if v, err := c.Scan(ctx, []byte("2026-12-10 gateway web-lb: waiting for certificate\n")); err != nil || v.Infected {
		t.Errorf("a log line: %+v, %v; want clean", v, err)
	}
	// The largest file the service accepts by default.
	big := bytes.Repeat([]byte("feedback "), (10<<20)/9)
	start := time.Now()
	if v, err := c.Scan(ctx, big); err != nil || v.Infected {
		t.Errorf("10 MiB of text: %+v, %v; want clean", v, err)
	}
	t.Logf("scanned %d bytes in %v", len(big), time.Since(start))
	// A small file can unpack to far more than clamd will look through. It
	// must be reported, not passed as clean: clamd.conf sets AlertExceedsMax
	// and keeps MaxFileSize equal to MaxScanSize for this.
	packed := func(size int) []byte {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		f, err := zw.Create("big.bin")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write(bytes.Repeat([]byte("A"), size)); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	over := packed(100 << 20)
	if v, err := c.Scan(ctx, over); err != nil || !v.Infected || !strings.Contains(v.Signature, "Limits.Exceeded") {
		t.Errorf("a %d byte zip of a 100 MiB file: %+v, %v; want it reported as past the limits", len(over), v, err)
	}
	// One that unpacks to less than the limit is looked through and passed.
	if v, err := c.Scan(ctx, packed(20<<20)); err != nil || v.Infected {
		t.Errorf("a zip of a 20 MiB file: %+v, %v; want clean", v, err)
	}
	// Past clamd's StreamMaxLength the file isn't scanned, and that is an error.
	if v, err := c.Scan(ctx, bytes.Repeat([]byte("x"), 20<<20)); err == nil {
		t.Errorf("20 MiB: %+v, nil; want clamd's size limit error", v)
	} else {
		t.Logf("20 MiB: %v", err)
	}
}
