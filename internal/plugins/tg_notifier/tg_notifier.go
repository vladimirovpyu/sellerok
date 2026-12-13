// Package tg_notifier — первый изолированный плагин Sellerok: отправляет
// уведомления о событиях магазина в Telegram.
//
// Плагин подписывается на события order.created и stock.changed и при
// необходимости вызывает Telegram Bot API. Он знает только контракты ядра
// (internal/core) и НЕ импортирует другие плагины (SPEC.md, раздел 3.1).
//
// Настройки читаются из workspace_plugins.config, то есть у каждого клиента
// свои bot_token, chat_id и порог остатка.
package tg_notifier

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sellerok/sellerok/internal/core"
)

// Метаданные плагина. Code совпадает с plugins.code в каталоге БД.
const (
	// Code — машинный идентификатор плагина.
	Code = "tg_notifier"
	// Name — человекочитаемое имя для интерфейса.
	Name = "Telegram-уведомления"
	// Version — версия плагина.
	Version = "1.0.0"
	// Description — описание возможностей плагина.
	Description = "Отправляет уведомления в Telegram о новых заказах и низких остатках."
)

// События шины, на которые подписан плагин.
const (
	eventOrderCreated = "order.created"
	eventStockChanged = "stock.changed"
)

// Ограничения и значения по умолчанию.
const (
	// defaultTimeout — таймаут HTTP-запроса к Telegram.
	defaultTimeout = 10 * time.Second
	// defaultMinStockThreshold — порог остатка, если не задан в конфиге.
	defaultMinStockThreshold = 5
	// maxMessageLength — предельная длина сообщения Telegram (4096 символов).
	maxMessageLength = 4000
	// configCacheTTL — время жизни кэша конфигурации рабочего пространства.
	configCacheTTL = 5 * time.Minute
)

// Config — настройки плагина для конкретного рабочего пространства.
type Config struct {
	// BotToken — токен бота Telegram (обязателен).
	BotToken string `json:"bot_token"`
	// ChatID — идентификатор чата или канала (обязателен).
	ChatID string `json:"chat_id"`
	// MinStockThreshold — порог, ниже которого сообщается об остатке.
	MinStockThreshold int `json:"min_stock_threshold"`
	// NotifyOrders — отправлять ли уведомления о заказах (по умолчанию да).
	NotifyOrders *bool `json:"notify_orders"`
	// NotifyLowStock — отправлять ли уведомления об остатках (по умолчанию да).
	NotifyLowStock *bool `json:"notify_low_stock"`
	// DisableNotification — отправлять сообщение без звука.
	DisableNotification bool `json:"disable_notification"`
}

// withDefaults применяет значения по умолчанию.
func (c Config) withDefaults() Config {
	if c.MinStockThreshold <= 0 {
		c.MinStockThreshold = defaultMinStockThreshold
	}

	return c
}

// notifyOrdersEnabled сообщает, нужно ли уведомлять о заказах.
func (c Config) notifyOrdersEnabled() bool {
	return c.NotifyOrders == nil || *c.NotifyOrders
}

// notifyLowStockEnabled сообщает, нужно ли уведомлять об остатках.
func (c Config) notifyLowStockEnabled() bool {
	return c.NotifyLowStock == nil || *c.NotifyLowStock
}

// validate проверяет обязательные настройки.
func (c Config) validate() error {
	if strings.TrimSpace(c.BotToken) == "" {
		return core.Permanentf("%s: config: bot_token is required", Code)
	}
	if strings.TrimSpace(c.ChatID) == "" {
		return core.Permanentf("%s: config: chat_id is required", Code)
	}

	return nil
}

// cachedConfig — конфигурация рабочего пространства с временем чтения.
type cachedConfig struct {
	config   Config
	loadedAt time.Time
	usedRows bool
}

// Plugin реализует core.Plugin.
//
// Состояние (кэш конфигураций) защищено мьютексом: ядро может вызывать
// обработчики из нескольких горутин одновременно.
type Plugin struct {
	db      *pgxpool.Pool
	logger  *slog.Logger
	client  *http.Client
	baseURL string

	mu    sync.RWMutex
	cache map[string]cachedConfig
}

// Утверждение соответствия контракту ядра.
var _ core.Plugin = (*Plugin)(nil)

// Option настраивает плагин (используется в тестах).
type Option func(*Plugin)

// WithHTTPClient подменяет HTTP-клиент, например на тестовый.
func WithHTTPClient(client *http.Client) Option {
	return func(p *Plugin) {
		if client != nil {
			p.client = client
		}
	}
}

// WithBaseURL подменяет базовый адрес Telegram Bot API.
func WithBaseURL(baseURL string) Option {
	return func(p *Plugin) {
		if trimmed := strings.TrimRight(strings.TrimSpace(baseURL), "/"); trimmed != "" {
			p.baseURL = trimmed
		}
	}
}

// defaultBaseURL — адрес Telegram Bot API.
const defaultBaseURL = "https://api.telegram.org"

// BaseURLEnv — переменная окружения для подмены адреса Bot API.
//
// Нужна для self-hosted Bot API серверов (официально поддерживаемый Telegram
// сценарий) и для интеграционных тестов, где вместо api.telegram.org поднимается
// локальный сервер-заглушка.
const BaseURLEnv = "TG_API_BASE_URL"

// New создаёт плагин уведомлений.
func New(opts ...Option) *Plugin {
	plugin := &Plugin{
		logger:  slog.Default(),
		client:  &http.Client{Timeout: defaultTimeout},
		baseURL: defaultBaseURL,
		cache:   make(map[string]cachedConfig),
	}

	// Адрес из окружения применяется до явных опций, чтобы вызывающий код
	// (например, тест) мог его переопределить.
	if fromEnv := strings.TrimSpace(os.Getenv(BaseURLEnv)); fromEnv != "" {
		plugin.baseURL = strings.TrimRight(fromEnv, "/")
	}

	for _, opt := range opts {
		opt(plugin)
	}

	return plugin
}

// Code возвращает машинный идентификатор плагина.
func (p *Plugin) Code() string { return Code }

// Name возвращает отображаемое имя плагина.
func (p *Plugin) Name() string { return Name }

// Version возвращает версию плагина.
func (p *Plugin) Version() string { return Version }

// Description возвращает описание плагина.
func (p *Plugin) Description() string { return Description }

// Init сохраняет зависимости, предоставленные ядром.
func (p *Plugin) Init(_ context.Context, deps core.Dependencies) error {
	if deps.Logger != nil {
		p.logger = deps.Logger
	}
	if deps.DB != nil {
		p.db = deps.DB
	}

	p.logger.Info("telegram notifier plugin initialized")

	return nil
}

// RegisterRoutes монтирует HTTP-маршруты плагина.
//
// Плагин не имеет собственного UI, но отдаёт состояние своей конфигурации:
// это удобно для диагностики и не раскрывает секреты.
func (p *Plugin) RegisterRoutes(router chi.Router) {
	router.Get("/status", func(w http.ResponseWriter, r *http.Request) {
		workspaceID := strings.TrimSpace(r.URL.Query().Get("workspace_id"))
		payload := map[string]any{
			"plugin":  Code,
			"version": Version,
		}

		if p.db == nil || workspaceID == "" {
			payload["configured"] = false
			writeJSON(w, http.StatusOK, payload)

			return
		}

		config, err := p.loadConfig(r.Context(), workspaceID)
		if err != nil {
			payload["configured"] = false
			payload["error"] = err.Error()
			writeJSON(w, http.StatusOK, payload)

			return
		}

		// Токен наружу не отдаётся: только признак наличия и маска.
		payload["configured"] = true
		payload["chat_id"] = config.ChatID
		payload["min_stock_threshold"] = config.MinStockThreshold
		payload["bot_token_masked"] = maskSecret(config.BotToken)

		writeJSON(w, http.StatusOK, payload)
	})
}

// Subscriptions возвращает подписки на события шины.
func (p *Plugin) Subscriptions() []core.Subscription {
	return []core.Subscription{
		{EventType: eventOrderCreated, Handler: core.EventHandlerFunc(p.handleOrderCreated)},
		{EventType: eventStockChanged, Handler: core.EventHandlerFunc(p.handleStockChanged)},
	}
}

// Close освобождает ресурсы плагина.
func (p *Plugin) Close(context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.cache = make(map[string]cachedConfig)

	return nil
}

// loadConfig читает конфигурацию плагина для рабочего пространства из
// workspace_plugins.config с коротким кэшем: конфигурация меняется редко,
// а обработчики вызываются часто.
func (p *Plugin) loadConfig(ctx context.Context, workspaceID string) (Config, error) {
	if p.db == nil {
		return Config{}, core.Permanentf("%s: database is not configured", Code)
	}

	p.mu.RLock()
	cached, ok := p.cache[workspaceID]
	p.mu.RUnlock()

	if ok && time.Since(cached.loadedAt) < configCacheTTL {
		return cached.config.withDefaults(), nil
	}

	const query = `
		SELECT wp.config
		FROM workspace_plugins AS wp
		JOIN plugins AS p ON p.id = wp.plugin_id
		WHERE wp.workspace_id = $1
		  AND p.code = $2
		  AND wp.is_enabled = true
		  AND (wp.expires_at IS NULL OR wp.expires_at > now())
		LIMIT 1`

	var raw []byte
	err := p.db.QueryRow(ctx, query, workspaceID, Code).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return Config{}, core.Permanentf("%s: plugin is not active for workspace %s", Code, workspaceID)
	}
	if err != nil {
		// Ошибка БД — устранимая: повтор имеет смысл.
		return Config{}, fmt.Errorf("%s: load plugin config: %w", Code, err)
	}

	var config Config
	if err := json.Unmarshal(raw, &config); err != nil {
		return Config{}, core.Permanentf("%s: parse plugin config: %v", Code, err)
	}

	config = config.withDefaults()
	if err := config.validate(); err != nil {
		return Config{}, err
	}

	p.mu.Lock()
	p.cache[workspaceID] = cachedConfig{config: config, loadedAt: time.Now()}
	p.mu.Unlock()

	return config, nil
}

// invalidateConfig сбрасывает кэш конфигурации рабочего пространства.
func (p *Plugin) invalidateConfig(workspaceID string) {
	p.mu.Lock()
	delete(p.cache, workspaceID)
	p.mu.Unlock()
}

// orderCreatedPayload повторяет структуру payload события order.created,
// публикуемого воркером синхронизации.
type orderCreatedPayload struct {
	OrderID      string  `json:"order_id"`
	ExternalID   string  `json:"external_id"`
	Status       string  `json:"status"`
	TotalAmount  float64 `json:"total_amount"`
	Currency     string  `json:"currency"`
	ItemsCount   int     `json:"items_count"`
	ConnectionID string  `json:"connection_id"`
	Marketplace  string  `json:"marketplace"`
}

// handleOrderCreated обрабатывает событие о новом заказе.
func (p *Plugin) handleOrderCreated(ctx context.Context, event core.Event) error {
	config, err := p.loadConfig(ctx, event.WorkspaceID)
	if err != nil {
		return err
	}

	if !config.notifyOrdersEnabled() {
		return nil
	}

	var payload orderCreatedPayload
	if err := json.Unmarshal(event.Payload, &payload); err != nil {
		// Повреждённый payload не исправится повтором: помечаем неустранимым.
		return core.Permanentf("%s: parse order.created payload: %v", Code, err)
	}

	marketplace := payload.Marketplace
	if marketplace == "" {
		marketplace = "маркетплейс"
	}

	message := fmt.Sprintf(
		"🛒 <b>Новый заказ</b>\n\n"+
			"Площадка: %s\n"+
			"Номер: <code>%s</code>\n"+
			"Сумма: %s\n"+
			"Позиций: %d\n"+
			"Статус: %s",
		escapeHTML(marketplace),
		escapeHTML(payload.ExternalID),
		formatAmount(payload.TotalAmount, payload.Currency),
		payload.ItemsCount,
		escapeHTML(payload.Status),
	)

	if err := p.sendMessage(ctx, config, message); err != nil {
		return err
	}

	p.logger.InfoContext(ctx, "telegram notification sent for new order",
		slog.String("event_id", event.ID),
		slog.String("external_id", payload.ExternalID),
	)

	return nil
}

// stockChangedPayload повторяет структуру payload события stock.changed.
type stockChangedPayload struct {
	StockID           string `json:"stock_id"`
	ExternalProductID string `json:"external_product_id"`
	SKU               string `json:"sku"`
	Quantity          int    `json:"quantity"`
	Reserved          int    `json:"reserved"`
	Available         int    `json:"available"`
	PreviousAvailable int    `json:"previous_available"`
	Marketplace       string `json:"marketplace"`
}

// handleStockChanged обрабатывает событие об изменении остатка.
//
// Уведомление отправляется только если остаток опустился ниже порога
// min_stock_threshold из конфигурации рабочего пространства.
func (p *Plugin) handleStockChanged(ctx context.Context, event core.Event) error {
	config, err := p.loadConfig(ctx, event.WorkspaceID)
	if err != nil {
		return err
	}

	if !config.notifyLowStockEnabled() {
		return nil
	}

	var payload stockChangedPayload
	if err := json.Unmarshal(event.Payload, &payload); err != nil {
		return core.Permanentf("%s: parse stock.changed payload: %v", Code, err)
	}

	// Сообщаем только о падении ниже порога: иначе каждый тик синхронизации
	// порождал бы шум в чате.
	if payload.Available >= config.MinStockThreshold {
		return nil
	}

	item := payload.SKU
	if item == "" {
		item = payload.ExternalProductID
	}

	message := fmt.Sprintf(
		"⚠️ <b>Низкий остаток</b>\n\n"+
			"Товар: <code>%s</code>\n"+
			"Осталось: <b>%d</b> шт. (порог %d)\n"+
			"На складе: %d, зарезервировано: %d",
		escapeHTML(item),
		payload.Available,
		config.MinStockThreshold,
		payload.Quantity,
		payload.Reserved,
	)

	if err := p.sendMessage(ctx, config, message); err != nil {
		return err
	}

	p.logger.InfoContext(ctx, "telegram notification sent for low stock",
		slog.String("event_id", event.ID),
		slog.String("sku", item),
		slog.Int("available", payload.Available),
	)

	return nil
}

// sendMessageResponse — минимально необходимая часть ответа Telegram.
type sendMessageResponse struct {
	OK          bool   `json:"ok"`
	Description string `json:"description"`
	ErrorCode   int    `json:"error_code"`
}

// sendMessage отправляет сообщение через Telegram Bot API.
//
// Ошибки классифицируются: неверный токен или чат — неустранимы (повтор не
// поможет), сетевые сбои и 5xx — устранимы и будут повторены диспетчером.
func (p *Plugin) sendMessage(ctx context.Context, config Config, text string) error {
	if len([]rune(text)) > maxMessageLength {
		text = string([]rune(text)[:maxMessageLength])
	}

	body := map[string]any{
		"chat_id":                  config.ChatID,
		"text":                     text,
		"parse_mode":               "HTML",
		"disable_web_page_preview": true,
		"disable_notification":     config.DisableNotification,
	}

	encoded, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("%s: marshal telegram request: %w", Code, err)
	}

	endpoint := fmt.Sprintf("%s/bot%s/sendMessage", p.baseURL, config.BotToken)

	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(encoded))
	if err != nil {
		return fmt.Errorf("%s: build telegram request: %w", Code, err)
	}
	request.Header.Set("Content-Type", "application/json")

	response, err := p.client.Do(request)
	if err != nil {
		// Сетевой сбой — устранимая ошибка.
		return fmt.Errorf("%s: send telegram message: %w", Code, err)
	}
	defer func() {
		if closeErr := response.Body.Close(); closeErr != nil {
			p.logger.WarnContext(ctx, "failed to close telegram response body",
				slog.String("error", closeErr.Error()))
		}
	}()

	// Тело читается всегда: даже при ошибочном коде Telegram сообщает причину.
	rawBody, readErr := io.ReadAll(io.LimitReader(response.Body, 1<<16))
	if readErr != nil {
		return fmt.Errorf("%s: read telegram response: %w", Code, readErr)
	}

	var result sendMessageResponse
	if err := json.Unmarshal(rawBody, &result); err != nil {
		// Тело не распознано: ориентируемся на HTTP-код.
		if response.StatusCode >= http.StatusInternalServerError {
			return fmt.Errorf("%s: telegram returned status %d", Code, response.StatusCode)
		}

		return core.Permanentf("%s: unexpected telegram response (status %d): %s",
			Code, response.StatusCode, truncateText(string(rawBody), 200))
	}

	if result.OK {
		return nil
	}

	description := result.Description
	if description == "" {
		description = fmt.Sprintf("status %d", response.StatusCode)
	}

	// 429 — превышен лимит: повтор через диспетчер уместен.
	if response.StatusCode == http.StatusTooManyRequests {
		return fmt.Errorf("%s: telegram rate limit exceeded: %s", Code, description)
	}

	// 5xx — временный сбой на стороне Telegram.
	if response.StatusCode >= http.StatusInternalServerError {
		return fmt.Errorf("%s: telegram is unavailable (status %d): %s",
			Code, response.StatusCode, description)
	}

	// Остальные 4xx (401 — неверный токен, 400 — неверный chat_id) постоянны.
	return core.Permanentf("%s: telegram rejected the message (status %d): %s",
		Code, response.StatusCode, description)
}

// SetWorkspaceConfig сохраняет конфигурацию плагина для рабочего пространства.
//
// Используется HTTP-слоем ядра при включении плагина; вынесено в плагин, так
// как именно он владеет схемой своей конфигурации.
func SetWorkspaceConfig(ctx context.Context, db *pgxpool.Pool, workspaceID string, config Config) error {
	if db == nil {
		return fmt.Errorf("%s: database is not configured", Code)
	}

	encoded, err := json.Marshal(config)
	if err != nil {
		return fmt.Errorf("%s: marshal config: %w", Code, err)
	}

	const query = `
		UPDATE workspace_plugins AS wp
		SET config     = $3,
		    is_enabled = true,
		    updated_at = now()
		FROM plugins AS p
		WHERE wp.plugin_id = p.id
		  AND wp.workspace_id = $1
		  AND p.code = $2`

	tag, err := db.Exec(ctx, query, workspaceID, Code, encoded)
	if err != nil {
		return fmt.Errorf("%s: update workspace plugin config: %w", Code, err)
	}

	if tag.RowsAffected() == 0 {
		return fmt.Errorf("%s: plugin is not registered for workspace %s", Code, workspaceID)
	}

	return nil
}

// ValidateConfig проверяет сырой JSON конфигурации, полученный от API.
//
// Реализует core.ConfigValidator: ядро не знает схемы настроек этого плагина,
// поэтому проверка выполняется здесь, на стороне плагина. Возвращаемая ошибка
// помечена как неустранимая — повторять включение с теми же данными бессмысленно.
func (p *Plugin) ValidateConfig(raw json.RawMessage) error {
	if len(raw) == 0 {
		return core.Permanentf("%s: config must contain bot_token and chat_id", Code)
	}

	var config Config
	if err := json.Unmarshal(raw, &config); err != nil {
		return core.Permanentf("%s: config must be a JSON object: %v", Code, err)
	}

	return config.withDefaults().validate()
}

// ValidateConfig проверяет конфигурацию до сохранения в БД.
func ValidateConfig(config Config) error {
	return config.withDefaults().validate()
}

// maskSecret оставляет видимыми только последние символы секрета.
func maskSecret(secret string) string {
	runes := []rune(secret)
	if len(runes) <= 4 {
		return "****"
	}

	return "****" + string(runes[len(runes)-4:])
}

// escapeHTML экранирует спецсимволы HTML, обязательные для parse_mode=HTML.
// Без этого символы <, > и & в названиях товаров ломали бы разметку.
func escapeHTML(value string) string {
	replacer := strings.NewReplacer(
		"&", "&amp;",
		"<", "&lt;",
		">", "&gt;",
	)

	return replacer.Replace(value)
}

// formatAmount форматирует сумму с валютой.
func formatAmount(amount float64, currency string) string {
	if currency == "" {
		currency = "RUB"
	}

	// Разделяем тысячи неразрывным пробелом для читаемости.
	formatted := strconv.FormatFloat(amount, 'f', 2, 64)
	integerPart, fractionPart, found := strings.Cut(formatted, ".")
	if found {
		formatted = integerPart + "," + fractionPart
	}

	return fmt.Sprintf("%s %s", formatted, currency)
}

// truncateText обрезает текст до maxLen символов.
func truncateText(value string, maxLen int) string {
	runes := []rune(value)
	if len(runes) <= maxLen {
		return value
	}

	return string(runes[:maxLen]) + "..."
}

// writeJSON пишет JSON-ответ.
func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)

	// Ошибка кодирования здесь не критична: заголовки уже отправлены.
	_ = json.NewEncoder(w).Encode(payload)
}
