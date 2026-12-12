package order

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sync"
	"time"

	domain "github.com/gulmix/orders/internal/models/order"
)

const idempotencyTTL = 24 * time.Hour

// ValidateIdempotencyKey проверяет формат ключа идемпотентности:
// непустая строка длиной до 255 символов из печатного ASCII (0x20..0x7E).
func ValidateIdempotencyKey(key string) error {
	if len(key) == 0 || len(key) > 255 {
		return domain.ErrInvalidIdempotencyKey
	}
	for i := 0; i < len(key); i++ {
		if key[i] < 0x20 || key[i] > 0x7E {
			return domain.ErrInvalidIdempotencyKey
		}
	}
	return nil
}

type canonicalItem struct {
	SKU        string `json:"sku"`
	Qty        int    `json:"qty"`
	PriceCents int64  `json:"price_cents"`
}

type canonicalCreatePayload struct {
	CustomerID string          `json:"customer_id"`
	Items      []canonicalItem `json:"items"`
}

// hashCreateRequest вычисляет детерминированный SHA-256 от смысла запроса
// независимо от пробелов/порядка полей JSON или транспорта (HTTP/gRPC).
func hashCreateRequest(customerID string, items []domain.Item) string {
	canonItems := make([]canonicalItem, len(items))
	for i, it := range items {
		canonItems[i] = canonicalItem{
			SKU:        it.SKU,
			Qty:        it.Qty,
			PriceCents: it.PriceCents,
		}
	}
	b, _ := json.Marshal(canonicalCreatePayload{
		CustomerID: customerID,
		Items:      canonItems,
	})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// IdempotencyStore абстрагирует хранение ключей идемпотентности (in-memory в М4, Postgres в М5).
type IdempotencyStore interface {
	Acquire(scope, key, reqHash string, now time.Time) (orderID string, replayed bool, err error)
	Complete(scope, key, orderID string, now time.Time)
	Release(scope, key string)
}

type idempotencyCompositeKey struct {
	scope string
	key   string
}

type idempotencyEntry struct {
	reqHash    string
	orderID    string
	inProgress bool
	expiresAt  time.Time
}

// InMemoryIdempotencyStore — потокобезопасное хранилище ключей идемпотентности в памяти.
type InMemoryIdempotencyStore struct {
	mu      sync.Mutex
	entries map[idempotencyCompositeKey]idempotencyEntry
}

func NewInMemoryIdempotencyStore() *InMemoryIdempotencyStore {
	return &InMemoryIdempotencyStore{
		entries: make(map[idempotencyCompositeKey]idempotencyEntry),
	}
}

func (s *InMemoryIdempotencyStore) Acquire(scope, key, reqHash string, now time.Time) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	ck := idempotencyCompositeKey{scope: scope, key: key}
	if entry, exists := s.entries[ck]; exists && now.Before(entry.expiresAt) {
		if entry.inProgress {
			return "", false, domain.ErrIdempotencyKeyInUse
		}
		if entry.reqHash != reqHash {
			return "", false, domain.ErrIdempotencyKeyReused
		}
		return entry.orderID, true, nil
	}

	s.entries[ck] = idempotencyEntry{
		reqHash:    reqHash,
		inProgress: true,
		expiresAt:  now.Add(idempotencyTTL),
	}
	return "", false, nil
}

func (s *InMemoryIdempotencyStore) Complete(scope, key, orderID string, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()

	ck := idempotencyCompositeKey{scope: scope, key: key}
	entry, exists := s.entries[ck]
	if !exists {
		return
	}
	entry.orderID = orderID
	entry.inProgress = false
	entry.expiresAt = now.Add(idempotencyTTL)
	s.entries[ck] = entry
}

func (s *InMemoryIdempotencyStore) Release(scope, key string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	delete(s.entries, idempotencyCompositeKey{scope: scope, key: key})
}
