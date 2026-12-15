// Package http поднимает HTTP-сервер и корректно его останавливает.
//
// Вынесено из main, чтобы composition root остался плоским: main только
// собирает зависимости, а как именно живёт и умирает сервер — знает этот пакет.
package http

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

// TLSConfig задаёт пути к сертификату и ключу TLS. Значение nil означает обычный HTTP.
type TLSConfig struct {
	CertFile string
	KeyFile  string
}

// Server — HTTP-сервер сервиса вместе с его жизненным циклом.
type Server struct {
	server          *http.Server
	logger          *slog.Logger
	shutdownTimeout time.Duration
	tlsCfg          *TLSConfig
}

// NewServer собирает сервер с обязательными таймаутами.
//
// Без них медленный клиент держит соединение вечно. Подробный разбор —
// Модуль 12.
func NewServer(
	addr string,
	handler http.Handler,
	logger *slog.Logger,
	shutdownTimeout time.Duration,
	tlsCfg *TLSConfig,
) *Server {
	return &Server{
		server: &http.Server{
			Addr:              addr,
			Handler:           handler,
			ReadHeaderTimeout: 5 * time.Second,
			ReadTimeout:       15 * time.Second,
			WriteTimeout:      15 * time.Second,
			IdleTimeout:       60 * time.Second,
		},
		logger:          logger,
		shutdownTimeout: shutdownTimeout,
		tlsCfg:          tlsCfg,
	}
}

// Run запускает сервер и блокируется до сигнала остановки или ошибки.
func (s *Server) Run() error {
	// Загружаем сертификат до запуска горутины и лога старта, чтобы
	// битый путь или несовпадающая пара сразу возвращали ошибку.
	if s.tlsCfg != nil {
		cert, err := tls.LoadX509KeyPair(s.tlsCfg.CertFile, s.tlsCfg.KeyFile)
		if err != nil {
			return fmt.Errorf("загрузка TLS-сертификата: %w", err)
		}
		s.server.TLSConfig = &tls.Config{
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{cert},
		}
	}

	// Слушаем сигналы остановки: SIGINT от Ctrl+C, SIGTERM от Docker и k8s.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		var err error
		if s.server.TLSConfig != nil {
			s.logger.Info("сервис запущен с TLS", slog.String("addr", s.server.Addr), slog.String("cert", s.tlsCfg.CertFile))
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
