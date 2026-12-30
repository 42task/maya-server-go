package main

import (
	"database/sql"
	"net/url"
	"time"
)

type reportDates struct{ from, to, today string }

func statisticsRange(q url.Values, now time.Time) reportDates {
	bj := now.In(shanghai)
	today := time.Date(bj.Year(), bj.Month(), bj.Day(), 0, 0, 0, 0, shanghai)
	invalid := func() { fail(422, "INVALID_STATISTICS_RANGE", "请在最近 90 天内选择连续的 1 至 31 天") }
	read := func(key string, fallback time.Time) time.Time {
		values, ok := q[key]
		if !ok {
			return fallback
		}
		if len(values) != 1 {
			invalid()
		}
		v, err := time.ParseInLocation(time.DateOnly, values[0], shanghai)
		if err != nil {
			invalid()
		}
		return v
	}
	from, to := read("from", today.AddDate(0, 0, -13)), read("to", today)
	if from.After(to) || to.After(today) || from.Before(today.AddDate(0, 0, -89)) || to.Sub(from) > 30*24*time.Hour {
		invalid()
	}
	return reportDates{from.Format(time.DateOnly), to.Format(time.DateOnly), today.Format(time.DateOnly)}
}

const reportEligible = `SELECT u.id FROM game_user u
  LEFT JOIN game_admin_authority a ON a.appid=u.appid AND a.user_id=u.id
  WHERE u.appid=? AND a.user_id IS NULL`

// Firsts are historical. Returns can extend past the selected period,
// but an observation is only published after its final Beijing day ends.
const reportRetentionSQL = `
WITH eligible AS (` + reportEligible + `), firsts AS (
  SELECT r.user_id,DATE(MIN(r.finished_at) + INTERVAL 8 HOUR) day_bj
  FROM game_run r JOIN eligible e ON e.id=r.user_id
  WHERE r.game_id=? AND r.status='finished'
  GROUP BY r.user_id HAVING day_bj BETWEEN ? AND ?
), returns_by_player AS (
  SELECT f.day_bj,f.user_id,MAX(r.user_id IS NOT NULL) returned,
    MAX(DATE(r.finished_at + INTERVAL 8 HOUR)=f.day_bj + INTERVAL 1 DAY) d1,
    MAX(DATE(r.finished_at + INTERVAL 8 HOUR)=f.day_bj + INTERVAL 7 DAY) d7
  FROM firsts f LEFT JOIN game_run r ON r.user_id=f.user_id AND r.game_id=? AND r.status='finished'
    AND r.finished_at>=f.day_bj + INTERVAL 1 DAY - INTERVAL 8 HOUR
    AND r.finished_at<f.day_bj + INTERVAL 8 DAY - INTERVAL 8 HOUR
  GROUP BY f.day_bj,f.user_id
)
SELECT /*+ MAX_EXECUTION_TIME(10000) */ day_bj,COUNT(*) players,
  IF(day_bj + INTERVAL 1 DAY < ?,COALESCE(SUM(d1),0),NULL) d1,
  IF(day_bj + INTERVAL 7 DAY < ?,COALESCE(SUM(d7),0),NULL) d7,
  IF(day_bj + INTERVAL 7 DAY < ?,SUM(returned=0),NULL) inactive7
FROM returns_by_player GROUP BY day_bj ORDER BY day_bj`

// ROLLUP gives the distinct player count across days in one query.
const reportRunsSQL = `
WITH eligible AS (` + reportEligible + `)
SELECT /*+ MAX_EXECUTION_TIME(10000) */ DATE(r.finished_at + INTERVAL 8 HOUR) day_bj,
  COUNT(DISTINCT r.user_id) players,COUNT(*) runs
FROM game_run r JOIN eligible e ON e.id=r.user_id
WHERE r.game_id=? AND r.status='finished' AND r.finished_at >= CAST(? AS DATE) - INTERVAL 8 HOUR AND r.finished_at < CAST(? AS DATE) + INTERVAL 16 HOUR
GROUP BY day_bj WITH ROLLUP ORDER BY day_bj`

const reportActivitySQL = `
WITH eligible AS (` + reportEligible + `), actions AS (
  SELECT a.unlocked_at stamp,a.user_id earner,'achievement' kind
  FROM game_achievement a JOIN eligible e ON e.id=a.user_id
  WHERE a.unlocked_at >= CAST(? AS DATE) - INTERVAL 8 HOUR AND a.unlocked_at < CAST(? AS DATE) + INTERVAL 16 HOUR
  UNION ALL
  SELECT f.published_at,NULL,IF(f.parent_id IS NULL,'post','reply')
  FROM game_design_feedback f JOIN eligible e ON e.id=f.user_id
  LEFT JOIN game_design_feedback p ON p.id=f.parent_id
  LEFT JOIN game_user author ON author.id=p.user_id
  WHERE f.status='approved' AND f.deleted_at IS NULL AND f.published_at >= CAST(? AS DATE) - INTERVAL 8 HOUR AND f.published_at < CAST(? AS DATE) + INTERVAL 16 HOUR
    AND (f.parent_id IS NULL OR (p.status='approved' AND p.deleted_at IS NULL AND author.appid=?))
  UNION ALL
  SELECT l.created_at,NULL,'like'
  FROM game_share_like l JOIN eligible e ON e.id=l.liker_id
  JOIN game_user recipient ON recipient.id=l.owner_id AND recipient.appid=?
  WHERE l.created_at >= CAST(? AS DATE) - INTERVAL 8 HOUR AND l.created_at < CAST(? AS DATE) + INTERVAL 16 HOUR
)
SELECT /*+ MAX_EXECUTION_TIME(10000) */ DATE(stamp + INTERVAL 8 HOUR) day_bj,
  COUNT(earner) achievements,COUNT(DISTINCT earner) earners,
  SUM(kind='post') posts,SUM(kind='reply') replies,SUM(kind='like') likes
FROM actions GROUP BY day_bj WITH ROLLUP ORDER BY day_bj`

func reportCounts(rows []M, keys ...string) (M, []M) {
	total, daily := M{}, []M{}
	for _, key := range keys {
		total[key] = int64(0)
	}
	for _, r := range rows {
		item := M{}
		for _, key := range keys {
			item[key] = num(r[key])
		}
		if r["day_bj"] == nil {
			total = item
		} else {
			item["day"] = date(r["day_bj"]).Format(time.DateOnly)
			daily = append(daily, item)
		}
	}
	return total, daily
}

func (c *C) adminStatistics(d reportDates) M {
	// All three views must use the same snapshot, including concurrent voids.
	tx, err := c.DB.BeginTx(c.Ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	must(err)
	defer tx.Rollback()
	t := *c
	t.runner = tx
	runs := t.query(reportRunsSQL, c.AppID, gameID, d.from, d.to)
	cohorts := t.query(reportRetentionSQL, c.AppID, gameID, d.from, d.to, gameID, d.today, d.today, d.today)
	events := t.query(reportActivitySQL, c.AppID, d.from, d.to, d.from, d.to, c.AppID, c.AppID, d.from, d.to)
	must(tx.Commit())
	report, daily := reportCounts(runs, "players", "runs")
	activity, activityDaily := reportCounts(events, "achievements", "earners", "posts", "replies", "likes")
	retention := make([]M, 0, len(cohorts))
	for _, r := range cohorts {
		cohort := M{"day": date(r["day_bj"]).Format(time.DateOnly), "players": num(r["players"])}
		for _, key := range []string{"d1", "d7", "inactive7"} {
			if r[key] == nil {
				cohort[key] = nil
			} else {
				cohort[key] = num(r[key])
			}
		}
		retention = append(retention, cohort)
	}
	report["from"], report["to"], report["daily"], report["retention"] = d.from, d.to, daily, retention
	report["activity"], report["activityDaily"] = activity, activityDaily
	return report
}

func (c *C) adminInsights(s Session) (result any) {
	// Keep basic overview counts available if the detailed report times out
	// or the shared statistics quota is exhausted.
	defer func() {
		if recover() != nil {
			result = nil
		}
	}()
	c.limit("admin-statistics:"+s.UserID, 12, 60)
	d := statisticsRange(nil, time.Now())
	report := c.adminStatistics(d)
	yesterday := date(d.today).AddDate(0, 0, -1).Format(time.DateOnly)
	active := map[string]int64{}
	for _, day := range report["daily"].([]M) {
		active[str(day["day"])] = num(day["players"])
	}
	var players, returned int64
	for _, cohort := range report["retention"].([]M) {
		if cohort["d1"] != nil {
			players += num(cohort["players"])
			returned += num(cohort["d1"])
		}
	}
	return M{"today": active[d.today], "yesterday": active[yesterday], "players": report["players"], "runs": report["runs"],
		"newPlayers": players, "returned": returned}
}
