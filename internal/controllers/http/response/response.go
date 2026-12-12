// Package response — единый формат ответа для всех HTTP-контроллеров.
package response

import (
	"encoding/json"
	"log/slog"
	"net/http"

	"github.com/gulmix/orders/internal/requestid"
)

// ErrorDetail описывает ошибку по конкретному полю запроса.
type ErrorDetail struct {
	Field   string `json:"field"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

type errorBody struct {
	Code      string        `json:"code"`
	Message   string        `json:"message"`
	RequestID string        `json:"request_id,omitempty"`
	Details   []ErrorDetail `json:"details,omitempty"`
}

type errorResponse struct {
	Error errorBody `json:"error"`
}

// Коды ошибок — часть публичного контракта API.
const (
	CodeBadRequest            = "bad_request"
	CodeValidation            = "validation_error"
	CodeNotFound              = "not_found"
	CodeInternal              = "internal_error"
	CodeInvalidIdempotencyKey = "invalid_idempotency_key"
	CodeIdempotencyKeyReused  = "idempotency_key_reused"
	CodeIdempotencyKeyInUse   = "idempotency_key_in_use"
	CodeInvalidCursor         = "invalid_cursor"
	CodeMethodNotAllowed      = "method_not_allowed"
	CodePayloadTooLarge       = "payload_too_large"
	CodeUnauthorized          = "unauthorized"
	CodeForbidden             = "forbidden"
)

// JSON отправляет успешный ответ.
func JSON(w http.ResponseWriter, r *http.Request, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)

	if payload == nil {
		return
	}
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		slog.ErrorContext(r.Context(), "не удалось закодировать ответ", slog.Any("error", err))
	}
}

// Error отправляет ошибку в едином формате без поля details.
func Error(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	ErrorWithDetails(w, r, status, code, message, nil)
}

// ErrorWithDetails отправляет ошибку в едином формате с массивом details (если он не пустой).
func ErrorWithDetails(w http.ResponseWriter, r *http.Request, status int, code, message string, details []ErrorDetail) {
	JSON(w, r, status, errorResponse{Error: errorBody{
		Code:      code,
		Message:   message,
		RequestID: requestid.FromContext(r.Context()),
		Details:   details,
	}})
}
