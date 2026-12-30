package main

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

const gamePath = "/games/" + gameID

type gameTestUser struct{ id, mini, device, binding string }

func addGameTestUser(c *C) gameTestUser {
	id, err := c.exec(`INSERT INTO game_user(appid,openid,phone,phone_verified_at)
                     VALUES (?,?,?,UTC_TIMESTAMP(3))`, c.AppID, randomHex(16), "+12025550123").LastInsertId()
	must(err)
	u := gameTestUser{str(id), randomHex(32), randomHex(32), randomHex(16)}
	c.exec("INSERT INTO game_device_binding(id,user_id,device_hash) VALUES (?,?,?)", u.binding, u.id, randomHex(32))
	expires := iso(time.Now().Add(time.Hour))
	c.createSession(Session{Hash: hash(u.mini), Kind: "mini", UserID: u.id, ExpiresAt: expires})
	c.createSession(Session{Hash: hash(u.device), Kind: "device", UserID: u.id, ExpiresAt: expires, DeviceBindingID: u.binding})
	return u
}

func (a *App) gameTestCall(method, path, token string, body M) (int, M) {
	var data []byte
	if body != nil {
		b, e := json.Marshal(body)
		must(e)
		data = b
	}
	r := httptest.NewRequest(method, "/api/v1"+path, bytes.NewReader(data))
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	a.handler().ServeHTTP(w, r)
	var result M
	must(json.Unmarshal(w.Body.Bytes(), &result))
	return w.Code, result
}

func (a *App) gameExpect(t *testing.T, want int, method, path, token string, body M) M {
	t.Helper()
	code, result := a.gameTestCall(method, path, token, body)
	if code != want {
		t.Fatalf("%s %s: want %d, got %d (%v)", method, path, want, code, result["error"])
	}
	return result
}

func TestGameStorageIntegration(t *testing.T) {
	a := testApp(t)
	c := testContext(a)
	u := addGameTestUser(c)
	v := addGameTestUser(c)
	path := gamePath + "/campaign"
	if a.gameExpect(t, 200, "GET", path, u.device, nil)["state"] != nil {
		t.Fatal("nonempty campaign")
	}
	a.gameExpect(t, 401, "GET", path, u.mini, nil)
	body := gameCampaignBody()
	stale := gameCampaignBody()
	stale["mutationId"] = randomHex(16)
	var wg sync.WaitGroup
	var codes [2]int
	for i, b := range []M{body, stale} {
		wg.Go(func() { codes[i], _ = a.gameTestCall("PUT", path, u.device, b) })
	}
	wg.Wait()
	if !((codes[0] == 200 && codes[1] == 409) || (codes[0] == 409 && codes[1] == 200)) {
		t.Fatalf("campaign race %v", codes)
	}
	if codes[1] == 200 {
		body = stale
	}
	if num(a.gameExpect(t, 200, "PUT", path, u.device, body)["revision"]) != 1 {
		t.Fatal("idempotent save")
	}
	body["revision"] = 1
	a.gameExpect(t, 409, "PUT", path, u.device, body)
	if a.gameExpect(t, 200, "GET", path+"?userId="+u.id, v.device, nil)["state"] != nil {
		t.Fatal("another account's save")
	}
	record := gamePath + "/campaign-record"
	a.gameExpect(t, 422, "PUT", record, u.device, M{"maxStageReached": 41, "maxCleared": 40})
	first := a.gameExpect(t, 200, "PUT", record, u.device, M{"maxStageReached": 40, "maxCleared": 39})
	again := a.gameExpect(t, 200, "PUT", record, u.device, M{"maxStageReached": 2, "maxCleared": 1})
	if num(again["maxStageReached"]) != 40 || again["updatedAt"] != first["updatedAt"] {
		t.Fatal("campaign high score regressed")
	}
	if num(c.personalStats(u.id)["campaignRecord"].(M)["maxCleared"]) != 39 {
		t.Fatal("profile record")
	}
	mini := gamePath + "/minigames/endless-flight/record"
	unlock := a.gameExpect(t, 200, "PUT", mini, u.device, M{"score": 0})
	if unlock["unlocked"] != true || unlock["unlockedAt"] == nil {
		t.Fatal("zero score did not unlock")
	}
	for _, score := range []int{100, 1, 7, 40} {
		wg.Go(func() {
			if code, _ := a.gameTestCall("PUT", mini, u.device, M{"score": score}); code != 200 {
				t.Errorf("record write %d", code)
			}
		})
	}
	wg.Wait()
	records := a.gameExpect(t, 200, "GET", gamePath+"/minigames", u.mini, nil)["items"].([]any)
	item := records[1].(M)
	if num(item["bestScore"]) != 100 || item["unlockedAt"] != unlock["unlockedAt"] {
		t.Fatal("concurrent record update lost")
	}
	c.exec("DELETE FROM game_device_binding WHERE user_id=?", u.id)
	a.gameExpect(t, 403, "GET", path, u.device, nil)
}

func TestGameSettlementIntegration(t *testing.T) {
	a := testApp(t)
	c := testContext(a)
	u := addGameTestUser(c)
	admin := addGameTestUser(c)
	c.exec("INSERT INTO game_admin_authority(appid,user_id) VALUES (?,?)", a.AppID, admin.id)
	growth := gamePath + "/growth"
	week := a.gameExpect(t, 200, "GET", growth, u.mini, nil)["weekStartsAt"]
	a.gameExpect(t, 200, "POST", growth+"/challenge", u.mini, M{"kind": "boss", "goal": 1, "weekStartsAt": week, "previous": nil})
	a.gameExpect(t, 409, "POST", growth+"/room", u.mini, M{"room": "orbit"})
	runs := gamePath + "/runs"
	run := a.gameExpect(t, 200, "POST", runs, u.device, M{})
	body := M{"score": 14, "attempted": 12, "cleared": 12, "bossCleared": 1, "maxCombo": 12, "perfects": 11, "durationMs": 1}
	path := "/runs/" + str(run["runId"]) + "/result"
	a.gameExpect(t, 404, "POST", path, admin.device, body)
	var wg sync.WaitGroup
	var results [3]M
	for i := range results {
		wg.Go(func() {
			status, data := a.gameTestCall("POST", path, u.device, body)
			if status != 200 {
				t.Errorf("settle %d", status)
			}
			results[i] = data
		})
	}
	wg.Wait()
	improvements := 0
	for _, result := range results {
		if result["cartridgeSaved"] != true || num(result["bestScore"]) != 14 || result["rank"] == nil {
			t.Fatalf("failed settlement %v", result)
		}
		if num(result["challenge"].(M)["value"]) != 1 {
			t.Fatal("missing challenge hint")
		}
		if result["weekly"].(M)["improved"] == true {
			improvements++
		}
	}
	if improvements != 1 {
		t.Fatalf("improved %d times", improvements)
	}
	body["durationMs"] = 2
	a.gameExpect(t, 409, "POST", path, u.device, body)
	if len(a.gameExpect(t, 200, "GET", runs+"?period=week", u.mini, nil)["items"].([]any)) != 1 {
		t.Fatal("personal runs")
	}
	progress := a.gameExpect(t, 200, "GET", growth, u.mini, nil)
	if num(progress["week"].(M)["activeDays"]) != 1 || num(progress["workshop"].(M)["points"]) != 19 {
		t.Fatal("weekly totals")
	}
	a.gameExpect(t, 200, "POST", growth+"/upgrade", u.mini, M{"previous": "", "part": "L"})
	a.gameExpect(t, 200, "POST", growth+"/title", u.mini, M{"titleId": "debut"})
	if c.personalStats(u.id)["hasPublicOutfit"] != true {
		t.Fatal("outfit not shown")
	}
	if len(a.gameExpect(t, 200, "GET", gamePath+"/cartridges", u.mini, nil)["items"].([]any)) != 1 {
		t.Fatal("cartridge")
	}
	board := a.gameExpect(t, 200, "GET", "/leaderboard?period=week", u.mini, nil)
	if me := board["me"].(M); me["outfit"] != "debut" || me["beatenUsers"] == nil || me["phoneNumber"] != nil {
		t.Fatal("weekly board")
	}
	id := a.gameExpect(t, 200, "POST", runs, admin.device, M{})["runId"]
	adminResult := a.gameExpect(t, 200, "POST", "/runs/"+str(id)+"/result", admin.device, body)
	if adminResult["rank"] != nil || num(adminResult["bestScore"]) != 14 || adminResult["weekly"].(M)["improved"] != false {
		t.Fatal("private admin result")
	}
	if a.gameExpect(t, 200, "GET", "/leaderboard", admin.mini, nil)["me"] != nil {
		t.Fatal("public staff entry")
	}
	private := a.gameExpect(t, 200, "GET", "/leaderboard?includeSelf=true&includeContacts=true", admin.mini, nil)
	if private["privateView"] != true || private["canCallPlayers"] != true {
		t.Fatal("private leaderboard")
	}
	c.exec("INSERT INTO game_share_like(owner_id,liker_id) VALUES (?,?)", u.id, admin.id)
	c.exec("INSERT INTO game_referral(inviter_id,invitee_id,qualified_at) VALUES (?,?,UTC_TIMESTAMP(3))", u.id, admin.id)
	for _, metric := range []string{"likes", "invites"} {
		social := a.gameExpect(t, 200, "GET", "/leaderboard?metric="+metric+"&period=week", u.mini, nil)
		if me := social["me"].(M); num(me["count"]) != 1 || me["outfit"] != nil {
			t.Fatal("social board")
		}
	}
	c.exec("UPDATE game_admin_authority SET active=0 WHERE appid=?", a.AppID)
	a.gameExpect(t, 403, "POST", "/leaderboard/players/"+u.id+"/phone", admin.mini, M{"period": "all", "metric": "score"})
	if a.gameExpect(t, 200, "GET", "/leaderboard?includeSelf=true", admin.mini, nil)["me"] != nil {
		t.Fatal("revoked staff entry")
	}
	c.exec("DELETE FROM game_device_binding WHERE user_id=?", u.id)
	a.gameExpect(t, 403, "GET", growth, u.mini, nil)
	clear := a.gameExpect(t, 200, "POST", growth+"/title", u.mini, M{"titleId": nil})
	if len(clear) != 1 || clear["titleId"] != nil {
		t.Fatal("unlink title privacy")
	}
}

func TestGameRankingAndArchiveIntegration(t *testing.T) {
	a := testApp(t)
	c := testContext(a)
	admin, first, tied, lower := addGameTestUser(c), addGameTestUser(c), addGameTestUser(c), addGameTestUser(c)
	c.exec("INSERT INTO game_admin_authority(appid,user_id) VALUES (?,?)", a.AppID, admin.id)
	// Use a distinct score range for this test, then delete our ranking rows.
	// Other tests may leave their own app IDs in the same disposable schema.
	base := int64(1000000000) + num(admin.id)*100
	t.Cleanup(func() {
		for _, u := range []gameTestUser{admin, first, tied, lower} {
			c.exec("DELETE FROM game_best WHERE user_id=?", u.id)
			c.exec("DELETE FROM game_run WHERE user_id=?", u.id)
		}
	})
	start, end := weekWindow(time.Now())
	add := func(u gameTestUser, score int64, at time.Time) {
		c.exec(`INSERT INTO game_run(id,user_id,session_hash,game_id,status,score,cleared,attempted,max_combo,finished_at)
                VALUES (?,?,?,?,'finished',?,?,?,?,?)`, randomHex(16), u.id, hash(u.device), gameID, score, score, max(1, score), score, sqlDate(at))
	}
	for i, u := range []gameTestUser{admin, first, tied, lower} {
		score := base + []int64{40, 30, 30, 20}[i]
		add(u, score, start)
		c.exec("INSERT INTO game_best(game_id,user_id,score) VALUES (?,?,?)", gameID, u.id, score)
	}
	for _, period := range []string{"all", "week"} {
		path := "/leaderboard?period=" + period + "&includeSelf=true"
		one := a.gameExpect(t, 200, "GET", path+"&limit=1", lower.mini, nil)
		if len(one["items"].([]any)) != 1 || one["me"].(M)["userId"] != lower.id || num(one["nextHigherScore"]) != base+30 {
			t.Fatalf("score target outside %s limit", period)
		}
		high := a.gameExpect(t, 200, "GET", path+"&limit=1", first.mini, nil)["me"].(M)
		peer := a.gameExpect(t, 200, "GET", path+"&limit=1", tied.mini, nil)["me"].(M)
		if num(high["rank"]) != num(peer["rank"]) || num(high["rank"])+2 != num(one["me"].(M)["rank"]) {
			t.Fatal("competition rank ties")
		}
		adminView := a.gameExpect(t, 200, "GET", path+"&includeContacts=true", admin.mini, nil)
		if adminView["privateView"] != true || adminView["me"].(M)["phoneNumber"] != nil {
			t.Fatal("private board fields")
		}
		phone := a.gameExpect(t, 200, "POST", "/leaderboard/players/"+first.id+"/phone", admin.mini, M{"metric": "score", "period": period})
		if phone["phoneNumber"] == nil {
			t.Fatal("verified contact missing")
		}
		a.gameExpect(t, 404, "POST", "/leaderboard/players/"+admin.id+"/phone", admin.mini, M{"metric": "score", "period": period})
		public := a.gameExpect(t, 200, "GET", path+"&includeContacts=true", first.device, nil)
		if public["privateView"] != nil || public["canCallPlayers"] != nil || public["nextHigherScore"] != nil {
			t.Fatal("device received mini-only fields")
		}
		for _, it := range public["items"].([]any) {
			row := it.(M)
			if row["userId"] == admin.id || row["phoneNumber"] != nil {
				t.Fatal("admin identity or contact on public board")
			}
		}
	}
	archive := addGameTestUser(c)
	t.Cleanup(func() { c.exec("DELETE FROM game_run WHERE user_id=?", archive.id) })
	for i := 2; i <= 10; i++ {
		add(archive, int64(i), start.AddDate(0, 0, -7*i))
	}
	growth := a.gameExpect(t, 200, "GET", gamePath+"/growth", archive.mini, nil)
	if num(growth["previousWeekBest"].(M)["bestScore"]) != 2 {
		t.Fatal("last nonempty completed week")
	}
	page := a.gameExpect(t, 200, "GET", gamePath+"/cartridges", archive.mini, nil)
	if len(page["items"].([]any)) != 8 || page["nextBefore"] == nil {
		t.Fatal("first archive page")
	}
	next := a.gameExpect(t, 200, "GET", gamePath+"/cartridges?before="+str(page["nextBefore"]), archive.mini, nil)
	if items := next["items"].([]any); len(items) != 1 || num(items[0].(M)["bestScore"]) != 10 || next["nextBefore"] != nil {
		t.Fatal("exclusive archive cursor")
	}
	for _, when := range []time.Time{start.Add(-time.Millisecond), start, end.Add(-time.Millisecond), end} {
		add(archive, 0, when)
	}
	progress := a.gameExpect(t, 200, "GET", gamePath+"/growth", archive.mini, nil)
	stamps := progress["checkIn"].(M)["days"].([]any)
	if num(progress["week"].(M)["runs"]) != 2 || stamps[0] != true || stamps[6] != true || progress["previousWeekBest"] != nil {
		t.Fatal("weekly boundary or zero-point stamps")
	}
}
