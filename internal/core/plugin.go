package core

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Event — событие, прочитанное из таблицы domain_events (внутренняя шина, outbox).
// Поле Payload соответствует колонке payload JSONB.
type Event struct {
	// ID — идентификатор события (domain_events.id). Служит основой для
	// idempotency_key при записи в plugin_executions.
	ID string
	// WorkspaceID — рабочее пространство, в рамках которого возникло событие.
	WorkspaceID string
	// Type — тип события (domain_events.event_type), например "order.created".
	Type string
	// AggregateType — тип агрегата-источника, например "order".
	AggregateType string
	// AggregateID — идентификатор агрегата; может быть пустым.
	AggregateID string
	// Payload — тело события в виде сырого JSON.
	Payload []byte
	// Attempt — номер попытки обработки (domain_events.attempts + 1).
	Attempt int
}

// EventHandler обрабатывает одно событие из шины.
//
// Контракт идемпотентности (SPEC.md, раздел 3.3): обработчик ОБЯЗАН быть
// идемпотентным. Повторная доставка того же события не должна приводить к
// повторному бизнес-эффекту. Гарантия обеспечивается ядром через таблицу
// plugin_executions и уникальный idempotency_key, но обработчик не должен
// полагаться только на это.
//
// Возврат ошибки переводит событие в failed с увеличенным attempts;
// после исчерпания max_attempts ядро помечает событие как dead.
type EventHandler interface {
	HandleEvent(ctx context.Context, event Event) error
}

// EventHandlerFunc адаптирует функцию к интерфейсу EventHandler.
type EventHandlerFunc func(ctx context.Context, event Event) error

// HandleEvent реализует EventHandler.
func (f EventHandlerFunc) HandleEvent(ctx context.Context, event Event) error {
	return f(ctx, event)
}

// Subscription связывает тип события из domain_events с обработчиком.
type Subscription struct {
	// EventType — значение domain_events.event_type, например "order.created".
	// Допускается суффикс-шаблон "*" (например "order.*") для подписки на группу.
	EventType string
	// Handler — обработчик события.
	Handler EventHandler
}

// Dependencies — то, что ядро предоставляет плагину при инициализации.
// Плагин не создаёт собственные пулы соединений: он использует переданный DB.
type Dependencies struct {
	// Logger — структурированный логгер, уже обогащённый атрибутом плагина.
	Logger *slog.Logger
	// DB — пул соединений PostgreSQL, управляемый ядром.
	DB *pgxpool.Pool
	// WorkspaceID — рабочее пространство, для которого активируется плагин.
	// Пусто при инициализации вне контекста конкретного клиента.
	WorkspaceID string
}

// Plugin — единый контракт модуля расширения (SPEC.md, раздел 3.3).
//
// Реализация обязана быть безопасной для конкурентного использования:
// ядро может вызывать методы одного плагина из нескольких горутин.
//
// Порядок вызовов со стороны ядра:
//  1. Code/Name/Version — для идентификации при регистрации;
//  2. Init — один раз при активации плагина для рабочего пространства;
//  3. RegisterRoutes — при сборке HTTP-роутера;
//  4. Subscriptions — для подписки на события шины.
type Plugin interface {
	// Code — уникальный машиночитаемый идентификатор (совпадает с plugins.code),
	// например "price_optimizer". Только [a-z0-9_-].
	Code() string
	// Name — человекочитаемое имя для интерфейса.
	Name() string
	// Version — версия плагина, например "1.0.0".
	Version() string
	// Init инициализирует плагин: открывает ресурсы, проверяет конфигурацию.
	// Вызывается один раз; повторный вызов для того же WorkspaceID — ошибка
	// на стороне реестра.
	Init(ctx context.Context, deps Dependencies) error
	// RegisterRoutes монтирует HTTP-маршруты плагина в переданный роутер.
	// Ядро монтирует их под префиксом /api/v1/p/{code}, поэтому плагин
	// указывает пути относительно своего префикса.
	RegisterRoutes(router chi.Router)
	// Subscriptions возвращает подписки на события domain_events.
	// Может вернуть nil, если плагин не обрабатывает события.
	Subscriptions() []Subscription
}

// PluginMiddleware — необязательный интерфейс: плагин может предоставить
// HTTP-middleware, которое ядро применит к его группе маршрутов.
type PluginMiddleware interface {
	Middleware() func(http.Handler) http.Handler
}

// ConfigValidator — необязательный интерфейс: плагин проверяет собственную
// конфигурацию до сохранения в БД.
//
// Благодаря этому ядро (включая HTTP-слой) не знает схем конкретных плагинов и
// не импортирует их пакеты (SPEC.md, раздел 3.1): оно лишь спрашивает у
// зарегистрированного плагина, корректен ли переданный JSON.
type ConfigValidator interface {
	// ValidateConfig проверяет сырой JSON конфигурации.
	// Возвращает ошибку с понятным пользователю текстом.
	ValidateConfig(raw json.RawMessage) error
}

// PluginMetadata — необязательный интерфейс: плагин сообщает описание для UI.
type PluginMetadata interface {
	// Description возвращает краткое описание возможностей плагина.
	Description() string
}

// PluginCloser — необязательный интерфейс: плагин освобождает ресурсы
// при остановке приложения или деактивации для рабочего пространства.
type PluginCloser interface {
	Close(ctx context.Context) error
}
