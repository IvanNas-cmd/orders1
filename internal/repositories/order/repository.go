// Package order — хранилище заказов.
//
// В Модулях 0–4 это структура в памяти с отсортированным индексом по (created_at DESC, id DESC)
// для курсорной пагинации за O(log N + limit). В Модуле 5 на её место встанет Postgres.
package order

import (
	"cmp"
	"slices"
	"sync"
	"time"

	domain "github.com/gulmix/orders/internal/models/order"
)

var ErrNotFound = domain.ErrNotFound

type Repository struct {
	mu     sync.RWMutex
	orders map[string]domain.Order
	// sorted хранит заказы в порядке created_at DESC, id DESC.
	sorted []domain.Order
}

func NewRepository() *Repository {
	return &Repository{
		orders: make(map[string]domain.Order),
	}
}

func (r *Repository) Save(o domain.Order) {
	r.mu.Lock()
	defer r.mu.Unlock()

	cloned := o.Clone()
	prev, existed := r.orders[cloned.ID]
	r.orders[cloned.ID] = cloned

	if existed {
		if idx, found := r.findInSorted(prev.CreatedAt, prev.ID); found {
			if prev.CreatedAt.Equal(cloned.CreatedAt) {
				r.sorted[idx] = cloned
				return
			}
			r.sorted = slices.Delete(r.sorted, idx, idx+1)
		}
	}

	pos, _ := r.findInSorted(cloned.CreatedAt, cloned.ID)
	r.sorted = slices.Insert(r.sorted, pos, cloned)
}

func (r *Repository) GetByID(id string) (domain.Order, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	o, ok := r.orders[id]
	if !ok {
		return domain.Order{}, domain.ErrNotFound
	}
	return o.Clone(), nil
}

// List возвращает страницу заказов в порядке created_at DESC, id DESC и признак наличия следующей страницы.
func (r *Repository) List(filter domain.ListFilter) ([]domain.Order, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	start := 0
	if filter.HasCursor {
		pos, found := r.findInSorted(filter.CursorCreatedAt, filter.CursorID)
		if found {
			start = pos + 1
		} else {
			start = pos
		}
	}

	limit := filter.Limit
	if limit <= 0 {
		limit = 20
	}

	res := make([]domain.Order, 0, limit)
	hasMore := false

	for i := start; i < len(r.sorted); i++ {
		ord := r.sorted[i]
		if filter.CustomerID != "" && ord.CustomerID != filter.CustomerID {
			continue
		}
		if len(res) == limit {
			hasMore = true
			break
		}
		res = append(res, ord.Clone())
	}

	return res, hasMore
}

// findInSorted ищет позицию элемента (createdAt, id) в отсортированном по убыванию срезе.
func (r *Repository) findInSorted(createdAt time.Time, id string) (int, bool) {
	return slices.BinarySearchFunc(r.sorted, struct {
		t  time.Time
		id string
	}{t: createdAt, id: id}, func(a domain.Order, target struct {
		t  time.Time
		id string
	}) int {
		return compareOrderKeyDesc(a.CreatedAt, a.ID, target.t, target.id)
	})
}

// compareOrderKeyDesc сравнивает два ключа в порядке created_at DESC, id DESC.
// Возвращает -1, если a идёт раньше b (a новее или при равном времени a.id > b.id).
func compareOrderKeyDesc(aTime time.Time, aID string, bTime time.Time, bID string) int {
	if aTime.After(bTime) {
		return -1
	}
	if aTime.Before(bTime) {
		return 1
	}
	return cmp.Compare(bID, aID)
}
