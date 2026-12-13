package core_test

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sellerok/sellerok/internal/core"
)

// fakePlugin — минимальная реализация core.Plugin для проверок реестра.
type fakePlugin struct {
	code        string
	initCalls   int
	closed      bool
	initErr     error
	routesAdded []string
	subs        []core.Subscription
}

func (p *fakePlugin) Code() string    { return p.code }
func (p *fakePlugin) Name() string    { return "Fake " + p.code }
func (p *fakePlugin) Version() string { return "1.0.0" }

func (p *fakePlugin) Init(_ context.Context, deps core.Dependencies) error {
	if deps.WorkspaceID == "" {
		return os.ErrInvalid
	}
	p.initCalls++
	return p.initErr
}

func (p *fakePlugin) RegisterRoutes(r chi.Router) {
	p.routesAdded = append(p.routesAdded, "/ping")
	r.Get("/ping", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
}

func (p *fakePlugin) Subscriptions() []core.Subscription { return p.subs }

func (p *fakePlugin) Close(_ context.Context) error {
	p.closed = true
	return nil
}

func TestRegisterValidation(t *testing.T) {
	reg := core.NewRegistry(nil, slog.Default())

	if err := reg.Register(&fakePlugin{code: "good_code"}); err != nil {
		t.Fatalf("valid code rejected: %v", err)
	}
	if err := reg.Register(&fakePlugin{code: "good_code"}); err == nil {
		t.Fatal("duplicate code must be rejected")
	}
	for _, bad := range []string{"UPPER", "with space", "", "a", "bad!char"} {
		if err := reg.Register(&fakePlugin{code: bad}); err == nil {
			t.Fatalf("invalid code %q must be rejected", bad)
		}
	}
	if _, ok := reg.Get("good_code"); !ok {
		t.Fatal("registered plugin not found")
	}
}

// TestIsActiveAgainstDatabase проверяет все ветки условия активации
// (is_enabled, expires_at, отсутствие строки) на реальной схеме.
func TestIsActiveAgainstDatabase(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}

	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer pool.Close()

	ws := "11111111-1111-1111-1111-111111111111"
	otherWS := "22222222-2222-2222-2222-222222222222"
	user := "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"

	// Чистим состояние прошлых прогонов.
	mustExec(ctx, t, pool, `DELETE FROM workspace_plugins WHERE workspace_id = ANY($1::uuid[])`,
		[]string{ws, otherWS})
	mustExec(ctx, t, pool, `DELETE FROM plugins WHERE code IN ('active_now','disabled_now','expired_now')`)
	mustExec(ctx, t, pool, `DELETE FROM workspaces WHERE id = ANY($1::uuid[])`, []string{ws, otherWS})
	mustExec(ctx, t, pool, `DELETE FROM users WHERE id = $1`, user)

	mustExec(ctx, t, pool, `INSERT INTO users (id,email,password_hash) VALUES ($1,$2,'h')`,
		user, "reg-test@example.com")
	for i, w := range []string{ws, otherWS} {
		mustExec(ctx, t, pool,
			`INSERT INTO workspaces (id,name,slug,owner_id) VALUES ($1,$2,$3,$4)`,
			w, "Reg WS", "reg-ws-"+string(rune('a'+i)), user)
	}

	for _, code := range []string{"active_now", "disabled_now", "expired_now"} {
		mustExec(ctx, t, pool, `INSERT INTO plugins (code,name) VALUES ($1,$2)`, code, code)
	}

	// 1) активен: is_enabled=true, expires_at IS NULL
	mustExec(ctx, t, pool, `INSERT INTO workspace_plugins (workspace_id, plugin_id, is_enabled)
		SELECT $1, id, true FROM plugins WHERE code='active_now'`, ws)
	// 2) выключен флагом
	mustExec(ctx, t, pool, `INSERT INTO workspace_plugins (workspace_id, plugin_id, is_enabled)
		SELECT $1, id, false FROM plugins WHERE code='disabled_now'`, ws)
	// 3) срок истёк
	mustExec(ctx, t, pool, `INSERT INTO workspace_plugins (workspace_id, plugin_id, is_enabled, activated_at, expires_at)
		SELECT $1, id, true, now() - interval '10 days', now() - interval '1 day' FROM plugins WHERE code='expired_now'`, ws)

	reg := core.NewRegistry(pool, slog.Default())

	cases := []struct {
		name string
		ws   string
		code string
		want bool
	}{
		{"enabled and not expired", ws, "active_now", true},
		{"disabled by flag", ws, "disabled_now", false},
		{"expired", ws, "expired_now", false},
		{"enabled but different workspace", otherWS, "active_now", false},
		{"unknown plugin code", ws, "not_a_plugin", false},
	}
	for _, tc := range cases {
		got, err := reg.IsActive(ctx, tc.ws, tc.code)
		if err != nil {
			t.Fatalf("%s: unexpected error: %v", tc.name, err)
		}
		if got != tc.want {
			t.Errorf("%s: IsActive = %v, want %v", tc.name, got, tc.want)
		}
	}

	// Некорректный UUID и код должны давать явную ошибку, а не "не активен".
	if _, err := reg.IsActive(ctx, "not-a-uuid", "active_now"); err == nil {
		t.Error("invalid workspace id must return an error")
	}
	if _, err := reg.IsActive(ctx, ws, "BAD CODE"); err == nil {
		t.Error("invalid plugin code must return an error")
	}
}

// TestActivePluginsFiltersAndSkipsUnknown проверяет фильтрацию по активации
// и пропуск плагинов, известных БД, но отсутствующих в бинарнике.
func TestActivePluginsFiltersAndSkipsUnknown(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}

	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer pool.Close()

	ws := "33333333-3333-3333-3333-333333333333"
	user := "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"

	mustExec(ctx, t, pool, `DELETE FROM workspace_plugins WHERE workspace_id = $1`, ws)
	mustExec(ctx, t, pool, `DELETE FROM plugins WHERE code IN ('known_active','unknown_active','known_off')`)
	mustExec(ctx, t, pool, `DELETE FROM workspaces WHERE id = $1`, ws)
	mustExec(ctx, t, pool, `DELETE FROM users WHERE id = $1`, user)

	mustExec(ctx, t, pool, `INSERT INTO users (id,email,password_hash) VALUES ($1,$2,'h')`,
		user, "reg-test2@example.com")
	mustExec(ctx, t, pool, `INSERT INTO workspaces (id,name,slug,owner_id) VALUES ($1,'W','reg-ws-x',$2)`, ws, user)

	for _, code := range []string{"known_active", "unknown_active", "known_off"} {
		mustExec(ctx, t, pool, `INSERT INTO plugins (code,name) VALUES ($1,$2)`, code, code)
	}
	mustExec(ctx, t, pool, `INSERT INTO workspace_plugins (workspace_id, plugin_id, is_enabled)
		SELECT $1, id, true FROM plugins WHERE code='known_active'`, ws)
	mustExec(ctx, t, pool, `INSERT INTO workspace_plugins (workspace_id, plugin_id, is_enabled)
		SELECT $1, id, true FROM plugins WHERE code='unknown_active'`, ws)
	mustExec(ctx, t, pool, `INSERT INTO workspace_plugins (workspace_id, plugin_id, is_enabled)
		SELECT $1, id, false FROM plugins WHERE code='known_off'`, ws)

	reg := core.NewRegistry(pool, slog.Default())
	known := &fakePlugin{code: "known_active"}
	off := &fakePlugin{code: "known_off"}
	if err := reg.Register(known); err != nil {
		t.Fatalf("register known: %v", err)
	}
	if err := reg.Register(off); err != nil {
		t.Fatalf("register off: %v", err)
	}
	_ = time.Now

	active, err := reg.ActivePlugins(ctx, ws)
	if err != nil {
		t.Fatalf("ActivePlugins: %v", err)
	}
	if len(active) != 1 || active[0].Code() != "known_active" {
		got := make([]string, 0, len(active))
		for _, p := range active {
			got = append(got, p.Code())
		}
		t.Fatalf("ActivePlugins = %v, want [known_active]", got)
	}

	// InitActive должен инициализировать только активный плагин.
	codes, err := reg.InitActive(ctx, ws)
	if err != nil {
		t.Fatalf("InitActive: %v", err)
	}
	if len(codes) != 1 || codes[0] != "known_active" {
		t.Fatalf("InitActive = %v, want [known_active]", codes)
	}
	if known.initCalls != 1 {
		t.Errorf("known.initCalls = %d, want 1", known.initCalls)
	}
	if off.initCalls != 0 {
		t.Errorf("disabled plugin must not be initialized, got %d calls", off.initCalls)
	}

	if err := reg.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !known.closed {
		t.Error("Close must close plugins implementing PluginCloser")
	}
}

func mustExec(ctx context.Context, t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(ctx, sql, args...); err != nil {
		t.Fatalf("exec %q: %v", sql, err)
	}
}
