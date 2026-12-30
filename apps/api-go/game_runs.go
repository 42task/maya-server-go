package main

import (
	"context"
	"time"
)

type runMetrics struct {
	Score, Attempted, Cleared, BossCleared, MaxCombo, Perfects, DurationMS int64
}

func readMetrics(body M) runMetrics {
	required := func(key string) int64 {
		n := gameInt(body[key])
		if n < 0 {
			fail(422, "INVALID_SCORE", "成绩字段须为非负整数")
		}
		return n
	}
	m := runMetrics{Score: required("score"), Attempted: required("attempted"), Cleared: required("cleared"),
		MaxCombo: required("maxCombo"), Perfects: required("perfects"), DurationMS: required("durationMs")}
	if v, ok := body["bossCleared"]; ok {
		m.BossCleared = gameInt(v)
		if m.BossCleared < 0 {
			fail(422, "INVALID_SCORE", "Boss过关数须为非负整数")
		}
	}
	if m.Attempted < 1 || m.Cleared > m.Attempted || m.Perfects > m.Cleared || m.MaxCombo > m.Cleared ||
		(m.Cleared > 0 && m.MaxCombo == 0) || m.BossCleared > m.Cleared || m.BossCleared > m.Attempted/12 ||
		m.Score != m.Cleared+2*m.BossCleared {
		fail(422, "INVALID_SCORE", "成绩与闯关记录不一致")
	}
	return m
}

func metricRow(r M) runMetrics {
	return runMetrics{num(r["score"]), num(r["attempted"]), num(r["cleared"]), num(r["boss_cleared"]),
		num(r["max_combo"]), num(r["perfects"]), num(r["duration_ms"])}
}

func (c *C) personalRuns() any {
	s, _ := c.account()
	c.limit("personal-runs:"+s.UserID, 60, 60)
	period := gamePeriod(c.R.URL.Query())
	limit := limitParam(c, 20, 100)
	args := []any{s.UserID, gameID}
	dates := ""
	if period == "week" {
		start, end := weekWindow(time.Now())
		dates = " AND finished_at>=? AND finished_at<?"
		args = append(args, sqlDate(start), sqlDate(end))
	}
	rows := c.query(`SELECT RANK() OVER (ORDER BY score DESC) AS personal_rank,
        id,score,attempted,cleared,boss_cleared,max_combo,perfects,duration_ms,finished_at
        FROM game_run WHERE user_id=? AND game_id=? AND status='finished' AND finished_at IS NOT NULL`+dates+`
        ORDER BY score DESC,finished_at DESC,id ASC LIMIT ?`, append(args, limit)...)
	items := make([]M, 0, len(rows))
	for _, r := range rows {
		m := metricRow(r)
		items = append(items, M{"runId": str(r["id"]), "rank": num(r["personal_rank"]), "finishedAt": iso(date(r["finished_at"])),
			"score": m.Score, "attempted": m.Attempted, "cleared": m.Cleared, "bossCleared": m.BossCleared,
			"maxCombo": m.MaxCombo, "perfects": m.Perfects, "durationMs": m.DurationMS})
	}
	return M{"period": period, "items": items}
}

func (c *C) startRun() any {
	s, _ := c.account("device")
	c.limit("run:"+s.UserID, 20, 60)
	signed := c.verifyDeviceWrite(s, true)
	id := randomHex(16)
	c.tx(func(t *C) {
		t.one("SELECT id FROM game_user WHERE id=? FOR UPDATE", s.UserID)
		t.assertDeviceWrite(s, signed)
		t.exec("INSERT INTO game_run(id,user_id,session_hash,game_id) VALUES (?,?,?,?)", id, s.UserID, s.Hash, gameID)
	})
	return M{"runId": id}
}

// Read one database clock after locking the owner. Both the settlement and the
// weekly result then fall on the same side of Monday midnight in Beijing.
func (c *C) settleRun() any {
	s, _ := c.account("device")
	c.limit("result:"+s.UserID, 30, 60)
	signed := c.verifyDeviceWrite(s, true)
	id := validID(c.R.PathValue("runId"))
	m := readMetrics(c.Body)
	var weekly M
	var start, end time.Time
	c.tx(func(t *C) {
		t.one("SELECT id FROM game_user WHERE id=? FOR UPDATE", s.UserID)
		t.assertDeviceWrite(s, signed)
		row := t.one("SELECT * FROM game_run WHERE id=? AND user_id=? AND session_hash=? FOR UPDATE", id, s.UserID, s.Hash)
		if row == nil {
			fail(404, "RUN_NOT_FOUND", "本次挑战不存在")
		}
		if str(row["status"]) == "void" {
			fail(409, "RUN_VOID", "本次成绩已作废")
		}
		replay := str(row["status"]) == "finished"
		if replay && metricRow(row) != m {
			fail(409, "RESULT_CONFLICT", "本次挑战已经结算")
		}
		now := date(t.one("SELECT UTC_TIMESTAMP(3) AS stamp")["stamp"])
		start, end = weekWindow(now)
		previous := num(t.one(`SELECT MAX(score) AS score FROM game_run
              WHERE user_id=? AND game_id=? AND status='finished' AND finished_at>=? AND finished_at<?`,
			s.UserID, gameID, sqlDate(start), sqlDate(end))["score"])
		best := previous
		if !replay {
			if m.DurationMS > time.Now().UnixMilli()-date(row["created_at"]).UnixMilli()+30000 {
				fail(422, "INVALID_DURATION", "挑战时长无效")
			}
			t.exec(`UPDATE game_run SET status='finished',score=?,attempted=?,cleared=?,boss_cleared=?,
                  max_combo=?,perfects=?,duration_ms=?,finished_at=? WHERE id=?`,
				m.Score, m.Attempted, m.Cleared, m.BossCleared, m.MaxCombo, m.Perfects, m.DurationMS, sqlDate(now), id)
			t.exec("INSERT INTO game_best(game_id,user_id,score) VALUES (?,?,?) ON DUPLICATE KEY UPDATE score=GREATEST(score,?)",
				gameID, s.UserID, m.Score, m.Score)
			best = max(previous, m.Score)
		}
		me := t.rankedScore(s.UserID, "week", start, end)
		weekly = M{"period": "week", "start": iso(start), "end": iso(end), "previousBestScore": previous, "score": best,
			"rank": me["game_rank"], "beatenUsers": num(me["beaten_users"]), "improved": !replay && me != nil && m.Score > previous}
	})
	best := c.one("SELECT score FROM game_best WHERE game_id=? AND user_id=?", gameID, s.UserID)
	me := c.rankedScore(s.UserID, "all", start, end)
	result := M{"runId": id, "score": m.Score, "bestScore": num(best["score"]), "rank": me["game_rank"], "weekly": weekly, "cartridgeSaved": true}
	if hint := c.resultChallenge(s.UserID, id, start, end); hint != nil {
		result["challenge"] = hint
	}
	return result
}

// Settlement has committed. A failed or slow optional challenge lookup must
// not prompt the glasses to retry that write.
func (c *C) resultChallenge(userID, id string, start, end time.Time) (hint M) {
	ctx, cancel := context.WithTimeout(c.Ctx, 250*time.Millisecond)
	defer cancel()
	var kind string
	var goal, score, combo, bosses int64
	err := c.DB.QueryRowContext(ctx, `SELECT /*+ MAX_EXECUTION_TIME(200) */ c.kind,c.goal,
        MAX(r.score) AS best,MAX(r.max_combo) AS combo,LEAST(SUM(r.boss_cleared),9007199254740991) AS bosses
        FROM game_weekly_challenge c
        JOIN game_run settled ON settled.id=? AND settled.user_id=c.user_id AND settled.game_id=? AND settled.status='finished'
          AND settled.finished_at>=c.week_start AND settled.finished_at<?
        JOIN game_run r ON r.user_id=c.user_id AND r.game_id=settled.game_id AND r.status='finished'
          AND r.finished_at>=c.week_start AND r.finished_at<?
        WHERE c.user_id=? AND c.week_start=? AND UTC_TIMESTAMP(3)>=c.week_start AND UTC_TIMESTAMP(3)<?
        GROUP BY c.kind,c.goal`, id, gameID, sqlDate(end), sqlDate(end), userID, sqlDate(start), sqlDate(end)).
		Scan(&kind, &goal, &score, &combo, &bosses)
	if err != nil {
		return nil
	}
	return (challengeTarget{kind, goal}).status(iso(start), M{"bestScore": score, "maxCombo": combo, "bossCleared": bosses})
}
