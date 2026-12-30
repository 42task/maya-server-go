package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf16"
)

func gbMAC(key []byte, value string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(value))
	return mac.Sum(nil)
}

func (g gbLibrary) key() []byte {
	salt := "pocket-gb/library/v1/" + g.AppID
	key := gbMAC([]byte(g.Secret), salt)
	if g.personal {
		key = gbMAC(key, salt)
	}
	return key
}

func (g gbLibrary) rawPrefix() string {
	return "r1_" + hex.EncodeToString(gbMAC(g.key(), "raw/"+g.owner)[:12]) + "_"
}

// Legacy rows store a 12-byte nonce, 32-byte encrypted seed and 16-byte GCM
// tag. Bind the same owner, object and metadata as the Node.js writer.
func (g gbLibrary) wrapper(sha, file string, size int64) (cipher.AEAD, []byte) {
	block, err := aes.NewCipher(g.key())
	must(err)
	wrap, err := cipher.NewGCMWithRandomNonce(block)
	must(err)
	return wrap, []byte(fmt.Sprintf("%s:%s:%s:%s:%d", g.AppID, g.owner, sha, file, size))
}

func (g gbLibrary) seal(sha, file string, size int64, seed string) []byte {
	raw, err := hex.DecodeString(seed)
	must(err)
	defer clear(raw)
	wrap, meta := g.wrapper(sha, file, size)
	return wrap.Seal(nil, nil, raw, meta)
}

func (g gbLibrary) unseal(sha, file string, size int64, sealed []byte) string {
	wrap, meta := g.wrapper(sha, file, size)
	raw, err := wrap.Open(nil, nil, sealed, meta)
	must(err)
	defer clear(raw)
	return hex.EncodeToString(raw)
}

type gbInfo struct {
	name, sha string
	size      int64
}

var invalidGBName = regexp.MustCompile(`[\x00-\x1f\x7f]`)

func gbGameInfo(body M) gbInfo {
	name, sha := text(body["name"]), text(body["sha"])
	size := gbBytes(M{"bytes": body["bytes"]})
	if strings.TrimSpace(name) == "" || len(utf16.Encode([]rune(name))) > 12 || invalidGBName.MatchString(name) || !tokenRE.MatchString(sha) {
		gbInvalid()
	}
	return gbInfo{strings.TrimSpace(name), sha, size}
}

func (g gbLibrary) remember(sha string) {
	g.gbMu.Lock()
	defer g.gbMu.Unlock()
	if g.gbValidated == nil || len(g.gbValidated) >= 4096 {
		g.gbValidated = map[string]bool{}
	}
	g.gbValidated[sha] = true
}

func (g gbLibrary) validated(sha string) bool {
	g.gbMu.Lock()
	defer g.gbMu.Unlock()
	return g.gbValidated[sha]
}

func (g gbLibrary) indexObject(file string, info gbInfo, md5 string) bool {
	actual := g.inspectGbObject(file, info.size, "")
	if actual == nil || actual["sha"] != info.sha || (md5 != "" && actual["md5"] != md5) {
		return false
	}
	g.exec(`INSERT INTO gb_rom(appid,sha,md5,byte_size,proof_hash,object_name,console_type)
        VALUES (?,?,?,?,?,?,?) ON DUPLICATE KEY UPDATE console_type=?`,
		g.AppID, info.sha, actual["md5"], info.size, actual["proofHash"], file, actual["system"], actual["system"])
	g.remember(info.sha)
	return true
}

func (g gbLibrary) reuse() M {
	info := gbGameInfo(g.Body)
	g.checkRelease(info.sha, info.size, true)
	md5, proof := text(g.Body["md5"]), text(g.Body["proof"])
	if len(g.Body) != 5 || !idRE.MatchString(md5) || !tokenRE.MatchString(proof) {
		gbInvalid()
	}
	own := g.one("SELECT byte_size FROM "+g.table()+" WHERE appid=? AND owner_id=? AND sha=?", g.AppID, g.owner, info.sha)
	if num(own["byte_size"]) == info.size {
		return M{"status": "existing"}
	}
	if g.one("SELECT 1 FROM gb_rom WHERE appid=? AND sha=?", g.AppID, info.sha) == nil {
		// Only legacy raw records with a matching SHA and length may be
		// inspected for reuse. Never search storage for candidate objects.
	search:
		for _, table := range []string{"gb_cartridge", "gb_personal_cartridge"} {
			rows := g.query("SELECT object_name FROM "+table+` WHERE appid=? AND sha=? AND byte_size=?
                AND sealed_key IS NULL AND object_name IS NOT NULL LIMIT 2`, g.AppID, info.sha, info.size)
			for _, row := range rows {
				file := str(row["object_name"])
				if gbRawObject.MatchString(file) && g.indexObject(file, info, "") {
					break search
				}
			}
		}
	}
	match := g.one(`SELECT object_name,console_type FROM gb_rom WHERE appid=? AND md5=? AND byte_size=? AND sha=? AND proof_hash=?`,
		g.AppID, md5, info.size, info.sha, hash(proof))
	if match == nil {
		return M{"status": "upload"}
	}
	if !g.validated(info.sha) {
		actual := g.inspectGbObject(str(match["object_name"]), info.size, "")
		if actual == nil || actual["sha"] != info.sha || actual["md5"] != md5 {
			gbInvalid()
		}
		if actual["system"] != str(match["console_type"]) {
			g.exec("UPDATE gb_rom SET console_type=? WHERE appid=? AND sha=?", actual["system"], g.AppID, info.sha)
		}
		g.remember(info.sha)
	}
	return g.save(info, "", nil)
}

func (g gbLibrary) publish() M {
	info := gbGameInfo(g.Body)
	file := gbObject(g.Body["url"])
	storage, hasStorage := g.Body["storage"]
	seed, hasSeed := g.Body["seed"]
	raw := storage == "raw"
	if raw {
		if hasSeed || !gbRawObject.MatchString(file) {
			gbInvalid()
		}
	} else if hasStorage || !tokenRE.MatchString(text(seed)) || strings.HasPrefix(file, "r1_") {
		gbInvalid()
	}
	g.checkRelease(info.sha, info.size, raw)
	var sealed []byte
	if raw {
		if !strings.HasPrefix(file, g.rawPrefix()) {
			gbMissing()
		}
		md5, ok := g.Body["md5"]
		if ok && !idRE.MatchString(text(md5)) {
			gbInvalid()
		}
		if !g.indexObject(file, info, text(md5)) {
			fail(422, "GB_CHECK_FAILED", "云端文件校验失败，请检查卡带后重试")
		}
	} else {
		if g.personal {
			gbInvalid()
		}
		actual := g.inspectGbObject(file, info.size, text(seed))
		if actual == nil || actual["sha"] != info.sha {
			gbInvalid()
		}
		sealed = g.seal(info.sha, file, info.size, text(seed))
	}
	g.save(info, file, sealed)
	return M{"ok": true}
}

func (g gbLibrary) save(info gbInfo, file string, sealed []byte) M {
	status := "added"
	g.tx(func(t *C) {
		t.one("SELECT id FROM game_user WHERE id=? FOR UPDATE", g.owner)
		row := t.one("SELECT object_name FROM "+g.table()+" WHERE appid=? AND owner_id=? AND sha=? FOR UPDATE",
			g.AppID, g.owner, info.sha)
		if row != nil {
			if file == "" {
				status = "existing"
				return
			}
			if str(row["object_name"]) != file {
				fail(409, "GB_EXISTS", "卡带已存在，请先下架旧版本")
			}
			t.exec("UPDATE "+g.table()+` SET name=?,byte_size=?,sealed_key=?,updated_at=UTC_TIMESTAMP(3)
                WHERE appid=? AND owner_id=? AND sha=?`, info.name, info.size, sealed, g.AppID, g.owner, info.sha)
			return
		}
		count := t.one("SELECT COUNT(*) AS total FROM "+g.table()+" WHERE appid=? AND owner_id=?", g.AppID, g.owner)
		if num(count["total"]) >= int64(g.capacity()) {
			fail(409, "GB_FULL", "云端卡带已满，请先下架部分游戏")
		}
		var objectName any
		if file != "" {
			objectName = file
		}
		if !t.insertUnique("INSERT INTO "+g.table()+"(appid,owner_id,sha,name,object_name,byte_size,sealed_key) VALUES (?,?,?,?,?,?,?)",
			g.AppID, g.owner, info.sha, info.name, objectName, info.size, sealed) {
			fail(409, "GB_EXISTS", "该文件已入库")
		}
	})
	return M{"status": status}
}
