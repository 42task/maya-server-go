package main

import (
	"reflect"
	"testing"
)

func TestGBRatingFields(t *testing.T) {
	for _, test := range []struct {
		row, web, device M
	}{
		{M{}, M{}, M{"nintendoLifeRating": nil}},
		{M{"admin_rating": "8.0"}, M{"adminRating": 8.0}, M{"adminRating": 8.0, "nintendoLifeRating": nil}},
		{M{"admin_rating": "1.0", "player_score": "8.6", "votes": int64(75)}, M{"adminRating": 1.0, "nintendoLifeRating": 8.6, "nintendoLifeVotes": int64(75)}, M{"adminRating": 1.0, "nintendoLifeRating": 8.6}},
		{M{"is_hack": 1, "admin_rating": "9.9", "player_score": "9.1"}, M{"romHack": true}, M{"romHack": true, "nintendoLifeRating": nil}},
	} {
		for web, want := range map[bool]M{true: test.web, false: test.device} {
			got := M{}
			addGBRating(got, test.row, web)
			if !reflect.DeepEqual(got, want) {
				t.Errorf("web=%v: got %v want %v", web, got, want)
			}
		}
	}
}

func TestGBRatingIntegration(t *testing.T) {
	h, shared, private, admin, pkg, device := setupGBLists(t)
	c := shared.C
	cookie := adminCookieName + "=" + admin
	const ratingPath = "/admin/gb/rating"
	const ranked = "/gb/games?sort=nintendoLife"
	const source = "49fbd2f61f953d5ef28cab73e357e524c3009ad19fcf30f6a9ee0ae273be41dc"
	natural := c.one("SELECT player_score,votes FROM gb_nintendo_life WHERE sha=?", source)
	if natural == nil {
		t.Fatal("catalog not seeded")
	}
	for _, lib := range []gbLibrary{shared, private} {
		for _, sha := range []string{source, modifiedFC[0]} {
			c.exec("INSERT INTO "+lib.table()+"(appid,owner_id,sha,name,byte_size) VALUES(?,?,?,'同名',65536)", c.AppID, lib.owner, sha)
		}
	}
	seedGBPageRows(shared, 0, 130)
	games := func(path, auth string) []any {
		t.Helper()
		return h.do(200, "GET", path, auth, nil)["games"].([]any)
	}
	web := func() []any { return games("/admin/gb/library", cookie) }
	initial, legacy := web(), games("/gb/games", pkg)
	head := initial[0].(M)
	if head["sha"] != source || head["nintendoLifeRating"] != decimalRating(natural["player_score"]) || head["nintendoLifeVotes"] != float64(num(natural["votes"])) {
		t.Fatal("catalog match, score or votes missing")
	}
	if len(initial) != 132 || initial[131].(M)["romHack"] != true {
		t.Fatal("modified cartridge not last")
	}
	for _, item := range legacy {
		if _, ok := item.(M)["nintendoLifeRating"]; ok {
			t.Fatal("legacy payload changed")
		}
	}
	h.do(401, "POST", ratingPath, pkg, M{"sha": source, "rating": 9})
	for _, v := range []any{true, "9", 0.9, 10.1, 1.01, M{}} {
		got := h.do(422, "POST", ratingPath, cookie, M{"sha": source, "rating": v})
		if got["error"].(M)["code"] != "GB_INVALID_RATING" {
			t.Fatal("invalid rating accepted")
		}
	}
	for _, body := range []M{{"sha": source}, {"sha": source, "other": nil}, {"sha": source, "rating": 1, "owner_id": shared.owner}} {
		h.do(422, "POST", ratingPath, cookie, body)
	}
	for _, sha := range modifiedFC {
		if h.do(422, "POST", ratingPath, cookie, M{"sha": sha, "rating": 10})["error"].(M)["code"] != "GB_MODIFIED" {
			t.Fatal("modified game accepted")
		}
	}
	other := addGameTestUser(c).id
	foreign := gbPageSHA(200)
	c.exec("INSERT INTO gb_cartridge(appid,owner_id,sha,name,byte_size) VALUES(?,?,?,'他人',32768)", c.AppID, other, foreign)
	h.do(404, "POST", ratingPath, cookie, M{"sha": foreign, "rating": 10})
	rate := func(sha string, v any) { t.Helper(); h.do(200, "POST", ratingPath, cookie, M{"sha": sha, "rating": v}) }
	for _, v := range []float64{1, 9.9, 9.9} {
		rate(source, v)
	}
	h.migrate(t.Context())
	edited := web()[0].(M)
	if edited["adminRating"] != 9.9 || edited["nintendoLifeRating"] != head["nintendoLifeRating"] || edited["nintendoLifeVotes"] != head["nintendoLifeVotes"] {
		t.Fatal("override or original rating lost on migration")
	}
	for path, actor := range map[string]string{"/admin/gb/personal/library": cookie, "/games/pocket-gb/gb/games?sort=nintendoLife": device} {
		personal := games(path, actor)[0].(M)
		if personal["adminRating"] != nil || personal["nintendoLifeRating"] != head["nintendoLifeRating"] {
			t.Fatal("shared override leaked to personal library")
		}
	}
	page2 := games(ranked+"&page=2", pkg)
	moved := text(page2[0].(M)["sha"])
	rate(moved, 10)
	first, last := games(ranked, pkg), games(ranked+"&page=2", pkg)
	if len(first) != 128 || len(last) != 4 || first[0].(M)["sha"] != moved || first[0].(M)["adminRating"] != 10.0 || first[1].(M)["sha"] != source || last[3].(M)["romHack"] != true {
		t.Fatal("rank must precede pagination")
	}
	if !reflect.DeepEqual(legacy, games("/gb/games", pkg)) {
		t.Fatal("rating changed legacy page")
	}
	rate(moved, nil)
	rate(source, nil)
	if !reflect.DeepEqual(initial, web()) {
		t.Fatal("clearing override did not restore initial order and fields")
	}
	// Sharing a score with a featured game must keep that game first, but
	// a higher-scored ordinary cartridge must still precede both.
	pin := gbReleases[0]
	c.exec("INSERT INTO gb_cartridge(appid,owner_id,sha,name,byte_size) VALUES(?,?,?,'精选',?)", c.AppID, shared.owner, pin.sha, pin.size)
	rate(pin.sha, 9)
	rate(source, 9)
	rate(moved, 10)
	for _, list := range [][]any{web(), games(ranked+"&gbc=reflux-v2", pkg)} {
		if list[0].(M)["sha"] != moved || list[1].(M)["sha"] != pin.sha || list[2].(M)["sha"] != source {
			t.Fatal("pinned tie-break failed")
		}
	}
}
