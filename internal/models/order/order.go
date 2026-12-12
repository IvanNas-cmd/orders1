// Package order — доменная модель заказа.
//
// Здесь живут типы предметной области и правила, которые к ним относятся.
// Пакет ничего не знает про HTTP, gRPC, JSON и базу данных.
package order

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

var (
	ErrNotFound                = errors.New("order not found")
	ErrUnauthorized            = errors.New("unauthorized")
	ErrForbidden               = errors.New("forbidden")
	ErrValidation              = errors.New("validation error")
	ErrEmptyCustomer           = errors.New("customer_id cannot be empty")
	ErrNoItems                 = errors.New("order must contain at least one item")
	ErrInvalidQuantity         = errors.New("item quantity must be greater than zero")
	ErrInvalidPrice            = errors.New("price cannot be negative")
	ErrTotalOverflow           = errors.New("order total overflows int64")
	ErrInvalidStatusTransition = errors.New("invalid status transition")
	ErrInvalidIdempotencyKey   = errors.New("invalid idempotency key")
	ErrIdempotencyKeyReused    = errors.New("idempotency key reused with different request payload")
	ErrIdempotencyKeyInUse     = errors.New("request with this idempotency key is already in progress")
	ErrInvalidCursor           = errors.New("invalid pagination cursor")
)

const (
	StatusCreated   = "created"
	StatusPaid      = "paid"
	StatusShipped   = "shipped"
	StatusDelivered = "delivered"
	StatusCancelled = "cancelled"
)

// FieldViolation описывает одно конкретное нарушение правила валидации.
type FieldViolation struct {
	Field   string
	Code    string
	Message string
}

// ValidationErrors аккумулирует все нарушения валидации запроса.
type ValidationErrors struct {
	Violations []FieldViolation
}

func (e *ValidationErrors) Error() string {
	if len(e.Violations) == 0 {
		return ErrValidation.Error()
	}
	msgs := make([]string, len(e.Violations))
	for i, v := range e.Violations {
		msgs[i] = v.Message
	}
	return strings.Join(msgs, "; ")
}

// Is позволяет проверять ValidationErrors через errors.Is с ErrValidation
// и обратной совместимостью со старыми sentinel-ошибками.
func (e *ValidationErrors) Is(target error) bool {
	if target == ErrValidation {
		return true
	}
	for _, v := range e.Violations {
		switch target {
		case ErrEmptyCustomer:
			if v.Field == "customer_id" && v.Code == "required" {
				return true
			}
		case ErrNoItems:
			if v.Field == "items" && v.Code == "required" {
				return true
			}
		case ErrInvalidQuantity:
			if v.Code == "must_be_positive" && strings.HasSuffix(v.Field, ".qty") {
				return true
			}
		case ErrInvalidPrice:
			if v.Code == "must_be_non_negative" && strings.HasSuffix(v.Field, ".price_cents") {
				return true
			}
		case ErrTotalOverflow:
			if v.Code == "total_overflow" {
				return true
			}
		}
	}
	return false
}

type Item struct {
	SKU        string
	Qty        int
	PriceCents int64
}

type Order struct {
	ID         string
	CustomerID string
	Status     string
	Items      []Item
	TotalCents int64
	CreatedAt  time.Time
}

// ListFilter задаёт параметры выборки списка заказов с курсорной пагинацией.
type ListFilter struct {
	CustomerID      string
	Limit           int
	HasCursor       bool
	CursorCreatedAt time.Time
	CursorID        string
}

// Clone возвращает копию заказа с независимым срезом позиций.
func (o Order) Clone() Order {
	if o.Items == nil {
		return o
	}
	items := make([]Item, len(o.Items))
	copy(items, o.Items)
	o.Items = items
	return o
}

func NewOrder(id, customerID string, items []Item) (*Order, error) {
	return NewOrderAt(id, customerID, items, time.Now().UTC())
}

// NewOrderAt создаёт заказ с фиксированным временем создания и собирает все нарушения валидации.
func NewOrderAt(id, customerID string, items []Item, now time.Time) (*Order, error) {
	var violations []FieldViolation

	if customerID == "" {
		violations = append(violations, FieldViolation{
			Field:   "customer_id",
			Code:    "required",
			Message: ErrEmptyCustomer.Error(),
		})
	}
	if len(items) == 0 {
		violations = append(violations, FieldViolation{
			Field:   "items",
			Code:    "required",
			Message: ErrNoItems.Error(),
		})
	}

	copiedItems := make([]Item, len(items))
	var total int64
	overflowed := false

	for i, item := range items {
		itemValid := true
		if item.Qty <= 0 {
			violations = append(violations, FieldViolation{
				Field:   fmt.Sprintf("items[%d].qty", i),
				Code:    "must_be_positive",
				Message: ErrInvalidQuantity.Error(),
			})
			itemValid = false
		}
		if item.PriceCents < 0 {
			violations = append(violations, FieldViolation{
				Field:   fmt.Sprintf("items[%d].price_cents", i),
				Code:    "must_be_non_negative",
				Message: ErrInvalidPrice.Error(),
			})
			itemValid = false
		}

		if itemValid && !overflowed && item.PriceCents > 0 {
			qty64 := int64(item.Qty)
			if qty64 > math.MaxInt64/item.PriceCents {
				overflowed = true
			} else {
				itemTotal := qty64 * item.PriceCents
				if math.MaxInt64-total < itemTotal {
					overflowed = true
				} else {
					total += itemTotal
				}
			}
			if overflowed {
				violations = append(violations, FieldViolation{
					Field:   "items",
					Code:    "total_overflow",
					Message: ErrTotalOverflow.Error(),
				})
			}
		}

		copiedItems[i] = item
	}

	if len(violations) > 0 {
		return nil, &ValidationErrors{Violations: violations}
	}

	return &Order{
		ID:         id,
		CustomerID: customerID,
		Status:     StatusCreated,
		Items:      copiedItems,
		TotalCents: total,
		CreatedAt:  now.UTC(),
	}, nil
}

// CanTransitionStatus проверяет допустимость перехода из статуса from в статус to.
func CanTransitionStatus(from, to string) bool {
	switch from {
	case StatusCreated:
		return to == StatusPaid || to == StatusCancelled
	case StatusPaid:
		return to == StatusShipped || to == StatusCancelled
	case StatusShipped:
		return to == StatusDelivered
	default:
		return false
	}
}

// UpdateStatus обновляет статус заказа с проверкой допустимости перехода.
func (o *Order) UpdateStatus(newStatus string) error {
	if !CanTransitionStatus(o.Status, newStatus) {
		return ErrInvalidStatusTransition
	}
	o.Status = newStatus
	return nil
}
