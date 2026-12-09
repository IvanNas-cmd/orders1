package healthcheck_test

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
	"testing"
	"time"

	"github.com/gulmix/orders/internal/healthcheck"
)

func startHTTPServer(t *testing.T, handler http.Handler, tlsCfg *tls.Config) string {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen failed: %v", err)
	}
	if tlsCfg != nil {
		ln = tls.NewListener(ln, tlsCfg)
	}

	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: time.Second,
	}
	go func() {
		_ = srv.Serve(ln)
	}()

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})

	return ln.Addr().String()
}

func TestCheck_Healthy(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	addr := startHTTPServer(t, mux, nil)

	err := healthcheck.Check(context.Background(), healthcheck.Options{
		Addr:    addr,
		Timeout: time.Second,
	})
	if err != nil {
		t.Fatalf("expected healthy check to succeed, got: %v", err)
	}
}

func TestCheck_Unhealthy503(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	})

	addr := startHTTPServer(t, mux, nil)

	err := healthcheck.Check(context.Background(), healthcheck.Options{
		Addr:    addr,
		Timeout: time.Second,
	})
	if err == nil {
		t.Fatal("expected error for 503 response, got nil")
	}
}

func TestCheck_Unreachable(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen failed: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	err = healthcheck.Check(context.Background(), healthcheck.Options{
		Addr:    addr,
		Timeout: 500 * time.Millisecond,
	})
	if err == nil {
		t.Fatal("expected error for closed port, got nil")
	}
}

func TestCheck_Timeout(t *testing.T) {
	block := make(chan struct{})
	defer close(block)

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-block:
		case <-r.Context().Done():
		}
	})

	addr := startHTTPServer(t, mux, nil)

	err := healthcheck.Check(context.Background(), healthcheck.Options{
		Addr:    addr,
		Timeout: 100 * time.Millisecond,
	})
	if err == nil {
		t.Fatal("expected timeout error, got nil")
	}
}

func TestCheck_mTLS(t *testing.T) {
	dir := t.TempDir()
	caCert, caKey, caFile := generateTestCA(t, dir)
	srvCertFile, srvKeyFile := generateSignedCert(t, dir, "server", caCert, caKey, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth})
	cliCertFile, cliKeyFile := generateSignedCert(t, dir, "client", caCert, caKey, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth})

	srvCert, err := tls.LoadX509KeyPair(srvCertFile, srvKeyFile)
	if err != nil {
		t.Fatalf("load server keypair: %v", err)
	}
	caPEM, err := os.ReadFile(caFile)
	if err != nil {
		t.Fatalf("read ca file: %v", err)
	}
	caPool := x509.NewCertPool()
	caPool.AppendCertsFromPEM(caPEM)

	tlsCfg := &tls.Config{
		Certificates: []tls.Certificate{srvCert},
		ClientCAs:    caPool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
		MinVersion:   tls.VersionTLS12,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	addr := startHTTPServer(t, mux, tlsCfg)

	t.Run("with client cert succeeds", func(t *testing.T) {
		err := healthcheck.Check(context.Background(), healthcheck.Options{
			Addr:            addr,
			Timeout:         time.Second,
			TLSCertFile:     srvCertFile,
			TLSClientCAFile: caFile,
			ClientCertFile:  cliCertFile,
			ClientKeyFile:   cliKeyFile,
		})
		if err != nil {
			t.Fatalf("expected mTLS healthcheck to succeed, got: %v", err)
		}
	})

	t.Run("without client cert fails", func(t *testing.T) {
		err := healthcheck.Check(context.Background(), healthcheck.Options{
			Addr:            addr,
			Timeout:         time.Second,
			TLSCertFile:     srvCertFile,
			TLSClientCAFile: caFile,
		})
		if err == nil {
			t.Fatal("expected mTLS healthcheck without client cert to fail")
		}
	})
}

func generateTestCA(t *testing.T, dir string) (*x509.Certificate, *ecdsa.PrivateKey, string) {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate CA key: %v", err)
	}

	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create CA cert: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse CA cert: %v", err)
	}

	caFile := filepath.Join(dir, "ca.pem")
	writePEM(t, caFile, "CERTIFICATE", der)
	return cert, key, caFile
}

func generateSignedCert(
	t *testing.T,
	dir, name string,
	caCert *x509.Certificate,
	caKey *ecdsa.PrivateKey,
	extUsage []x509.ExtKeyUsage,
) (string, string) {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}

	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: name},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  extUsage,
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &key.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}

	certFile := filepath.Join(dir, name+".pem")
	keyFile := filepath.Join(dir, name+"-key.pem")
	writePEM(t, certFile, "CERTIFICATE", der)
	writePEM(t, keyFile, "EC PRIVATE KEY", keyDER)
	return certFile, keyFile
}

func writePEM(t *testing.T, path, blockType string, der []byte) {
	t.Helper()
	data := pem.EncodeToMemory(&pem.Block{Type: blockType, Bytes: der})
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}
