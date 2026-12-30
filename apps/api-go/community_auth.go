package main

import (
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	adminCookieName = "leqi_admin"
	challengeCookie = "maya_admin_browser"
	challengePath   = "/admin/auth/challenges"
)

func (a *App) communityRoutes() {
	a.route("POST", "/admin/login", func(c *C) any {
		fail(404, "NOT_FOUND", "请使用微信小程序扫码登录")
		return nil
	})
	a.route("POST", challengePath, (*C).newChallenge)
	a.route("GET", challengePath+"/{id}", (*C).challengeStatus)
	a.route("GET", challengePath+"/{id}/qrcode", (*C).challengeQR)
	a.route("POST", challengePath+"/{id}/scan", (*C).scanChallenge)
	a.route("POST", challengePath+"/{id}/confirm", (*C).confirmChallenge)
	a.route("POST", challengePath+"/{id}/consume", (*C).consumeChallenge)
	a.route("GET", "/admin/session", func(c *C) any {
		if c.playerCookie() != "" {
			return M{"ok": true, "scope": "gb"}
		}
		if c.scoreCookie() != "" {
			return M{"ok": true, "scope": "player"}
		}
		c.admin()
		return M{"ok": true, "canManageAnnouncements": true}
	})
	a.route("POST", "/admin/logout", func(c *C) any {
		switch {
		case c.playerCookie() != "":
			c.exec("DELETE FROM gb_browser_session WHERE token_hash=?", hash(c.cookie(adminCookieName)))
		case c.scoreCookie() != "":
			c.exec("DELETE FROM game_player_browser_session WHERE token_hash=?", hash(c.cookie(adminCookieName)))
		default:
			c.revoke(c.admin().Hash)
		}
		c.issueBrowserCookie(adminCookieName, "", 0)
		return M{"ok": true}
	})
	a.announcementRoutes()
	a.feedbackRoutes()
}

func (c *C) issueBrowserCookie(name, value string, lifetime time.Duration) {
	path := "/api/v1/admin"
	if name == challengeCookie {
		path += "/auth"
	}
	cookie := &http.Cookie{
		Name: name, Value: value, Path: path, HttpOnly: true, Secure: strings.HasPrefix(c.publicOrigin(), "https:"),
		SameSite: http.SameSiteStrictMode, MaxAge: int(lifetime.Seconds()), Expires: time.Now().Add(lifetime),
	}
	if lifetime == 0 {
		cookie.MaxAge = -1
	}
	http.SetCookie(c.W, cookie)
}

func (c *C) adminCookieHash() string {
	if c.R.Method != "GET" {
		c.sameOrigin()
	}
	if raw := c.cookie(adminCookieName); raw != "" {
		return hash(raw)
	}
	return ""
}

func (c *C) playerCookie() string {
	token := c.adminCookieHash()
	if token == "" {
		return ""
	}
	return str(c.one(`SELECT b.user_id FROM gb_browser_session w
        JOIN game_device_binding b ON b.id=w.binding_id AND b.aiui_app_id='pocket-gb'
        JOIN game_device_signature sig ON sig.binding_id=b.id
        JOIN game_user u ON u.id=b.user_id AND u.appid=?
        WHERE w.token_hash=? AND w.expires_at>UTC_TIMESTAMP(3)
          AND u.phone IS NOT NULL AND u.phone_verified_at IS NOT NULL`, c.AppID, token)["user_id"])
}

func (c *C) scoreCookie() string {
	token := c.adminCookieHash()
	if token == "" {
		return ""
	}
	return str(c.one(`SELECT s.user_id FROM game_player_browser_session s
        JOIN game_user u ON u.id=s.user_id AND u.appid=?
        WHERE s.token_hash=? AND s.expires_at>UTC_TIMESTAMP(3)
          AND u.phone IS NOT NULL AND u.phone_verified_at IS NOT NULL`, c.AppID, token)["user_id"])
}

func (c *C) admin() Session {
	var session *Session
	if token := c.adminCookieHash(); token != "" {
		session = c.session(token)
	}
	if session == nil || session.Kind != "admin" || session.UserID == "" {
		fail(401, "ADMIN_LOGIN_REQUIRED", "请登录管理后台")
	}
	if !c.isAdmin(session.UserID) {
		fail(401, "ADMIN_LOGIN_REQUIRED", "管理权限已变更，请重新登录")
	}
	return *session
}

func (c *C) adminIdentity(userID string, lock bool) M {
	q := `SELECT u.openid FROM game_admin_authority a JOIN game_user u ON u.id=a.user_id
        WHERE a.appid=? AND a.user_id=? AND a.active=1 AND u.appid=?
          AND u.phone IS NOT NULL AND u.phone_verified_at IS NOT NULL`
	if lock {
		q += " FOR UPDATE"
	}
	return c.one(q, c.AppID, userID, c.AppID)
}

func (c *C) isAdmin(userID string) bool { return c.adminIdentity(userID, false) != nil }

func (c *C) lockAdmin(userID string) {
	if c.adminIdentity(userID, true) == nil {
		fail(403, "ADMIN_REQUIRED", "当前微信账号无权登录管理后台")
	}
}

func (c *C) leaderboardPhones(userID string, targets []string) map[string]string {
	phones := make(map[string]string)
	if len(targets) == 0 {
		return phones
	}
	args := []any{c.AppID, userID}
	for _, id := range targets {
		args = append(args, id)
	}
	// The grant and all verified targets must be current in the same snapshot.
	rows := c.query(`SELECT target.id,target.phone FROM game_admin_authority a
        JOIN game_user caller ON caller.id=a.user_id AND caller.appid=a.appid
        JOIN game_user target ON target.appid=a.appid AND target.id<>caller.id
        WHERE a.appid=? AND a.user_id=? AND a.active=1
          AND caller.phone IS NOT NULL AND caller.phone_verified_at IS NOT NULL
          AND target.phone IS NOT NULL AND target.phone_verified_at IS NOT NULL
          AND target.id IN (?`+strings.Repeat(",?", len(targets)-1)+")", args...)
	for _, row := range rows {
		if phone := normalizePhone(text(row["phone"])); phone != "" {
			phones[str(row["id"])] = phone
		}
	}
	return phones
}

// Keep revoked authorities as tombstones. The guard serializes initial grants;
// shared next-key locks protect the non-unique phone match until commit.
func (c *C) bootstrapRoot() {
	c.txLevel(sql.LevelRepeatableRead, func(t *C) {
		t.exec("INSERT INTO game_admin_guard(appid) VALUES (?) ON DUPLICATE KEY UPDATE appid=appid", t.AppID)
		if t.one("SELECT user_id FROM game_admin_authority WHERE appid=?", t.AppID) != nil {
			return
		}
		rows := t.query(`SELECT id FROM game_user FORCE INDEX (uq_wechat_identity)
            WHERE appid=? AND phone=? AND phone_verified_at IS NOT NULL FOR SHARE`, t.AppID, t.RootPhone)
		if len(rows) > 1 {
			fail(409, "ADMIN_PHONE_AMBIGUOUS", "已验证手机号对应多个账号，请由部署管理员核实")
		}
		if len(rows) == 0 {
			return
		}
		t.exec("INSERT INTO game_admin_authority(appid,user_id) VALUES (?,?)", t.AppID, rows[0]["id"])
		t.exec("INSERT INTO game_admin_authority_audit(appid,user_id,action) VALUES (?,?,'root-phone-bootstrap')", t.AppID, rows[0]["id"])
	})
}

func (c *C) challengeUser(action string) (string, bool) {
	s, u := c.account("mini")
	c.limit("admin-qr-"+action+":"+s.UserID, 30, 60)
	phone := text(u["phone"])
	if phone == "" {
		fail(403, "PHONE_REQUIRED", "请先完成微信手机号授权")
	}
	if phone == c.RootPhone {
		c.bootstrapRoot()
	}
	row := c.one("SELECT user_id, active FROM game_admin_authority WHERE appid=?", c.AppID)
	return s.UserID, num(row["active"]) == 1 && str(row["user_id"]) == s.UserID
}

func (c *C) newChallenge() any {
	c.sameOrigin()
	c.ipLimit("admin-qr-create", 5)
	browser := c.cookie(challengeCookie)
	if browser == "" {
		browser = randomHex(32)
	}
	id := randomHex(16)
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	must(err)
	code := fmt.Sprintf("%06d", n.Int64())
	until := time.Now().Add(5 * time.Minute)
	c.exec(`DELETE FROM game_admin_login_challenge WHERE appid=? AND expires_at<UTC_TIMESTAMP(3)-INTERVAL 1 DAY
        ORDER BY expires_at,id LIMIT 100`, c.AppID)
	c.exec(`INSERT INTO game_admin_login_challenge(id,browser_hash,appid,origin,confirmation_code,expires_at)
        VALUES (?,?,?,?,?,?)`, id, hash(browser), c.AppID, c.publicOrigin(), code, sqlDate(until))
	c.issueBrowserCookie(challengeCookie, browser, 5*time.Minute)
	return M{"id": id, "expiresAt": iso(until), "confirmationCode": code, "qrcodeUrl": "/api/v1" + challengePath + "/" + id + "/qrcode"}
}

func browserMismatch() {
	fail(401, "ADMIN_BROWSER_MISMATCH", "请在生成二维码的浏览器继续登录")
}

func challengeConflict() {
	fail(409, "ADMIN_CHALLENGE_CONFLICT", "当前登录二维码无法继续，请刷新后重试")
}

func missingChallenge() { fail(404, "ADMIN_CHALLENGE_NOT_FOUND", "登录二维码不存在") }

func (c *C) challengeBrowser(action string, count int) string {
	raw := c.cookie(challengeCookie)
	if raw == "" {
		browserMismatch()
	}
	key := hash(raw)
	c.limit("admin-qr-"+action+":"+key, count, 60)
	return key
}

// Expiry is durable even when an operation reports HTTP 410. Other state
// changes (including issuing a browser session) commit or roll back together.
func (c *C) withChallenge(browser string, statusOnly bool, fn func(*C, M)) M {
	id := c.R.PathValue("id")
	if !idRE.MatchString(id) {
		missingChallenge()
	}
	var row M
	c.tx(func(t *C) {
		row = t.one("SELECT * FROM game_admin_login_challenge WHERE id=? AND appid=? FOR UPDATE", id, t.AppID)
		if row == nil {
			missingChallenge()
		}
		if browser != "" && (subtle.ConstantTimeCompare([]byte(browser), []byte(text(row["browser_hash"]))) != 1 || row["origin"] != t.publicOrigin()) {
			browserMismatch()
		}
		switch row["status"] {
		case "pending", "scanned", "confirmed":
			if !date(row["expires_at"]).After(time.Now()) {
				t.exec("UPDATE game_admin_login_challenge SET status='expired' WHERE id=?", id)
				row["status"] = "expired"
			}
		}
		if row["status"] != "expired" && fn != nil {
			fn(t, row)
		}
	})
	if !statusOnly && row["status"] == "expired" {
		fail(410, "ADMIN_CHALLENGE_EXPIRED", "登录二维码已过期，请刷新后重试")
	}
	return row
}

func challengeView(row M) M {
	return M{"status": row["status"], "expiresAt": iso(date(row["expires_at"]))}
}

func (c *C) challengeStatus() any {
	return challengeView(c.withChallenge(c.challengeBrowser("status", 120), true, nil))
}

type qrImage struct {
	data []byte
	mime string
}

func (c *C) cacheQR(browser string, image qrImage) qrImage {
	c.withChallenge(browser, false, func(t *C, row M) {
		switch row["status"] {
		case "pending", "scanned", "confirmed":
		default:
			challengeConflict()
		}
		if row["qr_image"] != nil {
			image = qrImage{row["qr_image"].([]byte), text(row["qr_content_type"])}
		} else if len(image.data) > 0 {
			if len(image.data) > 2<<20 || (image.mime != "image/png" && image.mime != "image/jpeg") {
				fail(502, "WECHAT_QR_UNAVAILABLE", "登录二维码暂时不可用，请刷新")
			}
			t.exec("UPDATE game_admin_login_challenge SET qr_image=?,qr_content_type=? WHERE id=?", image.data, image.mime, row["id"])
		}
	})
	return image
}

var pendingQR sync.Map

func (c *C) challengeQR() any {
	id := c.R.PathValue("id")
	if !idRE.MatchString(id) {
		missingChallenge()
	}
	browser := c.challengeBrowser("image", 20)
	image := c.cacheQR(browser, qrImage{})
	if image.data == nil {
		// Share only the upstream request. Recheck browser and expiry inside
		// each caller's transaction before returning the image.
		once, loaded := pendingQR.LoadOrStore(id, sync.OnceValue(func() qrImage {
			data, mime := c.adminLoginCode(id)
			return qrImage{data, mime}
		}))
		if !loaded {
			defer pendingQR.Delete(id)
		}
		image = c.cacheQR(browser, once.(func() qrImage)())
	}
	if len(image.data) == 0 {
		fail(502, "WECHAT_QR_UNAVAILABLE", "登录二维码暂时不可用，请刷新")
	}
	c.W.Header().Set("Content-Type", image.mime)
	c.W.Write(image.data)
	return nil
}

// A scores-only scan stays scores-only, even if a GB binding appears later.
func (c *C) playerAccess(userID string, row M) any {
	if c.one(`SELECT id FROM game_user WHERE id=? AND appid=?
        AND phone IS NOT NULL AND phone_verified_at IS NOT NULL FOR SHARE`, userID, c.AppID) == nil {
		fail(403, "PHONE_REQUIRED", "请先完成微信手机号授权")
	}
	expected := row["gb_binding_id"]
	if row["status"] != "pending" && expected == nil {
		return nil
	}
	binding := c.one(`SELECT b.id FROM game_device_binding b JOIN game_device_signature sig ON sig.binding_id=b.id
        WHERE b.user_id=? AND b.aiui_app_id='pocket-gb' FOR SHARE`, userID)["id"]
	if expected != nil && binding != expected {
		fail(403, "GB_BINDING_REQUIRED", "请先在码鸭制造小程序绑定口袋 GB，再重新扫码登录")
	}
	return binding
}

func (c *C) scanChallenge() any {
	uid, root := c.challengeUser("scan")
	row := c.withChallenge("", false, func(t *C, row M) {
		if root {
			t.lockAdmin(uid)
		}
		if row["user_id"] != nil && str(row["user_id"]) != uid {
			challengeConflict()
		}
		if row["status"] != "pending" && (num(row["gb_only"]) == 0) != root {
			challengeConflict()
		}
		var binding any
		if !root {
			binding = t.playerAccess(uid, row)
		}
		switch row["status"] {
		case "pending":
			t.exec(`UPDATE game_admin_login_challenge SET status='scanned',user_id=?,gb_binding_id=?,gb_only=? WHERE id=?`, uid, binding, !root, row["id"])
			row["status"] = "scanned"
		case "scanned", "confirmed":
		default:
			challengeConflict()
		}
	})
	out := challengeView(row)
	out["origin"], out["confirmationCode"] = row["origin"], row["confirmation_code"]
	if !root {
		out["scope"] = "gb"
	}
	return out
}

func (c *C) checkChallengeGrant(uid string, row M) {
	if num(row["gb_only"]) == 0 {
		c.lockAdmin(uid)
	} else {
		c.playerAccess(uid, row)
	}
}

func (c *C) confirmChallenge() any {
	uid, _ := c.challengeUser("confirm")
	approved, ok := c.Body["approved"].(bool)
	if !ok {
		fail(422, "ADMIN_INVALID_INPUT", "请选择确认或取消登录")
	}
	desired := "cancelled"
	if approved {
		desired = "confirmed"
	}
	return challengeView(c.withChallenge("", false, func(t *C, row M) {
		t.checkChallengeGrant(uid, row)
		if str(row["user_id"]) != uid {
			challengeConflict()
		}
		if row["status"] == "scanned" {
			t.exec("UPDATE game_admin_login_challenge SET status=? WHERE id=?", desired, row["id"])
			row["status"] = desired
		} else if row["status"] != desired {
			challengeConflict()
		}
	}))
}

func (c *C) consumeChallenge() any {
	c.sameOrigin()
	browser := c.challengeBrowser("consume", 10)
	previous := c.cookie(adminCookieName)
	token := randomHex(32)
	digest := hash(token)
	expiry := sqlDate(time.Now().Add(8 * time.Hour))
	result := M{"ok": true}
	c.withChallenge(browser, false, func(t *C, row M) {
		if row["status"] != "confirmed" || row["user_id"] == nil {
			challengeConflict()
		}
		uid := str(row["user_id"])
		t.checkChallengeGrant(uid, row)
		if previous != "" {
			old := hash(previous)
			t.exec("DELETE FROM game_player_browser_session WHERE token_hash=?", old)
			t.exec("DELETE FROM gb_browser_session WHERE token_hash=?", old)
			t.exec(`UPDATE game_session SET revoked_at=UTC_TIMESTAMP(3)
                WHERE token_hash=? AND kind='admin' AND (user_id=? OR user_id IS NULL) AND revoked_at IS NULL`, old, uid)
		}
		switch {
		case num(row["gb_only"]) == 0:
			t.exec("INSERT INTO game_session(token_hash,kind,user_id,expires_at) VALUES (?,'admin',?,?)", digest, uid, expiry)
			result["canManageAnnouncements"] = true
		case row["gb_binding_id"] != nil:
			t.exec("DELETE FROM gb_browser_session WHERE expires_at<=UTC_TIMESTAMP(3) LIMIT 100")
			t.exec("INSERT INTO gb_browser_session(token_hash,binding_id,expires_at) VALUES (?,?,?)", digest, row["gb_binding_id"], expiry)
			result["scope"] = "gb"
		default:
			t.exec("DELETE FROM game_player_browser_session WHERE expires_at<=UTC_TIMESTAMP(3) LIMIT 100")
			t.exec("INSERT INTO game_player_browser_session(token_hash,user_id,expires_at) VALUES (?,?,?)", digest, uid, expiry)
			result["scope"] = "player"
		}
		t.exec("UPDATE game_admin_login_challenge SET status='consumed',consumed_at=UTC_TIMESTAMP(3) WHERE id=?", row["id"])
	})
	c.issueBrowserCookie(adminCookieName, token, 8*time.Hour)
	c.issueBrowserCookie(challengeCookie, "", 0)
	return result
}
