package auth_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sellerok/sellerok/internal/core/auth"
)

// testSecret — секрет подписи для тестов (>= 32 байта).
const testSecret = "unit-test-secret-key-0123456789abcdefgh"

// newService подключается к тестовой БД и создаёт сервис авторизации.
func newService(t *testing.T) (*auth.Service, *pgxpool.Pool) {
	t.Helper()

	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}

	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))

	service, err := auth.NewService(pool, auth.Config{
		JWTSecret: testSecret,
		TokenTTL:  time.Hour,
	}, logger)
	if err != nil {
		t.Fatalf("create auth service: %v", err)
	}

	return service, pool
}

// uniqueEmail возвращает адрес, не встречавшийся в других тестах.
func uniqueEmail() string {
	return fmt.Sprintf("auth-%s@test.local", uuid.NewString()[:12])
}

// cleanupUser удаляет пользователя и его рабочие пространства.
func cleanupUser(t *testing.T, pool *pgxpool.Pool, userID string) {
	t.Helper()

	ctx := context.Background()
	_, _ = pool.Exec(ctx, `DELETE FROM workspaces WHERE owner_id = $1`, userID)
	_, _ = pool.Exec(ctx, `DELETE FROM users WHERE id = $1`, userID)
}

// TestRegisterCreatesUserWorkspaceAndToken проверяет сквозной сценарий
// регистрации: пароль хэшируется, кабинет создаётся, токен выдаётся.
func TestRegisterCreatesUserWorkspaceAndToken(t *testing.T) {
	service, pool := newService(t)
	ctx := context.Background()

	email := uniqueEmail()
	const password = "super-secret-password-1"

	pair, err := service.Register(ctx, auth.RegisterParams{
		Email:    email,
		Password: password,
		FullName: "Тестовый Продавец",
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	t.Cleanup(func() { cleanupUser(t, pool, pair.User.ID) })

	if pair.Token == "" {
		t.Fatal("token must not be empty")
	}
	if pair.User.ID == "" || pair.User.WorkspaceID == "" {
		t.Fatalf("user or workspace id is empty: %+v", pair.User)
	}
	if pair.ExpiresAt.Before(time.Now()) {
		t.Errorf("expires_at = %v must be in the future", pair.ExpiresAt)
	}

	// Пароль обязан храниться ТОЛЬКО как bcrypt-хэш.
	var passwordHash string
	if err := pool.QueryRow(ctx,
		`SELECT password_hash FROM users WHERE id = $1`, pair.User.ID,
	).Scan(&passwordHash); err != nil {
		t.Fatalf("load password hash: %v", err)
	}

	if passwordHash == password {
		t.Fatal("password must not be stored in plaintext")
	}
	if !strings.HasPrefix(passwordHash, "$2a$") && !strings.HasPrefix(passwordHash, "$2b$") {
		t.Fatalf("password_hash is not bcrypt: %q", passwordHash)
	}
	if strings.Contains(passwordHash, password) {
		t.Fatal("password hash must not contain the plaintext")
	}

	// Рабочее пространство создано и принадлежит пользователю.
	var ownerID string
	if err := pool.QueryRow(ctx,
		`SELECT owner_id FROM workspaces WHERE id = $1`, pair.User.WorkspaceID,
	).Scan(&ownerID); err != nil {
		t.Fatalf("load workspace: %v", err)
	}
	if ownerID != pair.User.ID {
		t.Errorf("workspace owner = %q, want %q", ownerID, pair.User.ID)
	}

	// Токен обязан содержать workspace_id и user_id в claims.
	claims, err := service.ParseToken(pair.Token)
	if err != nil {
		t.Fatalf("ParseToken: %v", err)
	}
	if claims.WorkspaceID != pair.User.WorkspaceID {
		t.Errorf("claims.workspace_id = %q, want %q", claims.WorkspaceID, pair.User.WorkspaceID)
	}
	if claims.UserID != pair.User.ID {
		t.Errorf("claims.user_id = %q, want %q", claims.UserID, pair.User.ID)
	}
}

// TestRegisterRejectsDuplicateEmail проверяет отказ на повторную регистрацию.
func TestRegisterRejectsDuplicateEmail(t *testing.T) {
	service, pool := newService(t)
	ctx := context.Background()

	email := uniqueEmail()
	first, err := service.Register(ctx, auth.RegisterParams{Email: email, Password: "password-1234"})
	if err != nil {
		t.Fatalf("first Register: %v", err)
	}
	t.Cleanup(func() { cleanupUser(t, pool, first.User.ID) })

	_, err = service.Register(ctx, auth.RegisterParams{Email: email, Password: "password-5678"})
	if !errors.Is(err, auth.ErrEmailTaken) {
		t.Fatalf("expected ErrEmailTaken, got %v", err)
	}

	// Регистр не должен позволять обойти проверку: email канонизируется.
	_, err = service.Register(ctx, auth.RegisterParams{
		Email: strings.ToUpper(email), Password: "password-5678",
	})
	if !errors.Is(err, auth.ErrEmailTaken) {
		t.Fatalf("uppercase email must also be rejected, got %v", err)
	}
}

// TestRegisterValidatesInput проверяет валидацию входных данных.
func TestRegisterValidatesInput(t *testing.T) {
	service, _ := newService(t)
	ctx := context.Background()

	cases := []struct {
		name     string
		email    string
		password string
	}{
		{"empty email", "", "password-1234"},
		{"invalid email", "not-an-email", "password-1234"},
		{"email without dot", "user@localhost", "password-1234"},
		{"short password", uniqueEmail(), "short"},
		{"empty password", uniqueEmail(), ""},
		{"password over bcrypt limit", uniqueEmail(), strings.Repeat("a", 100)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := service.Register(ctx, auth.RegisterParams{
				Email:    tc.email,
				Password: tc.password,
			})
			if !errors.Is(err, auth.ErrInvalidInput) {
				t.Fatalf("expected ErrInvalidInput, got %v", err)
			}
		})
	}
}

// TestLoginReturnsTokenWithWorkspace проверяет вход и содержимое токена.
func TestLoginReturnsTokenWithWorkspace(t *testing.T) {
	service, pool := newService(t)
	ctx := context.Background()

	email := uniqueEmail()
	const password = "correct-horse-battery"

	registered, err := service.Register(ctx, auth.RegisterParams{Email: email, Password: password})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	t.Cleanup(func() { cleanupUser(t, pool, registered.User.ID) })

	loggedIn, err := service.Login(ctx, email, password)
	if err != nil {
		t.Fatalf("Login: %v", err)
	}

	if loggedIn.User.ID != registered.User.ID {
		t.Errorf("user id = %q, want %q", loggedIn.User.ID, registered.User.ID)
	}
	if loggedIn.User.WorkspaceID != registered.User.WorkspaceID {
		t.Errorf("workspace id = %q, want %q", loggedIn.User.WorkspaceID, registered.User.WorkspaceID)
	}

	claims, err := service.ParseToken(loggedIn.Token)
	if err != nil {
		t.Fatalf("ParseToken: %v", err)
	}
	if claims.WorkspaceID != registered.User.WorkspaceID {
		t.Errorf("claims.workspace_id = %q, want %q", claims.WorkspaceID, registered.User.WorkspaceID)
	}
}

// TestLoginRejectsWrongPassword проверяет отказ при неверном пароле и
// одинаковую ошибку для несуществующего пользователя (защита от перебора).
func TestLoginRejectsWrongPassword(t *testing.T) {
	service, pool := newService(t)
	ctx := context.Background()

	email := uniqueEmail()
	pair, err := service.Register(ctx, auth.RegisterParams{Email: email, Password: "right-password-1"})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	t.Cleanup(func() { cleanupUser(t, pool, pair.User.ID) })

	if _, err := service.Login(ctx, email, "wrong-password-1"); !errors.Is(err, auth.ErrInvalidCredentials) {
		t.Errorf("wrong password: expected ErrInvalidCredentials, got %v", err)
	}

	// Несуществующий пользователь даёт ту же ошибку: нельзя определить,
	// зарегистрирован ли адрес.
	if _, err := service.Login(ctx, uniqueEmail(), "any-password-1"); !errors.Is(err, auth.ErrInvalidCredentials) {
		t.Errorf("unknown user: expected ErrInvalidCredentials, got %v", err)
	}
}

// TestParseTokenRejectsForgedTokens — ключевая проверка безопасности:
// подделанный токен не должен приниматься.
func TestParseTokenRejectsForgedTokens(t *testing.T) {
	service, pool := newService(t)
	ctx := context.Background()

	pair, err := service.Register(ctx, auth.RegisterParams{
		Email: uniqueEmail(), Password: "password-1234",
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	t.Cleanup(func() { cleanupUser(t, pool, pair.User.ID) })

	t.Run("token signed with another secret", func(t *testing.T) {
		claims := auth.Claims{
			UserID:      pair.User.ID,
			WorkspaceID: uuid.NewString(),
			RegisteredClaims: jwt.RegisteredClaims{
				Subject:   pair.User.ID,
				Issuer:    "sellerok",
				IssuedAt:  jwt.NewNumericDate(time.Now()),
				ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
			},
		}

		forged, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).
			SignedString([]byte("attacker-secret-key-0123456789abcdef"))
		if err != nil {
			t.Fatalf("sign forged token: %v", err)
		}

		if _, err := service.ParseToken(forged); !errors.Is(err, auth.ErrInvalidToken) {
			t.Fatalf("forged token must be rejected, got %v", err)
		}
	})

	t.Run("alg=none token", func(t *testing.T) {
		claims := auth.Claims{
			UserID:      pair.User.ID,
			WorkspaceID: uuid.NewString(),
			RegisteredClaims: jwt.RegisteredClaims{
				Issuer:    "sellerok",
				ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
			},
		}

		unsigned, err := jwt.NewWithClaims(jwt.SigningMethodNone, claims).
			SignedString(jwt.UnsafeAllowNoneSignatureType)
		if err != nil {
			t.Fatalf("build none token: %v", err)
		}

		if _, err := service.ParseToken(unsigned); !errors.Is(err, auth.ErrInvalidToken) {
			t.Fatalf("alg=none token must be rejected, got %v", err)
		}
	})

	t.Run("structurally invalid token", func(t *testing.T) {
		for _, token := range []string{"", "not.a.token", "a.b.c", "Bearer x"} {
			if _, err := service.ParseToken(token); err == nil {
				t.Errorf("token %q must be rejected", token)
			}
		}
	})
}

// TestParseTokenRejectsExpired проверяет, что просроченный токен не принимается.
func TestParseTokenRejectsExpired(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}

	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))

	// Отрицательный TTL недопустим, поэтому строим токен вручную.
	service, err := auth.NewService(pool, auth.Config{JWTSecret: testSecret, TokenTTL: time.Hour}, logger)
	if err != nil {
		t.Fatalf("create service: %v", err)
	}

	claims := auth.Claims{
		UserID:      uuid.NewString(),
		WorkspaceID: uuid.NewString(),
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    "sellerok",
			IssuedAt:  jwt.NewNumericDate(time.Now().Add(-2 * time.Hour)),
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(-time.Hour)),
		},
	}

	expired, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).
		SignedString([]byte(testSecret))
	if err != nil {
		t.Fatalf("sign expired token: %v", err)
	}

	if _, err := service.ParseToken(expired); !errors.Is(err, auth.ErrInvalidToken) {
		t.Fatalf("expired token must be rejected, got %v", err)
	}
}

// TestParseTokenRejectsMalformedIDs проверяет, что token с не-UUID
// идентификаторами не даёт доступа.
func TestParseTokenRejectsMalformedIDs(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}

	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	service, err := auth.NewService(pool, auth.Config{JWTSecret: testSecret, TokenTTL: time.Hour}, logger)
	if err != nil {
		t.Fatalf("create service: %v", err)
	}

	cases := []struct {
		name        string
		userID      string
		workspaceID string
	}{
		{"bad user id", "not-a-uuid", uuid.NewString()},
		{"bad workspace id", uuid.NewString(), "not-a-uuid"},
		{"empty ids", "", ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			claims := auth.Claims{
				UserID:      tc.userID,
				WorkspaceID: tc.workspaceID,
				RegisteredClaims: jwt.RegisteredClaims{
					Issuer:    "sellerok",
					ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
				},
			}

			token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).
				SignedString([]byte(testSecret))
			if err != nil {
				t.Fatalf("sign token: %v", err)
			}

			if _, err := service.ParseToken(token); !errors.Is(err, auth.ErrInvalidToken) {
				t.Fatalf("token with %s must be rejected, got %v", tc.name, err)
			}
		})
	}
}

// TestNewServiceRequiresStrongSecret проверяет, что слабый секрет отклоняется:
// иначе JWT можно подделать перебором.
func TestNewServiceRequiresStrongSecret(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}

	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))

	for _, secret := range []string{"", "short", strings.Repeat("x", 31)} {
		if _, err := auth.NewService(pool, auth.Config{JWTSecret: secret}, logger); err == nil {
			t.Errorf("secret of length %d must be rejected", len(secret))
		}
	}

	if _, err := auth.NewService(pool, auth.Config{JWTSecret: strings.Repeat("x", 32)}, logger); err != nil {
		t.Errorf("32-byte secret must be accepted, got %v", err)
	}
}

// TestPasswordHashesAreSalted проверяет, что одинаковые пароли дают разные хэши
// (bcrypt использует случайную соль).
func TestPasswordHashesAreSalted(t *testing.T) {
	service, pool := newService(t)
	ctx := context.Background()

	const password = "identical-password-1"

	first, err := service.Register(ctx, auth.RegisterParams{Email: uniqueEmail(), Password: password})
	if err != nil {
		t.Fatalf("first Register: %v", err)
	}
	second, err := service.Register(ctx, auth.RegisterParams{Email: uniqueEmail(), Password: password})
	if err != nil {
		t.Fatalf("second Register: %v", err)
	}
	t.Cleanup(func() {
		cleanupUser(t, pool, first.User.ID)
		cleanupUser(t, pool, second.User.ID)
	})

	var firstHash, secondHash string
	if err := pool.QueryRow(ctx, `SELECT password_hash FROM users WHERE id = $1`, first.User.ID).Scan(&firstHash); err != nil {
		t.Fatalf("load first hash: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT password_hash FROM users WHERE id = $1`, second.User.ID).Scan(&secondHash); err != nil {
		t.Fatalf("load second hash: %v", err)
	}

	if firstHash == secondHash {
		t.Fatal("hashes of identical passwords must differ (salt is missing)")
	}
}
