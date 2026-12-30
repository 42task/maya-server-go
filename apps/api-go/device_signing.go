package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const signatureSkew = 120

var (
	deviceTime = regexp.MustCompile("^[1-9][0-9]{0,10}$")
)

func deviceHMAC(key, message []byte) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write(message)
	return mac.Sum(nil)
}

func deviceSecurityConfig(secret, required, appSecret string) ([]byte, bool, error) {
	secret, required = strings.TrimSpace(secret), strings.TrimSpace(required)
	if required != "" && required != "true" && required != "false" {
		return nil, false, errors.New("DEVICE_SIGNING_REQUIRED must be true or false")
	}
	if secret == "" {
		return deviceHMAC([]byte(appSecret), []byte("leqi-device-master-v1")), required == "true", nil
	}
	if !tokenRE.MatchString(secret) {
		return nil, false, errors.New("DEVICE_SIGNING_SECRET must be 64 lowercase hex characters")
	}
	key, err := hex.DecodeString(secret)
	return key, required == "true", err
}

// Match JSON.stringify on device clients, including unescaped '&' in a request URI.
func deviceMAC(key []byte, fields ...string) []byte {
	var message bytes.Buffer
	enc := json.NewEncoder(&message)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(fields); err != nil {
		panic(err)
	}
	return deviceHMAC(key, bytes.TrimSuffix(message.Bytes(), []byte("\n")))
}

func deviceKey(key []byte, bindingID string) []byte {
	return deviceMAC(key, "leqi-device-signing-key-v1", bindingID)
}

func deviceBLEKey(key []byte, game, bindingID string) string {
	return hex.EncodeToString(deviceMAC(deviceKey(key, bindingID), "leqi-ble-v1", game, bindingID))
}

func devicePairingToken(key []byte, requestID, claimSecret string) string {
	return hex.EncodeToString(deviceMAC(key, "leqi-device-pairing-session-v1", requestID, claimSecret))
}

func signatureRequired() {
	fail(403, "DEVICE_SIGNATURE_REQUIRED", "请更新眼镜应用并在小程序确认安全绑定")
}

func (c *C) reserveNonce(scope, nonce string, ttl int) bool {
	ok, err := c.Redis.SetNX(c.Ctx, "leqi:device-nonce:"+scope+":"+nonce, "1", time.Duration(ttl)*time.Second).Result()
	must(err)
	return ok
}

func (c *C) deviceRequestMAC(bindingID, timestamp, nonce string) []byte {
	return deviceMAC(deviceKey(c.MasterKey, bindingID), "leqi-device-v1", c.publicOrigin(), strings.ToUpper(c.R.Method),
		c.R.RequestURI, hash(string(c.Raw)), bindingID, timestamp, nonce)
}

func (c *C) verifyDeviceWrite(s Session, requireLegacy ...bool) bool {
	if s.Kind != "device" {
		return false
	}
	if !s.DeviceSigning {
		if len(requireLegacy) > 0 && requireLegacy[0] && c.RequireSignatures {
			signatureRequired()
		}
		return false
	}
	if c.Raw == nil && (c.R.ContentLength > 0 || len(c.R.TransferEncoding) > 0) {
		fail(403, "DEVICE_SIGNATURE_INVALID", "请求正文格式不支持验签")
	}
	timestamp := c.R.Header.Get("X-Device-Timestamp")
	nonce := c.R.Header.Get("X-Device-Nonce")
	proof := c.R.Header.Get("X-Device-Signature")
	if len(c.MasterKey) != 32 || s.DeviceBindingID == "" || !deviceTime.MatchString(timestamp) || !idRE.MatchString(nonce) || !tokenRE.MatchString(proof) {
		signatureRequired()
	}
	ts, _ := strconv.ParseInt(timestamp, 10, 64)
	if skew := time.Now().Unix() - ts; skew < -signatureSkew || skew > signatureSkew {
		fail(403, "DEVICE_SIGNATURE_EXPIRED", "请求时间无效，请检查眼镜时间后重试")
	}
	if encoding := c.R.Header.Get("Content-Encoding"); encoding != "" && !strings.EqualFold(encoding, "identity") {
		fail(403, "DEVICE_SIGNATURE_INVALID", "请求正文编码不支持验签")
	}
	expected := c.deviceRequestMAC(s.DeviceBindingID, timestamp, nonce)
	actual, _ := hex.DecodeString(proof)
	if !hmac.Equal(actual, expected) {
		fail(403, "DEVICE_SIGNATURE_INVALID", "眼镜请求签名无效，请重新确认绑定")
	}
	// Allow for a client clock ahead of ours over the entire acceptance window.
	if !c.reserveNonce(s.DeviceBindingID, nonce, 2*signatureSkew+1) {
		fail(403, "DEVICE_SIGNATURE_REPLAY", "请求已接收，请重新发送")
	}
	return true
}
