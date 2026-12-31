package main

import (
	"reflect"
	"testing"
)

const controllerPath = "/games/pocket-gb/gb/controller"

func TestGBControllerIntegration(t *testing.T) {
	h, shared, other, _, pkg, device := setupGBLists(t)
	c := shared.C
	uid, mini := h.mini("+12025550168")
	check := func(status int, query, code string) {
		t.Helper()
		r := h.do(status, "GET", controllerPath+query, mini, nil)
		if r["error"].(M)["code"] != code {
			t.Fatal(r)
		}
	}
	for _, auth := range []string{"", pkg, device} {
		h.do(401, "GET", controllerPath, auth, nil)
	}
	h.do(404, "GET", "/games/other/gb/controller", mini, nil)
	c.exec("UPDATE game_user SET phone=NULL,phone_verified_at=NULL WHERE id=?", uid)
	check(403, "", "PHONE_REQUIRED")
	c.exec("UPDATE game_user SET phone=?,phone_verified_at=UTC_TIMESTAMP(3) WHERE id=?", "+12025550168", uid)
	check(404, "", "DEVICE_NOT_BOUND")
	binding := randomHex(16)
	c.exec("INSERT INTO game_device_binding(id,user_id,device_hash,aiui_app_id) VALUES (?,?,?,'pocket-gb')", binding, uid, randomHex(32))
	check(403, "", "DEVICE_SIGNATURE_REQUIRED")
	c.exec("INSERT INTO game_device_signature(binding_id,request_id) VALUES (?,?)", binding, randomHex(16))
	check(422, "?owner=1", "INVALID_INPUT")
	check(422, "?page=2", "INVALID_INPUT")
	list := func() []any {
		t.Helper()
		res := h.do(200, "GET", controllerPath, mini, nil)
		if len(res) != 2 || res["bindingId"] != binding {
			t.Fatal("incorrect controller response")
		}
		return res["games"].([]any)
	}
	seedGBPageRows(other, 9000, 9001)
	if len(list()) != 0 {
		t.Fatal("another user's personal library visible")
	}
	mine := gbLibrary{c, uid, true}
	seedGBPageRows(mine, 0, 1)
	seedGBPageRows(shared, 0, 2)
	c.exec("UPDATE gb_personal_cartridge SET name='私有' WHERE appid=? AND owner_id=?", c.AppID, uid)
	c.exec("INSERT INTO gb_rom(appid,sha,md5,byte_size,proof_hash,object_name,console_type) VALUES (?,?,?,32768,?,?,'FC')", c.AppID, gbPageSHA(0), randomHex(16), randomHex(32), randomHex(20)+".bin")
	rel := gbReleases[0]
	c.exec("INSERT INTO gb_cartridge(appid,owner_id,sha,name,byte_size) VALUES (?,?,?,'彩色',?),(?,?,?,'错版',32768)", c.AppID, shared.owner, rel.sha, rel.size, c.AppID, shared.owner, gbReleases[1].sha)
	c.exec("INSERT INTO gb_personal_cartridge(appid,owner_id,sha,name,byte_size) VALUES (?,?,?,'无效',?)", c.AppID, uid, rel.sha, rel.size)
	want := []any{
		M{"name": "私有", "sha": gbPageSHA(0), "personal": true, "system": "FC"},
		M{"name": "彩色", "sha": rel.sha, "personal": false, "system": "GBC"},
		M{"name": "样本", "sha": gbPageSHA(1), "personal": false, "system": "GB"},
	}
	if got := list(); !reflect.DeepEqual(got, want) {
		t.Fatalf("controller metadata: %v", got)
	}
	c.exec("UPDATE gb_package SET enabled=0 WHERE appid=?", c.AppID)
	if !reflect.DeepEqual(list(), want[:1]) {
		t.Fatal("disabled package visible")
	}
	c.exec("UPDATE gb_package SET enabled=1 WHERE appid=?", c.AppID)
	c.exec("UPDATE game_admin_authority SET active=0 WHERE appid=?", c.AppID)
	if !reflect.DeepEqual(list(), want[:1]) {
		t.Fatal("inactive root visible")
	}
}

func TestGBControllerFullCatalog(t *testing.T) {
	h, shared, mine, _, _, _ := setupGBLists(t)
	c := shared.C
	user, mini := h.mini("+12025550169")
	mine.owner = user
	binding := randomHex(16)
	c.exec("INSERT INTO game_device_binding(id,user_id,device_hash,aiui_app_id) VALUES (?,?,?,'pocket-gb')", binding, user, randomHex(32))
	c.exec("INSERT INTO game_device_signature(binding_id,request_id) VALUES (?,?)", binding, randomHex(16))
	seedGBPageRows(shared, 0, 4096)
	seedGBPageRows(mine, 4096, 4224)
	rows := h.do(200, "GET", controllerPath, mini, nil)["games"].([]any)
	if len(rows) != 4224 {
		t.Fatalf("received %d of 4224 games", len(rows))
	}
	seen := map[string]bool{}
	for i, v := range rows {
		g := v.(M)
		if len(g) != 4 || g["personal"] != (i < 128) || seen[str(g["sha"])] {
			t.Fatalf("invalid or duplicate at %d", i)
		}
		seen[str(g["sha"])] = true
	}
	for i := range 4224 {
		if !seen[gbPageSHA(i)] {
			t.Fatalf("missing game %d", i)
		}
	}
}
