package main

import (
	"encoding/json"
	"math"
	"net/url"
	"testing"
	"time"
)

func gameFails(t *testing.T, code string, fn func()) {
	t.Helper()
	defer func() {
		v := recover()
		if e, ok := v.(apiError); !ok || e.Code != code {
			t.Fatalf("expected %s, got %v", code, v)
		}
	}()
	fn()
}

func TestGameScoreValidation(t *testing.T) {
	body := M{"score": float64(14), "attempted": float64(12), "cleared": float64(12), "bossCleared": float64(1),
		"maxCombo": float64(12), "perfects": float64(11), "durationMs": float64(0)}
	if readMetrics(body).Score != 14 {
		t.Fatal("boss worth 3")
	}
	for _, key := range []string{"score", "attempted", "cleared", "bossCleared", "maxCombo", "perfects", "durationMs"} {
		old := body[key]
		for _, v := range []any{nil, "1", true, 1.5, -1.0, float64(1 << 53), math.Inf(1), math.NaN()} {
			body[key] = v
			gameFails(t, "INVALID_SCORE", func() { readMetrics(body) })
		}
		body[key] = old
	}
	for _, value := range []float64{0, 2} {
		body["bossCleared"] = value
		gameFails(t, "INVALID_SCORE", func() { readMetrics(body) })
	}
	delete(body, "bossCleared")
	for _, k := range []string{"score", "attempted", "cleared"} {
		body[k] = float64(gameSafeMax)
	}
	if readMetrics(body).Score != gameSafeMax {
		t.Fatal("endless result was truncated")
	}
	body["bossCleared"] = float64(1)
	gameFails(t, "INVALID_SCORE", func() { readMetrics(body) })
}

func gameCampaignBody() M {
	var body M
	must(json.Unmarshal([]byte(`{"revision":0,"mutationId":"ca19f17e31a9e0010000000000000001","state":{"version":1,"lives":4,"seed":0,"loop":1,"chapter":0,"score":0,"scoreRule":"cleared-boss-v1","offset":0,"scoring":{"combo":0,"perfects":0,"cleared":0,"bossCleared":0,"points":0,"maxCombo":0,"attempted":0}}}`), &body))
	return body
}

func TestGameCampaignCompatibility(t *testing.T) {
	loops := []int64{1, 2, 3, gameSafeMax}
	// Original glasses round-order.js intro positions.
	for seed, positions := range map[int64][]int64{0: {5, 8, 5, 3}, 1: {7, 2, 2, 8}, 20261208: {1, 5, 3, 3}, 0xffffffff: {7, 2, 5, 4}} {
		for i, loop := range loops {
			for chapter := int64(0); chapter < 9; chapter++ {
				expected := int64(24)
				if positions[i] == chapter {
					expected = 12
				}
				if campaignChapterSize(seed, loop, chapter) != expected {
					t.Fatalf("chapter order %d/%d/%d", seed, loop, chapter)
				}
			}
		}
	}
	b := gameCampaignBody()
	update, _ := parseCampaign(b)
	raw, err := json.Marshal(update)
	must(err)
	if hash(string(raw)) != "91571755409632d3c34fb96471b1230358707c509bb2310874df7f4210627fa1" {
		t.Fatal("campaign replay incompatible with previous Node.js version")
	}
	for _, patch := range []M{{"extra": 0.0}, {"scoreRule": "old"}, {"chapter": 5.0, "offset": 13.0}, {"lives": 5.0}, {"score": 3.0}, {"scoring": M{}}} {
		body := gameCampaignBody()
		for k, v := range patch {
			body["state"].(M)[k] = v
		}
		gameFails(t, "INVALID_CAMPAIGN", func() { parseCampaign(body) })
	}
}

func TestGameWeekAndChallenge(t *testing.T) {
	boundary := time.Date(2026, 12, 27, 16, 0, 0, 0, time.UTC)
	s, _ := weekWindow(boundary)
	_, e := weekWindow(boundary.Add(-time.Millisecond))
	if !s.Equal(boundary) || !e.Equal(boundary) {
		t.Fatal("week boundary")
	}
	if !cartridgeBefore(url.Values{"before": {"2026-12-28"}}, s).Equal(s) {
		t.Fatal("Beijing Monday cursor")
	}
	for _, v := range [][]string{{"2026-12-28", "2026-12-28"}, {"2026-12-29"}, {"2026-02-30"}, {""}} {
		gameFails(t, "INVALID_BEFORE", func() { cartridgeBefore(url.Values{"before": v}, s) })
	}
	growth := M{"weekStartsAt": iso(s), "week": M{"maxCombo": int64(12)}}
	saved := M{"kind": "combo", "goal": int64(10), "week_start": s}
	body := M{"kind": "combo", "goal": 10.0, "weekStartsAt": iso(s), "previous": nil}
	if readWorkshopEdit("challenge", body).challenge(saved, growth)["value"] != int64(12) {
		t.Fatal("completed target replay")
	}
	body["goal"] = 20.0
	gameFails(t, "CHALLENGE_CHANGED", func() { readWorkshopEdit("challenge", body).challenge(saved, growth) })
	body["previous"] = M{"kind": "combo", "goal": 10.0}
	body["goal"] = 12.0
	gameFails(t, "CHALLENGE_GOAL_REACHED", func() { readWorkshopEdit("challenge", body).challenge(saved, growth) })
	body["weekStartsAt"] = iso(s.Add(-7 * 24 * time.Hour))
	gameFails(t, "CHALLENGE_WEEK_CHANGED", func() { readWorkshopEdit("challenge", body).challenge(saved, growth) })
}

func TestGameWorkshop(t *testing.T) {
	for i, n := range []int64{5, 18, 45, 85, 145, 230, 350, 520, 750} {
		if workshopState(M{"cleared": n - 1}, "")["earned"] != i || workshopState(M{"cleared": n}, "")["earned"] != i+1 {
			t.Fatalf("threshold %d", n)
		}
	}
	if workshopState(M{"activeDays": 1}, "")["level"] != int64(2) {
		t.Fatal("daily stamp points")
	}
	e := readWorkshopEdit("upgrade", M{"previous": "LL", "part": "L"})
	if e.install("LLLS", 0) != "LLLS" {
		t.Fatal("retry changed workshop")
	}
	gameFails(t, "WORKSHOP_CHANGED", func() { e.install("P", 9) })
	gameFails(t, "NO_PARTS", func() { e.install("LL", 2) })
	gameFails(t, "INVALID_TITLE", func() { readWorkshopEdit("title", M{}) })
}
