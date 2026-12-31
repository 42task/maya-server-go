package main

import (
	"maps"
	"time"
)

func (a *App) deviceRoutes() {
	a.route("GET", "/me/bindings", (*C).myBindings)
	a.scoped("GET", "/me", (*C).myGameProfile)
	a.scoped("POST", "/bindings", (*C).createBinding)
	a.route("POST", "/bindings/claim", func(c *C) any { return c.legacyRokidLogin(true) })
	a.route("POST", "/auth/rokid", func(c *C) any { return c.legacyRokidLogin(false) })
	a.route("POST", "/games/{gameId}/auth/rokid", (*C).loginRokidDevice)
	a.scoped("POST", "/bindings/device/rokid", (*C).linkRokidDevice)
	a.route("POST", "/bindings/device/claim", (*C).legacyDeviceClaim)
	a.scoped("POST", "/bindings/device/pending", (*C).createDeviceRequest)
	a.scoped("POST", "/bindings/device/pending/list", (*C).listDeviceRequests)
	a.scoped("POST", "/bindings/device/pending/{requestId}/confirm", (*C).confirmDeviceRequest)
	a.scoped("POST", "/bindings/device/pending/{requestId}/redeem", (*C).redeemDeviceRequest)
	a.scoped("POST", "/bindings/device/ble-key", (*C).grantBLEKey)
	a.scoped("DELETE", "/bindings/rokid", (*C).unbindRokid)
	a.scoped("DELETE", "/bindings/device", (*C).unbindDevice)
	a.scoped("POST", "/auth/logout", func(c *C) any {
		s := c.bearer("mini", "device")
		if s.Kind == "device" {
			c.revoke(s.Hash, c.verifyDeviceWrite(s))
		} else {
			c.revoke(s.Hash)
		}
		return M{"ok": true}
	})
}

func (c *C) myBindings() any {
	s, _ := c.account("mini")
	bindings := c.listBindings(s.UserID, "")
	legacy := c.one("SELECT id FROM game_rokid_binding WHERE user_id=?", s.UserID)
	items := make([]M, 0, len(games))
	for _, g := range games {
		id := str(g["gameId"])
		b := bindings[id]
		items = append(items, M{"gameId": id, "name": g["name"], "bound": b != nil || (id == gameID && legacy != nil), "signed": b["binding_id"] != nil})
	}
	return M{"items": items}
}

func (c *C) myGameProfile() any {
	s, user := c.account()
	profile := M{"user": presentUser(user)}
	if s.Kind == "device" {
		device, rokid := s.DeviceBindingID != "", s.RokidBindingID != "" || s.RokidMapped
		profile["deviceBound"], profile["rokidBound"], profile["bound"] = device, rokid, device || rokid
		if s.GameID == "storm-coast" {
			profile["sessionKind"], profile["gameId"], profile["signed"] = s.Kind, s.GameID, s.DeviceSigning
		}
		return profile
	}
	game := c.game()
	b := c.listBindings(s.UserID, "")[game]
	signed, mapped := b["binding_id"] != nil, num(b["rokid_mapped"]) != 0
	profile["bound"], profile["deviceBound"], profile["rokidBound"] = b != nil, b != nil, mapped
	if game != gameID {
		profile["gameId"], profile["signed"] = game, signed
		if b != nil {
			profile["bindingId"] = b["id"]
		}
		return profile
	}
	if signed {
		profile["bindingId"], profile["signed"] = b["id"], true
	}
	if b == nil {
		if legacy := c.one("SELECT id FROM game_rokid_binding WHERE user_id=?", s.UserID); legacy != nil {
			profile["rokidBindingId"], profile["rokidBound"], profile["bound"] = legacy["id"], true, true
		}
	}
	maps.Copy(profile, c.personalStats(s.UserID))
	return profile
}

func (c *C) grantBLEKey() any {
	c.ipLimit("ble-key", 120)
	s, user := c.account("mini")
	if len(c.Body) != 0 || len(c.R.URL.Query()) != 0 {
		fail(422, "INVALID_INPUT", "蓝牙密钥仅按当前账号和游戏领取")
	}
	if str(user["phone"]) == "" {
		fail(403, "PHONE_REQUIRED", "请先完成微信手机号授权")
	}
	c.limit("ble-key:"+s.UserID, 10, 60)
	game := c.game()
	id := c.controllerBinding(s, game)
	return M{"gameId": game, "userId": s.UserID, "bindingId": id, "bleKey": deviceBLEKey(c.MasterKey, game, id)}
}

func (c *C) controllerBinding(s Session, game string) string {
	binding := c.listBindings(s.UserID, s.Hash)[game]
	if binding == nil {
		fail(404, "DEVICE_NOT_BOUND", "请先绑定当前游戏的眼镜")
	}
	if binding["binding_id"] == nil {
		signatureRequired()
	}
	return validID(binding["id"])
}

func (c *C) legacyDeviceClaim() any {
	if c.RequireSignatures {
		signatureRequired()
	}
	c.ipLimit("device-claim", 30)
	ticket, device := c.bindingTicketHash(), c.deviceIdentifier()
	userID := c.consumeLegacyTicket(ticket)
	token, expires := randomHex(32), iso(time.Now().Add(180*24*time.Hour))
	var user M
	c.tx(func(t *C) {
		user = t.verifiedRokidOwner(userID)
		if b := t.activeBinding(userID, gameID); b["signing_request"] != nil {
			signatureRequired()
		}
		t.replaceDeviceBinding(userID, device, gameID, Session{Hash: hash(token), ExpiresAt: expires})
	})
	return M{"accessToken": token, "expiresAt": expires, "user": presentUser(user), "deviceBound": true}
}

// The original Rokid flow verifies the provider before consuming a QR.
// Both paths lock the owner first, then the legacy binding.
func (c *C) legacyRokidLogin(claim bool) any {
	if c.RequireSignatures {
		signatureRequired()
	}
	var ticket, userID string
	if claim {
		c.ipLimit("claim", 30)
		ticket = c.bindingTicketHash()
	} else {
		c.ipLimit("rokid-login", 30)
	}
	account := c.verifyRokid()
	if claim {
		userID = c.consumeLegacyTicket(ticket)
	} else {
		start := c.one("SELECT user_id FROM game_rokid_binding WHERE account_hash=?", account)
		if start == nil {
			rokidNotBound()
		}
		userID = str(start["user_id"])
	}
	token, expires := randomHex(32), iso(time.Now().Add(7*24*time.Hour))
	var user M
	c.tx(func(t *C) {
		user = t.verifiedRokidOwner(userID)
		if claim {
			if t.activeBinding(userID, gameID) != nil {
				deviceConflict()
			}
			t.claimIdentity(userID, account)
		}
		existing := t.legacyRokid(userID)
		id := str(existing["id"])
		if claim {
			if existing != nil && str(existing["account_hash"]) != account {
				rokidConflict()
			}
			if existing == nil {
				id = randomHex(16)
				t.deviceInsert(rokidConflict, "INSERT INTO game_rokid_binding(id,account_hash,user_id) VALUES (?,?,?)", id, account, userID)
			}
		} else if str(existing["account_hash"]) != account {
			rokidNotBound()
		}
		t.createSession(Session{Hash: hash(token), UserID: userID, ExpiresAt: expires, Kind: "device", RokidBindingID: id})
	})
	return M{"accessToken": token, "expiresAt": expires, "user": presentUser(user), "rokidBound": true}
}

func (c *C) expectedBindingID(required bool) string {
	values, exists := c.R.URL.Query()["bindingId"]
	if !exists && !required {
		return ""
	}
	if len(values) != 1 {
		fail(404, "NOT_FOUND", "记录不存在")
	}
	return validID(values[0])
}

func (c *C) assertUnlinkSession(s Session, target string, legacy bool) {
	active := c.one(`SELECT kind,rokid_binding_id,device_binding_id FROM game_session WHERE token_hash=? AND user_id=?
		AND revoked_at IS NULL AND expires_at>UTC_TIMESTAMP(3) FOR UPDATE`, s.Hash, s.UserID)
	binding := str(active["device_binding_id"])
	if legacy && binding == "" {
		binding = str(active["rokid_binding_id"])
	}
	if active == nil || active["kind"] != s.Kind || !(s.Kind == "mini" || s.Kind == "device" && binding == target) {
		fail(401, "LOGIN_REQUIRED", "请重新登录或扫码绑定")
	}
}

func (c *C) unbindRokid() any {
	s, _ := c.account()
	signed := c.verifyDeviceWrite(s)
	expected := c.expectedBindingID(false)
	game := c.R.PathValue("gameId")
	target := s.DeviceBindingID
	if target == "" {
		target = s.RokidBindingID
	}
	if s.Kind == "device" && (target == "" || (expected != "" && target != expected)) {
		rokidNotBound()
	}
	if target == "" {
		target = expected
	}
	result := M{"ok": true}
	c.tx(func(t *C) {
		t.one("SELECT id FROM game_user WHERE id=? FOR UPDATE", s.UserID)
		var legacy M
		if game == "" || game == gameID {
			legacy = t.legacyRokid(s.UserID)
		}
		// A mini session without a target can select only the old account-only binding.
		var account string
		if legacy != nil && (target == "" || legacy["id"] == target) {
			account = str(legacy["account_hash"])
		} else if target != "" {
			mapped := t.one(`SELECT d.account_hash FROM game_device_binding b
				JOIN game_rokid_device d ON d.binding_id=b.id WHERE b.user_id=? AND b.id=?
				AND d.account_hash IS NOT NULL AND (? IS NULL OR b.aiui_app_id=?) LIMIT 1`,
				s.UserID, target, deviceNullable(game), deviceNullable(game))
			account = str(mapped["account_hash"])
		}
		if account == "" {
			rokidNotBound()
		}
		t.assertUnlinkSession(s, target, true)
		if ids := t.unlinkIdentity(s.UserID, account, s.Kind == "mini" || signed); len(ids) > 0 {
			result["unlinked"] = ids
		}
	})
	return result
}

func (c *C) unbindDevice() any {
	s, _ := c.account()
	signed := c.verifyDeviceWrite(s)
	scope, hasScope := c.R.URL.Query()["scope"]
	if hasScope && (len(scope) != 1 || scope[0] != "device") {
		fail(422, "INVALID_INPUT", "解绑范围无效")
	}
	game := c.game()
	expected := c.expectedBindingID(s.Kind == "mini" && game != gameID)
	if s.Kind == "device" && s.DeviceBindingID == "" {
		deviceNotBound()
	}
	result := M{"ok": true}
	c.tx(func(t *C) {
		t.one("SELECT id FROM game_user WHERE id=? FOR UPDATE", s.UserID)
		binding := t.one("SELECT id FROM game_device_binding WHERE user_id=? AND aiui_app_id=? FOR UPDATE", s.UserID, game)
		id := str(binding["id"])
		if binding == nil || (expected != "" && expected != id) || (s.Kind == "device" && s.DeviceBindingID != id) {
			deviceNotBound()
		}
		t.assertUnlinkSession(s, id, false)
		if s.Kind == "device" {
			t.assertDeviceWrite(s, signed)
		}
		mapped := t.one("SELECT account_hash FROM game_rokid_device WHERE binding_id=? AND account_hash IS NOT NULL LIMIT 1", id)
		if mapped != nil {
			if hasScope {
				fail(409, "BINDING_CHANGED", "已关联乐奇账号，请刷新后确认解绑范围")
			}
			result["unlinked"] = t.unlinkIdentity(s.UserID, str(mapped["account_hash"]), s.Kind == "mini" || signed)
			return
		}
		t.exec("UPDATE game_session SET revoked_at=UTC_TIMESTAMP(3) WHERE device_binding_id=? AND revoked_at IS NULL", id)
		t.exec("DELETE FROM game_device_binding WHERE id=?", id)
	})
	return result
}
