package main

import (
	"encoding/json"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

var gbPlayGameID = regexp.MustCompile("^[a-z0-9_-]{1,64}$")

type gbPlaySnapshot struct {
	sessionID, gameID, gameName, system, source string
	startedAt, lastSeenAt, activeMs             int64
	state, reason                               string
}

// encoding/json substitutes U+FFFD for an unpaired UTF-16 escape. Distinguish
// that input from a real replacement character in a valid cartridge title.
var gbSurrogateEscape = regexp.MustCompile(`\\(?:\\|u[dD][89aAbB][[:xdigit:]]{2}\\u[dD][c-fC-F][[:xdigit:]]{2}|u[dD][89a-fA-F][[:xdigit:]]{2})`)

func (c *C) validGBPlayName(name string) bool {
	if strings.TrimFunc(name, func(r rune) bool { return unicode.IsSpace(r) || r == '\uFEFF' }) == "" ||
		utf8.RuneCountInString(name) > 32 || strings.ContainsFunc(name, unicode.IsControl) {
		return false
	}
	if strings.ContainsRune(name, utf8.RuneError) {
		var fields map[string]json.RawMessage
		must(json.Unmarshal(c.Raw, &fields))
		for _, escape := range gbSurrogateEscape.FindAll(fields["gameName"], -1) {
			if len(escape) == 6 {
				return false
			}
		}
	}
	return true
}

func (c *C) gbPlaySnapshot(now int64) gbPlaySnapshot {
	b := c.Body
	ended, hasEnd := b["endedAt"]
	reason, hasReason := b["reason"]
	s := gbPlaySnapshot{
		sessionID: text(b["sessionId"]), gameID: text(b["gameId"]), gameName: text(b["gameName"]),
		system: text(b["system"]), source: text(b["source"]), state: text(b["state"]), reason: text(reason),
		startedAt: gameInt(b["startedAt"]), lastSeenAt: gameInt(b["lastSeenAt"]), activeMs: gameInt(b["activeMs"]),
	}
	invalid := func() { fail(422, "GB_INVALID_PLAY_SESSION", "游玩记录格式无效") }
	if len(b) != 11 || !hasEnd || !hasReason || !idRE.MatchString(s.sessionID) || !gbPlayGameID.MatchString(s.gameID) ||
		!c.validGBPlayName(s.gameName) || !slices.Contains([]string{"GB", "GBC", "FC"}, s.system) ||
		!slices.Contains([]string{"official", "builtin", "personal"}, s.source) ||
		!slices.Contains([]string{"playing", "paused", "ended"}, s.state) ||
		s.startedAt < 0 || s.lastSeenAt > now+120_000 || s.activeMs < 0 || s.activeMs > s.lastSeenAt-s.startedAt {
		invalid()
	}
	if s.state == "ended" {
		if gameInt(ended) != s.lastSeenAt || !slices.Contains([]string{"return", "closed", "error", "account", "interrupted"}, s.reason) {
			invalid()
		}
	} else if ended != nil || reason != nil {
		invalid()
	}
	return s
}

func (c *C) writeGBPlaySession() any {
	device := c.boundGBDevice()
	if !c.verifyDeviceWrite(device, true) {
		signatureRequired()
	}
	if strings.Trim(c.R.URL.RawQuery, "&") != "" {
		fail(422, "INVALID_INPUT", "游玩记录不接受查询参数")
	}
	c.limit("gb-play-write:"+device.UserID, 120, 60)
	c.saveGBPlaySession(device.UserID, c.gbPlaySnapshot(time.Now().UnixMilli()))
	return M{"ok": true}
}

func (c *C) saveGBPlaySession(uid string, s gbPlaySnapshot) {
	lastSeen := sqlDate(time.UnixMilli(s.lastSeenAt))
	var ended, reason any
	if s.state == "ended" {
		ended, reason = lastSeen, s.reason
	}
	c.tx(func(t *C) {
		// Lock the owner first so concurrent initial heartbeats cannot both insert.
		if t.one("SELECT id FROM game_user WHERE appid=? AND id=? FOR UPDATE", t.AppID, uid) == nil {
			fail(401, "LOGIN_REQUIRED", "请重新绑定口袋 GB")
		}
		prev := t.one(`SELECT game_id,game_name,system_id,source_type,started_at,last_seen_at,active_ms,state
			FROM gb_play_session WHERE appid=? AND user_id=? AND session_id=? FOR UPDATE`, t.AppID, uid, s.sessionID)
		if prev == nil {
			t.exec(`INSERT INTO gb_play_session
				(id,appid,user_id,session_id,game_id,game_name,system_id,source_type,started_at,last_seen_at,ended_at,active_ms,reason,state)
				VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, randomHex(16), t.AppID, uid, s.sessionID, s.gameID, s.gameName, s.system, s.source,
				sqlDate(time.UnixMilli(s.startedAt)), lastSeen, ended, s.activeMs, reason, s.state)
			return
		}
		if prev["game_id"] != s.gameID || prev["game_name"] != s.gameName || prev["system_id"] != s.system ||
			prev["source_type"] != s.source || date(prev["started_at"]).UnixMilli() != s.startedAt {
			fail(409, "GB_PLAY_SESSION_CONFLICT", "游玩记录与原卡带不符")
		}
		// The final close may share the last heartbeat's timestamp.
		last := date(prev["last_seen_at"]).UnixMilli()
		if prev["state"] == "ended" || last > s.lastSeenAt || num(prev["active_ms"]) > s.activeMs || (last == s.lastSeenAt && s.state != "ended") {
			return
		}
		t.exec(`UPDATE gb_play_session SET last_seen_at=?,ended_at=?,active_ms=?,reason=?,state=?
			WHERE appid=? AND user_id=? AND session_id=?`, lastSeen, ended, s.activeMs, reason, s.state, t.AppID, uid, s.sessionID)
	})
}

func (c *C) gbPlayCursor(uid string) communityCursor {
	return c.timeIDCursor("maya/gb/play-sessions/v1", "INVALID_BEFORE", "游玩记录分页位置无效", uid)
}

func (c *C) gbPlayQuery() (string, any, int) {
	q, err := url.ParseQuery(c.R.URL.RawQuery)
	invalid := func() { fail(422, "INVALID_INPUT", "用户编号或查询参数无效") }
	if err != nil || len(q["userId"]) > 1 {
		invalid()
	}
	for k := range q {
		if k != "limit" && k != "userId" && k != "before" {
			invalid()
		}
	}
	uid := q.Get("userId")
	if uid != "" {
		if _, err := strconv.ParseUint(uid, 10, 64); err != nil || uid[0] == '0' {
			invalid()
		}
	}
	before := q.Get("before")
	if len(q["before"]) > 1 || len(before) > 128 {
		c.gbPlayCursor(uid).invalid()
	}
	if before == "" {
		return uid, nil, limitParam(c, 50, 100)
	}
	return uid, before, limitParam(c, 50, 100)
}

func (c *C) adminGBPlaySessions() any {
	root := c.admin().UserID
	c.limit("gb-play-list:"+root, 60, 60)
	return c.listGBPlaySessions(c.gbPlayQuery())
}

func (c *C) listGBPlaySessions(uid string, before any, limit int) M {
	cursor := c.gbPlayCursor(uid)
	boundary, values := cursor.boundary(before, "p.started_at", "p.id")
	filter, args := "", []any{c.AppID}
	if uid != "" {
		filter = " AND p.user_id=?"
		args = append(args, uid)
	}
	args = append(args, values...)
	rows := c.query(`SELECT p.*,u.nickname FROM gb_play_session p
		JOIN game_user u ON u.id=p.user_id AND u.appid=p.appid
		WHERE p.appid=?`+filter+boundary+" ORDER BY p.started_at DESC,p.id DESC LIMIT ?", append(args, limit+1)...)
	var next any
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[limit-1]
		// Client session IDs can collide across users. Page by the server ID.
		next = cursor.position(iso(date(last["started_at"])), str(last["id"]))
	}
	staleBefore := time.Now().UnixMilli() - 180_000
	items := make([]M, 0, len(rows))
	for _, r := range rows {
		lastSeen := date(r["last_seen_at"]).UnixMilli()
		state := str(r["state"])
		if state != "ended" && lastSeen < staleBefore {
			state = "stale"
		}
		var ended any
		if r["ended_at"] != nil {
			ended = date(r["ended_at"]).UnixMilli()
		}
		items = append(items, M{
			"userId": str(r["user_id"]), "nickname": publicNickname(str(r["nickname"])), "sessionId": r["session_id"],
			"gameId": r["game_id"], "gameName": r["game_name"], "system": r["system_id"], "source": r["source_type"],
			"startedAt": date(r["started_at"]).UnixMilli(), "lastSeenAt": lastSeen, "endedAt": ended,
			"activeMs": num(r["active_ms"]), "reason": r["reason"], "state": state,
		})
	}
	return M{"items": items, "nextBefore": next}
}
