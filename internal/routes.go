package internal

import (
	"log/slog"
	"net/http"
	"time"

	healthController "github.com/gulmix/orders/internal/controllers/http/health"
	orderController "github.com/gulmix/orders/internal/controllers/http/order"
	"github.com/gulmix/orders/internal/middlewares"
)

var (
	legacyDeprecatedAt = time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	legacySunsetAt     = time.Date(2027, 6, 12, 0, 0, 0, 0, time.UTC)
)

// InitRoutes собирает HTTP-маршрутизатор и оборачивает его в базовые middleware.
func InitRoutes(logger *slog.Logger, health *healthController.Controller, orderCtrl *orderController.Controller) http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /healthz", health.Health)

	// Актуальный публичный API v1
	mux.HandleFunc("POST /v1/orders", orderCtrl.Create)
	mux.HandleFunc("GET /v1/orders", orderCtrl.List)
	mux.HandleFunc("GET /v1/orders/{id}", orderCtrl.GetByID)

	// Устаревшие пути без /v1 — работают идентично, но отдают Deprecation, Sunset и Link
	deprecated := func(h http.HandlerFunc) http.Handler {
		return middlewares.Deprecated(legacyDeprecatedAt, legacySunsetAt, "/v1/orders", h)
	}
	mux.Handle("POST /orders", deprecated(orderCtrl.Create))
	mux.Handle("GET /orders/{id}", deprecated(orderCtrl.GetByID))

	h := middlewares.JSONMuxErrors(mux)
	h = middlewares.Recover(logger, h)
	h = middlewares.Logging(logger, h)
	h = middlewares.RequestID(h)

	return h
}
