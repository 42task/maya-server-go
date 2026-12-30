package main

import (
	"strings"
	"time"
)

func (a *App) adminRoutes() {
	a.route("GET", "/admin/player/summary", (*C).adminPlayerSummary)
	a.route("GET", "/admin/overview", (*C).adminOverview)
	a.route("GET", "/admin/statistics", func(c *C) any {
		s := c.admin()
		d := statisticsRange(c.R.URL.Query(), time.Now())
		c.limit("admin-statistics:"+s.UserID, 12, 60)
		return c.adminStatistics(d)
	})
	a.route("GET", "/admin/users", (*C).adminUsers)
	a.route("GET", "/admin/runs", (*C).adminRuns)
	a.route("POST", "/admin/runs/{id}/void", (*C).voidRun)
	a.route("POST", "/admin/sessions/revoke-user", func(c *C) any {
		c.admin()
		id := validID(c.Body["userId"], true)
		c.exec("UPDATE game_session SET revoked_at=UTC_TIMESTAMP(3) WHERE user_id=? AND kind='device' AND revoked_at IS NULL", id)
		return M{"ok": true}
	})
}

func (c *C) adminPlayerSummary() any {
	owner := c.playerCookie()
	if owner == "" {
		owner = c.scoreCookie()
	}
	if owner == "" {
		fail(401, "LOGIN_REQUIRED", "请重新扫码登录")
	}
	if len(c.R.URL.Query()) > 0 {
		fail(422, "INVALID_INPUT", "仅可查看本人记录")
	}
	c.limit("growth:"+owner, 60, 60)
	user := c.user(owner)
	if str(user["phone"]) == "" {
		fail(401, "LOGIN_REQUIRED", "请重新扫码登录")
	}
	growth := c.growth(owner)
	all, week, checkIn := growth["all"].(M), growth["week"].(M), growth["checkIn"].(M)
	return M{"nickname": publicNickname(str(user["nickname"])), "bestScore": all["bestScore"], "runs": all["runs"],
		"activeDays": all["activeDays"], "maxCombo": all["maxCombo"], "bossCleared": all["bossCleared"],
		"week": M{"bestScore": week["bestScore"], "runs": week["runs"], "activeDays": week["activeDays"],
			"days": checkIn["days"], "today": checkIn["today"]}}
}

func (c *C) adminOverview() any {
	s := c.admin()
	overview := c.one(`SELECT
		(SELECT COUNT(*) FROM game_user) AS users,
		(SELECT COUNT(*) FROM game_user WHERE phone IS NOT NULL) AS verifiedUsers,
		(SELECT COUNT(*) FROM (
			SELECT user_id FROM game_rokid_binding
			UNION
			SELECT user_id FROM game_device_binding
			UNION
			SELECT s.user_id FROM game_session s JOIN game_user u ON u.id=s.user_id
			WHERE s.kind='device' AND s.rokid_binding_id IS NULL AND s.device_binding_id IS NULL AND s.revoked_at IS NULL
			  AND s.expires_at>UTC_TIMESTAMP(3) AND u.phone IS NOT NULL AND u.phone_verified_at IS NOT NULL
		) AS bound_owners) AS boundDevices,
		(SELECT COUNT(*) FROM game_run WHERE status IN ('finished','void')) AS submittedRuns`)
	for key, value := range overview {
		overview[key] = num(value)
	}
	overview["insights"] = c.adminInsights(s)
	return overview
}

func (c *C) adminUsers() any {
	c.admin()
	rows := c.query(`SELECT u.*,(SELECT COUNT(*) FROM game_referral r WHERE r.inviter_id=u.id AND r.qualified_at IS NOT NULL)
		 AS invited_count FROM game_user u ORDER BY u.id DESC LIMIT ?`, limitParam(c, 100, 100))
	users := make([]M, 0, len(rows))
	byID := make(map[string]M, len(rows))
	args := []any{gameID}
	for _, row := range rows {
		user := presentUser(row)
		user["invitedCount"], user["createdAt"], user["minigameRecords"] = num(row["invited_count"]), iso(date(row["created_at"])), []M{}
		byID[str(row["id"])] = user
		users = append(users, user)
		args = append(args, row["id"])
	}
	// Read only unlocked records, including zero scores, for the entire page.
	if len(users) > 0 {
		markers := strings.Repeat(",?", len(users)-1)
		records := c.query("SELECT user_id,minigame_id,best_score,unlocked_at FROM game_minigame_record WHERE game_id=? AND user_id IN (?"+markers+")", args...)
		for _, record := range records {
			user := byID[str(record["user_id"])]
			for _, title := range gameMiniTitles {
				if title.id == str(record["minigame_id"]) {
					user["minigameRecords"] = append(user["minigameRecords"].([]M), title.view(record))
					break
				}
			}
		}
	}
	return M{"items": users}
}

func (c *C) adminRuns() any {
	c.admin()
	rows := c.query(`SELECT r.id,r.user_id,u.nickname,r.score,r.status,r.created_at,u.avatar_hash
		FROM game_run r JOIN game_user u ON u.id=r.user_id WHERE r.status IN ('finished','void')
		ORDER BY r.created_at DESC,r.id LIMIT ?`, limitParam(c, 100, 100))
	items := make([]M, 0, len(rows))
	for _, r := range rows {
		userID := str(r["user_id"])
		items = append(items, M{"id": r["id"], "userId": userID, "nickname": r["nickname"], "score": num(r["score"]),
			"status": r["status"], "createdAt": iso(date(r["created_at"])), "avatarUrl": avatarURL(r["avatar_hash"], userID)})
	}
	return M{"items": items}
}

func (c *C) voidRun() any {
	s := c.admin()
	id, reason := validID(c.R.PathValue("id")), field(c.Body["reason"], "作废理由", 256)
	c.tx(func(t *C) {
		owner := t.one("SELECT user_id FROM game_run WHERE id=?", id)
		if owner == nil {
			fail(404, "RUN_NOT_FOUND", "成绩不存在")
		}
		// Serialize with settlement, then recompute best and audit exactly once.
		t.one("SELECT id FROM game_user WHERE id=? FOR UPDATE", owner["user_id"])
		run := t.one("SELECT user_id,game_id,status FROM game_run WHERE id=? FOR UPDATE", id)
		if run["status"] == "void" {
			return
		}
		if run["status"] != "finished" {
			fail(409, "RUN_NOT_FINISHED", "挑战尚未结算")
		}
		t.exec("UPDATE game_run SET status='void' WHERE id=?", id)
		user, game := run["user_id"], run["game_id"]
		best := t.one("SELECT MAX(score) AS score FROM game_run WHERE user_id=? AND game_id=? AND status='finished'", user, game)["score"]
		if best == nil {
			t.exec("DELETE FROM game_best WHERE game_id=? AND user_id=?", game, user)
		} else {
			t.exec("INSERT INTO game_best(game_id,user_id,score) VALUES (?,?,?) ON DUPLICATE KEY UPDATE score=?", game, user, best, best)
		}
		t.exec("INSERT INTO game_admin_audit(actor_session,action,target_id,reason) VALUES (?,'void-run',?,?)", s.Hash, id, reason)
	})
	return M{"ok": true}
}
