// Package auth реализует минимальную авторизацию: регистрацию и вход по email
// с паролем, хэширование пароля bcrypt и выдачу JWT-токенов.
//
// Ключевое архитектурное решение: рабочее пространство (workspace_id) хранится
// ВНУТРИ токена. Middleware извлекает его из проверенной подписи, поэтому клиент
// не может подменить ID в URL и получить доступ к чужому кабинету — это
// единственная надёжная защита от горизонтального повышения привилегий.
package auth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/bcrypt"
)

// Доменные ошибки пакета.
var (
	// ErrInvalidCredentials — неверная пара email/пароль.
	ErrInvalidCredentials = errors.New("auth: invalid email or password")
	// ErrEmailTaken — пользователь с таким email уже существует.
	ErrEmailTaken = errors.New("auth: email is already registered")
	// ErrInvalidInput — некорректные входные данные.
	ErrInvalidInput = errors.New("auth: invalid input")
	// ErrInvalidToken — токен отсутствует, повреждён или просрочен.
	ErrInvalidToken = errors.New("auth: invalid or expired token")
	// ErrUserDisabled — учётная запись отключена.
	ErrUserDisabled = errors.New("auth: user account is disabled")
)

// Ограничения валидации.
const (
	// minPasswordLength — минимальная длина пароля.
	minPasswordLength = 8
	// maxPasswordLength — bcrypt обрезает пароль до 72 байт, поэтому более
	// длинные значения молча теряли бы энтропию; отклоняем их явно.
	maxPasswordLength = 72
	// defaultTokenTTL — срок жизни токена по умолчанию.
	defaultTokenTTL = 24 * time.Hour
	// bcryptCost — стоимость хэширования. 12 — баланс безопасности и задержки.
	bcryptCost = 12
)

// Config — настройки сервиса авторизации.
type Config struct {
	// JWTSecret — секрет подписи токенов (обязателен, минимум 32 байта).
	JWTSecret string
	// TokenTTL — срок жизни токена.
	TokenTTL time.Duration
	// Issuer — издатель токена (поле iss).
	Issuer string
}

// withDefaults заполняет значения по умолчанию и проверяет конфигурацию.
func (c Config) withDefaults() (Config, error) {
	if len(c.JWTSecret) < 32 {
		return Config{}, fmt.Errorf(
			"auth: JWT_SECRET must be at least 32 bytes, got %d", len(c.JWTSecret))
	}
	if c.TokenTTL <= 0 {
		c.TokenTTL = defaultTokenTTL
	}
	if c.Issuer == "" {
		c.Issuer = "sellerok"
	}

	return c, nil
}

// Claims — полезная нагрузка JWT.
//
// WorkspaceID лежит в подписанном токене: именно оттуда его берёт middleware,
// а не из URL или заголовков клиента.
type Claims struct {
	UserID      string `json:"user_id"`
	WorkspaceID string `json:"workspace_id"`
	Email       string `json:"email"`
	jwt.RegisteredClaims
}

// User — учётная запись.
type User struct {
	ID          string
	Email       string
	FullName    string
	WorkspaceID string
	CreatedAt   time.Time
}

// TokenPair — результат успешной аутентификации.
type TokenPair struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
	User      User      `json:"user"`
}

// Service — сервис регистрации и входа.
type Service struct {
	db     *pgxpool.Pool
	cfg    Config
	logger *slog.Logger
}

// NewService создаёт сервис авторизации.
func NewService(db *pgxpool.Pool, cfg Config, logger *slog.Logger) (*Service, error) {
	resolved, err := cfg.withDefaults()
	if err != nil {
		return nil, err
	}
	if logger == nil {
		logger = slog.Default()
	}

	return &Service{db: db, cfg: resolved, logger: logger}, nil
}

// RegisterParams — параметры регистрации.
type RegisterParams struct {
	Email    string
	Password string
	FullName string
	// WorkspaceName — название создаваемого рабочего пространства.
	// Если пусто, формируется из email.
	WorkspaceName string
}

// Register создаёт пользователя с хэшем bcrypt, автоматически заводит ему
// дефолтное рабочее пространство и возвращает подписанный JWT.
//
// Операция выполняется в одной транзакции: пользователь без рабочего
// пространства — нерабочее состояние, которое не должно сохраняться.
func (s *Service) Register(ctx context.Context, params RegisterParams) (*TokenPair, error) {
	email, err := normalizeEmail(params.Email)
	if err != nil {
		return nil, err
	}
	if err := validatePassword(params.Password); err != nil {
		return nil, err
	}

	fullName := strings.TrimSpace(params.FullName)
	if len([]rune(fullName)) > 255 {
		return nil, fmt.Errorf("%w: full_name is too long", ErrInvalidInput)
	}

	workspaceName := strings.TrimSpace(params.WorkspaceName)
	if workspaceName == "" {
		// Название по умолчанию: часть адреса до @ — понятно пользователю.
		local, _, _ := strings.Cut(email, "@")
		workspaceName = "Магазин " + local
	}
	if len([]rune(workspaceName)) > 255 {
		return nil, fmt.Errorf("%w: workspace name is too long", ErrInvalidInput)
	}

	// bcrypt с cost 12 — намеренно медленный: это защита от перебора.
	passwordHash, err := bcrypt.GenerateFromPassword([]byte(params.Password), bcryptCost)
	if err != nil {
		return nil, fmt.Errorf("auth: hash password: %w", err)
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("auth: begin transaction: %w", err)
	}
	defer func() {
		if rollbackErr := tx.Rollback(ctx); rollbackErr != nil && !errors.Is(rollbackErr, pgx.ErrTxClosed) {
			s.logger.ErrorContext(ctx, "failed to rollback registration transaction",
				slog.String("error", rollbackErr.Error()))
		}
	}()

	var (
		userID    string
		createdAt time.Time
	)

	// email_verified_at заполняется сразу: в MVP подтверждение почты не вводится,
	// но колонка существует, чтобы позже включить проверку без миграции данных.
	err = tx.QueryRow(ctx, `
		INSERT INTO users (email, password_hash, full_name, email_verified_at)
		VALUES ($1, $2, $3, now())
		RETURNING id, created_at`,
		email, string(passwordHash), nullableString(fullName),
	).Scan(&userID, &createdAt)
	if err != nil {
		if isUniqueViolation(err, "users_email_uniq_alive") {
			return nil, fmt.Errorf("%w: %s", ErrEmailTaken, email)
		}

		return nil, fmt.Errorf("auth: insert user: %w", err)
	}

	slug, err := s.uniqueSlug(ctx, tx, workspaceName)
	if err != nil {
		return nil, err
	}

	var workspaceID string
	if err := tx.QueryRow(ctx, `
		INSERT INTO workspaces (name, slug, owner_id)
		VALUES ($1, $2, $3)
		RETURNING id`,
		workspaceName, slug, userID,
	).Scan(&workspaceID); err != nil {
		return nil, fmt.Errorf("auth: create default workspace: %w", err)
	}

	// Владелец сразу становится участником: это используется проверками доступа.
	if _, err := tx.Exec(ctx, `
		INSERT INTO workspace_members (workspace_id, user_id, role)
		VALUES ($1, $2, 'owner')
		ON CONFLICT (workspace_id, user_id) DO NOTHING`,
		workspaceID, userID,
	); err != nil {
		return nil, fmt.Errorf("auth: add owner as member: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("auth: commit registration: %w", err)
	}

	user := User{
		ID:          userID,
		Email:       email,
		FullName:    fullName,
		WorkspaceID: workspaceID,
		CreatedAt:   createdAt,
	}

	token, expiresAt, err := s.issueToken(user)
	if err != nil {
		return nil, err
	}

	// Пароль и хэш в лог не попадают.
	s.logger.InfoContext(ctx, "user registered",
		slog.String("user_id", user.ID),
		slog.String("workspace_id", user.WorkspaceID),
	)

	return &TokenPair{Token: token, ExpiresAt: expiresAt, User: user}, nil
}

// Login проверяет пароль и возвращает JWT с user_id и workspace_id.
func (s *Service) Login(ctx context.Context, email, password string) (*TokenPair, error) {
	normalized, err := normalizeEmail(email)
	if err != nil {
		// Не раскрываем, что именно неверно: иначе это перебор адресов.
		return nil, ErrInvalidCredentials
	}

	var (
		userID       string
		passwordHash string
		fullName     *string
		isActive     bool
		createdAt    time.Time
		workspaceID  *string
	)

	err = s.db.QueryRow(ctx, `
		SELECT
			u.id,
			u.password_hash,
			u.full_name,
			u.is_active,
			u.created_at,
			(
				SELECT w.id
				FROM workspaces AS w
				WHERE w.owner_id = u.id AND w.deleted_at IS NULL
				ORDER BY w.created_at
				LIMIT 1
			) AS workspace_id
		FROM users AS u
		WHERE u.email = $1 AND u.deleted_at IS NULL`,
		normalized,
	).Scan(&userID, &passwordHash, &fullName, &isActive, &createdAt, &workspaceID)

	if errors.Is(err, pgx.ErrNoRows) {
		// Сравнение с фиктивным хэшем выравнивает время ответа: иначе по задержке
		// можно было бы определить существование адреса.
		_ = bcrypt.CompareHashAndPassword([]byte(dummyHash), []byte(password))

		return nil, ErrInvalidCredentials
	}
	if err != nil {
		return nil, fmt.Errorf("auth: load user: %w", err)
	}

	if err := bcrypt.CompareHashAndPassword([]byte(passwordHash), []byte(password)); err != nil {
		return nil, ErrInvalidCredentials
	}

	if !isActive {
		return nil, ErrUserDisabled
	}

	if workspaceID == nil {
		return nil, fmt.Errorf("auth: user %s has no workspace", userID)
	}

	user := User{
		ID:          userID,
		Email:       normalized,
		WorkspaceID: *workspaceID,
		CreatedAt:   createdAt,
	}
	if fullName != nil {
		user.FullName = *fullName
	}

	token, expiresAt, err := s.issueToken(user)
	if err != nil {
		return nil, err
	}

	s.logger.InfoContext(ctx, "user logged in",
		slog.String("user_id", user.ID),
		slog.String("workspace_id", user.WorkspaceID),
	)

	return &TokenPair{Token: token, ExpiresAt: expiresAt, User: user}, nil
}

// issueToken подписывает JWT с идентификаторами пользователя и workspace.
func (s *Service) issueToken(user User) (string, time.Time, error) {
	now := time.Now().UTC()
	expiresAt := now.Add(s.cfg.TokenTTL)

	claims := Claims{
		UserID:      user.ID,
		WorkspaceID: user.WorkspaceID,
		Email:       user.Email,
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   user.ID,
			Issuer:    s.cfg.Issuer,
			IssuedAt:  jwt.NewNumericDate(now),
			NotBefore: jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(expiresAt),
			ID:        uuid.NewString(),
		},
	}

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)

	signed, err := token.SignedString([]byte(s.cfg.JWTSecret))
	if err != nil {
		return "", time.Time{}, fmt.Errorf("auth: sign token: %w", err)
	}

	return signed, expiresAt, nil
}

// ParseToken проверяет подпись и срок действия токена и возвращает claims.
//
// Явно ограничивается алгоритм подписи (HS256): без этой проверки злоумышленник
// мог бы подсунуть токен с alg=none или асимметричным алгоритмом.
func (s *Service) ParseToken(tokenString string) (*Claims, error) {
	claims := &Claims{}

	token, err := jwt.ParseWithClaims(
		tokenString,
		claims,
		func(token *jwt.Token) (any, error) {
			if _, ok := token.Method.(*jwt.SigningMethodHMAC); !ok {
				return nil, fmt.Errorf("auth: unexpected signing method %q", token.Header["alg"])
			}

			return []byte(s.cfg.JWTSecret), nil
		},
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}),
		jwt.WithIssuer(s.cfg.Issuer),
		jwt.WithExpirationRequired(),
	)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidToken, err)
	}
	if !token.Valid {
		return nil, ErrInvalidToken
	}

	// Идентификаторы обязаны быть валидными UUID: иначе токен бесполезен
	// и не должен давать доступ к данным.
	if _, err := uuid.Parse(claims.UserID); err != nil {
		return nil, fmt.Errorf("%w: malformed user_id", ErrInvalidToken)
	}
	if _, err := uuid.Parse(claims.WorkspaceID); err != nil {
		return nil, fmt.Errorf("%w: malformed workspace_id", ErrInvalidToken)
	}

	return claims, nil
}

// dummyHash — валидный bcrypt-хэш для выравнивания времени ответа при
// несуществующем пользователе.
const dummyHash = "$2a$12$C6UzMDM.H6dfI/f/IKcEeO7ZBpD9nBnCHqUZgL1pQxQZ8pQxQxQxQ"

// normalizeEmail приводит адрес к каноническому виду.
func normalizeEmail(email string) (string, error) {
	trimmed := strings.ToLower(strings.TrimSpace(email))
	if trimmed == "" {
		return "", fmt.Errorf("%w: email is required", ErrInvalidInput)
	}
	// Простая проверка структуры: полноценная валидация адреса всё равно
	// требует отправки письма.
	at := strings.Index(trimmed, "@")
	if at <= 0 || at == len(trimmed)-1 || !strings.Contains(trimmed[at+1:], ".") {
		return "", fmt.Errorf("%w: email is not valid", ErrInvalidInput)
	}
	if len(trimmed) > 254 {
		return "", fmt.Errorf("%w: email is too long", ErrInvalidInput)
	}

	return trimmed, nil
}

// validatePassword проверяет длину пароля.
func validatePassword(password string) error {
	// Считаем в байтах: bcrypt работает с байтами и обрезает на 72.
	if len(password) < minPasswordLength {
		return fmt.Errorf("%w: password must be at least %d characters", ErrInvalidInput, minPasswordLength)
	}
	if len(password) > maxPasswordLength {
		return fmt.Errorf("%w: password must be at most %d bytes", ErrInvalidInput, maxPasswordLength)
	}

	return nil
}

// uniqueSlug формирует свободный slug рабочего пространства.
func (s *Service) uniqueSlug(ctx context.Context, tx pgx.Tx, name string) (string, error) {
	base := slugify(name)
	if base == "" {
		base = "workspace"
	}

	for attempt := 0; attempt < 5; attempt++ {
		candidate := base
		if attempt > 0 {
			suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:6]
			candidate = truncate(base, 62-len(suffix)) + "-" + suffix
		}

		var exists bool
		if err := tx.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM workspaces WHERE slug = $1 AND deleted_at IS NULL)`,
			candidate,
		).Scan(&exists); err != nil {
			return "", fmt.Errorf("auth: check slug uniqueness: %w", err)
		}

		if !exists {
			return candidate, nil
		}
	}

	return "", fmt.Errorf("%w: could not generate a unique workspace slug", ErrInvalidInput)
}

// isUniqueViolation сообщает, вызвана ли ошибка нарушением конкретного индекса.
func isUniqueViolation(err error, constraintName string) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	if pgErr.Code != "23505" {
		return false
	}

	return constraintName == "" || pgErr.ConstraintName == constraintName
}

// nullableString превращает пустую строку в NULL.
func nullableString(value string) *string {
	if value == "" {
		return nil
	}

	return &value
}
