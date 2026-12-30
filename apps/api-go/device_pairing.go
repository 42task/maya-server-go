package main

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"strings"
	"time"
	"unicode"

	"github.com/redis/go-redis/v9"
	"github.com/skip2/go-qrcode"
)

const pairingTTL = 120 * time.Second

func pairingExpired() { fail(410, "DEVICE_PAIRING_EXPIRED", "绑定申请已失效，请重新发起") }

func pairingChanged() { fail(409, "DEVICE_PAIRING_CHANGED", "绑定状态已变化，请重新发起") }

func (c *C) deviceIdentifier() string {
	raw := text(c.Body["agentDeviceId"])
	id := field(raw, "眼镜设备标识", 255)
	if strings.ContainsFunc(raw, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }) {
		fail(422, "INVALID_INPUT", "眼镜设备标识格式无效")
	}
	return hash("agent-device:" + id)
}

func (c *C) bindingTicketHash() string {
	ticket := field(c.Body["ticket"], "绑定二维码", 64)
	if !tokenRE.MatchString(ticket) {
		fail(422, "INVALID_TICKET", "绑定二维码无效")
	}
	return hash(ticket)
}

func (c *C) consumeLegacyTicket(digest string) string {
	raw, err := c.Redis.GetDel(c.Ctx, "leqi:bind:"+digest).Bytes()
	if err != nil && err != redis.Nil {
		panic(err)
	}
	var ticket struct {
		UserID    string    `json:"userId"`
		ExpiresAt time.Time `json:"expiresAt"`
	}
	if err == redis.Nil || json.Unmarshal(raw, &ticket) != nil || ticket.UserID == "" || !ticket.ExpiresAt.After(time.Now()) {
		fail(410, "TICKET_EXPIRED", "二维码已使用或已过期，请在小程序刷新")
	}
	return ticket.UserID
}

func (c *C) pruneDeviceRequests() {
	c.exec("DELETE FROM game_secure_device_request WHERE expires_at<=UTC_TIMESTAMP(3) LIMIT 100")
	c.exec("DELETE FROM game_secure_device_ticket WHERE expires_at<=UTC_TIMESTAMP(3) LIMIT 100")
}

func (c *C) bindingURL(ticket, game string, secure bool) string {
	url := c.publicOrigin() + "/bind?ticket=" + ticket
	if secure {
		url += "&mode=secure"
	}
	if game != gameID {
		url += "&gameId=" + game
	}
	return url
}

func (c *C) createBinding() any {
	s, user := c.account("mini")
	if str(user["phone"]) == "" {
		fail(403, "PHONE_REQUIRED", "请先完成微信手机号授权")
	}
	c.limit("bind:"+s.UserID, 5, 60)
	secure, ok := c.Body["secure"].(bool)
	if _, present := c.Body["secure"]; present && !ok {
		fail(422, "INVALID_INPUT", "绑定模式无效")
	}
	game := c.game()
	if !secure && (game != gameID || c.RequireSignatures) {
		signatureRequired()
	}
	ticket, expires := randomHex(32), iso(time.Now().Add(pairingTTL))
	url := c.bindingURL(ticket, game, secure)
	png, err := qrcode.Encode(url, qrcode.Medium, 360)
	must(err)
	if secure {
		c.pruneDeviceRequests()
		c.exec("INSERT INTO game_secure_device_ticket(ticket_hash,user_id,expires_at,aiui_app_id) VALUES (?,?,?,?)",
			hash(ticket), s.UserID, sqlDate(date(expires)), game)
	} else {
		record, err := json.Marshal(M{"userId": s.UserID, "expiresAt": expires})
		must(err)
		must(c.Redis.Set(c.Ctx, "leqi:bind:"+hash(ticket), record, pairingTTL).Err())
	}
	return M{"qrText": url, "expiresAt": expires, "qrPngBase64": base64.StdEncoding.EncodeToString(png)}
}

func (c *C) activeBinding(userID, game string) M {
	return c.one(`SELECT b.id,s.request_id AS signing_request FROM game_device_binding b
		LEFT JOIN game_device_signature s ON s.binding_id=b.id WHERE b.user_id=? AND b.aiui_app_id=?`, userID, game)
}

func (c *C) activeDeviceSession(userID, bindingID, tokenHash string) M {
	return c.one(`SELECT expires_at FROM game_session WHERE token_hash=? AND user_id=? AND kind='device'
		AND device_binding_id=? AND revoked_at IS NULL AND expires_at>UTC_TIMESTAMP(3) FOR UPDATE`, tokenHash, userID, bindingID)
}

func (c *C) confirmationCode(userID string) string {
	live := c.query("SELECT confirmation_code FROM game_secure_device_request WHERE user_id=? AND expires_at>UTC_TIMESTAMP(3)", userID)
	if len(live) >= 50 {
		fail(429, "TOO_MANY_REQUESTS", "待确认的绑定过多，请稍后重试")
	}
	codes := map[string]bool{}
	for _, r := range live {
		codes[str(r["confirmation_code"])] = true
	}
	for {
		n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
		must(err)
		code := fmt.Sprintf("%06d", n.Int64())
		if !codes[code] {
			return code
		}
	}
}

func (c *C) createDeviceRequest() any {
	c.ipLimit("secure-device-start", 30)
	device, game := c.deviceIdentifier(), c.game()
	var ticketHash, userID string
	var session Session
	if _, hasTicket := c.Body["ticket"]; hasTicket {
		ticketHash = c.bindingTicketHash()
	} else {
		session = c.bearer("device")
		userID = session.UserID
	}
	c.pruneDeviceRequests()
	if ticketHash != "" {
		r := c.one("SELECT user_id FROM game_secure_device_ticket WHERE ticket_hash=? AND aiui_app_id=?", ticketHash, game)
		userID = str(r["user_id"])
	}
	if userID == "" {
		pairingExpired()
	}
	requestID, claimSecret := randomHex(16), randomHex(32)
	var code string
	var expires time.Time
	c.tx(func(t *C) {
		t.verifiedRokidOwner(userID)
		var baseID string
		if ticketHash != "" {
			ticket := t.one(`SELECT expires_at FROM game_secure_device_ticket
				WHERE ticket_hash=? AND user_id=? AND aiui_app_id=? AND request_id IS NULL AND expires_at>UTC_TIMESTAMP(3) FOR UPDATE`, ticketHash, userID, game)
			if ticket == nil {
				pairingExpired()
			}
			expires = date(ticket["expires_at"])
		} else {
			binding := t.activeBinding(userID, game)
			baseID = str(binding["id"])
			if baseID == "" || baseID != session.DeviceBindingID || session.AgentDeviceID != device || binding["signing_request"] != nil ||
				t.activeDeviceSession(userID, baseID, session.Hash) == nil {
				pairingChanged()
			}
			expires = date(t.one("SELECT DATE_ADD(UTC_TIMESTAMP(3), INTERVAL 120 SECOND) AS expires_at")["expires_at"])
		}
		code = t.confirmationCode(userID)
		t.exec(`INSERT INTO game_secure_device_request
			(id,claim_hash,confirmation_code,ticket_hash,user_id,device_hash,upgrade_session_hash,base_binding_id,expires_at,aiui_app_id)
			VALUES (?,?,?,?,?,?,?,?,?,?)`, requestID, hash(claimSecret), code, deviceNullable(ticketHash), userID, device,
			deviceNullable(session.Hash), deviceNullable(baseID), sqlDate(expires), game)
	})
	return M{"requestId": requestID, "claimSecret": claimSecret, "confirmationCode": code, "expiresAt": iso(expires)}
}

func (c *C) listDeviceRequests() any {
	s, _ := c.account("mini")
	c.limit("secure-device-list:"+s.UserID, 90, 60)
	args := []any{s.UserID, c.game()}
	q := `SELECT r.id,r.confirmation_code,r.expires_at,r.ticket_hash
		FROM game_secure_device_request r LEFT JOIN game_secure_device_ticket t ON t.ticket_hash=r.ticket_hash
		WHERE r.user_id=? AND r.aiui_app_id=? AND r.confirmed_at IS NULL AND r.expires_at>UTC_TIMESTAMP(3)
		 AND (r.ticket_hash IS NULL OR (t.ticket_hash IS NOT NULL AND t.request_id IS NULL))`
	if _, filter := c.Body["ticket"]; filter {
		q += " AND r.ticket_hash=?"
		args = append(args, c.bindingTicketHash())
	}
	items := []M{}
	for _, row := range c.query(q+" ORDER BY r.expires_at DESC,r.id LIMIT 50", args...) {
		kind := "bind"
		if row["ticket_hash"] == nil {
			kind = "upgrade"
		}
		items = append(items, M{"requestId": row["id"], "confirmationCode": row["confirmation_code"], "expiresAt": iso(date(row["expires_at"])), "kind": kind})
	}
	return M{"items": items}
}

func (c *C) confirmDeviceRequest() any {
	s, _ := c.account("mini")
	c.limit("secure-device-confirm:"+s.UserID, 20, 60)
	id, game, userID := validID(c.R.PathValue("requestId")), c.game(), s.UserID
	c.tx(func(t *C) {
		t.verifiedRokidOwner(userID)
		request := t.one(`SELECT * FROM game_secure_device_request
			WHERE id=? AND user_id=? AND aiui_app_id=? AND expires_at>UTC_TIMESTAMP(3) FOR UPDATE`, id, userID, game)
		if request == nil {
			pairingExpired()
		}
		if request["confirmed_at"] != nil {
			return
		}
		binding := t.activeBinding(userID, game)
		if request["ticket_hash"] != nil {
			selection := t.exec(`UPDATE game_secure_device_ticket SET request_id=?
				WHERE ticket_hash=? AND user_id=? AND aiui_app_id=? AND request_id IS NULL AND expires_at>UTC_TIMESTAMP(3)`,
				id, request["ticket_hash"], userID, game)
			n, err := selection.RowsAffected()
			must(err)
			if n != 1 {
				pairingChanged()
			}
		} else if binding == nil || binding["id"] != request["base_binding_id"] || binding["signing_request"] != nil ||
			t.activeDeviceSession(userID, str(binding["id"]), str(request["upgrade_session_hash"])) == nil {
			pairingChanged()
		}
		t.exec(`UPDATE game_secure_device_request SET base_binding_id=?,confirmed_at=UTC_TIMESTAMP(3),
			expires_at=DATE_ADD(UTC_TIMESTAMP(3), INTERVAL 120 SECOND) WHERE id=?`, binding["id"], id)
	})
	return M{"status": "confirmed"}
}

func (c *C) redeemDeviceRequest() any {
	id, game := validID(c.R.PathValue("requestId")), c.game()
	secret := field(c.Body["claimSecret"], "绑定领取凭证", 64)
	if !tokenRE.MatchString(secret) {
		fail(422, "INVALID_INPUT", "绑定领取凭证格式无效")
	}
	claimHash := hash(secret)
	c.ipLimit("secure-device-redeem", 240)
	c.limit("secure-device-redeem:"+id+":"+claimHash, 90, 60)
	var previous Session
	if c.R.Header.Get("Authorization") != "" {
		previous = c.bearer("device")
	}
	token := devicePairingToken(c.MasterKey, id, secret)
	initial := c.one("SELECT user_id FROM game_secure_device_request WHERE id=? AND claim_hash=? AND aiui_app_id=?", id, claimHash, game)
	if initial == nil {
		pairingExpired()
	}
	userID := str(initial["user_id"])
	ret := M{"status": "pending"}
	c.tx(func(t *C) {
		user := t.verifiedRokidOwner(userID)
		req := t.one(`SELECT * FROM game_secure_device_request
			WHERE id=? AND user_id=? AND aiui_app_id=? AND claim_hash=? AND expires_at>UTC_TIMESTAMP(3) FOR UPDATE`,
			id, userID, game, claimHash)
		if req == nil {
			pairingExpired()
		}
		upgrade := req["ticket_hash"] == nil
		if upgrade {
			if previous.Hash != str(req["upgrade_session_hash"]) || previous.UserID != userID {
				pairingChanged()
			}
			token = strings.TrimPrefix(c.R.Header.Get("Authorization"), "Bearer ")
		}
		if req["confirmed_at"] == nil {
			return
		}
		binding := t.activeBinding(userID, game)
		bindingID := str(binding["id"])
		retry := req["binding_id"] != nil
		if retry {
			if bindingID != str(req["binding_id"]) || str(binding["signing_request"]) != id {
				pairingChanged()
			}
		} else if binding["id"] != req["base_binding_id"] || (upgrade && (binding == nil || binding["signing_request"] != nil)) {
			pairingChanged()
		}
		var expires string
		if retry || upgrade {
			active := t.activeDeviceSession(userID, bindingID, hash(token))
			if active == nil {
				pairingChanged()
			}
			expires = iso(date(active["expires_at"]))
		} else {
			expires = iso(time.Now().Add(180 * 24 * time.Hour))
			bindingID = t.replaceDeviceBinding(userID, str(req["device_hash"]), game, Session{Hash: hash(token), ExpiresAt: expires})
		}
		if !retry {
			t.exec("INSERT INTO game_device_signature(binding_id,request_id) VALUES (?,?)", bindingID, id)
			t.exec("UPDATE game_secure_device_request SET binding_id=? WHERE id=?", bindingID, id)
		}
		ret = M{"status": "confirmed", "accessToken": token, "user": presentUser(user), "expiresAt": expires, "deviceBound": true,
			"bindingId": bindingID, "signingKey": hex.EncodeToString(deviceKey(c.MasterKey, bindingID))}
	})
	return ret
}
