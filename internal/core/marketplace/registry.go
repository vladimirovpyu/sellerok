package marketplace

import (
	"errors"
	"fmt"
	"sort"
	"sync"
)

// ErrUnsupportedKind возвращается, если для маркетплейса не зарегистрирован клиент.
var ErrUnsupportedKind = errors.New("marketplace: no client registered for this kind")

// Constructor создаёт клиента по учётным данным подключения.
type Constructor func(creds Credentials) (Client, error)

// Registry сопоставляет тип маркетплейса конкретной реализации клиента.
//
// Реализации регистрируются извне (в cmd/api), поэтому пакет marketplace не
// импортирует пакеты конкретных площадок. Это сохраняет направление зависимостей
// ядра (SPEC.md, раздел 3.1) и позволяет добавлять маркетплейсы без правок ядра.
//
// Registry безопасен для конкурентного использования.
type Registry struct {
	mu           sync.RWMutex
	constructors map[Kind]Constructor
}

// NewRegistry создаёт пустой реестр клиентов.
func NewRegistry() *Registry {
	return &Registry{constructors: make(map[Kind]Constructor)}
}

// Register добавляет конструктор клиента для указанного маркетплейса.
// Повторная регистрация того же типа — ошибка: неоднозначность недопустима.
func (r *Registry) Register(kind Kind, constructor Constructor) error {
	if constructor == nil {
		return fmt.Errorf("marketplace: register %q: constructor is nil", kind)
	}
	if kind == "" {
		return errors.New("marketplace: register: kind must not be empty")
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if _, exists := r.constructors[kind]; exists {
		return fmt.Errorf("marketplace: register %q: already registered", kind)
	}

	r.constructors[kind] = constructor

	return nil
}

// Create собирает клиента для указанного маркетплейса.
func (r *Registry) Create(kind Kind, creds Credentials) (Client, error) {
	r.mu.RLock()
	constructor, ok := r.constructors[kind]
	r.mu.RUnlock()

	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnsupportedKind, kind)
	}

	client, err := constructor(creds)
	if err != nil {
		return nil, fmt.Errorf("marketplace: create %q client: %w", kind, err)
	}

	return client, nil
}

// Kinds возвращает типы маркетплейсов с зарегистрированными клиентами,
// в детерминированном порядке.
func (r *Registry) Kinds() []Kind {
	r.mu.RLock()
	defer r.mu.RUnlock()

	kinds := make([]string, 0, len(r.constructors))
	for kind := range r.constructors {
		kinds = append(kinds, string(kind))
	}
	sort.Strings(kinds)

	result := make([]Kind, 0, len(kinds))
	for _, kind := range kinds {
		result = append(result, Kind(kind))
	}

	return result
}

// Утверждение, что Registry удовлетворяет контракту ClientFactory.
var _ ClientFactory = (*Registry)(nil)
