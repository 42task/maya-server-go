package main

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// Two entries share each timestamp. The larger SHA comes first when selecting
// the oldest batch, and the smaller one first when displaying that batch.
func gbPageSHA(i int) string { return fmt.Sprintf("%064x", i^1) }

func seedGBPageRows(g gbLibrary, start, end int) {
	for start < end {
		n := min(end-start, 500)
		args := make([]any, 0, 4*n)
		for i := start; i < start+n; i++ {
			args = append(args, g.AppID, g.owner, gbPageSHA(i), i/2)
		}
		values := strings.Repeat("(?,?,?,'样本',32768,DATE_ADD('2001-01-01', INTERVAL ? SECOND)),", n)
		g.exec("INSERT INTO "+g.table()+"(appid,owner_id,sha,name,byte_size,updated_at) VALUES "+strings.TrimSuffix(values, ","), args...)
		start += n
	}
}

func setupGBLists(t *testing.T) (*communityHTTP, gbLibrary, gbLibrary, string, string, string) {
	h, c := testCommunity(t)
	h.loadGallery()
	owner := addGameTestUser(c).id
	shared, private := gbLibrary{c, owner, false}, gbLibrary{c, owner, true}
	admin, pkg, device, binding := randomHex(32), "aix_"+randomHex(32), randomHex(32), randomHex(16)
	expires := iso(time.Now().Add(time.Hour))
	c.exec("INSERT INTO game_admin_authority(appid,user_id) VALUES (?,?)", c.AppID, owner)
	c.exec("INSERT INTO gb_package(appid,owner_id,token_hash) VALUES (?,?,?)", c.AppID, owner, hash(pkg))
	c.exec("INSERT INTO game_device_binding(id,user_id,device_hash,aiui_app_id) VALUES (?,?,?,'pocket-gb')", binding, owner, randomHex(32))
	c.exec("INSERT INTO game_device_signature(binding_id,request_id) VALUES (?,?)", binding, randomHex(16))
	c.createSession(Session{Hash: hash(admin), Kind: "admin", UserID: owner, ExpiresAt: expires})
	c.createSession(Session{Hash: hash(device), Kind: "device", UserID: owner, ExpiresAt: expires, GameID: "pocket-gb", DeviceBindingID: binding})
	t.Cleanup(func() {
		for _, table := range []string{"gb_package", "gb_cartridge", "gb_personal_cartridge", "gb_rom"} {
			c.exec("DELETE FROM "+table+" WHERE appid=?", c.AppID)
		}
	})
	return h, shared, private, admin, pkg, device
}

func TestGBPagingIntegration(t *testing.T) {
	h, shared, private, admin, pkg, device := setupGBLists(t)
	c, owner := shared.C, shared.owner
	const path = "/gb/games"
	web := func() []any {
		return h.do(200, "GET", "/admin/gb/library", adminCookieName+"="+admin, nil)["games"].([]any)
	}
	page := func(query string) []any {
		t.Helper()
		res := h.request("GET", path+query, pkg, nil)
		games := h.read(200, res)["games"].([]any)
		if res.Header().Get("X-GB-Covers") != fmt.Sprint(h.gbCoverCount) {
			t.Fatal("missing catalog count on device page")
		}
		return games
	}
	checkRows := func(rows []any, newest, oldest int) {
		t.Helper()
		if len(rows) != newest-oldest+1 {
			t.Fatalf("expected entries %d through %d, got %d rows", newest, oldest, len(rows))
		}
		for i, v := range rows {
			if v.(M)["sha"] != gbPageSHA(newest-i) {
				t.Fatalf("unexpected order at position %d, expected entry %d", i, newest-i)
			}
		}
	}
	add := func(g gbLibrary, i int) string {
		return str(g.save(gbInfo{name: "样本", sha: gbPageSHA(i), size: 32768}, "", nil)["status"])
	}
	seedGBPageRows(shared, 0, 128)
	seedGBPageRows(private, 0, 128)
	gameFails(t, "GB_FULL", func() { add(private, 128) })
	if add(shared, 128) != "added" {
		t.Fatal("shared library did not expand past one page")
	}
	checkRows(web(), 128, 0)
	checkRows(page(""), 127, 0)
	checkRows(page("?page=1"), 127, 0)
	checkRows(page("?page=2"), 128, 128)
	if len(page("?page=32")) != 0 {
		t.Fatal("empty page expected")
	}
	for _, q := range []string{"page", "page=", "page=0", "page=01", "page=-1", "page=%2B1", "page=1.0", "page=33", "page=foo", "page=1&page=1"} {
		result := h.do(422, "GET", path+"?"+q, pkg, nil)
		if result["error"].(M)["code"] != "INVALID_INPUT" {
			t.Fatalf("wrong error for %s", q)
		}
	}
	for _, query := range []string{"?page=2", "?page=33&page=0"} {
		checkRows(h.do(200, "GET", "/games/pocket-gb/gb/games"+query, device, nil)["games"].([]any), 127, 0)
	}

	// Fill to the last slot, including newer pinned releases. The real save
	// path must still allow an existing entry at the exact capacity.
	c.exec("UPDATE gb_cartridge SET updated_at='2001-01-01 00:01:04' WHERE appid=? AND owner_id=? AND sha=?", c.AppID, owner, gbPageSHA(128))
	seedGBPageRows(shared, 129, 4091)
	for _, r := range gbReleases {
		c.exec("INSERT INTO gb_cartridge(appid,owner_id,sha,name,byte_size) VALUES (?,?,?,'置顶',?)", c.AppID, owner, r.sha, r.size)
	}
	if add(shared, 4091) != "added" || add(shared, 4091) != "existing" {
		t.Fatal("entry 4096 or its retry failed")
	}
	gameFails(t, "GB_FULL", func() { add(shared, 4092) })
	catalog := web()
	if len(catalog) != 4096 {
		t.Fatalf("shared web library contains %d entries", len(catalog))
	}
	checkRows(catalog[4:], 4091, 0)
	first := page("")
	checkRows(first, 127, 0)
	for _, v := range first {
		if _, tagged := v.(M)["system"]; tagged {
			t.Fatal("legacy device received a system label")
		}
	}
	featured := page("?gbc=reflux-v1")
	if len(featured) != 128 {
		t.Fatal("pinned releases must occupy device slots")
	}
	for i, r := range gbReleases[:3] {
		if featured[i].(M)["sha"] != r.sha || catalog[i].(M)["sha"] != r.sha {
			t.Fatalf("unexpected pinned order at %d", i)
		}
	}
	checkRows(featured[3:], 124, 0)
	checkRows(page("?gbc=reflux-v1&page=32"), 4091, 3965)
	last := page(gbSystemsQuery + "&gbc=reflux-v2&page=32&covers=mono2")
	checkRows(last, 4091, 3964)
	for _, v := range last {
		row := v.(M)
		if row["system"] != "GB" || text(row["mono"]) == "" {
			t.Fatal("last page lost system or mono cover")
		}
	}

	// Incompatible cards must be filtered before applying LIMIT and OFFSET.
	for i, system := range []string{"FC", "GBC"} {
		c.exec(`INSERT INTO gb_rom(appid,sha,md5,byte_size,proof_hash,object_name,console_type)
			VALUES (?,?,?,32768,?,?,?)`, c.AppID, gbPageSHA(i), randomHex(16), randomHex(32), randomHex(20)+".bin", system)
	}
	checkRows(page(""), 129, 2)
	checkRows(page("?page=2"), 257, 130)
	multi := page(gbSystemsQuery)
	checkRows(multi, 127, 0)
	if multi[126].(M)["system"] != "GBC" || multi[127].(M)["system"] != "FC" {
		t.Fatal("multi-system page lost compatible cards")
	}
}
