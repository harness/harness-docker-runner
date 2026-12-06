package server

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/harness/harness-docker-runner/cli/certs"
)

// TestMTLSNegotiatesHybridKeyExchange guards the post-quantum key exchange of
// the runner's mTLS listener. The server sets no CurvePreferences, so Go's
// default groups apply, which include the hybrid X25519MLKEM768. This fails if
// the listener is restricted to classical-only groups (or GODEBUG=tlsmlkem=0).
func TestMTLSNegotiatesHybridKeyExchange(t *testing.T) {
	dir := t.TempDir()
	ca, err := certs.GenerateCA()
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := certs.GenerateCert("localhost", ca)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{"ca.pem": ca.Cert, "cert.pem": leaf.Cert, "key.pem": leaf.Key}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()

	srv := &Server{
		Addr:     addr,
		Handler:  http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}),
		CAFile:   filepath.Join(dir, "ca.pem"),
		CertFile: filepath.Join(dir, "cert.pem"),
		KeyFile:  filepath.Join(dir, "key.pem"),
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.Start(ctx) }()

	clientCert, err := tls.X509KeyPair(leaf.Cert, leaf.Key)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(ca.Cert)
	cfg := &tls.Config{
		ServerName:   "localhost",
		Certificates: []tls.Certificate{clientCert},
		RootCAs:      pool,
		MinVersion:   tls.VersionTLS13,
	}

	var conn *tls.Conn
	deadline := time.Now().Add(5 * time.Second)
	for {
		conn, err = tls.Dial("tcp", addr, cfg)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("could not complete mTLS handshake: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	defer conn.Close()

	st := conn.ConnectionState()
	if st.Version != tls.VersionTLS13 {
		t.Fatalf("expected TLS 1.3, got %#x", st.Version)
	}
	if st.CurveID != tls.X25519MLKEM768 {
		t.Fatalf("expected hybrid X25519MLKEM768 key exchange, got %v", st.CurveID)
	}
}
