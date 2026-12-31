package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func originFixture() *App {
	a := &App{Origin: "https://g0.4mr.cn", MasterKey: bytes.Repeat([]byte{1}, 32)}
	a.configureOrigins("https://g1.4mr.cn, https://go.4mr.cn, https://example.test:8443, https://g.4mr.cn")
	return a
}

func TestGatewayConfiguration(t *testing.T) {
	for _, raw := range []string{"0.0.0.0", "::", "127.0.0.1", "224.0.0.1", "fe80::1", "192.0.2.1/24", "192.0.2.1:443", "192.0.2.1,192.0.2.2", "gateway.test"} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("accepted invalid gateway %q", raw)
				}
			}()
			(&App{}).configureGateway(raw)
		}()
	}
	r := httptest.NewRequest("GET", "https://g.4mr.cn/api/v1/games", nil)
	r.RemoteAddr = "192.0.2.10:1234"
	r.Header.Set("X-Maya-Client-IP", "198.51.100.5")
	a := &App{Origin: "https://g.4mr.cn"}
	a.configureGateway("")
	if a.originFor(r) != a.Origin || (&C{App: a, R: r}).ip() != "192.0.2.10" {
		t.Fatal("legacy single-origin deployment trusted a gateway header")
	}
	w := httptest.NewRecorder()
	originFixture().handler().ServeHTTP(w, r)
	if w.Code != http.StatusMisdirectedRequest {
		t.Fatal("multi-origin deployment accepted g without a configured gateway")
	}
}

func TestGatewayDispatch(t *testing.T) {
	a := originFixture()
	a.configureGateway("10.5.0.2")
	a.ProxyHops = 1
	h := a.handler()
	a.route("GET", "/client-check", func(c *C) any {
		return M{"origin": c.publicOrigin(), "ip": c.ip()}
	})
	for _, host := range []string{"g.4mr.cn", "G.4MR.CN:443", "g0.4mr.cn", "g1.4mr.cn", "go.4mr.cn"} {
		r := httptest.NewRequest("GET", "/api/v1/client-check", nil)
		r.Host = host
		r.Header.Set("X-Forwarded-For", "192.0.2.11, 10.5.0.2")
		r.Header.Set("X-Forwarded-Host", "g.4mr.cn")
		r.Header.Set("X-Maya-Client-IP", "2001:db8::a")
		origin := "https://" + strings.TrimSuffix(strings.ToLower(host), ":443")
		want := "10.5.0.2"
		if origin == "https://g.4mr.cn" {
			want = "2001:db8::a"
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		var result M
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || result["origin"] != origin || result["ip"] != want {
			t.Errorf("%s got %d %s", host, w.Code, w.Body)
		}
	}
	for _, test := range []struct {
		peer    string
		clients []string
	}{
		{"10.5.0.2, 192.0.2.11", []string{"192.0.2.12"}},
		{"10.5.0.2", nil},
		{"10.5.0.2", []string{"192.0.2.12", "192.0.2.12"}},
		{"10.5.0.2", []string{"192.0.2.12, 192.0.2.13"}},
		{"10.5.0.2", []string{"192.0.2.12:443"}},
		{"10.5.0.2", []string{"invalid"}},
	} {
		for _, path := range []string{"/health", "/bind", "/api/v1/games"} {
			r := httptest.NewRequest("GET", "https://g.4mr.cn"+path, nil)
			r.Header.Set("X-Forwarded-For", test.peer)
			for _, v := range test.clients {
				r.Header.Add("X-Maya-Client-IP", v)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != http.StatusMisdirectedRequest {
				t.Errorf("%s with %v got %d", path, test, w.Code)
			}
		}
	}
}

func TestGatewayHealthOrigin(t *testing.T) {
	a := originFixture()
	a.configureGateway("2001:db8::a")
	a.ProxyHops = 1
	r := httptest.NewRequest("GET", "https://g.4mr.cn/health", nil)
	r.Header.Set("X-Forwarded-For", "2001:db8::a")
	r.Header.Set("X-Maya-Client-IP", "192.0.2.20")
	if a.originFor(r) != "https://g.4mr.cn" || (&C{App: a, R: r}).ip() != "192.0.2.20" {
		t.Fatal("gateway health probe rejected")
	}
	r.Host = "127.0.0.1:8080"
	r.RemoteAddr = "127.0.0.1:1234"
	r.Header.Del("X-Forwarded-For")
	if a.originFor(r) != a.Origin || (&C{App: a, R: r}).ip() != "127.0.0.1" {
		t.Fatal("loopback health probe affected by gateway configuration")
	}
}

func TestPublicOriginConfiguration(t *testing.T) {
	a := &App{Origin: "http://127.0.0.1:3000"}
	a.configureOrigins("")
	if a.originFor(httptest.NewRequest("GET", "/", nil)) != a.Origin {
		t.Fatal("single-origin behavior changed")
	}
	for _, bad := range []string{"*", "https://*.4mr.cn", "http://g1.4mr.cn", "https://g1.4mr.cn/", "https://g1.4mr.cn?q=1",
		"https://user@g1.4mr.cn", "https://g1.4mr.cn#fragment", "https://g1.4mr.cn:65536", "https://g1.4mr.cn:0", "https://g1.4mr.cn,", "https://bad..test", "https://"} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("accepted invalid origin %q", bad)
				}
			}()
			(&App{Origin: "https://g0.4mr.cn"}).configureOrigins(bad)
		}()
	}
	a = originFixture()
	for host, want := range map[string]string{"G0.4MR.CN": "https://g0.4mr.cn", "g1.4mr.cn:443": "https://g1.4mr.cn", "example.test:8443": "https://example.test:8443"} {
		r := httptest.NewRequest("GET", "/", nil)
		r.Host = host
		if got := a.originFor(r); got != want {
			t.Fatalf("host %q got %q", host, got)
		}
	}
}

func TestPublicOriginDispatch(t *testing.T) {
	a := originFixture()
	h := a.handler()
	for _, path := range []string{"/api/v1/games", "/bind", "/health", "/unknown"} {
		for _, host := range []string{"other.test", "127.0.0.1:8080", "g1.4mr.cn:80", "example.test:8443:443"} {
			r := httptest.NewRequest("GET", path, nil)
			r.Host = host
			r.Header.Set("X-Forwarded-Host", "g0.4mr.cn")
			r.Header.Set("X-Forwarded-For", "127.0.0.1")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != http.StatusMisdirectedRequest || !strings.Contains(w.Body.String(), "INVALID_HOST") {
				t.Fatalf("host %s %s returned %d", host, path, w.Code)
			}
		}
	}
	r := httptest.NewRequest("GET", "http://127.0.0.1:8080/health", nil)
	r.RemoteAddr = "127.0.0.1:32100"
	if !localHealthProbe(r) || a.originFor(r) != a.Origin {
		t.Fatal("local health check rejected")
	}
	r.URL.Path = "/api/v1/games"
	if localHealthProbe(r) {
		t.Fatal("local probe exception applied to API path")
	}
	r = httptest.NewRequest("POST", "/api/v1/admin/auth/challenges", strings.NewReader("{}"))
	r.Host = "g1.4mr.cn"
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Origin", "https://g0.4mr.cn")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 403 || !strings.Contains(w.Body.String(), "INVALID_ORIGIN") {
		t.Fatal("cross-origin admin action accepted")
	}
}

func TestPublicOriginConcurrency(t *testing.T) {
	a := originFixture()
	a.configureGateway("192.0.2.10")
	a.ProxyHops = 1
	h := a.handler()
	// Exercise real HTTP dispatch and the production signature/QR methods
	// without issuing sessions or storing tickets.
	a.route("POST", "/origin-check", func(c *C) any {
		c.sameOrigin()
		clone := *c
		clone.issueBrowserCookie(adminCookieName, "test", time.Minute)
		return M{"url": clone.bindingURL("test", gameID, true), "mac": hex.EncodeToString(clone.deviceRequestMAC("id", "ts", "nonce"))}
	})
	var wg sync.WaitGroup
	for range 20 {
		for _, host := range []string{"g.4mr.cn", "g0.4mr.cn", "g1.4mr.cn", "go.4mr.cn"} {
			wg.Go(func() {
				origin := "https://" + host
				const path = "/api/v1/origin-check?one=1&two=2"
				r := httptest.NewRequest("POST", path, strings.NewReader("{}"))
				r.Host = host
				if host == "g.4mr.cn" {
					r.Header.Set("X-Forwarded-For", "192.0.2.10")
					r.Header.Set("X-Maya-Client-IP", "198.51.100.25")
				}
				r.Header.Set("Origin", origin)
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("X-Forwarded-Host", "untrusted.test")
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				proof := deviceMAC(deviceKey(a.MasterKey, "id"), "leqi-device-v1", origin, "POST", path, hash("{}"), "id", "ts", "nonce")
				var result M
				if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || result["url"] != origin+"/bind?ticket=test&mode=secure" ||
					result["mac"] != hex.EncodeToString(proof) {
					t.Errorf("incorrect origin for %s", host)
					return
				}
				cookies := w.Result().Cookies()
				if len(cookies) != 1 || cookies[0].Domain != "" || !cookies[0].Secure || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteStrictMode {
					t.Error("invalid browser cookie")
				}
			})
		}
	}
	wg.Wait()
	if a.Origin != "https://g0.4mr.cn" {
		t.Fatal("primary origin changed")
	}
}
