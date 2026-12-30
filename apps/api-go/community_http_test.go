package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type communityHTTP struct {
	*App
	t    *testing.T
	addr string
}

func testCommunity(t *testing.T) (*communityHTTP, *C) {
	a := testApp(t)
	c := testContext(a)
	t.Cleanup(func() {
		// Each fixture owns a unique application ID. Remove replies before
		// their parents, and the browser sessions before the users.
		for _, table := range []string{"game_diezhan_call", "game_announcement", "game_admin_login_challenge",
			"game_admin_authority_audit", "game_admin_authority", "game_admin_guard"} {
			c.exec("DELETE FROM "+table+" WHERE appid=?", a.AppID)
		}
		c.exec("DELETE a FROM game_admin_audit a JOIN game_session s ON s.token_hash=a.actor_session JOIN game_user u ON u.id=s.user_id WHERE u.appid=?", a.AppID)
		c.exec("DELETE f FROM game_design_feedback f JOIN game_user u ON u.id=f.user_id WHERE u.appid=? AND f.parent_id IS NOT NULL", a.AppID)
		for _, table := range []string{"game_design_feedback", "game_player_browser_session", "game_session", "game_device_binding", "game_rokid_binding"} {
			c.exec("DELETE r FROM "+table+" r JOIN game_user u ON u.id=r.user_id WHERE u.appid=?", a.AppID)
		}
		c.exec("DELETE FROM game_user WHERE appid=?", a.AppID)
	})
	return &communityHTTP{a, t, "[2001:db8::" + randomHex(2) + ":" + randomHex(2) + "]:5555"}, c
}

func (h *communityHTTP) request(method, path, auth string, body M) *httptest.ResponseRecorder {
	if body == nil {
		body = M{}
	}
	data, err := json.Marshal(body)
	must(err)
	r := httptest.NewRequest(method, "/api/v1"+path, bytes.NewReader(data))
	r.RemoteAddr = h.addr
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Origin", h.Origin)
	if strings.Contains(auth, "=") {
		r.Header.Set("Cookie", auth)
	} else if auth != "" {
		r.Header.Set("Authorization", "Bearer "+auth)
	}
	w := httptest.NewRecorder()
	h.handler().ServeHTTP(w, r)
	return w
}

func (h *communityHTTP) do(status int, method, path, auth string, body M) M {
	h.t.Helper()
	return h.read(status, h.request(method, path, auth, body))
}

func (h *communityHTTP) read(status int, w *httptest.ResponseRecorder) M {
	h.t.Helper()
	var result M
	if json.Unmarshal(w.Body.Bytes(), &result) != nil || w.Code != status || w.Header().Get("Cache-Control") != "no-store" {
		h.t.Fatalf("expected HTTP %d, received %d %v", status, w.Code, result["error"])
	}
	return result
}

func (h *communityHTTP) mini(phone string) (string, string) {
	c := testContext(h.App)
	r := c.exec("INSERT INTO game_user(appid,openid,phone,phone_verified_at) VALUES(?,?,?,UTC_TIMESTAMP(3))", h.AppID, randomHex(16), phone)
	id, err := r.LastInsertId()
	must(err)
	key := randomHex(32)
	c.createSession(Session{Kind: "mini", UserID: str(id), Hash: hash(key), ExpiresAt: iso(time.Now().Add(time.Hour))})
	return str(id), key
}

func readChallengeCookie(t *testing.T, w *httptest.ResponseRecorder, name string) string {
	t.Helper()
	for _, cookie := range w.Result().Cookies() {
		if cookie.Name != name {
			continue
		}
		if !cookie.HttpOnly || !cookie.Secure || cookie.SameSite != http.SameSiteStrictMode || !tokenRE.MatchString(cookie.Value) {
			t.Fatal("unexpected challenge cookie")
		}
		return name + "=" + cookie.Value
	}
	t.Fatal("missing challenge cookie")
	return ""
}

type communityWeChat func(*http.Request) *http.Response

func (f communityWeChat) RoundTrip(r *http.Request) (*http.Response, error) { return f(r), nil }

func (h *communityHTTP) mockWeChat() *atomic.Int32 {
	var qrCalls atomic.Int32
	h.HTTP.Transport = communityWeChat(func(req *http.Request) *http.Response {
		response := ""
		switch req.URL.Path {
		case "/cgi-bin/stable_token":
			response = `{"access_token":"mock","expires_in":7200}`
		case "/wxa/getwxacodeunlimit":
			qrCalls.Add(1)
			response = "\x89PNG\r\n\x1a\nmock"
		case "/wxa/msg_sec_check":
			var msg M
			if json.NewDecoder(req.Body).Decode(&msg) != nil || msg["openid"] == nil || msg["scene"] != float64(2) {
				h.t.Error("moderation payload")
			}
			suggestion := "pass"
			switch {
			case strings.Contains(text(msg["content"]), "人工审核"):
				suggestion = "review"
			case strings.Contains(text(msg["content"]), "拦截"):
				suggestion = "risky"
			case strings.Contains(text(msg["content"]), "失败"):
				suggestion = "unknown"
			}
			response = `{"errcode":0,"result":{"suggest":"` + suggestion + `"}}`
		default:
			h.t.Error("unexpected provider")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(response)), Header: http.Header{}}
	})
	return &qrCalls
}

func TestCommunityChallenge(t *testing.T) {
	h, c := testCommunity(t)
	qrCalls := h.mockWeChat()
	h.RootPhone = "+1" + strings.Repeat("0", 10)
	uid, key := h.mini(h.RootPhone)
	other, second := h.mini(h.RootPhone)
	h.do(404, "POST", "/admin/login", "", nil)
	create := h.request("POST", challengePath, "", nil)
	data := h.read(200, create)
	browser := readChallengeCookie(t, create, challengeCookie)
	path := challengePath + "/" + text(data["id"])
	h.do(401, "GET", path, "", nil)
	h.do(401, "GET", path, browser+"; "+browser, nil)
	for range 2 {
		w := h.request("GET", path+"/qrcode", browser, nil)
		if w.Code != 200 || w.Header().Get("Content-Type") != "image/png" || w.Body.String() != "\x89PNG\r\n\x1a\nmock" {
			t.Fatalf("QR failed %d", w.Code)
		}
	}
	if qrCalls.Load() != 1 {
		t.Fatal("QR cache")
	}
	h.do(409, "POST", path+"/scan", key, nil)
	c.exec("UPDATE game_user SET phone=? WHERE id=?", "+1"+strings.Repeat("1", 10), other)
	scan := h.do(200, "POST", path+"/scan", key, nil)
	if scan["confirmationCode"] != data["confirmationCode"] || scan["status"] != "scanned" || scan["scope"] != nil || scan["origin"] != h.Origin {
		t.Fatal("scan failed")
	}
	if !c.isAdmin(uid) || c.isAdmin(other) || len(c.leaderboardPhones(uid, []string{uid, other})) != 1 {
		t.Fatal("authority mismatch")
	}
	h.do(409, "POST", path+"/scan", second, nil)
	h.do(409, "POST", path+"/consume", browser, nil)
	h.do(422, "POST", path+"/confirm", key, M{"approved": "true"})
	h.do(200, "POST", path+"/confirm", key, M{"approved": true})
	replies := make(chan *httptest.ResponseRecorder, 4)
	for range 4 {
		go func() { replies <- h.request("POST", path+"/consume", browser, nil) }()
	}
	granted := 0
	var cookie string
	for range 4 {
		w := <-replies
		if w.Code == 200 {
			granted++
			if h.read(200, w)["canManageAnnouncements"] != true {
				t.Error("announcement capability missing")
			}
			cookie = readChallengeCookie(t, w, adminCookieName)
		} else {
			h.read(409, w)
		}
	}
	if granted != 1 {
		t.Fatal("concurrent consume", granted)
	}
	if h.do(200, "GET", path, browser, nil)["status"] != "consumed" {
		t.Fatal("wrong status")
	}
	h.do(200, "GET", "/admin/session", cookie, nil)
	c.exec("UPDATE game_admin_authority SET active=0 WHERE appid=?", h.AppID)
	h.do(401, "GET", "/admin/session", cookie, nil)
	c.bootstrapRoot()
	if c.isAdmin(uid) {
		t.Fatal("revocation lost")
	}
}

func TestCommunityPlayerScope(t *testing.T) {
	h, c := testCommunity(t)
	uid, token := h.mini("+1" + strings.Repeat("0", 10))
	for _, scope := range []string{"player", "gb"} {
		create := h.request("POST", challengePath, "", nil)
		path := challengePath + "/" + text(h.read(200, create)["id"])
		browser := readChallengeCookie(t, create, challengeCookie)
		if h.do(200, "POST", path+"/scan", token, nil)["scope"] != "gb" {
			t.Fatal("legacy scope missing")
		}
		if scope == "player" {
			// An intervening binding cannot elevate a scores-only challenge.
			id := randomHex(16)
			c.exec("INSERT INTO game_device_binding(id,user_id,device_hash,aiui_app_id) VALUES (?,?,?,'pocket-gb')", id, uid, randomHex(32))
			c.exec("INSERT INTO game_device_signature(binding_id,request_id) VALUES (?,?)", id, randomHex(16))
		}
		h.do(200, "POST", path+"/confirm", token, M{"approved": true})
		result := h.request("POST", path+"/consume", browser, nil)
		if h.read(200, result)["scope"] != scope {
			t.Fatal("unexpected grant")
		}
		cookie := readChallengeCookie(t, result, adminCookieName)
		if h.do(200, "GET", "/admin/session", cookie, nil)["scope"] != scope {
			t.Fatal("unexpected session")
		}
		h.do(401, "GET", "/admin/announcements", cookie, nil)
		if scope == "gb" {
			c.exec("DELETE FROM game_device_binding WHERE user_id=?", uid)
		} else {
			h.do(200, "POST", "/admin/logout", cookie, nil)
		}
		h.do(401, "GET", "/admin/session", cookie, nil)
	}
}

func TestCommunityModeration(t *testing.T) {
	h, c := testCommunity(t)
	h.mockWeChat()
	h.RootPhone = "+1" + strings.Repeat("0", 10)
	uid, token := h.mini(h.RootPhone)
	c.bootstrapRoot()
	admin := randomHex(32)
	c.createSession(Session{Kind: "admin", UserID: uid, Hash: hash(admin), ExpiresAt: iso(time.Now().Add(time.Hour))})
	cookie := adminCookieName + "=" + admin
	board := "/games/" + gameID + "/design-feedback"
	notice := "/games/" + gameID + "/announcements"
	input := M{"title": "新讨论", "content": "需要人工审核", "submissionId": randomHex(16)}
	h.do(403, "POST", board, token, input)
	c.exec("INSERT INTO game_rokid_binding(id,user_id,account_hash) VALUES (?,?,?)", randomHex(16), uid, randomHex(32))
	item := h.do(200, "POST", board, token, input)["item"].(M)
	if item["status"] != "review" {
		t.Fatalf("expected moderation review, got %s", item["status"])
	}
	if replay := h.do(200, "POST", board, token, input)["item"].(M); replay["id"] != item["id"] {
		t.Fatal("duplicate submission")
	}
	input["title"] = "换个标题"
	h.do(409, "POST", board, token, input)
	if len(h.do(200, "GET", board, "", nil)["items"].([]any)) != 0 {
		t.Fatal("pending post leaked")
	}
	queue := h.do(200, "GET", reviewPath, cookie, nil)
	if len(queue["items"].([]any)) != 1 {
		t.Fatal("queue")
	}
	id := text(item["id"])
	h.do(200, "POST", reviewPath+"/"+id+"/approve", cookie, nil)
	h.do(409, "POST", reviewPath+"/"+id+"/reject", cookie, nil)
	reply := h.do(200, "POST", board, token, M{"parentId": id, "content": "楼主补充", "submissionId": randomHex(16)})["item"].(M)
	if reply["status"] != "approved" || reply["canDelete"] != true {
		t.Fatal("reply")
	}
	for _, vote := range []any{"like", "dislike", nil} {
		response := h.do(200, "POST", board+"/"+id+"/reaction", token, M{"reaction": vote})
		if response["myReaction"] != vote {
			t.Fatal("react")
		}
	}
	found := h.do(200, "POST", board+"/search", token, M{"query": "新讨论", "category": "discussion"})
	head := found["items"].([]any)[0].(M)
	if head["replyCount"] != float64(1) || head["userId"] != nil || found["canPost"] != true {
		t.Fatal("public board")
	}
	h.do(401, "POST", board+"/search", "", M{"query": h.RootPhone})
	page := h.do(200, "GET", board+"/"+id+"/replies", "", nil)
	if page["items"].([]any)[0].(M)["canDelete"] != false {
		t.Fatal("anonymous permissions")
	}
	c.exec("DELETE FROM game_rokid_binding WHERE user_id=?", uid)
	h.do(200, "DELETE", board+"/"+id, token, nil)
	h.do(404, "GET", board+"/"+id+"/replies", token, nil)
	if len(h.do(200, "GET", board, token, nil)["mine"].([]any)) != 0 {
		t.Fatal("deleted post retained")
	}
	for title, status := range map[string]string{"新公告": "published", "拦截": "rejected", "人工审核": "review", "失败": "error"} {
		body := M{"title": title, "content": "正文", "submissionId": randomHex(16)}
		item := h.do(200, "POST", "/admin/announcements", cookie, body)["item"].(M)
		if item["status"] != status {
			t.Fatal(item["status"], status)
		}
		if status == "error" {
			if item["retryable"] != true {
				t.Fatal("retry unavailable")
			}
			h.do(200, "POST", "/admin/announcements/"+text(item["id"])+"/retry", cookie, nil)
		}
	}
	if len(h.do(200, "GET", notice, "", nil)["items"].([]any)) != 1 {
		t.Fatal("private announcement published")
	}
}

func TestCommunityExpiredOrCancelled(t *testing.T) {
	h, c := testCommunity(t)
	_, token := h.mini("+1" + strings.Repeat("0", 10))
	for _, desired := range []string{"cancelled", "expired"} {
		create := h.request("POST", challengePath, "", nil)
		id := text(h.read(200, create)["id"])
		path := challengePath + "/" + id
		browser := readChallengeCookie(t, create, challengeCookie)
		h.do(200, "POST", path+"/scan", token, nil)
		status := 409
		if desired == "expired" {
			c.exec("UPDATE game_admin_login_challenge SET expires_at=UTC_TIMESTAMP(3)-INTERVAL 1 SECOND WHERE id=?", id)
			status = 410
		} else {
			h.do(200, "POST", path+"/confirm", token, M{"approved": false})
		}
		h.do(status, "POST", path+"/confirm", token, M{"approved": true})
		h.do(status, "GET", path+"/qrcode", browser, nil)
		h.do(status, "POST", path+"/consume", browser, nil)
		if h.do(200, "GET", path, browser, nil)["status"] != desired {
			t.Fatal("challenge not terminal")
		}
	}
}

func TestCommunityModerationLease(t *testing.T) {
	h, c := testCommunity(t)
	h.RootPhone = "+1" + strings.Repeat("0", 10)
	uid, key := h.mini(h.RootPhone)
	c.bootstrapRoot()
	admin := randomHex(32)
	c.createSession(Session{Kind: "admin", UserID: uid, Hash: hash(admin), ExpiresAt: iso(time.Now().Add(time.Hour))})
	cookie := adminCookieName + "=" + admin
	c.exec("INSERT INTO game_rokid_binding(id,user_id,account_hash) VALUES (?,?,?)", randomHex(16), uid, randomHex(32))
	h.mockWeChat()
	provider := h.HTTP.Transport
	var duringCheck func()
	h.HTTP.Transport = communityWeChat(func(req *http.Request) *http.Response {
		if req.URL.Path == "/wxa/msg_sec_check" && duringCheck != nil {
			duringCheck()
			duringCheck = nil
		}
		resp, err := provider.RoundTrip(req)
		must(err)
		return resp
	})
	// Simulate an expired lease during a successful upstream response.
	duringCheck = func() {
		c.exec("UPDATE game_design_feedback SET lease_expires_at=UTC_TIMESTAMP(3)-INTERVAL 1 SECOND WHERE user_id=?", uid)
	}
	post := M{"title": "讨论", "content": "新玩法提案", "submissionId": randomHex(16)}
	item := h.do(200, "POST", reviewPath, cookie, post)["item"].(M)
	if item["status"] != "pending" {
		t.Fatal("late decision published")
	}
	retryURL := reviewPath + "/" + text(item["id"]) + "/retry"
	if h.do(200, "POST", retryURL, cookie, nil)["item"].(M)["status"] != "approved" {
		t.Fatal("retry failed")
	}
	h.do(409, "POST", retryURL, cookie, nil)
	if num(c.one("SELECT COUNT(*) n FROM game_admin_audit WHERE actor_session=? AND action='design_feedback_retry'", hash(admin))["n"]) != 1 {
		t.Fatal("audit mismatch")
	}
	h.do(200, "DELETE", "/games/"+gameID+"/design-feedback/"+text(item["id"]), key, nil)
	h.do(404, "POST", reviewPath, cookie, post)
	duringCheck = func() { c.exec("UPDATE game_admin_authority SET active=0 WHERE appid=?", h.AppID) }
	h.do(401, "POST", "/admin/announcements", cookie, post)
	if len(h.do(200, "GET", "/games/"+gameID+"/announcements", "", nil)["items"].([]any)) != 0 {
		t.Fatal("announcement published after revocation")
	}
}

func TestCommunityPages(t *testing.T) {
	h, c := testCommunity(t)
	uid, token := h.mini("+1" + strings.Repeat("0", 10))
	// Identical timestamps force the ID tie-break at both pagination levels.
	stamp := sqlDate(time.Now())
	stem := randomHex(15)
	c.exec(`INSERT INTO game_design_feedback(id,user_id,submission_id,nickname,content,created_at,status,published_at)
        WITH RECURSIVE numbers AS (SELECT 1 n UNION ALL SELECT n+1 FROM numbers WHERE n<41)
        SELECT CONCAT(?,LPAD(n,2,'0')),?,CONCAT(?,LPAD(n,2,'0')),'作者','无标题旧帖',?,'approved',? FROM numbers`, stem, uid, stem, stamp, stamp)
	parent := stem + "41"
	prefix := randomHex(15)
	c.exec(`INSERT INTO game_design_feedback(id,user_id,submission_id,nickname,content,created_at,status,published_at,parent_id)
        WITH RECURSIVE numbers AS (SELECT 1 n UNION ALL SELECT n+1 FROM numbers WHERE n<11)
        SELECT CONCAT(?,LPAD(n,2,'0')),?,CONCAT(?,LPAD(n,2,'0')),'作者','这是回复',?,'approved',?,? FROM numbers`, prefix, uid, prefix, stamp, stamp, parent)
	board := "/games/" + gameID + "/design-feedback"
	search := M{"query": "无标题", "category": "discussion"}
	page := h.do(200, "POST", board+"/search", token, search)
	items := page["items"].([]any)
	first := items[0].(M)
	if len(items) != 40 || first["id"] != parent || num(first["replyCount"]) != 11 || len(first["replies"].([]any)) != 10 || len(page["mine"].([]any)) != 20 {
		t.Fatal("first page")
	}
	cursor := text(page["nextCursor"])
	h.do(422, "GET", board+"?cursor="+cursor, token, nil)
	search["cursor"] = cursor
	follow := h.do(200, "POST", board+"/search", token, search)
	if follow["nextCursor"] != nil || len(follow["items"].([]any)) != 1 || follow["items"].([]any)[0].(M)["id"] != stem+"01" {
		t.Fatal("second page")
	}
	search["category"] = "help"
	h.do(422, "POST", board+"/search", token, search)
	replies := "/replies?cursor=" + text(first["nextReplyCursor"])
	h.do(422, "GET", board+"/"+stem+"40"+replies, "", nil)
	last := h.do(200, "GET", board+"/"+parent+replies, "", nil)
	if last["nextCursor"] != nil || len(last["items"].([]any)) != 1 || last["items"].([]any)[0].(M)["id"] != prefix+"01" {
		t.Fatal("reply continuation")
	}
}
