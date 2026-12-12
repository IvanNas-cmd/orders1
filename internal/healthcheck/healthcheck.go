// Package healthcheck реализует проверку жизнеспособности сервиса orders
// для подкоманды `orders healthcheck` и Docker HEALTHCHECK.
package healthcheck

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"time"
)

const defaultTimeout = 2 * time.Second

// Options задаёт параметры проверки эндпоинта /healthz.
type Options struct {
	Addr            string
	Timeout         time.Duration
	TLSCertFile     string
	TLSClientCAFile string
	ClientCertFile  string
	ClientKeyFile   string
}

// FromEnv собирает параметры healthcheck из переменных окружения контейнера.
func FromEnv() Options {
	addr := os.Getenv("ORDERS_HTTP_ADDR")
	if addr == "" {
		addr = ":8080"
	}

	return Options{
		Addr:            addr,
		Timeout:         defaultTimeout,
		TLSCertFile:     os.Getenv("ORDERS_TLS_CERT_FILE"),
		TLSClientCAFile: os.Getenv("ORDERS_TLS_CLIENT_CA_FILE"),
		ClientCertFile:  os.Getenv("ORDERS_HEALTHCHECK_CERT_FILE"),
		ClientKeyFile:   os.Getenv("ORDERS_HEALTHCHECK_KEY_FILE"),
	}
}

// Check выполняет GET /healthz и возвращает nil только при ответе 200 OK.
func Check(ctx context.Context, opts Options) error {
	timeout := opts.Timeout
	if timeout <= 0 || timeout > defaultTimeout {
		timeout = defaultTimeout
	}

	target, err := resolveTarget(opts.Addr)
	if err != nil {
		return err
	}

	scheme := "http"
	transport := &http.Transport{}
	if opts.TLSCertFile != "" {
		scheme = "https"
		tlsCfg, tlsErr := buildClientTLS(opts)
		if tlsErr != nil {
			return tlsErr
		}
		transport.TLSClientConfig = tlsCfg
	}
	defer transport.CloseIdleConnections()

	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, fmt.Sprintf("%s://%s/healthz", scheme, target), nil)
	if err != nil {
		return fmt.Errorf("create healthcheck request: %w", err)
	}

	client := &http.Client{
		Transport: transport,
		Timeout:   timeout,
	}

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("healthcheck request failed: %w", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected healthcheck status: %d", resp.StatusCode)
	}

	return nil
}

func resolveTarget(addr string) (string, error) {
	if addr == "" {
		addr = ":8080"
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", fmt.Errorf("invalid ORDERS_HTTP_ADDR %q: %w", addr, err)
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port), nil
}

func buildClientTLS(opts Options) (*tls.Config, error) {
	tlsCfg := &tls.Config{
		MinVersion: tls.VersionTLS12,
	}

	caPath := opts.TLSClientCAFile
	if caPath == "" {
		caPath = opts.TLSCertFile
	}
	if caPath != "" {
		pemData, err := os.ReadFile(caPath)
		if err != nil {
			return nil, fmt.Errorf("read CA certificate: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pemData) {
			return nil, fmt.Errorf("parse CA certificate from %s", caPath)
		}
		tlsCfg.RootCAs = pool
	}

	if opts.ClientCertFile != "" || opts.ClientKeyFile != "" {
		cert, err := tls.LoadX509KeyPair(opts.ClientCertFile, opts.ClientKeyFile)
		if err != nil {
			return nil, fmt.Errorf("load healthcheck client certificate: %w", err)
		}
		tlsCfg.Certificates = []tls.Certificate{cert}
	}

	return tlsCfg, nil
}
