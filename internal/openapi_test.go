package internal_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers/gorillamux"

	orderController "github.com/gulmix/orders/internal/controllers/http/order"
)

func loadOpenAPIDoc(t *testing.T) *openapi3.T {
	t.Helper()

	specPath := filepath.Join("..", "api", "openapi.yaml")
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromFile(specPath)
	if err != nil {
		t.Fatalf("failed to load %s: %v", specPath, err)
	}
	if err := doc.Validate(context.Background()); err != nil {
		t.Fatalf("OpenAPI spec is invalid: %v", err)
	}
	// Серверы в тесте локальные (httptest), сбрасываем host-привязку для роутера.
	doc.Servers = nil
	return doc
}

func TestOpenAPI_ContractConformance(t *testing.T) {
	doc := loadOpenAPIDoc(t)
	router, err := gorillamux.NewRouter(doc)
	if err != nil {
		t.Fatalf("failed to build OpenAPI router: %v", err)
	}

	app := setupTestApp()

	validateExchange := func(t *testing.T, method, target, body string, wantStatus int) *httptest.ResponseRecorder {
		t.Helper()

		var bodyReader io.Reader
		if body != "" {
			bodyReader = bytes.NewBufferString(body)
		}
		req := httptest.NewRequest(method, target, bodyReader)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}

		// Копия запроса для валидации входа (тело будет прочитано хендлером).
		reqForValidation := req.Clone(context.Background())
		if body != "" {
			reqForValidation.Body = io.NopCloser(strings.NewReader(body))
		}

		route, pathParams, err := router.FindRoute(reqForValidation)
		if err != nil {
			t.Fatalf("route not found in OpenAPI for %s %s: %v", method, target, err)
		}

		reqInput := &openapi3filter.RequestValidationInput{
			Request:    reqForValidation,
			PathParams: pathParams,
			Route:      route,
		}
		if err := openapi3filter.ValidateRequest(context.Background(), reqInput); err != nil {
			t.Fatalf("request %s %s failed OpenAPI validation: %v", method, target, err)
		}

		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)

		if rec.Code != wantStatus {
			t.Fatalf("%s %s: status = %d, want %d. Body: %s", method, target, rec.Code, wantStatus, rec.Body.String())
		}

		respInput := &openapi3filter.ResponseValidationInput{
			RequestValidationInput: reqInput,
			Status:                 rec.Code,
			Header:                 rec.Header(),
			Body:                   io.NopCloser(bytes.NewReader(rec.Body.Bytes())),
			Options: &openapi3filter.Options{
				IncludeResponseStatus: true,
			},
		}
		if err := openapi3filter.ValidateResponse(context.Background(), respInput); err != nil {
			t.Fatalf("response for %s %s failed OpenAPI validation: %v\nBody: %s", method, target, err, rec.Body.String())
		}

		return rec
	}

	t.Run("GET /healthz", func(t *testing.T) {
		validateExchange(t, http.MethodGet, "/healthz", "", http.StatusOK)
	})

	var createdID string
	t.Run("POST /v1/orders", func(t *testing.T) {
		payload := `{"customer_id":"cust_1","items":[{"sku":"book","qty":2,"price_cents":1500}]}`
		rec := validateExchange(t, http.MethodPost, "/v1/orders", payload, http.StatusCreated)

		var ord orderController.OrderResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &ord); err != nil {
			t.Fatalf("decode order: %v", err)
		}
		createdID = ord.ID

		if got := rec.Header().Get("Location"); got != "/v1/orders/"+createdID {
			t.Errorf("Location = %q, want %q", got, "/v1/orders/"+createdID)
		}
		if rec.Header().Get("Deprecation") != "" {
			t.Errorf("unexpected Deprecation header on /v1/orders: %q", rec.Header().Get("Deprecation"))
		}
	})

	t.Run("GET /v1/orders/{id}", func(t *testing.T) {
		validateExchange(t, http.MethodGet, "/v1/orders/"+createdID, "", http.StatusOK)
	})

	t.Run("GET /v1/orders", func(t *testing.T) {
		validateExchange(t, http.MethodGet, "/v1/orders", "", http.StatusOK)
	})

	t.Run("GET /v1/orders/{id} not found", func(t *testing.T) {
		validateExchange(t, http.MethodGet, "/v1/orders/ord_missing", "", http.StatusNotFound)
	})

	t.Run("POST /orders legacy deprecation headers", func(t *testing.T) {
		payload := `{"customer_id":"cust_legacy","items":[{"sku":"pen","qty":1,"price_cents":200}]}`
		rec := validateExchange(t, http.MethodPost, "/orders", payload, http.StatusCreated)
		assertDeprecationHeaders(t, rec.Header())

		var ord orderController.OrderResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &ord); err != nil {
			t.Fatalf("decode legacy order: %v", err)
		}

		recGet := validateExchange(t, http.MethodGet, "/orders/"+ord.ID, "", http.StatusOK)
		assertDeprecationHeaders(t, recGet.Header())
	})
}

func assertDeprecationHeaders(t *testing.T, h http.Header) {
	t.Helper()

	dep := h.Get("Deprecation")
	if !strings.HasPrefix(dep, "@") || len(dep) < 2 {
		t.Errorf("Deprecation header = %q, want @<unix-timestamp>", dep)
	}

	sunset := h.Get("Sunset")
	if _, err := time.Parse(http.TimeFormat, sunset); err != nil {
		t.Errorf("Sunset header = %q is not valid HTTP-date: %v", sunset, err)
	}

	link := h.Get("Link")
	wantLink := `</v1/orders>; rel="successor-version"`
	if link != wantLink {
		t.Errorf("Link header = %q, want %q", link, wantLink)
	}
}
