package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/redis/go-redis/v9"
)

func env(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

func database(host, port, user, password, name string) *sql.DB {
	cfg := mysql.NewConfig()
	cfg.Net = "tcp"
	cfg.Addr = net.JoinHostPort(host, port)
	cfg.User = user
	cfg.Passwd = password
	cfg.DBName = name
	cfg.ParseTime = true
	cfg.Loc = time.UTC
	cfg.Timeout = 5 * time.Second
	// Rebuilding historical indexes can take minutes. HTTP requests have
	// a separate, shorter context deadline and migration is signal-cancellable.
	cfg.ReadTimeout = 15 * time.Minute
	cfg.WriteTimeout = 15 * time.Second
	cfg.Params = map[string]string{"time_zone": "'+00:00'"}
	must(cfg.Apply(mysql.Charset("utf8mb4", "")))
	cfg.ClientFoundRows = true
	connector, err := mysql.NewConnector(cfg)
	must(err)
	db := sql.OpenDB(connector)
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(10)
	db.SetConnMaxLifetime(10 * time.Minute)
	return db
}

func httpClient() *http.Client {
	return &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func config() *App {
	a := &App{
		AppID: os.Getenv("WECHAT_APP_ID"), Secret: os.Getenv("WECHAT_APP_SECRET"),
		Origin: os.Getenv("PUBLIC_ORIGIN"), AdminEnv: env("ADMIN_LOGIN_ENV_VERSION", "release"),
		RokidSK: strings.TrimSpace(os.Getenv("ROKID_DEVELOPER_SK")),
		Commit:  env("GIT_COMMIT", "development"), DatabaseDir: env("DATABASE_DIR", "../api/database"),
		HTTP: httpClient(),
	}
	if !regexp.MustCompile(`(?i)^wx[0-9a-f]{16}$`).MatchString(a.AppID) || a.Secret == "" {
		panic("invalid WECHAT_APP_ID or WECHAT_APP_SECRET")
	}
	if !regexp.MustCompile(`^(development|[0-9a-f]{40})$`).MatchString(a.Commit) {
		panic("invalid GIT_COMMIT")
	}
	origin, e := url.Parse(a.Origin)
	if e != nil || origin.Hostname() == "" || origin.Scheme+"://"+origin.Host != a.Origin ||
		(origin.Scheme != "https" && !(origin.Scheme == "http" && (origin.Hostname() == "localhost" || origin.Hostname() == "127.0.0.1"))) {
		panic("invalid PUBLIC_ORIGIN")
	}
	a.configureOrigins(os.Getenv("ADDITIONAL_PUBLIC_ORIGINS"))
	a.configureGateway(os.Getenv("MAYA_GATEWAY_IP"))
	if root := strings.TrimSpace(os.Getenv("ROOT_PHONE")); root != "" {
		a.RootPhone = normalizePhone(root)
		if a.RootPhone == "" {
			panic("invalid ROOT_PHONE")
		}
	}
	if a.AdminEnv != "release" && a.AdminEnv != "trial" && a.AdminEnv != "develop" {
		panic("invalid ADMIN_LOGIN_ENV_VERSION")
	}
	if v, ok := os.LookupEnv("TRUST_PROXY"); ok {
		if v != "0" && v != "1" && v != "2" {
			panic("invalid TRUST_PROXY")
		}
		a.ProxyHops = int(num(v))
	}
	a.MasterKey, a.RequireSignatures, e = deviceSecurityConfig(os.Getenv("DEVICE_SIGNING_SECRET"), os.Getenv("DEVICE_SIGNING_REQUIRED"), a.Secret)
	if e != nil {
		panic("invalid device signing configuration")
	}
	bucket, region, role := os.Getenv("AVATAR_COS_BUCKET"), os.Getenv("AVATAR_COS_REGION"), os.Getenv("AVATAR_COS_ROLE_NAME")
	if bucket != "" || region != "" || role != "" {
		if bucket != "maya-avatars-1251022382" || region != "ap-nanjing" || (role != "maya-avatar-writer" && role != "aiui-dev-aix") {
			panic("invalid avatar COS configuration")
		}
		a.COSRole = role
		a.Storage = true
	}
	opts, err := redis.ParseURL(env("REDIS_URL", "redis://127.0.0.1:6379"))
	if err != nil {
		panic("invalid REDIS_URL")
	}
	opts.DialTimeout = 5 * time.Second
	opts.MaxRetries = -1
	a.Redis = redis.NewClient(opts)
	a.DB = database(env("MYSQL_HOST", "127.0.0.1"), env("MYSQL_PORT", "3306"), env("MYSQL_USER", "leqi"), os.Getenv("MYSQL_PASSWORD"), env("MYSQL_DATABASE", "leqi"))
	return a
}

func (a *App) cleanup(ctx context.Context, legacy bool) {
	// The next sweep will retry a failed batch.
	defer func() {
		if recover() != nil && ctx.Err() == nil {
			log.Print("retention cleanup postponed")
		}
	}()
	c := &C{App: a, Ctx: ctx}
	if !legacy {
		c.exec("DELETE FROM game_diezhan_call WHERE expires_at<=UTC_TIMESTAMP(3) ORDER BY expires_at LIMIT 100")
		return
	}
	for {
		n, e := c.exec(`DELETE FROM game_play_event WHERE event_day < DATE(UTC_TIMESTAMP(3) + INTERVAL 8 HOUR) - INTERVAL 89 DAY
   ORDER BY event_day,event,user_id LIMIT 1000`).RowsAffected()
		must(e)
		if n < 1000 {
			break
		}
	}
	c.exec(`DELETE FROM game_telemetry_batch WHERE appid=? AND game_id=? AND received_at<UTC_TIMESTAMP(3) - INTERVAL 30 DAY ORDER BY received_at LIMIT 10000`, a.AppID, gameID)
}

func main() {
	defer func() {
		if v := recover(); v != nil {
			switch e := v.(type) {
			case string:
				log.Print(e)
			case *mysql.MySQLError:
				log.Printf("database error %d", e.Number)
			default:
				log.Printf("startup error (%T)", v)
			}
			os.Exit(1)
		}
	}()
	migrate := flag.Bool("migrate", false, "apply schema changes and exit")
	initialize := flag.Bool("migrate-and-serve", false, "apply schema changes before serving")
	serveOnly := flag.Bool("serve-only", false, "serve an existing schema without scheduling retention jobs")
	check := flag.Bool("healthcheck", false, "check local API health and exit")
	flag.Parse()
	if *serveOnly && (*migrate || *initialize) {
		panic("serve-only does not run migrations")
	}
	port := env("PORT", "8080")
	if *check {
		client := httpClient()
		client.Timeout = 3 * time.Second
		r, e := client.Get("http://127.0.0.1:" + port + "/health")
		if e != nil || r.StatusCode != 200 {
			os.Exit(1)
		}
		r.Body.Close()
		return
	}
	a := config()
	defer a.DB.Close()
	defer a.Redis.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	must(a.DB.PingContext(ctx))
	if *migrate || *initialize {
		a.migrate(ctx)
		log.Print("database schema ready")
		if *migrate {
			return
		}
	}
	must(a.Redis.Ping(ctx).Err())
	a.loadGallery()
	server := &http.Server{
		Addr: net.JoinHostPort(env("HOST", "0.0.0.0"), port), Handler: a.handler(),
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second,
		WriteTimeout: 60 * time.Second, IdleTimeout: 65 * time.Second, MaxHeaderBytes: 32 << 10,
	}
	listener, err := net.Listen("tcp", server.Addr)
	must(err)
	var wg sync.WaitGroup
	for _, period := range []time.Duration{30 * time.Second, time.Minute} {
		if *serveOnly {
			break
		}
		wg.Go(func() {
			ticker := time.NewTicker(period)
			defer ticker.Stop()
			for {
				a.cleanup(ctx, period == time.Minute)
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				}
			}
		})
	}
	log.Printf("Maya Go API listening on %s", listener.Addr())
	go func() {
		if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
			log.Print("listener stopped")
			stop()
		}
	}()
	<-ctx.Done()
	deadline, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if server.Shutdown(deadline) != nil {
		server.Close()
	}
	wg.Wait()
}
