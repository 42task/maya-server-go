package main

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"math/big"
	"regexp"
	"strconv"
	"strings"
)

var gbCode = regexp.MustCompile(`^[0-9]{8}$`)
var gbHeader = regexp.MustCompile(`^([a-zA-Z0-9+/]{107}=|[a-zA-Z0-9+/]{22}==)$`)

// A library always carries the authenticated owner and a server-selected
// table. Neither value can be overridden by JSON or query parameters.
type gbLibrary struct {
	*C
	owner    string
	personal bool
}

func (g gbLibrary) table() string {
	if g.personal {
		return "gb_personal_cartridge"
	}
	return "gb_cartridge"
}

func (c *C) gbWebLibrary(personal bool) gbLibrary {
	if personal {
		if owner := c.playerCookie(); owner != "" {
			return gbLibrary{c, owner, true}
		}
	}
	return gbLibrary{c, c.admin().UserID, personal}
}

func (c *C) boundGBDevice() Session {
	s := c.bearer("device")
	if s.UserID == "" || s.DeviceBindingID == "" || !s.DeviceSigning || s.GameID != "pocket-gb" {
		fail(401, "GB_BINDING_REQUIRED", "请重新绑定游戏机")
	}
	return s
}

func (c *C) gbDeviceLibrary(personal bool) (gbLibrary, int) {
	if personal {
		return gbLibrary{c, c.boundGBDevice().UserID, true}, 0
	}
	var owner string
	releases := 0
	token, ok := strings.CutPrefix(c.R.Header.Get("Authorization"), "Bearer ")
	if ok && strings.HasPrefix(token, "aix_") && tokenRE.MatchString(token[4:]) {
		row := c.one("SELECT owner_id FROM gb_package WHERE appid=? AND token_hash=? AND enabled=1", c.AppID, hash(token))
		if row == nil {
			fail(401, "GB_PACKAGE_REQUIRED", "专用包未获授权")
		}
		owner = str(row["owner_id"])
		releases = supportedReflux(c.R.URL.Query()["gbc"])
	} else {
		if !ok || !tokenRE.MatchString(token) {
			fail(401, "GB_PAIR_REQUIRED", "请重新配对眼镜")
		}
		row := c.one("SELECT owner_id FROM gb_device WHERE appid=? AND token_hash=? AND expires_at>UTC_TIMESTAMP(3)", c.AppID, hash(token))
		if row == nil {
			fail(401, "GB_PAIR_REQUIRED", "请重新配对眼镜")
		}
		if row["owner_id"] == nil {
			fail(403, "GB_PENDING", "等待管理员确认配对")
		}
		owner = str(row["owner_id"])
	}
	c.lockAdmin(owner)
	return gbLibrary{c, owner, false}, releases
}

func (a *App) gbRoutes() {
	a.route("GET", "/games/pocket-gb/gb/controller", (*C).gbController)
	a.route("POST", "/games/{gameId}/gb/play-sessions", (*C).writeGBPlaySession)
	a.route("GET", "/admin/gb/play-sessions", (*C).adminGBPlaySessions)
	a.route("POST", "/gb/pair", func(c *C) any {
		c.ipLimit("gb-pair", 10)
		c.limit("gb-pair-total", 100, 60)
		token := randomHex(32)
		n, err := rand.Int(rand.Reader, big.NewInt(100000000))
		must(err)
		code := fmt.Sprintf("%08d", n.Int64())
		c.exec("DELETE FROM gb_device WHERE expires_at<=UTC_TIMESTAMP(3) LIMIT 100")
		c.exec(`INSERT INTO gb_device(id,appid,token_hash,code_hash,expires_at)
            VALUES (?,?,?,?,UTC_TIMESTAMP(3)+INTERVAL 5 MINUTE)`, randomHex(16), c.AppID, hash(token), hash(c.AppID+":"+code))
		return M{"token": token, "code": code, "expiresIn": 300}
	})
	a.route("POST", "/admin/gb/pair", func(c *C) any {
		owner := c.admin().UserID
		c.limit("gb-confirm:"+owner, 10, 60)
		code := text(c.Body["code"])
		if !gbCode.MatchString(code) {
			fail(422, "GB_CODE", "请输入眼镜上的八位数字")
		}
		n, err := c.exec(`UPDATE gb_device SET owner_id=?,paired_at=UTC_TIMESTAMP(3),code_hash=NULL,
            expires_at=UTC_TIMESTAMP(3)+INTERVAL 180 DAY
            WHERE appid=? AND code_hash=? AND owner_id IS NULL AND expires_at>UTC_TIMESTAMP(3)`, owner, c.AppID, hash(c.AppID+":"+code)).RowsAffected()
		must(err)
		if n == 0 {
			fail(404, "GB_CODE_EXPIRED", "配对码无效、过期或已使用")
		}
		return M{"ok": true}
	})
	a.route("POST", "/admin/gb/revoke", func(c *C) any {
		owner := c.admin().UserID
		c.exec("DELETE FROM gb_device WHERE appid=? AND owner_id=? AND id=?", c.AppID, owner, validID(c.Body["id"]))
		return M{"ok": true}
	})
	a.route("POST", "/admin/gb/package", func(c *C) any {
		owner := c.admin().UserID
		c.limit("gb-package:"+owner, 10, 60)
		fingerprint := text(c.Body["fingerprint"])
		enabled, ok := c.Body["enabled"].(bool)
		if len(c.Body) != 2 || !tokenRE.MatchString(fingerprint) || !ok {
			fail(422, "GB_PACKAGE_INVALID", "请检查专用包授权文件")
		}
		// Keep the owner after revocation, even if another administrator
		// subsequently attempts to register the same package.
		c.tx(func(t *C) {
			if enabled && t.insertUnique("INSERT INTO gb_package(appid,token_hash,owner_id) VALUES(?,?,?)", c.AppID, fingerprint, owner) {
				return
			}
			row := t.one("SELECT owner_id FROM gb_package WHERE appid=? AND token_hash=? FOR UPDATE", c.AppID, fingerprint)
			if str(row["owner_id"]) != owner {
				fail(409, "GB_PACKAGE_OWNER", "该专用包不属于当前账号")
			}
			t.exec("UPDATE gb_package SET enabled=? WHERE appid=? AND token_hash=? AND owner_id=?", enabled, c.AppID, fingerprint, owner)
		})
		return M{"ok": true}
	})
	a.route("POST", "/admin/gb/rating", func(c *C) any {
		g := c.gbWebLibrary(false)
		c.limit("gb-rating:"+g.owner, 60, 60)
		return g.setRating()
	})
	a.cartridgeRoutes(false)
	a.cartridgeRoutes(true)
}

func (c *C) gbMultiSystem() bool {
	systems := c.R.URL.Query()["systems"]
	return len(systems) == 1 && systems[0] == "gb-gbc-fc-v1"
}

func (a *App) cartridgeRoutes(personal bool) {
	web, device := "/admin/gb", "/gb/games"
	if personal {
		web, device = "/admin/gb/personal", "/games/{gameId}/gb/games"
	}
	a.route("GET", device, func(c *C) any {
		c.ipLimit("gb-list", 240)
		g, releases := c.gbDeviceLibrary(personal)
		c.W.Header().Set("X-GB-Covers", strconv.Itoa(c.gbCoverCount))
		query := c.R.URL.Query()
		page := 0
		if pages := query["page"]; !personal && len(pages) != 0 {
			n, err := strconv.Atoi(pages[0])
			if len(pages) != 1 || err != nil || n < 1 || n > gbSharedPages || strconv.Itoa(n) != pages[0] {
				fail(422, "INVALID_INPUT", "共享库页码应为 1 至 32")
			}
			page = n - 1
		}
		covers := query["covers"]
		sort := query["sort"]
		ranked := len(sort) == 1 && sort[0] == "nintendoLife"
		return M{"games": g.list(gbListOptions{
			mono:     len(covers) == 1 && covers[0] == "mono2",
			releases: releases, multiSystem: c.gbMultiSystem(), page: page, ranked: ranked,
		})}
	})
	a.route("GET", device+"/{sha}/download", func(c *C) any {
		c.ipLimit("gb-download", 60)
		g, releases := c.gbDeviceLibrary(personal)
		c.limit("gb-download-owner:"+g.owner, 24, 60)
		return g.download(c.R.PathValue("sha"), releases, c.gbMultiSystem())
	})
	a.route("GET", web+"/library", func(c *C) any {
		g := c.gbWebLibrary(personal)
		response := M{"games": g.list(gbListOptions{web: true, releases: len(gbReleases)})}
		if !personal {
			devices := []M{}
			for _, row := range c.query(`SELECT id,paired_at FROM gb_device WHERE appid=? AND owner_id=?
                AND expires_at>UTC_TIMESTAMP(3) ORDER BY paired_at DESC`, c.AppID, g.owner) {
				devices = append(devices, M{"id": str(row["id"]), "pairedAt": iso(date(row["paired_at"]))})
			}
			response["devices"] = devices
			response["packages"] = c.query("SELECT token_hash AS fingerprint FROM gb_package WHERE appid=? AND owner_id=? AND enabled=1 ORDER BY token_hash", c.AppID, g.owner)
		}
		return response
	})
	a.route("GET", web+"/games/{sha}/cover", func(c *C) any {
		g := c.gbWebLibrary(personal)
		image := g.cover(c.R.PathValue("sha"))
		c.W.Header().Set("Content-Type", "image/webp")
		_, _ = c.W.Write(image)
		return nil
	})
	a.route("POST", web+"/reads", func(c *C) any {
		g := c.gbWebLibrary(personal)
		c.limit("gb-verify:"+g.owner, 40, 60)
		return c.gbRead(g.verifyFile())
	})
	a.route("POST", web+"/cover", func(c *C) any {
		g := c.gbWebLibrary(personal)
		c.limit("gb-cover:"+g.owner, 30, 60)
		return g.setCover()
	})
	a.route("POST", web+"/reuse", func(c *C) any {
		g := c.gbWebLibrary(personal)
		c.limit("gb-reuse:"+g.owner, 30, 60)
		return g.reuse()
	})
	a.route("POST", web+"/games", func(c *C) any {
		g := c.gbWebLibrary(personal)
		c.limit("gb-publish:"+g.owner, 30, 60)
		return g.publish()
	})
	a.route("POST", web+"/remove", func(c *C) any {
		g := c.gbWebLibrary(personal)
		sha := text(c.Body["sha"])
		if !tokenRE.MatchString(sha) {
			gbMissing()
		}
		c.exec("DELETE FROM "+g.table()+" WHERE appid=? AND owner_id=? AND sha=?", c.AppID, g.owner, sha)
		return M{"ok": true}
	})
	a.route("POST", web+"/uploads", func(c *C) any {
		g := c.gbWebLibrary(personal)
		storage, provided := c.Body["storage"]
		if storage != "raw" && (personal || provided) {
			fail(422, "GB_INVALID_GAME", "无效的卡带类型")
		}
		sizeFields := M{}
		for k, v := range c.Body {
			if k != "storage" && k != "header" && k != "sha" {
				sizeFields[k] = v
			}
		}
		size := gbBytes(sizeFields)
		header, sha := text(c.Body["header"]), text(c.Body["sha"])
		if !gbHeader.MatchString(header) || !tokenRE.MatchString(sha) {
			fail(422, "GB_HEADER_REQUIRED", "缺少卡带头，请刷新网页并重新选择 ROM")
		}
		g.checkRelease(sha, size, storage == "raw")
		data, err := base64.StdEncoding.DecodeString(header)
		must(err)
		checkGbHeader(data, size, sha, storage == "raw")
		if !c.Storage {
			fail(503, "GB_UPLOAD_UNAVAILABLE", "当前环境未配置卡带上传服务")
		}
		c.limit("gb-upload:"+g.owner, 20, 60)
		if personal {
			c.limit("gb-personal-daily:"+g.owner, 128, 86400)
		}
		prefix := ""
		if storage == "raw" {
			prefix = g.rawPrefix()
		}
		return c.gbUpload(size, prefix)
	})
}
