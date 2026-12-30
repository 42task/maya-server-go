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
	a.configureOrigins("https://g1.4mr.cn, https://go.4mr.cn, https://example.test:8443")
	return a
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
		for _, host := range []string{"g0.4mr.cn", "g1.4mr.cn", "go.4mr.cn"} {
			wg.Go(func() {
				origin := "https://" + host
				const path = "/api/v1/origin-check?one=1&two=2"
				r := httptest.NewRequest("POST", path, strings.NewReader("{}"))
				r.Host = host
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
