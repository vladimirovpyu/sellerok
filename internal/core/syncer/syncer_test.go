package syncer_test

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sellerok/sellerok/internal/core/accounts"
	"github.com/sellerok/sellerok/internal/core/crypto"
	"github.com/sellerok/sellerok/internal/core/marketplace"
	"github.com/sellerok/sellerok/internal/core/syncer"
)

// fakeClient — управляемый клиент маркетплейса: отдаёт заранее заданные
// страницы, не обращаясь к сети.
type fakeClient struct {
	kind marketplace.Kind

	ordersPages []marketplace.OrdersPage
	stocksPages []marketplace.StocksPage

	orderCalls int
	stockCalls int
	failOrders bool
}

func (f *fakeClient) Kind() marketplace.Kind { return f.kind }

func (f *fakeClient) FetchOrders(context.Context, marketplace.OrdersRequest) (marketplace.OrdersPage, error) {
	if f.failOrders {
		return marketplace.OrdersPage{}, fmt.Errorf("fake: orders api is unavailable")
	}

	index := f.orderCalls
	f.orderCalls++
	if index >= len(f.ordersPages) {
		return marketplace.OrdersPage{HasMore: false}, nil
	}

	return f.ordersPages[index], nil
}

func (f *fakeClient) FetchStocks(context.Context, marketplace.StocksRequest) (marketplace.StocksPage, error) {
	index := f.stockCalls
	f.stockCalls++
	if index >= len(f.stocksPages) {
		return marketplace.StocksPage{HasMore: false}, nil
	}

	return f.stocksPages[index], nil
}

// emptyClient отдаёт пустые страницы. Используется для подключений, созданных
// другими тестами: воркер синхронизации по своей природе обслуживает ВСЕ рабочие
// пространства сразу, поэтому воркер одного теста забирает и чужие курсоры.
// Без такого «глушителя» чужой курсор потребил бы заготовленные страницы
// и проверки стали бы недостоверными.
type emptyClient struct{}

func (emptyClient) Kind() marketplace.Kind { return marketplace.KindOzon }

func (emptyClient) FetchOrders(context.Context, marketplace.OrdersRequest) (marketplace.OrdersPage, error) {
	return marketplace.OrdersPage{HasMore: false}, nil
}

func (emptyClient) FetchStocks(context.Context, marketplace.StocksRequest) (marketplace.StocksPage, error) {
	return marketplace.StocksPage{HasMore: false}, nil
}

// fakeRouter выдаёт нужный клиент по API-ключу подключения, что делает тест
// детерминированным даже при параллельном запуске пакетов.
type fakeRouter struct {
	byAPIKey map[string]marketplace.Client
}

func (r *fakeRouter) create(creds marketplace.Credentials) (marketplace.Client, error) {
	if client, ok := r.byAPIKey[creds.APIKey]; ok {
		return client, nil
	}

	return emptyClient{}, nil
}

// testEnv — подготовленное окружение для интеграционного теста.
type testEnv struct {
	pool         *pgxpool.Pool
	accounts     *accounts.Service
	workspaceID  string
	connectionID string
	userID       string
	// apiKey — ключ, по которому фейковый клиент узнаёт «своё» подключение.
	apiKey string
}

const testEncryptionKey = "0123456789abcdef0123456789abcdef"

// setupEnv создаёт в реальной БД чистое рабочее пространство с подключением.
func setupEnv(t *testing.T, market marketplace.Kind) *testEnv {
	t.Helper()

	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}

	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect to database: %v", err)
	}
	t.Cleanup(pool.Close)

	cipher, err := crypto.New([]byte(testEncryptionKey))
	if err != nil {
		t.Fatalf("create cipher: %v", err)
	}

	service := accounts.NewService(pool, cipher, slog.New(slog.NewTextHandler(os.Stderr, nil)))

	workspace, err := service.CreateWorkspace(ctx, accounts.CreateWorkspaceParams{
		Name: fmt.Sprintf("Syncer Test %s", uuid.NewString()[:8]),
	})
	if err != nil {
		t.Fatalf("create workspace: %v", err)
	}

	// Уникальный API-ключ на каждый тест: воркер обслуживает все подключения
	// сразу, и по ключу фейковый реестр отличает «своё» подключение от чужих.
	apiKey := "test-api-key-" + uuid.NewString()

	connection, err := service.CreateConnection(ctx, accounts.CreateConnectionParams{
		WorkspaceID: workspace.ID,
		Marketplace: string(market),
		Title:       "Test connection",
		ClientID:    "test-client-id",
		APIKey:      apiKey,
	})
	if err != nil {
		t.Fatalf("create connection: %v", err)
	}

	return &testEnv{
		pool:         pool,
		accounts:     service,
		workspaceID:  workspace.ID,
		connectionID: connection.ID,
		userID:       workspace.OwnerID,
		apiKey:       apiKey,
	}
}

// cleanup удаляет созданные тестом данные.
func (e *testEnv) cleanup(t *testing.T) {
	t.Helper()

	ctx := context.Background()
	if _, err := e.pool.Exec(ctx, `DELETE FROM workspaces WHERE id = $1`, e.workspaceID); err != nil {
		t.Logf("cleanup workspace: %v", err)
	}
	if _, err := e.pool.Exec(ctx, `DELETE FROM users WHERE id = $1`, e.userID); err != nil {
		t.Logf("cleanup user: %v", err)
	}
}

// newWorker собирает воркер с фейковым клиентом маркетплейса.
func newWorker(t *testing.T, env *testEnv, fake *fakeClient) *syncer.Worker {
	t.Helper()

	router := &fakeRouter{byAPIKey: map[string]marketplace.Client{env.apiKey: fake}}

	registry := marketplace.NewRegistry()
	if err := registry.Register(fake.kind, router.create); err != nil {
		t.Fatalf("register fake client: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))

	return syncer.NewWorker(env.pool, registry, env.accounts, syncer.Config{
		Interval:       time.Minute,
		BatchLimit:     10,
		MaxPages:       5,
		RetryBackoff:   time.Minute,
		OrdersLookback: time.Hour,
		WorkerID:       "test-worker",
	}, logger)
}

// TestSyncOrdersPersistsAndEmitsEvents проверяет сквозной сценарий: заказы
// сохраняются, позиции пишутся, события order.created попадают в шину,
// повторный проход не дублирует ни заказы, ни события.
func TestSyncOrdersPersistsAndEmitsEvents(t *testing.T) {
	env := setupEnv(t, marketplace.KindOzon)
	defer env.cleanup(t)

	placedAt := time.Now().UTC().Add(-30 * time.Minute)
	rawOrder, err := json.Marshal(map[string]any{"posting_number": "TEST-0001-0001", "provider": "ozon"})
	if err != nil {
		t.Fatalf("marshal raw order: %v", err)
	}

	fake := &fakeClient{
		kind: marketplace.KindOzon,
		ordersPages: []marketplace.OrdersPage{{
			Orders: []marketplace.Order{{
				ExternalID:      "TEST-0001-0001",
				ExternalNumber:  "0001-0001",
				Status:          marketplace.OrderStatusAssembling,
				CustomerName:    "Иван Иванов",
				TotalAmount:     2599.00,
				Currency:        "RUB",
				DeliveryAddress: "ул. Тестовая, 1",
				PlacedAt:        placedAt,
				RawData:         rawOrder,
				Items: []marketplace.OrderItem{{
					ExternalItemID: "123456",
					SKU:            "SKU-TEST-1",
					Name:           "Тестовый товар",
					Quantity:       2,
					UnitPrice:      1299.50,
					TotalPrice:     2599.00,
					Currency:       "RUB",
					RawData:        json.RawMessage(`{"sku":123456}`),
				}},
			}},
			HasMore:    false,
			NextOffset: 1,
		}},
	}

	worker := newWorker(t, env, fake)
	ctx := context.Background()

	if err := worker.RunOnce(ctx); err != nil {
		t.Fatalf("first run: %v", err)
	}

	// Заказ сохранён и привязан к подключению.
	var (
		orderID       string
		dbStatus      string
		dbTotal       float64
		dbCustomer    string
		rawStoredJSON []byte
	)
	if err := env.pool.QueryRow(ctx, `
		SELECT id, status, total_amount, customer_name, raw_data
		FROM orders
		WHERE workspace_id = $1 AND external_id = 'TEST-0001-0001'`,
		env.workspaceID,
	).Scan(&orderID, &dbStatus, &dbTotal, &dbCustomer, &rawStoredJSON); err != nil {
		t.Fatalf("load order: %v", err)
	}

	if dbStatus != string(marketplace.OrderStatusAssembling) {
		t.Errorf("order status = %q, want %q", dbStatus, marketplace.OrderStatusAssembling)
	}
	if dbTotal != 2599.00 {
		t.Errorf("order total = %v, want 2599.00", dbTotal)
	}
	if dbCustomer != "Иван Иванов" {
		t.Errorf("customer = %q, want %q", dbCustomer, "Иван Иванов")
	}

	// raw_data хранит оригинальный ответ площадки (SPEC.md, раздел 3.4).
	var rawParsed map[string]any
	if err := json.Unmarshal(rawStoredJSON, &rawParsed); err != nil {
		t.Fatalf("raw_data is not valid JSON: %v", err)
	}
	if rawParsed["provider"] != "ozon" {
		t.Errorf("raw_data lost original content: %v", rawParsed)
	}

	// Позиция заказа сохранена.
	var itemCount int
	if err := env.pool.QueryRow(ctx,
		`SELECT count(*) FROM order_items WHERE order_id = $1`, orderID,
	).Scan(&itemCount); err != nil {
		t.Fatalf("count order items: %v", err)
	}
	if itemCount != 1 {
		t.Fatalf("order items = %d, want 1", itemCount)
	}

	// Событие order.created опубликовано в шину.
	var eventCount int
	if err := env.pool.QueryRow(ctx, `
		SELECT count(*) FROM domain_events
		WHERE workspace_id = $1 AND event_type = 'order.created'`,
		env.workspaceID,
	).Scan(&eventCount); err != nil {
		t.Fatalf("count order.created events: %v", err)
	}
	if eventCount != 1 {
		t.Fatalf("order.created events = %d, want 1", eventCount)
	}

	var payload []byte
	if err := env.pool.QueryRow(ctx, `
		SELECT payload FROM domain_events
		WHERE workspace_id = $1 AND event_type = 'order.created'
		LIMIT 1`,
		env.workspaceID,
	).Scan(&payload); err != nil {
		t.Fatalf("load order.created payload: %v", err)
	}

	var eventPayload map[string]any
	if err := json.Unmarshal(payload, &eventPayload); err != nil {
		t.Fatalf("event payload is not valid JSON: %v", err)
	}
	if eventPayload["external_id"] != "TEST-0001-0001" {
		t.Errorf("event payload external_id = %v", eventPayload["external_id"])
	}

	// Второй проход: тот же заказ не должен создать дубль и не должен
	// породить повторное событие order.created.
	beforeEvents := countEvents(t, env, "order.created")

	makeCursorsDue(t, env)
	if err := worker.RunOnce(ctx); err != nil {
		t.Fatalf("second run: %v", err)
	}

	var orderCount int
	if err := env.pool.QueryRow(ctx,
		`SELECT count(*) FROM orders WHERE workspace_id = $1`, env.workspaceID,
	).Scan(&orderCount); err != nil {
		t.Fatalf("count orders: %v", err)
	}
	if orderCount != 1 {
		t.Errorf("orders after second run = %d, want 1 (idempotent)", orderCount)
	}

	afterEvents := countEvents(t, env, "order.created")
	if afterEvents != beforeEvents {
		t.Errorf("order.created events after re-sync = %d, want %d", afterEvents, beforeEvents)
	}
}

// TestSyncStocksEmitsChangedEventsOnce проверяет, что stock.changed публикуется
// при изменении остатка и НЕ публикуется, когда значение не изменилось.
func TestSyncStocksEmitsChangedEventsOnce(t *testing.T) {
	env := setupEnv(t, marketplace.KindOzon)
	defer env.cleanup(t)

	stockRaw := json.RawMessage(`{"type":"fbs","present":10,"reserved":2,"sku":777}`)

	fake := &fakeClient{
		kind: marketplace.KindOzon,
		stocksPages: []marketplace.StocksPage{{
			Stocks: []marketplace.Stock{{
				ExternalProductID:   "777",
				ExternalWarehouseID: "42",
				SKU:                 "SKU-STOCK-1",
				ProductName:         "Товар остатков",
				Quantity:            10,
				Reserved:            2,
				Available:           8,
				SyncedAt:            time.Now().UTC(),
				RawData:             stockRaw,
			}},
			HasMore: false,
		}},
	}

	worker := newWorker(t, env, fake)
	ctx := context.Background()

	if err := worker.RunOnce(ctx); err != nil {
		t.Fatalf("first run: %v", err)
	}

	// Остаток сохранён с корректными значениями и привязками.
	var (
		stockID    string
		quantity   int
		reserved   int
		available  int
		stockRAW   []byte
		productSKU string
	)
	if err := env.pool.QueryRow(ctx, `
		SELECT s.id, s.quantity, s.reserved, s.available, s.raw_data, p.sku
		FROM stocks AS s
		JOIN marketplace_products AS mp ON mp.id = s.marketplace_product_id
		JOIN products AS p ON p.id = mp.product_id
		WHERE s.workspace_id = $1`,
		env.workspaceID,
	).Scan(&stockID, &quantity, &reserved, &available, &stockRAW, &productSKU); err != nil {
		t.Fatalf("load stock: %v", err)
	}

	if quantity != 10 || reserved != 2 || available != 8 {
		t.Errorf("stock values = (%d,%d,%d), want (10,2,8)", quantity, reserved, available)
	}
	if productSKU != "SKU-STOCK-1" {
		t.Errorf("linked product sku = %q, want %q", productSKU, "SKU-STOCK-1")
	}

	if events := countEvents(t, env, "stock.changed"); events != 1 {
		t.Fatalf("stock.changed after first sync = %d, want 1", events)
	}

	// Повторный проход с теми же значениями: события быть не должно.
	makeCursorsDue(t, env)
	if err := worker.RunOnce(ctx); err != nil {
		t.Fatalf("second run: %v", err)
	}
	if events := countEvents(t, env, "stock.changed"); events != 1 {
		t.Errorf("stock.changed after unchanged re-sync = %d, want 1", events)
	}

	// Изменяем остаток: должно появиться второе событие.
	fake.stocksPages = []marketplace.StocksPage{{
		Stocks: []marketplace.Stock{{
			ExternalProductID:   "777",
			ExternalWarehouseID: "42",
			SKU:                 "SKU-STOCK-1",
			Quantity:            3,
			Reserved:            0,
			Available:           3,
			SyncedAt:            time.Now().UTC(),
			RawData:             json.RawMessage(`{"type":"fbs","present":3,"reserved":0,"sku":777}`),
		}},
	}}
	fake.stockCalls = 0

	makeCursorsDue(t, env)
	if err := worker.RunOnce(ctx); err != nil {
		t.Fatalf("third run: %v", err)
	}
	if events := countEvents(t, env, "stock.changed"); events != 2 {
		t.Errorf("stock.changed after change = %d, want 2", events)
	}

	var newAvailable int
	if err := env.pool.QueryRow(ctx, `SELECT available FROM stocks WHERE id = $1`, stockID).Scan(&newAvailable); err != nil {
		t.Fatalf("reload stock: %v", err)
	}
	if newAvailable != 3 {
		t.Errorf("available after change = %d, want 3", newAvailable)
	}
}

// TestSyncFailureIsRecorded проверяет, что сбой API фиксируется в sync_cursors:
// статус failed, текст ошибки сохранён, счётчик неудач увеличен.
func TestSyncFailureIsRecorded(t *testing.T) {
	env := setupEnv(t, marketplace.KindOzon)
	defer env.cleanup(t)

	fake := &fakeClient{kind: marketplace.KindOzon, failOrders: true}
	worker := newWorker(t, env, fake)

	if err := worker.RunOnce(context.Background()); err != nil {
		t.Fatalf("run with failing API must not return a fatal error: %v", err)
	}

	var (
		status       string
		lastError    *string
		failureCount int
	)
	if err := env.pool.QueryRow(context.Background(), `
		SELECT status, last_error, failure_count
		FROM sync_cursors
		WHERE workspace_id = $1 AND entity = 'orders'`,
		env.workspaceID,
	).Scan(&status, &lastError, &failureCount); err != nil {
		t.Fatalf("load cursor: %v", err)
	}

	if status != "failed" {
		t.Errorf("cursor status = %q, want %q", status, "failed")
	}
	if failureCount != 1 {
		t.Errorf("failure_count = %d, want 1", failureCount)
	}
	if lastError == nil || *lastError == "" {
		t.Fatal("last_error must contain the failure description")
	}
}

// TestInitialCursorsCreated проверяет, что подключение создаёт курсоры
// orders и stocks, готовые к запуску.
func TestInitialCursorsCreated(t *testing.T) {
	env := setupEnv(t, marketplace.KindOzon)
	defer env.cleanup(t)

	rows, err := env.pool.Query(context.Background(), `
		SELECT entity, status
		FROM sync_cursors
		WHERE connection_id = $1
		ORDER BY entity`,
		env.connectionID,
	)
	if err != nil {
		t.Fatalf("query cursors: %v", err)
	}
	defer rows.Close()

	entities := make([]string, 0, 2)
	for rows.Next() {
		var entity, status string
		if err := rows.Scan(&entity, &status); err != nil {
			t.Fatalf("scan cursor: %v", err)
		}
		entities = append(entities, entity)

		if status != "idle" {
			t.Errorf("cursor %s status = %q, want idle", entity, status)
		}
	}

	if len(entities) != 2 || entities[0] != "orders" || entities[1] != "stocks" {
		t.Fatalf("cursors = %v, want [orders stocks]", entities)
	}
}

// countEvents считает события заданного типа в рабочем пространстве теста.
func countEvents(t *testing.T, env *testEnv, eventType string) int {
	t.Helper()

	var count int
	if err := env.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM domain_events WHERE workspace_id = $1 AND event_type = $2`,
		env.workspaceID, eventType,
	).Scan(&count); err != nil {
		t.Fatalf("count %s events: %v", eventType, err)
	}

	return count
}

// makeCursorsDue имитирует наступление следующего тика планировщика.
//
// После успешного прохода воркер откладывает курсор на Interval вперёд, поэтому
// без этой подготовки повторный RunOnce не забрал бы ни одного курсора и проверка
// идемпотентности оказалась бы фиктивной.
func makeCursorsDue(t *testing.T, env *testEnv) {
	t.Helper()

	if _, err := env.pool.Exec(context.Background(), `
		UPDATE sync_cursors
		SET next_sync_at = now() - interval '1 second',
		    status       = 'idle',
		    locked_by    = NULL,
		    locked_until = NULL
		WHERE connection_id = $1`,
		env.connectionID,
	); err != nil {
		t.Fatalf("make cursors due: %v", err)
	}
}
