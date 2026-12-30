package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"
)

const cosRoleEndpoint = "http://169.254.0.23/latest/meta-data/cam/security-credentials/maya-avatar-writer"

var cosString = regexp.MustCompile(`^[\x21-\x7e]+$`)
var objectPath = regexp.MustCompile(`^(?:avatar-uploads/[1-9]\d{0,19}/[a-f0-9]{32}|avatars/[1-9]\d{0,19}/[a-f0-9]{64}\.webp)$`)

func avatarOffline() { fail(503, "AVATAR_UNAVAILABLE", "头像存储暂不可用，请稍后重试") }

// Only these two CVM roles can be used. Never construct metadata URLs from
// host names, request fields, or arbitrary environment variables.
func (a *App) cosEndpoint() string {
	switch a.COSRole {
	case "aiui-dev-aix":
		return "http://169.254.0.23/latest/meta-data/cam/security-credentials/aiui-dev-aix"
	case "", "maya-avatar-writer":
		return cosRoleEndpoint
	default:
		avatarOffline()
		return ""
	}
}

// Do not forward metadata requests through an environment HTTP proxy.
func (c *C) role() M {
	if !c.Storage {
		avatarOffline()
	}
	return c.cos.get(c.Ctx, c.refreshRole)
}

func (c *C) refreshRole() (M, time.Time) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", c.cosEndpoint(), nil)
	must(err)
	req.Header.Set("Accept", "application/json")
	client := *c.HTTP
	if client.Transport == nil {
		client.Transport = &http.Transport{DisableKeepAlives: true}
	}
	res, err := client.Do(req)
	if err != nil {
		avatarOffline()
	}
	defer res.Body.Close()
	var creds M
	b, err := io.ReadAll(io.LimitReader(res.Body, 16385))
	if res.StatusCode != 200 || err != nil || len(b) > 16384 || json.Unmarshal(b, &creds) != nil || creds["Code"] != "Success" || gameInt(creds["ExpiredTime"]) <= time.Now().Unix()+30 {
		avatarOffline()
	}
	for k, n := range map[string]int{"TmpSecretId": 256, "TmpSecretKey": 256, "Token": 12288} {
		s := text(creds[k])
		if len(s) > n || !cosString.MatchString(s) {
			avatarOffline()
		}
	}
	return creds, time.Unix(num(creds["ExpiredTime"])-330, 0)
}

// COS v5 requires hexadecimal HMAC-SHA1 text at both derivation steps.
func cosHMAC(key, s string) string {
	h := hmac.New(sha1.New, []byte(key))
	h.Write([]byte(s))
	return hex.EncodeToString(h.Sum(nil))
}

func cosEscape(v string) string { return strings.ReplaceAll(url.QueryEscape(v), "+", "%20") }

func cosAuth(cred M, method, path string, headers map[string]string, window string) string {
	names := make([]string, 0, len(headers))
	for k := range headers {
		names = append(names, k)
	}
	sort.Strings(names)
	values := make([]string, 0, len(names))
	for _, name := range names {
		values = append(values, name+"="+cosEscape(headers[name]))
	}
	canonical := strings.ToLower(method) + "\n/" + path + "\n\n" + strings.Join(values, "&") + "\n"
	toSign := fmt.Sprintf("sha1\n%s\n%x\n", window, sha1.Sum([]byte(canonical)))
	sig := cosHMAC(cosHMAC(text(cred["TmpSecretKey"]), window), toSign)
	return "q-sign-algorithm=sha1&q-ak=" + text(cred["TmpSecretId"]) + "&q-sign-time=" + window + "&q-key-time=" + window + "&q-header-list=" + strings.Join(names, ";") + "&q-url-param-list=&q-signature=" + sig
}

func (c *C) avatarForm(key string, size int64, expiry time.Time) M {
	cred := c.role()
	now := time.Now().Unix()
	end := expiry.Unix()
	if !objectPath.MatchString(key) || !strings.HasPrefix(key, "avatar-uploads/") || size < 1 || size > 2<<20 || end <= now || end > now+300 || end > num(cred["ExpiredTime"])-30 {
		avatarOffline()
	}
	window := fmt.Sprintf("%d;%d", now, end)
	fields := M{"key": key, "Content-Type": "application/octet-stream", "x-cos-server-side-encryption": "AES256", "x-cos-forbid-overwrite": "true", "success_action_status": "204", "q-sign-algorithm": "sha1", "q-ak": cred["TmpSecretId"], "q-key-time": window, "x-cos-security-token": cred["Token"]}
	conditions := []any{M{"bucket": "maya-avatars-1251022382"}, M{"key": key}, []any{"content-length-range", size, size}}
	for _, name := range []string{"Content-Type", "x-cos-server-side-encryption", "x-cos-forbid-overwrite", "success_action_status", "q-sign-algorithm", "q-ak", "q-sign-time", "x-cos-security-token"} {
		value := fields[name]
		if name == "q-sign-time" {
			value = window
		}
		conditions = append(conditions, M{name: value})
	}
	policy, err := json.Marshal(M{"expiration": iso(time.Unix(end, 0)), "conditions": conditions})
	must(err)
	fields["policy"] = base64.StdEncoding.EncodeToString(policy)
	fields["q-signature"] = cosHMAC(cosHMAC(text(cred["TmpSecretKey"]), window), fmt.Sprintf("%x", sha1.Sum(policy)))
	return fields
}

func (c *C) avatarObject(method, key string, data []byte) []byte {
	if !objectPath.MatchString(key) {
		avatarOffline()
	}
	cred := c.role()
	headers := map[string]string{"host": strings.TrimPrefix(avatarOrigin, "https://"), "x-cos-security-token": text(cred["Token"])}
	switch method {
	case "PUT":
		if !strings.HasPrefix(key, "avatars/") || !validWebp(data) {
			avatarOffline()
		}
		headers["content-type"] = "image/webp"
		headers["content-length"] = str(len(data))
		headers["cache-control"] = "public,max-age=300"
		headers["x-cos-server-side-encryption"] = "AES256"
	case "GET":
		headers["range"] = "bytes=0-2097152"
	case "DELETE":
	default:
		avatarOffline()
	}
	now := time.Now().Unix()
	window := fmt.Sprintf("%d;%d", now, min(now+180, num(cred["ExpiredTime"])-1))
	ctx, cancel := context.WithTimeout(c.Ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, avatarOrigin+"/"+key, bytes.NewReader(data))
	must(err)
	req.Header.Set("Authorization", cosAuth(cred, method, key, headers, window))
	for k, v := range headers {
		if k != "host" && k != "content-length" {
			req.Header.Set(k, v)
		}
	}
	res, err := c.HTTP.Do(req)
	if err != nil {
		avatarOffline()
	}
	defer res.Body.Close()
	if method == "GET" && res.StatusCode == 404 {
		return nil
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		avatarOffline()
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, (2<<20)+1))
	if err != nil || len(b) > 2<<20 {
		avatarOffline()
	}
	return b
}
