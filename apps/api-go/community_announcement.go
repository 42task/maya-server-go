package main

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

var submissionForm = regexp.MustCompile(`^[A-Za-z0-9_-]{16,80}$`)

func communityText(v any, minLen, maxLen int, multiline bool) string {
	// Match ECMAScript trim, including the byte-order mark.
	s := strings.TrimFunc(text(v), func(r rune) bool {
		return r == '\ufeff' || r != '\u0085' && unicode.IsSpace(r)
	})
	if multiline {
		s = strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(s)
	}
	n := utf8.RuneCountInString(s)
	if n < minLen || n > maxLen {
		return ""
	}
	for _, r := range s {
		if multiline && (r == '\t' || r == '\n') {
			continue
		}
		if unicode.IsControl(r) || r == utf8.RuneError {
			return ""
		}
	}
	return s
}

func submissionKey(v any, kind string) string {
	key := text(v)
	if !submissionForm.MatchString(key) {
		fail(422, "INVALID_SUBMISSION_ID", kind+"提交编号无效")
	}
	return key
}

type moderationAttempt struct {
	item                 M
	id, openID, nickname string
}

func (c *C) moderate(m moderationAttempt, success string) (status string) {
	// Only an explicit pass publishes. A failed provider call leaves a private
	// record for the review queue, without returning upstream details.
	status = "error"
	defer func() {
		if r := recover(); r != nil {
			if _, expected := r.(apiError); !expected {
				panic(r)
			}
		}
	}()
	var msg strings.Builder
	if success == "approved" {
		msg.WriteString("[nickname]" + m.nickname + "\n")
	}
	if title := text(m.item["title"]); m.item["title"] != nil {
		msg.WriteString("[title]" + title + "\n")
	}
	msg.WriteString("[content]" + text(m.item["content"]))
	switch c.checkText(msg.String(), m.openID) {
	case "pass":
		return success
	case "review":
		return "review"
	case "risky":
		return "rejected"
	}
	return status
}

const announcementFields = `id,title,content,published_at`
const adminAnnouncementFields = announcementFields + `,created_at,status,
    (status='error' OR (status='pending' AND lease_expires_at<=UTC_TIMESTAMP(3))) AS retryable`

func (a *App) announcementRoutes() {
	a.route("GET", "/games/{gameId}/announcements", func(c *C) any {
		c.requireGame()
		c.ipLimit("announcement-read", 60)
		return c.announcements(false)
	})
	a.route("GET", "/admin/announcements", func(c *C) any {
		s := c.admin()
		c.limit("announcement-admin-read:"+s.Hash, 60, 60)
		return c.announcements(true)
	})
	a.route("POST", "/admin/announcements", (*C).publishAnnouncement)
	a.route("POST", "/admin/announcements/{id}/retry", (*C).publishAnnouncement)
}

func announcementView(row M, admin bool) M {
	item := M{"id": row["id"], "title": row["title"], "content": row["content"], "publishedAt": nil}
	if row["published_at"] != nil {
		item["publishedAt"] = iso(date(row["published_at"]))
	}
	if admin {
		item["createdAt"], item["status"], item["retryable"] = iso(date(row["created_at"])), row["status"], num(row["retryable"]) != 0
	}
	return item
}

func (c *C) announcements(admin bool) M {
	scope, fields, col, key, visible := "public", announcementFields, "published_at", "publishedAt", " AND status='published'"
	if admin {
		scope, fields, col, key, visible = "admin", adminAnnouncementFields, "created_at", "createdAt", ""
	}
	cursor := c.pageCursor("announcement", scope)
	boundary, values := cursor.boundary(c.communityParam("cursor"), col, "id")
	rows := c.query("SELECT "+fields+" FROM game_announcement WHERE appid=?"+visible+boundary+" ORDER BY "+col+" DESC,id DESC LIMIT 21", append([]any{c.AppID}, values...)...)
	for i, row := range rows {
		rows[i] = announcementView(row, admin)
	}
	return cursor.page(rows, 20, key)
}

func announcementMissing() { fail(404, "ANNOUNCEMENT_NOT_FOUND", "通告不存在") }

func (c *C) announcementItem(id string) M {
	row := c.one("SELECT "+adminAnnouncementFields+" FROM game_announcement WHERE appid=? AND id=?", c.AppID, id)
	if row == nil {
		announcementMissing()
	}
	return announcementView(row, true)
}

func (c *C) announcementRoot(userID string) string {
	row := c.adminIdentity(userID, true)
	if row == nil {
		fail(401, "ADMIN_LOGIN_REQUIRED", "管理权限已变更，请重新登录")
	}
	return text(row["openid"])
}

func (c *C) publishAnnouncement() any {
	uid := c.admin().UserID
	c.limit("announcement-write:"+uid, 10, 60)
	id := c.R.PathValue("id")
	var title, content, key string
	if id == "" {
		title = communityText(c.Body["title"], 1, 60, false)
		if title == "" {
			fail(422, "INVALID_ANNOUNCEMENT_TITLE", "标题须为 1–60 个有效字符")
		}
		content = communityText(c.Body["content"], 1, 500, true)
		if content == "" {
			fail(422, "INVALID_ANNOUNCEMENT_CONTENT", "正文须为 1–500 个有效字符")
		}
		key = submissionKey(c.Body["submissionId"], "通告")
	} else if !idRE.MatchString(id) {
		announcementMissing()
	}
	var m moderationAttempt
	c.tx(func(t *C) {
		m.openID = t.announcementRoot(uid)
		if id == "" {
			prev := t.one("SELECT "+adminAnnouncementFields+" FROM game_announcement WHERE appid=? AND submission_id=?", t.AppID, key)
			if prev != nil {
				if prev["title"] != title || prev["content"] != content {
					fail(409, "ANNOUNCEMENT_SUBMISSION_CONFLICT", "提交编号已用于另一条通告")
				}
				m.item = announcementView(prev, true)
				return
			}
			id, m.id = randomHex(16), randomHex(16)
			t.exec(`INSERT INTO game_announcement(id,appid,author_user_id,submission_id,title,content,attempt_id,lease_expires_at,created_at)
                VALUES (?,?,?,?,?,?,?,UTC_TIMESTAMP(3)+INTERVAL 90 SECOND,UTC_TIMESTAMP(3))`, id, t.AppID, uid, key, title, content, m.id)
		} else {
			if t.announcementItem(id)["retryable"] != true {
				fail(409, "ANNOUNCEMENT_STATE_CONFLICT", "通告当前不可重试，请刷新后查看状态")
			}
			m.id = randomHex(16)
			t.exec(`UPDATE game_announcement SET status='pending',attempt_id=?,lease_expires_at=UTC_TIMESTAMP(3)+INTERVAL 90 SECOND
                WHERE appid=? AND id=?`, m.id, t.AppID, id)
		}
		m.item = t.announcementItem(id)
	})
	if m.id != "" {
		status := c.moderate(m, "published")
		// Recheck authority after the network request, and only commit the
		// result if the same unexpired attempt still holds the lease.
		c.tx(func(t *C) {
			t.announcementRoot(uid)
			t.exec(`UPDATE game_announcement SET status=?,attempt_id=NULL,lease_expires_at=NULL,
                published_at=IF(?='published',UTC_TIMESTAMP(3),NULL)
                WHERE appid=? AND id=? AND status='pending' AND attempt_id=? AND lease_expires_at>UTC_TIMESTAMP(3)`,
				status, status, t.AppID, id, m.id)
			m.item = t.announcementItem(id)
		})
	}
	return M{"item": m.item}
}
