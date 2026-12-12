// Package middlewares — общая обвязка HTTP-запросов: идентификатор запроса,
// структурированный лог, защита от паники.
package middlewares

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/gulmix/orders/internal/controllers/http/response"
	"github.com/gulmix/orders/internal/requestid"
)

// JSONMuxErrors перехватывает текстовые ответы 404/405 от http.ServeMux
// и отдаёт их в едином JSON-конверте, сохраняя заголовок Allow при 405.
func JSONMuxErrors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rw := &muxErrorWriter{ResponseWriter: w, req: r}
		next.ServeHTTP(rw, r)
	})
}

type muxErrorWriter struct {
	http.ResponseWriter
	req         *http.Request
	intercepted bool
	wroteHeader bool
}

func (w *muxErrorWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *muxErrorWriter) WriteHeader(status int) {
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true

	ct := w.Header().Get("Content-Type")
	isJSON := strings.HasPrefix(ct, "application/json")
	if !isJSON && (status == http.StatusNotFound || status == http.StatusMethodNotAllowed) {
		w.intercepted = true
		// Удаляем заголовки, выставленные http.Error, но сохраняем Allow и X-Request-Id.
		w.Header().Del("Content-Type")
		w.Header().Del("X-Content-Type-Options")
		if status == http.StatusNotFound {
			response.Error(w.ResponseWriter, w.req, http.StatusNotFound, response.CodeNotFound, "route not found")
		} else {
			response.Error(w.ResponseWriter, w.req, http.StatusMethodNotAllowed, response.CodeMethodNotAllowed, "method not allowed")
		}
		return
	}

	w.ResponseWriter.WriteHeader(status)
}

func (w *muxErrorWriter) Write(p []byte) (int, error) {
	if w.intercepted {
		return len(p), nil
	}
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(p)
}

// Deprecated добавляет заголовки Deprecation (RFC 9745), Sunset (RFC 8594)
// и Link (rel="successor-version") ко всем ответам устаревшего эндпоинта.
func Deprecated(deprecatedAt, sunsetAt time.Time, successor string, next http.Handler) http.Handler {
	depHeader := fmt.Sprintf("@%d", deprecatedAt.UTC().Unix())
	sunsetHeader := sunsetAt.UTC().Format(http.TimeFormat)
	linkHeader := fmt.Sprintf("<%s>; rel=\"successor-version\"", successor)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Deprecation", depHeader)
		w.Header().Set("Sunset", sunsetHeader)
		w.Header().Add("Link", linkHeader)
		next.ServeHTTP(w, r)
	})
}

// RequestID берёт идентификатор из заголовка или генерирует новый и кладёт
// его в контекст: всё, что происходит внутри запроса, логируется с этим id.
func RequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get(requestid.Header)
		if id == "" {
			id = requestid.New()
		}

		w.Header().Set(requestid.Header, id)
		next.ServeHTTP(w, r.WithContext(requestid.NewContext(r.Context(), id)))
	})
}

// Logging пишет по одной структурированной строке на запрос.
// Структурированный лог — требование курса: логи читает машина, а не человек.
func Logging(logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}

		next.ServeHTTP(rec, r)

		logger.LogAttrs(r.Context(), slog.LevelInfo, "http request",
			slog.String("method", r.Method),
			slog.String("path", r.URL.Path),
			slog.Int("status", rec.status),
			slog.Duration("duration", time.Since(start)),
			slog.String("request_id", requestid.FromContext(r.Context())),
		)
	})
}

// Recover не даёт паникующему хендлеру уронить весь процесс.
func Recover(logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				// http.ErrAbortHandler — не авария, а намеренный обрыв ответа:
				// net/http ждёт эту панику обратно и гасит её сам, молча.
				if err, ok := rec.(error); ok && errors.Is(err, http.ErrAbortHandler) {
					panic(rec)
				}

				logger.ErrorContext(r.Context(), "паника в хендлере",
					slog.Any("panic", rec),
					slog.String("request_id", requestid.FromContext(r.Context())),
				)
				response.Error(w, r, http.StatusInternalServerError, response.CodeInternal, "внутренняя ошибка сервиса")
			}
		}()

		next.ServeHTTP(w, r)
	})
}

// statusRecorder запоминает код ответа, чтобы его можно было залогировать.
type statusRecorder struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

// Unwrap отдаёт исходный ResponseWriter: по нему http.NewResponseController
// добирается до Flush и Hijack. Без этого метода обёртка тихо отрезает
// хендлерам стриминг и перехват соединения.
func (r *statusRecorder) Unwrap() http.ResponseWriter {
	return r.ResponseWriter
}

func (r *statusRecorder) WriteHeader(status int) {
	if r.wroteHeader {
		return
	}
	r.status = status
	r.wroteHeader = true
	r.ResponseWriter.WriteHeader(status)
}
