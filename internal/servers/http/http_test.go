package http

import (
	"bytes"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestServer_Run_InvalidTLSCertFailsBeforeStartLog(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))

	srv := NewServer(
		"127.0.0.1:0",
		http.NewServeMux(),
		logger,
		time.Second,
		&TLSConfig{
			CertFile: "nope.pem",
			KeyFile:  "nope-key.pem",
		},
	)

	err := srv.Run()
	if err == nil {
		t.Fatal("ожидалась ошибка при загрузке несуществующего сертификата")
	}
	if strings.Contains(logBuf.String(), "сервис запущен") {
		t.Errorf("лог старта не должен появляться при ошибке сертификата, лог: %s", logBuf.String())
	}
}
