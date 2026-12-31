package main

import "database/sql"

// The phone searches the entire index locally, independently of the paged
// device API. Do not select artwork, object names or download credentials.
func (g gbLibrary) controllerList() []M {
	rows := g.query("SELECT c.name,c.sha,c.byte_size,r.console_type FROM "+g.withArtwork()+
		" WHERE c.appid=? AND c.owner_id=? ORDER BY c.updated_at DESC,c.sha LIMIT ?", g.AppID, g.owner, g.capacity())
	games := make([]M, 0, len(rows))
	for _, row := range rows {
		sha := str(row["sha"])
		release := refluxRelease(sha)
		if release != 0 && (g.personal || num(row["byte_size"]) != release) {
			continue
		}
		games = append(games, M{"name": str(row["name"]), "sha": sha, "system": gbVisibleSystem(row, release, true), "personal": g.personal})
	}
	return games
}

func (c *C) gbController() any {
	c.ipLimit("gb-controller", 120)
	s, user := c.account("mini")
	if str(user["phone"]) == "" {
		fail(403, "PHONE_REQUIRED", "请先完成微信手机号授权")
	}
	if len(c.R.URL.Query()) != 0 {
		fail(422, "INVALID_INPUT", "手柄仅显示当前账号的游戏库")
	}
	c.limit("gb-controller:"+s.UserID, 30, 60)

	// Resolve the binding, library ownership and enabled package in one snapshot.
	var bindingID string
	var games []M
	c.txLevel(sql.LevelRepeatableRead, func(t *C) {
		bindingID = t.controllerBinding(s, "pocket-gb")
		games = gbLibrary{t, s.UserID, true}.controllerList()
		root := t.one("SELECT user_id FROM game_admin_authority WHERE appid=? AND active=1", t.AppID)
		if root == nil {
			return
		}
		owner := str(root["user_id"])
		if !t.isAdmin(owner) {
			fail(403, "ADMIN_REQUIRED", "当前微信账号无权登录管理后台")
		}
		if t.one("SELECT 1 FROM gb_package WHERE appid=? AND owner_id=? AND enabled=1 LIMIT 1", t.AppID, owner) == nil {
			return
		}
		mine := make(map[string]bool, len(games))
		for _, g := range games {
			mine[str(g["sha"])] = true
		}
		shared := gbLibrary{t, owner, false}
		for _, g := range shared.controllerList() {
			if !mine[str(g["sha"])] {
				games = append(games, g)
			}
		}
	})
	return M{"bindingId": bindingID, "games": games}
}
