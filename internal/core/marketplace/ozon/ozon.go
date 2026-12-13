// Package ozon реализует клиент Ozon Seller API, приводящий ответы площадки
// к нормализованным структурам пакета marketplace.
//
// Особенности реализации:
//   - все запросы идут методом POST с JSON-телом и одинаковым набором
//     заголовков (Client-Id, Api-Key, Content-Type);
//   - ответы площадки разбираются «сырыми» json.RawMessage, поэтому в RawData
//     заказов, позиций и остатков попадает исходный JSON без потерь;
//   - временные сбои (429, 5xx, сетевые ошибки) повторяются с экспоненциальной
//     задержкой; заголовок Retry-After учитывается для 429 и 503.
package ozon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/sellerok/sellerok/internal/core/marketplace"
)

// Константы клиента по умолчанию.
const (
	// defaultBaseURL — адрес Ozon Seller API по умолчанию.
	defaultBaseURL = "https://api-seller.ozon.ru"

	// Пути эндпоинтов Ozon Seller API (все — POST).
	//
	// ordersPath — актуальная версия списка отправлений FBS: v3 отключена
	// площадкой, v4 возвращает отправления верхним уровнем ответа и обходит
	// их непрозрачным курсором.
	ordersPath = "/v4/posting/fbs/list"
	stocksPath = "/v4/product/info/stocks"

	// ordersSortDirAsc — направление сортировки для v4 (значение в верхнем регистре).
	ordersSortDirAsc = "ASC"

	// maxAttempts — общее число попыток запроса, включая первую.
	maxAttempts = 3
	// initialBackoff — базовая задержка перед первым повтором (далее удваивается).
	initialBackoff = 300 * time.Millisecond

	// Границы размера страницы для списка отправлений.
	defaultOrdersLimit = 100
	maxOrdersLimit     = 1000
	minOrdersLimit     = 1

	// Границы размера страницы для остатков (максимум Ozon — 1000).
	defaultStocksLimit = 1000
	maxStocksLimit     = 1000
	minStocksLimit     = 1

	// maxErrorBodyRunes — сколько символов тела ошибки попадает в текст ошибки.
	maxErrorBodyRunes = 512

	// defaultCurrency — валюта по умолчанию, если площадка её не указала.
	defaultCurrency = "RUB"
)

// Client — клиент Ozon Seller API для одного подключения.
//
// Клиент безопасен для последовательного использования разными горутинами:
// собственное состояние после создания не изменяется.
type Client struct {
	// baseURL — корень API (например, https://api-seller.ozon.ru).
	baseURL string
	// creds — учётные данные подключения, подставляемые в каждый запрос.
	creds marketplace.Credentials
	// httpClient — HTTP-клиент с таймаутами и общим транспортом.
	httpClient *http.Client
}

// Проверка на этапе компиляции, что Client реализует marketplace.Client.
var _ marketplace.Client = (*Client)(nil)

// Option — функциональная опция конструктора New.
type Option func(*Client)

// WithBaseURL переопределяет базовый адрес API.
// Пустая строка игнорируется: остаётся адрес по умолчанию.
// Опция нужна для тестов на httptest-сервере.
func WithBaseURL(baseURL string) Option {
	return func(c *Client) {
		if strings.TrimSpace(baseURL) == "" {
			return
		}
		c.baseURL = baseURL
	}
}

// WithHTTPClient подменяет HTTP-клиент целиком (таймауты, транспорт, прокси).
// nil игнорируется: остаётся клиент по умолчанию.
func WithHTTPClient(httpClient *http.Client) Option {
	return func(c *Client) {
		if httpClient == nil {
			return
		}
		c.httpClient = httpClient
	}
}

// New создаёт клиент Ozon Seller API.
//
// Возвращает ошибку, если не задан ClientID или APIKey.
func New(creds marketplace.Credentials, opts ...Option) (*Client, error) {
	if strings.TrimSpace(creds.ClientID) == "" {
		return nil, fmt.Errorf("ozon: create client: client id is empty")
	}
	if strings.TrimSpace(creds.APIKey) == "" {
		return nil, fmt.Errorf("ozon: create client: api key is empty")
	}

	c := &Client{
		baseURL:    defaultBaseURL,
		creds:      creds,
		httpClient: newHTTPClient(),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	if strings.TrimSpace(c.baseURL) == "" {
		return nil, fmt.Errorf("ozon: create client: base url is empty")
	}
	// Убираем завершающие слэши, чтобы склейка с путём давала один слэш.
	c.baseURL = strings.TrimRight(c.baseURL, "/")
	if c.httpClient == nil {
		c.httpClient = newHTTPClient()
	}

	return c, nil
}

// newHTTPClient собирает HTTP-клиент с разумными таймаутами по умолчанию.
func newHTTPClient() *http.Client {
	transport := &http.Transport{
		DialContext: (&net.Dialer{
			Timeout: 5 * time.Second,
		}).DialContext,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second,
		ForceAttemptHTTP2:     true,
	}

	return &http.Client{
		Timeout:   30 * time.Second,
		Transport: transport,
	}
}

// Kind возвращает тип маркетплейса, с которым работает клиент.
func (c *Client) Kind() marketplace.Kind {
	return marketplace.KindOzon
}

// FetchOrders возвращает страницу отправлений (заказов) Ozon за период.
//
// Используется эндпоинт POST /v4/posting/fbs/list. Навигация в v4 — курсорная:
// вызывающий код передаёт непрозрачный курсор в OrdersRequest.Cursor (пустая
// строка — начало выборки), а полученный OrdersPage.NextCursor возвращает в
// следующем вызове. Поле OrdersRequest.Offset для Ozon не используется и в
// запрос не попадает: v4 не поддерживает offset. OrdersPage.NextOffset всегда
// равен нулю — страницы продолжаются по NextCursor.
func (c *Client) FetchOrders(ctx context.Context, req marketplace.OrdersRequest) (marketplace.OrdersPage, error) {
	body := ordersRequest{
		// Cursor опускается, если пуст: это запрос первой страницы.
		Cursor: req.Cursor,
		Filter: ordersFilter{
			Since: req.Since.UTC().Format(time.RFC3339),
			To:    req.To.UTC().Format(time.RFC3339),
		},
		Limit:    clampOrdersLimit(req.Limit),
		SortDir:  ordersSortDirAsc,
		Translit: false,
		With: ordersWith{
			AnalyticsData: true,
			FinancialData: true,
		},
	}

	var resp ordersResponse
	if err := c.post(ctx, "fetch orders", ordersPath, body, &resp); err != nil {
		return marketplace.OrdersPage{}, err
	}

	orders := make([]marketplace.Order, 0, len(resp.Postings))
	for _, raw := range resp.Postings {
		var p posting
		if err := json.Unmarshal(raw, &p); err != nil {
			return marketplace.OrdersPage{}, fmt.Errorf("ozon: fetch orders: decode posting: %w", err)
		}
		order, err := c.convertPosting(raw, p)
		if err != nil {
			return marketplace.OrdersPage{}, fmt.Errorf("ozon: fetch orders: convert posting: %w", err)
		}
		orders = append(orders, order)
	}

	return marketplace.OrdersPage{
		Orders: orders,
		// Ozon v4 не поддерживает offset-навигацию: продолжение выборки
		// задаётся только NextCursor.
		NextOffset: 0,
		NextCursor: resp.Cursor,
		HasMore:    resp.HasNext,
	}, nil
}

// FetchStocks возвращает страницу остатков товаров Ozon.
//
// Используется эндпоинт POST /v4/product/info/stocks с курсорной навигацией:
// HasMore истинно, пока площадка вернула непустой cursor.
func (c *Client) FetchStocks(ctx context.Context, req marketplace.StocksRequest) (marketplace.StocksPage, error) {
	body := stocksRequest{
		Cursor: req.Cursor,
		Filter: stocksFilter{
			Visibility: visibilityAll,
		},
		Limit: clampStocksLimit(req.Limit),
	}

	var resp stocksResponse
	if err := c.post(ctx, "fetch stocks", stocksPath, body, &resp); err != nil {
		return marketplace.StocksPage{}, err
	}

	syncedAt := time.Now().UTC()
	stocks := make([]marketplace.Stock, 0, len(resp.Items))
	for _, item := range resp.Items {
		for _, rawStock := range item.Stocks {
			var entry stockEntry
			if err := json.Unmarshal(rawStock, &entry); err != nil {
				return marketplace.StocksPage{}, fmt.Errorf("ozon: fetch stocks: decode stock: %w", err)
			}
			stocks = append(stocks, convertStock(rawStock, item, entry, syncedAt))
		}
	}

	return marketplace.StocksPage{
		Stocks:     stocks,
		NextCursor: resp.Cursor,
		HasMore:    resp.Cursor != "",
	}, nil
}

// convertPosting приводит отправление Ozon к marketplace.Order.
//
// Ошибка возвращается только при невозможности собрать позиции; некорректная
// дата одного отправления не роняет страницу целиком — используется подстановка.
func (c *Client) convertPosting(raw json.RawMessage, p posting) (marketplace.Order, error) {
	placedAt := parseOzonTime(p.InProcessAt)
	if placedAt.IsZero() {
		placedAt = parseOzonTime(p.ShipmentDate)
	}
	if placedAt.IsZero() {
		// Площадка не отдала пригодную дату — фиксируем момент получения.
		placedAt = time.Now().UTC()
	}

	customerName := p.Customer.Name
	if customerName == "" {
		customerName = p.Addressee.Name
	}

	order := marketplace.Order{
		ExternalID:      p.PostingNumber,
		ExternalNumber:  p.OrderNumber,
		Status:          normalizeStatus(p),
		CustomerName:    customerName,
		Currency:        defaultCurrency,
		DeliveryAddress: p.Customer.Address.AddressTail,
		PlacedAt:        placedAt,
		Items:           make([]marketplace.OrderItem, 0, len(p.Products)),
		RawData:         raw,
	}

	// Валюта заказа берётся из первой позиции с непустой валютой цены:
	// в v4 отдельного поля currency_code у позиции нет, валюта лежит внутри
	// объекта price.
	for _, rawProduct := range p.Products {
		var probe postingProduct
		if err := json.Unmarshal(rawProduct, &probe); err != nil {
			return marketplace.Order{}, fmt.Errorf("decode posting product: %w", err)
		}
		if probe.Price.Currency != "" {
			order.Currency = probe.Price.Currency
			break
		}
	}

	for _, rawProduct := range p.Products {
		var product postingProduct
		if err := json.Unmarshal(rawProduct, &product); err != nil {
			return marketplace.Order{}, fmt.Errorf("decode posting product: %w", err)
		}

		item := convertPostingProduct(rawProduct, product, order.Currency)
		order.TotalAmount += item.TotalPrice
		order.Items = append(order.Items, item)
	}

	return order, nil
}

// convertPostingProduct приводит позицию отправления к marketplace.OrderItem.
//
// defaultCurrency используется, если у позиции не указана своя валюта.
func convertPostingProduct(raw json.RawMessage, product postingProduct, defaultCurrency string) marketplace.OrderItem {
	// В v4 цена приходит объектом {"amount": "1299.50", "currency": "RUB"}:
	// сумма разбирается как строка, нечисловое значение трактуется как 0.
	unitPrice, err := strconv.ParseFloat(strings.TrimSpace(product.Price.Amount), 64)
	if err != nil {
		unitPrice = 0
	}

	currency := product.Price.Currency
	if currency == "" {
		currency = defaultCurrency
	}

	// Идентификатор позиции на площадке — sku; если его нет, используем артикул.
	externalItemID := ""
	if product.SKU != 0 {
		externalItemID = strconv.FormatInt(product.SKU, 10)
	} else {
		externalItemID = product.OfferID
	}

	return marketplace.OrderItem{
		ExternalItemID: externalItemID,
		SKU:            product.OfferID,
		Name:           product.Name,
		Quantity:       int(product.Quantity),
		UnitPrice:      unitPrice,
		TotalPrice:     unitPrice * float64(product.Quantity),
		Currency:       currency,
		RawData:        raw,
	}
}

// convertStock приводит один элемент stocks[] к marketplace.Stock.
//
// Агрегированная строка Ozon привязывается к первому складу из warehouse_ids;
// если список пуст, склад остаётся неизвестным (пустая строка).
func convertStock(raw json.RawMessage, item stocksItem, entry stockEntry, syncedAt time.Time) marketplace.Stock {
	externalProductID := ""
	if entry.SKU != 0 {
		externalProductID = strconv.FormatInt(entry.SKU, 10)
	} else {
		externalProductID = strconv.FormatInt(item.ProductID, 10)
	}

	warehouseID := ""
	if len(entry.WarehouseIDs) > 0 {
		warehouseID = strconv.FormatInt(entry.WarehouseIDs[0], 10)
	}

	available := entry.Present - entry.Reserved
	if available < 0 {
		available = 0
	}

	return marketplace.Stock{
		ExternalProductID:   externalProductID,
		ExternalWarehouseID: warehouseID,
		SKU:                 item.OfferID,
		// Ozon v4 product/info/stocks не возвращает название товара.
		ProductName: "",
		Quantity:    entry.Present,
		Reserved:    entry.Reserved,
		Available:   available,
		SyncedAt:    syncedAt,
		RawData:     raw,
	}
}

// post выполняет POST-запрос к API, повторяя временные сбои, и разбирает ответ.
func (c *Client) post(ctx context.Context, op, path string, payload any, out any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("ozon: %s: marshal request: %w", op, err)
	}

	raw, err := c.send(ctx, op, path, body)
	if err != nil {
		return err
	}

	if out == nil || len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("ozon: %s: decode response: %w", op, err)
	}

	return nil
}

// send отправляет подготовленное тело на эндпоинт и возвращает тело ответа.
//
// Повторы выполняются не более maxAttempts раз: только для HTTP 429, 5xx и
// временных сетевых ошибок, с экспоненциальной задержкой и учётом Retry-After.
func (c *Client) send(ctx context.Context, op, path string, body []byte) ([]byte, error) {
	endpoint := c.baseURL + path
	backoff := initialBackoff

	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("ozon: %s: %w", op, err)
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			return nil, fmt.Errorf("ozon: %s: build request: %w", op, err)
		}
		req.Header.Set("Client-Id", c.creds.ClientID)
		req.Header.Set("Api-Key", c.creds.APIKey)
		req.Header.Set("Content-Type", "application/json")

		resp, err := c.httpClient.Do(req)
		if err != nil {
			lastErr = fmt.Errorf("ozon: %s: request failed: %w", op, err)
			if !isRetryableNetErr(err) || attempt == maxAttempts {
				break
			}
			if err := sleepWithContext(ctx, backoff); err != nil {
				return nil, fmt.Errorf("ozon: %s: %w", op, err)
			}
			backoff *= 2
			continue
		}

		respBody, readErr := io.ReadAll(resp.Body)
		if closeErr := resp.Body.Close(); closeErr != nil && readErr == nil {
			readErr = closeErr
		}
		if readErr != nil {
			lastErr = fmt.Errorf("ozon: %s: read response body: %w", op, readErr)
			if !isRetryableNetErr(readErr) || attempt == maxAttempts {
				break
			}
			if err := sleepWithContext(ctx, backoff); err != nil {
				return nil, fmt.Errorf("ozon: %s: %w", op, err)
			}
			backoff *= 2
			continue
		}

		if resp.StatusCode < http.StatusOK || resp.StatusCode > 299 {
			lastErr = fmt.Errorf(
				"ozon: %s: unexpected status %d: %s",
				op, resp.StatusCode, truncateBody(respBody),
			)
			if !isRetryableStatus(resp.StatusCode) || attempt == maxAttempts {
				break
			}
			wait := backoff
			if isRetryAfterStatus(resp.StatusCode) {
				if d, ok := parseRetryAfter(resp.Header); ok {
					wait = d
				}
			}
			if err := sleepWithContext(ctx, wait); err != nil {
				return nil, fmt.Errorf("ozon: %s: %w", op, err)
			}
			backoff *= 2
			continue
		}

		return respBody, nil
	}

	if lastErr == nil {
		lastErr = fmt.Errorf("ozon: %s: request failed after %d attempts", op, maxAttempts)
	}

	return nil, lastErr
}

// isRetryableStatus сообщает, нужно ли повторять запрос при данном коде ответа.
func isRetryableStatus(status int) bool {
	return status == http.StatusTooManyRequests || status >= http.StatusInternalServerError
}

// isRetryAfterStatus сообщает, учитывается ли Retry-After для данного кода.
func isRetryAfterStatus(status int) bool {
	return status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable
}

// isRetryableNetErr сообщает, относится ли ошибка к временным сетевым сбоям.
//
// Отмена и истечение контекста временными не считаются: повтор бессмыслен.
func isRetryableNetErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}

	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}

	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

// sleepWithContext ждёт заданную паузу, прерываясь при отмене контекста.
func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}

	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// parseRetryAfter разбирает заголовок Retry-After как целое число секунд.
func parseRetryAfter(header http.Header) (time.Duration, bool) {
	value := strings.TrimSpace(header.Get("Retry-After"))
	if value == "" {
		return 0, false
	}

	seconds, err := strconv.Atoi(value)
	if err != nil || seconds < 0 {
		return 0, false
	}

	return time.Duration(seconds) * time.Second, true
}

// truncateBody обрезает тело ответа до maxErrorBodyRunes символов.
func truncateBody(body []byte) string {
	text := strings.TrimSpace(string(body))
	if text == "" {
		return "<empty body>"
	}

	runes := []rune(text)
	if len(runes) > maxErrorBodyRunes {
		return string(runes[:maxErrorBodyRunes]) + "... (truncated)"
	}

	return text
}

// clampOrdersLimit приводит размер страницы отправлений к допустимым границам.
func clampOrdersLimit(limit int) int {
	if limit <= 0 {
		limit = defaultOrdersLimit
	}
	if limit > maxOrdersLimit {
		limit = maxOrdersLimit
	}
	if limit < minOrdersLimit {
		limit = minOrdersLimit
	}

	return limit
}

// clampStocksLimit приводит размер страницы остатков к допустимым границам.
func clampStocksLimit(limit int) int {
	if limit <= 0 {
		limit = defaultStocksLimit
	}
	if limit > maxStocksLimit {
		limit = maxStocksLimit
	}
	if limit < minStocksLimit {
		limit = minStocksLimit
	}

	return limit
}

// parseOzonTime разбирает время Ozon; при неудаче возвращает нулевое время.
func parseOzonTime(value string) time.Time {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}
	}

	layouts := []string{
		time.RFC3339,
		time.RFC3339Nano,
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
	}
	for _, layout := range layouts {
		parsed, err := time.Parse(layout, value)
		if err == nil {
			return parsed.UTC()
		}
	}

	return time.Time{}
}

// ozonStatusMapping сопоставляет статус/субстатус Ozon нормализованному статусу.
var ozonStatusMapping = map[string]marketplace.OrderStatus{
	"cancelled":                    marketplace.OrderStatusCancelled,
	"cancelled_from_split_pending": marketplace.OrderStatusCancelled,
	"delivered":                    marketplace.OrderStatusDelivered,
	"returned":                     marketplace.OrderStatusReturned,
	"returned_from_delivery":       marketplace.OrderStatusReturned,
	"shipped":                      marketplace.OrderStatusShipped,
	"sent_by_seller":               marketplace.OrderStatusShipped,
	"delivering":                   marketplace.OrderStatusShipped,
	"awaiting_deliver":             marketplace.OrderStatusAssembling,
	"awaiting_packaging":           marketplace.OrderStatusAssembling,
	"acceptance_in_progress":       marketplace.OrderStatusAssembling,
	"awaiting_registration":        marketplace.OrderStatusAssembling,
	"awaiting_approve":             marketplace.OrderStatusAssembling,
	"arbitration":                  marketplace.OrderStatusAssembling,
	"client_arbitration":           marketplace.OrderStatusAssembling,
	"created":                      marketplace.OrderStatusAssembling,
}

// normalizeStatus переводит статус (затем субстатус) Ozon в статус ядра.
//
// Если ни статус, ни субстатус не известны, возвращается OrderStatusCreated.
func normalizeStatus(p posting) marketplace.OrderStatus {
	if status, ok := ozonStatusMapping[strings.ToLower(strings.TrimSpace(p.Status))]; ok {
		return status
	}
	if substatus, ok := ozonStatusMapping[strings.ToLower(strings.TrimSpace(p.Substatus))]; ok {
		return substatus
	}

	return marketplace.OrderStatusCreated
}

// visibilityAll — значение фильтра visibility, возвращающее все товары.
const visibilityAll = "ALL"

// ordersRequest — тело запроса POST /v4/posting/fbs/list.
//
// Поля offset здесь нет: v4 ведёт постраничный обход непрозрачным курсором.
// marketplace.OrdersRequest.Offset для Ozon не используется и не отправляется.
type ordersRequest struct {
	// Cursor опускается, если пуст: это запрос первой страницы.
	Cursor   string       `json:"cursor,omitempty"`
	Filter   ordersFilter `json:"filter"`
	Limit    int          `json:"limit"`
	SortDir  string       `json:"sort_dir"`
	Translit bool         `json:"translit"`
	With     ordersWith   `json:"with"`
}

// ordersFilter — период выборки отправлений в формате RFC3339 (UTC).
type ordersFilter struct {
	Since string `json:"since"`
	To    string `json:"to"`
}

// ordersWith — дополнительные блоки данных в ответе.
type ordersWith struct {
	AnalyticsData bool `json:"analytics_data"`
	FinancialData bool `json:"financial_data"`
}

// ordersResponse — ответ POST /v4/posting/fbs/list.
//
// В отличие от v3 в v4 нет обёртки result: отправления, признак продолжения и
// курсор лежат на верхнем уровне ответа.
type ordersResponse struct {
	Cursor  string `json:"cursor"`
	HasNext bool   `json:"has_next"`
	// Postings хранится сырыми байтами, чтобы RawData был точной копией.
	Postings []json.RawMessage `json:"postings"`
}

// posting — отправление Ozon (только используемые поля).
type posting struct {
	PostingNumber string `json:"posting_number"`
	OrderNumber   string `json:"order_number"`
	// OrderID читается для полноты разбора; его значение остаётся в RawData.
	OrderID      int64  `json:"order_id"`
	Status       string `json:"status"`
	Substatus    string `json:"substatus"`
	InProcessAt  string `json:"in_process_at"`
	ShipmentDate string `json:"shipment_date"`
	Customer     struct {
		Name    string `json:"name"`
		Address struct {
			AddressTail string `json:"address_tail"`
		} `json:"address"`
	} `json:"customer"`
	Addressee struct {
		Name string `json:"name"`
	} `json:"addressee"`
	// Products хранится сырыми байтами для точного RawData позиций.
	Products []json.RawMessage `json:"products"`
}

// postingProduct — позиция отправления Ozon (схема v4).
//
// В v4 цена приходит объектом price{amount, currency}, а не строкой, и
// отдельного поля currency_code у позиции нет.
type postingProduct struct {
	SKU      int64        `json:"sku"`
	OfferID  string       `json:"offer_id"`
	Name     string       `json:"name"`
	Quantity int32        `json:"quantity"`
	Price    postingPrice `json:"price"`
}

// postingPrice — цена позиции в v4: сумма строкой и код валюты.
type postingPrice struct {
	Amount   string `json:"amount"`
	Currency string `json:"currency"`
}

// stocksRequest — тело запроса POST /v4/product/info/stocks.
type stocksRequest struct {
	// Cursor опускается, если пуст: это запрос первой страницы.
	Cursor string       `json:"cursor,omitempty"`
	Filter stocksFilter `json:"filter"`
	Limit  int          `json:"limit"`
}

// stocksFilter — фильтр остатков.
type stocksFilter struct {
	Visibility string `json:"visibility"`
}

// stocksResponse — ответ POST /v4/product/info/stocks.
type stocksResponse struct {
	Cursor string       `json:"cursor"`
	Items  []stocksItem `json:"items"`
	// Total и TotalItems приходят от площадки, но для постраничного обхода
	// достаточно курсора.
	Total      int `json:"total"`
	TotalItems int `json:"total_items"`
}

// stocksItem — товар с остатками по складам.
type stocksItem struct {
	OfferID   string `json:"offer_id"`
	ProductID int64  `json:"product_id"`
	// Stocks хранится сырыми байтами для точного RawData остатков.
	Stocks []json.RawMessage `json:"stocks"`
}

// stockEntry — агрегированная строка остатков по типу склада.
type stockEntry struct {
	Type         string  `json:"type"`
	Present      int     `json:"present"`
	Reserved     int     `json:"reserved"`
	WarehouseIDs []int64 `json:"warehouse_ids"`
	SKU          int64   `json:"sku"`
	ShipmentType string  `json:"shipment_type"`
}
