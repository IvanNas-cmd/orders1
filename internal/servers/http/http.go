// Package http поднимает HTTP-сервер и корректно его останавливает.
//
// Вынесено из main, чтобы composition root остался плоским: main только
// собирает зависимости, а как именно живёт и умирает сервер — знает этот пакет.
package http

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

// TLSFiles задаёт пути к файлам TLS и опционального клиентского CA (mTLS).
type TLSFiles struct {
	CertFile     string
	KeyFile      string
	ClientCAFile string
}

// BuildTLSConfig загружает пару сертификат/ключ и (если задан) клиентский CA
// до запуска сервера. Возвращает (nil, nil), если TLS не настроен.
func BuildTLSConfig(files TLSFiles) (*tls.Config, error) {
	if files.CertFile == "" && files.KeyFile == "" {
		return nil, nil
	}

	cert, err := tls.LoadX509KeyPair(files.CertFile, files.KeyFile)
	if err != nil {
		return nil, fmt.Errorf("загрузка TLS-сертификата: %w", err)
	}

	tlsConfig := &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{cert},
	}

	if files.ClientCAFile != "" {
		caCert, err := os.ReadFile(files.ClientCAFile)
		if err != nil {
			return nil, fmt.Errorf("чтение клиентского CA: %w", err)
		}

		caPool := x509.NewCertPool()
		if !caPool.AppendCertsFromPEM(caCert) {
			return nil, fmt.Errorf("не удалось разобрать client CA из %s", files.ClientCAFile)
		}

		tlsConfig.ClientAuth = tls.RequireAndVerifyClientCert
		tlsConfig.ClientCAs = caPool
	}

	return tlsConfig, nil
}

// Server — HTTP-сервер сервиса вместе с его жизненным циклом.
type Server struct {
	server          *http.Server
	logger          *slog.Logger
	shutdownTimeout time.Duration
}

// NewServer собирает сервер с обязательными таймаутами.
// tlsConfig == nil означает запуск по обычному HTTP.
//
// Без таймаутов медленный клиент держит соединение вечно. Подробный разбор —
// Модуль 12.
func NewServer(
	addr string,
	handler http.Handler,
	logger *slog.Logger,
	shutdownTimeout time.Duration,
	tlsConfig *tls.Config,
) *Server {
	return &Server{
		server: &http.Server{
			Addr:              addr,
			Handler:           handler,
			TLSConfig:         tlsConfig,
			ReadHeaderTimeout: 5 * time.Second,
			ReadTimeout:       15 * time.Second,
			WriteTimeout:      15 * time.Second,
			IdleTimeout:       60 * time.Second,
		},
		logger:          logger,
		shutdownTimeout: shutdownTimeout,
	}
}

// Run запускает сервер и блокируется до сигнала остановки или ошибки.
func (s *Server) Run() error {
	// Слушаем сигналы остановки: SIGINT от Ctrl+C, SIGTERM от Docker и k8s.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		var err error
		if s.server.TLSConfig != nil {
			s.logger.Info("сервис запущен с TLS",
				slog.String("addr", s.server.Addr),
				slog.Bool("mtls", s.server.TLSConfig.ClientCAs != nil),
			)
			err = s.server.ListenAndServeTLS("", "")
		} else {
			s.logger.Info("сервис запущен", slog.String("addr", s.server.Addr))
			err = s.server.ListenAndServe()
		}

		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		// Обработчик снимаем сразу, ещё до самого shutdown: дальше сигналы
		// должен получать рантайм. Иначе второй Ctrl+C уйдёт в уже
		// отработавший обработчик, и нетерпеливому человеку останется
		// только kill -9.
		stop()

		s.logger.Info("получен сигнал остановки, дожидаемся активных запросов",
			slog.Duration("timeout", s.shutdownTimeout))
	}

	// Graceful shutdown: перестаём принимать новые соединения и даём
	// активным запросам доработать, но не дольше таймаута.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), s.shutdownTimeout)
	defer cancel()

	if err := s.server.Shutdown(shutdownCtx); err != nil {
		return err
	}

	s.logger.Info("сервис остановлен")
	return nil
}
