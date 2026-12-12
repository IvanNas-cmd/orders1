// Package order — сервисный слой заказов: сценарии поверх домена и хранилища.
package order

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"sync"
	"time"

	"github.com/gulmix/orders/internal/auth"
	domain "github.com/gulmix/orders/internal/models/order"
)

const (
	defaultListLimit = 20
	maxListLimit     = 100
)

type OrderRepository interface {
	Save(o domain.Order)
	GetByID(id string) (domain.Order, error)
	List(filter domain.ListFilter) ([]domain.Order, bool)
}

type IDGenerator func() string

func defaultIDGenerator() string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("ord_%d", time.Now().UnixNano())
	}
	return fmt.Sprintf("ord_%s", hex.EncodeToString(b[:]))
}

type subscriber struct {
	id int64
	ch chan domain.Order
}

type Service struct {
	repo        OrderRepository
	idempotency IdempotencyStore
	idGen       IDGenerator
	clock       func() time.Time

	mu     sync.RWMutex
	subSeq int64
	subs   map[string]map[int64]*subscriber
}

func NewService(repo OrderRepository) *Service {
	return &Service{
		repo:        repo,
		idempotency: NewInMemoryIdempotencyStore(),
		idGen:       defaultIDGenerator,
		clock:       func() time.Time { return time.Now().UTC() },
		subs:        make(map[string]map[int64]*subscriber),
	}
}

// SetIDGenerator позволяет переопределить генератор идентификаторов (например, в тестах).
func (s *Service) SetIDGenerator(gen IDGenerator) {
	s.idGen = gen
}

// SetClock позволяет подменить часы в тестах (TTL идемпотентности и детерминизм created_at).
func (s *Service) SetClock(clock func() time.Time) {
	s.clock = clock
}

// SetIdempotencyStore позволяет заменить хранилище ключей идемпотентности.
func (s *Service) SetIdempotencyStore(store IdempotencyStore) {
	s.idempotency = store
}

func (s *Service) Create(ctx context.Context, customerID string, items []domain.Item) (domain.Order, error) {
	ord, _, err := s.CreateWithIdempotency(ctx, customerID, items, "")
	return ord, err
}

// CreateWithIdempotency создаёт заказ с проверкой прав доступа и необязательным ключом идемпотентности.
// Ключ идемпотентности изолирован в пределах субъекта (p.Subject).
func (s *Service) CreateWithIdempotency(
	ctx context.Context,
	customerID string,
	items []domain.Item,
	idempotencyKey string,
) (domain.Order, bool, error) {
	p, ok := auth.FromContext(ctx)
	if !ok {
		return domain.Order{}, false, domain.ErrUnauthorized
	}
	if customerID != "" && !p.CanCreateFor(customerID) {
		return domain.Order{}, false, domain.ErrForbidden
	}

	now := s.clock().UTC()
	scope := p.Subject

	if idempotencyKey != "" {
		if err := ValidateIdempotencyKey(idempotencyKey); err != nil {
			return domain.Order{}, false, err
		}

		reqHash := hashCreateRequest(customerID, items)
		existingID, replayed, err := s.idempotency.Acquire(scope, idempotencyKey, reqHash, now)
		if err != nil {
			return domain.Order{}, false, err
		}
		if replayed {
			ord, getErr := s.repo.GetByID(existingID)
			if getErr != nil {
				return domain.Order{}, false, getErr
			}
			return ord, true, nil
		}

		completed := false
		defer func() {
			if !completed {
				s.idempotency.Release(scope, idempotencyKey)
			}
		}()

		id := s.idGen()
		ord, err := domain.NewOrderAt(id, customerID, items, now)
		if err != nil {
			return domain.Order{}, false, err
		}

		s.repo.Save(*ord)
		s.idempotency.Complete(scope, idempotencyKey, ord.ID, now)
		completed = true
		return *ord, false, nil
	}

	id := s.idGen()
	ord, err := domain.NewOrderAt(id, customerID, items, now)
	if err != nil {
		return domain.Order{}, false, err
	}

	s.repo.Save(*ord)
	return *ord, false, nil
}

// GetByID возвращает заказ, если субъект имеет право его видеть.
// Чужой заказ для customer возвращает ErrNotFound (защита от IDOR).
func (s *Service) GetByID(ctx context.Context, id string) (domain.Order, error) {
	p, ok := auth.FromContext(ctx)
	if !ok {
		return domain.Order{}, domain.ErrUnauthorized
	}

	ord, err := s.repo.GetByID(id)
	if err != nil {
		return domain.Order{}, err
	}
	if !p.CanRead(ord.CustomerID) {
		return domain.Order{}, domain.ErrNotFound
	}
	return ord, nil
}

// List возвращает страницу заказов в порядке created_at DESC, id DESC и курсор следующей страницы.
// Для роли customer фильтр customer_id всегда принудительно равен p.Subject.
func (s *Service) List(ctx context.Context, customerID string, limit int, cursor string) ([]domain.Order, string, error) {
	p, ok := auth.FromContext(ctx)
	if !ok {
		return nil, "", domain.ErrUnauthorized
	}

	if p.Role == auth.RoleCustomer {
		customerID = p.Subject
	}

	if limit == 0 {
		limit = defaultListLimit
	}
	if limit < 1 || limit > maxListLimit {
		return nil, "", &domain.ValidationErrors{
			Violations: []domain.FieldViolation{
				{
					Field:   "limit",
					Code:    "out_of_range",
					Message: fmt.Sprintf("limit must be between 1 and %d", maxListLimit),
				},
			},
		}
	}

	filter := domain.ListFilter{
		CustomerID: customerID,
		Limit:      limit,
	}

	if cursor != "" {
		cTime, cID, err := decodeCursor(cursor, customerID)
		if err != nil {
			return nil, "", err
		}
		filter.HasCursor = true
		filter.CursorCreatedAt = cTime
		filter.CursorID = cID
	}

	orders, hasMore := s.repo.List(filter)
	var nextCursor string
	if hasMore && len(orders) > 0 {
		last := orders[len(orders)-1]
		nextCursor = encodeCursor(last.CreatedAt, last.ID, customerID)
	}

	return orders, nextCursor, nil
}

// UpdateStatus обновляет статус заказа (доступно только роли support) и уведомляет подписчиков.
func (s *Service) UpdateStatus(ctx context.Context, id, newStatus string) (domain.Order, error) {
	p, ok := auth.FromContext(ctx)
	if !ok {
		return domain.Order{}, domain.ErrUnauthorized
	}
	if !p.CanUpdateStatus() {
		return domain.Order{}, domain.ErrForbidden
	}

	ord, err := s.repo.GetByID(id)
	if err != nil {
		return domain.Order{}, err
	}

	if err := ord.UpdateStatus(newStatus); err != nil {
		return domain.Order{}, err
	}

	s.repo.Save(ord)
	s.notifySubscribers(ord)

	return ord, nil
}

// Subscribe подписывает слушателя на обновления статуса заказа orderID.
func (s *Service) Subscribe(orderID string) (<-chan domain.Order, func()) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.subSeq++
	subID := s.subSeq
	subCh := make(chan domain.Order, 1)
	sub := &subscriber{
		id: subID,
		ch: subCh,
	}

	if s.subs[orderID] == nil {
		s.subs[orderID] = make(map[int64]*subscriber)
	}
	s.subs[orderID][subID] = sub

	var once sync.Once
	unsubscribe := func() {
		once.Do(func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			if orderSubs, ok := s.subs[orderID]; ok {
				delete(orderSubs, subID)
				if len(orderSubs) == 0 {
					delete(s.subs, orderID)
				}
			}
		})
	}

	return subCh, unsubscribe
}

// SubscriberCount возвращает текущее количество активных подписчиков на заказ orderID.
func (s *Service) SubscriberCount(orderID string) int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.subs[orderID])
}

func (s *Service) notifySubscribers(ord domain.Order) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	orderSubs := s.subs[ord.ID]
	for _, sub := range orderSubs {
		select {
		case sub.ch <- ord:
		default:
			select {
			case <-sub.ch:
			default:
			}
			select {
			case sub.ch <- ord:
			default:
			}
		}
	}
}
