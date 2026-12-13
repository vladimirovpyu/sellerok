// Package marketplace описывает единые (нормализованные) структуры данных,
// к которым ядро приводит ответы всех маркетплейсов, а также контракт клиента
// маркетплейса (SPEC.md, раздел 3.4).
//
// Плагины и воркеры синхронизации работают только с этими типами и не знают
// деталей конкретных API. Оригинальный ответ площадки всегда сохраняется в
// RawData, чтобы будущие кастомные плагины имели доступ к полному набору полей.
package marketplace

import (
	"context"
	"encoding/json"
	"time"
)

// Kind — тип маркетплейса; совпадает со значениями ENUM marketplace_kind в БД.
type Kind string

// Поддерживаемые маркетплейсы.
const (
	KindOzon         Kind = "ozon"
	KindWildberries  Kind = "wildberries"
	KindYandexMarket Kind = "yandex_market"
)

// OrderStatus — нормализованный статус заказа; совпадает со значениями
// ENUM order_status в БД.
type OrderStatus string

// Нормализованные статусы заказа.
const (
	OrderStatusCreated    OrderStatus = "created"
	OrderStatusAssembling OrderStatus = "assembling"
	OrderStatusShipped    OrderStatus = "shipped"
	OrderStatusDelivered  OrderStatus = "delivered"
	OrderStatusCancelled  OrderStatus = "cancelled"
	OrderStatusReturned   OrderStatus = "returned"
)

// Order — заказ (в терминах Ozon — отправление/posting), приведённый к ядру.
type Order struct {
	// ExternalID — идентификатор заказа на площадке; уникален в рамках подключения.
	ExternalID string
	// ExternalNumber — человекочитаемый номер заказа на площадке.
	ExternalNumber string
	// Status — нормализованный статус.
	Status OrderStatus
	// CustomerName — имя покупателя, если площадка его отдаёт.
	CustomerName string
	// TotalAmount — сумма заказа в валюте Currency.
	TotalAmount float64
	// Currency — трёхбуквенный код валюты (RUB по умолчанию).
	Currency string
	// DeliveryAddress — адрес доставки в текстовом виде.
	DeliveryAddress string
	// PlacedAt — время оформления заказа; обязательно для записи в БД.
	PlacedAt time.Time
	// Items — позиции заказа.
	Items []OrderItem
	// RawData — оригинальный JSON объекта с площадки.
	RawData json.RawMessage
}

// OrderItem — позиция заказа, приведённая к ядру.
type OrderItem struct {
	// ExternalItemID — идентификатор позиции на площадке; в рамках заказа уникален.
	ExternalItemID string
	// SKU — артикул продавца (Ozon: offer_id), используется для привязки к products.
	SKU string
	// Name — название товара.
	Name string
	// Quantity — количество единиц.
	Quantity int
	// UnitPrice — цена за единицу.
	UnitPrice float64
	// TotalPrice — сумма по позиции.
	TotalPrice float64
	// Currency — валюта позиции.
	Currency string
	// RawData — оригинальный JSON позиции с площадки.
	RawData json.RawMessage
}

// Stock — остаток товара, приведённый к ядру.
//
// ВАЖНО: площадки отдают агрегированные остатки (Ozon — по типу склада и списку
// складов), тогда как ядро хранит срез на пару (склад, товар площадки). Поэтому
// агрегат привязывается к одному каноническому складу (ExternalWarehouseID),
// а полный исходный объект сохраняется в RawData без потерь.
type Stock struct {
	// ExternalProductID — идентификатор товара на площадке (Ozon: sku).
	ExternalProductID string
	// ExternalWarehouseID — идентификатор склада на площадке.
	ExternalWarehouseID string
	// SKU — артикул продавца (Ozon: offer_id) для привязки к products.
	SKU string
	// ProductName — название товара, если площадка его отдаёт.
	ProductName string
	// Quantity — всего на складе (Ozon: present).
	Quantity int
	// Reserved — зарезервировано покупателями.
	Reserved int
	// Available — доступно к продаже (Quantity - Reserved, не меньше нуля).
	Available int
	// SyncedAt — момент получения данных.
	SyncedAt time.Time
	// RawData — оригинальный JSON объекта с площадки.
	RawData json.RawMessage
}

// OrdersRequest — параметры запроса списка заказов.
type OrdersRequest struct {
	// Since — начало периода (включительно).
	Since time.Time
	// To — конец периода (включительно).
	To time.Time
	// Offset — смещение для площадок с постраничной навигацией.
	// Ozon v4 навигацию по offset не поддерживает и игнорирует это поле.
	Offset int
	// Cursor — непрозрачный указатель следующей страницы для площадок
	// с курсорной навигацией (Ozon v4). Пустое значение — начало выборки.
	Cursor string
	// Limit — желаемый размер страницы.
	Limit int
}

// OrdersPage — страница заказов.
type OrdersPage struct {
	// Orders — заказы текущей страницы.
	Orders []Order
	// NextOffset — смещение следующей страницы для offset-навигации.
	NextOffset int
	// NextCursor — непрозрачный указатель следующей страницы для
	// курсорной навигации; пустое значение означает конец выборки.
	NextCursor string
	// HasMore — есть ли ещё страницы.
	HasMore bool
}

// StocksRequest — параметры запроса остатков.
type StocksRequest struct {
	// Cursor — указатель на следующую страницу (пустой — с начала).
	Cursor string
	// Limit — желаемый размер страницы.
	Limit int
}

// StocksPage — страница остатков.
type StocksPage struct {
	// Stocks — остатки текущей страницы.
	Stocks []Stock
	// NextCursor — курсор следующей страницы.
	NextCursor string
	// HasMore — есть ли ещё страницы.
	HasMore bool
}

// Credentials — учётные данные подключения к маркетплейсу.
// Хранятся в БД в зашифрованном виде и расшифровываются только на время запроса.
type Credentials struct {
	// ClientID — идентификатор клиента (Ozon: Client-Id).
	ClientID string
	// APIKey — секретный ключ (Ozon: Api-Key).
	APIKey string
	// ClientSecret — дополнительный секрет, если площадка его требует.
	ClientSecret string
}

// Client — контракт клиента маркетплейса, описанный на стороне потребителя
// (SPEC.md, раздел 3.2). Реализация создаётся под конкретное подключение.
type Client interface {
	// Kind возвращает тип маркетплейса, с которым работает клиент.
	Kind() Kind
	// FetchOrders возвращает страницу заказов за период или по курсору.
	FetchOrders(ctx context.Context, req OrdersRequest) (OrdersPage, error)
	// FetchStocks возвращает страницу остатков.
	FetchStocks(ctx context.Context, req StocksRequest) (StocksPage, error)
}

// ClientFactory создаёт клиента для конкретного подключения.
// Ядро использует фабрику, чтобы не зависеть от пакетов конкретных площадок
// (SPEC.md, раздел 3.1: core не импортирует plugins, но здесь — реестр клиентов).
type ClientFactory interface {
	// Create собирает клиент площадки по типу подключения и учётным данным.
	Create(kind Kind, creds Credentials) (Client, error)
}
