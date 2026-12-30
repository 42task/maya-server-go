package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Generated with the original TypeScript device-security functions. This
// catches accidental changes in key derivation or JSON escaping across ports.
func TestDeviceNodeVectors(t *testing.T) {
	master, required, err := deviceSecurityConfig("", "", "sample")
	if err != nil || required {
		t.Fatal("invalid default configuration")
	}
	id := strings.Repeat("12", 16)
	key := deviceKey(master, id)
	uri := "/api/v1/bindings/device?bindingId=" + id + "&scope=device"
	tests := [][2]string{
		{hex.EncodeToString(key), "c8c88f69d71c90e90ddc32c8169c8c6666270123ba535017ceb9740d729e6883"},
		{deviceBLEKey(master, "pocket-gb", id), "bff6ee6dadd55cbdfb0dd791008fb7ded50377b0f8bb7345a244d5f4f6078c95"},
		{devicePairingToken(master, id, strings.Repeat("34", 32)), "003ab9ddc860fe89ad3213ca271ed3e80d742a7c7242da692aafa7bbc3f644f5"},
		{hex.EncodeToString(deviceMAC(key, "leqi-device-v1", "https://example.test", "DELETE", uri, hash(""), id, "1234567890", strings.Repeat("56", 16))),
			"868f4f39bab22133cc07bebf6a775c57f301b6a4c101462fa81aa76cb542b696"},
	}
	for i, pair := range tests {
		if pair[0] != pair[1] {
			t.Fatalf("mismatch in Node vector %d", i)
		}
	}
	if _, _, err := deviceSecurityConfig("bad", "true", "x"); err == nil {
		t.Fatal("malformed key accepted")
	}
	if _, _, err := deviceSecurityConfig("", "yes", "x"); err == nil {
		t.Fatal("malformed switch accepted")
	}
	if key, required, e := deviceSecurityConfig(hex.EncodeToString(master), "true", "other"); e != nil || !required || !bytes.Equal(key, master) {
		t.Fatal("explicit key mismatch")
	}
}

type deviceTransport func(*http.Request) (*http.Response, error)

func (f deviceTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func fakeRokid(t *testing.T, reply string) *http.Client {
	t.Helper()
	return &http.Client{Transport: deviceTransport(func(r *http.Request) (*http.Response, error) {
		var body M
		if r.URL.String() != rokidCheckURL || r.Method != "POST" || r.Header.Get("Content-Type") != "application/json" ||
			json.NewDecoder(r.Body).Decode(&body) != nil || body["developerSk"] != "test" || body["accountId"] == nil || body["code"] == nil {
			t.Error("unexpected provider request")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(reply))}, nil
	})}
}

func TestDeviceRokidValidation(t *testing.T) {
	for _, tc := range []struct {
		data               string
		valid, unavailable bool
	}{
		{`{"code":1,"data":{"checkResult":true}}`, true, false},
		{`{"code":1,"data":{"checkResult":false}}`, false, false},
		{`{"code":2}`, false, false},
		{`{"code":1,"data":{"checkResult":"true"}}`, false, true},
		{`{"code":"1","data":{"checkResult":true}}`, false, true},
		{"bad", false, true},
	} {
		func() {
			defer func() {
				err := recover()
				if tc.unavailable {
					if e, ok := err.(apiError); !ok || e.Code != "ROKID_UNAVAILABLE" || e.Status != 502 {
						t.Fatal("unexpected provider failure handling")
					}
				} else if err != nil {
					panic(err)
				}
			}()
			c := C{App: &App{RokidSK: "test", HTTP: fakeRokid(t, tc.data)}, Ctx: context.Background()}
			if c.checkRokidProof("account", "code") != tc.valid {
				t.Error("provider proof mismatch")
			}
		}()
	}
}

type deviceFixture struct {
	t      *testing.T
	a      *App
	c      *C
	remote string
}

func newDeviceFixture(t *testing.T) *deviceFixture {
	a := testApp(t)
	a.RokidSK = "test"
	a.HTTP = fakeRokid(t, `{"code":1,"data":{"checkResult":true}}`)
	a.RequireSignatures = false
	return &deviceFixture{t: t, a: a, c: testContext(a), remote: randomHex(6) + ".test:12345"}
}

func (f *deviceFixture) mini() (string, string) {
	f.t.Helper()
	id, err := f.c.exec(`INSERT INTO game_user(appid,openid,phone,phone_verified_at)
		VALUES (?,?,?,UTC_TIMESTAMP(3))`, f.a.AppID, randomHex(16), "test-only").LastInsertId()
	if err != nil {
		f.t.Fatal(err)
	}
	userID, token := str(id), randomHex(32)
	f.c.createSession(Session{Kind: "mini", Hash: hash(token), UserID: userID, ExpiresAt: iso(time.Now().Add(time.Hour))})
	f.t.Cleanup(func() {
		f.c.exec("DELETE FROM game_session WHERE user_id=?", userID)
		f.c.exec("DELETE FROM game_device_binding WHERE user_id=?", userID)
		f.c.exec("DELETE FROM game_rokid_binding WHERE user_id=?", userID)
		f.c.exec("DELETE FROM game_user WHERE id=?", userID)
	})
	return userID, token
}

func deviceTestRequest(origin, method, path string, actor any, body M) *http.Request {
	var raw []byte
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	r := httptest.NewRequest(method, "/api/v1"+path, bytes.NewReader(raw))
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	switch v := actor.(type) {
	case string:
		r.Header.Set("Authorization", "Bearer "+v)
	case M:
		r.Header.Set("Authorization", "Bearer "+str(v["accessToken"]))
		ts, nonce := strconv.FormatInt(time.Now().Unix(), 10), randomHex(16)
		key, err := hex.DecodeString(str(v["signingKey"]))
		must(err)
		proof := deviceMAC(key, "leqi-device-v1", origin, method, r.RequestURI, hash(string(raw)), str(v["bindingId"]), ts, nonce)
		r.Header.Set("X-Device-Timestamp", ts)
		r.Header.Set("X-Device-Nonce", nonce)
		r.Header.Set("X-Device-Signature", hex.EncodeToString(proof))
	}
	return r
}

func (f *deviceFixture) do(r *http.Request, want int) M {
	f.t.Helper()
	r.RemoteAddr = f.remote
	w := httptest.NewRecorder()
	f.a.handler().ServeHTTP(w, r)
	var out M
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		f.t.Fatal(err)
	}
	if w.Code != want || w.Header().Get("Cache-Control") != "no-store" {
		detail, _ := out["error"].(M)
		f.t.Fatalf("%s %s returned %d (%s), expected %d", r.Method, r.URL.Path, w.Code, str(detail["code"]), want)
	}
	if want >= 400 && (out["user"] != nil || out["signingKey"] != nil || out["accessToken"] != nil) {
		f.t.Fatal("unexpected login fields in error")
	}
	return out
}

func (f *deviceFixture) request(method, path string, actor any, body M, want int) M {
	f.t.Helper()
	return f.do(deviceTestRequest(f.a.Origin, method, path, actor, body), want)
}

func (f *deviceFixture) ticket(scope, mini string, secure bool) string {
	f.t.Helper()
	qr := f.request("POST", scope+"/bindings", mini, M{"secure": secure}, 200)
	raw, err := base64.StdEncoding.DecodeString(str(qr["qrPngBase64"]))
	if err != nil {
		f.t.Fatal("invalid base64")
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(raw))
	if err != nil || cfg.Width != 360 || cfg.Height != 360 {
		f.t.Fatal("invalid QR PNG")
	}
	u, err := url.Parse(str(qr["qrText"]))
	if err != nil || u.Scheme+"://"+u.Host != f.a.Origin || u.Path != "/bind" ||
		(u.Query().Get("mode") == "secure") != secure || u.Query().Get("gameId") != strings.TrimPrefix(scope, "/games/") {
		f.t.Fatal("invalid QR URL")
	}
	return u.Query().Get("ticket")
}

func TestDeviceSecurePairingAndCrossGameLogin(t *testing.T) {
	f := newDeviceFixture(t)
	owner, mini := f.mini()
	_, other := f.mini()
	const gb = "/games/pocket-gb"
	const coast = "/games/storm-coast"
	const pending = gb + "/bindings/device/pending"
	f.request("POST", gb+"/bindings", mini, M{}, 403)
	ticket := f.ticket(gb, mini, true)
	agent := randomHex(16)
	chosen := f.request("POST", pending, nil, M{"ticket": ticket, "agentDeviceId": agent}, 200)
	rival := f.request("POST", pending, nil, M{"ticket": ticket, "agentDeviceId": randomHex(16)}, 200)
	if chosen["confirmationCode"] == rival["confirmationCode"] || len(str(chosen["confirmationCode"])) != 6 {
		t.Fatal("invalid confirmation codes")
	}
	items := f.request("POST", pending+"/list", mini, M{"ticket": ticket}, 200)["items"].([]any)
	if len(items) != 2 || items[0].(M)["claimSecret"] != nil {
		t.Fatal("wrong list")
	}
	path := pending + "/" + str(chosen["requestId"])
	proof := M{"claimSecret": chosen["claimSecret"]}
	if f.request("POST", path+"/redeem", nil, proof, 200)["status"] != "pending" {
		t.Fatal("unexpected redemption")
	}
	f.request("POST", path+"/confirm", other, M{}, 410)
	f.request("POST", path+"/confirm", mini, M{}, 200)
	f.request("POST", pending+"/"+str(rival["requestId"])+"/confirm", mini, M{}, 409)
	device := f.request("POST", path+"/redeem", nil, proof, 200)
	if !reflect.DeepEqual(device, f.request("POST", path+"/redeem", nil, proof, 200)) {
		t.Fatal("redemption changed")
	}
	if device["user"].(M)["id"] != owner || len(str(device["signingKey"])) != 64 {
		t.Fatal("wrong owner or key")
	}
	f.request("GET", "/me", device, nil, 403)
	f.request("GET", gb+"/me", device, nil, 200)
	ble := f.request("POST", gb+"/bindings/device/ble-key", mini, M{}, 200)
	if ble["bleKey"] != deviceBLEKey(f.a.MasterKey, "pocket-gb", str(device["bindingId"])) || ble["signingKey"] != nil {
		t.Fatal("invalid BLE grant")
	}
	f.request("POST", gb+"/bindings/device/ble-key", other, M{}, 404)
	f.request("POST", gb+"/bindings/device/ble-key", mini, M{"userId": owner}, 422)

	account := randomHex(12)
	credentials := M{"agentDeviceId": agent, "accountId": account, "accountCode": randomHex(16)}
	link := gb + "/bindings/device/rokid"
	f.request("POST", link, device["accessToken"], credentials, 403)
	signed := deviceTestRequest(f.a.Origin, "POST", link, device, credentials)
	clone := func(suffix string) *http.Request {
		r := signed.Clone(t.Context())
		raw, _ := json.Marshal(credentials)
		r.Body = io.NopCloser(bytes.NewReader(append(raw, []byte(suffix)...)))
		r.ContentLength = int64(len(raw) + len(suffix))
		return r
	}
	if f.do(clone(" "), 403)["error"].(M)["code"] != "DEVICE_SIGNATURE_INVALID" {
		t.Fatal("incorrect digest handling")
	}
	f.do(signed, 200)
	if f.do(clone(""), 403)["error"].(M)["code"] != "DEVICE_SIGNATURE_REPLAY" {
		t.Fatal("nonce replay handling")
	}
	f.request("POST", coast+"/auth/rokid", nil, credentials, 401)
	credentials["accountCode"], credentials["agentDeviceId"] = randomHex(16), randomHex(16)
	restored := f.request("POST", coast+"/auth/rokid", nil, credentials, 200)
	if restored["bindingId"] == device["bindingId"] || restored["user"].(M)["id"] != owner {
		t.Fatal("unexpected restored binding")
	}
	view := f.request("GET", coast+"/me", restored, nil, 200)
	if view["sessionKind"] != "device" || view["signed"] != true || view["rokidBound"] != true || view["deviceBound"] != true {
		t.Fatal("wrong gateway profile")
	}
	f.request("DELETE", gb+"/bindings/device?bindingId="+str(device["bindingId"])+"&scope=device", device, nil, 409)
	unlinked := f.request("DELETE", coast+"/bindings/rokid?bindingId="+str(restored["bindingId"]), restored, nil, 200)
	if len(unlinked["unlinked"].([]any)) != 2 {
		t.Fatal("cross-game unlink incomplete")
	}
	f.request("GET", gb+"/me", device, nil, 401)
	f.request("GET", coast+"/me", restored, nil, 401)
	f.request("GET", "/me/bindings", mini, nil, 200)
}

func TestDeviceLegacyUpgradeAndReferral(t *testing.T) {
	f := newDeviceFixture(t)
	inviter, _ := f.mini()
	owner, mini := f.mini()
	f.c.exec("INSERT INTO game_referral(inviter_id,invitee_id) VALUES (?,?)", inviter, owner)
	t.Cleanup(func() { f.c.exec("DELETE FROM game_referral WHERE invitee_id=?", owner) })
	agent := randomHex(16)
	body := M{"ticket": f.ticket("", mini, false), "agentDeviceId": agent}
	legacy := f.request("POST", "/bindings/device/claim", nil, body, 200)
	f.request("POST", "/bindings/device/claim", nil, body, 410)
	token := str(legacy["accessToken"])
	s := f.c.session(hash(token))
	if s.AgentDeviceID != hash("agent-device:"+agent) || s.DeviceSigning {
		t.Fatal("wrong device metadata")
	}
	if f.c.one("SELECT qualified_at FROM game_referral WHERE invitee_id=?", owner)["qualified_at"] == nil {
		t.Fatal("referral was not qualified")
	}
	f.request("POST", "/bindings/device/ble-key", mini, M{}, 403)
	const pending = "/bindings/device/pending"
	u := f.request("POST", pending, token, M{"agentDeviceId": agent}, 200)
	path := fmt.Sprintf("%s/%s", pending, u["requestId"])
	f.request("POST", path+"/confirm", mini, M{}, 200)
	proof := M{"claimSecret": u["claimSecret"]}
	f.request("POST", path+"/redeem", nil, proof, 409)
	f.a.RequireSignatures = true
	f.request("POST", "/bindings", mini, M{}, 403)
	updated := f.request("POST", path+"/redeem", token, proof, 200)
	if updated["accessToken"] != token || updated["expiresAt"] != s.ExpiresAt || updated["bindingId"] != s.DeviceBindingID {
		t.Fatal("upgrade rotated existing credential")
	}
	f.request("POST", "/auth/logout", token, M{}, 403)
	f.request("POST", "/auth/logout", updated, M{}, 200)
	f.request("GET", "/me", token, nil, 401)
	f.request("DELETE", "/bindings/device", mini, nil, 200)
	if f.request("GET", "/me", mini, nil, 200)["bound"] != false {
		t.Fatal("stale binding")
	}
}

func TestDeviceLegacyRokidRecovery(t *testing.T) {
	f := newDeviceFixture(t)
	uid, mini := f.mini()
	account := randomHex(16)
	credential := func() M { return M{"accountId": account, "accountCode": randomHex(16)} }
	f.request("POST", "/auth/rokid", nil, credential(), 404)
	invite := credential()
	invite["ticket"] = f.ticket("", mini, false)
	original := f.request("POST", "/bindings/claim", nil, invite, 200)
	recovered := f.request("POST", "/auth/rokid", nil, credential(), 200)
	if original["accessToken"] == recovered["accessToken"] || recovered["user"].(M)["id"] != uid {
		t.Fatal("unexpected session recovery")
	}
	profile := f.request("GET", "/me", mini, nil, 200)
	if profile["deviceBound"] != false || profile["rokidBound"] != true || !idRE.MatchString(str(profile["rokidBindingId"])) {
		t.Fatal("invalid legacy profile")
	}
	next := credential()
	next["agentDeviceId"] = randomHex(16)
	f.request("POST", "/games/pocket-gb/auth/rokid", nil, next, 404)
	f.request("POST", "/bindings/device/claim", nil, M{"ticket": f.ticket("", mini, false), "agentDeviceId": randomHex(16)}, 409)
	f.request("DELETE", "/bindings/rokid", mini, nil, 200)
	f.request("GET", "/me", original["accessToken"], nil, 401)
	f.request("GET", "/me", recovered["accessToken"], nil, 401)
	f.request("POST", "/auth/rokid", nil, credential(), 404)
}

func TestDeviceConcurrentClaims(t *testing.T) {
	f := newDeviceFixture(t)
	first, mini1 := f.mini()
	second, mini2 := f.mini()
	claim := func(mini, device string) *http.Request {
		return deviceTestRequest(f.a.Origin, "POST", "/bindings/device/claim", nil, M{"ticket": f.ticket("", mini, false), "agentDeviceId": device})
	}
	race := func(left, right *http.Request) [2]int {
		ch := make(chan int, 2)
		for _, req := range []*http.Request{left, right} {
			req.RemoteAddr = f.remote
			go func() {
				w := httptest.NewRecorder()
				f.a.handler().ServeHTTP(w, req)
				ch <- w.Code
			}()
		}
		a, b := <-ch, <-ch
		return [2]int{min(a, b), max(a, b)}
	}
	shared := randomHex(16)
	if statuses := race(claim(mini1, shared), claim(mini2, shared)); statuses != [2]int{200, 409} {
		t.Fatal("ownership arbitration", statuses)
	}
	owner := str(f.c.one("SELECT user_id FROM game_device_binding WHERE aiui_app_id=? AND device_hash=?", gameID, hash("agent-device:"+shared))["user_id"])
	token := map[string]string{first: mini1, second: mini2}[owner]
	if token == "" {
		t.Fatal("missing owner")
	}
	if statuses := race(claim(token, randomHex(16)), claim(token, randomHex(16))); statuses != [2]int{200, 200} {
		t.Fatal("replacement serialization", statuses)
	}
	if active := f.c.query("SELECT token_hash FROM game_session WHERE user_id=? AND kind='device' AND revoked_at IS NULL", owner); len(active) != 1 {
		t.Fatal("multiple live credentials after replacement")
	}
}
