package http

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestBuildTLSConfig(t *testing.T) {
	dir := t.TempDir()
	certPath, keyPath := writeSelfSignedPair(t, dir)
	badCAPath := filepath.Join(dir, "bad-ca.pem")
	if err := os.WriteFile(badCAPath, []byte("not a pem"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("пустые пути — обычный HTTP (nil)", func(t *testing.T) {
		cfg, err := BuildTLSConfig(TLSFiles{})
		if err != nil {
			t.Fatalf("неожиданная ошибка: %v", err)
		}
		if cfg != nil {
			t.Fatalf("ожидался nil для HTTP, получено %+v", cfg)
		}
	})

	t.Run("отсутствующий сертификат даёт ошибку сразу", func(t *testing.T) {
		if _, err := BuildTLSConfig(TLSFiles{CertFile: "nope.pem", KeyFile: "nope-key.pem"}); err == nil {
			t.Fatal("ожидалась ошибка загрузки сертификата")
		}
	})

	t.Run("валидный TLS без client CA", func(t *testing.T) {
		cfg, err := BuildTLSConfig(TLSFiles{CertFile: certPath, KeyFile: keyPath})
		if err != nil {
			t.Fatalf("неожиданная ошибка: %v", err)
		}
		if cfg == nil || len(cfg.Certificates) != 1 {
			t.Fatalf("ожидался *tls.Config с одним сертификатом, получено %+v", cfg)
		}
		if cfg.ClientCAs != nil {
			t.Errorf("ClientCAs должен быть nil без mTLS")
		}
	})

	t.Run("валидный mTLS с client CA", func(t *testing.T) {
		cfg, err := BuildTLSConfig(TLSFiles{CertFile: certPath, KeyFile: keyPath, ClientCAFile: certPath})
		if err != nil {
			t.Fatalf("неожиданная ошибка: %v", err)
		}
		if cfg.ClientAuth != tls.RequireAndVerifyClientCert || cfg.ClientCAs == nil {
			t.Errorf("mTLS не настроен: ClientAuth=%v ClientCAs=%v", cfg.ClientAuth, cfg.ClientCAs)
		}
	})

	t.Run("битый PEM в client CA даёт ошибку", func(t *testing.T) {
		if _, err := BuildTLSConfig(TLSFiles{CertFile: certPath, KeyFile: keyPath, ClientCAFile: badCAPath}); err == nil {
			t.Fatal("ожидалась ошибка разбора client CA")
		}
	})
}

func writeSelfSignedPair(t *testing.T, dir string) (string, string) {
	t.Helper()

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "localhost"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}

	certPath := filepath.Join(dir, "cert.pem")
	keyPath := filepath.Join(dir, "key.pem")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	return certPath, keyPath
}
