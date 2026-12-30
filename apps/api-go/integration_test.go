package main

import (
	"context"
	"net"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// Only the disposable local test database described in compose.test.yml is
// accepted. Never fall back to the server's MYSQL_* or REDIS_URL settings.
func testApp(t *testing.T) *App {
	t.Helper()
	port, raw := os.Getenv("TEST_MYSQL_PORT"), os.Getenv("TEST_REDIS_URL")
	if port == "" && raw == "" {
		t.Skip("set TEST_MYSQL_PORT and TEST_REDIS_URL for integration tests")
	}
	opts, e := redis.ParseURL(raw)
	if e != nil || port == "" || len(port) > 5 || strings.Trim(port, "0123456789") != "" {
		t.Fatal("invalid test configuration")
	}
	host, _, err := net.SplitHostPort(opts.Addr)
	if err != nil || host != "127.0.0.1" || opts.Network != "tcp" {
		t.Fatal("local Redis required")
	}
	a := &App{DB: database("127.0.0.1", port, "leqi_test", env("TEST_MYSQL_PASSWORD", "disposable-test-password"), "leqi_test"),
		Redis: redis.NewClient(opts), HTTP: httpClient(), AdminEnv: "release", Origin: "https://g.4mr.cn", AppID: "wx" + randomHex(8), Secret: randomHex(16), DatabaseDir: "../api/database", Commit: "development"}
	a.MasterKey, _, err = deviceSecurityConfig("", "false", a.Secret)
	must(err)
	t.Cleanup(func() { a.DB.Close(); a.Redis.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if e := a.Redis.Ping(ctx).Err(); e != nil {
		t.Fatal(e)
	}
	a.migrate(ctx)
	return a
}

func testContext(a *App) *C {
	r := httptest.NewRequest("GET", "/", nil)
	return &C{App: a, R: r, W: httptest.NewRecorder(), Ctx: r.Context(), Body: M{}, status: 200}
}

func TestSchemaReplay(t *testing.T) {
	a := testApp(t)
	c := testContext(a)
	uid := randomHex(16)
	c.exec("INSERT INTO game_user(appid,openid) VALUES (?,?)", a.AppID, uid)
	a.migrate(c.Ctx)
	if c.one("SELECT id FROM game_user WHERE appid=? AND openid=?", a.AppID, uid) == nil {
		t.Fatal("user lost after migration")
	}
	if n := num(c.one("SELECT COUNT(*) n FROM game_schema_migration WHERE name='009-simple-scoring'")["n"]); n != 1 {
		t.Fatal("score migration marker", n)
	}
}

func TestConcurrentMigrations(t *testing.T) {
	a := testApp(t)
	c := testContext(a)
	// Drop only this test AppID's marker to exercise the same first-upgrade
	// path from three independent connections using the shared MySQL lock.
	c.exec("DELETE FROM game_schema_migration WHERE name=?", "036-retire-mistbell-"+a.AppID)
	errs := make(chan any, 3)
	for range 3 {
		go func() { defer func() { errs <- recover() }(); a.migrate(t.Context()) }()
	}
	for range 3 {
		if err := <-errs; err != nil {
			t.Errorf("concurrent migration failed: %T", err)
		}
	}
	if c.one("SELECT 1 FROM game_schema_migration WHERE name=?", "036-retire-mistbell-"+a.AppID) == nil {
		t.Fatal("retirement not marked")
	}
}
