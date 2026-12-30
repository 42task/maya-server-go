package main

import (
	"encoding/json"
	"maps"
	"strings"
	"testing"
	"time"
)

func TestGBPlaySnapshot(t *testing.T) {
	const now = 1_800_000_000_000
	base := M{"sessionId": strings.Repeat("a", 32), "gameId": "cart-01_fc", "gameName": "测试卡带", "system": "FC", "source": "builtin",
		"startedAt": 1000, "lastSeenAt": 61000, "activeMs": 60000, "state": "playing", "endedAt": nil, "reason": nil}
	check := func(changes M) gbPlaySnapshot {
		body := maps.Clone(base)
		maps.Copy(body, changes)
		raw, err := json.Marshal(body)
		must(err)
		c := &C{Raw: raw}
		must(json.Unmarshal(raw, &c.Body))
		return c.gbPlaySnapshot(now)
	}
	if check(nil).state != "playing" {
		t.Fatal("offline snapshot rejected")
	}
	check(M{"gameName": strings.Repeat("🎮", 32), "gameId": strings.Repeat("c", 64), "system": "GBC", "source": "personal", "state": "paused", "lastSeenAt": now + 120_000})
	for _, reason := range []string{"return", "closed", "error", "account", "interrupted"} {
		if check(M{"system": "GB", "source": "official", "state": "ended", "reason": reason, "endedAt": 61000}).reason != reason {
			t.Fatal(reason)
		}
	}
	for _, changes := range []M{
		{"userId": "1"}, {"sessionId": strings.Repeat("A", 32)}, {"sessionId": "1"}, {"gameId": "cart.gb"}, {"gameId": strings.Repeat("a", 65)},
		{"gameName": " "}, {"gameName": "a\nb"}, {"gameName": strings.Repeat("🎮", 33)}, {"system": "NES"}, {"state": "stale"}, {"source": "other"},
		{"activeMs": -1}, {"activeMs": 0.5}, {"activeMs": "1"}, {"activeMs": 60001}, {"startedAt": -1}, {"lastSeenAt": 900, "activeMs": 0},
		{"lastSeenAt": now + 120_001}, {"reason": "return"}, {"endedAt": 61000}, {"state": "ended", "endedAt": 61000},
		{"state": "ended", "endedAt": 60000, "reason": "closed"}, {"state": "ended", "endedAt": 61000, "reason": "unknown"},
	} {
		wantCommunityError(t, "GB_INVALID_PLAY_SESSION", func() { check(changes) })
	}
	for _, tc := range []struct {
		raw   string
		valid bool
	}{
		{`"\ud800"`, false}, {`"\udfff"`, false}, {`"\uFFFD\ud83c\udfae"`, true}, {`"�\\ud800"`, true},
	} {
		c := &C{Raw: []byte(`{"gameName":` + tc.raw + "}")}
		must(json.Unmarshal(c.Raw, &c.Body))
		if c.validGBPlayName(text(c.Body["gameName"])) != tc.valid {
			t.Fatal(tc.raw)
		}
	}
	delete(base, "reason")
	wantCommunityError(t, "GB_INVALID_PLAY_SESSION", func() { check(M{"ignored": nil}) })
}

func TestGBPlayQueryAndNodeCursor(t *testing.T) {
	c := testContext(&App{AppID: "wx0000000000000000", Secret: "sample-secret"})
	c.R.URL.RawQuery = "userId=&before="
	if uid, before, limit := c.gbPlayQuery(); uid != "" || before != nil || limit != 50 {
		t.Fatal(uid, before, limit)
	}
	c.R.URL.RawQuery = "userId=18446744073709551615&limit=100"
	if uid, _, limit := c.gbPlayQuery(); uid != "18446744073709551615" || limit != 100 {
		t.Fatal(uid, limit)
	}
	for code, queries := range map[string][]string{
		"INVALID_INPUT":  {"userId=1&userId=2", "userId=-1", "userId=01", "userId=18446744073709551616", "other=1"},
		"INVALID_LIMIT":  {"limit=0", "limit=101", "limit=1&limit=2"},
		"INVALID_BEFORE": {"before=1&before=2", "before=" + strings.Repeat("a", 129)},
	} {
		for _, q := range queries {
			c.R.URL.RawQuery = q
			wantCommunityError(t, code, func() { c.gbPlayQuery() })
		}
	}
	// Fixed output from the original TimeIdCursor with an above-safe-integer ID.
	const vector = "MjAyNi0wNS0wMVQxNTowMDowMC4xMjNafDk5OTk5OTk5OTk5OTk5OTk5OTk5OTk5OTk5OTk5OTk5.bhLq7K-EjV7p29M4Ir51JQEwbTf_4YJJHs2iNhhGgFw"
	cursor := c.gbPlayCursor("9007199254740993")
	if cursor.position("2026-05-01T15:00:00.123Z", strings.Repeat("9", 32)) != vector {
		t.Fatal("Node cursor mismatch")
	}
	_, args := cursor.boundary(vector, "p.started_at", "p.id")
	if args[0] != "2026-05-01 15:00:00.123" {
		t.Fatal(args)
	}
	wantCommunityError(t, "INVALID_BEFORE", func() { c.gbPlayCursor("").boundary(vector, "p.started_at", "p.id") })
}

func TestGBPlaySessionsIntegration(t *testing.T) {
	a := testApp(t)
	c := testContext(a)
	u, v := addGameTestUser(c), addGameTestUser(c)
	c.exec("UPDATE game_user SET nickname='+12025550123' WHERE id=?", v.id)
	now := time.Now().UnixMilli()
	start := gbPlaySnapshot{sessionID: randomHex(16), gameID: "cart-01_fc", gameName: strings.Repeat("🎮", 32), system: "FC", source: "personal", startedAt: now - 600000, lastSeenAt: now - 600000, state: "playing"}
	paused := start
	paused.lastSeenAt, paused.activeMs, paused.state = now-240000, 42123, "paused"
	errors := make(chan any, 4)
	for _, s := range []gbPlaySnapshot{paused, start, paused, start} {
		go func() { defer func() { errors <- recover() }(); c.saveGBPlaySession(u.id, s) }()
	}
	for range 4 {
		if err := <-errors; err != nil {
			t.Fatalf("concurrent save: %T", err)
		}
	}
	a.migrate(c.Ctx)
	item := func(uid string) M { return c.listGBPlaySessions(uid, nil, 50)["items"].([]M)[0] }
	if r := item(u.id); r["state"] != "stale" || r["activeMs"] != paused.activeMs {
		t.Fatal(r)
	}
	resume := paused
	resume.lastSeenAt, resume.activeMs, resume.state = now, 43000, "playing"
	c.saveGBPlaySession(u.id, resume)
	regress := resume
	regress.lastSeenAt, regress.activeMs = now+1, 42999
	c.saveGBPlaySession(u.id, regress)
	closed := resume
	closed.state, closed.reason = "ended", "return"
	c.saveGBPlaySession(u.id, closed)
	resume.lastSeenAt = now + 10
	c.saveGBPlaySession(u.id, resume)
	if r := item(u.id); r["state"] != "ended" || r["endedAt"] != now || r["reason"] != "return" {
		t.Fatal(r)
	}
	conflict := closed
	conflict.gameName = "other"
	wantCommunityError(t, "GB_PLAY_SESSION_CONFLICT", func() { c.saveGBPlaySession(u.id, conflict) })
	c.saveGBPlaySession(v.id, closed)
	if r := item(v.id); r["nickname"] != "****0123" {
		t.Fatal(r)
	}
	first := c.listGBPlaySessions("", nil, 1)
	next := first["nextBefore"]
	if next == nil {
		t.Fatal("missing page boundary")
	}
	wantCommunityError(t, "INVALID_BEFORE", func() { c.listGBPlaySessions(u.id, next, 1) })
	second := c.listGBPlaySessions("", next, 1)
	if first["items"].([]M)[0]["userId"] == second["items"].([]M)[0]["userId"] || second["nextBefore"] != nil {
		t.Fatal("duplicate or missing entry")
	}
	other := testContext(&App{AppID: "wx" + randomHex(8), Secret: a.Secret, DB: a.DB})
	wantCommunityError(t, "LOGIN_REQUIRED", func() { other.saveGBPlaySession(u.id, start) })
	wantCommunityError(t, "INVALID_BEFORE", func() { other.listGBPlaySessions("", next, 1) })
	if len(other.listGBPlaySessions("", nil, 1)["items"].([]M)) != 0 {
		t.Fatal("unexpected cross-app row")
	}
}
