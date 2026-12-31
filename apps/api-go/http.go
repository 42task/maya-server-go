package main

import (
	"compress/gzip"
	"compress/zlib"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/go-sql-driver/mysql"
	"github.com/redis/go-redis/v9"
)

const gameID = "leqi-manufacturing"
const avatarOrigin = "https://maya-avatars-1251022382.cos.ap-nanjing.myqcloud.com"

var games = []M{{"gameId": gameID, "name": "码鸭制造"}, {"gameId": "pocket-gb", "name": "游戏机"}, {"gameId": "storm-coast", "name": "风暴海岸"}}

// App owns process-wide dependencies and the small shared caches.
type App struct {
	DB                                   *sql.DB
	Redis                                *redis.Client
	HTTP                                 *http.Client
	AppID, Secret                        string
	Origin, RootPhone, AdminEnv, RokidSK string
	Commit, DatabaseDir                  string
	MasterKey                            []byte
	RequireSignatures, Storage           bool
	COSRole                              string
	ProxyHops                            int

	// Written once at startup. Keeping the primary Origin immutable lets
	// concurrent requests on different hosts share the same pools and caches.
	origins   map[string]string
	gatewayIP net.IP
	mux       *http.ServeMux
	init      sync.Once

	wechat providerCache[wechatToken]
	cos    providerCache[M]

	uploadMu  sync.Mutex
	uploading map[string]bool

	gbMu         sync.Mutex
	gbValidated  map[string]bool
	gbCoverCount int
	art          map[string]sticker
	defaultArt   sticker
}

// C is scoped to a request. A transaction uses a shallow copy with its
// own runner, retaining cancellation and the exact bytes used in signatures.
type C struct {
	*App
	R      *http.Request
	W      http.ResponseWriter
	Body   M
	Raw    []byte
	Ctx    context.Context
	runner sqlRunner
	status int
}

type apiError struct {
	Status        int
	Code, Message string
}

func (e apiError) Error() string { return e.Code }

// Failures unwind through deferred rollbacks to the single HTTP error boundary.
func fail(status int, code, message string) { panic(apiError{status, code, message}) }

func must(err error) {
	if err != nil {
		panic(err)
	}
}

func hash(s string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }

func randomHex(n int) string {
	b := make([]byte, n)
	_, err := rand.Read(b)
	must(err)
	return hex.EncodeToString(b)
}

func field(v any, name string, max int) string {
	s := text(v)
	if strings.TrimSpace(s) == "" || len(utf16.Encode([]rune(s))) > max {
		fail(422, "INVALID_INPUT", name+"格式无效")
	}
	return strings.TrimSpace(s)
}

var (
	idRE        = regexp.MustCompile(`^[a-f0-9]{32}$`)
	tokenRE     = regexp.MustCompile(`^[a-f0-9]{64}$`)
	numericIDRE = regexp.MustCompile(`^[1-9]\d{0,18}$`)
	limitRE     = regexp.MustCompile(`^\d{1,3}$`)
)

func validID(v any, numeric ...bool) string {
	re := idRE
	if len(numeric) > 0 && numeric[0] {
		re = numericIDRE
	}
	if !re.MatchString(text(v)) {
		fail(404, "NOT_FOUND", "记录不存在")
	}
	return text(v)
}

func limitParam(c *C, fallback, max int) int {
	values, ok := c.R.URL.Query()["limit"]
	if !ok {
		return fallback
	}
	if len(values) != 1 || !limitRE.MatchString(values[0]) || num(values[0]) < 1 || num(values[0]) > int64(max) {
		fail(422, "INVALID_LIMIT", "查询条数无效")
	}
	return int(num(values[0]))
}

func (c *C) game() string {
	id := c.R.PathValue("gameId")
	if id == "" {
		return gameID
	}
	for _, g := range games {
		if g["gameId"] == id {
			return id
		}
	}
	fail(404, "GAME_NOT_FOUND", "游戏不存在")
	return ""
}

func (c *C) requireGame() {
	if c.game() != gameID {
		fail(404, "GAME_NOT_FOUND", "游戏不存在")
	}
}

func (a *App) configureGateway(raw string) {
	if raw == "" {
		return
	}
	ip := net.ParseIP(raw)
	if !ip.IsGlobalUnicast() {
		panic("invalid MAYA_GATEWAY_IP")
	}
	a.gatewayIP = ip
}

func (a *App) proxyPeer(r *http.Request) string {
	addr, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		addr = "unknown"
	}
	hops := strings.Split(r.Header.Get("X-Forwarded-For"), ",")
	if a.ProxyHops > 0 && strings.TrimSpace(hops[0]) != "" {
		addr = strings.TrimSpace(hops[max(0, len(hops)-a.ProxyHops)])
	}
	return addr
}

// Only the gateway may supply the original address on its public host.
// Keep the same proxy depth for the direct node hosts and ignore this header there.
func (a *App) gatewayClientIP(r *http.Request) string {
	if a.gatewayIP == nil && a.origins == nil {
		return "" // Legacy single-origin deployment.
	}
	if !strings.EqualFold(r.Host, "g.4mr.cn") && !strings.EqualFold(r.Host, "g.4mr.cn:443") {
		return ""
	}
	values := r.Header.Values("X-Maya-Client-IP")
	if a.gatewayIP != nil && len(values) == 1 && len(r.Header.Values("X-Forwarded-For")) <= 1 &&
		a.gatewayIP.Equal(net.ParseIP(a.proxyPeer(r))) {
		if ip := net.ParseIP(values[0]); ip != nil {
			return ip.String()
		}
	}
	fail(http.StatusMisdirectedRequest, "INVALID_HOST", "请求入口无效")
	return ""
}

func (c *C) ip() string {
	if ip := c.gatewayClientIP(c.R); ip != "" {
		return ip
	}
	return c.proxyPeer(c.R)
}

func (c *C) ipLimit(scope string, count int) { c.limit(scope+":"+hash(c.ip()), count, 60) }

var rateScript = redis.NewScript(`local n=redis.call('INCR',KEYS[1]); if n==1 then redis.call('EXPIRE',KEYS[1],ARGV[1]); end; return n`)

func (c *C) limit(key string, count, seconds int) {
	n, err := rateScript.Run(c.Ctx, c.Redis, []string{"leqi:rate:" + key}, seconds).Int()
	must(err)
	if n > count {
		fail(429, "TOO_MANY_REQUESTS", "操作太频繁，请稍后重试")
	}
}

var retiredAPI = regexp.MustCompile(`(?i)^/api/v1/(?:(?:admin|games)/)?mistbell(?:/|$)`)

var originLabel = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

// With no extra origins, retain the single-origin behavior, including local
// development proxies that supply an internal Host. Multi-origin mode accepts
// only complete, explicit HTTPS origins. No path, credentials or wildcard.
func (a *App) configureOrigins(additional string) {
	if additional == "" {
		return
	}
	origins := map[string]string{}
	for _, raw := range append([]string{a.Origin}, strings.Split(additional, ",")...) {
		raw = strings.TrimSpace(raw)
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "https" || raw != "https://"+u.Host || strings.HasSuffix(u.Host, ":") {
			panic("invalid HTTPS public origin")
		}
		name := strings.ToLower(u.Hostname())
		if len(name) > 253 || (strings.HasPrefix(u.Host, "[") && !strings.Contains(name, ":")) {
			panic("invalid public host")
		}
		if net.ParseIP(name) == nil {
			for _, label := range strings.Split(name, ".") {
				if !originLabel.MatchString(label) {
					panic("invalid public host")
				}
			}
		}
		host := strings.ToLower(u.Host)
		if port := u.Port(); port != "" {
			n, err := strconv.ParseUint(port, 10, 16)
			if err != nil || n == 0 || port[0] == '0' {
				panic("invalid public port")
			}
			host = strings.TrimSuffix(host, ":443")
		}
		origins[host] = "https://" + host
		if u.Port() == "" || u.Port() == "443" {
			origins[host+":443"] = origins[host]
		}
	}
	a.origins = origins
}

// Only the local binary's health probe is permitted to use a loopback Host.
// Forwarded headers are deliberately irrelevant to both checks.
func localHealthProbe(r *http.Request) bool {
	if r.URL.Path != "/health" || (r.Method != "GET" && r.Method != "HEAD") {
		return false
	}
	peer, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil || !net.ParseIP(peer).IsLoopback() {
		return false
	}
	host := r.Host
	if name, _, err := net.SplitHostPort(host); err == nil {
		host = name
	}
	return host == "localhost" || host == "127.0.0.1" || host == "::1" || host == "[::1]"
}

func (a *App) originFor(r *http.Request) string {
	// Enforce the gateway on every route, including health and bind.
	a.gatewayClientIP(r)
	if a.origins == nil {
		return a.Origin
	}
	host := strings.ToLower(r.Host)
	if origin, ok := a.origins[host]; ok {
		return origin
	}
	if localHealthProbe(r) {
		return a.Origin
	}
	fail(http.StatusMisdirectedRequest, "INVALID_HOST", "请求主机未配置")
	return ""
}

func (c *C) publicOrigin() string { return c.originFor(c.R) }

func (c *C) sameOrigin() {
	if c.R.Header.Get("Origin") != c.publicOrigin() || (c.origins != nil && len(c.R.Header.Values("Origin")) != 1) {
		fail(403, "INVALID_ORIGIN", "请从管理页面操作")
	}
}

func (c *C) cookie(name string) string {
	value := ""
	n := 0
	h := strings.Join(c.R.Header.Values("Cookie"), ";")
	if len(h) > 8192 {
		return ""
	}
	for _, p := range strings.Split(h, ";") {
		if s, ok := strings.CutPrefix(strings.TrimSpace(p), name+"="); ok {
			n++
			value = s
		}
	}
	if n == 1 && tokenRE.MatchString(value) {
		return value
	}
	return ""
}

func (c *C) bearer(kinds ...string) Session {
	token, ok := strings.CutPrefix(c.R.Header.Get("Authorization"), "Bearer ")
	if !ok || !tokenRE.MatchString(token) {
		fail(401, "LOGIN_REQUIRED", "请重新登录或扫码绑定")
	}
	s := c.session(hash(token))
	if s == nil || !slices.Contains(kinds, s.Kind) {
		fail(401, "LOGIN_REQUIRED", "登录已失效，请重新登录或扫码绑定")
	}
	if s.Kind == "device" && s.GameID != c.game() {
		fail(403, "GAME_MISMATCH", "请使用当前游戏的绑定")
	}
	return *s
}

func (c *C) account(kinds ...string) (Session, M) {
	if len(kinds) == 0 {
		kinds = []string{"mini", "device"}
	}
	s := c.bearer(kinds...)
	u := c.user(s.UserID)
	if u == nil {
		fail(401, "LOGIN_REQUIRED", "账号不存在")
	}
	return s, u
}

func (c *C) user(id string) M { return c.one("SELECT * FROM game_user WHERE id=?", id) }

func (a *App) route(method, path string, handler func(*C) any) {
	a.mux.HandleFunc(method+" /api/v1"+path, func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 55*time.Second)
		defer cancel()
		c := &C{App: a, W: w, R: r, Ctx: ctx, Body: M{}, status: 200}
		// Authenticate before buffering avatar bytes. Retired reports are
		// acknowledged without parsing or decompressing their payload.
		switch method + " " + path {
		case "POST /me/avatar", "POST /games/{gameId}/play-events", "POST /games/{gameId}/telemetry/batches":
		default:
			c.Body, c.Raw = parseBody(r)
		}
		result := handler(c)
		if result != nil {
			respond(w, c.status, result)
		}
	})
}

func (a *App) scoped(method, path string, handler func(*C) any) {
	checked := func(c *C) any {
		id := c.game()
		v, has := c.Body["gameId"]
		q := c.R.URL.Query()["gameId"]
		if (has && v != id) || len(q) > 1 || (len(q) == 1 && q[0] != id) {
			fail(403, "GAME_MISMATCH", "游戏与接口路径不一致")
		}
		return handler(c)
	}
	a.route(method, path, checked)
	a.route(method, "/games/{gameId}"+path, checked)
}

func respond(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	e := json.NewEncoder(w)
	e.SetEscapeHTML(false)
	_ = e.Encode(data)
}

func parseBody(r *http.Request) (M, []byte) {
	invalid := func() { fail(415, "INVALID_JSON", "请提交 JSON 对象") }
	typ, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	required := r.Method == "POST" || r.Method == "PUT" || r.Method == "PATCH"
	if typ != "application/json" {
		if required {
			invalid()
		}
		return M{}, nil
	}
	var in io.Reader = r.Body
	switch strings.ToLower(r.Header.Get("Content-Encoding")) {
	case "", "identity":
	case "gzip", "deflate":
		var stream io.ReadCloser
		var err error
		if strings.EqualFold(r.Header.Get("Content-Encoding"), "gzip") {
			stream, err = gzip.NewReader(in)
		} else {
			stream, err = zlib.NewReader(in)
		}
		if err != nil {
			fail(400, "INVALID_JSON", "JSON 格式无效")
		}
		defer stream.Close()
		in = stream
	default:
		invalid()
	}
	raw, err := io.ReadAll(io.LimitReader(in, 12*1024+1))
	if len(raw) > 12*1024 {
		fail(413, "BODY_TOO_LARGE", "请求内容过大")
	}
	if err != nil {
		fail(400, "INVALID_JSON", "JSON 格式无效")
	}
	if len(raw) == 0 {
		return M{}, raw
	}
	var data any
	if json.Unmarshal(raw, &data) != nil {
		fail(400, "INVALID_JSON", "JSON 格式无效")
	}
	if m, ok := data.(M); ok {
		return m, raw
	}
	if _, ok := data.([]any); !ok {
		fail(400, "INVALID_JSON", "JSON 格式无效")
	}
	if required {
		invalid()
	}
	return M{}, raw
}

func (a *App) handler() http.Handler {
	a.init.Do(func() {
		a.mux = http.NewServeMux()
		a.mux.HandleFunc("GET /health", a.health)
		a.mux.HandleFunc("GET /bind", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			if r.URL.Query().Get("gameId") != "" {
				io.WriteString(w, `<!doctype html><meta charset="utf-8"><title>游戏厅</title><p>请在对应的眼镜游戏内扫码绑定。</p>`)
				return
			}
			io.WriteString(w, `<!doctype html><meta charset="utf-8"><meta name="referrer" content="no-referrer"><title>码鸭制造</title><p>请在码鸭制造眼镜游戏内选择「扫码绑定」，扫描小程序中的二维码。</p>`)
		})
		a.route("GET", "/games", func(c *C) any { return M{"items": games} })
		for _, suffix := range []string{"/play-events", "/telemetry/batches"} {
			a.route("POST", "/games/{gameId}"+suffix, func(c *C) any { c.requireGame(); return M{"ok": true} })
		}
		a.accountRoutes()
		a.deviceRoutes()
		a.gameRoutes()
		a.communityRoutes()
		a.adminRoutes()
		a.callRoutes()
		a.avatarRoutes()
		a.gbRoutes()
		a.mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { fail(404, "NOT_FOUND", "接口不存在") })
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		defer func() {
			if v := recover(); v != nil {
				e, ok := v.(apiError)
				if !ok {
					// Avoid logging paths, query strings, database values or credentials.
					if dbErr, ok := v.(*mysql.MySQLError); ok {
						log.Printf("MySQL operation failed (%d)", dbErr.Number)
					} else {
						log.Printf("request failed (%T)", v)
					}
					e = apiError{500, "INTERNAL_ERROR", "服务暂时不可用，请稍后重试"}
				}
				respond(w, e.Status, M{"error": M{"code": e.Code, "message": e.Message}})
			}
		}()
		// Validate the actual Host before dispatch, even for non-API paths.
		a.originFor(r)
		if retiredAPI.MatchString(r.URL.Path) {
			w.WriteHeader(http.StatusGone)
			return
		}
		// Express accepts an optional trailing slash. Keep RequestURI intact
		// for device signatures even when matching the normalized route.
		if path := r.URL.Path; len(path) > 1 && strings.HasSuffix(path, "/") && !strings.HasSuffix(path, "//") && strings.HasSuffix(r.URL.EscapedPath(), "/") {
			r = r.Clone(r.Context())
			r.URL.Path = strings.TrimSuffix(path, "/")
			r.URL.RawPath = strings.TrimSuffix(r.URL.RawPath, "/")
		}
		a.mux.ServeHTTP(w, r)
	})
}

func (a *App) health(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	ok := a.DB.PingContext(ctx) == nil && a.Redis.Ping(ctx).Err() == nil
	status := 200
	if !ok {
		status = 503
	}
	respond(w, status, M{"ok": ok, "gitCommit": a.Commit})
}
