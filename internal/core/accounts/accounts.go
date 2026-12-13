// Package accounts реализует управление кабинетами продавцов: рабочими
// пространствами (workspaces) и подключениями к маркетплейсам
// (marketplace_connections).
//
// Пакет относится к ядру и ничего не знает о плагинах (SPEC.md, раздел 3.1).
// API-ключи никогда не сохраняются в открытом виде: перед записью в БД они
// шифруются AES-256-GCM (пакет core/crypto).
package accounts

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sellerok/sellerok/internal/core/crypto"
	"github.com/sellerok/sellerok/internal/core/marketplace"
)

// Доменные ошибки пакета. HTTP-слой отображает их в коды ответов.
var (
	// ErrNotFound — запрошенная сущность не существует.
	ErrNotFound = errors.New("accounts: not found")
	// ErrSlugTaken — рабочее пространство с таким slug уже существует.
	ErrSlugTaken = errors.New("accounts: workspace slug is already taken")
	// ErrMarketplaceConnected — активное подключение этого маркетплейса уже есть.
	ErrMarketplaceConnected = errors.New("accounts: marketplace is already connected in this workspace")
	// ErrInvalidInput — некорректные входные данные.
	ErrInvalidInput = errors.New("accounts: invalid input")
	// ErrEncryptionUnavailable — шифрование не сконфигурировано.
	ErrEncryptionUnavailable = errors.New("accounts: encryption is not configured")
)

// slugNonAlnum вырезает всё, что не разрешено ограничением workspaces_slug_format.
var slugNonAlnum = regexp.MustCompile(`[^a-z0-9]+`)

// Service управляет рабочими пространствами и подключениями.
type Service struct {
	db     *pgxpool.Pool
	cipher *crypto.Cipher
	logger *slog.Logger
}

// NewService создаёт сервис. cipher обязателен: без него нельзя безопасно
// сохранить подключение, поэтому такой сервис вернёт ошибку при попытке записи.
func NewService(db *pgxpool.Pool, cipher *crypto.Cipher, logger *slog.Logger) *Service {
	if logger == nil {
		logger = slog.Default()
	}

	return &Service{db: db, cipher: cipher, logger: logger}
}

// Workspace — рабочее пространство продавца.
type Workspace struct {
	ID        string
	Name      string
	Slug      string
	OwnerID   string
	IsActive  bool
	CreatedAt time.Time
}

// CreateWorkspaceParams — параметры создания рабочего пространства.
type CreateWorkspaceParams struct {
	Name string
	// OwnerID — существующий пользователь-владелец. Если пусто, для MVP
	// создаётся тестовый пользователь (см. SPEC.md — авторизация вне рамок MVP).
	OwnerID string
}

// CreateWorkspace создаёт рабочее пространство и добавляет владельца
// в участники. Операция выполняется в одной транзакции.
func (s *Service) CreateWorkspace(ctx context.Context, params CreateWorkspaceParams) (*Workspace, error) {
	name := strings.TrimSpace(params.Name)
	if name == "" {
		return nil, fmt.Errorf("%w: name is required", ErrInvalidInput)
	}
	if len([]rune(name)) > 255 {
		return nil, fmt.Errorf("%w: name is too long", ErrInvalidInput)
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("accounts: begin transaction: %w", err)
	}
	// Откат безопасен и после успешного Commit (вернёт ErrTxClosed).
	defer func() {
		if rollbackErr := tx.Rollback(ctx); rollbackErr != nil && !errors.Is(rollbackErr, pgx.ErrTxClosed) {
			s.logger.ErrorContext(ctx, "failed to rollback transaction",
				slog.String("error", rollbackErr.Error()))
		}
	}()

	ownerID, err := s.resolveOwner(ctx, tx, params.OwnerID)
	if err != nil {
		return nil, err
	}

	slug, err := s.uniqueSlug(ctx, tx, name)
	if err != nil {
		return nil, err
	}

	var ws Workspace
	err = tx.QueryRow(ctx, `
		INSERT INTO workspaces (name, slug, owner_id)
		VALUES ($1, $2, $3)
		RETURNING id, name, slug, owner_id, is_active, created_at`,
		name, slug, ownerID,
	).Scan(&ws.ID, &ws.Name, &ws.Slug, &ws.OwnerID, &ws.IsActive, &ws.CreatedAt)
	if err != nil {
		// Параллельная вставка могла занять slug между проверкой и INSERT.
		if isUniqueViolation(err, "workspaces_slug_uniq_alive") {
			return nil, fmt.Errorf("%w: %q", ErrSlugTaken, slug)
		}

		return nil, fmt.Errorf("accounts: insert workspace: %w", err)
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO workspace_members (workspace_id, user_id, role)
		VALUES ($1, $2, 'owner')
		ON CONFLICT (workspace_id, user_id) DO NOTHING`,
		ws.ID, ws.OwnerID,
	); err != nil {
		return nil, fmt.Errorf("accounts: add workspace owner as member: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("accounts: commit workspace: %w", err)
	}

	s.logger.InfoContext(ctx, "workspace created",
		slog.String("workspace_id", ws.ID),
		slog.String("slug", ws.Slug),
		slog.String("owner_id", ws.OwnerID),
	)

	return &ws, nil
}

// resolveOwner возвращает идентификатор владельца: существующего пользователя
// или только что созданного тестового (для MVP без JWT-авторизации).
func (s *Service) resolveOwner(ctx context.Context, tx pgx.Tx, ownerID string) (string, error) {
	ownerID = strings.TrimSpace(ownerID)
	if ownerID != "" {
		if _, err := uuid.Parse(ownerID); err != nil {
			return "", fmt.Errorf("%w: owner_id must be a valid UUID", ErrInvalidInput)
		}

		var exists bool
		if err := tx.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM users WHERE id = $1 AND deleted_at IS NULL)`,
			ownerID,
		).Scan(&exists); err != nil {
			return "", fmt.Errorf("accounts: check owner exists: %w", err)
		}
		if !exists {
			return "", fmt.Errorf("%w: owner user %s does not exist", ErrNotFound, ownerID)
		}

		return ownerID, nil
	}

	// Тестовый пользователь: уникальный email на основе UUID.
	email := fmt.Sprintf("mvp+%s@sellerok.local", uuid.NewString())
	var created string
	if err := tx.QueryRow(ctx, `
		INSERT INTO users (email, password_hash, full_name)
		VALUES ($1, 'mvp-no-password', 'MVP Test User')
		RETURNING id`,
		email,
	).Scan(&created); err != nil {
		return "", fmt.Errorf("accounts: create mvp user: %w", err)
	}

	s.logger.WarnContext(ctx, "created mvp test user because owner_id was not provided",
		slog.String("user_id", created))

	return created, nil
}

// uniqueSlug формирует свободный slug на основе названия.
// При коллизии добавляется короткий случайный суффикс.
func (s *Service) uniqueSlug(ctx context.Context, tx pgx.Tx, name string) (string, error) {
	base := slugify(name)
	if base == "" {
		base = "workspace"
	}

	for attempt := 0; attempt < 5; attempt++ {
		candidate := base
		if attempt > 0 {
			suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:6]
			candidate = truncateSlug(base, 62-len(suffix)) + "-" + suffix
		}

		var exists bool
		if err := tx.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM workspaces WHERE slug = $1 AND deleted_at IS NULL)`,
			candidate,
		).Scan(&exists); err != nil {
			return "", fmt.Errorf("accounts: check slug uniqueness: %w", err)
		}

		if !exists {
			return candidate, nil
		}
	}

	return "", fmt.Errorf("%w: could not generate a unique slug for %q", ErrInvalidInput, name)
}

// slugify приводит строку к виду, допустимому ограничением workspaces_slug_format.
func slugify(value string) string {
	lowered := strings.ToLower(strings.TrimSpace(value))
	replaced := slugNonAlnum.ReplaceAllString(lowered, "-")
	trimmed := strings.Trim(replaced, "-")

	return truncateSlug(trimmed, 63)
}

// truncateSlug обрезает slug до maxLen, не оставляя висящего дефиса.
func truncateSlug(value string, maxLen int) string {
	if maxLen <= 0 {
		return ""
	}
	if len(value) <= maxLen {
		return value
	}

	return strings.Trim(value[:maxLen], "-")
}

// Connection — подключение к маркетплейсу (без секретов).
type Connection struct {
	ID          string
	WorkspaceID string
	Marketplace string
	Title       string
	ClientID    string
	Status      string
	// KeyFingerprint — отпечаток ключа для отображения; сам ключ не возвращается.
	KeyFingerprint string
}

// CreateConnectionParams — параметры добавления подключения.
type CreateConnectionParams struct {
	WorkspaceID  string
	Marketplace  string
	Title        string
	ClientID     string
	APIKey       string
	ClientSecret string
}

// CreateConnection шифрует учётные данные, сохраняет подключение и создаёт
// начальные записи sync_cursors для orders и stocks — всё в одной транзакции.
//
// Курсоры создаются сразу с next_sync_at = now(), чтобы воркер синхронизации
// подхватил новое подключение на ближайшем тике, без ручного вмешательства.
func (s *Service) CreateConnection(ctx context.Context, params CreateConnectionParams) (*Connection, error) {
	if s.cipher == nil {
		return nil, ErrEncryptionUnavailable
	}

	workspaceID := strings.TrimSpace(params.WorkspaceID)
	if _, err := uuid.Parse(workspaceID); err != nil {
		return nil, fmt.Errorf("%w: workspace id must be a valid UUID", ErrInvalidInput)
	}

	kind := marketplace.Kind(strings.TrimSpace(params.Marketplace))
	if err := validateKind(kind); err != nil {
		return nil, err
	}

	title := strings.TrimSpace(params.Title)
	if title == "" {
		return nil, fmt.Errorf("%w: title is required", ErrInvalidInput)
	}
	if len([]rune(title)) > 255 {
		return nil, fmt.Errorf("%w: title is too long", ErrInvalidInput)
	}

	apiKey := strings.TrimSpace(params.APIKey)
	if apiKey == "" {
		return nil, fmt.Errorf("%w: api_key is required", ErrInvalidInput)
	}

	encryptedKey, err := s.cipher.EncryptString(apiKey)
	if err != nil {
		return nil, fmt.Errorf("accounts: encrypt api key: %w", err)
	}

	var encryptedSecret []byte
	if secret := strings.TrimSpace(params.ClientSecret); secret != "" {
		if encryptedSecret, err = s.cipher.EncryptString(secret); err != nil {
			return nil, fmt.Errorf("accounts: encrypt client secret: %w", err)
		}
	}

	// Отпечаток считается по ключу: позволяет находить дубли и показывать
	// пользователю, какой именно ключ сохранён, не раскрывая его.
	fingerprint := s.cipher.Fingerprint(apiKey)

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("accounts: begin transaction: %w", err)
	}
	defer func() {
		if rollbackErr := tx.Rollback(ctx); rollbackErr != nil && !errors.Is(rollbackErr, pgx.ErrTxClosed) {
			s.logger.ErrorContext(ctx, "failed to rollback transaction",
				slog.String("error", rollbackErr.Error()))
		}
	}()

	var workspaceExists bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM workspaces WHERE id = $1 AND deleted_at IS NULL)`,
		workspaceID,
	).Scan(&workspaceExists); err != nil {
		return nil, fmt.Errorf("accounts: check workspace exists: %w", err)
	}
	if !workspaceExists {
		return nil, fmt.Errorf("%w: workspace %s", ErrNotFound, workspaceID)
	}

	var conn Connection
	var clientID *string
	if trimmed := strings.TrimSpace(params.ClientID); trimmed != "" {
		clientID = &trimmed
	}

	err = tx.QueryRow(ctx, `
		INSERT INTO marketplace_connections (
			workspace_id, marketplace, title, client_id,
			api_key_encrypted, client_secret_encrypted, key_fingerprint
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		RETURNING id, workspace_id, marketplace, title,
		          coalesce(client_id, ''), status, key_fingerprint`,
		workspaceID, kind, title, clientID,
		encryptedKey, encryptedSecret, fingerprint,
	).Scan(
		&conn.ID, &conn.WorkspaceID, &conn.Marketplace, &conn.Title,
		&conn.ClientID, &conn.Status, &conn.KeyFingerprint,
	)
	if err != nil {
		if isUniqueViolation(err, "marketplace_connections_ws_marketplace_uniq_alive") {
			return nil, fmt.Errorf("%w: %s", ErrMarketplaceConnected, kind)
		}

		return nil, fmt.Errorf("accounts: insert connection: %w", err)
	}

	// Начальные курсоры: orders и stocks готовы к немедленному запуску.
	if _, err := tx.Exec(ctx, `
		INSERT INTO sync_cursors (workspace_id, connection_id, entity, status, next_sync_at)
		VALUES
			($1, $2, 'orders', 'idle', now()),
			($1, $2, 'stocks', 'idle', now())
		ON CONFLICT (connection_id, entity) DO NOTHING`,
		workspaceID, conn.ID,
	); err != nil {
		return nil, fmt.Errorf("accounts: create initial sync cursors: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("accounts: commit connection: %w", err)
	}

	// Секреты в лог не попадают: только идентификаторы и отпечаток.
	s.logger.InfoContext(ctx, "marketplace connection created",
		slog.String("connection_id", conn.ID),
		slog.String("workspace_id", conn.WorkspaceID),
		slog.String("marketplace", conn.Marketplace),
		slog.String("key_fingerprint", conn.KeyFingerprint),
	)

	return &conn, nil
}

// Credentials расшифровывает учётные данные подключения для выполнения запросов.
// Вызывается воркером синхронизации непосредственно перед обращением к API.
func (s *Service) Credentials(ctx context.Context, connectionID string) (marketplace.Credentials, error) {
	if s.cipher == nil {
		return marketplace.Credentials{}, ErrEncryptionUnavailable
	}

	if _, err := uuid.Parse(connectionID); err != nil {
		return marketplace.Credentials{}, fmt.Errorf("%w: connection id must be a valid UUID", ErrInvalidInput)
	}

	var (
		clientID        *string
		encryptedKey    []byte
		encryptedSecret []byte
	)

	err := s.db.QueryRow(ctx, `
		SELECT client_id, api_key_encrypted, client_secret_encrypted
		FROM marketplace_connections
		WHERE id = $1 AND deleted_at IS NULL`,
		connectionID,
	).Scan(&clientID, &encryptedKey, &encryptedSecret)
	if errors.Is(err, pgx.ErrNoRows) {
		return marketplace.Credentials{}, fmt.Errorf("%w: connection %s", ErrNotFound, connectionID)
	}
	if err != nil {
		return marketplace.Credentials{}, fmt.Errorf("accounts: load connection credentials: %w", err)
	}

	apiKey, err := s.cipher.DecryptString(encryptedKey)
	if err != nil {
		return marketplace.Credentials{}, fmt.Errorf(
			"accounts: decrypt api key for connection %s: %w", connectionID, err)
	}

	creds := marketplace.Credentials{APIKey: apiKey}
	if clientID != nil {
		creds.ClientID = *clientID
	}

	if len(encryptedSecret) > 0 {
		secret, err := s.cipher.DecryptString(encryptedSecret)
		if err != nil {
			return marketplace.Credentials{}, fmt.Errorf(
				"accounts: decrypt client secret for connection %s: %w", connectionID, err)
		}
		creds.ClientSecret = secret
	}

	return creds, nil
}

// validateKind проверяет, что маркетплейс входит в список поддерживаемых
// (совпадает с ENUM marketplace_kind).
func validateKind(kind marketplace.Kind) error {
	switch kind {
	case marketplace.KindOzon, marketplace.KindWildberries, marketplace.KindYandexMarket:
		return nil
	default:
		return fmt.Errorf(
			"%w: unsupported marketplace %q (allowed: ozon, wildberries, yandex_market)",
			ErrInvalidInput, kind,
		)
	}
}

// isUniqueViolation сообщает, вызвана ли ошибка нарушением конкретного
// уникального индекса. Если constraintName пуст, проверяется только код.
func isUniqueViolation(err error, constraintName string) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	if pgErr.Code != "23505" {
		return false
	}
	if constraintName == "" {
		return true
	}

	return pgErr.ConstraintName == constraintName
}

// DB возвращает пул соединений, которым пользуется сервис.
//
// Нужен HTTP-слою для read-only выборок (список подключений со статусами
// синхронизации): отдельный запрос на чтение не требует сервисного метода и
// не нарушает инкапсуляцию записи.
func (s *Service) DB() *pgxpool.Pool {
	return s.db
}
