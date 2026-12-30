package main

import (
	"crypto/rand"
	"math/big"
	"regexp"
	"strconv"
	"strings"
)

const (
	telegramMaxSeq = 20000
	telegramPage   = 50
	callPath       = "/diezhan/calls/{callId}"
)

var (
	dialNumberRE     = regexp.MustCompile(`^\d{8}$`)
	telegramCursorRE = regexp.MustCompile(`^(0|[1-9]\d{0,4})$`)
	// Unity's action journal has a fixed vocabulary. The relay carries no
	// free-form chat, phone numbers, actor identifiers or coordinates.
	telegramRE = regexp.MustCompile(`^(\d{2,4}):([0-5]\d)｜([一-鿿]{2,16})｜([一-鿿]{2,16})$`)
	placeRE    = regexp.MustCompile(`^(?:(?:海关钟楼|北站|饭店|银行|裁缝铺|珠宝行|舞厅|花铺|茶楼|扇铺|石库门|弄堂口|渡口|火车头|木人桩|收报台|晾衣架|大喇叭|黄包车|封锁线|电车道口)(?:附近|[东南西北]侧)|[西东中]街[南北中]段)$`)
	actionRE   = regexp.MustCompile(`^(?:向对方伸手|挥手招呼街坊|面对来人低头查看|停步回应招呼|转身挥手回应|受惊抬手遮脸|停下张望|` +
		`等候电车通过|等猫让开路口|在路口让行|横过电车轨道|受惊加快脚步|与街坊结伴同行|起步行走|` +
		`停下看表|停下挥手|抬手遮脸|对着木人桩练拳|停下伸手示意|停下等候|停下收听电报|端起茶杯小啜|` +
		`跟着舞曲摇摆|弯腰看猫|抬手挡火花|点头致意|扶帽致意|停步|俯身逗猫|抬手挡住火花|向街坊点头)$`)
)

type telegram struct {
	seq, seconds int64
	body         string
}

func invalidCall() { fail(422, "INVALID_INPUT", "请检查号码或电文格式") }

func callMissing() { fail(404, "CALL_NOT_FOUND", "号码未接通，请核对游戏画面") }

func telegramConflict() { fail(409, "MESSAGE_CONFLICT", "电文顺序或内容不一致") }

func parseTelegrams(body M) []telegram {
	list, ok := body["messages"].([]any)
	if len(body) != 1 || !ok || len(list) > telegramPage {
		invalidCall()
	}
	messages := make([]telegram, len(list))
	for i, raw := range list {
		item, _ := raw.(M)
		seq, ok := item["seq"].(float64)
		if len(item) != 2 || !ok || seq < 1 || seq > telegramMaxSeq || float64(int64(seq)) != seq ||
			i > 0 && int64(seq) != messages[i-1].seq+1 {
			invalidCall()
		}
		line := text(item["text"])
		parts := telegramRE.FindStringSubmatch(line)
		if parts == nil || !placeRE.MatchString(parts[3]) || !actionRE.MatchString(parts[4]) {
			invalidCall()
		}
		messages[i] = telegram{int64(seq), num(parts[1])*60 + num(parts[2]), line}
	}
	return messages
}

func (a *App) callRoutes() {
	a.route("POST", "/diezhan/calls", (*C).newCall)
	a.route("POST", callPath+"/sync", (*C).syncCall)
	a.route("DELETE", callPath, func(c *C) any {
		c.ipLimit("dz-close", 120)
		c.exec("DELETE FROM game_diezhan_call WHERE id=? AND appid=? AND writer_hash=?", c.callID(), c.AppID, c.callWriter())
		return M{"ok": true}
	})
	a.route("POST", "/diezhan/dial", (*C).dialCall)
	a.route("GET", callPath+"/messages", (*C).receiveCall)
	a.route("DELETE", callPath+"/listener", func(c *C) any {
		s, _ := c.account("mini")
		c.limit("dz-leave:"+s.UserID, 20, 60)
		c.exec(`UPDATE game_diezhan_call SET listener_id=NULL,listener_seen_at=NULL
            WHERE id=? AND appid=? AND listener_id=?`, c.callID(), c.AppID, s.UserID)
		return M{"ok": true}
	})
}

func (c *C) callID() string {
	id := c.R.PathValue("callId")
	if !idRE.MatchString(id) {
		callMissing()
	}
	return id
}

func (c *C) callWriter() string {
	raw, ok := strings.CutPrefix(c.R.Header.Get("Authorization"), "Bearer ")
	if !ok || !tokenRE.MatchString(raw) {
		fail(401, "WRITER_REQUIRED", "请重新接线")
	}
	return hash(raw)
}

func (c *C) callExpiry(id string) string {
	return iso(date(c.one("SELECT expires_at FROM game_diezhan_call WHERE id=?", id)["expires_at"]))
}

func (c *C) newCall() any {
	c.ipLimit("dz-create", 30)
	if len(c.Body) != 0 {
		invalidCall()
	}
	for range 6 {
		id, writer := randomHex(16), randomHex(32)
		n, err := rand.Int(rand.Reader, big.NewInt(90_000_000))
		must(err)
		number := strconv.FormatInt(n.Int64()+10_000_000, 10)
		if c.insertUnique(`INSERT INTO game_diezhan_call(id,appid,dial_number,writer_hash,created_at,expires_at)
            VALUES (?,?,?,?,UTC_TIMESTAMP(3),UTC_TIMESTAMP(3)+INTERVAL 45 SECOND)`, id, c.AppID, number, hash(writer)) {
			c.status = 201
			return M{"callId": id, "number": number, "writerToken": writer, "expiresAt": c.callExpiry(id)}
		}
	}
	fail(503, "CALL_BUSY", "线路繁忙，请重试")
	return nil
}

// Serialize simultaneous dials, retries and hangups at the call, not globally.
func (c *C) lockCall(where string, args ...any) M {
	row := c.one(`SELECT id,listener_id,last_seq,game_seconds,expires_at,
        expires_at<=UTC_TIMESTAMP(3) AS expired,
        listener_id IS NOT NULL AND listener_seen_at>UTC_TIMESTAMP(3)-INTERVAL 30 SECOND AS connected
        FROM game_diezhan_call WHERE appid=? AND `+where+" FOR UPDATE", append([]any{c.AppID}, args...)...)
	if row == nil {
		callMissing()
	}
	if num(row["expired"]) != 0 {
		fail(410, "CALL_EXPIRED", "本局已结束，请拨打新号码")
	}
	return row
}

func (c *C) syncCall() any {
	c.ipLimit("dz-sync", 2400)
	key := c.callWriter()
	c.limit("dz-write:"+key, 150, 60)
	id := c.callID()
	batch := parseTelegrams(c.Body)
	var out M
	c.tx(func(t *C) {
		call := t.lockCall("id=? AND writer_hash=?", id, key)
		ack, seconds := num(call["last_seq"]), num(call["game_seconds"])
		if len(batch) > 0 && batch[0].seq <= ack {
			rows := t.query("SELECT seq,body FROM game_diezhan_message WHERE call_id=? AND seq BETWEEN ? AND ? ORDER BY seq",
				id, batch[0].seq, batch[len(batch)-1].seq)
			if len(rows) != min(len(batch), int(ack-batch[0].seq+1)) {
				telegramConflict()
			}
			for i, row := range rows {
				if num(row["seq"]) != batch[i].seq || row["body"] != batch[i].body {
					telegramConflict()
				}
			}
			batch = batch[len(rows):]
		}
		if len(batch) > 0 {
			args := make([]any, 0, len(batch)*3)
			for _, msg := range batch {
				if msg.seq != ack+1 || msg.seconds < seconds {
					telegramConflict()
				}
				ack, seconds = msg.seq, msg.seconds
				args = append(args, id, msg.seq, msg.body)
			}
			t.exec("INSERT INTO game_diezhan_message(call_id,seq,body) VALUES (?,?,?)"+strings.Repeat(",(?,?,?)", len(batch)-1), args...)
		}
		t.exec(`UPDATE game_diezhan_call SET last_seq=?,game_seconds=?,
            expires_at=LEAST(UTC_TIMESTAMP(3)+INTERVAL 45 SECOND,created_at+INTERVAL 4 HOUR) WHERE id=?`, ack, seconds, id)
		out = M{"ack": ack, "connected": num(call["connected"]) == 1, "expiresAt": t.callExpiry(id)}
	})
	return out
}

func (c *C) dialCall() any {
	c.ipLimit("dz-dial", 60)
	s, _ := c.account("mini")
	c.limit("dz-dial:"+s.UserID, 10, 60)
	number := text(c.Body["number"])
	if len(c.Body) != 1 || !dialNumberRE.MatchString(number) {
		invalidCall()
	}
	var out M
	c.tx(func(t *C) {
		if t.one("SELECT id FROM game_user WHERE id=? AND appid=?", s.UserID, t.AppID) == nil {
			callMissing()
		}
		call := t.lockCall("dial_number=?", number)
		if call["listener_id"] != nil && str(call["listener_id"]) != s.UserID {
			fail(409, "LINE_BUSY", "该号码正在通话中")
		}
		t.exec("UPDATE game_diezhan_call SET listener_id=?,listener_seen_at=UTC_TIMESTAMP(3) WHERE id=?", s.UserID, call["id"])
		out = M{"callId": call["id"], "number": number, "expiresAt": iso(date(call["expires_at"]))}
	})
	return out
}

func (c *C) receiveCall() any {
	s, _ := c.account("mini")
	c.limit("dz-read:"+s.UserID, 120, 60)
	var after int64
	if values, ok := c.R.URL.Query()["after"]; ok {
		if len(values) != 1 || !telegramCursorRE.MatchString(values[0]) || num(values[0]) > telegramMaxSeq {
			invalidCall()
		}
		after = num(values[0])
	}
	id := c.callID()
	var out M
	c.tx(func(t *C) {
		call := t.lockCall("id=? AND listener_id=?", id, s.UserID)
		rows := t.query("SELECT seq,body FROM game_diezhan_message WHERE call_id=? AND seq>? ORDER BY seq LIMIT 51", id, after)
		messages := make([]M, min(telegramPage, len(rows)))
		for i := range messages {
			messages[i] = M{"seq": num(rows[i]["seq"]), "text": rows[i]["body"]}
		}
		t.exec("UPDATE game_diezhan_call SET listener_seen_at=UTC_TIMESTAMP(3) WHERE id=?", id)
		out = M{"messages": messages, "hasMore": len(rows) > telegramPage, "expiresAt": iso(date(call["expires_at"]))}
	})
	return out
}
