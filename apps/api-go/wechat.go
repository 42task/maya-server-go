package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"

	"golang.org/x/text/unicode/norm"
)

const wechatHost = "https://api.weixin.qq.com"

var (
	mainlandTel     = regexp.MustCompile(`(?:\+?86[\s-]?)?1[3-9]\d(?:[\s-]?\d){8}`)
	telephoneDigits = regexp.MustCompile(`^\d{5,20}$`)
	countryDigits   = regexp.MustCompile(`^\d{1,4}$`)
)

func (c *C) wxRequest(path string, body M) ([]byte, int) {
	ctx, cancel := context.WithTimeout(c.Ctx, 8*time.Second)
	defer cancel()
	var data []byte
	method := "GET"
	if body != nil {
		method = "POST"
		var err error
		data, err = json.Marshal(body)
		must(err)
	}
	req, err := http.NewRequestWithContext(ctx, method, wechatHost+path, bytes.NewReader(data))
	must(err)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.HTTP.Do(req)
	if err != nil {
		fail(502, "WECHAT_UNAVAILABLE", "微信服务暂时不可用，请稍后重试")
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, (1<<20)+1))
	if len(b) > 1<<20 && strings.HasPrefix(path, "/wxa/getwxacodeunlimit") {
		fail(502, "WECHAT_QR_UNAVAILABLE", "微信小程序码暂时不可用，请稍后重试")
	}
	if err != nil || len(b) > 1<<20 {
		fail(502, "WECHAT_UNAVAILABLE", "微信服务返回异常")
	}
	return b, res.StatusCode
}

func (c *C) wxJSON(path string, body M) M {
	b, status := c.wxRequest(path, body)
	if status < 200 || status >= 300 {
		fail(502, "WECHAT_UNAVAILABLE", "微信服务暂时不可用")
	}
	var result M
	if json.Unmarshal(b, &result) != nil || result == nil {
		fail(502, "WECHAT_UNAVAILABLE", "微信服务返回异常")
	}
	return result
}

func (c *C) wechatLogin(code string) string {
	q := url.Values{"appid": {c.AppID}, "secret": {c.Secret}, "js_code": {code}, "grant_type": {"authorization_code"}}
	res := c.wxJSON("/sns/jscode2session?"+q.Encode(), nil)
	id := text(res["openid"])
	if wxFailed(res) || id == "" || len(utf16.Encode([]rune(id))) > 128 {
		fail(401, "WECHAT_LOGIN_FAILED", "微信登录失败，请重新登录")
	}
	return id
}

func wxFailed(r M) bool {
	code := r["errcode"]
	return code != nil && code != float64(0)
}

func rejectedCode(code any) bool {
	switch num(code) {
	case 40001, 40014, 42001:
		return true
	}
	return false
}

type wechatToken struct {
	raw    string
	forced bool
}

func (c *C) invalidateToken(old string) {
	p := &c.wechat
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.value.raw == old {
		p.value = wechatToken{}
		p.expiry = time.Time{}
	}
}

func (c *C) accessToken(rejected string) string {
	// A delayed rejection must not invalidate another request's newer token.
	if rejected != "" {
		c.invalidateToken(rejected)
	}
	t := *c
	t.Ctx = context.WithoutCancel(c.Ctx)
	token := c.wechat.get(c.Ctx, func() (wechatToken, time.Time) {
		r := t.wxJSON("/cgi-bin/stable_token", M{"grant_type": "client_credential", "appid": t.AppID, "secret": t.Secret, "force_refresh": rejected != ""})
		ttl, ok := r["expires_in"].(float64)
		if wxFailed(r) || text(r["access_token"]) == "" || !ok || ttl < 60 {
			fail(503, "WECHAT_CONFIGURATION", "微信接口凭据配置不可用")
		}
		return wechatToken{text(r["access_token"]), rejected != ""}, time.Now().Add(time.Second * time.Duration(ttl-60))
	})
	if rejected != "" && !token.forced && token.raw == rejected {
		return c.accessToken(rejected)
	}
	return token.raw
}

func (c *C) wechatPhone(code string) string {
	token := c.accessToken("")
	r := c.wxJSON("/wxa/business/getuserphonenumber?access_token="+url.QueryEscape(token), M{"code": code})
	if rejectedCode(r["errcode"]) {
		c.invalidateToken(token)
	}
	info, _ := r["phone_info"].(M)
	mark, _ := info["watermark"].(M)
	phone, cc := text(info["purePhoneNumber"]), str(info["countryCode"])
	if wxFailed(r) || mark["appid"] != c.AppID || !telephoneDigits.MatchString(phone) || !countryDigits.MatchString(cc) {
		fail(422, "PHONE_AUTH_FAILED", "手机号授权失败，请重新点击微信授权按钮")
	}
	return "+" + cc + phone
}

func (c *C) checkText(content, openid string) string {
	unavailable := func() { fail(503, "CONTENT_MODERATION_UNAVAILABLE", "留言审核暂时不可用，请稍后重试") }
	defer func() {
		if recover() != nil {
			unavailable()
		}
	}()
	if openid == "" || len(openid) > 128 || strings.IndexFunc(openid, func(r rune) bool { return unicode.IsSpace(r) || unicode.Is(unicode.Cc, r) || unicode.Is(unicode.Cf, r) }) >= 0 {
		unavailable()
	}
	lines := strings.Split(strings.ReplaceAll(strings.ReplaceAll(norm.NFKC.String(content), "\r\n", "\n"), "\r", "\n"), "\n")
	for i, s := range lines {
		lines[i] = strings.TrimSpace(s)
	}
	normalized := mainlandTel.ReplaceAllString(strings.TrimSpace(strings.Join(lines, "\n")), "[phone]")
	if normalized == "" {
		unavailable()
	}
	t := *c
	ctx, cancel := context.WithTimeout(c.Ctx, 8*time.Second)
	defer cancel()
	t.Ctx = ctx
	token := ""
	for range 2 {
		token = t.accessToken(token)
		r := t.wxJSON("/wxa/msg_sec_check?access_token="+url.QueryEscape(token), M{"content": normalized, "openid": openid, "version": 2, "scene": 2})
		if rejectedCode(r["errcode"]) {
			c.invalidateToken(token)
			continue
		}
		result, _ := r["result"].(M)
		suggestion := strings.ToLower(strings.TrimSpace(text(result["suggest"])))
		if r["errcode"] == float64(0) && (suggestion == "pass" || suggestion == "review" || suggestion == "risky") {
			return suggestion
		}
		break
	}
	unavailable()
	return ""
}

func (c *C) adminLoginCode(scene string) ([]byte, string) {
	if !idRE.MatchString(scene) {
		fail(422, "INVALID_ADMIN_CODE", "管理员登录码参数不正确")
	}
	for range 2 {
		token := c.accessToken("")
		b, status := c.wxRequest("/wxa/getwxacodeunlimit?access_token="+url.QueryEscape(token), M{"scene": scene, "page": "pages/admin/login", "check_path": c.AdminEnv == "release", "env_version": c.AdminEnv, "width": 430, "is_hyaline": false})
		ok := status >= 200 && status < 300
		if ok && len(b) > 8 && bytes.HasPrefix(b, []byte("\x89PNG\r\n\x1a\n")) {
			return b, "image/png"
		}
		if ok && len(b) >= 5 && bytes.HasPrefix(b, []byte("\xff\xd8\xff")) && bytes.HasSuffix(b, []byte("\xff\xd9")) {
			return b, "image/jpeg"
		}
		var result M
		_ = json.Unmarshal(b[:min(len(b), 4096)], &result)
		if rejectedCode(result["errcode"]) {
			c.invalidateToken(token)
			continue
		}
		switch num(result["errcode"]) {
		case 41030:
			fail(503, "ADMIN_CODE_PAGE_NOT_READY", "管理员登录确认页尚未就绪，请检查小程序版本")
		case 40013, 40125, 48001, 48004:
			fail(503, "WECHAT_CONFIGURATION", "微信小程序码接口配置不可用")
		}
		if !ok {
			fail(502, "WECHAT_UNAVAILABLE", "微信服务暂时不可用，请稍后重试")
		}
		fail(502, "WECHAT_QR_UNAVAILABLE", "微信小程序码暂时不可用，请稍后重试")
	}
	fail(503, "WECHAT_CONFIGURATION", "微信接口凭据暂时不可用，请稍后重试")
	return nil, ""
}
