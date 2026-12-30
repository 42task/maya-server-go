package main

type Session struct {
	Hash, Kind, UserID, AgentDeviceID, ExpiresAt string
	RokidBindingID, DeviceBindingID, GameID      string
	DeviceSigning, RokidMapped                   bool
}

func (s Session) game() string {
	if s.GameID == "" {
		return gameID
	}
	return s.GameID
}

func deviceNullable(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func (c *C) createSession(s Session) {
	if s.Kind != "device" {
		c.insertSession(s)
		return
	}
	// Acquire the owner's row before the session FK insert. Enrollment and
	// the first referral qualification must commit together.
	c.tx(func(t *C) {
		t.one("SELECT id FROM game_user WHERE id=? FOR UPDATE", s.UserID)
		t.insertSession(s)
		if s.game() == gameID {
			t.exec(`UPDATE game_referral r JOIN game_user u ON u.id=r.invitee_id
				SET r.qualified_at=UTC_TIMESTAMP(3)
				WHERE r.invitee_id=? AND r.qualified_at IS NULL
				  AND u.phone IS NOT NULL AND u.phone_verified_at IS NOT NULL`, s.UserID)
		}
	})
}

func (c *C) insertSession(s Session) {
	c.exec(`INSERT INTO game_session(token_hash,kind,user_id,agent_device_id,expires_at,rokid_binding_id,device_binding_id,aiui_app_id)
		VALUES (?,?,?,?,?,?,?,?)`, s.Hash, s.Kind, deviceNullable(s.UserID), deviceNullable(s.AgentDeviceID), sqlDate(date(s.ExpiresAt)),
		deviceNullable(s.RokidBindingID), deviceNullable(s.DeviceBindingID), s.game())
}

func (c *C) session(tokenHash string) *Session {
	r := c.one(`SELECT s.*,sig.binding_id AS signed_binding_id,
		EXISTS (SELECT 1 FROM game_rokid_device d WHERE d.binding_id=s.device_binding_id
		AND d.account_hash IS NOT NULL) AS rokid_mapped
		FROM game_session s LEFT JOIN game_device_signature sig ON sig.binding_id=s.device_binding_id
		WHERE s.token_hash=? AND s.revoked_at IS NULL AND s.expires_at>UTC_TIMESTAMP(3)`, tokenHash)
	if r == nil {
		return nil
	}
	return &Session{Hash: tokenHash, Kind: str(r["kind"]), UserID: str(r["user_id"]), AgentDeviceID: str(r["agent_device_id"]),
		ExpiresAt: iso(date(r["expires_at"])), RokidBindingID: str(r["rokid_binding_id"]), DeviceBindingID: str(r["device_binding_id"]),
		GameID: str(r["aiui_app_id"]), DeviceSigning: r["signed_binding_id"] != nil, RokidMapped: num(r["rokid_mapped"]) != 0}
}

func (c *C) revoke(tokenHash string, signed ...bool) {
	if len(signed) == 0 {
		c.exec("UPDATE game_session SET revoked_at=UTC_TIMESTAMP(3) WHERE token_hash=?", tokenHash)
		return
	}
	c.tx(func(t *C) {
		row := t.one("SELECT user_id,aiui_app_id FROM game_session WHERE token_hash=?", tokenHash)
		if row["user_id"] == nil {
			return
		}
		s := Session{UserID: str(row["user_id"]), GameID: str(row["aiui_app_id"]), Hash: tokenHash}
		t.one("SELECT id FROM game_user WHERE id=? FOR UPDATE", s.UserID)
		t.assertDeviceWrite(s, signed[0])
		t.revoke(tokenHash)
	})
}

// Recheck under the owner's lock in case another request upgraded or
// replaced a binding after the original bearer was authenticated.
func (c *C) assertDeviceWrite(s Session, signed bool) {
	active := c.one(`SELECT sig.binding_id FROM game_session s LEFT JOIN game_device_signature sig ON sig.binding_id=s.device_binding_id
		WHERE s.user_id=? AND s.token_hash=? AND s.kind='device' AND s.aiui_app_id=?
		  AND s.revoked_at IS NULL AND s.expires_at>UTC_TIMESTAMP(3) FOR UPDATE`, s.UserID, s.Hash, s.game())
	if active == nil {
		fail(401, "LOGIN_REQUIRED", "请重新登录或扫码绑定")
	}
	if (active["binding_id"] != nil && !signed) || (s.game() != gameID && active["binding_id"] == nil) {
		signatureRequired()
	}
}

func (c *C) hasGlassesBinding(userID string) bool {
	r := c.one(`SELECT EXISTS (SELECT 1 FROM game_device_binding WHERE user_id=? AND aiui_app_id=?)
		OR EXISTS (SELECT 1 FROM game_rokid_binding WHERE user_id=?) AS bound`, userID, gameID, userID)
	return num(r["bound"]) != 0
}

func (c *C) listBindings(userID, miniHash string) map[string]M {
	q := `SELECT b.aiui_app_id,b.id,s.binding_id,
		EXISTS (SELECT 1 FROM game_rokid_device d WHERE d.binding_id=b.id AND d.account_hash IS NOT NULL) AS rokid_mapped
		FROM game_device_binding b LEFT JOIN game_device_signature s ON s.binding_id=b.id WHERE b.user_id=?`
	args := []any{userID}
	if miniHash != "" {
		// Check the owner, login and selected binding in the same read before a BLE grant.
		q += ` AND EXISTS (SELECT 1 FROM game_session m JOIN game_user u ON u.id=m.user_id
			WHERE m.token_hash=? AND m.kind='mini' AND m.user_id=b.user_id AND u.appid=?
			AND m.revoked_at IS NULL AND m.expires_at>UTC_TIMESTAMP(3)
			AND u.phone IS NOT NULL AND u.phone_verified_at IS NOT NULL)`
		args = append(args, miniHash, c.AppID)
	}
	result := map[string]M{}
	for _, r := range c.query(q, args...) {
		result[str(r["aiui_app_id"])] = r
	}
	return result
}

func (c *C) verifiedRokidOwner(userID string) M {
	user := c.one("SELECT * FROM game_user WHERE id=? FOR UPDATE", userID)
	if str(user["phone"]) == "" || user["phone_verified_at"] == nil {
		fail(403, "PHONE_REQUIRED", "账号尚未授权手机号")
	}
	return user
}

func (c *C) legacyRokid(userID string) M {
	return c.one("SELECT id,account_hash FROM game_rokid_binding WHERE user_id=? FOR UPDATE", userID)
}

func rokidConflict() {
	fail(409, "ROKID_ALREADY_BOUND", "这个微信或乐奇账号已绑定，请先解除原绑定")
}

func rokidNotBound() { fail(404, "ROKID_NOT_BOUND", "当前账号尚未建立乐奇绑定") }

func deviceConflict() {
	fail(409, "DEVICE_ALREADY_BOUND", "眼镜已有绑定，请先在原微信账号解除绑定")
}

func deviceNotBound() { fail(404, "DEVICE_NOT_BOUND", "当前账号尚未建立眼镜绑定") }

// Only translate duplicate binding ownership, preserving all other SQL errors.
func (c *C) deviceInsert(conflict func(), query string, values ...any) {
	if !c.insertUnique(query, values...) {
		conflict()
	}
}

// The caller holds the verified owner's lock. A QR may replace a standalone
// device but cannot remove an existing link to a Rokid account.
func (c *C) replaceDeviceBinding(userID, device, game string, token Session) string {
	if !tokenRE.MatchString(device) {
		fail(422, "INVALID_INPUT", "眼镜设备标识格式无效")
	}
	mapped := c.one(`SELECT 1 FROM game_device_binding b JOIN game_rokid_device d ON d.binding_id=b.id
		WHERE b.user_id=? AND b.aiui_app_id=? AND d.account_hash IS NOT NULL LIMIT 1`, userID, game)
	if mapped != nil || (game == gameID && c.legacyRokid(userID) != nil) {
		rokidConflict()
	}
	owner := c.one("SELECT user_id FROM game_device_binding WHERE device_hash=? AND aiui_app_id=?", device, game)
	if owner != nil && str(owner["user_id"]) != userID {
		deviceConflict()
	}
	c.exec("UPDATE game_session SET revoked_at=UTC_TIMESTAMP(3) WHERE user_id=? AND kind='device' AND aiui_app_id=? AND revoked_at IS NULL", userID, game)
	c.exec("DELETE FROM game_device_binding WHERE user_id=? AND aiui_app_id=?", userID, game)
	id := randomHex(16)
	c.deviceInsert(deviceConflict, "INSERT INTO game_device_binding(id,device_hash,user_id,aiui_app_id) VALUES (?,?,?,?)", id, device, userID, game)
	c.deviceInsert(deviceConflict, "INSERT INTO game_rokid_device(aiui_app_id,device_hash,binding_id) VALUES (?,?,?)", game, device, id)
	token.UserID, token.GameID, token.Kind, token.DeviceBindingID, token.AgentDeviceID = userID, game, "device", id, device
	c.createSession(token)
	return id
}
