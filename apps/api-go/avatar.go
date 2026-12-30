package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"io"
	"log"
	"mime"
	"mime/multipart"
	"regexp"
	"strings"
	"time"
	"unicode/utf16"
)

func (a *App) avatarRoutes() {
	a.route("POST", "/me/avatar/uploads", (*C).startAvatar)
	a.route("POST", "/me/avatar/uploads/{id}/complete", (*C).finishAvatar)
	a.route("POST", "/me/avatar", (*C).multipartAvatar)
	a.route("GET", "/avatars/{filename}", (*C).downloadAvatar)
}

func avatarBusy() { fail(503, "AVATAR_BUSY", "头像处理繁忙，请稍后重试") }

func missingUpload() { fail(404, "AVATAR_UPLOAD_NOT_FOUND", "头像上传不存在，请重新选择") }

func expiredAvatar() { fail(422, "AVATAR_UPLOAD_EXPIRED", "头像上传已过期，请重新选择") }

func (a *App) avatarSlot(uid string) func() {
	a.uploadMu.Lock()
	defer a.uploadMu.Unlock()
	if len(a.uploading) >= 2 || a.uploading[uid] {
		avatarBusy()
	}
	if a.uploading == nil {
		a.uploading = make(map[string]bool)
	}
	a.uploading[uid] = true
	return func() { a.uploadMu.Lock(); delete(a.uploading, uid); a.uploadMu.Unlock() }
}

func avatarName(v any) string {
	if len(utf16.Encode([]rune(text(v)))) > 128 {
		fail(422, "INVALID_NICKNAME", "昵称须为 1–24 个字符")
	}
	return nickname(text(v))
}

func (c *C) avatarOwner(uid string) M {
	owner := c.one("SELECT * FROM game_user WHERE id=? FOR UPDATE", uid)
	if owner == nil {
		fail(401, "LOGIN_REQUIRED", "账号不存在，请重新登录")
	}
	return owner
}

func (c *C) uploadIntent(uid, id string) M {
	row := c.one(`SELECT *,expires_at<=UTC_TIMESTAMP(3) AS expired,lease_until>UTC_TIMESTAMP(3) AS lease_active
  FROM game_avatar_upload_intent WHERE id=? AND user_id=? FOR UPDATE`, id, uid)
	if row == nil || row["object_key"] != "avatar-uploads/"+uid+"/"+id {
		missingUpload()
	}
	return row
}

func (c *C) startAvatar() any {
	s, _ := c.account("mini")
	uid := s.UserID
	c.limit("avatar-upload:"+uid, 5, 60)
	var name any
	if v, ok := c.Body["nickname"]; ok {
		name = avatarName(v)
	}
	size := gameInt(c.Body["size"])
	if size <= 0 {
		fail(422, "INVALID_AVATAR", "头像文件大小无效")
	}
	if size > maxAvatarBytes {
		largeAvatar()
	}
	if !c.Storage {
		avatarOffline()
	}
	c.exec("DELETE FROM game_avatar_upload_intent WHERE expires_at<UTC_TIMESTAMP(3)-INTERVAL 24 HOUR ORDER BY expires_at LIMIT 100")
	id := randomHex(16)
	key := "avatar-uploads/" + uid + "/" + id
	var expires time.Time
	c.tx(func(t *C) {
		t.avatarOwner(uid)
		t.exec(`INSERT INTO game_avatar_upload_intent(id,user_id,object_key,expected_size,nickname,expires_at)
   VALUES (?,?,?,?,?,UTC_TIMESTAMP(3)+INTERVAL 5 MINUTE)`, id, uid, key, size, name)
		expires = date(t.uploadIntent(uid, id)["expires_at"])
	})
	return M{"uploadId": id, "url": avatarOrigin + "/", "formFields": c.avatarForm(key, size, expires), "expiresAt": iso(expires), "maxBytes": maxAvatarBytes}
}

func (c *C) finishAvatar() any {
	s, _ := c.account("mini")
	uid, id := s.UserID, c.R.PathValue("id")
	c.limit("avatar-complete:"+uid, 10, 60)
	if !idRE.MatchString(id) {
		missingUpload()
	}
	if !c.Storage {
		avatarOffline()
	}
	defer c.avatarSlot(uid)()
	var owner, intent M
	lease := randomHex(32)
	c.tx(func(t *C) {
		owner = t.avatarOwner(uid)
		intent = t.uploadIntent(uid, id)
		if intent["status"] == "complete" {
			return
		}
		if num(intent["expired"]) != 0 {
			expiredAvatar()
		}
		if intent["status"] == "processing" && num(intent["lease_active"]) == 1 {
			avatarBusy()
		}
		if t.one(`SELECT id FROM game_avatar_upload_intent WHERE user_id=? AND id<>? AND status='processing' AND lease_until>UTC_TIMESTAMP(3) LIMIT 1`, uid, id) != nil {
			avatarBusy()
		}
		t.exec("UPDATE game_avatar_upload_intent SET status='processing',lease_token=?,lease_until=UTC_TIMESTAMP(3)+INTERVAL 90 SECOND WHERE id=?", lease, id)
	})
	if intent["status"] == "complete" {
		return M{"user": presentUser(owner)}
	}
	defer func() {
		if v := recover(); v != nil {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(c.Ctx), 5*time.Second)
			defer cancel()
			_, _ = c.DB.ExecContext(ctx, `UPDATE game_avatar_upload_intent SET status='pending',lease_token=NULL,lease_until=NULL
   WHERE id=? AND user_id=? AND status='processing' AND lease_token=?`, id, uid, lease)
			panic(v)
		}
	}()
	key := text(intent["object_key"])
	raw := c.avatarObject("GET", key, nil)
	if len(raw) == 0 {
		fail(422, "INVALID_AVATAR", "请先完成头像上传")
	}
	if int64(len(raw)) != num(intent["expected_size"]) {
		fail(422, "INVALID_AVATAR", "头像文件大小不符，请重新选择")
	}
	u := c.publishAvatar(uid, normalizeAvatar(raw), intent["nickname"], id, lease)
	c.removeAvatar(uid, key, true)
	return M{"user": presentUser(u)}
}

// A different random object name for every publication prevents a delayed
// cleanup from deleting a later upload of the same image.
func (c *C) publishAvatar(uid string, data []byte, name any, id, lease string) M {
	salt := make([]byte, 32)
	_, err := rand.Read(salt)
	must(err)
	digest := hash(uid + "\x00" + string(salt) + "\x00" + string(data))
	key := "avatars/" + uid + "/" + digest + ".webp"
	c.avatarObject("PUT", key, data)
	committed := false
	var saved M
	var previous string
	defer func() {
		if !committed || saved["avatar_object_key"] != key {
			c.removeAvatar(uid, key, false)
		}
		if committed && previous != "" && previous != key {
			c.removeAvatar(uid, previous, false)
		}
	}()
	c.tx(func(t *C) {
		owner := t.avatarOwner(uid)
		if id != "" {
			intent := t.uploadIntent(uid, id)
			if intent["status"] == "complete" {
				saved = owner
				return
			}
			if num(intent["expired"]) != 0 {
				expiredAvatar()
			}
			if intent["status"] != "processing" || intent["lease_token"] != lease || num(intent["lease_active"]) != 1 {
				fail(503, "AVATAR_BUSY", "头像处理状态已变化，请稍后重试")
			}
			name = intent["nickname"]
			t.exec("UPDATE game_avatar_upload_intent SET status='complete',completed_at=UTC_TIMESTAMP(3),lease_token=NULL,lease_until=NULL WHERE id=?", id)
		}
		previous = str(owner["avatar_object_key"])
		t.exec("UPDATE game_user SET avatar_hash=?,avatar_object_key=?,nickname=COALESCE(?,nickname) WHERE id=?", digest, key, name, uid)
		saved = t.user(uid)
	})
	committed = true
	return saved
}

func (request *C) removeAvatar(uid, key string, raw bool) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(request.Ctx), 12*time.Second)
	defer cancel()
	c := &C{App: request.App, Ctx: ctx}

	defer func() {
		if recover() != nil {
			log.Print("avatar cleanup postponed")
		}
	}()
	if !objectPath.MatchString(key) {
		return
	}
	if raw {
		if !strings.HasPrefix(key, "avatar-uploads/"+uid+"/") {
			return
		}
	} else {
		if !strings.HasPrefix(key, "avatars/"+uid+"/") {
			return
		}
		var used bool
		c.tx(func(t *C) { used = t.avatarOwner(uid)["avatar_object_key"] == key })
		if used {
			return
		}
	}
	c.avatarObject("DELETE", key, nil)
}

func (c *C) downloadAvatar() any {
	digest, ok := strings.CutSuffix(c.R.PathValue("filename"), ".webp")
	var r M
	if ok && tokenRE.MatchString(digest) {
		r = c.one("SELECT id,avatar_object_key FROM game_user WHERE avatar_hash=? LIMIT 1", digest)
	}
	if r == nil || r["avatar_object_key"] != "avatars/"+str(r["id"])+"/"+digest+".webp" {
		fail(404, "AVATAR_NOT_FOUND", "头像不存在")
	}
	if !c.Storage {
		avatarOffline()
	}
	var data []byte
	func() {
		defer func() {
			if recover() != nil {
				fail(502, "AVATAR_UNAVAILABLE", "头像暂不可用，请稍后重试")
			}
		}()
		data = c.avatarObject("GET", text(r["avatar_object_key"]), nil)
	}()
	if data == nil {
		fail(404, "AVATAR_NOT_FOUND", "头像不存在")
	}
	if !validWebp(data) {
		fail(502, "AVATAR_UNAVAILABLE", "头像暂不可用，请稍后重试")
	}
	c.W.Header().Set("Content-Type", "image/webp")
	c.W.Header().Set("Cache-Control", "public, max-age=300")
	c.W.Write(data)
	return nil
}

var boundaryRE = regexp.MustCompile(`^[0-9A-Za-z'()+_,./:=? -]{1,70}$`)
var boundaryArg = regexp.MustCompile(`(?i)(?:^|;)\s*boundary\s*=`)

func parseUpload(ct string, body []byte) ([]byte, any) {
	typ, params, err := mime.ParseMediaType(ct)
	boundary := params["boundary"]
	if err != nil || typ != "multipart/form-data" || len(boundaryArg.FindAllString(ct, 2)) != 1 || !boundaryRE.MatchString(boundary) || strings.HasSuffix(boundary, " ") {
		invalidAvatar()
	}
	if !bytes.HasPrefix(body, []byte("--"+boundary+"\r\n")) || !bytes.HasSuffix(bytes.TrimSuffix(body, []byte("\r\n")), []byte("\r\n--"+boundary+"--")) {
		invalidAvatar()
	}
	// Enforce limits on the original headers before MIME canonicalization.
	delimiter := []byte("\r\n--" + boundary)
	for off, count := len(boundary)+4, 1; ; count++ {
		stop := bytes.Index(body[off:], []byte("\r\n\r\n"))
		if count > 2 || stop < 0 || stop > 16384 {
			invalidAvatar()
		}
		lines := bytes.Split(body[off:off+stop], []byte("\r\n"))
		if len(lines) > 32 {
			invalidAvatar()
		}
		names := map[string]bool{}
		for _, line := range lines {
			name, _, ok := strings.Cut(string(line), ":")
			name = strings.ToLower(name)
			if !ok || name == "" || strings.TrimSpace(name) != name || names[name] {
				invalidAvatar()
			}
			names[name] = true
		}
		off += stop + 4
		for {
			idx := bytes.Index(body[off:], delimiter)
			if idx < 0 {
				invalidAvatar()
			}
			off += idx + len(delimiter)
			if bytes.HasPrefix(body[off:], []byte("--")) || bytes.HasPrefix(body[off:], []byte("\r\n")) {
				break
			}
		}
		if bytes.HasPrefix(body[off:], []byte("--")) {
			tail := body[off+2:]
			if len(tail) != 0 && !bytes.Equal(tail, []byte("\r\n")) {
				invalidAvatar()
			}
			break
		}
		off += 2
	}
	reader := multipart.NewReader(bytes.NewReader(body), boundary)
	var data []byte
	var name any
	for {
		part, err := reader.NextRawPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			invalidAvatar()
		}
		media, _, _ := mime.ParseMediaType(part.Header.Get("Content-Type"))
		switch part.FormName() {
		case "avatar":
			if data != nil || (part.FileName() == "" && media != "application/octet-stream") {
				invalidAvatar()
			}
			switch media {
			case "image/png", "image/jpeg", "image/webp", "application/octet-stream":
			default:
				unsupportedAvatar()
			}
			switch strings.ToLower(part.Header.Get("Content-Transfer-Encoding")) {
			case "", "7bit", "8bit", "binary":
			default:
				invalidAvatar()
			}
			data, err = io.ReadAll(part)
			if err != nil {
				invalidAvatar()
			}
			if len(data) > maxAvatarBytes {
				largeAvatar()
			}
		case "nickname":
			if name != nil || part.FileName() != "" {
				invalidAvatar()
			}
			b, err := io.ReadAll(io.LimitReader(part, 513))
			if err != nil || len(b) > 512 {
				fail(422, "INVALID_NICKNAME", "昵称须为 1–24 个字符")
			}
			name = avatarName(string(b))
		default:
			invalidAvatar()
		}
	}
	if len(data) == 0 {
		invalidAvatar()
	}
	return data, name
}

func (c *C) multipartAvatar() any {
	s, _ := c.account("mini")
	uid := s.UserID
	c.limit("avatar-upload:"+uid, 5, 60)
	defer c.avatarSlot(uid)()
	if !c.Storage {
		avatarOffline()
	}
	ct := c.R.Header.Get("Content-Type")
	if !strings.HasPrefix(strings.ToLower(ct), "multipart/form-data") {
		fail(415, "UNSUPPORTED_AVATAR_TYPE", "请上传 JPEG、PNG 或 WebP 头像")
	}
	if e := c.R.Header.Get("Content-Encoding"); e != "" && !strings.EqualFold(e, "identity") {
		unsupportedAvatar()
	}
	const maxBody = maxAvatarBytes + 16384
	b, err := io.ReadAll(io.LimitReader(c.R.Body, maxBody+1))
	if err != nil {
		invalidAvatar()
	}
	if len(b) > maxBody {
		largeAvatar()
	}
	data, name := parseUpload(ct, b)
	saved := c.publishAvatar(uid, normalizeAvatar(data), name, "", "")
	return M{"user": presentUser(saved)}
}
