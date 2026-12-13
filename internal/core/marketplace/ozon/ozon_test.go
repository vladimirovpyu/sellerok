package ozon_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sellerok/sellerok/internal/core/marketplace"
	"github.com/sellerok/sellerok/internal/core/marketplace/ozon"
)

// newTestClient собирает клиент, направленный на тестовый сервер.
func newTestClient(t *testing.T, handler http.Handler) *ozon.Client {
	t.Helper()

	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	client, err := ozon.New(
		marketplace.Credentials{ClientID: "client-1", APIKey: "api-key-1"},
		ozon.WithBaseURL(server.URL),
	)
	if err != nil {
		t.Fatalf("create client: %v", err)
	}

	return client
}

// TestNewValidatesCredentials проверяет обязательность учётных данных.
func TestNewValidatesCredentials(t *testing.T) {
	if _, err := ozon.New(marketplace.Credentials{APIKey: "k"}); err == nil {
		t.Error("missing client id must be rejected")
	}
	if _, err := ozon.New(marketplace.Credentials{ClientID: "c"}); err == nil {
		t.Error("missing api key must be rejected")
	}
}

// TestFetchOrdersSendsAuthHeadersAndNormalizes проверяет заголовки авторизации,
// адрес, тело запроса и нормализацию ответа в структуры ядра.
func TestFetchOrdersSendsAuthHeadersAndNormalizes(t *testing.T) {
	var (
		gotPath   string
		gotClient string
		gotAPIKey string
		gotBody   map[string]any
	)

	client := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotClient = r.Header.Get("Client-Id")
		gotAPIKey = r.Header.Get("Api-Key")

		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		if err := json.Unmarshal(body, &gotBody); err != nil {
			t.Errorf("request body is not JSON: %v", err)
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"cursor": "",
			"has_next": true,
			"postings": [{
				"posting_number": "3408-0001-1",
				"order_number": "3408-0001",
				"order_id": 6801,
				"status": "delivering",
				"in_process_at": "2026-01-02T10:00:00Z",
				"customer": {"name": "Пётр Петров", "address": {"address_tail": "Москва, ул. Ленина, 5"}},
				"products": [{
					"sku": 987654,
					"offer_id": "OFFER-1",
					"name": "Товар 1",
					"quantity": 2,
					"price": {"amount": "1299.50", "currency": "RUB"}
				}]
			}]
		}`))
	}))

	page, err := client.FetchOrders(context.Background(), marketplace.OrdersRequest{
		Since:  time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		To:     time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC),
		Offset: 0,
		Limit:  50,
	})
	if err != nil {
		t.Fatalf("FetchOrders: %v", err)
	}

	if gotPath != "/v4/posting/fbs/list" {
		t.Errorf("path = %q, want /v4/posting/fbs/list", gotPath)
	}
	if gotClient != "client-1" || gotAPIKey != "api-key-1" {
		t.Errorf("auth headers = (%q, %q), want (client-1, api-key-1)", gotClient, gotAPIKey)
	}

	// Тело запроса должно содержать фильтр по периоду и размер страницы.
	filter, ok := gotBody["filter"].(map[string]any)
	if !ok {
		t.Fatalf("request body has no filter: %v", gotBody)
	}
	if filter["since"] != "2026-01-01T00:00:00Z" || filter["to"] != "2026-01-03T00:00:00Z" {
		t.Errorf("filter period = (%v, %v)", filter["since"], filter["to"])
	}
	if gotBody["limit"] != float64(50) {
		t.Errorf("limit = %v, want 50", gotBody["limit"])
	}
	// v4 использует sort_dir (в верхнем регистре) вместо v3-поля dir.
	if gotBody["sort_dir"] != "ASC" {
		t.Errorf("sort_dir = %v, want ASC", gotBody["sort_dir"])
	}
	// offset в v4 отсутствует: отправка его привела бы к ошибке API.
	if _, present := gotBody["offset"]; present {
		t.Errorf("v4 request must not carry offset, body = %v", gotBody)
	}
	// Пустой курсор не отправляется: выборка начинается с начала.
	if _, present := gotBody["cursor"]; present {
		t.Errorf("empty cursor must be omitted, body = %v", gotBody)
	}

	if len(page.Orders) != 1 {
		t.Fatalf("orders = %d, want 1", len(page.Orders))
	}

	order := page.Orders[0]
	if order.ExternalID != "3408-0001-1" {
		t.Errorf("external id = %q", order.ExternalID)
	}
	if order.Status != marketplace.OrderStatusShipped {
		t.Errorf("status = %q, want %q (delivering -> shipped)", order.Status, marketplace.OrderStatusShipped)
	}
	if order.CustomerName != "Пётр Петров" {
		t.Errorf("customer = %q", order.CustomerName)
	}
	if order.DeliveryAddress != "Москва, ул. Ленина, 5" {
		t.Errorf("address = %q", order.DeliveryAddress)
	}
	if !order.PlacedAt.Equal(time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)) {
		t.Errorf("placed_at = %v", order.PlacedAt)
	}

	// Сумма заказа собирается из позиций: 1299.50 * 2 = 2599.00.
	if order.TotalAmount != 2599.00 {
		t.Errorf("total = %v, want 2599.00", order.TotalAmount)
	}
	if order.Currency != "RUB" {
		t.Errorf("currency = %q, want RUB", order.Currency)
	}

	if len(order.Items) != 1 {
		t.Fatalf("items = %d, want 1", len(order.Items))
	}
	item := order.Items[0]
	if item.SKU != "OFFER-1" || item.Quantity != 2 || item.UnitPrice != 1299.50 {
		t.Errorf("item = %+v", item)
	}
	if item.ExternalItemID != "987654" {
		t.Errorf("item external id = %q, want 987654 (sku)", item.ExternalItemID)
	}

	// Цена приходит строкой — она должна быть разобрана, а не потеряна.
	if item.TotalPrice != 2599.00 {
		t.Errorf("item total = %v, want 2599.00", item.TotalPrice)
	}

	// raw_data обязан сохранить оригинальный JSON (SPEC.md, раздел 3.4).
	var rawOrder map[string]any
	if err := json.Unmarshal(order.RawData, &rawOrder); err != nil {
		t.Fatalf("order RawData is not valid JSON: %v", err)
	}
	if rawOrder["posting_number"] != "3408-0001-1" {
		t.Errorf("order RawData lost content: %v", rawOrder)
	}

	if !page.HasMore {
		t.Error("HasMore must be true when has_next is true")
	}
	// Ozon v4 не поддерживает offset-навигацию: продолжение задаётся курсором,
	// поэтому NextOffset не используется и всегда равен нулю.
	if page.NextOffset != 0 {
		t.Errorf("NextOffset = %d, want 0 (v4 paginates by cursor)", page.NextOffset)
	}
}

// TestFetchOrdersStatusMapping проверяет покрытие ключевых статусов Ozon.
func TestFetchOrdersStatusMapping(t *testing.T) {
	cases := []struct {
		status string
		want   marketplace.OrderStatus
	}{
		{"awaiting_deliver", marketplace.OrderStatusAssembling},
		{"awaiting_packaging", marketplace.OrderStatusAssembling},
		{"delivering", marketplace.OrderStatusShipped},
		{"delivered", marketplace.OrderStatusDelivered},
		{"cancelled", marketplace.OrderStatusCancelled},
		{"returned", marketplace.OrderStatusReturned},
		{"some_unknown_status", marketplace.OrderStatusCreated},
	}

	for _, tc := range cases {
		t.Run(tc.status, func(t *testing.T) {
			body := `{"has_next":false,"cursor":"","postings":[{"posting_number":"P-1","status":"` +
				tc.status + `","in_process_at":"2026-01-02T10:00:00Z","products":[]}]}`

			client := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(body))
			}))

			page, err := client.FetchOrders(context.Background(), marketplace.OrdersRequest{Limit: 1})
			if err != nil {
				t.Fatalf("FetchOrders: %v", err)
			}
			if len(page.Orders) != 1 {
				t.Fatalf("orders = %d, want 1", len(page.Orders))
			}
			if page.Orders[0].Status != tc.want {
				t.Errorf("status %q mapped to %q, want %q", tc.status, page.Orders[0].Status, tc.want)
			}
		})
	}
}

// TestFetchOrdersUnparseableDateFallsBack проверяет, что некорректная дата
// не роняет страницу целиком.
func TestFetchOrdersUnparseableDateFallsBack(t *testing.T) {
	client := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"has_next":false,"cursor":"","postings":[
			{"posting_number":"P-1","status":"created","in_process_at":"не-дата","shipment_date":"тоже-не-дата","products":[]}
		]}`))
	}))

	page, err := client.FetchOrders(context.Background(), marketplace.OrdersRequest{Limit: 1})
	if err != nil {
		t.Fatalf("FetchOrders must tolerate a bad date: %v", err)
	}
	if len(page.Orders) != 1 {
		t.Fatalf("orders = %d, want 1", len(page.Orders))
	}
	if page.Orders[0].PlacedAt.IsZero() {
		t.Error("PlacedAt must fall back to a usable time, not the zero value")
	}
}

// TestFetchStocksNormalizes проверяет нормализацию остатков по курсору.
func TestFetchStocksNormalizes(t *testing.T) {
	var gotBody map[string]any

	client := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &gotBody)

		if r.URL.Path != "/v4/product/info/stocks" {
			t.Errorf("path = %q, want /v4/product/info/stocks", r.URL.Path)
		}

		_, _ = w.Write([]byte(`{
			"cursor": "next-page-token",
			"items": [{
				"offer_id": "OFFER-STOCK",
				"product_id": 555,
				"stocks": [{
					"type": "fbs",
					"present": 10,
					"reserved": 3,
					"warehouse_ids": [42, 43],
					"sku": 777
				}]
			}],
			"total": 1
		}`))
	}))

	page, err := client.FetchStocks(context.Background(), marketplace.StocksRequest{Limit: 100})
	if err != nil {
		t.Fatalf("FetchStocks: %v", err)
	}

	// Пустой курсор не должен попадать в тело запроса.
	if _, present := gotBody["cursor"]; present {
		t.Errorf("empty cursor must be omitted, body = %v", gotBody)
	}

	if len(page.Stocks) != 1 {
		t.Fatalf("stocks = %d, want 1", len(page.Stocks))
	}

	stock := page.Stocks[0]
	if stock.ExternalProductID != "777" {
		t.Errorf("external product id = %q, want 777", stock.ExternalProductID)
	}
	if stock.SKU != "OFFER-STOCK" {
		t.Errorf("sku = %q, want OFFER-STOCK", stock.SKU)
	}
	if stock.ExternalWarehouseID != "42" {
		t.Errorf("warehouse = %q, want 42 (first of warehouse_ids)", stock.ExternalWarehouseID)
	}
	if stock.Quantity != 10 || stock.Reserved != 3 {
		t.Errorf("quantity/reserved = (%d,%d), want (10,3)", stock.Quantity, stock.Reserved)
	}
	if stock.Available != 7 {
		t.Errorf("available = %d, want 7 (present - reserved)", stock.Available)
	}
	if page.NextCursor != "next-page-token" || !page.HasMore {
		t.Errorf("pagination = (%q, %v)", page.NextCursor, page.HasMore)
	}

	var rawStock map[string]any
	if err := json.Unmarshal(stock.RawData, &rawStock); err != nil {
		t.Fatalf("stock RawData is not valid JSON: %v", err)
	}
	if rawStock["sku"] != float64(777) {
		t.Errorf("stock RawData lost content: %v", rawStock)
	}
}

// TestFetchStocksAvailableNeverNegative проверяет защиту от отрицательного
// доступного остатка (reserved > present).
func TestFetchStocksAvailableNeverNegative(t *testing.T) {
	client := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"cursor":"","items":[{"offer_id":"O","product_id":1,
			"stocks":[{"type":"fbs","present":1,"reserved":5,"warehouse_ids":[1],"sku":2}]}]}`))
	}))

	page, err := client.FetchStocks(context.Background(), marketplace.StocksRequest{})
	if err != nil {
		t.Fatalf("FetchStocks: %v", err)
	}
	if len(page.Stocks) != 1 {
		t.Fatalf("stocks = %d, want 1", len(page.Stocks))
	}
	if page.Stocks[0].Available != 0 {
		t.Errorf("available = %d, want 0 (clamped)", page.Stocks[0].Available)
	}
	if page.HasMore {
		t.Error("HasMore must be false when the cursor is empty")
	}
}

// TestRetryOnRateLimitHonorsRetryAfter проверяет повтор при 429 с учётом
// заголовка Retry-After и успешное завершение после повтора.
func TestRetryOnRateLimitHonorsRetryAfter(t *testing.T) {
	var attempts int32

	client := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if atomic.AddInt32(&attempts, 1) == 1 {
			// Минимальная допустимая задержка, чтобы тест был быстрым.
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"message":"rate limit"}`))

			return
		}

		_, _ = w.Write([]byte(`{"has_next":false,"cursor":"","postings":[]}`))
	}))

	if _, err := client.FetchOrders(context.Background(), marketplace.OrdersRequest{Limit: 1}); err != nil {
		t.Fatalf("FetchOrders must succeed after retry: %v", err)
	}
	if got := atomic.LoadInt32(&attempts); got != 2 {
		t.Errorf("attempts = %d, want 2 (one retry)", got)
	}
}

// TestNoRetryOnClientError проверяет, что ошибки 4xx (кроме 429) не повторяются:
// повтор бессмыслен и лишь расходует лимиты API.
func TestNoRetryOnClientError(t *testing.T) {
	var attempts int32

	client := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&attempts, 1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"message":"invalid api key"}`))
	}))

	_, err := client.FetchOrders(context.Background(), marketplace.OrdersRequest{Limit: 1})
	if err == nil {
		t.Fatal("expected an error for HTTP 400")
	}
	if !strings.Contains(err.Error(), "400") {
		t.Errorf("error must mention the status code, got: %v", err)
	}
	if got := atomic.LoadInt32(&attempts); got != 1 {
		t.Errorf("attempts = %d, want 1 (no retry on 400)", got)
	}
}

// TestRetryExhaustedOnServerError проверяет, что 5xx повторяется ограниченное
// число раз и итоговая ошибка возвращается вызывающему коду.
func TestRetryExhaustedOnServerError(t *testing.T) {
	var attempts int32

	client := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&attempts, 1)
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`{"message":"bad gateway"}`))
	}))

	if _, err := client.FetchOrders(context.Background(), marketplace.OrdersRequest{Limit: 1}); err == nil {
		t.Fatal("expected an error after exhausting retries")
	}

	got := atomic.LoadInt32(&attempts)
	if got < 2 {
		t.Errorf("attempts = %d, want at least 2 retries", got)
	}
}

// TestContextCancellationStopsRetries проверяет, что отменённый контекст
// прерывает ожидание между попытками, а не блокирует вызывающий код.
func TestContextCancellationStopsRetries(t *testing.T) {
	client := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(http.StatusTooManyRequests)
	}))

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	start := time.Now()
	if _, err := client.FetchOrders(ctx, marketplace.OrdersRequest{Limit: 1}); err == nil {
		t.Fatal("expected an error when the context expires")
	}

	// Без учёта контекста ожидание составило бы 30 секунд.
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("cancellation took %s, want prompt return", elapsed)
	}
}

// TestKind проверяет идентификацию маркетплейса.
func TestKind(t *testing.T) {
	client := newTestClient(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))

	if client.Kind() != marketplace.KindOzon {
		t.Errorf("Kind = %q, want %q", client.Kind(), marketplace.KindOzon)
	}
}

// TestFetchOrdersPaginatesByCursor проверяет курсорную навигацию v4: курсор
// предыдущей страницы передаётся в следующем запросе, а NextCursor возвращается
// вызывающему коду (клиент не хранит состояние между вызовами).
func TestFetchOrdersPaginatesByCursor(t *testing.T) {
	var (
		calls   int
		cursors []string
	)

	client := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)

		var got map[string]any
		if err := json.Unmarshal(body, &got); err != nil {
			t.Errorf("request body is not JSON: %v", err)
		}

		if raw, ok := got["cursor"].(string); ok {
			cursors = append(cursors, raw)
		} else {
			cursors = append(cursors, "")
		}

		calls++
		if calls == 1 {
			_, _ = w.Write([]byte(`{"cursor":"page-2-token","has_next":true,"postings":[
				{"posting_number":"P-1","status":"created","in_process_at":"2026-01-02T10:00:00Z","products":[]}
			]}`))

			return
		}

		_, _ = w.Write([]byte(`{"cursor":"","has_next":false,"postings":[
			{"posting_number":"P-2","status":"created","in_process_at":"2026-01-02T11:00:00Z","products":[]}
		]}`))
	}))

	// Первая страница: курсор пуст.
	first, err := client.FetchOrders(context.Background(), marketplace.OrdersRequest{Limit: 10})
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	if !first.HasMore || first.NextCursor != "page-2-token" {
		t.Fatalf("first page pagination = (hasMore=%v, cursor=%q)", first.HasMore, first.NextCursor)
	}
	if len(first.Orders) != 1 || first.Orders[0].ExternalID != "P-1" {
		t.Fatalf("first page orders = %+v", first.Orders)
	}

	// Вторая страница: передаём полученный курсор.
	second, err := client.FetchOrders(context.Background(), marketplace.OrdersRequest{
		Limit:  10,
		Cursor: first.NextCursor,
	})
	if err != nil {
		t.Fatalf("second page: %v", err)
	}
	if second.HasMore {
		t.Error("second page must report no more pages")
	}
	if len(second.Orders) != 1 || second.Orders[0].ExternalID != "P-2" {
		t.Fatalf("second page orders = %+v", second.Orders)
	}

	if len(cursors) != 2 {
		t.Fatalf("captured cursors = %v, want 2 entries", cursors)
	}
	if cursors[0] != "" {
		t.Errorf("first request cursor = %q, want empty", cursors[0])
	}
	if cursors[1] != "page-2-token" {
		t.Errorf("second request cursor = %q, want page-2-token", cursors[1])
	}
}

// TestFetchOrdersReadsPriceObject проверяет разбор цены как объекта v4
// ({"amount":"...","currency":"..."}) вместо строки из v3.
func TestFetchOrdersReadsPriceObject(t *testing.T) {
	client := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"has_next":false,"cursor":"","postings":[{
			"posting_number":"P-PRICE",
			"status":"created",
			"in_process_at":"2026-01-02T10:00:00Z",
			"products":[
				{"sku":1,"offer_id":"A","name":"A","quantity":2,"price":{"amount":"100.25","currency":"USD"}},
				{"sku":2,"offer_id":"B","name":"B","quantity":1,"price":{"amount":"50.00","currency":"USD"}}
			]
		}]}`))
	}))

	page, err := client.FetchOrders(context.Background(), marketplace.OrdersRequest{Limit: 10})
	if err != nil {
		t.Fatalf("FetchOrders: %v", err)
	}
	if len(page.Orders) != 1 {
		t.Fatalf("orders = %d, want 1", len(page.Orders))
	}

	order := page.Orders[0]
	if order.Currency != "USD" {
		t.Errorf("currency = %q, want USD (from price.currency)", order.Currency)
	}
	// 100.25*2 + 50.00*1 = 250.50
	if order.TotalAmount != 250.50 {
		t.Errorf("total = %v, want 250.50", order.TotalAmount)
	}
	if order.Items[0].UnitPrice != 100.25 || order.Items[0].Currency != "USD" {
		t.Errorf("item 0 = %+v", order.Items[0])
	}
}

// TestFetchOrdersToleratesMalformedPrice проверяет, что некорректная цена
// не роняет страницу: цена обнуляется, остальные поля сохраняются.
func TestFetchOrdersToleratesMalformedPrice(t *testing.T) {
	client := newTestClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"has_next":false,"cursor":"","postings":[{
			"posting_number":"P-BAD-PRICE","status":"created","in_process_at":"2026-01-02T10:00:00Z",
			"products":[{"sku":1,"offer_id":"A","name":"A","quantity":1,"price":{"amount":"не-число","currency":"RUB"}}]
		}]}`))
	}))

	page, err := client.FetchOrders(context.Background(), marketplace.OrdersRequest{Limit: 10})
	if err != nil {
		t.Fatalf("FetchOrders must tolerate a malformed price: %v", err)
	}
	if len(page.Orders) != 1 {
		t.Fatalf("orders = %d, want 1", len(page.Orders))
	}
	if page.Orders[0].TotalAmount != 0 {
		t.Errorf("total = %v, want 0 for a malformed price", page.Orders[0].TotalAmount)
	}
}
