package main

import (
	"maps"
	"time"
)

const gameBoardLimit = 50

// Rank the eligible players before applying a limit. A historical staff entry
// stays excluded after revocation. Only an active staff member can opt in to
// seeing their own entry, and only on a private mini-program request.
func gameRankSQL(metric, period string, start, end time.Time, viewer, app any) (string, []any) {
	args := []any{}
	source := ""
	value := "score"
	beaten := ""
	if metric == "score" {
		args = append(args, gameID)
		if period == "week" {
			source = `SELECT user_id,MAX(score) AS score FROM game_run WHERE game_id=? AND status='finished'
                    AND finished_at>=? AND finished_at<? GROUP BY user_id`
			beaten = ",RANK() OVER (ORDER BY score ASC)-1 AS beaten_users"
		} else {
			source = "SELECT user_id,score FROM game_best WHERE game_id=?"
		}
	} else {
		value = "count"
		owner, table, stamp := "owner_id", "game_share_like", "created_at"
		if metric == "invites" {
			owner, table, stamp = "inviter_id", "game_referral", "qualified_at"
		}
		source = "SELECT " + owner + " AS user_id,COUNT(*) AS count FROM " + table + " WHERE " + stamp + " IS NOT NULL"
		if period == "week" {
			source += " AND " + stamp + ">=? AND " + stamp + "<?"
		}
		source += " GROUP BY " + owner
	}
	if period == "week" {
		args = append(args, sqlDate(start), sqlDate(end))
	}
	args = append(args, viewer, app)
	return "WITH scores AS (" + source + `), eligible AS (
        SELECT s.*,a.user_id IS NOT NULL AS is_admin FROM scores s JOIN game_user u ON u.id=s.user_id
        LEFT JOIN game_admin_authority a ON a.user_id=u.id AND a.appid=u.appid
        WHERE a.user_id IS NULL OR (a.user_id=? AND a.appid=? AND a.active=1
            AND u.phone IS NOT NULL AND u.phone_verified_at IS NOT NULL)
        ), ranked AS (SELECT RANK() OVER (ORDER BY ` + value + " DESC) AS game_rank,user_id," + value + ",is_admin" + beaten + " FROM eligible) ", args
}

func (c *C) rankedScore(userID, period string, start, end time.Time) M {
	ranked, args := gameRankSQL("score", period, start, end, nil, nil)
	return c.one(ranked+"SELECT * FROM ranked WHERE user_id=?", append(args, userID)...)
}

func (c *C) gameBoard(s Session, metric, period string, limit int, includeSelf bool) M {
	start, end := weekWindow(time.Now())
	var viewer, app any
	if s.UserID != "" {
		viewer = s.UserID
	}
	if includeSelf {
		app = c.AppID
	}
	ranked, args := gameRankSQL(metric, period, start, end, viewer, app)
	value, title, join, target := "count", "", "", ""
	if metric == "score" {
		value, title, join = "score", ",w.title_id", " LEFT JOIN game_workshop w ON w.user_id=r.user_id"
		if includeSelf {
			target = ",CASE WHEN r.user_id=? THEN (SELECT MIN(h.score) FROM ranked h WHERE h.score>r.score) END AS next_higher_score"
			args = append(args, viewer)
		}
	}
	rows := c.query(ranked+`, positioned AS (
        SELECT r.*,ROW_NUMBER() OVER (ORDER BY r.`+value+` DESC,r.user_id ASC) AS board_position FROM ranked r
        ) SELECT r.*,u.nickname,u.avatar_hash`+title+target+` FROM positioned r JOIN game_user u ON u.id=r.user_id`+join+`
        WHERE r.board_position<=? OR r.user_id=? ORDER BY r.board_position`, append(args, limit, viewer)...)
	board := M{"me": nil, "metric": metric, "period": period}
	weeklyScores := metric == "score" && period == "week"
	if weeklyScores {
		board["window"] = M{"start": iso(start), "end": iso(end)}
	}
	items := make([]M, 0, len(rows))
	for _, r := range rows {
		userID := str(r["user_id"])
		item := M{"rank": num(r["game_rank"]), "userId": userID, "nickname": publicNickname(str(r["nickname"])),
			value: num(r[value]), "avatarUrl": avatarURL(r["avatar_hash"], userID)}
		if id := str(r["title_id"]); gameTitle(id) != "" {
			item["title"], item["outfit"] = gameTitle(id), id
		}
		if num(r["board_position"]) <= int64(limit) {
			items = append(items, item)
		}
		if userID == s.UserID {
			me := maps.Clone(item)
			if weeklyScores {
				me["beatenUsers"] = num(r["beaten_users"])
			}
			board["me"] = me
			if num(r["is_admin"]) == 1 {
				board["privateView"] = true
			}
			if r["next_higher_score"] != nil {
				board["nextHigherScore"] = num(r["next_higher_score"])
			}
		}
	}
	board["items"] = items
	return board
}

func (c *C) gameLeaderboard() any {
	q := c.R.URL.Query()
	if id := q.Get("gameId"); len(q["gameId"]) > 1 || (id != "" && id != gameID) {
		fail(404, "GAME_NOT_FOUND", "游戏不存在")
	}
	period := gamePeriod(q)
	metric := q.Get("metric")
	if !q.Has("metric") {
		metric = "score"
	}
	if len(q["metric"]) > 1 || (metric != "score" && metric != "likes" && metric != "invites") {
		fail(422, "INVALID_METRIC", "请选择成绩榜、点赞榜或邀请榜")
	}
	var s Session
	if c.R.Header.Get("Authorization") != "" {
		s, _ = c.account()
	}
	includeSelf := s.Kind == "mini" && len(q["includeSelf"]) == 1 && q.Get("includeSelf") == "true"
	board := c.gameBoard(s, metric, period, limitParam(c, gameBoardLimit, 100), includeSelf)
	if metric != "likes" && includeSelf && c.isAdmin(s.UserID) {
		board["canCallPlayers"] = true
		if len(q["includeContacts"]) == 1 && q.Get("includeContacts") == "true" {
			items := board["items"].([]M)
			top := items[:min(len(items), gameBoardLimit)]
			ids := make([]string, len(top))
			for i, item := range top {
				ids[i] = str(item["userId"])
			}
			phones := c.leaderboardPhones(s.UserID, ids)
			for i, item := range top {
				if v := phones[ids[i]]; v != "" {
					item["phoneNumber"] = v
				}
			}
		}
	}
	return board
}

func (c *C) gameLeaderboardPhone() any {
	s, _ := c.account("mini")
	if !c.isAdmin(s.UserID) {
		fail(403, "ADMIN_REQUIRED", "只有 Root 可以拨打榜单玩家电话")
	}
	c.limit("leaderboard-phone:"+s.UserID, 10, 60)
	metric, period := text(c.Body["metric"]), text(c.Body["period"])
	if metric != "score" && metric != "invites" {
		fail(422, "INVALID_METRIC", "请选择成绩榜或邀请榜")
	}
	if period != "all" && period != "week" {
		fail(422, "INVALID_PERIOD", "请选择总榜或本周榜")
	}
	target := c.R.PathValue("id")
	if gameUserID.MatchString(target) && target != s.UserID {
		board := c.gameBoard(s, metric, period, gameBoardLimit, true)
		for _, item := range board["items"].([]M) {
			if item["userId"] == target {
				phones := c.leaderboardPhones(s.UserID, []string{target})
				if phones[target] != "" {
					return M{"phoneNumber": phones[target]}
				}
				break
			}
		}
	}
	fail(404, "LEADERBOARD_PLAYER_UNAVAILABLE", "当前榜单玩家暂无可拨打的号码")
	return nil
}
