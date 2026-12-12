package internal_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/gulmix/orders/internal"
	ordersv1 "github.com/gulmix/orders/internal/api/orders/v1"
	"github.com/gulmix/orders/internal/auth"
	grpcOrderCtrl "github.com/gulmix/orders/internal/controllers/grpc/order"
	healthController "github.com/gulmix/orders/internal/controllers/http/health"
	orderController "github.com/gulmix/orders/internal/controllers/http/order"
	"github.com/gulmix/orders/internal/controllers/http/response"
	domain "github.com/gulmix/orders/internal/models/order"
	orderRepo "github.com/gulmix/orders/internal/repositories/order"
	orderService "github.com/gulmix/orders/internal/services/order"
)

type apiErrorEnvelope struct {
	Error struct {
		Code      string                 `json:"code"`
		Message   string                 `json:"message"`
		RequestID string                 `json:"request_id"`
		Details   []response.ErrorDetail `json:"details"`
	} `json:"error"`
}

func testSupportCtx() context.Context {
	return auth.WithPrincipal(context.Background(), auth.Principal{
		Subject: "support_test",
		Role:    auth.RoleSupport,
	})
}

func setupAppWithDeps() (http.Handler, *orderService.Service, *orderRepo.Repository, *grpcOrderCtrl.Controller) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	health := healthController.NewController()
	repo := orderRepo.NewRepository()
	svc := orderService.NewService(repo)
	httpCtrl := orderController.NewController(svc)
	grpcCtrl := grpcOrderCtrl.NewController(svc)
	return withSupportPrincipal(internal.InitRoutes(logger, health, httpCtrl, nil)), svc, repo, grpcCtrl
}

// 1. Главный тест идемпотентности: 50 горутин одновременно шлют POST /v1/orders с одним ключом.
func TestIdempotency_50ConcurrentRequests(t *testing.T) {
	app, svc, _, _ := setupAppWithDeps()

	const workers = 50
	payload := `{"customer_id":"cust_race","items":[{"sku":"book","qty":2,"price_cents":1500}]}`
	key := "idem-concurrent-key-50"

	start := make(chan struct{})
	var wg sync.WaitGroup
	statuses := make([]int, workers)
	ids := make([]string, workers)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start

			req := httptest.NewRequest(http.MethodPost, "/v1/orders", strings.NewReader(payload))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Idempotency-Key", key)
			rec := httptest.NewRecorder()
			app.ServeHTTP(rec, req)

			statuses[idx] = rec.Code
			if rec.Code == http.StatusCreated {
				var ord orderController.OrderResponse
				if err := json.Unmarshal(rec.Body.Bytes(), &ord); err == nil {
					ids[idx] = ord.ID
				}
			}
		}(i)
	}

	close(start)
	wg.Wait()

	// В хранилище ровно один заказ.
	orders, _, err := svc.List(testSupportCtx(), "cust_race", 100, "")
	if err != nil {
		t.Fatalf("svc.List failed: %v", err)
	}
	if len(orders) != 1 {
		t.Fatalf("expected exactly 1 order in storage, got %d", len(orders))
	}
	wantID := orders[0].ID

	createdCount := 0
	for i, code := range statuses {
		if code != http.StatusCreated && code != http.StatusConflict {
			t.Errorf("worker %d: unexpected status %d (want 201 or 409)", i, code)
		}
		if code == http.StatusCreated {
			createdCount++
			if ids[i] != wantID {
				t.Errorf("worker %d: got order id %q, want %q", i, ids[i], wantID)
			}
		}
	}
	if createdCount == 0 {
		t.Fatal("expected at least one 201 Created response")
	}
}

// 2. Все сценарии Idempotency-Key: повтор, другое тело, TTL 24ч, невалидный ключ,
// несохранение 422, освобождение при панике и кросс-протокольность HTTP <-> gRPC.
func TestIdempotency_ScenariosAndCrossProtocol(t *testing.T) {
	app, svc, _, grpcCtrl := setupAppWithDeps()

	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	svc.SetClock(func() time.Time { return now })

	t.Run("invalid keys return 400", func(t *testing.T) {
		badKeys := []string{
			"",
			strings.Repeat("a", 256),
			"bad\nkey",
			"ключ-не-ascii",
		}
		payload := `{"customer_id":"c1","items":[{"sku":"s","qty":1,"price_cents":10}]}`
		for _, k := range badKeys {
			req := httptest.NewRequest(http.MethodPost, "/v1/orders", strings.NewReader(payload))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Idempotency-Key", k)
			rec := httptest.NewRecorder()
			app.ServeHTTP(rec, req)

			if rec.Code != http.StatusBadRequest {
				t.Errorf("key %q: status = %d, want 400", k, rec.Code)
			}
			var env apiErrorEnvelope
			_ = json.Unmarshal(rec.Body.Bytes(), &env)
			if env.Error.Code != response.CodeInvalidIdempotencyKey {
				t.Errorf("key %q: code = %q, want %q", k, env.Error.Code, response.CodeInvalidIdempotencyKey)
			}
		}
	})

	t.Run("422 validation error is NOT saved, retry with fixed body succeeds", func(t *testing.T) {
		key := "retry-after-422"
		badPayload := `{"customer_id":"","items":[{"sku":"book","qty":0,"price_cents":-5}]}`
		req1 := httptest.NewRequest(http.MethodPost, "/v1/orders", strings.NewReader(badPayload))
		req1.Header.Set("Content-Type", "application/json")
		req1.Header.Set("Idempotency-Key", key)
		rec1 := httptest.NewRecorder()
		app.ServeHTTP(rec1, req1)

		if rec1.Code != http.StatusUnprocessableEntity {
			t.Fatalf("expected 422, got %d", rec1.Code)
		}

		// Повтор с тем же ключом и исправленным телом должен создать заказ (201)
		goodPayload := `{"customer_id":"cust_fix","items":[{"sku":"book","qty":1,"price_cents":100}]}`
		req2 := httptest.NewRequest(http.MethodPost, "/v1/orders", strings.NewReader(goodPayload))
		req2.Header.Set("Content-Type", "application/json")
		req2.Header.Set("Idempotency-Key", key)
		rec2 := httptest.NewRecorder()
		app.ServeHTTP(rec2, req2)

		if rec2.Code != http.StatusCreated {
			t.Fatalf("expected 201 after fixing payload, got %d: %s", rec2.Code, rec2.Body.String())
		}
		if rec2.Header().Get("Idempotent-Replayed") != "" {
			t.Errorf("first successful create must not have Idempotent-Replayed header")
		}
	})

	t.Run("replay, reused with different body, TTL 24h, and HTTP->gRPC cross-protocol", func(t *testing.T) {
		key := "cross-proto-key"
		payload1 := `{"customer_id":"cust_cp","items":[{"sku":"book","qty":2,"price_cents":500}]}`
		// То же смысловое тело с другим форматированием JSON
		payloadSameMeaning := `{ "items": [ { "price_cents": 500, "sku": "book", "qty": 2 } ], "customer_id": "cust_cp" }`

		req1 := httptest.NewRequest(http.MethodPost, "/v1/orders", strings.NewReader(payload1))
		req1.Header.Set("Content-Type", "application/json")
		req1.Header.Set("Idempotency-Key", key)
		rec1 := httptest.NewRecorder()
		app.ServeHTTP(rec1, req1)
		if rec1.Code != http.StatusCreated {
			t.Fatalf("initial POST status = %d, want 201", rec1.Code)
		}
		var ord1 orderController.OrderResponse
		_ = json.Unmarshal(rec1.Body.Bytes(), &ord1)

		// Повтор по HTTP с тем же смыслом тела -> Idempotent-Replayed: true, тот же id и Location
		req2 := httptest.NewRequest(http.MethodPost, "/v1/orders", strings.NewReader(payloadSameMeaning))
		req2.Header.Set("Content-Type", "application/json")
		req2.Header.Set("Idempotency-Key", key)
		rec2 := httptest.NewRecorder()
		app.ServeHTTP(rec2, req2)
		if rec2.Code != http.StatusCreated {
			t.Fatalf("replay POST status = %d, want 201", rec2.Code)
		}
		if rec2.Header().Get("Idempotent-Replayed") != "true" {
			t.Errorf("expected Idempotent-Replayed: true, got %q", rec2.Header().Get("Idempotent-Replayed"))
		}
		if rec2.Header().Get("Location") != "/v1/orders/"+ord1.ID {
			t.Errorf("Location = %q, want %q", rec2.Header().Get("Location"), "/v1/orders/"+ord1.ID)
		}
		var ord2 orderController.OrderResponse
		_ = json.Unmarshal(rec2.Body.Bytes(), &ord2)
		if ord2.ID != ord1.ID {
			t.Errorf("replayed ID = %q, want %q", ord2.ID, ord1.ID)
		}

		// Повтор с ДРУГИМ телом -> 422 idempotency_key_reused
		diffPayload := `{"customer_id":"cust_cp","items":[{"sku":"book","qty":3,"price_cents":500}]}`
		req3 := httptest.NewRequest(http.MethodPost, "/v1/orders", strings.NewReader(diffPayload))
		req3.Header.Set("Content-Type", "application/json")
		req3.Header.Set("Idempotency-Key", key)
		rec3 := httptest.NewRecorder()
		app.ServeHTTP(rec3, req3)
		if rec3.Code != http.StatusUnprocessableEntity {
			t.Fatalf("reused key status = %d, want 422", rec3.Code)
		}
		var env3 apiErrorEnvelope
		_ = json.Unmarshal(rec3.Body.Bytes(), &env3)
		if env3.Error.Code != response.CodeIdempotencyKeyReused {
			t.Errorf("code = %q, want %q", env3.Error.Code, response.CodeIdempotencyKeyReused)
		}

		// Кросс-протокольность: тот же request_id по gRPC с тем же телом возвращает тот же заказ
		grpcResp, err := grpcCtrl.CreateOrder(testSupportCtx(), &ordersv1.CreateOrderRequest{
			CustomerId: "cust_cp",
			Items:      []*ordersv1.Item{{Sku: "book", Qty: 2, PriceCents: 500}},
			RequestId:  key,
		})
		if err != nil {
			t.Fatalf("gRPC replay CreateOrder failed: %v", err)
		}
		if grpcResp.GetOrder().GetId() != ord1.ID {
			t.Errorf("gRPC replayed order ID = %q, want %q", grpcResp.GetOrder().GetId(), ord1.ID)
		}

		// gRPC с тем же request_id, но другим телом -> InvalidArgument
		_, err = grpcCtrl.CreateOrder(testSupportCtx(), &ordersv1.CreateOrderRequest{
			CustomerId: "cust_cp",
			Items:      []*ordersv1.Item{{Sku: "other", Qty: 1, PriceCents: 500}},
			RequestId:  key,
		})
		if status.Code(err) != codes.InvalidArgument {
			t.Errorf("gRPC reused key code = %v, want InvalidArgument", status.Code(err))
		}

		// Сдвигаем часы на 24 часа + 1 секунду -> ключ истёк и создаёт новый заказ
		now = now.Add(24*time.Hour + time.Second)
		req4 := httptest.NewRequest(http.MethodPost, "/v1/orders", strings.NewReader(payload1))
		req4.Header.Set("Content-Type", "application/json")
		req4.Header.Set("Idempotency-Key", key)
		rec4 := httptest.NewRecorder()
		app.ServeHTTP(rec4, req4)
		if rec4.Code != http.StatusCreated {
			t.Fatalf("expired key POST status = %d, want 201", rec4.Code)
		}
		var ord4 orderController.OrderResponse
		_ = json.Unmarshal(rec4.Body.Bytes(), &ord4)
		if ord4.ID == ord1.ID {
			t.Errorf("expected new order ID after 24h TTL expiration, got same %q", ord4.ID)
		}
	})

	t.Run("panic releases in-progress idempotency lock", func(t *testing.T) {
		panicOnce := true
		svc.SetIDGenerator(func() string {
			if panicOnce {
				panicOnce = false
				panic("boom during order creation")
			}
			return "ord_after_panic"
		})
		defer svc.SetIDGenerator(func() string { return fmt.Sprintf("ord_%d", time.Now().UnixNano()) })

		key := "panic-release-key"
		payload := `{"customer_id":"cust_p","items":[{"sku":"x","qty":1,"price_cents":10}]}`

		req1 := httptest.NewRequest(http.MethodPost, "/v1/orders", strings.NewReader(payload))
		req1.Header.Set("Content-Type", "application/json")
		req1.Header.Set("Idempotency-Key", key)
		rec1 := httptest.NewRecorder()
		app.ServeHTTP(rec1, req1)
		if rec1.Code != http.StatusInternalServerError {
			t.Fatalf("expected 500 on panic, got %d", rec1.Code)
		}

		// Повтор НЕ должен залипнуть в 409 — должен создать заказ (201)
		req2 := httptest.NewRequest(http.MethodPost, "/v1/orders", strings.NewReader(payload))
		req2.Header.Set("Content-Type", "application/json")
		req2.Header.Set("Idempotency-Key", key)
		rec2 := httptest.NewRecorder()
		app.ServeHTTP(rec2, req2)
		if rec2.Code != http.StatusCreated {
			t.Fatalf("expected 201 after panic lock release, got %d: %s", rec2.Code, rec2.Body.String())
		}
	})
}

// 3. Главный тест курсорной пагинации: 95 заказов по 10 при одновременной записи новых,
// плюс одинаковый created_at на границе страниц.
func TestCursorPagination_95OrdersUnderWritesAndEqualTimestamps(t *testing.T) {
	t.Run("95 orders paged by 10 with concurrent inserts between pages", func(t *testing.T) {
		app, svc, _, grpcCtrl := setupAppWithDeps()

		baseTime := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
		var seq atomic.Int64
		svc.SetClock(func() time.Time {
			return baseTime.Add(time.Duration(seq.Load()) * time.Second)
		})
		svc.SetIDGenerator(func() string {
			n := seq.Add(1)
			return fmt.Sprintf("ord_%04d", n)
		})

		originalIDs := make([]string, 0, 95)
		for i := 0; i < 95; i++ {
			ord, err := svc.Create(testSupportCtx(), "cust_page", []domain.Item{{SKU: "item", Qty: 1, PriceCents: 100}})
			if err != nil {
				t.Fatalf("create order %d: %v", i, err)
			}
			originalIDs = append(originalIDs, ord.ID)
		}
		// Ожидаемый порядок: created_at DESC, id DESC -> обратный порядку создания
		slices.Reverse(originalIDs)

		var collected []string
		cursor := ""
		pages := 0

		for {
			url := "/v1/orders?customer_id=cust_page&limit=10"
			if cursor != "" {
				url += "&cursor=" + cursor
			}
			req := httptest.NewRequest(http.MethodGet, url, nil)
			rec := httptest.NewRecorder()
			app.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("page %d: status = %d, body = %s", pages, rec.Code, rec.Body.String())
			}

			var page orderController.ListOrdersResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
				t.Fatalf("decode page %d: %v", pages, err)
			}
			for _, o := range page.Data {
				collected = append(collected, o.ID)
			}
			pages++

			// Между запросами страниц добавляем новые заказы — они НЕ должны сдвинуть курсор!
			if _, err := svc.Create(testSupportCtx(), "cust_page", []domain.Item{{SKU: "new", Qty: 1, PriceCents: 50}}); err != nil {
				t.Fatalf("concurrent insert failed: %v", err)
			}

			if page.NextCursor == nil {
				// Проверяем, что в JSON явно null
				if !strings.Contains(rec.Body.String(), `"next_cursor":null`) {
					t.Errorf("last page must contain explicit \"next_cursor\":null, got: %s", rec.Body.String())
				}
				break
			}
			cursor = *page.NextCursor
		}

		if len(collected) != 95 {
			t.Fatalf("collected %d orders, want 95", len(collected))
		}
		if !slices.Equal(collected, originalIDs) {
			t.Fatalf("collected order IDs do not match original 95 in DESC order")
		}

		// Проверяем gRPC ListOrders + неверный токен -> InvalidArgument
		grpcList, err := grpcCtrl.ListOrders(testSupportCtx(), &ordersv1.ListOrdersRequest{
			CustomerId: "cust_page",
			PageSize:   10,
		})
		if err != nil {
			t.Fatalf("gRPC ListOrders failed: %v", err)
		}
		if len(grpcList.GetOrders()) != 10 || grpcList.GetNextPageToken() == "" {
			t.Errorf("unexpected gRPC ListOrders page: len=%d next=%q", len(grpcList.GetOrders()), grpcList.GetNextPageToken())
		}
		_, err = grpcCtrl.ListOrders(testSupportCtx(), &ordersv1.ListOrdersRequest{
			PageToken: "!!!not-base64!!!",
		})
		if status.Code(err) != codes.InvalidArgument {
			t.Errorf("gRPC invalid page_token code = %v, want InvalidArgument", status.Code(err))
		}
	})

	t.Run("identical created_at tie-breaker across page boundary", func(t *testing.T) {
		app, svc, _, _ := setupAppWithDeps()

		fixedTime := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
		svc.SetClock(func() time.Time { return fixedTime })
		var seq atomic.Int64
		svc.SetIDGenerator(func() string {
			return fmt.Sprintf("ord_%03d", seq.Add(1))
		})

		const total = 15
		wantIDs := make([]string, 0, total)
		for i := 0; i < total; i++ {
			ord, err := svc.Create(testSupportCtx(), "cust_same_ts", []domain.Item{{SKU: "item", Qty: 1, PriceCents: 10}})
			if err != nil {
				t.Fatalf("create %d: %v", i, err)
			}
			wantIDs = append(wantIDs, ord.ID)
		}
		slices.Reverse(wantIDs) // при равном created_at сортировка по id DESC

		var gotIDs []string
		cursor := ""
		for {
			url := "/v1/orders?customer_id=cust_same_ts&limit=4"
			if cursor != "" {
				url += "&cursor=" + cursor
			}
			rec := httptest.NewRecorder()
			app.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, url, nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
			}
			var page orderController.ListOrdersResponse
			_ = json.Unmarshal(rec.Body.Bytes(), &page)
			for _, o := range page.Data {
				gotIDs = append(gotIDs, o.ID)
			}
			if page.NextCursor == nil {
				break
			}
			cursor = *page.NextCursor
		}

		if !slices.Equal(gotIDs, wantIDs) {
			t.Fatalf("got IDs %v, want %v", gotIDs, wantIDs)
		}
	})

	t.Run("invalid cursor, cross-customer cursor, and limit validation", func(t *testing.T) {
		app, svc, _, _ := setupAppWithDeps()
		_, _ = svc.Create(testSupportCtx(), "cust_a", []domain.Item{{SKU: "a", Qty: 1, PriceCents: 10}})
		_, _ = svc.Create(testSupportCtx(), "cust_a", []domain.Item{{SKU: "b", Qty: 1, PriceCents: 10}})

		// Битый курсор -> 400 invalid_cursor
		recBad := httptest.NewRecorder()
		app.ServeHTTP(recBad, httptest.NewRequest(http.MethodGet, "/v1/orders?cursor=broken-cursor", nil))
		if recBad.Code != http.StatusBadRequest {
			t.Fatalf("bad cursor status = %d, want 400", recBad.Code)
		}
		var env apiErrorEnvelope
		_ = json.Unmarshal(recBad.Body.Bytes(), &env)
		if env.Error.Code != response.CodeInvalidCursor {
			t.Errorf("code = %q, want %q", env.Error.Code, response.CodeInvalidCursor)
		}

		// Курсор от cust_a, переданный с customer_id=cust_b -> 400 invalid_cursor
		recPage := httptest.NewRecorder()
		app.ServeHTTP(recPage, httptest.NewRequest(http.MethodGet, "/v1/orders?customer_id=cust_a&limit=1", nil))
		var page orderController.ListOrdersResponse
		_ = json.Unmarshal(recPage.Body.Bytes(), &page)
		if page.NextCursor == nil {
			t.Fatal("expected non-nil next_cursor for cust_a")
		}
		recCross := httptest.NewRecorder()
		app.ServeHTTP(recCross, httptest.NewRequest(http.MethodGet, "/v1/orders?customer_id=cust_b&cursor="+*page.NextCursor, nil))
		if recCross.Code != http.StatusBadRequest {
			t.Fatalf("cross-customer cursor status = %d, want 400", recCross.Code)
		}

		// Нечисловой limit -> 400
		recNaN := httptest.NewRecorder()
		app.ServeHTTP(recNaN, httptest.NewRequest(http.MethodGet, "/v1/orders?limit=abc", nil))
		if recNaN.Code != http.StatusBadRequest {
			t.Errorf("non-int limit status = %d, want 400", recNaN.Code)
		}

		// limit вне диапазона -> 422 с details по полю limit
		for _, lim := range []string{"0", "-5", "101"} {
			recOut := httptest.NewRecorder()
			app.ServeHTTP(recOut, httptest.NewRequest(http.MethodGet, "/v1/orders?limit="+lim, nil))
			if recOut.Code != http.StatusUnprocessableEntity {
				t.Errorf("limit=%s: status = %d, want 422", lim, recOut.Code)
			}
			var e apiErrorEnvelope
			_ = json.Unmarshal(recOut.Body.Bytes(), &e)
			if len(e.Error.Details) != 1 || e.Error.Details[0].Field != "limit" {
				t.Errorf("limit=%s: expected details on field limit, got %+v", lim, e.Error.Details)
			}
		}
	})
}

// 4. Единый JSON-формат ошибок для 422 (все нарушения), 404 (неизвестный путь),
// 405 (+ Allow), 413 (большое тело) и отсутствие details когда пусто.
func TestUnifiedJSONErrors(t *testing.T) {
	app, _, _, _ := setupAppWithDeps()

	t.Run("422 collects ALL validation violations in details", func(t *testing.T) {
		payload := `{"customer_id":"","items":[{"sku":"a","qty":0,"price_cents":-10},{"sku":"b","qty":-2,"price_cents":5}]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/orders", strings.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)

		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d, want 422", rec.Code)
		}
		var env apiErrorEnvelope
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
			t.Fatalf("decode error envelope: %v", err)
		}
		if len(env.Error.Details) != 4 {
			t.Fatalf("expected 4 field violations, got %d: %+v", len(env.Error.Details), env.Error.Details)
		}
	})

	t.Run("unknown route returns JSON 404 without details field", func(t *testing.T) {
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/does-not-exist", nil))

		if rec.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want 404", rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Errorf("Content-Type = %q, want application/json", ct)
		}
		if strings.Contains(rec.Body.String(), `"details"`) {
			t.Errorf("empty details must be omitted from JSON: %s", rec.Body.String())
		}
		var env apiErrorEnvelope
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
			t.Fatalf("not valid JSON: %v", err)
		}
		if env.Error.Code != response.CodeNotFound {
			t.Errorf("code = %q, want %q", env.Error.Code, response.CodeNotFound)
		}
	})

	t.Run("wrong method returns JSON 405 with Allow header", func(t *testing.T) {
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/v1/orders", nil))

		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("status = %d, want 405", rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Errorf("Content-Type = %q, want application/json", ct)
		}
		if allow := rec.Header().Get("Allow"); allow == "" {
			t.Errorf("expected Allow header on 405 response")
		}
		var env apiErrorEnvelope
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
			t.Fatalf("not valid JSON: %v", err)
		}
		if env.Error.Code != response.CodeMethodNotAllowed {
			t.Errorf("code = %q, want %q", env.Error.Code, response.CodeMethodNotAllowed)
		}
	})

	t.Run("body > 1MB returns JSON 413 payload_too_large", func(t *testing.T) {
		huge := bytes.NewBufferString(`{"customer_id":"c1","items":[{"sku":"`)
		huge.WriteString(strings.Repeat("x", 1048576+100))
		huge.WriteString(`","qty":1,"price_cents":10}]}`)

		req := httptest.NewRequest(http.MethodPost, "/v1/orders", huge)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)

		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("status = %d, want 413. Body: %s", rec.Code, rec.Body.String())
		}
		var env apiErrorEnvelope
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
			t.Fatalf("not valid JSON: %v", err)
		}
		if env.Error.Code != response.CodePayloadTooLarge {
			t.Errorf("code = %q, want %q", env.Error.Code, response.CodePayloadTooLarge)
		}
	})
}
