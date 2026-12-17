package mcpserver

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHalfATLSConfigurationIsRefused(t *testing.T) {
	for _, files := range []TLSFiles{{CertFile: "tls.crt"}, {KeyFile: "tls.key"}} {
		if err := files.Validate(); err == nil || !strings.Contains(err.Error(), "set together") {
			t.Errorf("%+v: got %v", files, err)
		}
		if err := Serve(context.Background(), "127.0.0.1:0", http.NotFoundHandler(), files); err == nil {
			t.Errorf("%+v: served anyway", files)
		}
	}
	if err := (TLSFiles{}).Validate(); err != nil {
		t.Errorf("no TLS: %v", err)
	}
}

// writeCert writes a self-signed certificate for 127.0.0.1 and returns its
// files and a pool that trusts it.
func writeCert(t *testing.T) (TLSFiles, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "feedback-mcp"},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	files := TLSFiles{CertFile: filepath.Join(dir, "tls.crt"), KeyFile: filepath.Join(dir, "tls.key")}
	if err := os.WriteFile(files.CertFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(files.KeyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return files, pool
}

func TestServesHTTPSWithItsCertificateAndStopsWhenAsked(t *testing.T) {
	files, pool := writeCert(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	stopped := make(chan error, 1)
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	go func() { stopped <- serve(ctx, ln, handler, files) }()

	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}}
	var res *http.Response
	for range 50 {
		if res, err = client.Get("https://" + ln.Addr().String() + "/"); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("no HTTPS answer: %v", err)
	}
	_ = res.Body.Close()
	if res.TLS == nil || res.StatusCode != http.StatusOK {
		t.Errorf("status %d, TLS %v", res.StatusCode, res.TLS != nil)
	}
	// Plain HTTP isn't answered as if it were fine.
	plain, err := http.Get("http://" + ln.Addr().String() + "/")
	if err == nil {
		if plain.StatusCode == http.StatusOK {
			t.Error("plain HTTP was served on the HTTPS port")
		}
		_ = plain.Body.Close()
	}

	stop()
	select {
	case err := <-stopped:
		if err != nil {
			t.Errorf("stopping: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the server didn't stop")
	}
}

func TestAMissingCertificateFailsAtStart(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	err = serve(context.Background(), ln, http.NotFoundHandler(), TLSFiles{CertFile: "/nonexistent/tls.crt", KeyFile: "/nonexistent/tls.key"})
	if err == nil || !strings.Contains(err.Error(), "loading the TLS certificate") {
		t.Errorf("got %v", err)
	}
}
