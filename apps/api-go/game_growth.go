package main

import (
	"time"
)

func (c *C) cartridges() any {
	s, _ := c.account("mini")
	c.limit("cartridges:"+s.UserID, 60, 60)
	before := cartridgeBefore(c.R.URL.Query(), time.Now())
	const pageSize = 8
	items := make([]M, 0, pageSize)
	var nextBefore any
	c.tx(func(t *C) {
		t.one("SELECT id FROM game_user WHERE id=? FOR SHARE", s.UserID)
		if !t.hasGlassesBinding(s.UserID) {
			gameGlassesRequired()
		}
		rows := t.query(`WITH settled AS (
          SELECT DATE(finished_at + INTERVAL 8 HOUR) AS local_day,max_combo,boss_cleared,score
          FROM game_run WHERE user_id=? AND game_id=? AND status='finished' AND finished_at<?
        ) SELECT DATE_SUB(local_day, INTERVAL WEEKDAY(local_day) DAY) AS monday,
          COUNT(*) AS runs, COUNT(DISTINCT local_day) AS active_days, MAX(max_combo) AS combo,
          SUM(boss_cleared) AS bosses, MAX(score) AS best
          FROM settled GROUP BY monday ORDER BY monday DESC LIMIT ?`, s.UserID, gameID, sqlDate(before), pageSize+1)
		for i, row := range rows {
			if i == pageSize {
				nextBefore = items[i-1]["monday"]
				break
			}
			items = append(items, M{"monday": date(row["monday"]).Format(time.DateOnly),
				"runs": num(row["runs"]), "activeDays": num(row["active_days"]),
				"maxCombo": num(row["combo"]), "bossCleared": min(gameSafeMax, num(row["bosses"])), "bestScore": num(row["best"])})
		}
	})
	return M{"items": items, "nextBefore": nextBefore}
}

// Find the nearest completed week using the covering index. Missing weeks
// require no further queries.
func (c *C) previousWeekBest(userID string, before time.Time) M {
	latest := c.one(`SELECT /*+ INDEX(game_run ix_runs_growth) */ finished_at FROM game_run
        WHERE user_id=? AND game_id=? AND status='finished' AND finished_at<?
        ORDER BY finished_at DESC LIMIT 1`, userID, gameID, sqlDate(before))
	if latest == nil {
		return nil
	}
	start, end := weekWindow(date(latest["finished_at"]))
	best := c.one(`SELECT /*+ INDEX(game_run ix_runs_growth) */ MAX(score) AS best FROM game_run
        WHERE user_id=? AND game_id=? AND status='finished' AND finished_at>=? AND finished_at<?`,
		userID, gameID, sqlDate(start), sqlDate(end))["best"]
	if best == nil {
		return nil
	}
	return M{"monday": start.In(shanghai).Format(time.DateOnly), "bestScore": num(best)}
}

func (c *C) growth(userID string) M { return c.growthAt(userID, time.Now()) }

func (c *C) growthAt(userID string, now time.Time) M {
	start, end := weekWindow(now)
	// The same snapshot drives lifetime totals, weekly totals and the seven
	// daily stamps, including zero-point results and excluding voids.
	const agg = `COUNT(*) AS runs,SUM(cleared) AS cleared,SUM(boss_cleared) AS bosses,
        SUM(perfects) AS perfects,MAX(max_combo) AS combo,MAX(score) AS best`
	rows := c.query(`WITH settled AS (
        SELECT /*+ INDEX(game_run ix_runs_growth) */ finished_at,cleared,boss_cleared,perfects,max_combo,score FROM game_run
        WHERE user_id=? AND game_id=? AND status='finished' AND finished_at IS NOT NULL
      ) SELECT 'all' AS period,`+agg+`, COUNT(DISTINCT DATE(finished_at + INTERVAL 8 HOUR)) AS active_days,0 AS day_mask
        FROM settled
        UNION ALL SELECT 'week' AS period,`+agg+`,0 AS active_days,
          BIT_OR(1 << WEEKDAY(finished_at + INTERVAL 8 HOUR)) AS day_mask
        FROM settled WHERE finished_at>=? AND finished_at<?`, userID, gameID, sqlDate(start), sqlDate(end))
	var days [7]bool
	growth := M{"weekStartsAt": iso(start)}
	for _, row := range rows {
		period := str(row["period"])
		activeDays := num(row["active_days"])
		if period == "week" {
			mask := num(row["day_mask"])
			for i := range days {
				days[i] = mask&(1<<i) != 0
				if days[i] {
					activeDays++
				}
			}
		}
		growth[period] = M{"runs": num(row["runs"]), "activeDays": activeDays, "cleared": min(gameSafeMax, num(row["cleared"])),
			"bossCleared": min(gameSafeMax, num(row["bosses"])), "perfects": min(gameSafeMax, num(row["perfects"])),
			"maxCombo": num(row["combo"]), "bestScore": num(row["best"])}
	}
	growth["checkIn"] = M{"today": int(now.Sub(start) / (24 * time.Hour)), "days": days}
	return growth
}
