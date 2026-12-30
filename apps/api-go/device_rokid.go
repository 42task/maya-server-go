package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"time"
)

func identityConflict() {
	fail(409, "ROKID_ALREADY_BOUND", "账号或眼镜已关联其他身份，请先在原微信解绑")
}

func identityMissing() { fail(404, "ROKID_NOT_BOUND", "请在微信扫码确认首次绑定") }

const rokidCheckURL = "https://rcs.rokid.com/metis/openApi/v1/checkAccountCode"

func (c *C) verifyRokid() string {
	if c.RokidSK == "" {
		fail(503, "ROKID_NOT_CONFIGURED", "乐奇账号绑定服务尚未配置")
	}
	account := field(c.Body["accountId"], "乐奇账号标识", 255)
	code := field(c.Body["accountCode"], "乐奇账号验证凭证", 1024)
	if !c.checkRokidProof(account, code) || !c.reserveNonce("rokid", hash(code), 301) {
		fail(401, "ROKID_VERIFICATION_FAILED", "乐奇账号验证失败，请重新获取验证凭证")
	}
	return hash("rokid-account:" + account)
}

func (c *C) checkRokidProof(account, code string) bool {
	unavailable := func() { fail(502, "ROKID_UNAVAILABLE", "乐奇账号验证服务暂时不可用，请稍后重试") }
	body, err := json.Marshal(M{"accountId": account, "code": code, "developerSk": c.RokidSK})
	must(err)
	ctx, cancel := context.WithTimeout(c.Ctx, 6*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rokidCheckURL, bytes.NewReader(body))
	must(err)
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Transport: c.HTTP.Transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(req)
	if err != nil {
		unavailable()
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		unavailable()
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, 64*1024+1))
	var reply M
	if err != nil || len(raw) > 64*1024 || json.Unmarshal(raw, &reply) != nil {
		unavailable()
	}
	status, ok := reply["code"].(float64)
	if !ok {
		unavailable()
	}
	if status != 1 {
		return false
	}
	data, _ := reply["data"].(M)
	verified, ok := data["checkResult"].(bool)
	if !ok {
		unavailable()
	}
	return verified
}

func (c *C) claimIdentity(userID, account string) {
	legacy := c.one("SELECT user_id FROM game_rokid_binding WHERE account_hash=?", account)
	if legacy != nil && str(legacy["user_id"]) != userID {
		identityConflict()
	}
	owner := c.one("SELECT user_id FROM game_rokid_identity WHERE account_hash=?", account)
	if owner == nil {
		c.deviceInsert(identityConflict, "INSERT INTO game_rokid_identity(account_hash,user_id) VALUES (?,?)", account, userID)
	} else if str(owner["user_id"]) != userID {
		identityConflict()
	}
}

func (c *C) mapRokidDevice(game, device, binding, account string) {
	primary := c.one("SELECT id FROM game_device_binding WHERE aiui_app_id=? AND device_hash=?", game, device)
	if primary != nil && str(primary["id"]) != binding {
		identityConflict()
	}
	if c.one("SELECT 1 FROM game_rokid_device WHERE binding_id=? AND account_hash<>? LIMIT 1", binding, account) != nil {
		identityConflict()
	}
	current := c.one("SELECT binding_id,account_hash FROM game_rokid_device WHERE aiui_app_id=? AND device_hash=?", game, device)
	if current == nil {
		c.deviceInsert(identityConflict, "INSERT INTO game_rokid_device(aiui_app_id,device_hash,binding_id,account_hash) VALUES (?,?,?,?)", game, device, binding, account)
		return
	}
	if str(current["binding_id"]) != binding || (current["account_hash"] != nil && str(current["account_hash"]) != account) {
		identityConflict()
	}
	if current["account_hash"] == nil {
		c.exec("UPDATE game_rokid_device SET account_hash=? WHERE aiui_app_id=? AND device_hash=?", account, game, device)
	}
}

func (c *C) linkRokidDevice() any {
	s := c.bearer("device")
	if s.DeviceBindingID == "" || !s.DeviceSigning || !c.verifyDeviceWrite(s, true) {
		signatureRequired()
	}
	c.limit("rokid-device-link:"+s.DeviceBindingID, 20, 60)
	device, account := c.deviceIdentifier(), c.verifyRokid()
	c.tx(func(t *C) {
		t.verifiedRokidOwner(s.UserID)
		// Recheck the original signed session after the external code exchange.
		active := t.one(`SELECT s.agent_device_id FROM game_session s
			JOIN game_user u ON u.id=s.user_id JOIN game_device_binding b ON b.id=s.device_binding_id
			JOIN game_device_signature sig ON sig.binding_id=b.id
			WHERE s.token_hash=? AND s.kind='device' AND s.user_id=? AND u.appid=? AND b.user_id=u.id
				AND b.id=? AND s.aiui_app_id=? AND b.aiui_app_id=? AND s.revoked_at IS NULL
				AND s.expires_at>UTC_TIMESTAMP(3) FOR UPDATE`, s.Hash, s.UserID, t.AppID, s.DeviceBindingID, s.game(), s.game())
		if active == nil {
			fail(401, "LOGIN_REQUIRED", "原绑定已失效，请重新扫码")
		}
		if str(active["agent_device_id"]) != device {
			identityConflict()
		}
		t.claimIdentity(s.UserID, account)
		t.mapRokidDevice(s.game(), device, s.DeviceBindingID, account)
	})
	return M{"bindingId": s.DeviceBindingID, "deviceBound": true, "rokidBound": true}
}

func (c *C) loginRokidDevice() any {
	game := c.game()
	v, has := c.Body["gameId"]
	q := c.R.URL.Query()["gameId"]
	if (has && v != game) || len(q) > 1 || len(q) == 1 && q[0] != game {
		fail(403, "GAME_MISMATCH", "游戏与接口路径不一致")
	}
	c.ipLimit("rokid-device-login", 30)
	device, account := c.deviceIdentifier(), c.verifyRokid()
	c.limit("rokid-device-login:"+account, 20, 60)
	initial := c.one("SELECT user_id FROM game_rokid_identity WHERE account_hash=?", account)
	if initial == nil {
		identityMissing()
	}
	userID := str(initial["user_id"])
	token, expires := randomHex(32), iso(time.Now().Add(180*24*time.Hour))
	var user M
	var bindingID string
	c.tx(func(t *C) {
		user = t.verifiedRokidOwner(userID)
		// A legacy account-only record cannot bootstrap a signed session.
		source := t.one(`SELECT 1 FROM game_rokid_identity i JOIN game_user u ON u.id=i.user_id
			JOIN game_rokid_device d ON d.account_hash=i.account_hash
			JOIN game_device_binding b ON b.id=d.binding_id AND b.user_id=i.user_id AND b.aiui_app_id=d.aiui_app_id
			JOIN game_device_signature sig ON sig.binding_id=b.id
			WHERE i.account_hash=? AND i.user_id=? AND u.appid=? LIMIT 1`, account, userID, t.AppID)
		if source == nil {
			identityMissing()
		}
		bound := t.activeBinding(userID, game)
		if bound != nil && bound["signing_request"] == nil {
			signatureRequired()
		}
		bindingID = str(bound["id"])
		if bound == nil {
			if game == gameID && t.legacyRokid(userID) != nil {
				identityConflict()
			}
			bindingID = randomHex(16)
			t.deviceInsert(identityConflict, "INSERT INTO game_device_binding(id,device_hash,user_id,aiui_app_id) VALUES (?,?,?,?)",
				bindingID, device, userID, game)
			t.exec("INSERT INTO game_device_signature(binding_id,request_id) VALUES (?,?)", bindingID, randomHex(16))
		}
		t.mapRokidDevice(game, device, bindingID, account)
		t.createSession(Session{Hash: hash(token), ExpiresAt: expires, UserID: userID, GameID: game, Kind: "device", AgentDeviceID: device, DeviceBindingID: bindingID})
	})
	return M{"accessToken": token, "expiresAt": expires, "user": presentUser(user), "deviceBound": true, "rokidBound": true, "bindingId": bindingID,
		"signingKey": hex.EncodeToString(deviceKey(c.MasterKey, bindingID))}
}

// The caller holds the owner's lock and has verified the session. Revoke
// only the selected account, keeping unrelated bindings and the mini session.
func (c *C) unlinkIdentity(userID, account string, canRevokeSigned bool) []M {
	bindings := c.query(`SELECT b.id,b.aiui_app_id FROM game_device_binding b
		WHERE b.user_id=? AND EXISTS (SELECT 1 FROM game_rokid_device d
			WHERE d.binding_id=b.id AND d.account_hash=?) FOR UPDATE`, userID, account)
	legacy := c.one("SELECT id FROM game_rokid_binding WHERE user_id=? AND account_hash=? FOR UPDATE", userID, account)
	if len(bindings) == 0 && legacy == nil {
		identityMissing()
	}
	if len(bindings) > 0 && !canRevokeSigned {
		signatureRequired()
	}
	affected := map[string]bool{}
	unlinked := []M{}
	for _, b := range bindings {
		affected[str(b["aiui_app_id"])] = true
		c.exec(`UPDATE game_session SET revoked_at=UTC_TIMESTAMP(3)
			WHERE user_id=? AND device_binding_id=? AND revoked_at IS NULL`, userID, b["id"])
		c.exec("DELETE FROM game_device_binding WHERE id=? AND user_id=?", b["id"], userID)
		unlinked = append(unlinked, M{"gameId": b["aiui_app_id"], "bindingId": b["id"]})
	}
	if legacy != nil {
		affected[gameID] = true
		c.exec(`UPDATE game_session SET revoked_at=UTC_TIMESTAMP(3)
			WHERE user_id=? AND rokid_binding_id=? AND revoked_at IS NULL`, userID, legacy["id"])
		c.exec("DELETE FROM game_rokid_binding WHERE id=? AND user_id=?", legacy["id"], userID)
	}
	for game := range affected {
		c.exec("DELETE FROM game_secure_device_request WHERE user_id=? AND aiui_app_id=?", userID, game)
		c.exec("DELETE FROM game_secure_device_ticket WHERE user_id=? AND aiui_app_id=?", userID, game)
	}
	c.exec("DELETE FROM game_rokid_identity WHERE account_hash=? AND user_id=?", account, userID)
	return unlinked
}
