package main

import (
	"math"
	"regexp"
	"strings"
	"time"
)

var gameAchievements = []struct {
	id, title, rule, key string
	goal                 int64
}{
	{"debut", "开机新鸭", "联网结算", "runs", 1},
	{"combo", "一气呵成", "单局最高连击", "maxCombo", 10},
	{"boss", "首领克星", "累计通过 Boss", "bossCleared", 5},
	{"precise", "精确到帧", "累计完美判定", "perfects", 50},
	{"regular", "一周常客", "累计游玩天数", "activeDays", 7},
	{"builder", "工位设计师", "安装或升级物件", "builds", 3},
	{"sprint", "破百分鸭", "单局最高分", "bestScore", 100},
	{"veteran", "千关老手", "累计过关", "cleared", 1000},
	{"studio", "满配制作人", "安装或升级物件", "builds", 9},
	{"month", "资深打卡鸭", "累计游玩天数", "activeDays", 30},
	{"author", "开帖先锋", "公开发布主题", "author", 1},
	{"neighbor", "热心邻鸭", "公开回复其他玩家的主题", "neighbor", 1},
}

func gameTitle(id string) string {
	for _, a := range gameAchievements {
		if a.id == id {
			return a.title
		}
	}
	return ""
}

var workshopRooms = []M{{"id": "home", "level": 1}, {"id": "orbit", "level": 18}, {"id": "reef", "level": 25}}

func roomLevel(id string) int64 {
	for _, room := range workshopRooms {
		if room["id"] == id {
			return num(room["level"])
		}
	}
	return 0
}

var gameThresholds = []int64{5, 18, 45, 85, 145, 230, 350, 520, 750}

func workshopState(all M, builds string) M {
	points := min(gameSafeMax, num(all["cleared"])+2*num(all["bossCleared"])+5*num(all["activeDays"]))
	level := int64(1 + math.Floor((math.Sqrt(1+8*float64(points)/5)-1)/2))
	earned := 0
	for _, goal := range gameThresholds {
		if points >= goal {
			earned++
		}
	}
	var nextAt any
	if i := max(earned, len(builds)); i < len(gameThresholds) {
		nextAt = gameThresholds[i]
	}
	return M{"builds": builds, "points": points, "level": level, "levelAt": 5 * level * (level + 1) / 2, "earned": earned, "nextAt": nextAt}
}

type challengeTarget struct {
	Kind string
	Goal int64
}

func (target challengeTarget) status(start string, week M) M {
	if target.Kind == "" {
		return nil
	}
	key := map[string]string{"score": "bestScore", "combo": "maxCombo", "boss": "bossCleared"}[target.Kind]
	return M{"kind": target.Kind, "goal": target.Goal, "weekStartsAt": start, "value": num(week[key])}
}

type workshopEdit struct {
	action, room, title, previous, part string
	week                                string
	target                              challengeTarget
	prior                               *challengeTarget // nil for clients without a compare-and-set value
}

var validBuilds = regexp.MustCompile(`^[LSP]{0,9}$`)

func readWorkshopEdit(action string, b M) workshopEdit {
	edit := workshopEdit{action: action}
	switch action {
	case "room":
		edit.room = text(b["room"])
		if roomLevel(edit.room) == 0 {
			fail(422, "INVALID_ROOM", "请选择工位主题")
		}
	case "title":
		v, ok := b["titleId"]
		edit.title = text(v)
		if !ok || (v != nil && gameTitle(edit.title) == "") {
			fail(422, "INVALID_TITLE", "称号不存在")
		}
	case "upgrade":
		prev, ok := b["previous"].(string)
		edit.previous, edit.part = prev, text(b["part"])
		if !ok || !validBuilds.MatchString(prev) || len(edit.part) != 1 || !strings.Contains("LSP", edit.part) {
			fail(422, "INVALID_UPGRADE", "请选择一个工位物件")
		}
	case "challenge":
		invalid := func() { fail(422, "INVALID_CHALLENGE", "请选择本周挑战和有效目标") }
		target := func(obj M) challengeTarget {
			kind, goal := text(obj["kind"]), gameInt(obj["goal"])
			if (kind != "score" && kind != "boss" && kind != "combo") || goal < 1 || goal > 99999 {
				invalid()
			}
			return challengeTarget{kind, goal}
		}
		edit.week = text(b["weekStartsAt"])
		when, err := time.Parse(time.RFC3339Nano, edit.week)
		if err != nil || iso(when) != edit.week {
			invalid()
		}
		kind, ok := b["kind"]
		if !ok {
			invalid()
		}
		if kind != nil {
			edit.target = target(b)
		}
		if prev, ok := b["previous"]; ok {
			edit.prior = &challengeTarget{}
			if prev != nil {
				obj, _ := prev.(M)
				if len(obj) != 2 {
					invalid()
				}
				*edit.prior = target(obj)
			}
		}
	}
	return edit
}

func (e workshopEdit) install(builds string, earned int64) string {
	next := e.previous + e.part
	if strings.HasPrefix(builds, next) {
		return builds
	}
	if e.previous != builds {
		fail(409, "WORKSHOP_CHANGED", "工位已变化，请刷新")
	}
	if strings.Count(builds, e.part) >= 3 {
		fail(409, "ITEM_COMPLETE", "这个物件已满级")
	}
	if earned <= int64(len(builds)) {
		fail(409, "NO_PARTS", "还没有可用零件")
	}
	return next
}

func (e workshopEdit) challenge(saved, growth M) M {
	start, week := str(growth["weekStartsAt"]), growth["week"].(M)
	current := challengeTarget{}
	if saved["kind"] != nil && iso(date(saved["week_start"])) == start {
		current = challengeTarget{str(saved["kind"]), num(saved["goal"])}
	}
	if e.action != "challenge" {
		return current.status(start, week)
	}
	if e.week != start {
		fail(409, "CHALLENGE_WEEK_CHANGED", "已进入新的一周，请刷新后再选择")
	}
	if e.target == current {
		return current.status(start, week)
	}
	if e.prior != nil && *e.prior != current {
		fail(409, "CHALLENGE_CHANGED", "本周目标已变更，请刷新后再选择")
	}
	status := e.target.status(start, week)
	if status != nil && e.target.Goal <= num(status["value"]) {
		fail(409, "CHALLENGE_GOAL_REACHED", "已达到这个目标，请刷新并选择更高目标")
	}
	return status
}

func (c *C) syncAchievements(userID string, all, saved M, builds string) ([]M, []string, map[string]string) {
	unlocked := map[string]string{}
	for _, r := range c.query("SELECT achievement_id,unlocked_at FROM game_achievement WHERE user_id=?", userID) {
		unlocked[str(r["achievement_id"])] = iso(date(r["unlocked_at"]))
	}
	album := make([]M, 0, len(gameAchievements))
	added := []string{}
	var args []any
	var now time.Time
	for _, a := range gameAchievements {
		value := num(all[a.key])
		switch a.key {
		case "builds":
			value = int64(len(builds))
		case "author":
			value = num(saved["has_topic"])
		case "neighbor":
			value = num(saved["has_reply"])
		}
		if unlocked[a.id] == "" && value >= a.goal {
			if now.IsZero() {
				now = date(c.one("SELECT UTC_TIMESTAMP(3) AS stamp")["stamp"])
			}
			added = append(added, a.id)
			args = append(args, userID, a.id, sqlDate(now))
			unlocked[a.id] = iso(now)
		}
		entry := M{"id": a.id, "title": a.title, "rule": a.rule, "goal": a.goal, "value": value, "unlockedAt": nil}
		if stamp, ok := unlocked[a.id]; ok {
			entry["unlockedAt"] = stamp
		}
		album = append(album, entry)
	}
	if len(added) > 0 {
		c.exec("INSERT INTO game_achievement(user_id,achievement_id,unlocked_at) VALUES (?,?,?)"+strings.Repeat(",(?,?,?)", len(added)-1), args...)
	}
	return album, added, unlocked
}

func (c *C) progress(userID string, edit workshopEdit) M {
	var result M
	c.tx(func(t *C) {
		t.one("SELECT id FROM game_user WHERE id=? FOR UPDATE", userID)
		if !t.hasGlassesBinding(userID) {
			if edit.action != "title" || edit.title != "" {
				gameGlassesRequired()
			}
			t.exec("UPDATE game_workshop SET title_id=NULL WHERE user_id=?", userID)
			result = M{"titleId": nil}
			return
		}
		// Start from this account's covering index, holding only its own lock.
		saved := t.one(`SELECT UTC_TIMESTAMP(3) AS stamp,w.builds,w.title_id,w.room,c.week_start,c.kind,c.goal,
            EXISTS (SELECT 1 FROM game_design_feedback f FORCE INDEX (ix_feedback_achievement)
              WHERE f.user_id=u.id AND f.status='approved' AND f.deleted_at IS NULL
                AND f.parent_id IS NULL AND f.published_at IS NOT NULL) AS has_topic,
            EXISTS (SELECT STRAIGHT_JOIN 1 FROM game_design_feedback f FORCE INDEX (ix_feedback_achievement)
              JOIN game_design_feedback p ON p.id=f.parent_id
              JOIN game_user owner ON owner.id=p.user_id AND owner.appid=u.appid
              WHERE f.user_id=u.id AND f.status='approved' AND f.deleted_at IS NULL AND f.published_at IS NOT NULL
                AND f.parent_id IS NOT NULL AND p.user_id<>u.id AND p.parent_id IS NULL
                AND p.status='approved' AND p.deleted_at IS NULL AND p.published_at IS NOT NULL) AS has_reply
            FROM game_user u LEFT JOIN game_workshop w ON w.user_id=u.id
            LEFT JOIN game_weekly_challenge c ON c.user_id=u.id WHERE u.id=?`, userID)
		result = t.growthAt(userID, date(saved["stamp"]))
		all, week := result["all"].(M), result["week"].(M)
		start := date(result["weekStartsAt"])
		challenge := edit.challenge(saved, result)
		if edit.action == "challenge" {
			if challenge == nil {
				t.exec("DELETE FROM game_weekly_challenge WHERE user_id=?", userID)
			} else {
				kind, goal := edit.target.Kind, edit.target.Goal
				t.exec(`INSERT INTO game_weekly_challenge(user_id,week_start,kind,goal) VALUES (?,?,?,?)
                         ON DUPLICATE KEY UPDATE week_start=?,kind=?,goal=?`, userID, sqlDate(start), kind, goal, sqlDate(start), kind, goal)
			}
		}
		builds := str(saved["builds"])
		if edit.action == "upgrade" {
			builds = edit.install(builds, num(workshopState(all, builds)["earned"]))
		}
		album, newlyUnlocked, unlocked := t.syncAchievements(userID, all, saved, builds)
		title := str(saved["title_id"])
		if edit.action == "title" {
			title = edit.title
		}
		var titleID any
		if title != "" && unlocked[title] != "" {
			titleID = title
		} else if edit.action == "title" && title != "" {
			fail(409, "TITLE_LOCKED", "尚未解锁这个称号")
		}
		state := workshopState(all, builds)
		preference := str(saved["room"])
		if preference == "" {
			preference = "home"
		}
		if edit.action == "room" {
			preference = edit.room
		}
		room := preference
		if required := roomLevel(room); required == 0 || num(state["level"]) < required {
			if edit.action == "room" {
				fail(409, "ROOM_LOCKED", "尚未解锁这个工位主题")
			}
			room = "home" // Leave the preference in place if a void temporarily reduced the level.
		}
		if edit.action != "" && edit.action != "challenge" {
			t.exec(`INSERT INTO game_workshop(user_id,builds,title_id,room) VALUES (?,?,?,?)
                     ON DUPLICATE KEY UPDATE builds=?,title_id=?,room=?`, userID, builds, titleID, preference, builds, titleID, preference)
		}
		result["previousWeekBest"] = nil
		if num(week["runs"]) == 0 && num(all["runs"]) >= 3 && challenge == nil {
			result["previousWeekBest"] = t.previousWeekBest(userID, start)
		}
		result["room"], result["rooms"], result["workshop"] = room, workshopRooms, state
		result["titleId"], result["newlyUnlocked"], result["achievements"] = titleID, newlyUnlocked, album
		result["challenge"] = challenge
	})
	return result
}
