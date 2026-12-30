package main

import (
	"net/url"
	"testing"
	"time"
)

func TestAdminStatisticsRange(t *testing.T) {
	// March 1 midnight in Beijing, leap year.
	now := time.Date(2024, 2, 29, 16, 0, 0, 0, time.UTC)
	if got := statisticsRange(nil, now); got != (reportDates{"2024-02-17", "2024-03-01", "2024-03-01"}) {
		t.Fatal(got)
	}
	for _, bad := range []string{
		"from=2024-02-30", "to=2024-03-02", "from=2024-02-29&to=2024-02-28",
		"from=2024-01-30&to=2024-03-01", "from=2023-12-01&to=2023-12-02", "from=2024-02-29&from=2024-02-29",
	} {
		func() {
			defer func() {
				e, ok := recover().(apiError)
				if !ok || e.Status != 422 || e.Code != "INVALID_STATISTICS_RANGE" {
					t.Errorf("accepted %s", bad)
				}
			}()
			q, _ := url.ParseQuery(bad)
			statisticsRange(q, now)
		}()
	}
}

func TestAdminReportingAndModeration(t *testing.T) {
	f := newDeviceFixture(t)
	c := f.c
	admin, _ := f.mini()
	uid, mini := f.mini()
	newcomer, _ := f.mini()
	now := time.Now().In(shanghai)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, shanghai)
	stamp := func(delta int) time.Time { return today.AddDate(0, 0, delta).UTC() }
	c.exec("INSERT INTO game_admin_authority(appid,user_id,active) VALUES (?,?,1)", c.AppID, admin)
	token, player := randomHex(32), randomHex(32)
	c.createSession(Session{Hash: hash(token), Kind: "admin", UserID: admin, ExpiresAt: iso(now.Add(time.Hour))})
	c.exec("INSERT INTO game_player_browser_session(token_hash,user_id,expires_at) VALUES (?,?,?)", hash(player), uid, now.Add(time.Hour))
	do := func(path, cookie string, body M, expected int) M {
		t.Helper()
		method := "GET"
		if body != nil {
			method = "POST"
		}
		r := deviceTestRequest(c.Origin, method, "/admin/"+path, nil, body)
		r.Header.Set("Cookie", "leqi_admin="+cookie)
		r.Header.Set("Origin", c.Origin)
		return f.do(r, expected)
	}
	for _, id := range []string{uid, newcomer, admin} {
		c.createSession(Session{Kind: "device", Hash: hash(id), UserID: id, ExpiresAt: iso(now.Add(time.Hour))})
	}
	t.Cleanup(func() {
		c.exec("DELETE FROM game_admin_audit WHERE actor_session=?", hash(token))
		c.exec("DELETE FROM game_best WHERE user_id=?", uid)
		c.exec("DELETE FROM game_admin_authority WHERE appid=?", c.AppID)
		c.exec("DELETE FROM game_run WHERE user_id IN (?,?,?)", uid, newcomer, admin)
		c.exec("DELETE FROM game_design_feedback WHERE user_id=? AND parent_id IS NOT NULL", uid)
		c.exec("DELETE FROM game_design_feedback WHERE user_id=?", uid)
		c.exec("DELETE FROM game_share_like WHERE liker_id=?", uid)
	})
	run := func(owner string, day time.Time, score int, status string) string {
		id := randomHex(16)
		c.exec("INSERT INTO game_run(id,user_id,session_hash,game_id,status,score,finished_at) VALUES (?,?,?,?,?,?,?)",
			id, owner, hash(owner), gameID, status, score, day)
		return id
	}
	run(uid, stamp(-10), 0, "finished")
	run(uid, stamp(-9).Add(-time.Millisecond), 1, "finished")
	run(uid, stamp(-9), 2, "finished")
	top := run(uid, stamp(-3), 3, "finished")
	run(admin, stamp(-9), 90, "finished")
	run(newcomer, stamp(-1), 1, "finished")
	started := run(uid, stamp(-2), 0, "started")
	c.exec("INSERT INTO game_best(user_id,game_id,score) VALUES (?,?,3)", uid, gameID)
	c.exec("INSERT INTO game_minigame_record(user_id,game_id,minigame_id,best_score) VALUES (?,?,'endless-flight',0)", uid, gameID)
	for _, achievement := range []string{"debut", "combo"} {
		c.exec("INSERT INTO game_achievement(user_id,achievement_id,unlocked_at) VALUES (?,?,?)", uid, achievement, stamp(-1))
	}
	c.exec("INSERT INTO game_share_like(owner_id,liker_id,created_at) VALUES (?,?,?)", admin, uid, stamp(-1))
	thread := randomHex(16)
	for _, entry := range []M{{"id": thread}, {"id": randomHex(16), "parent": thread}} {
		c.exec(`INSERT INTO game_design_feedback(id,user_id,submission_id,nickname,content,parent_id,status,published_at)
			VALUES (?,?,?,'test','test',?,'approved',?)`, entry["id"], uid, randomHex(16), entry["parent"], stamp(-1))
	}
	do("statistics", player, nil, 401)
	do("player/summary", token, nil, 401)
	do("player/summary?userId="+uid, player, nil, 422)
	playerView := do("player/summary", player, nil, 200)
	if num(playerView["runs"]) != 4 || num(playerView["bestScore"]) != 3 || len(playerView["week"].(M)["days"].([]any)) != 7 {
		t.Fatal("unexpected player summary")
	}
	report := do("statistics", token, nil, 200)
	if num(report["players"]) != 2 || num(report["runs"]) != 5 {
		t.Fatal("distinct user or run count mismatch")
	}
	cohorts := report["retention"].([]any)
	first, recent := cohorts[0].(M), cohorts[1].(M)
	if len(cohorts) != 2 || first["day"] != today.AddDate(0, 0, -10).Format(time.DateOnly) || num(first["d1"]) != 1 || num(first["d7"]) != 1 ||
		num(first["inactive7"]) != 0 || recent["d1"] != nil || recent["inactive7"] != nil {
		t.Fatal("invalid retention", cohorts)
	}
	if num(report["daily"].([]any)[0].(M)["runs"]) != 2 {
		t.Fatal("Beijing day boundary mismatch")
	}
	activity := report["activity"].(M)
	if num(activity["achievements"]) != 2 || num(activity["earners"]) != 1 || num(activity["posts"]) != 1 ||
		num(activity["replies"]) != 1 || num(activity["likes"]) != 1 {
		t.Fatal("activity mismatch", activity)
	}
	c.exec("UPDATE game_design_feedback SET deleted_at=UTC_TIMESTAMP(3) WHERE id=?", thread)
	if num(do("statistics", token, nil, 200)["activity"].(M)["replies"]) != 0 {
		t.Fatal("counted reply on hidden thread")
	}
	overview := do("overview", token, nil, 200)
	insights := overview["insights"].(M)
	if num(insights["newPlayers"]) != 1 || num(insights["returned"]) != 1 || num(insights["yesterday"]) != 1 || num(overview["boundDevices"]) < 1 {
		t.Fatal("unexpected overview")
	}
	found := false
	for _, item := range do("users", token, nil, 200)["items"].([]any) {
		u := item.(M)
		if u["id"] != uid {
			continue
		}
		found = true
		records := u["minigameRecords"].([]any)
		if len(records) != 1 || records[0].(M)["unlocked"] != true || records[0].(M)["bestScore"] != float64(0) || u["phone"] != nil {
			t.Fatal("unexpected admin user fields")
		}
	}
	if !found {
		t.Fatal("user missing from admin list")
	}
	for _, item := range do("runs", token, nil, 200)["items"].([]any) {
		if item.(M)["id"] == started {
			t.Fatal("started run in admin list")
		}
	}
	do("runs/"+started+"/void", token, M{"reason": "test"}, 409)
	for range 2 {
		do("runs/"+top+"/void", token, M{"reason": "test"}, 200)
	}
	if num(c.one("SELECT score FROM game_best WHERE user_id=? AND game_id=?", uid, gameID)["score"]) != 2 ||
		num(c.one("SELECT COUNT(*) n FROM game_admin_audit WHERE actor_session=? AND target_id=?", hash(token), top)["n"]) != 1 {
		t.Fatal("void not idempotent")
	}
	do("sessions/revoke-user", token, M{"userId": uid}, 200)
	if c.session(hash(uid)) != nil || c.session(hash(mini)) == nil {
		t.Fatal("wrong revocation scope")
	}
	c.exec("UPDATE game_admin_authority SET active=0 WHERE appid=?", c.AppID)
	do("overview", token, nil, 401)
}
