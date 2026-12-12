package order

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strconv"
	"time"

	"github.com/gulmix/orders/internal/controllers/http/response"
	domain "github.com/gulmix/orders/internal/models/order"
	orderService "github.com/gulmix/orders/internal/services/order"
)

const idempotencyKeyHeader = "Idempotency-Key"

// ItemDTO описывает позицию в формате JSON.
type ItemDTO struct {
	SKU        string `json:"sku"`
	Qty        int    `json:"qty"`
	PriceCents int64  `json:"price_cents"`
}

// CreateRequest описывает тело POST /v1/orders.
type CreateRequest struct {
	CustomerID string    `json:"customer_id"`
	Items      []ItemDTO `json:"items"`
}

// OrderResponse описывает заказ в ответе API.
type OrderResponse struct {
	ID         string    `json:"id"`
	CustomerID string    `json:"customer_id"`
	Status     string    `json:"status"`
	Items      []ItemDTO `json:"items"`
	TotalCents int64     `json:"total_cents"`
	CreatedAt  time.Time `json:"created_at"`
}

// ListOrdersResponse описывает страницу списка заказов.
type ListOrdersResponse struct {
	Data       []OrderResponse `json:"data"`
	NextCursor *string         `json:"next_cursor"`
}

// OrderService — интерфейс сервисного слоя для HTTP-контроллера.
type OrderService interface {
	Create(ctx context.Context, customerID string, items []domain.Item) (domain.Order, error)
	CreateWithIdempotency(ctx context.Context, customerID string, items []domain.Item, idempotencyKey string) (domain.Order, bool, error)
	GetByID(ctx context.Context, id string) (domain.Order, error)
	List(ctx context.Context, customerID string, limit int, cursor string) ([]domain.Order, string, error)
}

// Controller принимает HTTP-запросы и вызывает сервис.
type Controller struct {
	service OrderService
}

func NewController(s OrderService) *Controller {
	return &Controller{service: s}
}

func (c *Controller) Create(w http.ResponseWriter, r *http.Request) {
	ct := r.Header.Get("Content-Type")
	mediaType, _, _ := mime.ParseMediaType(ct)
	if mediaType != "application/json" {
		response.Error(w, r, http.StatusBadRequest, response.CodeBadRequest, "Content-Type must be application/json")
		return
	}

	var idempotencyKey string
	if vals, hasHeader := r.Header[http.CanonicalHeaderKey(idempotencyKeyHeader)]; hasHeader {
		if len(vals) != 1 {
			response.Error(w, r, http.StatusBadRequest, response.CodeInvalidIdempotencyKey, "invalid idempotency key")
			return
		}
		idempotencyKey = vals[0]
		if err := orderService.ValidateIdempotencyKey(idempotencyKey); err != nil {
			response.Error(w, r, http.StatusBadRequest, response.CodeInvalidIdempotencyKey, err.Error())
			return
		}
	}

	r.Body = http.MaxBytesReader(w, r.Body, 1048576)

	var req CreateRequest
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()

	if err := decoder.Decode(&req); err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			response.Error(w, r, http.StatusRequestEntityTooLarge, response.CodePayloadTooLarge, "request body too large")
			return
		}
		response.Error(w, r, http.StatusBadRequest, response.CodeBadRequest, "invalid request body")
		return
	}

	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			response.Error(w, r, http.StatusRequestEntityTooLarge, response.CodePayloadTooLarge, "request body too large")
			return
		}
		response.Error(w, r, http.StatusBadRequest, response.CodeBadRequest, "invalid request body")
		return
	}

	items := make([]domain.Item, len(req.Items))
	for i, item := range req.Items {
		items[i] = domain.Item{
			SKU:        item.SKU,
			Qty:        item.Qty,
			PriceCents: item.PriceCents,
		}
	}

	ord, replayed, err := c.service.CreateWithIdempotency(r.Context(), req.CustomerID, items, idempotencyKey)
	if err != nil {
		writeDomainError(w, r, err)
		return
	}

	if replayed {
		w.Header().Set("Idempotent-Replayed", "true")
	}
	w.Header().Set("Location", r.URL.Path+"/"+ord.ID)
	response.JSON(w, r, http.StatusCreated, toDTO(ord))
}

func (c *Controller) GetByID(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")

	ord, err := c.service.GetByID(r.Context(), id)
	if err != nil {
		writeDomainError(w, r, err)
		return
	}

	response.JSON(w, r, http.StatusOK, toDTO(ord))
}

func (c *Controller) List(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	customerID := q.Get("customer_id")
	cursor := q.Get("cursor")

	limit := 0
	if rawLimit := q.Get("limit"); rawLimit != "" {
		parsed, err := strconv.Atoi(rawLimit)
		if err != nil {
			response.Error(w, r, http.StatusBadRequest, response.CodeBadRequest, "limit must be an integer")
			return
		}
		if parsed <= 0 {
			response.ErrorWithDetails(w, r, http.StatusUnprocessableEntity, response.CodeValidation, "request validation failed", []response.ErrorDetail{
				{
					Field:   "limit",
					Code:    "out_of_range",
					Message: "limit must be between 1 and 100",
				},
			})
			return
		}
		limit = parsed
	}

	orders, nextCursor, err := c.service.List(r.Context(), customerID, limit, cursor)
	if err != nil {
		writeDomainError(w, r, err)
		return
	}

	data := make([]OrderResponse, len(orders))
	for i, o := range orders {
		data[i] = toDTO(o)
	}

	var nextPtr *string
	if nextCursor != "" {
		nextPtr = &nextCursor
	}

	response.JSON(w, r, http.StatusOK, ListOrdersResponse{
		Data:       data,
		NextCursor: nextPtr,
	})
}

func writeDomainError(w http.ResponseWriter, r *http.Request, err error) {
	var valErr *domain.ValidationErrors
	if errors.As(err, &valErr) {
		details := make([]response.ErrorDetail, len(valErr.Violations))
		for i, v := range valErr.Violations {
			details[i] = response.ErrorDetail{
				Field:   v.Field,
				Code:    v.Code,
				Message: v.Message,
			}
		}
		response.ErrorWithDetails(w, r, http.StatusUnprocessableEntity, response.CodeValidation, "request validation failed", details)
		return
	}

	switch {
	case errors.Is(err, domain.ErrUnauthorized):
		w.Header().Set("WWW-Authenticate", "Bearer")
		response.Error(w, r, http.StatusUnauthorized, response.CodeUnauthorized, "unauthorized")
	case errors.Is(err, domain.ErrForbidden):
		response.Error(w, r, http.StatusForbidden, response.CodeForbidden, "access denied")
	case errors.Is(err, domain.ErrNotFound):
		response.Error(w, r, http.StatusNotFound, response.CodeNotFound, "order not found")
	case errors.Is(err, domain.ErrInvalidIdempotencyKey):
		response.Error(w, r, http.StatusBadRequest, response.CodeInvalidIdempotencyKey, err.Error())
	case errors.Is(err, domain.ErrIdempotencyKeyReused):
		response.Error(w, r, http.StatusUnprocessableEntity, response.CodeIdempotencyKeyReused, err.Error())
	case errors.Is(err, domain.ErrIdempotencyKeyInUse):
		response.Error(w, r, http.StatusConflict, response.CodeIdempotencyKeyInUse, err.Error())
	case errors.Is(err, domain.ErrInvalidCursor):
		response.Error(w, r, http.StatusBadRequest, response.CodeInvalidCursor, err.Error())
	case errors.Is(err, domain.ErrEmptyCustomer),
		errors.Is(err, domain.ErrNoItems),
		errors.Is(err, domain.ErrInvalidQuantity),
		errors.Is(err, domain.ErrInvalidPrice):
		response.Error(w, r, http.StatusUnprocessableEntity, response.CodeValidation, err.Error())
	default:
		slog.ErrorContext(r.Context(), "необработанная ошибка", slog.Any("error", err))
		response.Error(w, r, http.StatusInternalServerError, response.CodeInternal, "internal server error")
	}
}

func toDTO(o domain.Order) OrderResponse {
	items := make([]ItemDTO, len(o.Items))
	for i, item := range o.Items {
		items[i] = ItemDTO{
			SKU:        item.SKU,
			Qty:        item.Qty,
			PriceCents: item.PriceCents,
		}
	}
	return OrderResponse{
		ID:         o.ID,
		CustomerID: o.CustomerID,
		Status:     o.Status,
		Items:      items,
		TotalCents: o.TotalCents,
		CreatedAt:  o.CreatedAt,
	}
}
