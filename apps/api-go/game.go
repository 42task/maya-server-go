package main

import (
	"math"
	"net/url"
	"regexp"
	"time"
)

const gameSafeMax = 1<<53 - 1

// Keep the clients' JSON number range. In particular, a string with digits
// is never accepted as a counter. All score arithmetic below stays in int64.
func gameInt(v any) int64 {
	n, ok := v.(float64)
	if !ok || n < 0 || n > gameSafeMax || math.Trunc(n) != n {
		return -1
	}
	return int64(n)
}

func (a *App) gameRoutes() {
	game := func(method, path string, handler func(*C) any) {
		a.route(method, "/games/{gameId}/"+path, func(c *C) any {
			c.requireGame()
			return handler(c)
		})
	}
	game("GET", "minigames", func(c *C) any {
		s, _ := c.account()
		c.limit("minigames-read:"+s.UserID, 60, 60)
		return M{"items": c.minigames(s.UserID)}
	})
	game("PUT", "minigames/{minigameId}/record", (*C).saveMinigame)
	game("GET", "campaign-record", func(c *C) any {
		s, _ := c.account()
		c.limit("campaign-record-read:"+s.UserID, 60, 60)
		return M{"record": c.campaignRecord(s.UserID)}
	})
	game("PUT", "campaign-record", (*C).saveCampaignRecord)
	game("GET", "campaign", (*C).loadCampaign)
	game("PUT", "campaign", (*C).saveCampaign)
	game("GET", "cartridges", (*C).cartridges)
	game("GET", "growth", func(c *C) any {
		s, _ := c.account("mini")
		c.limit("growth:"+s.UserID, 60, 60)
		return c.progress(s.UserID, workshopEdit{})
	})
	for _, action := range []string{"room", "challenge", "title", "upgrade"} {
		game("POST", "growth/"+action, func(c *C) any {
			s, _ := c.account("mini")
			c.limit(action+":"+s.UserID, 30, 60)
			return c.progress(s.UserID, readWorkshopEdit(action, c.Body))
		})
	}
	game("GET", "runs", (*C).personalRuns)
	game("POST", "runs", (*C).startRun)
	a.route("POST", "/runs/{runId}/result", (*C).settleRun)
	a.route("GET", "/leaderboard", (*C).gameLeaderboard)
	a.route("POST", "/leaderboard/players/{id}/phone", (*C).gameLeaderboardPhone)
}

func gamePeriod(q url.Values) string {
	if !q.Has("period") {
		return "all"
	}
	p := q.Get("period")
	if len(q["period"]) != 1 || (p != "all" && p != "week") {
		fail(422, "INVALID_PERIOD", "请选择总榜或本周榜")
	}
	return p
}

// Parse a local Monday into the exclusive UTC upper bound of a cartridge page.
func cartridgeBefore(q url.Values, now time.Time) time.Time {
	_, end := weekWindow(now)
	if !q.Has("before") {
		return end
	}
	before, err := time.ParseInLocation(time.DateOnly, q.Get("before"), shanghai)
	if len(q["before"]) != 1 || err != nil || before.Year() < 1000 || before.Weekday() != time.Monday {
		fail(422, "INVALID_BEFORE", "请选择有效的周一日期")
	}
	if before.Before(end) {
		return before.UTC()
	}
	return end
}

func gameGlassesRequired() {
	fail(403, "GLASSES_BINDING_REQUIRED", "请先绑定眼镜再查看工位和周卡带")
}

var gameUserID = regexp.MustCompile(`^[1-9][0-9]{0,19}$`)
