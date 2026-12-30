package main

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestGBCompatibility(t *testing.T) {
	app := &App{AppID: "wx1111111111111111", Secret: "go-local-test"}
	g := gbLibrary{testContext(app), "7", false}
	if g.rawPrefix() != "r1_acb0e5f9f7c7173fe42d80a5_" {
		t.Fatal("shared prefix")
	}
	private := gbLibrary{g.C, g.owner, true}
	if private.rawPrefix() != "r1_6148b35efefcb38c61cb8756_" {
		t.Fatal("personal prefix")
	}
	// Generated with the original server's Node crypto API and test-only data.
	legacy, err := hex.DecodeString("01010101010101010101010146d01bca6f1f5838a573653e33b7235cd203504dfed909b856ca5cdc3cd0db08c1108191277381af3d8cd562eb825e1d")
	must(err)
	seed, sha := strings.Repeat("a", 64), strings.Repeat("c", 64)
	if g.unseal(sha, "old.bin", 32768, legacy) != seed {
		t.Fatal("existing sealed row")
	}
	saved := g.seal(sha, "new.bin", 32768, seed)
	if len(saved) != 60 || g.unseal(sha, "new.bin", 32768, saved) != seed {
		t.Fatal("legacy round trip")
	}
	if supportedReflux([]string{"reflux-v1"}) != 3 || supportedReflux([]string{"reflux-v2"}) != 4 ||
		supportedReflux([]string{"reflux-v1", "reflux-v2"}) != 0 {
		t.Fatal("release capabilities")
	}
	for _, v := range []any{-1, 1024, 40000, 16777216, "32768", true} {
		gameFails(t, "GB_INVALID_SIZE", func() { gbBytes(M{"bytes": v}) })
	}
}

func gbTestCover() string {
	im := image.NewRGBA(image.Rect(0, 0, 128, 128))
	draw.Draw(im, im.Bounds(), image.NewUniform(color.RGBA{37, 174, 113, 255}), image.Point{}, draw.Src)
	var b bytes.Buffer
	must(png.Encode(&b, im))
	return base64.StdEncoding.EncodeToString(b.Bytes())
}

func TestGBCovers(t *testing.T) {
	a := &App{DatabaseDir: "../api/database"}
	a.loadGallery()
	want := 100
	if _, err := os.Stat(filepath.Join(a.DatabaseDir, gbBoxArtFile)); err == nil {
		want += gbBoxCount
	} else if !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if a.gbCoverCount != want || len(a.defaultArt.mono) != 4096 {
		t.Fatal("missing sticker gallery")
	}
	image := normalizeCover(gbTestCover())
	if !webpHeader(image) || !bytes.Equal(packMono(image), bytes.Repeat([]byte{0x55}, 4096)) {
		t.Fatal("cover color packing")
	}
	gameFails(t, "GB_INVALID_COVER", func() { normalizeCover("AAAA") })
}

type gbTestBucket map[string][]byte

func (bucket gbTestBucket) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host != gbHost || req.Method != "GET" || !strings.Contains(req.URL.RawQuery, "q-signature=") {
		return nil, fmt.Errorf("unexpected object request")
	}
	data, ok := bucket[req.URL.Path]
	code := 200
	if !ok {
		code = 404
	}
	return &http.Response{StatusCode: code, ContentLength: int64(len(data)), Body: io.NopCloser(bytes.NewReader(data))}, nil
}

// Synthetic data with the same validation header as the existing Node tests.
func gbTestBytes() []byte {
	b := make([]byte, 32768)
	copy(b, randomHex(32))
	marker, err := base64.StdEncoding.DecodeString("zu1mZswNAAsDcwCDAAwADQAIER+IiQAO3Mxu5t3d2Zm7u2djbg7szN3cmZ+7uTM+")
	must(err)
	copy(b[0x104:], marker)
	for _, v := range b[0x134:0x14d] {
		b[0x14d] -= v + 1
	}
	return b
}

func TestGBLibraryIntegration(t *testing.T) {
	a := testApp(t)
	c := testContext(a)
	a.loadGallery()
	a.Storage = true
	a.cos.expiry = time.Now().Add(time.Minute)
	a.cos.value = M{"TmpSecretId": "example", "TmpSecretKey": "local-test", "Token": "example", "ExpiredTime": time.Now().Unix() + 600}
	bucket := gbTestBucket{}
	a.HTTP.Transport = bucket
	root, player := addGameTestUser(c), addGameTestUser(c)
	c.exec("INSERT INTO game_admin_authority(appid,user_id) VALUES (?,?)", a.AppID, root.id)
	admin, web, device, binding := randomHex(32), randomHex(32), randomHex(32), randomHex(16)
	expires := iso(time.Now().Add(time.Hour))
	c.createSession(Session{Hash: hash(admin), Kind: "admin", UserID: root.id, ExpiresAt: expires})
	c.exec("INSERT INTO game_device_binding(id,user_id,device_hash,aiui_app_id) VALUES (?,?,?,'pocket-gb')", binding, player.id, randomHex(32))
	c.createSession(Session{Hash: hash(device), Kind: "device", UserID: player.id, ExpiresAt: expires, GameID: "pocket-gb", DeviceBindingID: binding})
	c.exec("INSERT INTO game_device_signature(binding_id,request_id) VALUES (?,?)", binding, randomHex(16))
	c.exec("INSERT INTO gb_browser_session(token_hash,binding_id,expires_at) VALUES (?,?,?)", hash(web), binding, sqlDate(date(expires)))

	// Use a fresh client IP per test so request limits still apply within each run.
	remote := "[fd00::" + randomHex(2) + ":" + randomHex(2) + "]:5000"
	// Browser endpoints use a same-origin cookie, while devices use bearers.
	call := func(token, path string, body M) (int, M) {
		method := "GET"
		var data []byte
		if body != nil {
			method = "POST"
			b, e := json.Marshal(body)
			must(e)
			data = b
		}
		r := httptest.NewRequest(method, "/api/v1"+path, bytes.NewReader(data))
		r.Header.Set("Origin", a.Origin)
		r.Header.Set("Content-Type", "application/json")
		r.RemoteAddr = remote
		if token == admin || token == web {
			r.AddCookie(&http.Cookie{Name: adminCookieName, Value: token})
		} else if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		a.handler().ServeHTTP(w, r)
		if w.Header().Get("Cache-Control") != "no-store" {
			t.Error("unexpected caching")
		}
		if w.Header().Get("Content-Type") == "image/webp" {
			return w.Code, M{"webp": w.Body.Bytes()}
		}
		var result M
		must(json.Unmarshal(w.Body.Bytes(), &result))
		return w.Code, result
	}
	expect := func(want int, token, path string, body M) M {
		t.Helper()
		code, result := call(token, path, body)
		if code != want {
			t.Fatalf("%s expected %d got %d %v", path, want, code, result["error"])
		}
		return result
	}
	pair := expect(200, "", "/gb/pair", M{})
	paired := str(pair["token"])
	if !gbCode.MatchString(str(pair["code"])) {
		t.Fatal("pairing digits")
	}
	expect(403, paired, "/gb/games", nil)
	expect(401, web, "/admin/gb/library", nil)
	var approvals [2]int
	var wg sync.WaitGroup
	for i := range approvals {
		wg.Go(func() { approvals[i], _ = call(admin, "/admin/gb/pair", M{"code": pair["code"]}) })
	}
	wg.Wait()
	if !((approvals[0] == 200 && approvals[1] == 404) || (approvals[0] == 404 && approvals[1] == 200)) {
		t.Fatalf("pair approvals %v", approvals)
	}
	expect(200, paired, "/gb/games", nil)
	packageToken := "aix_" + randomHex(32)
	expect(401, packageToken, "/gb/games", nil)
	grant := M{"enabled": true, "fingerprint": hash(packageToken)}
	expect(200, admin, "/admin/gb/package", grant)
	expect(200, admin, "/admin/gb/package", grant)
	expect(401, packageToken, "/admin/gb/library", nil)
	expect(200, packageToken, "/gb/games", nil)

	// Legacy encrypted rows remain downloadable by authorized paired devices.
	cart := gbTestBytes()
	seed := randomHex(32)
	key, e := hex.DecodeString(seed)
	must(e)
	block, e := aes.NewCipher(key)
	must(e)
	encrypted := make([]byte, len(cart))
	cipher.NewCTR(block, make([]byte, aes.BlockSize)).XORKeyStream(encrypted, cart)
	bucket["/gb/legacy.bin"] = encrypted
	oldSHA := hash(string(cart))
	legacy := M{"url": gbOrigin + "legacy.bin", "name": "旧卡", "sha": oldSHA, "bytes": len(cart), "seed": seed}
	expect(200, admin, "/admin/gb/games", legacy)
	if expect(200, paired, "/gb/games/"+oldSHA+"/download", nil)["seed"] != seed {
		t.Fatal("legacy ticket")
	}
	expect(422, web, "/admin/gb/personal/games", legacy)

	raw := gbTestBytes()
	sha := hash(string(raw))
	md := fmt.Sprintf("%x", md5.Sum(raw))
	meta := M{"bytes": len(raw), "header": base64.StdEncoding.EncodeToString(raw[0x100:0x150]), "sha": sha, "storage": "raw"}
	signed := text(expect(200, admin, "/admin/gb/uploads", meta)["url"])
	url, auth, _ := strings.Cut(signed, "?")
	if !strings.Contains(auth, "content-length;content-type;host;x-cos-forbid-overwrite") || !gbRawObject.MatchString(gbObject(url)) {
		t.Fatal("upload grant")
	}
	bucket["/gb/"+gbObject(url)] = raw
	publish := M{"url": url, "bytes": len(raw), "sha": sha, "name": "卡带", "storage": "raw", "md5": md}
	expect(404, web, "/admin/gb/personal/games", publish)
	expect(200, admin, "/admin/gb/games", publish)
	expect(200, admin, "/admin/gb/games", publish)
	expect(200, admin, "/admin/gb/reads", M{"url": url})
	expect(404, web, "/admin/gb/personal/reads", M{"url": url})
	cover := M{"sha": sha, "image": gbTestCover()}
	expect(200, admin, "/admin/gb/cover", cover)
	expect(200, admin, "/admin/gb/cover", cover)
	custom := expect(200, admin, "/admin/gb/games/"+sha+"/cover", nil)["webp"].([]byte)
	if !webpHeader(custom) {
		t.Fatal("cover")
	}
	if d := expect(200, packageToken, "/gb/games/"+sha+"/download", nil); d["seed"] != nil || !strings.HasPrefix(text(d["url"]), url+"?") {
		t.Fatal("raw ticket")
	}
	private := "/admin/gb/personal"
	personal := "/games/pocket-gb/gb/games"
	expect(401, packageToken, personal, nil)
	expect(404, device, personal+"/"+sha+"/download", nil)
	lookup := M{"sha": sha, "md5": md, "proof": randomHex(32), "bytes": len(raw), "name": "个人卡"}
	if expect(200, web, private+"/reuse", lookup)["status"] != "upload" {
		t.Fatal("wrong proof")
	}
	lookup["proof"] = hash("\x01" + string(raw))
	var reused [2]any
	for i := range reused {
		wg.Go(func() {
			code, result := call(web, private+"/reuse", lookup)
			if code != 200 {
				t.Errorf("reuse status %d", code)
			}
			reused[i] = result["status"]
		})
	}
	wg.Wait()
	if !((reused[0] == "added" && reused[1] == "existing") || (reused[1] == "added" && reused[0] == "existing")) {
		t.Fatalf("reuse outcomes %v", reused)
	}
	linked := expect(200, web, private+"/library", nil)["games"].([]any)[0].(M)
	if linked["url"] != nil || linked["coverSource"] != "default" || linked["system"] != "GB" {
		t.Fatal("shared metadata exposed")
	}
	mono := expect(200, device, personal+"?covers=mono2", nil)["games"].([]any)[0].(M)["mono"]
	if mono != base64.StdEncoding.EncodeToString(a.defaultArt.mono) {
		t.Fatal("private sticker")
	}
	expect(200, admin, "/admin/gb/remove", M{"sha": sha})
	expect(404, paired, "/gb/games/"+sha+"/download", nil)
	if !strings.HasPrefix(text(expect(200, device, personal+"/"+sha+"/download", nil)["url"]), url+"?") {
		t.Fatal("linked download")
	}
	expect(200, web, private+"/remove", M{"sha": sha})
	expect(404, device, personal+"/"+sha+"/download", nil)

	checkGBSystems(t, c, bucket, expect,
		gbTestShelf{private, web, personal, device},
		gbTestShelf{"/admin/gb", admin, "/gb/games", packageToken})

	for _, r := range gbReleases {
		file := (gbLibrary{c, root.id, false}).rawPrefix() + randomHex(20) + ".bin"
		c.exec("INSERT INTO gb_cartridge(appid,owner_id,sha,name,object_name,byte_size) VALUES (?,?,?,?,?,?)", a.AppID, root.id, r.sha, "test", file, r.size)
	}
	if len(expect(200, paired, "/gb/games?gbc=reflux-v2", nil)["games"].([]any)) != 1 {
		t.Fatal("paired color visibility")
	}
	if len(expect(200, packageToken, "/gb/games?gbc=reflux-v2", nil)["games"].([]any)) != 5 {
		t.Fatal("package color visibility")
	}
	download := "/gb/games/" + gbReleases[3].sha + "/download"
	expect(404, packageToken, download+"?gbc=reflux-v1", nil)
	expect(200, packageToken, download+"?gbc=reflux-v2", nil)
	// Multi-system support is independent of the pinned release allowlist.
	expect(404, packageToken, download+gbSystemsQuery, nil)
	expect(404, paired, download+gbSystemsQuery+"&gbc=reflux-v2", nil)
	expect(200, packageToken, download+gbSystemsQuery+"&gbc=reflux-v2", nil)
	plain := expect(200, packageToken, "/gb/games"+gbSystemsQuery, nil)["games"].([]any)
	if len(plain) != 1 || plain[0].(M)["sha"] != oldSHA || plain[0].(M)["system"] != "GB" {
		t.Fatal("unindexed encrypted GB or pinned release visibility")
	}
	featured := expect(200, packageToken, "/gb/games"+gbSystemsQuery+"&gbc=reflux-v2", nil)["games"].([]any)
	if len(featured) != len(gbReleases)+1 {
		t.Fatal("missing featured releases")
	}
	for i, r := range gbReleases {
		row := featured[i].(M)
		if row["sha"] != r.sha || row["system"] != "GBC" || row["author"] != "reflux" || row["gbc"] != true {
			t.Fatalf("incorrect featured release at %d", i)
		}
	}
	devices := expect(200, admin, "/admin/gb/library", nil)["devices"].([]any)
	expect(200, admin, "/admin/gb/revoke", M{"id": devices[0].(M)["id"]})
	expect(401, paired, "/gb/games", nil)
	grant["enabled"] = false
	expect(200, admin, "/admin/gb/package", grant)
	expect(401, packageToken, "/gb/games", nil)
	c.exec("DELETE FROM game_device_binding WHERE id=?", binding)
	expect(401, web, private+"/library", nil)
	expect(401, device, personal, nil)
}

const gbSystemsQuery = "?systems=gb-gbc-fc-v1"

type gbTestShelf struct {
	webPath, cookie, devicePath, token string
}

func checkGBSystems(t *testing.T, c *C, bucket gbTestBucket, expect func(int, string, string, M) M, personal, shared gbTestShelf) {
	t.Helper()
	compatible, color := gbTestBytes(), gbTestBytes()
	compatible[0x143] = 0x80
	compatible[0x14d] -= 0x80
	color[0x143] = 0xc0
	color[0x14d] -= 0xc0
	fc := make([]byte, 16+16384)
	copy(fc, []byte{'N', 'E', 'S', 0x1a, 1})
	for _, tc := range []struct {
		system string
		rom    []byte
	}{{"GB", compatible}, {"GBC", color}, {"FC", fc}} {
		rom := tc.rom
		sha := hash(string(rom))
		md := fmt.Sprintf("%x", md5.Sum(rom))
		meta := M{"bytes": len(rom), "sha": sha, "storage": "raw", "header": base64.StdEncoding.EncodeToString(rom[0x100:0x150])}
		if tc.system == "FC" {
			expect(422, personal.cookie, personal.webPath+"/uploads", meta)
			meta["header"] = base64.StdEncoding.EncodeToString(rom[:16])
		}
		signed := expect(200, personal.cookie, personal.webPath+"/uploads", meta)
		url, _, _ := strings.Cut(text(signed["url"]), "?")
		bucket["/gb/"+gbObject(url)] = rom
		// The client-supplied label must never override the inspected object.
		publish := M{"name": "test", "sha": sha, "bytes": len(rom), "md5": md, "storage": "raw", "url": url, "system": "GB"}
		expect(200, personal.cookie, personal.webPath+"/games", publish)
		if got := str(c.one("SELECT console_type FROM gb_rom WHERE appid=? AND sha=?", c.AppID, sha)["console_type"]); got != tc.system {
			t.Fatalf("indexed %s as %s", tc.system, got)
		}
		if tc.system == "GBC" {
			// Simulate an older index with the migration default and a cold validation cache.
			c.exec("UPDATE gb_rom SET console_type='GB' WHERE appid=? AND sha=?", c.AppID, sha)
			c.gbMu.Lock()
			delete(c.gbValidated, sha)
			c.gbMu.Unlock()
		}
		lookup := M{"sha": sha, "bytes": len(rom), "name": "linked", "md5": md, "proof": hash("\x01" + string(rom))}
		if expect(200, shared.cookie, shared.webPath+"/reuse", lookup)["status"] != "added" {
			t.Fatalf("%s reuse failed", tc.system)
		}
		if tc.system == "FC" {
			c.App.migrate(c.Ctx)
		}

		find := func(token, path string) M {
			for _, v := range expect(200, token, path, nil)["games"].([]any) {
				if row := v.(M); row["sha"] == sha {
					return row
				}
			}
			return nil
		}
		for _, shelf := range []gbTestShelf{personal, shared} {
			row := find(shelf.cookie, shelf.webPath+"/library")
			if row["system"] != tc.system || (shelf == shared && row["url"] != nil) {
				t.Fatalf("%s web metadata in %s", tc.system, shelf.webPath)
			}
			download := shelf.devicePath + "/" + sha + "/download"
			duplicate := gbSystemsQuery + "&systems=gb-gbc-fc-v1"
			for _, query := range []string{"", "?gbc=reflux-v2", "?systems=unknown", duplicate} {
				legacy := find(shelf.token, shelf.devicePath+query)
				if _, tagged := legacy["system"]; tagged || (legacy != nil) != (tc.system == "GB") {
					t.Fatalf("legacy visibility for %s in %s%s", tc.system, shelf.devicePath, query)
				}
			}
			if tc.system == "GB" {
				expect(200, shelf.token, download, nil)
			} else {
				expect(404, shelf.token, download, nil)
				expect(404, shelf.token, download+duplicate, nil)
			}
			if find(shelf.token, shelf.devicePath+gbSystemsQuery)["system"] != tc.system {
				t.Fatalf("multi-system list for %s in %s", tc.system, shelf.devicePath)
			}
			multi := find(shelf.token, shelf.devicePath+gbSystemsQuery+"&covers=mono2")
			if multi["system"] != tc.system || multi["mono"] == nil {
				t.Fatalf("multi-system cover for %s in %s", tc.system, shelf.devicePath)
			}
			ticket := expect(200, shelf.token, download+gbSystemsQuery, nil)
			if ticket["seed"] != nil || ticket["bytes"] != float64(len(rom)) || !strings.HasPrefix(text(ticket["url"]), url+"?") {
				t.Fatalf("multi-system download for %s in %s", tc.system, shelf.devicePath)
			}
			expect(200, shelf.cookie, shelf.webPath+"/remove", M{"sha": sha})
			expect(404, shelf.token, download+gbSystemsQuery, nil)
		}
	}
}
