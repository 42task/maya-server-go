package main

import (
	"encoding/json"
	"fmt"
	"regexp"
)

// Campaign saves are shared with the original server. Keep the JSON field order
// of its normalized state, since the replay digest covers the serialized bytes.
type campaignScoring struct {
	Points      int64 `json:"points"`
	Combo       int64 `json:"combo"`
	MaxCombo    int64 `json:"maxCombo"`
	Perfects    int64 `json:"perfects"`
	Cleared     int64 `json:"cleared"`
	BossCleared int64 `json:"bossCleared"`
	Attempted   int64 `json:"attempted"`
}

type campaignState struct {
	Version   int64           `json:"version"`
	Seed      int64           `json:"seed"`
	Loop      int64           `json:"loop"`
	Chapter   int64           `json:"chapter"`
	Offset    int64           `json:"offset"`
	Lives     int64           `json:"lives"`
	Score     int64           `json:"score"`
	ScoreRule string          `json:"scoreRule"`
	Scoring   campaignScoring `json:"scoring"`
}

func campaignOrder(seed, loop int64) [9]int {
	state := uint32(2166136261)
	for _, ch := range fmt.Sprintf("chapters:%d:%d", seed, loop) {
		state = (state ^ uint32(ch)) * 16777619
	}
	order := [9]int{0, 1, 2, 3, 4, 5, 6, 7, 8}
	for i := len(order) - 1; i > 0; i-- {
		state = state*1664525 + 1013904223
		j := uint64(state) * uint64(i+1) >> 32
		order[i], order[j] = order[j], order[i]
	}
	return order
}

func campaignChapterSize(seed, loop, chapter int64) int64 {
	order := campaignOrder(seed, loop)
	if loop > 1 && order[0] == campaignOrder(seed, loop-1)[8] {
		order[0], order[1] = order[1], order[0]
	}
	if order[chapter] == 0 {
		return 12
	}
	return 24
}

var campaignMutationID = regexp.MustCompile(`^[a-f0-9]{32}$`)
var fixedCampaignID = regexp.MustCompile(`^ca19f17e31a9e001[a-f0-9]{16}$`)

type campaignUpdate struct {
	Revision int64         `json:"revision"`
	State    campaignState `json:"state"`
}

func parseCampaign(body M) (campaignUpdate, string) {
	invalid := func() { fail(422, "INVALID_CAMPAIGN", "战役存档格式或计分无效") }
	integer := func(v any) int64 {
		val := gameInt(v)
		if val < 0 {
			invalid()
		}
		return val
	}
	id := text(body["mutationId"])
	raw, _ := body["state"].(M)
	score, _ := raw["scoring"].(M)
	if len(body) != 3 || len(raw) != 9 || len(score) != 7 || !campaignMutationID.MatchString(id) {
		invalid()
	}
	state := campaignState{
		Version: integer(raw["version"]), Seed: integer(raw["seed"]), Loop: integer(raw["loop"]),
		Chapter: integer(raw["chapter"]), Offset: integer(raw["offset"]), Lives: integer(raw["lives"]),
		Score: integer(raw["score"]), ScoreRule: text(raw["scoreRule"]),
		Scoring: campaignScoring{
			Points: integer(score["points"]), Combo: integer(score["combo"]), MaxCombo: integer(score["maxCombo"]),
			Perfects: integer(score["perfects"]), Cleared: integer(score["cleared"]),
			BossCleared: integer(score["bossCleared"]), Attempted: integer(score["attempted"]),
		},
	}
	if state.Version != 1 || state.ScoreRule != "cleared-boss-v1" || state.Seed > 0xffffffff ||
		state.Loop < 1 || state.Chapter > 8 || state.Lives < 1 || state.Lives > 4 ||
		state.Offset > campaignChapterSize(state.Seed, state.Loop, state.Chapter) {
		invalid()
	}
	m := state.Scoring
	if state.Score != m.Points || m.Points != m.Cleared+2*m.BossCleared || m.BossCleared > m.Cleared ||
		m.BossCleared > m.Attempted/12 || m.Combo > m.MaxCombo || m.MaxCombo > m.Cleared ||
		m.Cleared > m.Attempted || m.Perfects > m.Cleared-m.BossCleared ||
		(m.Cleared > 0 && m.MaxCombo == 0) || (m.Attempted == m.Cleared && m.Combo != m.Cleared) {
		invalid()
	}
	return campaignUpdate{integer(body["revision"]), state}, id
}

func (c *C) personalStats(userID string) M {
	row := c.one(`SELECT
      (SELECT COUNT(*) FROM game_share_like l WHERE l.owner_id=u.id) AS like_count,
      JSON_UNQUOTE(JSON_EXTRACT(p.snapshot, '$.loop')) AS campaign_loop,
      JSON_UNQUOTE(JSON_EXTRACT(p.snapshot, '$.chapter')) AS campaign_chapter,
      JSON_UNQUOTE(JSON_EXTRACT(p.snapshot, '$.offset')) AS campaign_offset,
      p.last_mutation_id, cr.max_stage_reached,cr.max_cleared,cr.updated_at,w.title_id
      FROM game_user u LEFT JOIN game_campaign_progress p ON p.user_id=u.id AND p.game_id=?
      LEFT JOIN game_campaign_record cr ON cr.user_id=u.id AND cr.game_id=?
      LEFT JOIN game_workshop w ON w.user_id=u.id WHERE u.id=?`, gameID, gameID, userID)
	result := M{"likeCount": num(row["like_count"]), "campaignProgress": nil, "campaignRecord": campaignRecordRow(row)}
	if row["campaign_loop"] != nil && row["campaign_chapter"] != nil && row["campaign_offset"] != nil {
		loop, offset := num(row["campaign_loop"]), num(row["campaign_offset"])
		progress := M{"loop": loop, "chapter": num(row["campaign_chapter"]), "offset": offset}
		if loop == 1 && offset >= 0 && offset <= 19 && fixedCampaignID.MatchString(str(row["last_mutation_id"])) {
			progress["route"] = "fixed-19-v1"
		}
		result["campaignProgress"] = progress
	}
	if gameTitle(str(row["title_id"])) != "" {
		result["hasPublicOutfit"] = true
	}
	return result
}

// Always lock the owner before the credential, as in binding and unlink.
func (c *C) lockCampaignOwner(s Session) {
	owner := c.one("SELECT phone,phone_verified_at FROM game_user WHERE id=? FOR UPDATE", s.UserID)
	session := c.one(`SELECT device_binding_id,rokid_binding_id FROM game_session
      WHERE token_hash=? AND user_id=? AND kind='device' AND revoked_at IS NULL AND expires_at>UTC_TIMESTAMP(3) FOR UPDATE`, s.Hash, s.UserID)
	if owner == nil || session == nil || s.Kind != "device" {
		fail(401, "LOGIN_REQUIRED", "请重新登录或扫码绑定")
	}
	if str(owner["phone"]) == "" || owner["phone_verified_at"] == nil {
		fail(403, "PHONE_REQUIRED", "请先授权微信手机号")
	}
	bound := c.one(`SELECT EXISTS(SELECT 1 FROM game_device_binding WHERE id=? AND user_id=? AND aiui_app_id=?)
           OR EXISTS(SELECT 1 FROM game_rokid_binding WHERE id=? AND user_id=?) AS bound`,
		session["device_binding_id"], s.UserID, gameID, session["rokid_binding_id"], s.UserID)
	if num(bound["bound"]) == 0 {
		fail(403, "DEVICE_REQUIRED", "请先扫码绑定眼镜")
	}
}

func campaignView(row M) M {
	if row == nil {
		return M{"revision": 0, "state": nil, "mutationId": nil, "updatedAt": nil}
	}
	return M{"revision": num(row["revision"]), "state": json.RawMessage(str(row["snapshot"])),
		"mutationId": str(row["last_mutation_id"]), "updatedAt": iso(date(row["updated_at"]))}
}

const campaignSelect = "SELECT * FROM game_campaign_progress WHERE user_id=? AND game_id=?"

func (c *C) loadCampaign() any {
	s, _ := c.account("device")
	c.limit("campaign-read:"+s.UserID, 60, 60)
	var view M
	c.tx(func(t *C) {
		t.lockCampaignOwner(s)
		view = campaignView(t.one(campaignSelect, s.UserID, gameID))
	})
	return view
}

func (c *C) recordWriter(scope string) (Session, bool) {
	s, _ := c.account("device")
	signed := c.verifyDeviceWrite(s, true)
	c.limit(scope+":"+s.UserID, 120, 60)
	return s, signed
}

func (c *C) saveCampaign() any {
	s, signed := c.recordWriter("campaign-save")
	update, id := parseCampaign(c.Body)
	raw, err := json.Marshal(update)
	must(err)
	digest := hash(string(raw))
	snapshot, err := json.Marshal(update.State)
	must(err)
	conflict := func() { fail(409, "CAMPAIGN_CONFLICT", "战役存档已更新，请先读取最新进度") }
	var view M
	c.tx(func(t *C) {
		t.lockCampaignOwner(s)
		t.assertDeviceWrite(s, signed)
		row := t.one(campaignSelect+" FOR UPDATE", s.UserID, gameID)
		if row != nil && str(row["last_mutation_id"]) == id {
			if str(row["last_mutation_hash"]) != digest {
				conflict()
			}
			view = campaignView(row)
			return
		}
		if num(row["revision"]) != update.Revision || update.Revision == gameSafeMax {
			conflict()
		}
		if row != nil {
			t.exec(`UPDATE game_campaign_progress SET revision=?,snapshot=?,last_mutation_id=?,last_mutation_hash=?,updated_at=UTC_TIMESTAMP(3)
                 WHERE user_id=? AND game_id=?`, update.Revision+1, string(snapshot), id, digest, s.UserID, gameID)
		} else {
			t.exec(`INSERT INTO game_campaign_progress(user_id,game_id,revision,snapshot,last_mutation_id,last_mutation_hash,updated_at)
                 VALUES (?,?,1,?,?,?,UTC_TIMESTAMP(3))`, s.UserID, gameID, string(snapshot), id, digest)
		}
		view = campaignView(t.one(campaignSelect, s.UserID, gameID))
	})
	return view
}

func campaignRecordRow(row M) M {
	if row["max_stage_reached"] == nil {
		return nil
	}
	return M{"maxStageReached": num(row["max_stage_reached"]), "maxCleared": num(row["max_cleared"]), "updatedAt": iso(date(row["updated_at"]))}
}

func (c *C) campaignRecord(userID string) M {
	return campaignRecordRow(c.one("SELECT max_stage_reached,max_cleared,updated_at FROM game_campaign_record WHERE user_id=? AND game_id=?", userID, gameID))
}

func (c *C) saveCampaignRecord() any {
	s, signed := c.recordWriter("campaign-record-save")
	stage, cleared := gameInt(c.Body["maxStageReached"]), gameInt(c.Body["maxCleared"])
	if len(c.Body) != 2 || stage < 1 || stage > 40 || stage != cleared+1 {
		fail(422, "INVALID_CAMPAIGN_RECORD", "战役记录须为第1至40关及已通过0至39关")
	}
	var record M
	c.tx(func(t *C) {
		t.lockCampaignOwner(s)
		t.assertDeviceWrite(s, signed)
		t.exec(`INSERT INTO game_campaign_record(user_id,game_id,max_stage_reached,max_cleared,updated_at)
            VALUES (?,?,?,?,UTC_TIMESTAMP(3)) ON DUPLICATE KEY UPDATE
            updated_at=IF(? > max_cleared,UTC_TIMESTAMP(3),updated_at),
            max_stage_reached=GREATEST(max_stage_reached,?),max_cleared=GREATEST(max_cleared,?)`,
			s.UserID, gameID, stage, cleared, cleared, stage, cleared)
		record = t.campaignRecord(s.UserID)
	})
	return record
}

type miniTitle struct{ id, title, unit string }

var gameMiniTitles = []miniTitle{
	{"endless-descent", "是码鸭就下100层", "层"},
	{"endless-flight", "码鸭穿星海", "秒"},
}

func (item miniTitle) view(row M) M {
	view := M{"id": item.id, "title": item.title, "scoreUnit": item.unit, "unlocked": row != nil, "bestScore": nil, "unlockedAt": nil}
	if row != nil {
		view["bestScore"] = num(row["best_score"])
		view["unlockedAt"] = iso(date(row["unlocked_at"]))
	}
	return view
}

func (c *C) minigames(userID string) []M {
	rows := c.query("SELECT minigame_id,best_score,unlocked_at FROM game_minigame_record WHERE user_id=? AND game_id=?", userID, gameID)
	records := make(map[string]M, len(rows))
	for _, row := range rows {
		records[str(row["minigame_id"])] = row
	}
	items := make([]M, 0, len(gameMiniTitles))
	for _, item := range gameMiniTitles {
		items = append(items, item.view(records[item.id]))
	}
	return items
}

func (c *C) saveMinigame() any {
	id := c.R.PathValue("minigameId")
	var item miniTitle
	for _, g := range gameMiniTitles {
		if g.id == id {
			item = g
			break
		}
	}
	if item.id == "" {
		fail(404, "MINIGAME_NOT_FOUND", "小游戏不存在")
	}
	s, signed := c.recordWriter("minigames-record")
	v, ok := c.Body["score"]
	if len(c.Body) != 1 || !ok {
		fail(422, "INVALID_MINIGAME_SCORE", "请仅提交小游戏最高纪录")
	}
	score := gameInt(v)
	if score < 0 || score > 1000000 {
		fail(422, "INVALID_MINIGAME_SCORE", "小游戏成绩须为0至1000000的整数")
	}
	var record M
	c.tx(func(t *C) {
		t.lockCampaignOwner(s)
		t.assertDeviceWrite(s, signed)
		t.exec(`INSERT INTO game_minigame_record(user_id,game_id,minigame_id,best_score,unlocked_at)
            VALUES (?,?,?,?,UTC_TIMESTAMP(3)) ON DUPLICATE KEY UPDATE best_score=GREATEST(best_score,?)`,
			s.UserID, gameID, item.id, score, score)
		record = item.view(t.one(`SELECT best_score,unlocked_at FROM game_minigame_record
            WHERE user_id=? AND game_id=? AND minigame_id=?`, s.UserID, gameID, item.id))
	})
	return record
}
