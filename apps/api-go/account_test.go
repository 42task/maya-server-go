package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestHTTPContract(t *testing.T) {
	a := &App{}
	h := a.handler()
	for _, test := range []struct {
		method, path, ct, body string
		status                 int
		code                   string
	}{
		{"GET", "/api/v1/games", "", "", 200, ""},
		{"GET", "/api/v1/games/", "", "", 200, ""},
		{"GET", "/api/v1/unknown", "", "", 404, "NOT_FOUND"},
		{"POST", "/api/v1/auth/wechat", "text/plain", "a", 415, "INVALID_JSON"},
		{"POST", "/api/v1/auth/wechat", "application/json", "[]", 415, "INVALID_JSON"},
		{"POST", "/api/v1/auth/wechat", "application/json", "{", 400, "INVALID_JSON"},
		{"POST", "/api/v1/auth/wechat", "application/json", strings.Repeat("a", 12289), 413, "BODY_TOO_LARGE"},
		{"POST", "/api/v1/games/" + gameID + "/play-events", "text/plain", strings.Repeat("x", 20000), 200, ""},
		{"POST", "/api/v1/games/" + gameID + "/telemetry/batches", "application/json", "{", 200, ""},
		{"POST", "/api/v1/games/storm-coast/play-events", "", "", 404, "GAME_NOT_FOUND"},
		{"POST", "/api/v1/me/avatar", "multipart/form-data", "a", 401, "LOGIN_REQUIRED"},
		{"GET", "/api/v1/games/pocket-gb/me?gameId=" + gameID, "", "", 403, "GAME_MISMATCH"},
		{"GET", "/api/v1/leaderboard?limit=0", "", "", 422, "INVALID_LIMIT"},
	} {
		req := httptest.NewRequest(test.method, test.path, strings.NewReader(test.body))
		req.Header.Set("Content-Type", test.ct)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		var body M
		must(json.Unmarshal(w.Body.Bytes(), &body))
		problem, _ := body["error"].(M)
		if w.Code != test.status || str(problem["code"]) != test.code || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Referrer-Policy") != "no-referrer" || w.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("%s: %d %s", test.path, w.Code, str(problem["code"]))
		}
	}
}

func TestWeChatSocial(t *testing.T) {
	a := testApp(t)
	c := testContext(a)
	// Synthetic upstream identity. No external endpoint is contacted.
	a.HTTP.Transport = deviceTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "api.weixin.qq.com" {
			t.Fatal("wrong WeChat host")
		}
		reply := M{}
		switch req.URL.Path {
		case "/sns/jscode2session":
			q := req.URL.Query()
			if q.Get("appid") != a.AppID || q.Get("secret") != a.Secret || q.Get("grant_type") != "authorization_code" {
				t.Fatal("wrong identity query")
			}
			if q.Get("js_code") == "bad" {
				reply["errcode"] = 40029
			} else {
				reply["openid"] = q.Get("js_code")
			}
		case "/cgi-bin/stable_token":
			reply = M{"access_token": "fixture", "expires_in": 7200}
		case "/wxa/business/getuserphonenumber":
			if req.URL.Query().Get("access_token") != "fixture" {
				t.Fatal("incorrect provider token")
			}
			var body M
			must(json.NewDecoder(req.Body).Decode(&body))
			id := a.AppID
			if body["code"] == "other" {
				id = "another-app"
			}
			reply = M{"phone_info": M{"purePhoneNumber": "2025550136", "countryCode": "1", "watermark": M{"appid": id}}}
		default:
			t.Fatal("unexpected provider endpoint")
		}
		b, err := json.Marshal(reply)
		must(err)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(b)))}, nil
	})
	login := func(code, invite string) M {
		return a.gameExpect(t, 200, "POST", "/auth/wechat", "", M{"code": code, "inviteCode": invite})
	}
	a.gameExpect(t, 401, "POST", "/auth/wechat", "", M{"code": "bad"})
	owner := login("owner", "")
	mini := text(owner["accessToken"])
	profile := a.gameExpect(t, 200, "PATCH", "/me", mini, M{"nickname": "友人＋１２０２５５５０１３６"})["user"].(M)
	if profile["nickname"] != "友人＋１２０２５５５０１３６" || profile["phoneVerified"] != false {
		t.Fatal("private profile")
	}
	a.gameExpect(t, 422, "POST", "/auth/phone", mini, M{"code": "other"})
	updated := a.gameExpect(t, 200, "POST", "/auth/phone", mini, M{"code": "ok"})["user"].(M)
	if updated["phoneVerified"] != true || updated["phoneMasked"] != "+12****0136" || updated["phone"] != nil {
		t.Fatal("phone masking")
	}
	card := a.gameExpect(t, 200, "GET", "/shares/me", mini, nil)
	code := text(card["shareCode"])
	if card["nickname"] != "友人****0136" || card["phone"] != nil || !idRE.MatchString(code) {
		t.Fatal("public nickname or share code")
	}
	guest := login("friend", code)
	token := text(guest["accessToken"])
	if login("friend", "")["user"].(M)["id"] != guest["user"].(M)["id"] {
		t.Fatal("returning identity")
	}
	path := "/shares/" + code
	a.gameExpect(t, 422, "POST", path+"/likes", mini, M{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			status, r := a.gameTestCall("POST", path+"/likes", token, M{})
			if status != 200 || num(r["likeCount"]) != 1 || r["likedByMe"] != true {
				t.Error("like not idempotent")
			}
		})
	}
	wg.Wait()
	if got := a.gameExpect(t, 200, "GET", path, "", nil); got["likedByMe"] != false || num(got["likeCount"]) != 1 {
		t.Fatal("public card")
	}
	if x := c.one("SELECT * FROM game_referral WHERE invitee_id=?", guest["user"].(M)["id"]); str(x["inviter_id"]) != card["userId"] || x["qualified_at"] != nil {
		t.Fatal("premature qualification")
	}
	a.gameExpect(t, 200, "POST", "/auth/logout", token, M{})
	a.gameExpect(t, 401, "GET", "/me", token, nil)
}

func TestWeChatRefresh(t *testing.T) {
	a := &App{HTTP: httpClient()}
	c := testContext(a)
	var tokens, checks atomic.Int32
	a.HTTP.Transport = deviceTransport(func(r *http.Request) (*http.Response, error) {
		var body M
		must(json.NewDecoder(r.Body).Decode(&body))
		reply := ""
		if r.URL.Path == "/cgi-bin/stable_token" {
			n := tokens.Add(1)
			if body["force_refresh"] != (n == 2) {
				t.Error("refresh flag")
			}
			reply = `{"access_token":"token` + str(n) + `","expires_in":7200}`
		} else if r.URL.Path == "/wxa/msg_sec_check" {
			if body["content"] != "hi\n[phone]" || body["version"] != float64(2) {
				t.Error("normalization or redaction")
			}
			if checks.Add(1) == 1 {
				reply = `{"errcode":42001}`
			} else {
				reply = `{"errcode":0,"result":{"suggest":"pass"}}`
			}
		} else {
			t.Error("unexpected provider endpoint")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(reply))}, nil
	})
	if c.checkText(" ｈｉ \r\n １３８－００００－００００ ", "user") != "pass" || tokens.Load() != 2 || checks.Load() != 2 {
		t.Fatal("token refresh")
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if c.accessToken("") != "token2" {
				t.Error("cached token")
			}
		})
	}
	wg.Wait()
	if tokens.Load() != 2 {
		t.Fatal("redundant upstream refresh")
	}
}
