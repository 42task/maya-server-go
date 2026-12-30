package main

import (
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

var (
	phonePunctuation = regexp.MustCompile(`[\s\p{Z}()-]`)
	cnPhone          = regexp.MustCompile(`^1\d{10}$`)
	intlPhone        = regexp.MustCompile(`^\+[1-9]\d{6,14}$`)
	publicPhone      = regexp.MustCompile(`[+＋][\s\p{Z}().（）．\p{Pd}]*[1-9１-９](?:[\s\p{Z}().（）．\p{Pd}]*[0-9０-９]){6,14}|[1１][\s\p{Z}().（）．\p{Pd}]*[3-9３-９](?:[\s\p{Z}().（）．\p{Pd}]*[0-9０-９]){9}`)
	avatarID         = regexp.MustCompile(`^[1-9]\d{0,19}$`)
)

func normalizePhone(v string) string {
	v = phonePunctuation.ReplaceAllString(v, "")
	if cnPhone.MatchString(v) {
		return "+86" + v
	}
	if intlPhone.MatchString(v) {
		return v
	}
	return ""
}

func publicNickname(s string) string {
	return publicPhone.ReplaceAllStringFunc(s, func(match string) string {
		digits := strings.Map(func(r rune) rune {
			if r >= '0' && r <= '9' {
				return r
			}
			return -1
		}, norm.NFKC.String(match))
		return "****" + digits[len(digits)-4:]
	})
}

func avatarURL(digest any, uid string) any {
	if !tokenRE.MatchString(text(digest)) || !avatarID.MatchString(uid) {
		return nil
	}
	return avatarOrigin + "/avatars/" + uid + "/" + text(digest) + ".webp"
}

func presentUser(u M) M {
	id := str(u["id"])
	phone := str(u["phone"])
	var masked any
	if phone != "" {
		masked = "****"
		if len(phone) >= 7 {
			masked = phone[:3] + "****" + phone[len(phone)-4:]
		}
	}
	return M{"id": id, "nickname": u["nickname"], "avatarUrl": avatarURL(u["avatar_hash"], id), "phoneVerified": phone != "", "phoneMasked": masked}
}

func nickname(s string) string {
	s = strings.TrimSpace(s)
	if s == "" || utf8.RuneCountInString(s) > 24 || strings.IndexFunc(s, func(r rune) bool { return unicode.Is(unicode.Cc, r) || unicode.Is(unicode.Cf, r) }) >= 0 {
		fail(422, "INVALID_NICKNAME", "昵称须为 1–24 个字符")
	}
	return s
}

func (a *App) accountRoutes() {
	a.route("POST", "/auth/wechat", func(c *C) any {
		c.ipLimit("login", 30)
		openid := c.wechatLogin(field(c.Body["code"], "登录凭证", 256))
		u := c.login(openid, text(c.Body["inviteCode"]))
		token, expires := randomHex(32), iso(time.Now().Add(30*24*time.Hour))
		c.createSession(Session{Hash: hash(token), Kind: "mini", UserID: str(u["id"]), ExpiresAt: expires})
		return M{"accessToken": token, "expiresAt": expires, "user": presentUser(u)}
	})
	a.route("POST", "/auth/phone", func(c *C) any {
		s, _ := c.account("mini")
		c.limit("phone:"+s.UserID, 10, 60)
		phone := c.wechatPhone(field(c.Body["code"], "微信手机号授权凭证", 256))
		c.exec("UPDATE game_user SET phone=?,phone_verified_at=UTC_TIMESTAMP(3) WHERE id=?", phone, s.UserID)
		return M{"user": presentUser(c.user(s.UserID))}
	})
	a.route("PATCH", "/me", func(c *C) any {
		s, _ := c.account("mini")
		c.exec("UPDATE game_user SET nickname=? WHERE id=?", nickname(field(c.Body["nickname"], "昵称", 128)), s.UserID)
		return M{"user": presentUser(c.user(s.UserID))}
	})
	a.route("GET", "/invites", func(c *C) any { s, _ := c.account("mini"); return c.invites(s.UserID) })
	a.route("GET", "/shares/me", func(c *C) any {
		s, _ := c.account("mini")
		return c.shareCard(text(c.invites(s.UserID)["inviteCode"]), s.UserID)
	})
	a.route("GET", "/shares/{shareCode}", func(c *C) any {
		var viewer any
		if c.R.Header.Get("Authorization") != "" {
			s, _ := c.account("mini")
			viewer = s.UserID
		}
		return c.shareCard(c.R.PathValue("shareCode"), viewer)
	})
	a.route("POST", "/shares/{shareCode}/likes", func(c *C) any {
		s, _ := c.account("mini")
		c.limit("share-like:"+s.UserID, 30, 60)
		c.ipLimit("share-like", 120)
		code := c.R.PathValue("shareCode")
		card := c.shareCard(code, s.UserID)
		if card["userId"] == s.UserID {
			fail(422, "SELF_LIKE", "不能给自己的分享卡片点赞")
		}
		c.exec("INSERT INTO game_share_like(owner_id,liker_id,created_at) VALUES (?,?,UTC_TIMESTAMP(3)) ON DUPLICATE KEY UPDATE owner_id=owner_id", card["userId"], s.UserID)
		return c.shareCard(code, s.UserID)
	})
}

func (c *C) login(openid, invite string) M {
	var u M
	c.tx(func(t *C) {
		created := t.insertUnique("INSERT INTO game_user(appid,openid) VALUES (?,?)", c.AppID, openid)
		u = t.one("SELECT * FROM game_user WHERE appid=? AND openid=?", c.AppID, openid)
		if created && idRE.MatchString(invite) {
			owner := t.one("SELECT u.id FROM game_invite_code c JOIN game_user u ON u.id=c.user_id WHERE c.code=? AND u.appid=? AND u.id<>? LIMIT 1", invite, c.AppID, u["id"])
			if owner != nil {
				t.exec("INSERT INTO game_referral(invitee_id,inviter_id) VALUES (?,?)", u["id"], owner["id"])
			}
		}
	})
	return u
}

func (c *C) invites(uid string) M {
	for range 3 {
		c.exec("INSERT INTO game_invite_code(user_id,code) VALUES (?,?) ON DUPLICATE KEY UPDATE user_id=user_id", uid, randomHex(16))
		row := c.one(`SELECT code AS inviteCode,(SELECT COUNT(*) FROM game_referral WHERE inviter_id=? AND qualified_at IS NOT NULL) AS invitedCount FROM game_invite_code WHERE user_id=?`, uid, uid)
		if row != nil {
			return row
		}
	}
	panic("unable to allocate invite code")
}

func (c *C) shareCard(code string, viewer any) M {
	var r M
	if idRE.MatchString(code) {
		r = c.one(`SELECT c.code,u.id,u.nickname,u.avatar_hash,
      (SELECT COUNT(*) FROM game_share_like l WHERE l.owner_id=u.id) AS like_count,
      (SELECT COUNT(*) FROM game_referral r WHERE r.inviter_id=u.id AND r.qualified_at IS NOT NULL) AS invited_count,
      EXISTS (SELECT 1 FROM game_share_like l WHERE l.owner_id=u.id AND l.liker_id=?) AS liked_by_me
      FROM game_invite_code c JOIN game_user u ON u.id=c.user_id WHERE c.code=?
        AND (? IS NULL OR EXISTS (SELECT 1 FROM game_user viewer WHERE viewer.id=? AND viewer.appid=u.appid))`, viewer, code, viewer, viewer)
	}
	if r == nil {
		fail(404, "SHARE_NOT_FOUND", "分享卡片不存在")
	}
	id := str(r["id"])
	return M{"shareCode": code, "userId": id, "nickname": publicNickname(str(r["nickname"])), "avatarUrl": avatarURL(r["avatar_hash"], id), "likeCount": num(r["like_count"]), "invitedCount": num(r["invited_count"]), "likedByMe": num(r["liked_by_me"]) != 0}
}
